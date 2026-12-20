package archive

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/imalimin/mass/internal/adapter/mariadb"
	"github.com/imalimin/mass/internal/app/identity"
	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/domain/storage"
	"github.com/imalimin/mass/internal/journal"
	"github.com/imalimin/mass/internal/resource/sessionlog"
	"github.com/imalimin/mass/internal/transport/agui"
	"github.com/imalimin/mass/tests/fakes"
)

type perfTxStub struct {
	parent *perfStubDB
}

func (tx *perfTxStub) Commit() error {
	tx.parent.mu.Lock()
	tx.parent.commits++
	tx.parent.mu.Unlock()
	return nil
}

func (tx *perfTxStub) Rollback() error {
	tx.parent.mu.Lock()
	tx.parent.rollbacks++
	tx.parent.mu.Unlock()
	return nil
}

type perfStubDB struct {
	mu           sync.Mutex
	begins       int
	commits      int
	rollbacks    int
	queries      []coordQueryCall
	execs        []coordQueryCall
	queryHandler func(query string, args []driver.NamedValue) (driver.Rows, error)
	execHandler  func(query string, args []driver.NamedValue) (driver.Result, error)
}

func (s *perfStubDB) Connect(context.Context) (driver.Conn, error) { return s, nil }
func (s *perfStubDB) Driver() driver.Driver                        { return nil }
func (s *perfStubDB) Prepare(string) (driver.Stmt, error)          { return nil, errors.New("unused") }
func (s *perfStubDB) Close() error                                 { return nil }
func (s *perfStubDB) Begin() (driver.Tx, error) {
	return s.BeginTx(context.Background(), driver.TxOptions{})
}
func (s *perfStubDB) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	s.mu.Lock()
	s.begins++
	s.mu.Unlock()
	return &perfTxStub{parent: s}, nil
}

func (s *perfStubDB) QueryContext(_ context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	s.mu.Lock()
	s.queries = append(s.queries, coordQueryCall{query: query, args: append([]driver.NamedValue(nil), args...)})
	handler := s.queryHandler
	s.mu.Unlock()
	if handler != nil {
		return handler(query, args)
	}
	return &coordRows{}, nil
}

func (s *perfStubDB) ExecContext(_ context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	s.mu.Lock()
	s.execs = append(s.execs, coordQueryCall{query: query, args: append([]driver.NamedValue(nil), args...)})
	handler := s.execHandler
	s.mu.Unlock()
	if handler != nil {
		return handler(query, args)
	}
	return driver.RowsAffected(1), nil
}

func (s *perfStubDB) resetCounts() {
	s.mu.Lock()
	s.begins = 0
	s.commits = 0
	s.rollbacks = 0
	s.queries = nil
	s.execs = nil
	s.mu.Unlock()
}

type countingBlobs struct {
	*fakes.Blobs
	mu        sync.Mutex
	sizeCalls int
	appends   int
}

func (b *countingBlobs) Size(ctx context.Context, key string) (int64, error) {
	b.mu.Lock()
	b.sizeCalls++
	b.mu.Unlock()
	return b.Blobs.Size(ctx, key)
}

func (b *countingBlobs) Append(ctx context.Context, key string, offset int64, data []byte, media string) (int64, error) {
	b.mu.Lock()
	b.appends++
	b.mu.Unlock()
	return b.Blobs.Append(ctx, key, offset, data, media)
}

