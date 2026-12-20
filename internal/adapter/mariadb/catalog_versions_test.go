package mariadb

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/imalimin/mass/internal/app/catalog"
	"github.com/imalimin/mass/internal/app/identity"
)

type catalogVersionsStub struct {
	queries []string
	args    [][]driver.NamedValue
}

func (s *catalogVersionsStub) Connect(context.Context) (driver.Conn, error) { return s, nil }
func (s *catalogVersionsStub) Driver() driver.Driver                        { return nil }
func (s *catalogVersionsStub) Prepare(string) (driver.Stmt, error)          { return nil, errors.New("unused") }
func (s *catalogVersionsStub) Close() error                                 { return nil }
func (s *catalogVersionsStub) Begin() (driver.Tx, error)                    { return journalStubTx{}, nil }
func (s *catalogVersionsStub) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	return journalStubTx{}, nil
}

func (s *catalogVersionsStub) QueryContext(_ context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	s.queries = append(s.queries, query)
	copied := append([]driver.NamedValue(nil), args...)
	s.args = append(s.args, copied)
	switch {
	case strings.Contains(query, "SELECT id FROM spaces"):
		return &journalStubRows{cols: []string{"id"}, vals: []driver.Value{"space"}}, nil
	case strings.Contains(query, "SELECT is_owner FROM space_members"):
		return &journalStubRows{cols: []string{"is_owner"}, vals: []driver.Value{true}}, nil
	case strings.Contains(query, "FROM definitions"):
		return &journalStubRows{
			cols: []string{"id", "kind", "name", "archived"},
			vals: []driver.Value{"def1", "agent", "demo", false},
		}, nil
	case strings.Contains(query, "FROM definition_versions") || strings.Contains(query, "FROM skill_versions"):
		return &journalStubRows{
			cols: []string{"id", "definition_id", "label", "debug", "archived", "content_id", "sha256", "created_at", "bundle"},
			vals: []driver.Value{"ver1", "def1", "v1", false, false, "obj1", "sha1", time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC), nil},
		}, nil
	default:
		return &emptyRows{}, nil
	}
}

type emptyRows struct{}

func (emptyRows) Columns() []string              { return nil }
func (emptyRows) Close() error                   { return nil }
func (emptyRows) Next([]driver.Value) error      { return io.EOF }

func TestCatalogVersionsWithOptionsSQL(t *testing.T) {
	stub := &catalogVersionsStub{}
	db := sql.OpenDB(stub)
	defer db.Close()
	store := &Store{DB: db}

	activeOnly := false
	items, err := store.CatalogVersionsWithOptions(context.Background(), "actor", "space", "agent", "def1", false, identity.Query{Limit: 50}, catalog.VersionListOptions{
		IncludeBundle: false,
		Archived:      &activeOnly,
	})
	if err != nil {
		t.Fatalf("metadata query failed: %v", err)
	}
	if len(items) != 1 || !items[0].Bundle.IsZero() {
		t.Fatalf("unexpected metadata items: %+v", items)
	}
	lastSQL := stub.queries[len(stub.queries)-1]
	if strings.Contains(lastSQL, "v.bundle") {
		t.Fatalf("expected metadata SQL to skip v.bundle column, got %s", lastSQL)
	}
	if !strings.Contains(lastSQL, "AND v.archived=?") {
		t.Fatalf("expected archived filter in SQL, got %s", lastSQL)
	}

	_, err = store.CatalogVersionsWithOptions(context.Background(), "actor", "space", "agent", "def1", false, identity.Query{Limit: 50}, catalog.VersionListOptions{
		IncludeBundle: true,
	})
	if err != nil {
		t.Fatalf("full query failed: %v", err)
	}
	lastSQL = stub.queries[len(stub.queries)-1]
	if !strings.Contains(lastSQL, "v.bundle") {
		t.Fatalf("expected full SQL to select v.bundle, got %s", lastSQL)
	}
	if strings.Contains(lastSQL, "AND v.archived=?") {
		t.Fatalf("expected no archived filter when nil, got %s", lastSQL)
	}

	_, err = store.CatalogVersionsWithOptions(context.Background(), "actor", "space", "skill", "def1", false, identity.Query{Limit: 50}, catalog.VersionListOptions{
		IncludeBundle: false,
		Archived:      &activeOnly,
	})
	if err != nil {
		t.Fatalf("skill metadata query failed: %v", err)
	}
	lastSQL = stub.queries[len(stub.queries)-1]
	if !strings.Contains(lastSQL, "FROM skill_versions") || !strings.Contains(lastSQL, "AND v.archived=?") {
		t.Fatalf("expected skill archived filter in SQL, got %s", lastSQL)
	}
}
