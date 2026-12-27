package orchestrator

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/imalimin/mass/internal/domain/run"
)

type laneFakeRepo struct {
	mu      sync.Mutex
	queued  map[string][]run.Snapshot
	claimed []string
}

func (r *laneFakeRepo) Check(context.Context) error { return nil }
func (r *laneFakeRepo) Candidates(_ context.Context, _ int) ([]run.Snapshot, error) {
	return nil, nil
}
func (r *laneFakeRepo) CandidatesByLane(_ context.Context, lane string, limit int) ([]run.Snapshot, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	list := r.queued[lane]
	if len(list) > limit {
		list = list[:limit]
	}
	out := make([]run.Snapshot, len(list))
	copy(out, list)
	return out, nil
}
func (r *laneFakeRepo) Claim(_ context.Context, s run.Snapshot) (run.View, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	lane := run.NormalizeRunLane(s.Lane)
	list := r.queued[lane]
	for i, item := range list {
		if item.ID == s.ID {
			r.queued[lane] = append(list[:i], list[i+1:]...)
			r.claimed = append(r.claimed, s.ID)
			return run.View{Snapshot: s, Status: "running"}, nil
		}
	}
	return run.View{}, run.ErrState
}
func (r *laneFakeRepo) RejectQueued(context.Context, run.Snapshot, string) error { return nil }

type laneFakeLauncher struct {
	mu      sync.Mutex
	active  map[string]string
	started chan string
}

func (l *laneFakeLauncher) Start(_ context.Context, v run.View) bool {
	l.mu.Lock()
	if l.active == nil {
		l.active = map[string]string{}
	}
	l.active[v.ID] = run.NormalizeRunLane(v.Lane)
	l.mu.Unlock()
	l.started <- v.ID
	return true
}
func (l *laneFakeLauncher) ActiveCount() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.active)
}
func (l *laneFakeLauncher) ActiveLaneCount(lane string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := 0
	for _, v := range l.active {
		if v == lane {
			n++
		}
	}
	return n
}

func TestSchedulerDualLaneReservesInteractiveSlot(t *testing.T) {
	repo := &laneFakeRepo{
		queued: map[string][]run.Snapshot{
			run.RunLaneAmbient: {
				{ID: "amb1", SessionID: "s1", Lane: run.RunLaneAmbient},
				{ID: "amb2", SessionID: "s2", Lane: run.RunLaneAmbient},
				{ID: "amb3", SessionID: "s3", Lane: run.RunLaneAmbient},
			},
		},
	}
	launcher := &laneFakeLauncher{started: make(chan string, 10)}
	sched := &Scheduler{
		Repo:                 repo,
		Launcher:             launcher,
		MaxConcurrent:        2,
		MaxAmbientConcurrent: 1,
		PollInterval:         20 * time.Millisecond,
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- sched.Run(ctx) }()

	select {
	case id := <-launcher.started:
		if id != "amb1" {
			t.Fatalf("expected amb1 first, got %s", id)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for amb1")
	}

	// Even with amb2 and amb3 still queued, ambient cap=1 must prevent them from taking slot 2.
	select {
	case extra := <-launcher.started:
		t.Fatalf("ambient lane exceeded cap: unexpectedly started %s", extra)
	case <-time.After(100 * time.Millisecond):
	}

	// Enqueue an interactive run; it must claim the reserved slot immediately.
	repo.mu.Lock()
	repo.queued[run.RunLaneInteractive] = append(repo.queued[run.RunLaneInteractive], run.Snapshot{
		ID: "fg1", SessionID: "main", Lane: run.RunLaneInteractive,
	})
	repo.mu.Unlock()
	sched.Notify()

	select {
	case id := <-launcher.started:
		if id != "fg1" {
			t.Fatalf("expected interactive fg1 to claim reserved slot, got %s", id)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for interactive fg1")
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("scheduler returned error: %v", err)
	}
}
