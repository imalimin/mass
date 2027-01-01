package tool

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/imalimin/mass/pkg/harness/core"
)

const maxToolResultBytes = 2 << 20

// BudgetController abstracts budget reservation for tool calls.
type BudgetController interface {
	Check(context.Context) error
	Reserve(ctx context.Context, id, kind string, upper int64) error
}

// Dispatcher validates model-issued ToolCalls, executes their ToolHandler,
// emits Observer lifecycle events, and persists ToolOutcome records to RunStore.
type Dispatcher struct {
	Registry   *Registry
	Enabled    []string
	Budget     BudgetController
	Store      core.RunStore
	Observer   core.Observer
	Schemas    *SchemaPool
	SessionID  string
	RunID      string
	SubagentID string
}

func (d *Dispatcher) obs() core.Observer {
	if d.Observer != nil {
		return d.Observer
	}
	return core.NopObserver{}
}

func (d *Dispatcher) schemas() *SchemaPool {
	if d.Schemas != nil {
		return d.Schemas
	}
	return defaultSchemas
}

// Capabilities looks up the ToolCapabilities of toolName if registered and enabled.
func (d *Dispatcher) Capabilities(toolName string) (core.ToolCapabilities, bool) {
	if d.Registry == nil {
		return core.ToolCapabilities{}, false
	}
	h, ok := d.Registry.Get(toolName)
	if !ok {
		return core.ToolCapabilities{}, false
	}
	return h.Spec().Capabilities, true
}

