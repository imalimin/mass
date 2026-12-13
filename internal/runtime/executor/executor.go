// Package executor owns the only ReAct loop and returns outcomes, never status writes.
package executor

import (
	"context"
	"encoding/json"
	"errors"
	"sync"

	"github.com/imalimin/mass/internal/diagnostic"
	"github.com/imalimin/mass/internal/domain/run"
)

type ContextPreparer interface {
	Prepare(context.Context, run.Snapshot) (run.Prepared, error)
}
type ContextCompactor interface {
	EmergencyCompact(context.Context, run.Snapshot, run.Prepared) (run.Prepared, error)
}
type ModelCaller interface {
	Call(context.Context, run.Snapshot, run.Prepared) (run.Reply, error)
}
type ToolDispatcher interface {
	DispatchAndRecord(context.Context, run.Snapshot, run.Call) error
}
type RunControl interface{ Check(context.Context) error }
type Executor struct {
	Planner ContextPreparer
	Model   ModelCaller
	Tools   ToolDispatcher
	Control RunControl
}

func (e *Executor) Execute(ctx context.Context, s run.Snapshot) (run.Outcome, error) {
	for step := s.StepsCompleted; step < s.Definition.MaxSteps; step++ {
		if err := e.Control.Check(ctx); err != nil {
			return run.Outcome{}, err
		}
		prepared, err := e.Planner.Prepare(ctx, s)
		var reply run.Reply
		if err == nil {
			reply, err = e.Model.Call(ctx, s, prepared)
		}
		if errors.Is(err, run.ErrOverflow) && s.Definition.Compression == "summary" {
			if compactor, ok := e.Planner.(ContextCompactor); ok {
				if checkErr := e.Control.Check(ctx); checkErr != nil {
					return run.Outcome{}, checkErr
				}
				compacted, compactErr := compactor.EmergencyCompact(ctx, s, prepared)
				if compactErr != nil {
					return run.Outcome{}, compactErr
				}
				reply, err = e.Model.Call(ctx, s, compacted)
			}
		}
		if err != nil {
			return run.Outcome{}, err
		}
		if len(reply.Message.ToolCalls) == 0 {
			if reply.ResponseEventID == "" || reply.FinishReason != "stop" {
				return run.Outcome{}, run.ErrProtocol
			}
			return run.Outcome{Status: "succeeded", FinalResponseEventID: reply.ResponseEventID}, nil
		}
		totalCalls := len(reply.Message.ToolCalls)
		var regular, askCalls []indexedCall
		for idx, call := range reply.Message.ToolCalls {
			if call.ResponseEventID != reply.ResponseEventID {
				return run.Outcome{}, run.ErrProtocol
			}
			ic := indexedCall{call: call, ordinal: idx + 1, total: totalCalls}
			if call.Name == run.AskUserTool {
				askCalls = append(askCalls, ic)
			} else {
				regular = append(regular, ic)
			}
		}
		if err = e.dispatchRegular(ctx, s, regular); err != nil {
			return run.Outcome{}, err
		}
		askCtx := ctx
		if len(askCalls) > 1 {
			askCtx = run.WithRejectAskUser(ctx)
		}
		for _, ic := range askCalls {
			if err = e.Control.Check(ctx); err != nil {
				return run.Outcome{}, err
			}
			callCtx := askCtx
			if ic.ordinal > run.MaxToolCallsPerStep {
				callCtx = run.WithRejectToolLimit(ctx, ic.ordinal, ic.total, run.MaxToolCallsPerStep)
			}
			if err = e.Tools.DispatchAndRecord(callCtx, s, ic.call); err != nil {
				var waitErr *run.WaitingInputError
				if errors.As(err, &waitErr) {
					interaction := waitErr.Interaction
					return run.Outcome{
						Status:             "waiting_input",
						PendingInteraction: &interaction,
						StepsCompleted:     step + 1,
					}, nil
				}
				return run.Outcome{}, err
			}
		}
	}
	return run.Outcome{}, diagnostic.Failure(ctx, "run.limit_exceeded", run.ErrBudget, "limit=steps steps=%d max_steps=%d", s.Definition.MaxSteps, s.Definition.MaxSteps)
}

func isParallelSubagentCall(call run.Call) bool {
	if call.Name != run.SubagentTool {
		return false
	}
	var args struct {
		Mode     string `json:"mode"`
		Subagent string `json:"subagent"`
		ResumeID string `json:"resume_id"`
	}
	if err := json.Unmarshal([]byte(call.Arguments), &args); err != nil {
		return false
	}
	if args.ResumeID != "" {
		return false
	}
	if args.Subagent != "" {
		return args.Mode == run.SubagentModeReadOnly
	}
	return args.Mode == "" || args.Mode == run.SubagentModeReadOnly
}

type indexedCall struct {
	call    run.Call
	ordinal int
	total   int
}

func (e *Executor) dispatchRegular(ctx context.Context, s run.Snapshot, regular []indexedCall) error {
	compacted := false
	for i := 0; i < len(regular); {
		ic := regular[i]
		if ic.ordinal > run.MaxToolCallsPerStep || !isParallelSubagentCall(ic.call) {
			if err := e.Control.Check(ctx); err != nil {
				return err
			}
			callCtx := ctx
			if ic.ordinal > run.MaxToolCallsPerStep {
				callCtx = run.WithRejectToolLimit(ctx, ic.ordinal, ic.total, run.MaxToolCallsPerStep)
			} else if ic.call.Name == run.CompactContextTool {
				if compacted {
					callCtx = run.WithRejectCompact(ctx)
				}
				compacted = true
			}
			if err := e.Tools.DispatchAndRecord(callCtx, s, ic.call); err != nil {
				return err
			}
			i++
			continue
		}
		end := i + 1
		for end < len(regular) && regular[end].ordinal <= run.MaxToolCallsPerStep && isParallelSubagentCall(regular[end].call) {
			end++
		}
		batch := regular[i:end]
		i = end
		if len(batch) == 1 {
			if err := e.Control.Check(ctx); err != nil {
				return err
			}
			if err := e.Tools.DispatchAndRecord(ctx, s, batch[0].call); err != nil {
				return err
			}
			continue
		}
		if err := e.Control.Check(ctx); err != nil {
			return err
		}
		batchCtx, cancel := context.WithCancelCause(ctx)
		errs := make([]error, len(batch))
		var wg sync.WaitGroup
		for idx, item := range batch {
			wg.Add(1)
			go func(pos int, c run.Call) {
				defer wg.Done()
				if err := e.Tools.DispatchAndRecord(batchCtx, s, c); err != nil {
					errs[pos] = err
					cancel(err)
				}
			}(idx, item.call)
		}
		wg.Wait()
		cancel(nil)
		if ctx.Err() != nil {
			if cause := context.Cause(ctx); cause != nil {
				return cause
			}
			return ctx.Err()
		}
		for _, err := range errs {
			if err != nil {
				return err
			}
		}
	}
	return nil
}
