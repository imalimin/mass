// Package orchestrator owns the MASS platform control plane: multi-node run
// scheduling, run execution lifetime supervision, access revocation watching,
// workspace snapshot restoration, and CleanupPlan finalization.
package orchestrator

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/imalimin/mass/internal/domain/run"
)

type SchedulerRepository interface {
	Check(context.Context) error
	Candidates(context.Context, int) ([]run.Snapshot, error)
	Claim(context.Context, run.Snapshot) (run.View, error)
	RejectQueued(context.Context, run.Snapshot, string) error
}

type Launcher interface {
	Start(context.Context, run.View) bool
}

type activeCounter interface {
	ActiveCount() int
}

const DefaultMaxConcurrentRuns = 16

type Scheduler struct {
	Repo           SchedulerRepository
	Launcher       Launcher
	Logger         *slog.Logger
	MaxConcurrent  int
	PollInterval   time.Duration
	InitialBackoff time.Duration
	MaxBackoff     time.Duration
	mu             sync.Mutex
	wake           chan struct{}
	stopped        bool
	fault          error
}

func (s *Scheduler) Notify() {
	s.mu.Lock()
	if s.wake == nil {
		s.wake = make(chan struct{}, 1)
	}
	ch := s.wake
	s.mu.Unlock()
	select {
	case ch <- struct{}{}:
	default:
	}
}

func (s *Scheduler) Ready(ctx context.Context) error {
	s.mu.Lock()
	stop := s.stopped
	fault := s.fault
	s.mu.Unlock()
	if stop || fault != nil {
		return run.ErrUnavailable
	}
	return s.Repo.Check(ctx)
}

func (s *Scheduler) Fault(err error) { s.mu.Lock(); s.fault = err; s.mu.Unlock() }

func (s *Scheduler) pollInterval() time.Duration {
	if s.PollInterval > 0 {
		return s.PollInterval
	}
	return 300 * time.Millisecond
}

func (s *Scheduler) nextBackoff(cur time.Duration) time.Duration {
	init := s.InitialBackoff
	if init <= 0 {
		init = 500 * time.Millisecond
	}
	maxDelay := s.MaxBackoff
	if maxDelay <= 0 {
		maxDelay = 5 * time.Second
	}
	if cur <= 0 {
		return init
	}
	next := cur * 2
	if next > maxDelay {
		return maxDelay
	}
	return next
}

func (s *Scheduler) sleepBackoff(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func (s *Scheduler) Run(ctx context.Context) error {
	s.Notify()
	ticker := time.NewTicker(s.pollInterval())
	defer ticker.Stop()
	defer func() { s.mu.Lock(); s.stopped = true; s.mu.Unlock() }()
	var backoff time.Duration
	handleErr := func(stage string, candidate run.Snapshot, err error) (fatal error, retry bool) {
		if ctx.Err() != nil {
			return nil, false
		}
		if errors.Is(err, run.ErrUnavailable) {
			return &RuntimeFault{
				Component: "scheduler", Stage: stage, RunID: candidate.ID, SessionID: candidate.SessionID, Err: err,
			}, false
		}
		backoff = s.nextBackoff(backoff)
		if s.Logger != nil {
			s.Logger.Warn("scheduler transient error; retrying", "stage", stage, "backoff_ms", backoff.Milliseconds(), "error", err)
		}
		if !s.sleepBackoff(ctx, backoff) {
			return nil, false
		}
		return nil, true
	}
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		case <-s.wake:
		}
		if err := s.Ready(ctx); err != nil {
			if fatal, retry := handleErr("ready", run.Snapshot{}, err); retry {
				continue
			} else {
				return fatal
			}
		}
		batchLimit := 100
		if s.MaxConcurrent > 0 {
			if counter, ok := s.Launcher.(activeCounter); ok {
				avail := s.MaxConcurrent - counter.ActiveCount()
				if avail <= 0 {
					continue
				}
				if avail < batchLimit {
					batchLimit = avail
				}
			}
		}
		candidates, err := s.Repo.Candidates(ctx, batchLimit)
		if err != nil {
			if fatal, retry := handleErr("candidates", run.Snapshot{}, err); retry {
				continue
			} else {
				return fatal
			}
		}
		if backoff > 0 {
			if s.Logger != nil {
				s.Logger.Info("scheduler recovered after transient error")
			}
			backoff = 0
		}
		for _, candidate := range candidates {
			if s.MaxConcurrent > 0 {
				if counter, ok := s.Launcher.(activeCounter); ok && counter.ActiveCount() >= s.MaxConcurrent {
					break
				}
			}
			view, err := s.Repo.Claim(ctx, candidate)
			if err != nil {
				if errors.Is(err, run.ErrState) || errors.Is(err, run.ErrCancelled) {
					continue
				}
				if err.Error() == "forbidden" || err.Error() == "not_found" {
					if rejErr := s.Repo.RejectQueued(ctx, candidate, "permission_revoked"); rejErr != nil {
						if fatal, retry := handleErr("reject_queued", candidate, rejErr); retry {
							break
						} else {
							return fatal
						}
					}
					continue
				}
				if fatal, retry := handleErr("claim", candidate, err); retry {
					break
				} else {
					return fatal
				}
			}
			if !s.Launcher.Start(ctx, view) {
				return &RuntimeFault{
					Component: "scheduler", Stage: "launch", RunID: candidate.ID, SessionID: candidate.SessionID, Err: run.ErrUnavailable,
				}
			}
		}
	}
}
