package supervisor

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/imalimin/mass/internal/domain/run"
)

type guard struct{}

func (guard) SubscribeAccess(ctx context.Context, _, _ string) (context.Context, func()) {
	return ctx, func() {}
}

type coordinator struct{ checks atomic.Int32 }

func (c *coordinator) CheckRun(context.Context, run.Snapshot) error {
	c.checks.Add(1)
	return nil
}

type workspaces struct{}

func (workspaces) Ensure(context.Context, run.Snapshot) ([]string, error) { return nil, nil }

type finisher struct{ finished chan run.Outcome }

func (f finisher) Finish(_ context.Context, _ run.Snapshot, plan run.CleanupPlan) error {
	f.finished <- plan.Outcome
	return nil
}

type delayedRunner struct {
	entered chan struct{}
	exit    chan struct{}
}

func (r delayedRunner) Execute(context.Context, run.Snapshot) (run.Outcome, error) {
	close(r.entered)
	<-r.exit
	return run.Outcome{Status: "succeeded", FinalResponseEventID: "response"}, nil
}
func TestCancellationWaitsForActualExecutionExit(t *testing.T) {
	runner := delayedRunner{entered: make(chan struct{}), exit: make(chan struct{})}
	coordinator := &coordinator{}
	finished := make(chan run.Outcome, 1)
	s := &Supervisor{Guard: guard{}, Coordinator: coordinator, Workspaces: workspaces{}, Finisher: finisher{finished: finished}, CleanupTimeout: time.Second, NewRunner: func(context.Context, run.Snapshot, time.Time, []string) (Runner, error) { return runner, nil }}
	snapshot := run.Snapshot{ID: "run", Definition: run.Definition{TimeoutSeconds: 60}}
	if !s.Start(context.Background(), run.View{Snapshot: snapshot}) {
		t.Fatal("handoff refused")
	}
	<-runner.entered
	s.Cancel("run")
	short, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if !errors.Is(s.Wait(short), context.DeadlineExceeded) {
		t.Fatal("reported exit before runner stopped")
	}
	select {
	case <-finished:
		t.Fatal("finished before runner exit")
	default:
	}
	close(runner.exit)
	ctx, stop := context.WithTimeout(context.Background(), time.Second)
	defer stop()
	if err := s.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	outcome := <-finished
	if outcome.Status != "cancelled" {
		t.Fatal("wrong finalization", outcome)
	}
	if coordinator.checks.Load() != 1 {
		t.Fatal("run was checked again after startup")
	}
}

type panicRunner struct{}

func (panicRunner) Execute(context.Context, run.Snapshot) (run.Outcome, error) { panic("injected") }
func TestPanicStillFinishesOnce(t *testing.T) {
	finished := make(chan run.Outcome, 1)
	s := &Supervisor{Guard: guard{}, Coordinator: &coordinator{}, Workspaces: workspaces{}, Finisher: finisher{finished: finished}, CleanupTimeout: time.Second, NewRunner: func(context.Context, run.Snapshot, time.Time, []string) (Runner, error) { return panicRunner{}, nil }}
	s.Start(context.Background(), run.View{Snapshot: run.Snapshot{ID: "panic", Definition: run.Definition{TimeoutSeconds: 1}}})
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := s.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	out := <-finished
	if out.Status != "failed" || out.Error != "executor_panic" || len(finished) != 0 {
		t.Fatal(out, len(finished))
	}
}

func TestParentRuntimeFaultRecordedAsUnavailable(t *testing.T) {
	runner := delayedRunner{entered: make(chan struct{}), exit: make(chan struct{})}
	finished := make(chan run.Outcome, 1)
	s := &Supervisor{
		Guard:          guard{},
		Coordinator:    &coordinator{},
		Workspaces:     workspaces{},
		Finisher:       finisher{finished: finished},
		CleanupTimeout: time.Second,
		NewRunner:      func(context.Context, run.Snapshot, time.Time, []string) (Runner, error) { return runner, nil },
	}
	parent, cancel := context.WithCancelCause(context.Background())
	if !s.Start(parent, run.View{Snapshot: run.Snapshot{ID: "run-fault", Definition: run.Definition{TimeoutSeconds: 60}}}) {
		t.Fatal("handoff refused")
	}
	<-runner.entered
	cancel(fmt.Errorf("runtime_fault: %w", run.ErrUnavailable))
	s.Stop()
	close(runner.exit)

	waitCtx, stop := context.WithTimeout(context.Background(), time.Second)
	defer stop()
	if err := s.Wait(waitCtx); err != nil {
		t.Fatal(err)
	}
	out := <-finished
	if out.Status != "failed" || out.Error != "runtime_unavailable" {
		t.Fatalf("expected failed/runtime_unavailable, got %+v", out)
	}
}
