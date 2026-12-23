package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/imalimin/mass/internal/diagnostic"
	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/domain/storage"
	"github.com/imalimin/mass/pkg/harness"
)

type fakeGuard struct {
	revoke func()
}

func (g *fakeGuard) SubscribeAccess(ctx context.Context, _, _ string) (context.Context, func()) {
	c, cancel := context.WithCancelCause(ctx)
	g.revoke = func() { cancel(errors.New("forbidden")) }
	return c, func() { cancel(nil) }
}

type fakeCoord struct{}

func (fakeCoord) CheckRun(context.Context, run.Snapshot) error { return nil }

type fakeWS struct{}

func (fakeWS) Ensure(context.Context, run.Snapshot) ([]string, error) { return nil, nil }

type fakeFinisher struct {
	mu    sync.Mutex
	plans []run.CleanupPlan
	err   error
}

func (f *fakeFinisher) Finish(_ context.Context, _ run.Snapshot, p run.CleanupPlan) error {
	f.mu.Lock()
	f.plans = append(f.plans, p)
	f.mu.Unlock()
	return f.err
}

type blockingRunner struct {
	started chan struct{}
	exited  chan struct{}
}

func (r *blockingRunner) Execute(ctx context.Context, _ run.Snapshot) (run.Outcome, error) {
	close(r.started)
	<-ctx.Done()
	close(r.exited)
	return run.Outcome{}, context.Cause(ctx)
}

func TestSupervisorWaitsForExitAndMapsPermissionRevoked(t *testing.T) {
	guard := &fakeGuard{}
	finisher := &fakeFinisher{}
	runner := &blockingRunner{started: make(chan struct{}), exited: make(chan struct{})}

	sup := &Supervisor{
		Guard:          guard,
		Coordinator:    fakeCoord{},
		Workspaces:     fakeWS{},
		Finisher:       finisher,
		CleanupTimeout: 5 * time.Second,
		NewRunner: func(context.Context, run.Snapshot, time.Time, []string) (Runner, error) {
			return runner, nil
		},
	}

	view := run.View{Snapshot: run.Snapshot{ID: "r1", Definition: run.Definition{TimeoutSeconds: 30}}}
	if !sup.Start(context.Background(), view) {
		t.Fatal("failed to start run")
	}
	<-runner.started
	guard.revoke()
	<-runner.exited
	if err := sup.Wait(context.Background()); err != nil {
		t.Fatalf("wait: %v", err)
	}
	if len(finisher.plans) != 1 || finisher.plans[0].Outcome.Error != "permission_revoked" {
		t.Fatalf("expected permission_revoked cleanup plan, got %+v", finisher.plans)
	}
	if Code(harness.ErrBudget) != "budget_exceeded" || Code(harness.ErrOverflow) != "context_overflow" || Code(harness.ErrVerificationFailed) != "verification_failed" {
		t.Fatal("harness error mapping mismatch")
	}
}

type panicRunner struct{ started chan struct{} }

func (p *panicRunner) Execute(context.Context, run.Snapshot) (run.Outcome, error) {
	close(p.started)
	panic("injected runner panic")
}

