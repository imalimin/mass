package archive

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/imalimin/mass/internal/adapter/mariadb"
	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/domain/storage"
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
		if strings.Contains(query, "SELECT 1 FROM runtime_nodes") {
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

	lease, err := store.OpenRuntimeNode(context.Background(), nodeID)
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
			case strings.Contains(query, "SELECT started_at FROM runs"):
				return &coordRows{
					cols: []string{"started_at"},
					data: [][]driver.Value{{startedAt}},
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
