package archive

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/imalimin/mass/internal/adapter/mariadb"
	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/domain/storage"
	"github.com/imalimin/mass/internal/journal"
	"github.com/imalimin/mass/internal/resource"
	"github.com/imalimin/mass/internal/resource/sessionlog"
	"github.com/imalimin/mass/internal/resource/trace"
	"github.com/imalimin/mass/tests/fakes"
)

type coordQueryCall struct {
	query string
	args  []driver.NamedValue
}

type coordStubDB struct {
	mu           sync.Mutex
	queries      []coordQueryCall
	execs        []coordQueryCall
	queryHandler func(query string, args []driver.NamedValue) (driver.Rows, error)
	execHandler  func(query string, args []driver.NamedValue) (driver.Result, error)
}

func (s *coordStubDB) Connect(context.Context) (driver.Conn, error) { return s, nil }
func (s *coordStubDB) Driver() driver.Driver                        { return nil }
func (s *coordStubDB) Prepare(string) (driver.Stmt, error)          { return nil, errors.New("unused") }
func (s *coordStubDB) Close() error                                 { return nil }
func (s *coordStubDB) Begin() (driver.Tx, error)                    { return nil, errors.New("unused") }

func (s *coordStubDB) QueryContext(_ context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	s.mu.Lock()
	s.queries = append(s.queries, coordQueryCall{query: query, args: append([]driver.NamedValue(nil), args...)})
	handler := s.queryHandler
	s.mu.Unlock()
	if handler != nil {
		return handler(query, args)
	}
	return &coordRows{}, nil
}

func (s *coordStubDB) ExecContext(_ context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	s.mu.Lock()
	s.execs = append(s.execs, coordQueryCall{query: query, args: append([]driver.NamedValue(nil), args...)})
	handler := s.execHandler
	s.mu.Unlock()
	if handler != nil {
		return handler(query, args)
	}
	return driver.RowsAffected(1), nil
}

type coordRows struct {
	cols []string
	data [][]driver.Value
	idx  int
}

func (r *coordRows) Columns() []string { return r.cols }
func (r *coordRows) Close() error      { return nil }
func (r *coordRows) Next(dest []driver.Value) error {
	if r.idx >= len(r.data) {
		return io.EOF
	}
	copy(dest, r.data[r.idx])
	r.idx++
	return nil
}

func newCoordinationTestRuntime(t *testing.T, nodeID string, stub *coordStubDB) (*Runtime, string, string, string, *conversation) {
	t.Helper()
	sqlDB := sql.OpenDB(stub)
	t.Cleanup(func() { _ = sqlDB.Close() })
	store := &mariadb.Store{DB: sqlDB}

	// OpenRuntimeNode issues SELECT DATABASE() and INSERT INTO runtime_nodes.
	origQuery := stub.queryHandler
	origExec := stub.execHandler
	stub.queryHandler = func(query string, args []driver.NamedValue) (driver.Rows, error) {
		if strings.Contains(query, "SELECT DATABASE()") {
			return &coordRows{cols: []string{"db"}, data: [][]driver.Value{{"mass_test"}}}, nil
		}
		if strings.HasPrefix(strings.TrimSpace(query), "SELECT 1 FROM runtime_nodes") {
			return &coordRows{cols: []string{"one"}, data: [][]driver.Value{{int64(1)}}}, nil
		}
		if strings.Contains(query, "GET_LOCK") || strings.Contains(query, "RELEASE_LOCK") {
			return &coordRows{cols: []string{"ok"}, data: [][]driver.Value{{int64(1)}}}, nil
		}
		if origQuery != nil {
			return origQuery(query, args)
		}
		return &coordRows{}, nil
	}
	stub.execHandler = func(query string, args []driver.NamedValue) (driver.Result, error) {
		if strings.Contains(query, "INSERT INTO runtime_nodes") {
			return driver.RowsAffected(1), nil
		}
		if origExec != nil {
			return origExec(query, args)
		}
		return driver.RowsAffected(1), nil
	}

	lease, err := store.OpenRuntimeNode(context.Background(), nodeID, slog.Default())
	if err != nil {
		t.Fatalf("OpenRuntimeNode failed: %v", err)
	}
	t.Cleanup(func() { _ = lease.Close() })

	spaceID := storage.NewShortID()
	sessionID := storage.NewShortID()
	runID := storage.NewShortID()

	conv := newConversation()
	conv.loaded = true
	conv.persisted = true
	conv.syncedSeq = 2
	conv.session = run.Session{ID: sessionID, SpaceID: spaceID}
	snap := run.Snapshot{
		ID:        runID,
		SpaceID:   spaceID,
		SessionID: sessionID,
		ActorID:   "actor-1",
		CreatedAt: time.Now().UTC().Add(-time.Minute),
	}
	conv.runs[runID] = &runState{
		view: run.View{
			Snapshot: snap,
			Status:   "queued",
		},
	}

	rt := &Runtime{
		DB:    store,
		Lease: lease,
	}
	rt.sessions.Store(spaceID+"/"+sessionID, conv)
	return rt, spaceID, sessionID, runID, conv
}

