package mariadb

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"strings"
	"testing"

	"github.com/imalimin/mass/internal/app/identity"
)

type authLockStub struct {
	begins  int
	queries []string
	execs   []string
}

func (s *authLockStub) Connect(context.Context) (driver.Conn, error) { return s, nil }
func (s *authLockStub) Driver() driver.Driver                        { return nil }
func (s *authLockStub) Prepare(string) (driver.Stmt, error)          { return nil, errors.New("unused") }
func (s *authLockStub) Close() error                                 { return nil }
func (s *authLockStub) Begin() (driver.Tx, error) {
	s.begins++
	return journalStubTx{}, nil
}
func (s *authLockStub) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	s.begins++
	return journalStubTx{}, nil
}

func (s *authLockStub) QueryContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	s.queries = append(s.queries, query)
	switch {
	case strings.Contains(query, "SELECT id FROM spaces"):
		return &journalStubRows{cols: []string{"id"}, vals: []driver.Value{"space1"}}, nil
	case strings.Contains(query, "SELECT is_owner FROM space_members"):
		return &journalStubRows{cols: []string{"is_owner"}, vals: []driver.Value{true}}, nil
	default:
		return &emptyRows{}, nil
	}
}

func (s *authLockStub) ExecContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Result, error) {
	s.execs = append(s.execs, query)
	return driver.RowsAffected(1), nil
}

func TestCheckAccessAndScopedReadAvoidTransactionsAndForUpdate(t *testing.T) {
	stub := &authLockStub{}
	db := sql.OpenDB(stub)
	defer db.Close()
	store := &Store{DB: db}

	if err := store.CheckAccess(context.Background(), "actor1", "space1", false); err != nil {
		t.Fatalf("CheckAccess failed: %v", err)
	}
	if stub.begins != 0 {
		t.Fatalf("CheckAccess opened %d transactions, want 0", stub.begins)
	}
	if len(stub.queries) != 1 || !strings.Contains(stub.queries[0], "space_members") || strings.Contains(stub.queries[0], "FOR UPDATE") {
		t.Fatalf("CheckAccess queries = %v, want single non-locking space_members query", stub.queries)
	}

	stub.queries = nil
	if _, err := store.CatalogList(context.Background(), "actor1", "space1", "agent", identity.Query{Limit: 20}); err != nil {
		t.Fatalf("CatalogList failed: %v", err)
	}
	if stub.begins != 0 {
		t.Fatalf("CatalogList opened %d transactions, want 0", stub.begins)
	}
	for _, q := range stub.queries {
		if strings.Contains(q, "FOR UPDATE") {
			t.Fatalf("CatalogList executed locking query: %s", q)
		}
	}

	stub.queries = nil
	if err := store.Audit(context.Background(), "actor1", "space1", "test.action", "target1"); err != nil {
		t.Fatalf("Audit failed: %v", err)
	}
	if stub.begins != 1 {
		t.Fatalf("Audit opened %d transactions, want 1", stub.begins)
	}
	foundLock := false
	for _, q := range stub.queries {
		if strings.Contains(q, "SELECT id FROM spaces WHERE id=? FOR UPDATE") {
			foundLock = true
			break
		}
	}
	if !foundLock {
		t.Fatalf("Audit write path did not lock space row: queries=%v", stub.queries)
	}
}
