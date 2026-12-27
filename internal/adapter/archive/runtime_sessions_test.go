package archive

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/imalimin/mass/internal/adapter/mariadb"
	"github.com/imalimin/mass/internal/app/identity"
	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/domain/storage"
	"github.com/imalimin/mass/internal/resource/sessionlog"
)

type failingBlobReader struct {
	storage.BlobStore
	opens atomic.Int32
}

func (b *failingBlobReader) Open(context.Context, string, string) (io.ReadCloser, error) {
	b.opens.Add(1)
	return nil, errors.New("unexpected TOS Open during RuntimeSessions")
}

type listSessionsStubDB struct {
	queries   atomic.Int32
	lastQuery string
	lastArgs  []driver.NamedValue
	rows      [][]driver.Value
}

func (s *listSessionsStubDB) Connect(context.Context) (driver.Conn, error) { return s, nil }
func (s *listSessionsStubDB) Driver() driver.Driver                        { return nil }
func (s *listSessionsStubDB) Prepare(string) (driver.Stmt, error)          { return nil, errors.New("unused") }
func (s *listSessionsStubDB) Close() error                                 { return nil }
func (s *listSessionsStubDB) Begin() (driver.Tx, error)                    { return &listStubTx{db: s}, nil }
func (s *listSessionsStubDB) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	return &listStubTx{db: s}, nil
}

type listStubTx struct{ db *listSessionsStubDB }

func (t *listStubTx) Commit() error   { return nil }
func (t *listStubTx) Rollback() error { return nil }

func (s *listSessionsStubDB) QueryContext(_ context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if strings.Contains(query, "FROM spaces") {
		return &stubRows{
			cols: []string{"id"},
			rows: [][]driver.Value{{"4lca4gankkuxip2p"}},
		}, nil
	}
	if strings.Contains(query, "FROM space_members") {
		return &stubRows{
			cols: []string{"is_owner"},
			rows: [][]driver.Value{{true}},
		}, nil
	}
	if strings.Contains(query, "FROM sessions") {
		s.queries.Add(1)
		s.lastQuery = query
		s.lastArgs = append([]driver.NamedValue(nil), args...)
		return &stubRows{
			cols: []string{"id", "space_id", "agent_id", "actor_id", "created_at", "updated_at", "hide", "title", "kind", "parent_session_id"},
			rows: s.rows,
		}, nil
	}
	return nil, errors.New("unexpected query: " + query)
}

type stubRows struct {
	cols []string
	rows [][]driver.Value
	idx  int
}

func (r *stubRows) Columns() []string { return r.cols }
func (r *stubRows) Close() error      { return nil }
func (r *stubRows) Next(dest []driver.Value) error {
	if r.idx >= len(r.rows) {
		return io.EOF
	}
	copy(dest, r.rows[r.idx])
	r.idx++
	return nil
}