func TestCandidatesAllowsExpiredQueuedTakeover(t *testing.T) {
	stub := &coordStubDB{}
	var spaceID, sessionID, runID string
	stub.queryHandler = func(query string, _ []driver.NamedValue) (driver.Rows, error) {
		switch {
		case strings.Contains(query, "FROM runs r JOIN sessions s"):
			return &coordRows{
				cols: []string{"space_id", "id", "id"},
				data: [][]driver.Value{{spaceID, sessionID, runID}},
			}, nil
		case strings.Contains(query, "SELECT log_seq,title,updated_at FROM sessions"):
			return &coordRows{
				cols: []string{"log_seq", "title", "updated_at"},
				data: [][]driver.Value{{int64(2), nil, nil}},
			}, nil
		default:
			return &coordRows{}, nil
		}
	}

	rt, sp, sess, rid, _ := newCoordinationTestRuntime(t, "node-b", stub)
	spaceID, sessionID, runID = sp, sess, rid

	got, err := rt.Candidates(context.Background(), 25)
	if err != nil {
		t.Fatalf("Candidates failed: %v", err)
	}
	if len(got) != 1 || got[0].ID != runID {
		t.Fatalf("expected 1 candidate %s, got %+v", runID, got)
	}

	var matched bool
	stub.mu.Lock()
	for _, q := range stub.queries {
		if strings.Contains(q.query, "FROM runs r JOIN sessions s") {
			matched = true
			if !strings.Contains(q.query, "r.lease_expires_at < UTC_TIMESTAMP(6)") {
				t.Fatalf("Candidates query missing expired lease takeover predicate: %s", q.query)
			}
			if !strings.Contains(q.query, "r.owner_node_id=? OR r.owner_node_id IS NULL") {
				t.Fatalf("Candidates query missing owner/null predicate: %s", q.query)
			}
			if !strings.Contains(q.query, "NOT EXISTS (SELECT 1 FROM runtime_nodes") {
				t.Fatalf("Candidates query missing live affinity owner protection: %s", q.query)
			}
		}
	}
	stub.mu.Unlock()
	if !matched {
		t.Fatal("expected Candidates SQL query to execute")
	}
}

func TestClaimTakesOverExpiredQueuedRunAndHandlesContention(t *testing.T) {
	var claimRowsAffected int64 = 1
	stub := &coordStubDB{
		queryHandler: func(query string, _ []driver.NamedValue) (driver.Rows, error) {
			if strings.Contains(query, "SELECT log_seq,title,updated_at FROM sessions") {
				return &coordRows{
					cols: []string{"log_seq", "title", "updated_at"},
					data: [][]driver.Value{{int64(2), nil, nil}},
				}, nil
			}
			return &coordRows{}, nil
		},
		execHandler: func(query string, _ []driver.NamedValue) (driver.Result, error) {
			if strings.Contains(query, "UPDATE runs SET status='running'") {
				return driver.RowsAffected(claimRowsAffected), nil
			}
			return driver.RowsAffected(1), nil
		},
	}

	rt, _, _, runID, conv := newCoordinationTestRuntime(t, "node-b", stub)
	snap := conv.runs[runID].view.Snapshot

	// Case 1: lost contention (0 rows updated) must return run.ErrState without mutating state.
	claimRowsAffected = 0
	if _, err := rt.Claim(context.Background(), snap); !errors.Is(err, run.ErrState) {
		t.Fatalf("expected run.ErrState on lost contention, got %v", err)
	}
	if conv.runs[runID].view.Status != "queued" {
		t.Fatalf("status mutated on failed claim: %s", conv.runs[runID].view.Status)
	}

	// Case 2: expired queued run claimed cleanly by node-b.
	claimRowsAffected = 1
	view, err := rt.Claim(context.Background(), snap)
	if err != nil {
		t.Fatalf("Claim failed: %v", err)
	}
	if view.Status != "running" || view.OwnerID != "node-b" || !view.OwnedLocally || view.OwnerStale {
		t.Fatalf("unexpected claimed view: %+v", view)
	}

	var sawClaimSQL bool
	stub.mu.Lock()
	for _, ex := range stub.execs {
		if strings.Contains(ex.query, "UPDATE runs SET status='running'") {
			sawClaimSQL = true
			if !strings.Contains(ex.query, "lease_expires_at < UTC_TIMESTAMP(6)") {
				t.Fatalf("Claim SQL missing expired lease takeover predicate: %s", ex.query)
			}
		}
	}
	stub.mu.Unlock()
	if !sawClaimSQL {
		t.Fatal("expected Claim UPDATE SQL to execute")
	}
}

