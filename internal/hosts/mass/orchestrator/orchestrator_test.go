package orchestrator

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/imalimin/mass/internal/domain/run"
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
}

func (f *fakeFinisher) Finish(_ context.Context, _ run.Snapshot, p run.CleanupPlan) error {
	f.mu.Lock()
	f.plans = append(f.plans, p)
	f.mu.Unlock()
	return nil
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
	sup := &Supervisor{
		Guard:          &fakeGuard{},
		Coordinator:    fakeCoord{},
		Workspaces:     fakeWS{},
		Finisher:       finisher,
		CleanupTimeout: 5 * time.Second,
		NewRunner: func(context.Context, run.Snapshot, time.Time, []string) (Runner, error) {
			return runner, nil
		},
	}
	view := run.View{Snapshot: run.Snapshot{ID: "r-panic", Definition: run.Definition{TimeoutSeconds: 30}}}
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
}