func TestRuntimeSessionsListsFromDBWithoutDownloadingTOS(t *testing.T) {
	t1 := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	t1Updated := time.Date(2026, 12, 13, 12, 30, 0, 123456000, time.UTC)
	t2 := time.Date(2026, 12, 13, 11, 0, 0, 0, time.UTC)
	t2Updated := time.Date(2026, 12, 13, 11, 15, 0, 0, time.UTC)
	spaceID := "4lca4gankkuxip2p"
	agentID := "ag22222222222222"
	actorID := "11111111-1111-1111-1111-111111111111"

	stubDB := &listSessionsStubDB{
		rows: [][]driver.Value{
			{"aa22222222222222", spaceID, agentID, actorID, t1, t1Updated, false, "Cold Session Title", run.SessionKindCompanionPrimary, ""},
			{"bb33333333333333", spaceID, agentID, actorID, t2, t2Updated, false, "Updated Hot Title", run.SessionKindStandard, ""},
		},
	}
	db := sql.OpenDB(stubDB)
	defer db.Close()

	blobs := &failingBlobReader{}
	rt := &Runtime{
		DB:  &mariadb.Store{DB: db},
		Log: &sessionlog.Store{Root: t.TempDir(), Prefix: "mass", Blobs: blobs},
	}

	// Pre-populate one hot cached session to ensure cached metadata is preserved
	// while its title and updated_at are still refreshed from MariaDB.
	hot := newConversation()
	hot.loaded = true
	hot.session = run.Session{
		ID:            "bb33333333333333",
		SpaceID:       spaceID,
		ActorID:       actorID,
		DefinitionID:  agentID,
		Title:         "Stale Cached Title",
		DraftRevision: 7,
		CreatedAt:     t2,
		UpdatedAt:     t2,
	}
	rt.sessions.Store(spaceID+"/bb33333333333333", hot)

	items, err := rt.RuntimeSessions(context.Background(), actorID, spaceID, agentID, identity.Query{Limit: 50})
	if err != nil {
		t.Fatalf("RuntimeSessions failed: %v", err)
	}
	if len(items) != 2 {
		t.Fatalf("expected 2 sessions, got %d", len(items))
	}
	if blobs.opens.Load() != 0 {
		t.Fatalf("expected 0 TOS downloads during RuntimeSessions, got %d", blobs.opens.Load())
	}
	if stubDB.queries.Load() != 1 {
		t.Fatalf("expected exactly 1 sessions SQL query (no N+1), got %d", stubDB.queries.Load())
	}
	if !strings.Contains(stubDB.lastQuery, "AND actor_id=?") {
		t.Fatalf("expected per-actor isolation predicate, got query: %s", stubDB.lastQuery)
	}
	if !strings.Contains(stubDB.lastQuery, "ORDER BY updated_at DESC, id DESC LIMIT ?") {
		t.Fatalf("expected ORDER BY updated_at DESC, id DESC, got query: %s", stubDB.lastQuery)
	}
	if items[0].ID != "aa22222222222222" || items[0].Title != "Cold Session Title" || items[0].Kind != run.SessionKindCompanionPrimary || !items[0].CreatedAt.Equal(t1) || !items[0].UpdatedAt.Equal(t1Updated) {
		t.Fatalf("unexpected cold session item: %+v", items[0])
	}
	if items[1].ID != "bb33333333333333" || items[1].Title != "Updated Hot Title" || items[1].DraftRevision != 7 || !items[1].UpdatedAt.Equal(t2Updated) {
		t.Fatalf("unexpected hot session item: %+v", items[1])
	}

	// Verify keyset pagination cursor applies (updated_at < ? OR (updated_at = ? AND id < ?)).
	cursor := fmt.Sprintf("%d|%s", t1Updated.UnixMicro(), "aa22222222222222")
	_, err = rt.RuntimeSessions(context.Background(), actorID, spaceID, "", identity.Query{After: cursor, Limit: 20})
	if err != nil {
		t.Fatalf("RuntimeSessions with cursor failed: %v", err)
	}
	if !strings.Contains(stubDB.lastQuery, "AND (updated_at<? OR (updated_at=? AND id<?))") {
		t.Fatalf("expected descending keyset predicate, got query: %s", stubDB.lastQuery)
	}
	if len(stubDB.lastArgs) != 6 {
		t.Fatalf("expected 6 query args, got %d: %+v", len(stubDB.lastArgs), stubDB.lastArgs)
	}
	if gotActor, ok := stubDB.lastArgs[1].Value.(string); !ok || gotActor != actorID {
		t.Fatalf("expected actor arg %q, got %#v", actorID, stubDB.lastArgs[1].Value)
	}
	if gotTime, ok := stubDB.lastArgs[2].Value.(time.Time); !ok || !gotTime.Equal(t1Updated) {
		t.Fatalf("expected cursor time %v, got %#v", t1Updated, stubDB.lastArgs[2].Value)
	}
	if gotID, ok := stubDB.lastArgs[4].Value.(string); !ok || gotID != "aa22222222222222" {
		t.Fatalf("expected cursor id aa22222222222222, got %#v", stubDB.lastArgs[4].Value)
	}

	// Malformed cursor must fail with identity.ErrInvalid.
	if _, err := rt.RuntimeSessions(context.Background(), actorID, spaceID, "", identity.Query{After: "not-a-cursor", Limit: 20}); !errors.Is(err, identity.ErrInvalid) {
		t.Fatalf("expected identity.ErrInvalid for malformed cursor, got %v", err)
	}
}

func TestCompanionPrimarySessionIsolatedPerActor(t *testing.T) {
	spaceID := "4lca4gankkuxip2p"
	sessionID := "cc22222222222222"
	ownerID := "11111111-1111-1111-1111-111111111111"
	otherID := "22222222-2222-2222-2222-222222222222"

	stubDB := &companionOwnerStubDB{
		spaceID: spaceID,
		now:     time.Now().UTC(),
	}
	db := sql.OpenDB(stubDB)
	defer db.Close()

	rt := &Runtime{
		DB:  &mariadb.Store{DB: db},
		Log: &sessionlog.Store{Root: t.TempDir(), Prefix: "mass", Blobs: &failingBlobReader{}},
	}
	conv := newConversation()
	conv.loaded = true
	conv.syncedSeq = 1
	conv.session = run.Session{
		ID:      sessionID,
		SpaceID: spaceID,
		ActorID: ownerID,
		Kind:    run.SessionKindCompanionPrimary,
	}
	rt.sessions.Store(spaceID+"/"+sessionID, conv)

	if _, err := rt.RuntimeSession(context.Background(), otherID, spaceID, sessionID); !errors.Is(err, identity.ErrNotFound) {
		t.Fatalf("expected ErrNotFound for another actor accessing companion_primary, got %v", err)
	}
	got, err := rt.RuntimeSession(context.Background(), ownerID, spaceID, sessionID)
	if err != nil || got.ID != sessionID {
		t.Fatalf("expected owner to access own companion_primary, got %+v err=%v", got, err)
	}
}

type companionOwnerStubDB struct {
	spaceID string
	now     time.Time
}

func (s *companionOwnerStubDB) Connect(context.Context) (driver.Conn, error) { return s, nil }
func (s *companionOwnerStubDB) Driver() driver.Driver                        { return nil }
func (s *companionOwnerStubDB) Prepare(string) (driver.Stmt, error)          { return nil, errors.New("unused") }
func (s *companionOwnerStubDB) Close() error                                 { return nil }
func (s *companionOwnerStubDB) Begin() (driver.Tx, error)                    { return nil, errors.New("unused") }
func (s *companionOwnerStubDB) QueryContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	if strings.Contains(query, "FROM space_members") {
		return &stubRows{cols: []string{"is_owner"}, rows: [][]driver.Value{{false}}}, nil
	}
	if strings.Contains(query, "SELECT hide,log_seq,title,updated_at FROM sessions") {
		return &stubRows{
			cols: []string{"hide", "log_seq", "title", "updated_at"},
			rows: [][]driver.Value{{false, int64(1), "Owner Companion", s.now}},
		}, nil
	}
	return nil, errors.New("unexpected query: " + query)
}
