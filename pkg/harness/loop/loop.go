// Package loop owns the single ReAct execution loop driven purely by Port
// abstractions and declarative ToolCapabilities (zero business tool name hardcoding).
package loop

import (
	"context"
	"encoding/json"
	"errors"
	"sync"

	"github.com/imalimin/mass/pkg/harness/core"
)

type ContextPreparer interface {
	Prepare(ctx context.Context) (core.PreparedContext, error)
}

type ContextCompactor interface {
	EmergencyCompact(ctx context.Context, failed core.PreparedContext) (core.PreparedContext, error)
}

type ModelCaller interface {
	Call(ctx context.Context, prepared core.PreparedContext) (core.ModelReply, error)
}

type ToolDispatcher interface {
	DispatchAndRecord(ctx context.Context, call core.ToolCall) error
	Capabilities(toolName string) (core.ToolCapabilities, bool)
}

type RunControl interface {
	Check(ctx context.Context) error
	Usage() core.Usage
}

// Executor runs the bounded ReAct loop and returns Outcome without mutating host run status.
type Executor struct {
	Planner     ContextPreparer
	Model       ModelCaller
	Tools       ToolDispatcher
	Control     RunControl
	MaxSteps    int
	Compression string
}

type indexedCall struct {
	call    core.ToolCall
	ordinal int
	total   int
}

func (e *Executor) Execute(ctx context.Context, stepsCompleted int) (core.Outcome, error) {
	maxSteps := e.MaxSteps
	if maxSteps <= 0 {
		maxSteps = 1
	}
	for step := stepsCompleted; step < maxSteps; step++ {
		if e.Control != nil {
			if err := e.Control.Check(ctx); err != nil {
				return core.Outcome{}, err
			}
		}
		prepared, err := e.Planner.Prepare(ctx)
		var reply core.ModelReply
		if err == nil {
			reply, err = e.Model.Call(ctx, prepared)
		}
		if errors.Is(err, core.ErrOverflow) && e.Compression == core.CompressionSummary {
			if compactor, ok := e.Planner.(ContextCompactor); ok {
				if e.Control != nil {
					if checkErr := e.Control.Check(ctx); checkErr != nil {
						return core.Outcome{}, checkErr
					}
				}
				compacted, compactErr := compactor.EmergencyCompact(ctx, prepared)
				if compactErr != nil {
					return core.Outcome{}, compactErr
				}
				reply, err = e.Model.Call(ctx, compacted)
			}
		}
		if err != nil {
			return core.Outcome{}, err
		}

		if len(reply.Message.ToolCalls) == 0 {
			if reply.ResponseEventID == "" || reply.FinishReason != "stop" {
				return core.Outcome{}, core.ErrProtocol
			}
			var usage core.Usage
			if e.Control != nil {
				usage = e.Control.Usage()
			} else {
				usage = reply.Usage
			}
			return core.Outcome{
				Status:               "succeeded",
				FinalResponseEventID: reply.ResponseEventID,
				FinalText:            reply.Message.Content,
				StepsCompleted:       step + 1,
				Usage:                usage,
			}, nil
		}

		totalCalls := len(reply.Message.ToolCalls)
		var regular, suspendCalls []indexedCall
		for idx, call := range reply.Message.ToolCalls {
			if call.ResponseEventID != reply.ResponseEventID {
				return core.Outcome{}, core.ErrProtocol
			}
			ic := indexedCall{call: call, ordinal: idx + 1, total: totalCalls}
			caps, _ := e.Tools.Capabilities(call.Name)
			if caps.SuspendsRun {
				suspendCalls = append(suspendCalls, ic)
			} else {
				regular = append(regular, ic)
			}
		}

		if err := e.dispatchRegular(ctx, regular); err != nil {
			return core.Outcome{}, err
		}

		suspendCtx := ctx
		if len(suspendCalls) > 1 {
			suspendCtx = core.WithRejectSuspend(ctx)
		}
		for _, ic := range suspendCalls {
			if e.Control != nil {
				if err := e.Control.Check(ctx); err != nil {
					return core.Outcome{}, err
				}
			}
			callCtx := suspendCtx
			if ic.ordinal > core.MaxToolCallsPerStep {
				callCtx = core.WithRejectToolLimit(ctx, ic.ordinal, ic.total, core.MaxToolCallsPerStep)
			}
			if err := e.Tools.DispatchAndRecord(callCtx, ic.call); err != nil {
				var waitErr *core.WaitingInputError
				if errors.As(err, &waitErr) {
					interaction := waitErr.Interaction
					var usage core.Usage
					if e.Control != nil {
						usage = e.Control.Usage()
					}
					return core.Outcome{
						Status:             "waiting_input",
						PendingInteraction: &interaction,
						StepsCompleted:     step + 1,
						Usage:              usage,
					}, nil
				}
				return core.Outcome{}, err
			}
		}
	}
	return core.Outcome{}, core.ErrBudget
}

func (e *Executor) isParallelBatchCall(call core.ToolCall) bool {
	caps, ok := e.Tools.Capabilities(call.Name)
	if !ok || !caps.ParallelSafe {
		return false
	}
	if call.Name != core.SubagentTool {
		return true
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
		return args.Mode == core.SubagentModeReadOnly
	}
	return args.Mode == "" || args.Mode == core.SubagentModeReadOnly
}

func (e *Executor) dispatchRegular(ctx context.Context, regular []indexedCall) error {
	compacted := false
	for i := 0; i < len(regular); {
		ic := regular[i]
		if ic.ordinal > core.MaxToolCallsPerStep || !e.isParallelBatchCall(ic.call) {
			if e.Control != nil {
				if err := e.Control.Check(ctx); err != nil {
					return err
				}
			}
			callCtx := ctx
			if ic.ordinal > core.MaxToolCallsPerStep {
				callCtx = core.WithRejectToolLimit(ctx, ic.ordinal, ic.total, core.MaxToolCallsPerStep)
			} else if ic.call.Name == core.CompactContextTool {
				if compacted {
					callCtx = core.WithRejectCompact(ctx)
				}
				compacted = true
			}
			if err := e.Tools.DispatchAndRecord(callCtx, ic.call); err != nil {
				return err
			}
			i++
			continue
		}

		end := i + 1
		for end < len(regular) && regular[end].ordinal <= core.MaxToolCallsPerStep && e.isParallelBatchCall(regular[end].call) {
			end++
		}
		batch := regular[i:end]
		i = end

		if len(batch) == 1 {
			if e.Control != nil {
				if err := e.Control.Check(ctx); err != nil {
					return err
				}
			}
			if err := e.Tools.DispatchAndRecord(ctx, batch[0].call); err != nil {
				return err
			}
			continue
		}

		if e.Control != nil {
			if err := e.Control.Check(ctx); err != nil {
				return err
			}
		}
		batchCtx, cancel := context.WithCancelCause(ctx)
		errs := make([]error, len(batch))
		var wg sync.WaitGroup
		for idx, item := range batch {
			wg.Add(1)
			go func(pos int, c core.ToolCall) {
				defer wg.Done()
				if err := e.Tools.DispatchAndRecord(batchCtx, c); err != nil {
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