func TestAcceptSessionRunSingleCommitAndAtomicDB(t *testing.T) {
	ctx := context.Background()
	spaceID := storage.NewShortID()
	sessionID := storage.NewShortID()
	agentID := storage.NewShortID()
	versionID := uuid.NewString()
	actorID := uuid.NewString()
	runID := storage.NewShortID()
	reqKey := "start-key-1"
	reqDigest := strings.Repeat("a", 64)

	var storedSessionID string
	var storedDigest string

	stub := &perfStubDB{}
	stub.queryHandler = func(query string, _ []driver.NamedValue) (driver.Rows, error) {
		switch {
		case strings.Contains(query, "SELECT DATABASE()"):
			return &coordRows{cols: []string{"db"}, data: [][]driver.Value{{"mass_test"}}}, nil
		case strings.Contains(query, "SELECT id FROM spaces"):
			return &coordRows{cols: []string{"id"}, data: [][]driver.Value{{spaceID}}}, nil
		case strings.Contains(query, "SELECT is_owner FROM space_members"):
			return &coordRows{cols: []string{"is_owner"}, data: [][]driver.Value{{true}}}, nil
		case strings.Contains(query, "SELECT id,request_digest FROM sessions"):
			if storedSessionID == "" {
				return &coordRows{cols: []string{"id", "request_digest"}}, nil
			}
			return &coordRows{cols: []string{"id", "request_digest"}, data: [][]driver.Value{{storedSessionID, storedDigest}}}, nil
		case strings.Contains(query, "SELECT log_seq,title,updated_at FROM sessions"):
			return &coordRows{cols: []string{"log_seq", "title", "updated_at"}, data: [][]driver.Value{{int64(2), "Hello combined", nil}}}, nil
		case strings.Contains(query, "SELECT status FROM runs"):
			return &coordRows{cols: []string{"status"}, data: [][]driver.Value{{"queued"}}}, nil
		default:
			return &coordRows{}, nil
		}
	}
	stub.execHandler = func(query string, args []driver.NamedValue) (driver.Result, error) {
		if strings.Contains(query, "INSERT INTO sessions") {
			storedSessionID = args[0].Value.(string)
			storedDigest = args[7].Value.(string)
		}
		return driver.RowsAffected(1), nil
	}

	sqlDB := sql.OpenDB(stub)
	defer sqlDB.Close()
	store := &mariadb.Store{DB: sqlDB}
	blobs := &countingBlobs{Blobs: fakes.NewBlobs()}
	rt := &Runtime{
		DB:   store,
		Log:  &sessionlog.Store{Root: t.TempDir(), Prefix: "mass", Blobs: blobs},
		Live: &agui.Live{},
	}

	def := run.Definition{
		AgentID: agentID, VersionID: versionID, Instructions: "You are helpful.",
		Model:          run.ModelConfig{ID: uuid.NewString(), Provider: "ark", ModelID: "ep-1"},
		MaxInputTokens: 4096, OutputTokens: 1024, MaxSteps: 8, TimeoutSeconds: 60,
	}
	defRaw, _ := json.Marshal(def)
	defObjID := uuid.NewString()
	defRef := rt.remember(spaceID, defObjID, "session.definition", defRaw)
	defRef.Role = "definition"

	msgText := "Hello combined world"
	msgObjID := uuid.NewString()
	msgRef := rt.remember(spaceID, msgObjID, "user.message", []byte(msgText))
	msgRef.Role = "content"

	now := time.Now().UTC().Truncate(time.Microsecond)
	sessionEvent := journal.New(actorID, "session.created", "", journal.SessionData{
		DefinitionRef: &defRef, DefinitionID: agentID, VersionID: versionID, Interactive: true, InteractionTimeoutSeconds: 7200,
	}, defRef)
	sessionEvent.OccurredAt = now
	msgEvent := journal.New(actorID, "user.message.accepted", "", journal.UserMessageData{
		ID: uuid.NewString(), ContentID: msgObjID, Attachments: []run.Attachment{},
	}, msgRef)
	msgEvent.OccurredAt = now
	snap := run.Snapshot{
		ID: runID, SpaceID: spaceID, SessionID: sessionID, ActorID: actorID,
		DefinitionRef: defRef, UserEventID: msgEvent.EventID,
		Definition: run.Definition{AgentID: agentID, VersionID: versionID, Model: def.Model, MaxSteps: 8, TimeoutSeconds: 60},
		Profile:    "mass-agui-v1", MapperVersion: 1, ParserVersion: 1, Interactive: true, InteractionTimeoutSeconds: 7200, CreatedAt: now,
	}
	runEvent := journal.New(actorID, "run.created", runID, journal.RunData{Snapshot: &snap})
	runEvent.CausationID = msgEvent.EventID
	runEvent.OccurredAt = now

	batch, err := journal.Prepare(actorID, journal.Request{
		SpaceID: spaceID, SessionID: sessionID, AppendKey: uuid.NewString(),
		Events: []journal.Proposed{sessionEvent, msgEvent, runEvent},
	})
	if err != nil {
		t.Fatalf("Prepare batch: %v", err)
	}

	// Failure case: TOS failure must leave MariaDB untouched.
	blobs.SetFailure(true)
	if _, _, err := rt.AcceptSessionRun(ctx, actorID, spaceID, reqKey, reqDigest, batch); err == nil {
		t.Fatal("expected AcceptSessionRun to fail when TOS is unavailable")
	}
	if storedSessionID != "" {
		t.Fatalf("MariaDB should not be written when TOS upload fails, got session=%q", storedSessionID)
	}

	// Re-store inline objects (cleaned up by defer on failed call) and succeed.
	blobs.SetFailure(false)
	rt.remember(spaceID, defObjID, "session.definition", defRaw)
	rt.remember(spaceID, msgObjID, "user.message", []byte(msgText))
	blobs.mu.Lock()
	blobs.sizeCalls, blobs.appends = 0, 0
	blobs.mu.Unlock()
	stub.resetCounts()

	sess, view, err := rt.AcceptSessionRun(ctx, actorID, spaceID, reqKey, reqDigest, batch)
	if err != nil {
		t.Fatalf("AcceptSessionRun failed: %v", err)
	}
	if sess.ID != sessionID || view.ID != runID || view.Status != "queued" || !view.OwnedLocally {
		t.Fatalf("unexpected start result: sess=%+v view=%+v", sess, view)
	}
	if sess.Title != "Hello combined w" {
		t.Fatalf("expected auto-derived 16-rune title, got %q", sess.Title)
	}
	blobs.mu.Lock()
	sizeCalls, appendCalls := blobs.sizeCalls, blobs.appends
	blobs.mu.Unlock()
	if sizeCalls != 0 || appendCalls != 1 {
		t.Fatalf("expected 0 HeadObject and 1 AppendObject, got size=%d append=%d", sizeCalls, appendCalls)
	}
	// Verify DB wrote INSERT sessions + INSERT runs atomically without UPDATE title.
	stub.mu.Lock()
	var sawInsertSessions, sawInsertRuns, sawUpdateTitle bool
	for _, ex := range stub.execs {
		if strings.Contains(ex.query, "INSERT INTO sessions") {
			sawInsertSessions = true
		}
		if strings.Contains(ex.query, "INSERT INTO runs") {
			sawInsertRuns = true
		}
		if strings.Contains(ex.query, "UPDATE sessions SET title=") {
			sawUpdateTitle = true
		}
	}
	stub.mu.Unlock()
	if !sawInsertSessions || !sawInsertRuns || sawUpdateTitle {
		t.Fatalf("unexpected SQL execs: sessions=%v runs=%v updateTitle=%v", sawInsertSessions, sawInsertRuns, sawUpdateTitle)
	}

	// Verify cold rehydration from remote session.jsonl restores both records cleanly.
	remoteRecs, err := rt.Log.ReadRemote(ctx, spaceID, sessionID)
	if err != nil || len(remoteRecs) != 2 {
		t.Fatalf("ReadRemote len=%d err=%v, want 2", len(remoteRecs), err)
	}
	cold := newConversation()
	if err := rt.rehydrate(cold, remoteRecs); err != nil {
		t.Fatalf("cold rehydrate: %v", err)
	}
	if cold.session.ID != sessionID || cold.session.Title != "Hello combined w" || cold.runs[runID] == nil {
		t.Fatalf("cold state mismatch: session=%+v runs=%+v", cold.session, cold.runs)
	}

	// Idempotent retry with same key+digest must return existing session+run without another TOS upload.
	sess2, view2, err := rt.AcceptSessionRun(ctx, actorID, spaceID, reqKey, reqDigest, batch)
	if err != nil {
		t.Fatalf("idempotent retry failed: %v", err)
	}
	if sess2.ID != sessionID || view2.ID != runID {
		t.Fatalf("idempotent mismatch: got (%s,%s), want (%s,%s)", sess2.ID, view2.ID, sessionID, runID)
	}
	blobs.mu.Lock()
	appendCallsAfterRetry := blobs.appends
	blobs.mu.Unlock()
	if appendCallsAfterRetry != 1 {
		t.Fatalf("idempotent retry should not upload again, appends=%d", appendCallsAfterRetry)
	}
}

