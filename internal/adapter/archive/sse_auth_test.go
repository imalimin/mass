package archive

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/imalimin/mass/internal/adapter/mariadb"
	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/domain/storage"
	"github.com/imalimin/mass/internal/journal"
	"github.com/imalimin/mass/internal/transport/agui"
)

type failOnSQLStub struct {
	queries atomic.Int32
}

func (s *failOnSQLStub) Connect(context.Context) (driver.Conn, error) { return s, nil }
func (s *failOnSQLStub) Driver() driver.Driver                        { return nil }
func (s *failOnSQLStub) Prepare(string) (driver.Stmt, error)          { return nil, errors.New("unused") }
func (s *failOnSQLStub) Close() error                                 { return nil }
func (s *failOnSQLStub) Begin() (driver.Tx, error) {
	s.queries.Add(1)
	return nil, errors.New("unexpected Begin during authorized SSE poll")
}
func (s *failOnSQLStub) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	s.queries.Add(1)
	return nil, errors.New("unexpected BeginTx during authorized SSE poll")
}
func (s *failOnSQLStub) QueryContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	s.queries.Add(1)
	return nil, errors.New("unexpected SQL query during authorized SSE poll: " + query)
}

func TestReadAuthorizedFramesAvoidsSQLQueries(t *testing.T) {
	stub := &failOnSQLStub{}
	db := sql.OpenDB(stub)
	defer db.Close()

	space := storage.NewShortID()
	session := storage.NewShortID()
	runID := storage.NewShortID()
	actor := uuid.NewString()

	rt := &Runtime{
		DB:   &mariadb.Store{DB: db},
		Live: &agui.Live{},
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	mk := func(seq int64, kind string, data any) journal.Event {
		p := journal.New(actor, kind, runID, data)
		p.OccurredAt = now
		return journal.Event{Proposed: p, SpaceID: space, SessionID: session, Sequence: seq, RecordedAt: now}
	}
	snap := run.Snapshot{ID: runID, SpaceID: space, SessionID: session, ActorID: actor}
	conv := &conversation{}
	conv.loaded = true
	conv.session = run.Session{ID: session, SpaceID: space, ActorID: actor}
	conv.runs = map[string]*runState{
		runID: {view: run.View{Snapshot: snap, Status: "running"}},
	}
	conv.events = []journal.Event{
		mk(1, "run.created", journal.RunData{}),
		mk(2, "run.started", journal.StartData{}),
	}
	rt.sessions.Store(space+"/"+session, conv)

	for range 5 {
		if _, _, err := rt.ReadAuthorizedFrames(context.Background(), actor, space, session, runID, 0, 100); err != nil {
			t.Fatalf("ReadAuthorizedFrames failed: %v", err)
		}
	}
	if got := stub.queries.Load(); got != 0 {
		t.Fatalf("ReadAuthorizedFrames issued %d SQL queries, want 0", got)
	}
}
