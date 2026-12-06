package mariadb

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
)

type leaseStubDB struct {
	mu    sync.Mutex
	execs []string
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
	return &leaseSingleRow{}, nil
}

func (s *leaseStubDB) ExecContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Result, error) {
	s.mu.Lock()
	s.execs = append(s.execs, query)
	s.mu.Unlock()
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
	lease, err := store.OpenRuntimeNode(context.Background(), "node-scale-in")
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
