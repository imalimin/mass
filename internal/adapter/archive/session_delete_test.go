package archive

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/imalimin/mass/internal/adapter/mariadb"
	"github.com/imalimin/mass/internal/app/identity"
	"github.com/imalimin/mass/internal/diagnostic"
	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/domain/storage"
	"github.com/imalimin/mass/internal/resource"
	"github.com/imalimin/mass/internal/resource/sessionlog"
)

type deleteStubSession struct {
	actorID         string
	agentID         string
	kind            string
	hide            bool
	parentSessionID string
}

type deleteStubRun struct {
	sessionID string
	status    string
}

type deleteStubDB struct {
	spaceID    string
	owners     map[string]bool
	sessions   map[string]deleteStubSession
	runs       map[string]deleteStubRun
	execLog    []string
	committed  bool
	rolledBack bool
}

func (s *deleteStubDB) Connect(context.Context) (driver.Conn, error) { return s, nil }
func (s *deleteStubDB) Driver() driver.Driver                        { return nil }
func (s *deleteStubDB) Prepare(string) (driver.Stmt, error)          { return nil, errors.New("unused") }
func (s *deleteStubDB) Close() error                                 { return nil }
func (s *deleteStubDB) Begin() (driver.Tx, error)                    { return &deleteStubTx{db: s}, nil }
func (s *deleteStubDB) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	return &deleteStubTx{db: s}, nil
}

type deleteStubTx struct{ db *deleteStubDB }

func (t *deleteStubTx) Commit() error {
	t.db.committed = true
	return nil
}

func (t *deleteStubTx) Rollback() error {
	if !t.db.committed {
		t.db.rolledBack = true
	}
	return nil
}

func (s *deleteStubDB) QueryContext(_ context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	switch {
	case strings.Contains(query, "FROM space_members"):
		userID := args[1].Value.(string)
		isOwner, ok := s.owners[userID]
		if !ok {
			return &stubRows{cols: []string{"is_owner"}}, nil
		}
		return &stubRows{cols: []string{"is_owner"}, rows: [][]driver.Value{{isOwner}}}, nil

	case strings.Contains(query, "SELECT actor_id, hide, kind, COALESCE(parent_session_id,'') FROM sessions"):
		id := args[1].Value.(string)
		rec, ok := s.sessions[id]
		if !ok {
			return &stubRows{cols: []string{"actor_id", "hide", "kind", "parent_session_id"}}, nil
		}
		return &stubRows{
			cols: []string{"actor_id", "hide", "kind", "parent_session_id"},
			rows: [][]driver.Value{{rec.actorID, rec.hide, rec.kind, rec.parentSessionID}},
		}, nil

	case strings.Contains(query, "SELECT actor_id, agent_id, kind, hide FROM sessions"):
		id := args[1].Value.(string)
		rec, ok := s.sessions[id]
		if !ok {
			return &stubRows{cols: []string{"actor_id", "agent_id", "kind", "hide"}}, nil
		}
		return &stubRows{
			cols: []string{"actor_id", "agent_id", "kind", "hide"},
			rows: [][]driver.Value{{rec.actorID, rec.agentID, rec.kind, rec.hide}},
		}, nil

	case strings.Contains(query, "SELECT id FROM sessions WHERE space_id=? AND parent_session_id=?"):
		parentID := args[1].Value.(string)
		var childIDs []string
		for id, rec := range s.sessions {
			if rec.parentSessionID == parentID {
				childIDs = append(childIDs, id)
			}
		}
		slices.Sort(childIDs)
		rows := make([][]driver.Value, 0, len(childIDs))
		for _, cid := range childIDs {
			rows = append(rows, []driver.Value{cid})
		}
		return &stubRows{cols: []string{"id"}, rows: rows}, nil

	case strings.Contains(query, "SELECT 1 FROM runs WHERE session_id IN"):
		allowed := map[string]struct{}{}
		for _, a := range args {
			allowed[a.Value.(string)] = struct{}{}
		}
		for _, r := range s.runs {
			if _, ok := allowed[r.sessionID]; ok && (r.status == "queued" || r.status == "running") {
				return &stubRows{cols: []string{"1"}, rows: [][]driver.Value{{int64(1)}}}, nil
			}
		}
		return &stubRows{cols: []string{"1"}}, nil
	}
	return nil, errors.New("unexpected query: " + query)
}