func TestPanicStillFinishesOnce(t *testing.T) {
	finisher := &fakeFinisher{}
	runner := &panicRunner{started: make(chan struct{})}
	diagRoot := t.TempDir()
	diagStore := diagnostic.NewStore(diagRoot, "diag", nil, slog.New(slog.DiscardHandler))
	spaceID := storage.NewShortID()
	sessionID := storage.NewShortID()
	sup := &Supervisor{
		DiagnosticLog:  diagStore,
		Guard:          &fakeGuard{},
		Coordinator:    fakeCoord{},
		Workspaces:     fakeWS{},
		Finisher:       finisher,
		CleanupTimeout: 5 * time.Second,
		NewRunner: func(context.Context, run.Snapshot, time.Time, []string) (Runner, error) {
			return runner, nil
		},
	}
	view := run.View{Snapshot: run.Snapshot{
		ID:         "r-panic",
		SpaceID:    spaceID,
		SessionID:  sessionID,
		Definition: run.Definition{TimeoutSeconds: 30},
	}}
	if !sup.Start(context.Background(), view) {
		t.Fatal("failed to start panic run")
	}
	<-runner.started
	if err := sup.Wait(context.Background()); err != nil {
		t.Fatalf("wait: %v", err)
	}
	if len(finisher.plans) != 1 || finisher.plans[0].Outcome.Status != "failed" || finisher.plans[0].Outcome.Error != "executor_panic" {
		t.Fatalf("expected single failed finish with executor_panic, got %+v", finisher.plans)
	}
	detail := finisher.plans[0].Outcome.FailureDetail
	if detail == nil || detail.Source != "supervisor" || detail.Stage != "executing" || detail.Reason != "executor_panic" {
		t.Fatalf("expected executor_panic FailureDetail, got %+v", detail)
	}

	diagPath := filepath.Join(diagRoot, "diag", spaceID, "sessions", sessionID, sessionID+".jsonl")
	raw, err := os.ReadFile(diagPath)
	if err != nil {
		t.Fatalf("read diagnostic log: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) == 0 {
		t.Fatal("expected at least one diagnostic log entry")
	}
	var entry diagnostic.Entry
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &entry); err != nil {
		t.Fatalf("unmarshal diagnostic entry: %v", err)
	}
	if entry.Level != "error" || entry.Event != "run.interrupted" {
		t.Fatalf("unexpected diagnostic entry header: %+v", entry)
	}
	if !strings.Contains(entry.Message, "reason=executor_panic") ||
		!strings.Contains(entry.Message, `panic="injected runner panic"`) ||
		!strings.Contains(entry.Message, "stack=") ||
		!strings.Contains(entry.Message, "panicRunner") {
		t.Fatalf("diagnostic entry missing panic value or stack: %s", entry.Message)
	}

	oversized := make([]byte, maxPanicStackBytes+128)
	for i := range oversized {
		oversized[i] = 'a'
	}
	truncated := formatPanicStack(oversized)
	if !strings.HasSuffix(truncated, "...(truncated)") || len(truncated) > maxPanicStackBytes+len("...(truncated)") {
		t.Fatalf("unexpected truncated stack length=%d", len(truncated))
	}
}

type failingClaimRepo struct {
	snapshot run.Snapshot
}

func (r failingClaimRepo) Check(context.Context) error { return nil }

func (r failingClaimRepo) Candidates(context.Context, int) ([]run.Snapshot, error) {
	return []run.Snapshot{r.snapshot}, nil
}

func (r failingClaimRepo) Claim(context.Context, run.Snapshot) (run.View, error) {
	return run.View{}, run.ErrUnavailable
}

func (r failingClaimRepo) RejectQueued(context.Context, run.Snapshot, string) error {
	return errors.New("unexpected rejection")
}

func TestSchedulerFaultIdentifiesFailedClaim(t *testing.T) {
	scheduler := &Scheduler{Repo: failingClaimRepo{snapshot: run.Snapshot{ID: "run-1", SessionID: "session-1"}}}
	err := scheduler.Run(t.Context())
	var fault *RuntimeFault
	if !errors.As(err, &fault) || !errors.Is(err, run.ErrUnavailable) {
		t.Fatalf("expected runtime fault wrapping ErrUnavailable, got %v", err)
	}
	if fault.Component != "scheduler" || fault.Stage != "claim" || fault.RunID != "run-1" || fault.SessionID != "session-1" {
		t.Fatalf("unexpected claim fault %+v", fault)
	}
}

