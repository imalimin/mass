package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"runtime/debug"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/imalimin/mass/internal/diagnostic"
	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/domain/storage"
	"github.com/imalimin/mass/pkg/harness"
)

type Runner interface {
	Execute(context.Context, run.Snapshot) (run.Outcome, error)
}

type Guard interface {
	SubscribeAccess(context.Context, string, string) (context.Context, func())
}

type Coordinator interface {
	CheckRun(context.Context, run.Snapshot) error
}

type Workspaces interface {
	Ensure(context.Context, run.Snapshot) ([]string, error)
}

const (
	checkTimeout       = 3 * time.Second
	maxPanicStackBytes = 8192
)

func formatPanicStack(stack []byte) string {
	if len(stack) <= maxPanicStackBytes {
		return string(stack)
	}
	cut := stack[:maxPanicStackBytes]
	for len(cut) > 0 && !utf8.Valid(cut) {
		cut = cut[:len(cut)-1]
	}
	return string(cut) + "...(truncated)"
}

type Finisher interface {
	Finish(context.Context, run.Snapshot, run.CleanupPlan) error
}

type activeEntry struct {
	cancel context.CancelCauseFunc
	lane   string
}

type Supervisor struct {
	DiagnosticLog  *diagnostic.Store
	Guard          Guard
	Coordinator    Coordinator
	Workspaces     Workspaces
	Finisher       Finisher
	NewRunner      func(context.Context, run.Snapshot, time.Time, []string) (Runner, error)
	CleanupTimeout time.Duration
	MaxConcurrent  int
	OnDone         func()
	mu             sync.Mutex
	active         map[string]activeEntry
	wg             sync.WaitGroup
	Fault          func(error)
}

func (s *Supervisor) Start(parent context.Context, v run.View) bool {
	s.mu.Lock()
	if s.active == nil {
		s.active = map[string]activeEntry{}
	}
	if _, exists := s.active[v.ID]; exists {
		s.mu.Unlock()
		return false
	}
	if s.MaxConcurrent > 0 && len(s.active) >= s.MaxConcurrent {
		s.mu.Unlock()
		return false
	}
	ctx, cancel := context.WithCancelCause(parent)
	s.active[v.ID] = activeEntry{cancel: cancel, lane: run.NormalizeRunLane(v.Lane)}
	s.wg.Add(1)
	s.mu.Unlock()
	go func() {
		defer s.wg.Done()
		defer func() {
			s.mu.Lock()
			delete(s.active, v.ID)
			onDone := s.OnDone
			s.mu.Unlock()
			cancel(nil)
			if onDone != nil {
				onDone()
			}
		}()
		s.run(ctx, v)
	}()
	return true
}

func (s *Supervisor) ActiveCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.active)
}

func (s *Supervisor) ActiveLaneCount(lane string) int {
	lane = run.NormalizeRunLane(lane)
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, entry := range s.active {
		if entry.lane == lane {
			n++
		}
	}
	return n
}

func (s *Supervisor) Cancel(id string) {
	s.mu.Lock()
	entry, ok := s.active[id]
	s.mu.Unlock()
	if ok && entry.cancel != nil {
		entry.cancel(run.ErrCancelled)
	}
}

func (s *Supervisor) ActiveIDs() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.active) == 0 {
		return nil
	}
	ids := make([]string, 0, len(s.active))
	for id := range s.active {
		ids = append(ids, id)
	}
	return ids
}

func (s *Supervisor) Stop() {
	s.mu.Lock()
	for _, entry := range s.active {
		if entry.cancel != nil {
			entry.cancel(nil)
		}
	}
	s.mu.Unlock()
}