func TestRecoveryCandidatesAndStaleRecoveryCandidates(t *testing.T) {
	stub := &coordStubDB{}
	var spaceID, sessionID, runID string
	stub.queryHandler = func(query string, _ []driver.NamedValue) (driver.Rows, error) {
		switch {
		case strings.Contains(query, "FROM runs r JOIN sessions s"):
			return &coordRows{
				cols: []string{"space_id", "id", "id"},
				data: [][]driver.Value{{spaceID, sessionID, runID}},
			}, nil
		case strings.Contains(query, "SELECT log_seq,title,updated_at FROM sessions"):
			return &coordRows{
				cols: []string{"log_seq", "title", "updated_at"},
				data: [][]driver.Value{{int64(2), nil, nil}},
			}, nil
		default:
			return &coordRows{}, nil
		}
	}

	rt, sp, sess, rid, _ := newCoordinationTestRuntime(t, "node-b", stub)
	spaceID, sessionID, runID = sp, sess, rid

	if items, err := rt.RecoveryCandidates(context.Background()); err != nil || len(items) != 1 {
		t.Fatalf("RecoveryCandidates failed: len=%d err=%v", len(items), err)
	}
	if items, err := rt.StaleRecoveryCandidates(context.Background()); err != nil || len(items) != 1 {
		t.Fatalf("StaleRecoveryCandidates failed: len=%d err=%v", len(items), err)
	}

	var startupSQL, staleSQL string
	stub.mu.Lock()
	for _, q := range stub.queries {
		if !strings.Contains(q.query, "FROM runs r JOIN sessions s") {
			continue
		}
		if strings.Contains(q.query, "r.owner_node_id<>?") {
			staleSQL = q.query
		} else if strings.Contains(q.query, "r.owner_node_id=?") {
			startupSQL = q.query
		}
	}
	stub.mu.Unlock()
	if startupSQL == "" || !strings.Contains(startupSQL, "DATE_SUB(UTC_TIMESTAMP(6), INTERVAL ? SECOND)") {
		t.Fatalf("RecoveryCandidates missing stale remote clause: %q", startupSQL)
	}
	if staleSQL == "" || !strings.Contains(staleSQL, "DATE_SUB(UTC_TIMESTAMP(6), INTERVAL ? SECOND)") {
		t.Fatalf("StaleRecoveryCandidates missing remote-only stale clause: %q", staleSQL)
	}
}

func TestRecoverStaleClaimsOnlyRemoteExpiredRunningRun(t *testing.T) {
	startedAt := time.Now().UTC().Add(-2 * time.Minute)
	var updateRows int64 = 1
	stub := &coordStubDB{
		queryHandler: func(query string, _ []driver.NamedValue) (driver.Rows, error) {
			switch {
			case strings.Contains(query, "SELECT log_seq,title,updated_at FROM sessions"):
				return &coordRows{
					cols: []string{"log_seq", "title", "updated_at"},
					data: [][]driver.Value{{int64(2), nil, nil}},
				}, nil
			case strings.Contains(query, "SELECT started_at, workspace_dirty FROM runs"):
				return &coordRows{
					cols: []string{"started_at", "workspace_dirty"},
					data: [][]driver.Value{{startedAt, int64(1)}},
				}, nil
			default:
				return &coordRows{}, nil
			}
		},
		execHandler: func(query string, _ []driver.NamedValue) (driver.Result, error) {
			if strings.Contains(query, "UPDATE runs SET owner_node_id=?") {
				return driver.RowsAffected(updateRows), nil
			}
			return driver.RowsAffected(1), nil
		},
	}

	rt, _, _, runID, conv := newCoordinationTestRuntime(t, "node-b", stub)
	conv.runs[runID].view.Status = "running"
	conv.runs[runID].view.OwnerID = "node-a"
	snap := conv.runs[runID].view.Snapshot

	// When another node already recovered or original node renewed lease, RecoverStale backs off cleanly.
	updateRows = 0
	done, err := rt.RecoverStale(context.Background(), snap)
	if err != nil || !done {
		t.Fatalf("expected done=true, err=nil when 0 rows updated, got done=%v err=%v", done, err)
	}

	// When stale remote run is claimed, RecoverStale transfers ownership to node-b for finalization.
	updateRows = 1
	done, err = rt.RecoverStale(context.Background(), snap)
	if err != nil || done {
		t.Fatalf("expected done=false, err=nil for active stale takeover, got done=%v err=%v", done, err)
	}
	got := conv.runs[runID].view
	if got.Status != "running" || got.OwnerID != "node-b" || !got.OwnedLocally || got.OwnerStale {
		t.Fatalf("unexpected recovered view: %+v", got)
	}

	var sawRemoteOnly bool
	stub.mu.Lock()
	for _, ex := range stub.execs {
		if strings.Contains(ex.query, "UPDATE runs SET owner_node_id=?") &&
			strings.Contains(ex.query, "owner_node_id<>?") &&
			strings.Contains(ex.query, "DATE_SUB(UTC_TIMESTAMP(6), INTERVAL ? SECOND)") {
			sawRemoteOnly = true
		}
	}
	stub.mu.Unlock()
	if !sawRemoteOnly {
		t.Fatal("expected RecoverStale UPDATE SQL to enforce remote-only + stale grace predicate")
	}
}