func TestSupervisorFaultIdentifiesFailedFinalization(t *testing.T) {
	finishErr := errors.New("could not save terminal result")
	var err error
	sup := &Supervisor{
		Guard:          &fakeGuard{},
		Coordinator:    fakeCoord{},
		Workspaces:     fakeWS{},
		Finisher:       &fakeFinisher{err: finishErr},
		CleanupTimeout: time.Second,
		NewRunner: func(context.Context, run.Snapshot, time.Time, []string) (Runner, error) {
			return nil, errors.New("could not initialize runner")
		},
		Fault: func(cause error) { err = cause },
	}
	sup.run(t.Context(), run.View{Snapshot: run.Snapshot{
		ID: "run-1", SessionID: "session-1", Definition: run.Definition{TimeoutSeconds: 30},
	}})
	var fault *RuntimeFault
	if !errors.As(err, &fault) || !errors.Is(err, finishErr) {
		t.Fatalf("expected runtime fault wrapping finalization error, got %v", err)
	}
	if fault.Component != "supervisor" || fault.Stage != "finalize" || fault.RunID != "run-1" || fault.SessionID != "session-1" {
		t.Fatalf("unexpected finalization fault %+v", fault)
	}
}

type errCoord struct{ err error }

func (c errCoord) CheckRun(context.Context, run.Snapshot) error { return c.err }

type errWS struct{ err error }

func (w errWS) Ensure(context.Context, run.Snapshot) ([]string, error) { return nil, w.err }