func TestCheckRunSkipsRedundantLookupsAndPrefetchesSecret(t *testing.T) {
	ctx := context.Background()
	modelEnabled := true
	modelID := uuid.NewString()
	spaceID := storage.NewShortID()
	sessionID := storage.NewShortID()
	runID := storage.NewShortID()
	actorID := uuid.NewString()

	stub := &perfStubDB{}
	stub.queryHandler = func(query string, _ []driver.NamedValue) (driver.Rows, error) {
		switch {
		case strings.Contains(query, "SELECT DATABASE()"):
			return &coordRows{cols: []string{"db"}, data: [][]driver.Value{{"mass_test"}}}, nil
		case strings.Contains(query, "GET_LOCK") || strings.Contains(query, "RELEASE_LOCK"):
			return &coordRows{cols: []string{"ok"}, data: [][]driver.Value{{int64(1)}}}, nil
		case strings.Contains(query, "SELECT log_seq,title,updated_at FROM sessions"):
			return &coordRows{cols: []string{"log_seq", "title", "updated_at"}, data: [][]driver.Value{{int64(2), nil, nil}}}, nil
		case strings.Contains(query, "SELECT id FROM spaces"):
			return &coordRows{cols: []string{"id"}, data: [][]driver.Value{{spaceID}}}, nil
		case strings.Contains(query, "SELECT is_owner FROM space_members"):
			return &coordRows{cols: []string{"is_owner"}, data: [][]driver.Value{{true}}}, nil
		case strings.Contains(query, "FROM model_configs"):
			return &coordRows{
				cols: []string{"id", "base_url", "secret_binding_id", "key_id", "ciphertext", "revision", "enabled"},
				data: [][]driver.Value{{modelID, "https://ark.example/v3", modelID, "k1", []byte("encrypted"), int64(3), modelEnabled}},
			}, nil
		default:
			return &coordRows{}, nil
		}
	}

	sqlDB := sql.OpenDB(stub)
	defer sqlDB.Close()
	store := &mariadb.Store{DB: sqlDB}
	lease, err := store.OpenRuntimeNode(ctx, "node-a", slog.Default())
	if err != nil {
		// OpenRuntimeNode expects non-nil logger; fallback via helper.
		t.Fatalf("unexpected error: %v", err)
	}
	defer lease.Close()

	conv := newConversation()
	conv.loaded, conv.persisted, conv.syncedSeq = true, true, 2
	conv.session = run.Session{ID: sessionID, SpaceID: spaceID}
	snap := run.Snapshot{
		ID: runID, SpaceID: spaceID, SessionID: sessionID, ActorID: actorID,
		Definition: run.Definition{Model: run.ModelConfig{ID: modelID}},
		CreatedAt:  time.Now().UTC(),
	}
	conv.runs[runID] = &runState{view: run.View{Snapshot: snap, Status: "queued"}}
	rt := &Runtime{DB: store, Lease: lease}
	rt.sessions.Store(spaceID+"/"+sessionID, conv)

	if _, err := rt.Claim(ctx, snap); err != nil {
		t.Fatalf("Claim failed: %v", err)
	}

	// Reset query log right before CheckRun.
	stub.resetCounts()
	if err := rt.CheckRun(ctx, snap); err != nil {
		t.Fatalf("CheckRun failed: %v", err)
	}
	stub.mu.Lock()
	for _, q := range stub.queries {
		if strings.Contains(q.query, "SELECT log_seq") {
			t.Fatalf("fresh CheckRun should not re-query sessions.log_seq: %s", q.query)
		}
		if strings.Contains(q.query, "SELECT status,COALESCE(owner_node_id") {
			t.Fatalf("fresh CheckRun should not re-query runs status/owner: %s", q.query)
		}
	}
	stub.mu.Unlock()

	prefetched, ok := rt.TakePrefetchedModel(runID)
	if !ok || prefetched.ID != modelID || string(prefetched.Ciphertext) != "encrypted" || prefetched.Revision != 3 {
		t.Fatalf("unexpected prefetched model: ok=%v model=%+v", ok, prefetched)
	}
	if _, ok := rt.TakePrefetchedModel(runID); ok {
		t.Fatal("TakePrefetchedModel must be one-shot")
	}

	// Disabled model must still return identity.ErrCapability and not store prefetched secret.
	modelEnabled = false
	if err := rt.CheckRun(ctx, snap); !errors.Is(err, identity.ErrCapability) {
		t.Fatalf("expected identity.ErrCapability for disabled model, got %v", err)
	}
	if _, ok := rt.TakePrefetchedModel(runID); ok {
		t.Fatal("disabled model must not populate prefetched cache")
	}
}