func TestAttachSnapshotFailureRecoveredByRetryUploads(t *testing.T) {
	var failSummarySQL bool
	var logSeqUpdates []int64
	stub := &coordStubDB{
		queryHandler: func(query string, _ []driver.NamedValue) (driver.Rows, error) {
			if strings.Contains(query, "SELECT log_seq,title,updated_at FROM sessions") {
				return &coordRows{
					cols: []string{"log_seq", "title", "updated_at"},
					data: [][]driver.Value{{int64(2), nil, nil}},
				}, nil
			}
			return &coordRows{}, nil
		},
		execHandler: func(query string, args []driver.NamedValue) (driver.Result, error) {
			if strings.Contains(query, "UPDATE sessions SET log_seq=?") && len(args) > 0 {
				if seq, ok := args[0].Value.(int64); ok {
					logSeqUpdates = append(logSeqUpdates, seq)
				}
			}
			if failSummarySQL && strings.Contains(query, "UPDATE runs SET status=?") {
				return nil, errors.New("transient db error")
			}
			return driver.RowsAffected(1), nil
		},
	}

	rt, spaceID, sessionID, runID, conv := newCoordinationTestRuntime(t, "node-a", stub)
	blobs := fakes.NewBlobs()
	rt.Log = &sessionlog.Store{Root: t.TempDir(), Prefix: "mass", Blobs: blobs}
	rt.Objects = &Objects{}

	// Seed session with seq=1 (session_created), seq=2 (run_accepted), and seq=3 (run_finished with snapshot_error).
	now := time.Now().UTC().Truncate(time.Microsecond)
	created := sessionlog.Created{
		Header:        sessionlog.Header{Seq: 1, Type: sessionlog.SessionCreated, Role: "system"},
		SchemaVersion: 1, SessionID: sessionID, SpaceID: spaceID, CreatedAt: now, ActorID: "actor-1", EventID: uuid.NewString(),
	}
	accepted := sessionlog.Accepted{
		Header:     sessionlog.Header{Seq: 2, Type: sessionlog.RunAccepted, Role: "user", RunID: runID},
		AcceptedAt: now.Add(-2 * time.Second), ActorID: "actor-1", EventID: uuid.NewString(),
		MessageID: uuid.NewString(), UserEventID: uuid.NewString(),
		Message: sessionlog.Message{Text: "hello", Attachments: []run.Attachment{}},
	}
	finished := sessionlog.Finished{
		Header:        sessionlog.Header{Seq: 3, Type: sessionlog.RunFinished, Role: "system", RunID: runID},
		Status:        "failed",
		Error:         ptr("workspace_snapshot_failed"),
		SnapshotError: "workspace_snapshot_failed",
		StartedAt:     ptr(now.Add(-time.Second)),
		FinishedAt:    now,
		EventID:       uuid.NewString(),
	}
	createdRaw, _ := json.Marshal(created)
	acceptedRaw, _ := json.Marshal(accepted)
	finishedRaw, _ := json.Marshal(finished)
	if err := rt.Log.Save(context.Background(), spaceID, sessionID, nil, created, accepted, finished); err != nil {
		t.Fatalf("seed local session.jsonl: %v", err)
	}
	if err := rt.Log.Upload(context.Background(), spaceID, sessionID); err != nil {
		t.Fatalf("seed remote session.jsonl: %v", err)
	}
	conv.syncedSeq = 3
	conv.records = []json.RawMessage{createdRaw, acceptedRaw, finishedRaw}
	conv.session.WorkspaceError = "workspace_snapshot_failed"
	conv.runs[runID].finished = true
	conv.runs[runID].final = &finished
	conv.runs[runID].view.Status = "failed"
	conv.runs[runID].view.SnapshotError = "workspace_snapshot_failed"
	conv.runs[runID].view.FinishedAt = ptr(now)

	// Prepare snapshot archive + inline manifest for explicit snapshot retry.
	snapID := uuid.NewString()
	archiveObjID := uuid.NewString()
	manifestObjID := uuid.NewString()
	eventID := uuid.NewString()
	conv.blobs[archiveObjID] = Reference(storage.Object{ID: archiveObjID, Kind: "workspace.archive", MediaType: "application/gzip", Size: 42, SHA256: strings.Repeat("a", 64), Key: "mass/archive.tar.gz"})
	manifestRaw, _ := json.Marshal(storage.Manifest{FormatVersion: 1})
	_ = rt.StoreInline(context.Background(), storage.Object{SpaceID: spaceID, ID: manifestObjID, Kind: "workspace.manifest", State: "ready", Size: int64(len(manifestRaw))}, manifestRaw)

	snap := storage.Snapshot{
		ID: snapID, SpaceID: spaceID, SessionID: sessionID, SourceRunID: runID,
		ObjectID: archiveObjID, ManifestRef: manifestObjID, SHA256: strings.Repeat("a", 64), FormatVersion: 1,
	}
	snapRaw, _ := json.Marshal(snap)

	// Step 1: Inject TOS outage during attachSnapshot upload.
	blobs.SetFailure(true)
	_, err := rt.appendEvents(context.Background(), journal.Batch{
		Request: journal.Request{
			SpaceID: spaceID, SessionID: sessionID,
			Events: []journal.Proposed{{
				EventID: eventID, RunID: runID, Type: "workspace.snapshot.created",
				SchemaVersion: 1, Actor: journal.Actor{Kind: "user", ID: "actor-1"},
				OccurredAt: now, Data: snapRaw,
			}},
		},
	})
	if err == nil {
		t.Fatal("expected attachSnapshot upload failure while TOS is down")
	}
	state := conv.runs[runID]
	if !state.uploadFailure || !state.needsPublish() {
		t.Fatalf("expected uploadFailure=true and needsPublish=true, got uploadFailure=%v finished=%v", state.uploadFailure, state.finished)
	}
	if state.view.WorkspaceSnapshotID != "" {
		t.Fatalf("WorkspaceSnapshotID mutated prematurely before upload succeeded: %q", state.view.WorkspaceSnapshotID)
	}
	if conv.session.WorkspaceError != "workspace_snapshot_failed" {
		t.Fatalf("WorkspaceError cleared prematurely: %q", conv.session.WorkspaceError)
	}
	if conv.syncedSeq != 3 {
		t.Fatalf("syncedSeq advanced on failed upload: %d", conv.syncedSeq)
	}

	// Step 2: Recover TOS, but fail SQL updateSummary once to verify summaryFailure is also retried.
	blobs.SetFailure(false)
	failSummarySQL = true
	if err := rt.RetryUploads(context.Background()); err == nil {
		t.Fatal("expected RetryUploads to return error when SQL updateSummary fails")
	}
	if state.uploadFailure || !state.summaryFailure || !state.needsPublish() {
		t.Fatalf("expected uploadFailure=false summaryFailure=true needsPublish=true, got upload=%v summary=%v", state.uploadFailure, state.summaryFailure)
	}

	// Step 3: Recover SQL -> RetryUploads completes summary, advances log_seq, and restores hot-memory invariants.
	failSummarySQL = false
	if err := rt.RetryUploads(context.Background()); err != nil {
		t.Fatalf("RetryUploads failed after recovery: %v", err)
	}
	if state.uploadFailure || state.summaryFailure || state.needsPublish() {
		t.Fatalf("state still pending after RetryUploads: upload=%v summary=%v", state.uploadFailure, state.summaryFailure)
	}
	if conv.session.WorkspaceError != "" || conv.session.LatestSnapshotID != snapID || state.view.WorkspaceSnapshotID != snapID || state.view.SnapshotError != "" {
		t.Fatalf("session/view not updated: err=%q latest=%q viewSnap=%q viewErr=%q",
			conv.session.WorkspaceError, conv.session.LatestSnapshotID, state.view.WorkspaceSnapshotID, state.view.SnapshotError)
	}
	if conv.syncedSeq <= 3 || len(logSeqUpdates) == 0 || logSeqUpdates[len(logSeqUpdates)-1] <= 3 {
		t.Fatalf("expected log_seq to advance past 3, syncedSeq=%d updates=%v", conv.syncedSeq, logSeqUpdates)
	}
	// Verify remote TOS session.jsonl preserved original seq=3 run_finished and appended seq=4 workspace_snapshot_attached.
	remoteRecords, err := rt.Log.ReadRemote(context.Background(), spaceID, sessionID)
	if err != nil {
		t.Fatalf("ReadRemote failed: %v", err)
	}
	if len(remoteRecords) != 4 {
		t.Fatalf("remote records len=%d, want 4", len(remoteRecords))
	}
	var remoteFinished sessionlog.Finished
	if err := json.Unmarshal(remoteRecords[2], &remoteFinished); err != nil {
		t.Fatalf("unmarshal remote finished: %v", err)
	}
	if remoteFinished.WorkspaceSnapshot != nil || remoteFinished.SnapshotError != "workspace_snapshot_failed" {
		t.Fatalf("original seq=3 run_finished must remain immutable, got: %+v", remoteFinished)
	}
	var remoteAttached sessionlog.SnapshotAttached
	if err := json.Unmarshal(remoteRecords[3], &remoteAttached); err != nil {
		t.Fatalf("unmarshal remote snapshot_attached: %v", err)
	}
	if remoteAttached.Type != sessionlog.WorkspaceSnapshotAttached || remoteAttached.Seq != 4 || remoteAttached.WorkspaceSnapshot.ID != snapID {
		t.Fatalf("unexpected appended seq=4 record: %+v", remoteAttached)
	}
	// Verify hot-memory s.events received workspace.snapshot.created once.
	var snapEvents int
	for _, ev := range conv.events {
		if ev.EventID == eventID && ev.Type == "workspace.snapshot.created" {
			snapEvents++
		}
	}
	if snapEvents != 1 {
		t.Fatalf("expected 1 workspace.snapshot.created event in hot memory, got %d", snapEvents)
	}

	// Verify cold rehydration from append-only session.jsonl restores snapshot state and clears workspace error.
	coldConv := newConversation()
	if err := rt.rehydrate(coldConv, remoteRecords); err != nil {
		t.Fatalf("cold rehydrate failed: %v", err)
	}
	coldRun := coldConv.runs[runID]
	if coldConv.session.WorkspaceError != "" || coldConv.session.LatestSnapshotID != snapID {
		t.Fatalf("cold session mismatch: err=%q latest=%q", coldConv.session.WorkspaceError, coldConv.session.LatestSnapshotID)
	}
	if coldRun == nil || coldRun.view.WorkspaceSnapshotID != snapID || coldRun.view.SnapshotError != "" {
		t.Fatalf("cold run mismatch: %+v", coldRun)
	}
}