// DispatchAndRecord validates, runs, observes, and persists one tool invocation.
// If the handler returns *core.WaitingInputError, the error is propagated directly
// without writing a terminal ToolOutcome so the host can later inject the answer.
func (d *Dispatcher) DispatchAndRecord(ctx context.Context, call core.ToolCall) (core.ToolResult, error) {
	if call.ResponseEventID == "" {
		return core.ToolResult{}, core.ErrTool
	}
	var result core.ToolResult
	var actionErr error
	var elapsed *int64
	var isReadOnly bool

	if limitReject, rejected := core.RejectToolLimit(ctx); rejected {
		detail := fmt.Sprintf("Tool call rejected: exceeded the maximum of %d tool calls per step (call %d of %d). This call was not executed; invoke remaining tools in the next step.",
			limitReject.Limit, limitReject.Ordinal, limitReject.Total)
		raw, _ := json.Marshal(map[string]string{"error_detail": detail})
		result = core.ToolResult{
			Status:     "failed",
			Error:      "tool_limit_exceeded",
			SideEffect: "none",
			Complete:   true,
			Data:       raw,
		}
	} else if preReject, rejected := core.RejectPreDelivery(ctx); rejected {
		raw, _ := json.Marshal(map[string]string{
			"blocked_by_gate": preReject.GateName,
			"error_detail":    preReject.Detail,
		})
		result = core.ToolResult{
			Status:     "failed",
			Error:      "pre_delivery_verification_failed",
			SideEffect: "none",
			Complete:   true,
			Data:       raw,
		}
	} else {
		if d.Budget != nil {
			if err := d.Budget.Reserve(ctx, call.ID, "tool", 0); err != nil {
				return core.ToolResult{}, err
			}
		}
		handler, allowed := d.resolveEnabled(call.Name)
		if !allowed || handler == nil {
			avail := d.enabledNames()
			detail := fmt.Sprintf("Tool %q is not available in this session. Available tools: %s.", call.Name, strings.Join(avail, ", "))
			if len(avail) == 0 {
				detail = fmt.Sprintf("Tool %q is not available in this session. No tools are enabled; respond directly with text.", call.Name)
			}
			raw, _ := json.Marshal(map[string]string{"error_detail": detail})
			result = core.ToolResult{
				Status:     "failed",
				Error:      "unsupported_tool",
				SideEffect: "none",
				Complete:   true,
				Data:       raw,
			}
		} else {
			spec := handler.Spec()
			isReadOnly = spec.Capabilities.ReadOnly
			var args any
			var argErr error
			if len(spec.Schema) > 0 {
				compiled, err := d.schemas().Compile(spec.Schema)
				if err != nil {
					return core.ToolResult{}, fmt.Errorf("%w: %v", core.ErrProtocol, err)
				}
				argErr = json.Unmarshal([]byte(call.Arguments), &args)
				if argErr == nil {
					argErr = compiled.Validate(args)
				}
			} else {
				argErr = json.Unmarshal([]byte(call.Arguments), &args)
			}
			argsMap, isObj := args.(map[string]any)
			if argErr == nil && !isObj {
				argErr = errors.New("arguments must be a JSON object")
			}
			if argErr != nil {
				detail := fmt.Sprintf("Invalid %s arguments: %.1024s", call.Name, argErr)
				if !json.Valid([]byte(call.Arguments)) {
					detail = fmt.Sprintf("Invalid %s arguments: malformed JSON (%.512s). Re-emit valid JSON with properly escaped quotes and backslashes; for large edits, split into smaller chunks.", call.Name, argErr)
				}
				raw, _ := json.Marshal(map[string]string{"error_detail": detail})
				result = core.ToolResult{
					Status:     "failed",
					Error:      "invalid_tool_input",
					SideEffect: "none",
					Complete:   true,
					Data:       raw,
				}
			} else {
				d.obs().Emit(ctx, core.Event{
					Kind:       core.EventToolStarted,
					Timestamp:  time.Now().UTC(),
					SessionID:  d.SessionID,
					RunID:      d.RunID,
					SubagentID: d.SubagentID,
					CallID:     call.ID,
					ToolName:   call.Name,
					Status:     "running",
				})
				startedAt := time.Now()
				execCtx := core.WithToolExecScope(ctx, core.ToolExecScope{
					SessionID:      d.SessionID,
					RunID:          d.RunID,
					SubagentID:     d.SubagentID,
					SummaryThrough: core.ContextSummaryThrough(ctx),
				})
				result, actionErr = handler.Execute(execCtx, call, argsMap)
				ms := time.Since(startedAt).Milliseconds()
				elapsed = &ms
			}
		}
	}

	// Pass through WaitingInputError without writing a completed ToolOutcome.
	var waitErr *core.WaitingInputError
	if errors.As(actionErr, &waitErr) {
		d.obs().Emit(ctx, core.Event{
			Kind:       core.EventToolWaitingInput,
			Timestamp:  time.Now().UTC(),
			SessionID:  d.SessionID,
			RunID:      d.RunID,
			SubagentID: d.SubagentID,
			CallID:     call.ID,
			ToolName:   call.Name,
			DurationMS: elapsed,
			Status:     "waiting_input",
		})
		return core.ToolResult{}, waitErr
	}

	if actionErr != nil && result.Status == "" {
		code := "tool_failed"
		effect := "unknown"
		if isReadOnly {
			effect = "none"
		}
		detailText := ""
		if errors.Is(actionErr, fs.ErrNotExist) {
			code = "file_not_found"
			effect = "none"
		}
		if errors.Is(actionErr, core.ErrConflict) {
			code = "file_conflict"
			effect = "none"
		}
		if errors.Is(actionErr, core.ErrInvalid) {
			code = "invalid_tool_input"
			effect = "none"
		}
		if errors.Is(actionErr, core.ErrIntegrity) {
			code = "content_unavailable"
			effect = "none"
		}
		var te *core.ToolError
		if errors.As(actionErr, &te) {
			code = te.Code
			effect = te.Effect
			detailText = te.Detail
		}
		if errors.Is(actionErr, core.ErrOverflow) {
			code = "tool_limit_exceeded"
			effect = "none"
		}
		data := json.RawMessage(`{}`)
		if detailText != "" {
			data, _ = json.Marshal(map[string]string{"error_detail": detailText})
		}
		result = core.ToolResult{
			CallID:     call.ID,
			Status:     "failed",
			Error:      code,
			SideEffect: effect,
			Complete:   true,
			Data:       data,
		}
	}

	result.CallID = call.ID
	raw, _ := json.Marshal(result)
	if len(raw) > maxToolResultBytes {
		return core.ToolResult{}, core.ErrOverflow
	}

	resultCopy := result
	recordCtx := ctx
	if ctx.Err() != nil {
		var cancel context.CancelFunc
		recordCtx, cancel = context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
	}

	d.obs().Emit(recordCtx, core.Event{
		Kind:       core.EventToolCompleted,
		Timestamp:  time.Now().UTC(),
		SessionID:  d.SessionID,
		RunID:      d.RunID,
		SubagentID: d.SubagentID,
		CallID:     call.ID,
		ToolName:   call.Name,
		DurationMS: elapsed,
		Status:     result.Status,
		Error:      result.Error,
		ToolResult: &resultCopy,
	})

	if d.Store != nil {
		if err := d.Store.Append(recordCtx, d.SessionID, core.Record{
			EventID:    uuid.NewString(),
			RunID:      d.RunID,
			OccurredAt: time.Now().UTC(),
			Kind:       core.RecordToolOutcome,
			ToolOutcome: &core.ToolOutcomeRecord{
				CallID:          call.ID,
				NativeCallID:    call.NativeID,
				ResponseEventID: call.ResponseEventID,
				ToolName:        call.Name,
				Status:          result.Status,
				Error:           result.Error,
				SideEffect:      result.SideEffect,
				DurationMS:      elapsed,
				Complete:        result.Complete,
				Truncated:       result.Truncated,
				Data:            result.Data,
				SpilledOutputs:  result.SpilledOutputs,
				Images:          result.Images,
			},
		}); err != nil {
			return result, err
		}
	}

	if result.SideEffect == "unknown" {
		if errors.Is(actionErr, core.ErrCodeTimeout) || errors.Is(actionErr, core.ErrNetworkTimeout) {
			return result, actionErr
		}
		return result, core.ErrUnknownEffect
	}
	if actionErr != nil && ctx.Err() != nil {
		if cause := context.Cause(ctx); cause != nil {
			return result, cause
		}
		return result, actionErr
	}
	return result, nil
}

func (d *Dispatcher) resolveEnabled(name string) (core.ToolHandler, bool) {
	if d.Registry == nil {
		return nil, false
	}
	if len(d.Enabled) > 0 {
		found := false
		for _, n := range d.Enabled {
			if n == name {
				found = true
				break
			}
		}
		if !found {
			return nil, false
		}
	}
	return d.Registry.Get(name)
}

func (d *Dispatcher) enabledNames() []string {
	if len(d.Enabled) > 0 {
		return append([]string(nil), d.Enabled...)
	}
	if d.Registry != nil {
		return d.Registry.Names()
	}
	return nil
}
