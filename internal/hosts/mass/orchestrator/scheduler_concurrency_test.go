package orchestrator

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/imalimin/mass/internal/domain/run"
)

type concurrencyRepo struct {
	mu           sync.Mutex
	queued       []run.Snapshot
	maxAsked     int
	claimedCount int
}

func (r *concurrencyRepo) Check(context.Context) error { return nil }

func (r *concurrencyRepo) Candidates(_ context.Context, limit int) ([]run.Snapshot, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if limit > r.maxAsked {
		r.maxAsked = limit
	}
	n := min(limit, len(r.queued))
	out := append([]run.Snapshot(nil), r.queued[:n]...)
	return out, nil
}

func (r *concurrencyRepo) Claim(_ context.Context, s run.Snapshot) (run.View, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i, q := range r.queued {
		if q.ID == s.ID {
			r.queued = append(r.queued[:i], r.queued[i+1:]...)
			r.claimedCount++
			return run.View{Snapshot: s, Status: "running"}, nil
		}
	}
	return run.View{}, run.ErrState
}

func (r *concurrencyRepo) RejectQueued(context.Context, run.Snapshot, string) error { return nil }

type gatedRunner struct {
	onStart func()
	release <-chan struct{}
}

func (b *gatedRunner) Execute(ctx context.Context, _ run.Snapshot) (run.Outcome, error) {
	b.onStart()
	select {
	case <-b.release:
		return run.Outcome{Status: "succeeded"}, nil
	case <-ctx.Done():
		return run.Outcome{Status: "cancelled"}, ctx.Err()
	}
}

type noopGuard struct{}

func (noopGuard) SubscribeAccess(ctx context.Context, _, _ string) (context.Context, func()) {
	return ctx, func() {}
}

type noopCoord struct{}

func (noopCoord) CheckRun(context.Context, run.Snapshot) error { return nil }

type noopWorkspaces struct{}

func (noopWorkspaces) Ensure(context.Context, run.Snapshot) ([]string, error) { return nil, nil }

type noopFinisher struct{ onFinish func() }

func (f noopFinisher) Finish(context.Context, run.Snapshot, run.CleanupPlan) error {
	if f.onFinish != nil {
		f.onFinish()
	}
	return nil
}

func TestSchedulerAndSupervisorEnforceMaxConcurrentRuns(t *testing.T) {
	const maxConcurrent = 2
	const totalRuns = 5

	repo := &concurrencyRepo{}
	for i := 0; i < totalRuns; i++ {
		repo.queued = append(repo.queued, run.Snapshot{
			ID:         "run-" + string(rune('a'+i)),
			SpaceID:    "sp1",
			SessionID:  "sess-" + string(rune('a'+i)),
			ActorID:    "act1",
			Definition: run.Definition{TimeoutSeconds: 30},
		})
	}

	var curActive, peakActive, completed atomic.Int32
	allDone := make(chan struct{})
	gates := make(chan chan struct{}, totalRuns)

	sup := &Supervisor{
		Guard:          noopGuard{},
		Coordinator:    noopCoord{},
		Workspaces:     noopWorkspaces{},
		CleanupTimeout: time.Second,
		MaxConcurrent:  maxConcurrent,
		Finisher: noopFinisher{onFinish: func() {
			if completed.Add(1) == totalRuns {
				close(allDone)
			}
		}},
		NewRunner: func(context.Context, run.Snapshot, time.Time, []string) (Runner, error) {
			ch := make(chan struct{})
			return &gatedRunner{
				onStart: func() {
					n := curActive.Add(1)
					for {
						prev := peakActive.Load()
						if n <= prev || peakActive.CompareAndSwap(prev, n) {
							break
						}
					}
					gates <- ch
				},
				release: ch,
			}, nil
		},
	}

	sched := &Scheduler{
		Repo:          repo,
		Launcher:      sup,
		MaxConcurrent: maxConcurrent,
		PollInterval:  10 * time.Millisecond,
	}
	sup.OnDone = func() {
		curActive.Add(-1)
		sched.Notify()
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	doneSched := make(chan error, 1)
	go func() { doneSched <- sched.Run(ctx) }()

	// Wait for the first 2 runs to start and verify no 3rd run starts while both are active.
	r1 := <-gates
	r2 := <-gates
	time.Sleep(50 * time.Millisecond)
	if len(gates) != 0 {
		t.Fatalf("expected at most %d concurrent runs, but extra run started", maxConcurrent)
	}
	if peak := peakActive.Load(); peak > maxConcurrent {
		t.Fatalf("peak concurrent runs = %d, want <= %d", peak, maxConcurrent)
	}
	repo.mu.Lock()
	maxAsked := repo.maxAsked
	claimedSoFar := repo.claimedCount
	repo.mu.Unlock()
	if maxAsked > maxConcurrent || claimedSoFar != maxConcurrent {
		t.Fatalf("scheduler over-requested/claimed: maxAsked=%d claimed=%d (cap=%d)", maxAsked, claimedSoFar, maxConcurrent)
	}

	// Release runs one by one and confirm OnDone wakes scheduler to complete all 5.
	close(r1)
	r3 := <-gates
	close(r2)
	r4 := <-gates
	close(r3)
	r5 := <-gates
	close(r4)
	close(r5)

	select {
	case <-allDone:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for all queued runs to finish")
	}
	if peak := peakActive.Load(); peak > maxConcurrent {
		t.Fatalf("final peak concurrent runs = %d, want <= %d", peak, maxConcurrent)
	}
	cancel()
	sup.Stop()
	if err := <-doneSched; err != nil {
		t.Fatalf("scheduler returned unexpected error: %v", err)
	}
}