type failingWorkspaces struct{ err error }

func (f failingWorkspaces) With(context.Context, string, string, func(resource.WorkspaceDir) error) error {
	return f.err
}
func (f failingWorkspaces) Delete(context.Context, string, string) error { return nil }

func setupFinisherTestRuntime(t *testing.T, nodeID string, stub *coordStubDB) (*Runtime, string, string, string, *conversation) {
	t.Helper()
	rt, spaceID, sessionID, runID, conv := newCoordinationTestRuntime(t, nodeID, stub)
	actorID := uuid.NewString()
	conv.session.ActorID = actorID
	conv.runs[runID].view.ActorID = actorID
	blobs := fakes.NewBlobs()
	rt.Log = &sessionlog.Store{Root: t.TempDir(), Prefix: "prod", Blobs: blobs}
	rt.Recorder = &trace.Recorder{}
	rt.Objects = &Objects{Authorize: func(context.Context, string, string, bool) error { return nil }}
	now := time.Now().UTC().Truncate(time.Microsecond)
	created := sessionlog.Created{
		Header:    sessionlog.Header{Seq: 1, Type: sessionlog.SessionCreated, Role: "system"},
		SessionID: sessionID, SpaceID: spaceID, ActorID: actorID, AgentID: storage.NewShortID(), VersionID: storage.NewShortID(),
		EventID: uuid.NewString(), CreatedAt: now,
		Definition: sessionlog.Definition{Platform: "MASS", PlatformVersion: run.PlatformVersion},
	}
	accepted := sessionlog.Accepted{
		Header:     sessionlog.Header{Seq: 2, Type: sessionlog.RunAccepted, Role: "user", RunID: runID},
		AcceptedAt: now, ActorID: actorID, MessageID: uuid.NewString(), UserEventID: uuid.NewString(), EventID: uuid.NewString(),
		Message:   sessionlog.Message{Text: "check status"},
		Execution: sessionlog.Execution{Build: "test", ModelAttempts: 1},
	}
	if err := rt.Log.Save(context.Background(), spaceID, sessionID, nil, created, accepted); err != nil {
		t.Fatalf("save initial session log: %v", err)
	}
	if err := rt.Log.Upload(context.Background(), spaceID, sessionID); err != nil {
		t.Fatalf("upload initial session log: %v", err)
	}
	recs, err := rt.Log.ReadRemote(context.Background(), spaceID, sessionID)
	if err != nil {
		t.Fatalf("read session log: %v", err)
	}
	conv.records = recs
	conv.syncedSeq = int64(len(recs))
	return rt, spaceID, sessionID, runID, conv
}