func TestSupervisorStartupFailuresPopulateFailureDetailAndKeepWorkspaceClean(t *testing.T) {
	baseSnap := run.Snapshot{
		ID:         "run-start",
		SessionID:  "session-1",
		Definition: run.Definition{TimeoutSeconds: 30},
	}

	t.Run("start_check_non_timeout_failure", func(t *testing.T) {
		finisher := &fakeFinisher{}
		sup := &Supervisor{
			Guard:          &fakeGuard{},
			Coordinator:    errCoord{err: &run.CheckError{Stage: "lease_query", MySQLCode: 1205, Err: errors.New("lock wait")}},
			Workspaces:     fakeWS{},
			Finisher:       finisher,
			CleanupTimeout: time.Second,
			NewRunner:      func(context.Context, run.Snapshot, time.Time, []string) (Runner, error) { return nil, nil },
		}
		sup.run(t.Context(), run.View{Snapshot: baseSnap})
		if len(finisher.plans) != 1 {
			t.Fatalf("expected 1 cleanup plan, got %d", len(finisher.plans))
		}
		p := finisher.plans[0]
		if p.WorkspaceReady || p.WorkspaceDirty {
			t.Fatalf("expected clean unready workspace on CheckRun failure, got %+v", p)
		}
		d := p.Outcome.FailureDetail
		if d == nil || d.Source != "start_check" || d.Stage != "lease_query" || d.MySQLCode != 1205 || d.Reason != "execution_failed" {
			t.Fatalf("unexpected FailureDetail: %+v", d)
		}
	})

	t.Run("workspace_restore_failure", func(t *testing.T) {
		finisher := &fakeFinisher{}
		sup := &Supervisor{
			Guard:          &fakeGuard{},
			Coordinator:    fakeCoord{},
			Workspaces:     errWS{err: errors.New("tos read timeout")},
			Finisher:       finisher,
			CleanupTimeout: time.Second,
			NewRunner:      func(context.Context, run.Snapshot, time.Time, []string) (Runner, error) { return nil, nil },
		}
		sup.run(t.Context(), run.View{Snapshot: baseSnap})
		if len(finisher.plans) != 1 {
			t.Fatalf("expected 1 cleanup plan, got %d", len(finisher.plans))
		}
		p := finisher.plans[0]
		if p.WorkspaceReady || p.WorkspaceDirty {
			t.Fatalf("expected clean unready workspace on Ensure failure, got %+v", p)
		}
		d := p.Outcome.FailureDetail
		if d == nil || d.Source != "workspace_restore" || d.Stage != "restore" || d.Reason != "execution_failed" {
			t.Fatalf("unexpected FailureDetail: %+v", d)
		}
	})

	t.Run("runner_init_failure_keeps_workspace_clean", func(t *testing.T) {
		finisher := &fakeFinisher{}
		sup := &Supervisor{
			Guard:          &fakeGuard{},
			Coordinator:    fakeCoord{},
			Workspaces:     fakeWS{},
			Finisher:       finisher,
			CleanupTimeout: time.Second,
			NewRunner: func(context.Context, run.Snapshot, time.Time, []string) (Runner, error) {
				return nil, errors.New("bad runner config")
			},
		}
		sup.run(t.Context(), run.View{Snapshot: baseSnap})
		if len(finisher.plans) != 1 {
			t.Fatalf("expected 1 cleanup plan, got %d", len(finisher.plans))
		}
		p := finisher.plans[0]
		if p.WorkspaceReady || p.WorkspaceDirty {
			t.Fatalf("expected clean unready workspace on NewRunner failure, got %+v", p)
		}
		d := p.Outcome.FailureDetail
		if d == nil || d.Source != "runner_init" || d.Stage != "runner_init" || d.Reason != "execution_failed" {
			t.Fatalf("unexpected FailureDetail: %+v", d)
		}
	})

	t.Run("workspace_cleanup_failure_remains_dirty", func(t *testing.T) {
		finisher := &fakeFinisher{}
		sup := &Supervisor{
			Guard:          &fakeGuard{},
			Coordinator:    fakeCoord{},
			Workspaces:     errWS{err: errors.New("missing local dir")},
			Finisher:       finisher,
			CleanupTimeout: time.Second,
			NewRunner:      func(context.Context, run.Snapshot, time.Time, []string) (Runner, error) { return nil, nil },
		}
		cleanupSnap := baseSnap
		cleanupSnap.WorkspaceCleanup = true
		sup.run(t.Context(), run.View{Snapshot: cleanupSnap})
		if len(finisher.plans) != 1 || !finisher.plans[0].WorkspaceDirty {
			t.Fatalf("expected WorkspaceDirty=true for cleanup run failure, got %+v", finisher.plans)
		}
	})

	t.Run("workspace_restore_preserves_diagnostic_cause_codes", func(t *testing.T) {
		cases := []struct {
			name string
			err  error
			want string
		}{
			{name: "integrity", err: storage.ErrIntegrity, want: "content_unavailable"},
			{name: "conflict", err: storage.ErrConflict, want: "conflict"},
			{name: "http_503", err: fakeHTTPStatusErr{status: 503}, want: "http_503"},
			{name: "tos_transport", err: fakeTransportCauseErr{cause: "tos_transport_failed"}, want: "tos_transport_failed"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				finisher := &fakeFinisher{}
				sup := &Supervisor{
					Guard:          &fakeGuard{},
					Coordinator:    fakeCoord{},
					Workspaces:     errWS{err: tc.err},
					Finisher:       finisher,
					CleanupTimeout: time.Second,
					NewRunner:      func(context.Context, run.Snapshot, time.Time, []string) (Runner, error) { return nil, nil },
				}
				sup.run(t.Context(), run.View{Snapshot: baseSnap})
				if len(finisher.plans) != 1 {
					t.Fatalf("expected 1 cleanup plan, got %d", len(finisher.plans))
				}
				d := finisher.plans[0].Outcome.FailureDetail
				if d == nil || d.Source != "workspace_restore" || d.Stage != "restore" || d.Reason != tc.want {
					t.Fatalf("unexpected FailureDetail: %+v (want reason %q)", d, tc.want)
				}
			})
		}
	})
}

type fakeHTTPStatusErr struct{ status int }

func (e fakeHTTPStatusErr) Error() string   { return "remote http error" }
func (e fakeHTTPStatusErr) HTTPStatus() int { return e.status }

type fakeTransportCauseErr struct{ cause string }

func (e fakeTransportCauseErr) Error() string          { return "remote transport error" }
func (e fakeTransportCauseErr) TransportCause() string { return e.cause }
