package mariadb

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/imalimin/mass/internal/domain/run"
)

type leaseStubDB struct {
	mu               sync.Mutex
	execs            []string
	nodeCheckQueries int
	nodeCheckErr     error
	nodeCheckEmpty   bool
	heartbeatErr     error
	runRenewalErr    error
}

func (s *leaseStubDB) Connect(context.Context) (driver.Conn, error) { return s, nil }
func (s *leaseStubDB) Driver() driver.Driver                        { return nil }
func (s *leaseStubDB) Prepare(string) (driver.Stmt, error)          { return nil, errors.New("unused") }
func (s *leaseStubDB) Close() error                                 { return nil }
func (s *leaseStubDB) Begin() (driver.Tx, error)                    { return nil, errors.New("unused") }

func (s *leaseStubDB) QueryContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	if strings.Contains(query, "SELECT DATABASE()") {
		return &leaseSingleRow{cols: []string{"db"}, vals: []driver.Value{"mass_test"}}, nil
	}
	if strings.Contains(query, "SELECT 1 FROM runtime_nodes") {
		s.mu.Lock()
		s.nodeCheckQueries++
		err := s.nodeCheckErr
		empty := s.nodeCheckEmpty
		s.mu.Unlock()
		if err != nil {
			return nil, err
		}
		if empty {
			return &leaseSingleRow{cols: []string{"1"}}, nil
		}
		return &leaseSingleRow{cols: []string{"1"}, vals: []driver.Value{int64(1)}}, nil
	}
	return &leaseSingleRow{}, nil
}

func (s *leaseStubDB) ExecContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Result, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.execs = append(s.execs, query)
	if s.heartbeatErr != nil && strings.HasPrefix(query, "UPDATE runtime_nodes SET heartbeat_at=") {
		return nil, s.heartbeatErr
	}
	if s.runRenewalErr != nil && strings.HasPrefix(query, "UPDATE runs SET lease_expires_at=DATE_ADD(") {
		return nil, s.runRenewalErr
	}
	return driver.RowsAffected(1), nil
}

type leaseSingleRow struct {
	cols []string
	vals []driver.Value
	done bool
}

func (r *leaseSingleRow) Columns() []string { return r.cols }
func (r *leaseSingleRow) Close() error      { return nil }
func (r *leaseSingleRow) Next(dest []driver.Value) error {
	if r.done || len(r.vals) == 0 {
		return io.EOF
	}
	copy(dest, r.vals)
	r.done = true
	return nil
}

func TestRuntimeLeaseCloseReleasesQueuedRunsImmediately(t *testing.T) {
	stub := &leaseStubDB{}
	db := sql.OpenDB(stub)
	defer db.Close()

	store := &Store{DB: db}
	lease, err := store.OpenRuntimeNode(context.Background(), "node-scale-in", slog.Default())
	if err != nil {
		t.Fatalf("OpenRuntimeNode failed: %v", err)
	}
	if err := lease.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}

	var releasedQueued, expiredRunning, deletedNode bool
	stub.mu.Lock()
	for _, q := range stub.execs {
		switch {
		case strings.Contains(q, "UPDATE runs SET owner_node_id=NULL,lease_expires_at=NULL WHERE owner_node_id=? AND status='queued'"):
			releasedQueued = true
		case strings.Contains(q, "UPDATE runs SET lease_expires_at=UTC_TIMESTAMP(6) WHERE owner_node_id=? AND status='running'"):
			expiredRunning = true
		case strings.Contains(q, "DELETE FROM runtime_nodes WHERE node_id=?"):
			deletedNode = true
		}
	}
	stub.mu.Unlock()

	if !releasedQueued {
		t.Fatal("expected Close() to release queued runs by clearing owner_node_id and lease_expires_at")
	}
	if !expiredRunning {
		t.Fatal("expected Close() to expire running run leases")
	}
	if !deletedNode {
		t.Fatal("expected Close() to delete runtime_nodes entry")
	}
}

func TestRuntimeLeaseCheckDistinguishesTransientErrorsFromLeaseLoss(t *testing.T) {
	stub := &leaseStubDB{}
	db := sql.OpenDB(stub)
	defer db.Close()

	store := &Store{DB: db}
	lease, err := store.OpenRuntimeNode(context.Background(), "node-mobile", slog.Default())
	if err != nil {
		t.Fatalf("OpenRuntimeNode failed: %v", err)
	}
	defer lease.Close()

	// Freshly verified node should not hammer MariaDB on immediate Check().
	if err := lease.Check(context.Background()); err != nil {
		t.Fatalf("unexpected error on fresh Check: %v", err)
	}
	stub.mu.Lock()
	qCount := stub.nodeCheckQueries
	stub.mu.Unlock()
	if qCount != 0 {
		t.Fatalf("expected 0 redundant runtime_nodes queries within keepalive window, got %d", qCount)
	}

	// Expire cached verification and inject a transient DB timeout error.
	lease.lastVerifiedAt.Store(time.Now().Add(-2 * leaseKeepaliveInterval).UnixNano())
	transientErr := errors.New("i/o timeout")
	stub.mu.Lock()
	stub.nodeCheckErr = transientErr
	stub.mu.Unlock()

	err = lease.Check(context.Background())
	if err == nil || errors.Is(err, run.ErrUnavailable) {
		t.Fatalf("expected transient error (not run.ErrUnavailable), got %v", err)
	}
	if !lease.alive.Load() {
		t.Fatal("transient DB error must not mark RuntimeLease permanently dead")
	}

	// Now simulate genuine lease row deletion (sql.ErrNoRows).
	stub.mu.Lock()
	stub.nodeCheckErr = nil
	stub.nodeCheckEmpty = true
	stub.mu.Unlock()

	err = lease.Check(context.Background())
	if !errors.Is(err, run.ErrUnavailable) {
		t.Fatalf("expected run.ErrUnavailable when node row is missing, got %v", err)
	}
	if lease.alive.Load() {
		t.Fatal("expected RuntimeLease alive=false after sql.ErrNoRows")
	}
}

func TestRuntimeLeaseLogsTransientRenewalFailures(t *testing.T) {
	for _, tc := range []struct {
		name    string
		stub    *leaseStubDB
		wantLog string
	}{
		{"heartbeat", &leaseStubDB{heartbeatErr: errors.New("heartbeat timeout")}, "runtime node heartbeat failed"},
		{"run lease", &leaseStubDB{runRenewalErr: errors.New("renewal timeout")}, "run lease renewal failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := sql.OpenDB(tc.stub)
			defer db.Close()
			var logs bytes.Buffer
			logger := slog.New(slog.NewJSONHandler(&logs, nil))
			lease, err := (&Store{DB: db}).OpenRuntimeNode(t.Context(), "node-mobile", logger)
			if err != nil {
				t.Fatal(err)
			}
			defer lease.Close()

			if err := lease.renewNode(t.Context()); err != nil || !lease.alive.Load() {
				t.Fatalf("transient failure stopped the lease: %v", err)
			}
			if log := logs.String(); !strings.Contains(log, tc.wantLog) ||
				!strings.Contains(log, `"node_id":"node-mobile"`) ||
				!strings.Contains(log, "timeout") {
				t.Fatalf("unexpected renewal log: %s", log)
			}
		})
	}
}