func TestFinisherCleanStartupFailureDoesNotLockSession(t *testing.T) {
	ctx := context.Background()
	stub := &coordStubDB{
		queryHandler: func(query string, _ []driver.NamedValue) (driver.Rows, error) {
			if strings.Contains(query, "SELECT log_seq,title,updated_at FROM sessions") {
				return &coordRows{
					cols: []string{"log_seq", "title", "updated_at"},
					data: [][]driver.Value{{int64(2), nil, nil}},
				}, nil
			}
			return &coordRows{}, nil
		},
		execHandler: func(string, []driver.NamedValue) (driver.Result, error) {
			return driver.RowsAffected(1), nil
		},
	}

	rt, spaceID, sessionID, runID, conv := setupFinisherTestRuntime(t, "node-a", stub)
	conv.runs[runID].view.Status = "running"
	conv.runs[runID].view.OwnerID = "node-a"
	conv.runs[runID].view.OwnedLocally = true
	snap := conv.runs[runID].view.Snapshot

	finisher := &resource.Finisher{
		Scope:      rt.Cleanup,
		Content:    &resource.ContentStore{Repo: rt.Objects, Blobs: rt.Log.Blobs, Prefix: "prod", Inline: rt},
		Workspaces: failingWorkspaces{err: errors.New("should not be called for clean startup failure")},
		Timeout:    5 * time.Second,
	}

	// Simulate startup failure (CheckRun / Workspaces.Ensure / NewRunner failed: WorkspaceReady=false, WorkspaceDirty=false).
	detail := &run.FailureDetail{Source: "workspace_restore", Stage: "restore", Reason: "execution_failed", FailedAt: time.Now().UTC(), DurationMS: 1200}
	if err := finisher.Finish(ctx, snap, run.CleanupPlan{
		Outcome:        run.Outcome{Status: "failed", Error: "execution_failed", FailureDetail: detail},
		WorkspaceReady: false,
		WorkspaceDirty: false,
	}); err != nil {
		t.Fatalf("Finish failed: %v", err)
	}

	if conv.session.WorkspaceError != "" {
		t.Fatalf("clean startup failure must not lock session, got WorkspaceError=%q", conv.session.WorkspaceError)
	}
	if conv.runs[runID].view.SnapshotError != "" {
		t.Fatalf("clean startup failure must not set SnapshotError, got %q", conv.runs[runID].view.SnapshotError)
	}
	for _, ev := range conv.events {
		if ev.Type == "workspace.snapshot.failed" {
			t.Fatalf("unexpected workspace.snapshot.failed event for clean startup failure")
		}
	}

	// Verify next ordinary submission passes CheckWorkspaceSubmission without HTTP 409 (storage.ErrWorkspace).
	if err := run.CheckWorkspaceSubmission(conv.session.WorkspaceError, false); err != nil {
		t.Fatalf("expected subsequent normal submit allowed, got %v", err)
	}

	// Verify cold rehydration from session.jsonl preserves unlocked session and FailureDetail.
	remoteRecords, err := rt.Log.ReadRemote(ctx, spaceID, sessionID)
	if err != nil {
		t.Fatalf("ReadRemote failed: %v", err)
	}
	coldConv := newConversation()
	if err := rt.rehydrate(coldConv, remoteRecords); err != nil {
		t.Fatalf("cold rehydrate failed: %v", err)
	}
	if coldConv.session.WorkspaceError != "" {
		t.Fatalf("cold session unexpectedly locked: %q", coldConv.session.WorkspaceError)
	}
	var finishedRec sessionlog.Finished
	if err := json.Unmarshal(remoteRecords[len(remoteRecords)-1], &finishedRec); err != nil {
		t.Fatalf("unmarshal run_finished: %v", err)
	}
	if finishedRec.SnapshotError != "" || finishedRec.Failure == nil || finishedRec.Failure.Source != "workspace_restore" {
		t.Fatalf("unexpected run_finished record: %+v", finishedRec)
	}
}