func (s *deleteStubDB) ExecContext(_ context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	s.execLog = append(s.execLog, query)
	return driver.RowsAffected(1), nil
}

type recordingPrefixBlobStore struct {
	deletedPrefixes  []string
	minDeadlineLeft  time.Duration
	deletePrefixErr  error
}

func (*recordingPrefixBlobStore) PutNew(context.Context, string, io.Reader, int64, string) (storage.BlobInfo, error) {
	return storage.BlobInfo{}, nil
}
func (*recordingPrefixBlobStore) Overwrite(context.Context, string, io.Reader, int64, string) (storage.BlobInfo, error) {
	return storage.BlobInfo{}, nil
}
func (*recordingPrefixBlobStore) Open(context.Context, string, string) (io.ReadCloser, error) {
	return nil, storage.ErrBlobNotFound
}
func (*recordingPrefixBlobStore) URI(key string) string  { return "tos://bucket/" + key }
func (*recordingPrefixBlobStore) Check(context.Context) error { return nil }
func (b *recordingPrefixBlobStore) DeletePrefix(ctx context.Context, prefix string) error {
	b.deletedPrefixes = append(b.deletedPrefixes, prefix)
	if dl, ok := ctx.Deadline(); ok {
		left := time.Until(dl)
		if b.minDeadlineLeft == 0 || left < b.minDeadlineLeft {
			b.minDeadlineLeft = left
		}
	}
	return b.deletePrefixErr
}