func TestScheduleStepProgressAsyncAndActiveRunZeroLogSeq(t *testing.T) {
	ctx := context.Background()
	upsertCh := make(chan string, 4)

	stub := &perfStubDB{}
	stub.queryHandler = func(query string, _ []driver.NamedValue) (driver.Rows, error) {
		if strings.Contains(query, "SELECT DATABASE()") {
			return &coordRows{cols: []string{"db"}, data: [][]driver.Value{{"mass_test"}}}, nil
		}
		return &coordRows{}, nil
	}
	stub.execHandler = func(query string, _ []driver.NamedValue) (driver.Result, error) {
		if strings.Contains(query, "INSERT INTO run_progress") {
			select {
			case upsertCh <- query:
			default:
			}
		}
		return driver.RowsAffected(1), nil
	}

	sqlDB := sql.OpenDB(stub)
	defer sqlDB.Close()
	store := &mariadb.Store{DB: sqlDB}

	spaceID := storage.NewShortID()
	sessionID := storage.NewShortID()
	runID := storage.NewShortID()
	actorID := uuid.NewString()

	conv := newConversation()
	conv.loaded, conv.persisted, conv.syncedSeq = true, true, 2
	conv.active = runID
	conv.session = run.Session{ID: sessionID, SpaceID: spaceID, ActorID: actorID}
	snap := run.Snapshot{
		ID: runID, SpaceID: spaceID, SessionID: sessionID, ActorID: actorID,
		Profile: "mass-agui-v1", MapperVersion: 1, ParserVersion: 1, CreatedAt: time.Now().UTC(),
	}
	conv.runs[runID] = &runState{view: run.View{Snapshot: snap, Status: "running", OwnedLocally: true}}
	conv.append(journal.New(actorID, "run.started", runID, journal.StartData{}))

	rt := &Runtime{DB: store, Live: &agui.Live{}}
	rt.sessions.Store(spaceID+"/"+sessionID, conv)
	stub.resetCounts()

	// 1. activeRun hot path ReadEvents + non-persistent AppendEvents must do 0 DB queries.
	active := &activeRun{Runtime: rt, snapshot: snap}
	if _, err := active.ReadEvents(ctx, actorID, spaceID, sessionID, 0, nil, 100); err != nil {
		t.Fatalf("activeRun.ReadEvents: %v", err)
	}
	attemptID := uuid.NewString()
	attemptEv := journal.New(actorID, "model.attempt.started", runID, journal.AttemptData{
		ID: attemptID, MessageID: uuid.NewString(), ProjectionEventID: uuid.NewString(), Purpose: "task", Source: "ark",
	})
	attemptEv.OperationID = attemptID
	batch, err := journal.Prepare(actorID, journal.Request{
		SpaceID: spaceID, SessionID: sessionID, AppendKey: uuid.NewString(), Events: []journal.Proposed{attemptEv},
	})
	if err != nil {
		t.Fatalf("Prepare attempt batch: %v", err)
	}
	if _, err := active.AppendEvents(ctx, actorID, batch); err != nil {
		t.Fatalf("activeRun.AppendEvents: %v", err)
	}
	stub.mu.Lock()
	queryCount := len(stub.queries)
	stub.mu.Unlock()
	if queryCount != 0 {
		t.Fatalf("activeRun hot path should issue 0 DB queries, got %d: %+v", queryCount, stub.queries)
	}

	// 2. Async coalesced ScheduleStepProgress must write run_progress with 0 DB read queries.
	rt.ScheduleStepProgress(actorID, spaceID, sessionID, runID)
	rt.ScheduleStepProgress(actorID, spaceID, sessionID, runID)
	select {
	case q := <-upsertCh:
		if !strings.Contains(q, "r.status IN ('queued', 'running')") {
			t.Fatalf("UpsertRunProgress missing active-status guard: %s", q)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for async UpsertRunProgress")
	}
	stub.mu.Lock()
	readQueries := len(stub.queries)
	stub.mu.Unlock()
	if readQueries != 0 {
		t.Fatalf("local step progress projection should issue 0 DB read queries, got %d", readQueries)
	}

	// 3. deleteRunProgress stops future syncs cleanly without deadlock.
	rt.deleteRunProgress(ctx, runID)
}
