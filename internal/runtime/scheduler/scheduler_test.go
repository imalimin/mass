package scheduler

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/imalimin/mass/internal/domain/run"
)

type stubRepo struct {
	mu               sync.Mutex
	checkErrs        []error
	candidateErrs    []error
	candidates       []run.Snapshot
	claimed          []string
	checkCalls       atomic.Int32
	candidatesCalls  atomic.Int32
}

func (r *stubRepo) Check(context.Context) error {
	r.checkCalls.Add(1)
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.checkErrs) > 0 {
		err := r.checkErrs[0]
		r.checkErrs = r.checkErrs[1:]
		return err
	}
	return nil
}

func (r *stubRepo) Candidates(context.Context, int) ([]run.Snapshot, error) {
	r.candidatesCalls.Add(1)
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.candidateErrs) > 0 {
		err := r.candidateErrs[0]
		r.candidateErrs = r.candidateErrs[1:]
		return nil, err
	}
	out := r.candidates
	r.candidates = nil
	return out, nil
}

func (r *stubRepo) Claim(_ context.Context, s run.Snapshot) (run.View, error) {
	r.mu.Lock()
	r.claimed = append(r.claimed, s.ID)
	r.mu.Unlock()
	return run.View{Snapshot: s}, nil
}

func (r *stubRepo) RejectQueued(context.Context, run.Snapshot, string) error { return nil }

type stubLauncher struct {
	started chan string
}

func (l *stubLauncher) Start(_ context.Context, v run.View) bool {
	l.started <- v.Snapshot.ID
	return true
}

func TestSchedulerRetriesTransientCheckAndCandidatesErrors(t *testing.T) {
	repo := &stubRepo{
		checkErrs:     []error{context.DeadlineExceeded, errors.New("connection reset by peer")},
		candidateErrs: []error{errors.New("i/o timeout")},
		candidates:    []run.Snapshot{{ID: "run-recovered"}},
	}
	launcher := &stubLauncher{started: make(chan string, 1)}
	s := &Scheduler{
		Repo:           repo,
		Launcher:       launcher,
		PollInterval:   10 * time.Millisecond,
		InitialBackoff: 5 * time.Millisecond,
		MaxBackoff:     20 * time.Millisecond,
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- s.Run(ctx)
	}()

	select {
	case id := <-launcher.started:
		if id != "run-recovered" {
			t.Fatalf("unexpected started run id: %s", id)
		}
	case err := <-done:
		t.Fatalf("scheduler exited prematurely on transient error: %v", err)
	case <-time.After(2 * time.Second):
		cancel()
		t.Fatal("timed out waiting for scheduler to recover and claim run")
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("expected nil on clean cancel, got %v", err)
	}
	if repo.checkCalls.Load() < 3 {
		t.Fatalf("expected >= 3 check calls after retries, got %d", repo.checkCalls.Load())
	}
}

func TestSchedulerStopsOnPermanentUnavailableError(t *testing.T) {
	repo := &stubRepo{
		checkErrs: []error{run.ErrUnavailable},
	}
	launcher := &stubLauncher{started: make(chan string, 1)}
	s := &Scheduler{
		Repo:           repo,
		Launcher:       launcher,
		PollInterval:   10 * time.Millisecond,
		InitialBackoff: 5 * time.Millisecond,
		MaxBackoff:     20 * time.Millisecond,
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	err := s.Run(ctx)
	if !errors.Is(err, run.ErrUnavailable) {
		t.Fatalf("expected run.ErrUnavailable, got %v", err)
	}
}