func TestDeleteRuntimeSessionCompanionFullResetAndCleanup(t *testing.T) {
	const (
		spaceID   = "4lca4gankkuxip2p"
		actorID   = "22222222-2222-2222-2222-222222222222"
		agentID   = "ag22222222222222"
		primaryID = "cp22222222222222"
		ep1ID     = "ep22222222222222"
		ep2ID     = "ep33333333333333"
	)

	stub := &deleteStubDB{
		spaceID: spaceID,
		owners:  map[string]bool{actorID: true},
		sessions: map[string]deleteStubSession{
			primaryID: {actorID: actorID, agentID: agentID, kind: run.SessionKindCompanionPrimary},
			ep1ID:     {actorID: actorID, agentID: agentID, kind: run.SessionKindBackgroundEpisode, hide: true, parentSessionID: primaryID},
			ep2ID:     {actorID: actorID, agentID: agentID, kind: run.SessionKindBackgroundEpisode, hide: true, parentSessionID: primaryID},
		},
		runs: map[string]deleteStubRun{
			"r1": {sessionID: primaryID, status: "waiting_input"},
			"r2": {sessionID: ep1ID, status: "completed"},
		},
	}

	blobs := &recordingPrefixBlobStore{}
	sessionsRoot := t.TempDir()
	logStore := &sessionlog.Store{Root: sessionsRoot, Prefix: "prod", Blobs: blobs}
	diagStore := diagnostic.NewStore(sessionsRoot, "prod", nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	knowStore := &resource.KnowledgeStore{Prefix: "prod", Blobs: blobs}

	// Seed local session and diagnostic files for primary + child episodes.
	for _, sid := range []string{primaryID, ep1ID, ep2ID} {
		dir := filepath.Join(sessionsRoot, "prod", spaceID, "sessions", sid)
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "session.jsonl"), []byte("{}\n"), 0600); err != nil {
			t.Fatal(err)
		}
		diagStore.Write(spaceID, sid, "r1", "info", "test.event", "hello")
	}

	rt := &Runtime{
		DB:            &mariadb.Store{DB: sql.OpenDB(stub)},
		Log:           logStore,
		Knowledge:     knowStore,
		DiagnosticLog: diagStore,
	}
	t.Cleanup(func() { _ = rt.DB.DB.Close() })

	// Seed in-memory session cache & memoryDirty entries.
	cached := newConversation()
	cached.loaded = true
	cached.inlineKeys = map[string]struct{}{spaceID + "/obj1": {}}
	rt.inline.Store(spaceID+"/obj1", inline{raw: []byte("abc")})
	rt.sessions.Store(spaceID+"/"+primaryID, cached)
	rt.memoryDirty.Store(primaryID, "sha-1")

	deleted, err := rt.DeleteRuntimeSession(context.Background(), actorID, spaceID, primaryID)
	if err != nil {
		t.Fatalf("DeleteRuntimeSession failed: %v", err)
	}
	wantIDs := []string{primaryID, ep1ID, ep2ID}
	if !slices.Equal(deleted, wantIDs) {
		t.Fatalf("deleted = %v, want %v", deleted, wantIDs)
	}
	if !stub.committed {
		t.Fatalf("expected DB transaction to commit")
	}

	// Verify companion_policies, cooldowns, digests, schedules, watchers, webhooks, deliveries were all deleted.
	joinedExec := strings.Join(stub.execLog, "\n")
	for _, table := range []string{
		"DELETE FROM runs WHERE session_id IN",
		"DELETE FROM sessions WHERE space_id=? AND id IN",
		"DELETE FROM companion_pending_deliveries",
		"DELETE FROM companion_schedules",
		"DELETE FROM companion_watchers",
		"DELETE FROM companion_webhooks",
		"DELETE FROM runs WHERE session_id=?",
		"DELETE FROM sessions WHERE space_id=? AND id=?",
		"DELETE FROM companion_digest_items",
		"DELETE FROM companion_topic_cooldowns",
		"DELETE FROM companion_policies",
	} {
		if !strings.Contains(joinedExec, table) {
			t.Fatalf("missing expected DELETE statement %q in:\n%s", table, joinedExec)
		}
	}

	// Verify caches evicted and local directories removed.
	if _, ok := rt.sessions.Load(spaceID + "/" + primaryID); ok {
		t.Fatalf("session cache entry was not evicted")
	}
	if _, ok := rt.inline.Load(spaceID + "/obj1"); ok {
		t.Fatalf("owned inline payload was not evicted")
	}
	if _, ok := rt.memoryDirty.Load(primaryID); ok {
		t.Fatalf("memoryDirty entry was not evicted")
	}
	for _, sid := range wantIDs {
		dir := filepath.Join(sessionsRoot, "prod", spaceID, "sessions", sid)
		if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("local session dir %s still exists (err=%v)", dir, err)
		}
	}

	// Verify TOS prefix deletions ran for primary and every child episode with generous timeout.
	wantPrefixes := []string{
		"prod/" + spaceID + "/sessions/" + primaryID + "/",
		"prod/" + spaceID + "/sessions/" + ep1ID + "/",
		"prod/" + spaceID + "/sessions/" + ep2ID + "/",
	}
	if !slices.Equal(blobs.deletedPrefixes, wantPrefixes) {
		t.Fatalf("deletedPrefixes = %v, want %v", blobs.deletedPrefixes, wantPrefixes)
	}
	if blobs.minDeadlineLeft < 4*time.Minute {
		t.Fatalf("TOS cleanup timeout too short: %v, want >= 4m", blobs.minDeadlineLeft)
	}
}