func (s *Supervisor) Wait(ctx context.Context) error {
	done := make(chan struct{})
	go func() { s.wg.Wait(); close(done) }()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Code maps both domain run errors and pkg/harness semantic errors to MASS API error codes.
func Code(err error) string {
	if err == nil {
		return ""
	}
	for _, candidate := range []error{
		run.ErrCodeTimeout, harness.ErrCodeTimeout,
		run.ErrNetworkTimeout, harness.ErrNetworkTimeout,
		run.ErrUnknownEffect, harness.ErrUnknownEffect,
		run.ErrBudget, harness.ErrBudget,
		run.ErrOverflow, harness.ErrOverflow,
		run.ErrCancelled, harness.ErrCancelled,
		run.ErrProtocol, harness.ErrProtocol,
		run.ErrOutputTruncated, harness.ErrOutputTruncated,
		run.ErrTool, harness.ErrTool,
		run.ErrUnavailable, harness.ErrUnavailable,
		run.ErrPermission,
		run.ErrVisionUnsupported, harness.ErrVisionUnsupported,
		storage.ErrWorkspace, harness.ErrWorkspace,
		harness.ErrVerificationFailed,
	} {
		if errors.Is(err, candidate) {
			return candidate.Error()
		}
	}
	switch err.Error() {
	case "forbidden", "not_found", "unauthenticated":
		return "permission_revoked"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "run_timeout"
	}
	if errors.Is(err, context.Canceled) {
		return "interrupted"
	}
	return "execution_failed"
}

func failureDetail(source, defaultStage string, err, probeErr error, started, failedAt time.Time, timeout time.Duration) *run.FailureDetail {
	detail := &run.FailureDetail{
		Source: source, Stage: defaultStage, Reason: Code(err), FailedAt: failedAt.UTC(),
		DurationMS: max(0, failedAt.Sub(started).Milliseconds()), TimeoutMS: max(0, timeout.Milliseconds()),
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(probeErr, context.DeadlineExceeded) {
		detail.Reason = "deadline_exceeded"
	}
	var check *run.CheckError
	if errors.As(err, &check) {
		if check.Stage != "" {
			detail.Stage = check.Stage
		}
		detail.MySQLCode = check.MySQLCode
	}
	if detail.Reason == "execution_failed" && detail.MySQLCode == 0 {
		if cause := diagnostic.Cause(err); cause != "" && cause != "unknown" {
			detail.Reason = cause
		}
	}
	return detail
}

func (s *Supervisor) run(parent context.Context, v run.View) {
	snapshot := v.Snapshot
	if tracker, ok := s.Workspaces.(interface {
		BeginRun(string, string)
		EndRun(string, string)
	}); ok {
		tracker.BeginRun(snapshot.SpaceID, snapshot.SessionID)
		defer tracker.EndRun(snapshot.SpaceID, snapshot.SessionID)
	}
	outcome := run.Outcome{Status: "failed", Error: "interrupted"}
	workspaceReady := false
	var missingLocalFiles []string
	runTimeout := time.Duration(snapshot.Definition.TimeoutSeconds) * time.Second
	runStarted := time.Now()
	ctx, stop := context.WithTimeout(diagnostic.WithRun(parent, s.DiagnosticLog, snapshot), runTimeout)
	defer func() {
		if rec := recover(); rec != nil {
			now := time.Now().UTC()
			outcome = run.Outcome{
				Status: "failed",
				Error:  "executor_panic",
				FailureDetail: &run.FailureDetail{
					Source:     "supervisor",
					Stage:      "executing",
					Reason:     "executor_panic",
					FailedAt:   now,
					DurationMS: max(0, now.Sub(runStarted).Milliseconds()),
					TimeoutMS:  max(0, runTimeout.Milliseconds()),
				},
			}
			diagnostic.Record(ctx, "error", "run.interrupted", "reason=executor_panic panic=%q stack=%s", fmt.Sprint(rec), formatPanicStack(debug.Stack()))
		}
		if outcome.FailureDetail == nil && outcome.Status == "failed" && outcome.Error == "run_timeout" && errors.Is(ctx.Err(), context.DeadlineExceeded) {
			deadline, _ := ctx.Deadline()
			outcome.FailureDetail = failureDetail("run_deadline", "executing", ctx.Err(), nil, runStarted, deadline, runTimeout)
		}
		cleanup, cancel := context.WithTimeout(context.Background(), s.CleanupTimeout)
		defer cancel()
		plan := run.CleanupPlan{
			Outcome:           outcome,
			WorkspaceReady:    workspaceReady,
			WorkspaceDirty:    snapshot.WorkspaceCleanup,
			MissingLocalFiles: missingLocalFiles,
		}
		if err := s.Finisher.Finish(cleanup, snapshot, plan); err != nil {
			if s.Fault != nil {
				s.Fault(&RuntimeFault{
					Component: "supervisor", Stage: "finalize", RunID: snapshot.ID, SessionID: snapshot.SessionID, Err: err,
				})
			}
			diagnostic.Record(ctx, "error", "run.finalize_failed", "cause=%s", diagnostic.Cause(err))
		}
	}()
	defer stop()
	authorized, unwatch := s.Guard.SubscribeAccess(ctx, snapshot.ActorID, snapshot.SpaceID)
	defer unwatch()
	checkStarted := time.Now()
	probe, cancel := context.WithTimeout(authorized, checkTimeout)
	err := s.Coordinator.CheckRun(probe, snapshot)
	failedAt, probeErr := time.Now(), probe.Err()
	cancel()
	var detail *run.FailureDetail
	if err != nil && authorized.Err() == nil {
		detail = failureDetail("start_check", "start_check", err, probeErr, checkStarted, failedAt, checkTimeout)
		err = diagnostic.Failure(ctx, "run.start_failed", err, "stage=start_check timeout_ms=%d", checkTimeout.Milliseconds())
	}
	if err == nil && authorized.Err() == nil {
		restoreStarted := time.Now()
		missingLocalFiles, err = s.Workspaces.Ensure(authorized, snapshot)
		if err != nil && authorized.Err() == nil {
			detail = failureDetail("workspace_restore", "restore", err, nil, restoreStarted, time.Now(), 0)
			err = diagnostic.Failure(ctx, "workspace.operation_failed", err, "stage=restore")
		}
		if err == nil {
			if snapshot.WorkspaceCleanup {
				workspaceReady = true
			}
			started := time.Now()
			if v.StartedAt != nil && snapshot.StepsCompleted == 0 {
				started = *v.StartedAt
			}
			initStarted := time.Now()
			var runner Runner
			if runner, err = s.NewRunner(authorized, snapshot, started, missingLocalFiles); err == nil {
				workspaceReady = true
				outcome, err = runner.Execute(authorized, snapshot)
			} else if authorized.Err() == nil {
				detail = failureDetail("runner_init", "runner_init", err, nil, initStarted, time.Now(), 0)
				err = diagnostic.Failure(ctx, "run.start_failed", err, "stage=runner_init")
			}
		}
	}
	if cause := context.Cause(authorized); cause != nil {
		parentCause := context.Cause(parent)
		switch {
		case parent.Err() != nil && parentCause != nil && !errors.Is(parentCause, context.Canceled):
			var fault *RuntimeFault
			if errors.As(parentCause, &fault) {
				diagnostic.Record(ctx, "warn", "run.interrupted", "reason=runtime_fault component=%s stage=%s cause=%s",
					fault.Component, fault.Stage, diagnostic.Cause(fault.Err))
			} else {
				diagnostic.Record(ctx, "warn", "run.interrupted", "reason=runtime_fault cause=%s", diagnostic.Cause(parentCause))
			}
		case errors.Is(cause, context.Canceled) && parent.Err() != nil:
			diagnostic.Record(ctx, "warn", "run.interrupted", "reason=service_stopping")
		case errors.Is(cause, context.DeadlineExceeded) && errors.Is(ctx.Err(), context.DeadlineExceeded):
			diagnostic.Record(ctx, "warn", "run.interrupted", "reason=deadline_exceeded elapsed_ms=%d max_ms=%d", time.Since(runStarted).Milliseconds(), runTimeout.Milliseconds())
		default:
			diagnostic.Record(ctx, "warn", "run.interrupted", "reason=%s", diagnostic.Cause(cause))
		}
		err = cause
		detail = nil
	}
	if err != nil {
		outcome = run.Outcome{Status: "failed", Error: Code(err), FailureDetail: detail}
		if errors.Is(err, run.ErrCancelled) || errors.Is(err, harness.ErrCancelled) {
			outcome.Status = "cancelled"
		}
	}
	if outcome.Status == "" {
		outcome = run.Outcome{Status: "failed", Error: "execution_failed"}
	}
}
