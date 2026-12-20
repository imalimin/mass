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

	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/journal"
)

type journalReduceStub struct {
	runStatus      string
	workspaceError string
	execs          []string
	execArgs       [][]driver.NamedValue
}

func (s *journalReduceStub) Connect(context.Context) (driver.Conn, error) { return s, nil }
func (s *journalReduceStub) Driver() driver.Driver                        { return nil }
func (s *journalReduceStub) Prepare(string) (driver.Stmt, error)          { return nil, errors.New("unused") }
func (s *journalReduceStub) Close() error                                 { return nil }
func (s *journalReduceStub) Begin() (driver.Tx, error)                    { return journalStubTx{}, nil }
func (s *journalReduceStub) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	return journalStubTx{}, nil
}

type journalStubTx struct{}

func (journalStubTx) Commit() error   { return nil }
func (journalStubTx) Rollback() error { return nil }

func (s *journalReduceStub) QueryContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	switch {
	case strings.Contains(query, "SELECT status,workspace_snapshot_id,cancel_requested,snapshot FROM runs"):
		return &journalStubRows{
			cols: []string{"status", "workspace_snapshot_id", "cancel_requested", "snapshot"},
			vals: []driver.Value{s.runStatus, nil, false, nil},
		}, nil
	case strings.Contains(query, "SELECT workspace_error FROM sessions"):
		return &journalStubRows{
			cols: []string{"workspace_error"},
			vals: []driver.Value{s.workspaceError},
		}, nil
	default:
		return &journalStubRows{}, nil
	}
}

func (s *journalReduceStub) ExecContext(_ context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	s.execs = append(s.execs, query)
	copied := make([]driver.NamedValue, len(args))
	copy(copied, args)
	s.execArgs = append(s.execArgs, copied)
	return driver.RowsAffected(1), nil
}

type journalStubRows struct {
	cols []string
	vals []driver.Value
	done bool
}

func (r *journalStubRows) Columns() []string { return r.cols }
func (r *journalStubRows) Close() error      { return nil }
func (r *journalStubRows) Next(dest []driver.Value) error {
	if r.done || len(r.vals) == 0 {
		return io.EOF
	}
	copy(dest, r.vals)
	r.done = true
	return nil
}

func TestReduceRunFinishedWorkspaceErrorMatchesSnapshotError(t *testing.T) {
	t.Run("clean_failure_without_snapshot_error_does_not_lock_session", func(t *testing.T) {
		stub := &journalReduceStub{runStatus: "running", workspaceError: ""}
		db := sql.OpenDB(stub)
		defer db.Close()

		tx, err := db.BeginTx(context.Background(), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()

		ev := journal.New("actor-1", "run.finished", "run-1", journal.FinishData{
			Status:        "failed",
			Error:         "execution_failed",
			SnapshotError: "",
		})
		ev.OccurredAt = time.Now().UTC()
		if err := reduce(context.Background(), tx, "space-1", "sess-1", ev, 5); err != nil {
			t.Fatalf("reduce failed: %v", err)
		}
		for _, q := range stub.execs {
			if strings.Contains(q, "UPDATE sessions SET workspace_error=") {
				t.Fatalf("clean failure must not update sessions.workspace_error, saw query: %s", q)
			}
		}
	})

	t.Run("snapshot_error_updates_sessions_workspace_error", func(t *testing.T) {
		stub := &journalReduceStub{runStatus: "running", workspaceError: ""}
		db := sql.OpenDB(stub)
		defer db.Close()

		tx, err := db.BeginTx(context.Background(), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()

		ev := journal.New("actor-1", "run.finished", "run-1", journal.FinishData{
			Status:        "failed",
			Error:         "execution_failed",
			SnapshotError: run.WorkspaceSnapshotFailedError,
		})
		ev.OccurredAt = time.Now().UTC()
		if err := reduce(context.Background(), tx, "space-1", "sess-1", ev, 5); err != nil {
			t.Fatalf("reduce failed: %v", err)
		}
		var sawLock bool
		for i, q := range stub.execs {
			if strings.Contains(q, "UPDATE sessions SET workspace_error=?") && len(stub.execArgs[i]) > 0 && stub.execArgs[i][0].Value == run.WorkspaceSnapshotFailedError {
				sawLock = true
			}
		}
		if !sawLock {
			t.Fatalf("expected sessions.workspace_error update to %q, execs=%v", run.WorkspaceSnapshotFailedError, stub.execs)
		}
	})
}