func TestDeleteRuntimeSessionStandardPreservesCompanionPolicies(t *testing.T) {
	const (
		spaceID = "4lca4gankkuxip2p"
		actorID = "22222222-2222-2222-2222-222222222222"
		agentID = "ag22222222222222"
		stdID   = "ss22222222222222"
	)

	stub := &deleteStubDB{
		spaceID: spaceID,
		owners:  map[string]bool{actorID: true},
		sessions: map[string]deleteStubSession{
			stdID: {actorID: actorID, agentID: agentID, kind: run.SessionKindStandard},
		},
	}
	blobs := &recordingPrefixBlobStore{}
	rt := &Runtime{
		DB:  &mariadb.Store{DB: sql.OpenDB(stub)},
		Log: &sessionlog.Store{Root: t.TempDir(), Prefix: "", Blobs: blobs},
	}
	t.Cleanup(func() { _ = rt.DB.DB.Close() })

	deleted, err := rt.DeleteRuntimeSession(context.Background(), actorID, spaceID, stdID)
	if err != nil {
		t.Fatalf("DeleteRuntimeSession failed: %v", err)
	}
	if !slices.Equal(deleted, []string{stdID}) {
		t.Fatalf("deleted = %v, want [%s]", deleted, stdID)
	}
	joined := strings.Join(stub.execLog, "\n")
	if strings.Contains(joined, "companion_policies") {
		t.Fatalf("deleting standard session must not delete companion_policies")
	}
	if !slices.Equal(blobs.deletedPrefixes, []string{spaceID + "/sessions/" + stdID + "/"}) {
		t.Fatalf("deletedPrefixes = %v", blobs.deletedPrefixes)
	}
}

func TestDeleteRuntimeSessionGuardsActiveRunsAndAuthorization(t *testing.T) {
	const (
		spaceID   = "4lca4gankkuxip2p"
		actorA    = "22222222-2222-2222-2222-222222222222"
		actorB    = "33333333-3333-3333-3333-333333333333"
		agentID   = "ag22222222222222"
		primaryID = "cp22222222222222"
		epID      = "ep22222222222222"
	)

	t.Run("rejects active child episode run with ErrActive and zero side effects", func(t *testing.T) {
		stub := &deleteStubDB{
			spaceID: spaceID,
			owners:  map[string]bool{actorA: true},
			sessions: map[string]deleteStubSession{
				primaryID: {actorID: actorA, agentID: agentID, kind: run.SessionKindCompanionPrimary},
				epID:      {actorID: actorA, agentID: agentID, kind: run.SessionKindBackgroundEpisode, hide: true, parentSessionID: primaryID},
			},
			runs: map[string]deleteStubRun{
				"r-active": {sessionID: epID, status: "running"},
			},
		}
		blobs := &recordingPrefixBlobStore{}
		rt := &Runtime{
			DB:  &mariadb.Store{DB: sql.OpenDB(stub)},
			Log: &sessionlog.Store{Root: t.TempDir(), Blobs: blobs},
		}
		t.Cleanup(func() { _ = rt.DB.DB.Close() })

		_, err := rt.DeleteRuntimeSession(context.Background(), actorA, spaceID, primaryID)
		if !errors.Is(err, storage.ErrActive) {
			t.Fatalf("err = %v, want storage.ErrActive", err)
		}
		if stub.committed || len(stub.execLog) != 0 || len(blobs.deletedPrefixes) != 0 {
			t.Fatalf("active run delete must have zero side effects: committed=%v execs=%d prefixes=%d",
				stub.committed, len(stub.execLog), len(blobs.deletedPrefixes))
		}
	})

	t.Run("rejects non-owner with ErrNotFound and hidden session with ErrForbidden", func(t *testing.T) {
		stub := &deleteStubDB{
			spaceID: spaceID,
			owners:  map[string]bool{actorA: false, actorB: false},
			sessions: map[string]deleteStubSession{
				primaryID: {actorID: actorA, agentID: agentID, kind: run.SessionKindCompanionPrimary},
				epID:      {actorID: actorA, agentID: agentID, kind: run.SessionKindBackgroundEpisode, hide: true, parentSessionID: primaryID},
			},
		}
		rt := &Runtime{DB: &mariadb.Store{DB: sql.OpenDB(stub)}}
		t.Cleanup(func() { _ = rt.DB.DB.Close() })

		if _, err := rt.DeleteRuntimeSession(context.Background(), actorB, spaceID, primaryID); !errors.Is(err, identity.ErrNotFound) {
			t.Fatalf("non-owner delete err = %v, want identity.ErrNotFound", err)
		}
		if _, err := rt.DeleteRuntimeSession(context.Background(), actorA, spaceID, epID); !errors.Is(err, identity.ErrForbidden) {
			t.Fatalf("hidden session delete err = %v, want identity.ErrForbidden", err)
		}
	})
}