func TestFinisherDirtyWorkspaceSnapshotFailureStillLocksSession(t *testing.T) {
	ctx := context.Background()
	stub := &coordStubDB{
		queryHandler: func(query string, _ []driver.NamedValue) (driver.Rows, error) {
			if strings.Contains(query, "SELECT log_seq,title,updated_at FROM sessions") {
				return &coordRows{
					cols: []string{"log_seq", "title", "updated_at"},
					data: [][]driver.Value{{int64(2), nil, nil}},
				}, nil
			}
			return &coordRows{}, nil
		},
		execHandler: func(string, []driver.NamedValue) (driver.Result, error) {
			return driver.RowsAffected(1), nil
		},
	}

	rt, _, _, runID, conv := setupFinisherTestRuntime(t, "node-a", stub)
	conv.runs[runID].view.Status = "running"
	conv.runs[runID].view.OwnerID = "node-a"
	conv.runs[runID].view.OwnedLocally = true
	snap := conv.runs[runID].view.Snapshot

	// Mark run workspace dirty as Env does before a mutating tool executes.
	if err := rt.MarkRunWorkspaceDirty(ctx, snap); err != nil {
		t.Fatalf("MarkRunWorkspaceDirty failed: %v", err)
	}
	if !conv.runs[runID].view.WorkspaceDirty {
		t.Fatal("expected in-memory view.WorkspaceDirty=true after MarkRunWorkspaceDirty")
	}

	finisher := &resource.Finisher{
		Scope:      rt.Cleanup,
		Content:    &resource.ContentStore{Repo: rt.Objects, Blobs: rt.Log.Blobs, Prefix: "prod", Inline: rt},
		Workspaces: failingWorkspaces{err: errors.New("disk full during tar")},
		Timeout:    5 * time.Second,
	}

	if err := finisher.Finish(ctx, snap, run.CleanupPlan{
		Outcome:        run.Outcome{Status: "failed", Error: "execution_failed"},
		WorkspaceReady: true,
	}); err != nil {
		t.Fatalf("Finish failed: %v", err)
	}

	if conv.session.WorkspaceError != run.WorkspaceSnapshotFailedError {
		t.Fatalf("dirty workspace save failure must lock session, got WorkspaceError=%q", conv.session.WorkspaceError)
	}
	if conv.runs[runID].view.SnapshotError != run.WorkspaceSnapshotFailedError {
		t.Fatalf("expected SnapshotError=%q, got %q", run.WorkspaceSnapshotFailedError, conv.runs[runID].view.SnapshotError)
	}
	if err := run.CheckWorkspaceSubmission(conv.session.WorkspaceError, false); !errors.Is(err, storage.ErrWorkspace) {
		t.Fatalf("expected subsequent normal submit blocked with ErrWorkspace (409), got %v", err)
	}
}

func TestRecoverStaleRespectsWorkspaceDirtyFlag(t *testing.T) {
	for _, tc := range []struct {
		name      string
		dirtyVal  int64
		wantError string
	}{
		{name: "clean_remote_crash_does_not_lock", dirtyVal: 0, wantError: ""},
		{name: "dirty_remote_crash_locks_session", dirtyVal: 1, wantError: run.WorkspaceSnapshotFailedError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			startedAt := time.Now().UTC().Add(-2 * time.Minute)
			stub := &coordStubDB{
				queryHandler: func(query string, _ []driver.NamedValue) (driver.Rows, error) {
					switch {
					case strings.Contains(query, "SELECT log_seq,title,updated_at FROM sessions"):
						return &coordRows{
							cols: []string{"log_seq", "title", "updated_at"},
							data: [][]driver.Value{{int64(2), nil, nil}},
						}, nil
					case strings.Contains(query, "SELECT started_at, workspace_dirty FROM runs"):
						return &coordRows{
							cols: []string{"started_at", "workspace_dirty"},
							data: [][]driver.Value{{startedAt, tc.dirtyVal}},
						}, nil
					default:
						return &coordRows{}, nil
					}
				},
				execHandler: func(string, []driver.NamedValue) (driver.Result, error) {
					return driver.RowsAffected(1), nil
				},
			}

			rt, _, _, runID, conv := setupFinisherTestRuntime(t, "node-b", stub)
			conv.runs[runID].view.Status = "running"
			conv.runs[runID].view.OwnerID = "node-a"
			snap := conv.runs[runID].view.Snapshot

			done, err := rt.RecoverStale(ctx, snap)
			if err != nil || done {
				t.Fatalf("RecoverStale got done=%v err=%v", done, err)
			}
			finisher := &resource.Finisher{
				Scope:      rt.Cleanup,
				Content:    &resource.ContentStore{Repo: rt.Objects, Blobs: rt.Log.Blobs, Prefix: "prod", Inline: rt},
				Workspaces: failingWorkspaces{err: errors.New("no local workspace on recovery node")},
				Timeout:    5 * time.Second,
			}
			if err := finisher.Finish(ctx, snap, run.CleanupPlan{
				Outcome:        run.Outcome{Status: "failed", Error: "interrupted"},
				WorkspaceReady: false,
				WorkspaceDirty: false,
			}); err != nil {
				t.Fatalf("Finish failed: %v", err)
			}
			if conv.session.WorkspaceError != tc.wantError {
				t.Fatalf("WorkspaceError = %q, want %q", conv.session.WorkspaceError, tc.wantError)
			}
		})
	}
}
