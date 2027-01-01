// Package loop owns the single ReAct execution loop driven purely by Port
// abstractions, declarative ToolCapabilities, and Event-driven Gates
// (zero business tool name hardcoding and zero circular dependencies on subagent).
package loop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/imalimin/mass/pkg/harness/core"
	"github.com/imalimin/mass/pkg/harness/gates"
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
	DispatchAndRecord(ctx context.Context, call core.ToolCall) (core.ToolResult, error)
	Capabilities(toolName string) (core.ToolCapabilities, bool)
}

type RunControl interface {
	Check(ctx context.Context) error
	Usage() core.Usage
}

// GateSubAgentSpawner abstracts isolated sub-agent execution for Gate actions,
// injected by pkg/harness/engine.go to avoid loop -> subagent -> loop import cycles.
type GateSubAgentSpawner interface {
	SpawnGateSubAgent(ctx context.Context, parentCallID string, req gates.SubAgentRequest) (gates.SubAgentResult, error)
}

// Executor runs the bounded ReAct loop and returns Outcome without mutating host run status.
type Executor struct {
	Planner              ContextPreparer
	Model                ModelCaller
	Tools                ToolDispatcher
	Control              RunControl
	Store                core.RunStore
	Observer             core.Observer
	SessionID            string
	RunID                string
	MaxSteps             int
	Compression          string
	ForceFinalOnLastStep bool
	Gates                *gates.Engine
	Facts                *gates.FactTracker
	EnvProbe             gates.EnvProbe
	SubAgentSpawn        GateSubAgentSpawner
}

type indexedCall struct {
	call    core.ToolCall
	ordinal int
	total   int
}

func (e *Executor) obs() core.Observer {
	if e.Observer != nil {
		return e.Observer
	}
	return core.NopObserver{}
}

func (e *Executor) currentUsage(fallback core.Usage) core.Usage {
	if e.Control != nil {
		return e.Control.Usage()
	}
	return fallback
}

func (e *Executor) gatesActive() bool {
	return e.Gates != nil && e.Gates.HasGates() && e.Facts != nil
}

const maxOutputTruncateRecoveries = 2

func (e *Executor) Execute(ctx context.Context, stepsCompleted int) (core.Outcome, error) {
	maxSteps := e.MaxSteps
	if maxSteps <= 0 {
		maxSteps = 1
	}
	truncateRecoveries := 0
	for step := stepsCompleted; step < maxSteps; step++ {
		if e.Control != nil {
			if err := e.Control.Check(ctx); err != nil {
				return core.Outcome{}, err
			}
		}

		// Hook 1: EventBeforeModelCall (hard termination only, before Planner.Prepare).
		if e.gatesActive() {
			e.Facts.SyncUsage(e.currentUsage(core.Usage{}))
			snap := e.Facts.Snapshot()
			snap.Step = step
			act, gateErr := e.Gates.Evaluate(ctx, gates.EventBeforeModelCall, &snap, e.EnvProbe)
			if gateErr != nil {
				return core.Outcome{}, gateErr
			}
			if act.Metadata != nil && act.Metadata["downgraded_from"] != nil {
				e.obs().Emit(ctx, core.Event{
					Kind:      core.EventDiagnostic,
					Timestamp: time.Now().UTC(),
					SessionID: e.SessionID,
					RunID:     e.RunID,
					Step:      step,
					Level:     "warn",
					Purpose:   "gate.before_model_call_downgraded",
					Message:   fmt.Sprintf("gate=%s attempted %v on before_model_call; downgraded to noop", act.GateName, act.Metadata["downgraded_from"]),
				})
			}
			if act.Type == gates.ActionTerminate {
				e.emitGateAudit(ctx, step, gates.EventBeforeModelCall, act)
				return e.terminateOutcome(step, act)
			}
		}

		prepared, err := e.Planner.Prepare(ctx)
		if err == nil && e.Facts != nil {
			e.Facts.EnsureInstruction(prepared.Messages)
		}
		if err == nil && e.ForceFinalOnLastStep && maxSteps >= 2 && step == maxSteps-1 {
			prepared.Tools = nil
			prepared.Messages = append(prepared.Messages, core.Message{
				Role:    "user",
				Content: "You have reached your final step budget. Do not call any more tools. Synthesize all evidence gathered so far into your required final response format now.",
			})
		}
		var reply core.ModelReply
		activePrepared := prepared
		if err == nil {
			reply, err = e.Model.Call(ctx, activePrepared)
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
				activePrepared = compacted
				reply, err = e.Model.Call(ctx, activePrepared)
			}
		}
		if errors.Is(err, core.ErrOutputTruncated) && truncateRecoveries < maxOutputTruncateRecoveries && step+1 < maxSteps {
			truncateRecoveries++
			hasToolCalls := len(reply.Message.ToolCalls) > 0
			var outTokens int64
			if reply.Usage.Output != nil {
				outTokens = *reply.Usage.Output
			}
			e.obs().Emit(ctx, core.Event{
				Kind:      core.EventDiagnostic,
				Timestamp: time.Now().UTC(),
				SessionID: e.SessionID,
				RunID:     e.RunID,
				Step:      step,
				Level:     "warn",
				Purpose:   "loop.output_truncated_recovery",
				Message:   fmt.Sprintf("attempt=%d/%d output_tokens=%d has_tool_calls=%t", truncateRecoveries, maxOutputTruncateRecoveries, outTokens, hasToolCalls),
			})
			noticeText := buildOutputTruncatedNotice(hasToolCalls)
			if noticeErr := e.appendGateNotice(ctx, "output_truncated", "output_limit", noticeText, ""); noticeErr != nil {
				return core.Outcome{}, noticeErr
			}
			continue
		}
		if err != nil {
			return core.Outcome{}, err
		}

		if e.Facts != nil {
			e.Facts.OnModelReply(step, reply, e.currentUsage(reply.Usage))
		}

		if len(reply.Message.ToolCalls) == 0 {
			if reply.ResponseEventID == "" || reply.FinishReason != "stop" {
				return core.Outcome{}, core.ErrProtocol
			}

			// Hook 3: EventBeforeStop (post-edit verification / declarative & sub-agent verifiers).
			if e.gatesActive() {
				continueLoop, termOut, termErr := e.handleBeforeStop(ctx, step)
				if termErr != nil {
					return termOut, termErr
				}
				if continueLoop {
					continue
				}
			}

			return core.Outcome{
				Status:               "succeeded",
				FinalResponseEventID: reply.ResponseEventID,
				FinalText:            reply.Message.Content,
				StepsCompleted:       step + 1,
				Usage:                e.currentUsage(reply.Usage),
			}, nil
		}

		totalCalls := len(reply.Message.ToolCalls)
		var regular, deliveryCalls, suspendCalls []indexedCall
		for idx, call := range reply.Message.ToolCalls {
			if call.ResponseEventID != reply.ResponseEventID {
				return core.Outcome{}, core.ErrProtocol
			}
			ic := indexedCall{call: call, ordinal: idx + 1, total: totalCalls}
			caps, _ := e.Tools.Capabilities(call.Name)
			switch {
			case caps.SuspendsRun:
				suspendCalls = append(suspendCalls, ic)
			case caps.FinalDelivery:
				deliveryCalls = append(deliveryCalls, ic)
			default:
				regular = append(regular, ic)
			}
		}

		stepCtx := core.WithContextSummaryThrough(ctx, activePrepared.Meta.SummaryThrough)
		stepFacts, err := e.dispatchRegular(stepCtx, regular)
		if err != nil {
			return core.Outcome{}, err
		}

		for _, ic := range deliveryCalls {
			if e.Control != nil {
				if err := e.Control.Check(ctx); err != nil {
					return core.Outcome{}, err
				}
			}
			callCtx := stepCtx
			if ic.ordinal > core.MaxToolCallsPerStep {
				callCtx = core.WithRejectToolLimit(stepCtx, ic.ordinal, ic.total, core.MaxToolCallsPerStep)
			} else if e.gatesActive() && !isSilentDeliveryCall(ic.call) {
				previewSnap := e.Facts.PreviewWithStepFacts(step, stepFacts)
				if previewSnap.HasSourceEdits() {
					blockedAct, termOut, termErr := e.evaluateStopGateAction(ctx, step, &previewSnap)
					if termErr != nil {
						return termOut, termErr
					}
					if blockedAct != nil {
						detail := fmt.Sprintf("Final delivery blocked before sending by %s: %s",
							blockedAct.GateName, strings.TrimSpace(blockedAct.ReminderText))
						callCtx = core.WithRejectPreDelivery(stepCtx, blockedAct.GateName, detail)
					}
				}
			}
			res, err := e.Tools.DispatchAndRecord(callCtx, ic.call)
			if err != nil {
				return core.Outcome{}, err
			}
			stepFacts = append(stepFacts, buildToolExecFact(ic.call, res))
		}

		suspendCtx := stepCtx
		if len(suspendCalls) > 1 {
			suspendCtx = core.WithRejectSuspend(stepCtx)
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
			res, err := e.Tools.DispatchAndRecord(callCtx, ic.call)
			if err != nil {
				var waitErr *core.WaitingInputError
				if errors.As(err, &waitErr) {
					// Suspend immediately without firing EventAfterStep or EventBeforeStop.
					interaction := waitErr.Interaction
					return core.Outcome{
						Status:             "waiting_input",
						PendingInteraction: &interaction,
						StepsCompleted:     step + 1,
						Usage:              e.currentUsage(core.Usage{}),
					}, nil
				}
				return core.Outcome{}, err
			}
			stepFacts = append(stepFacts, buildToolExecFact(ic.call, res))
		}

		// Hook 2: EventAfterStep (unified single-pass arbitration after all step tools finish).
		if e.gatesActive() {
			termOut, termErr := e.handleAfterStep(ctx, step, stepFacts)
			if termErr != nil {
				return termOut, termErr
			}
		}
	}
	return core.Outcome{}, core.ErrBudget
}

func (e *Executor) handleAfterStep(ctx context.Context, step int, stepFacts []gates.ToolExecFact) (core.Outcome, error) {
	e.Facts.OnStepToolsCompleted(step, stepFacts, e.currentUsage(core.Usage{}))
	snap := e.Facts.Snapshot()
	act, err := e.Gates.Evaluate(ctx, gates.EventAfterStep, &snap, e.EnvProbe)
	if err != nil {
		return core.Outcome{}, err
	}
	switch act.Type {
	case "", gates.ActionNoop:
		return core.Outcome{}, nil

	case gates.ActionTerminate:
		e.emitGateAudit(ctx, step, gates.EventAfterStep, act)
		return e.terminateOutcome(step+1, act)

	case gates.ActionInjectReminder:
		e.emitGateAudit(ctx, step, gates.EventAfterStep, act)
		if err := e.appendGateNotice(ctx, "gate_reminder", act.GateName, act.ReminderText, snap.LastCallID); err != nil {
			return core.Outcome{}, err
		}
		return core.Outcome{}, nil

	case gates.ActionSpawnSubAgent:
		if e.SubAgentSpawn == nil || act.SubAgentSpec == nil {
			return core.Outcome{}, nil
		}
		parentCallID := fmt.Sprintf("gate:%s:step-%d", act.GateName, step)
		res, spawnErr := e.SubAgentSpawn.SpawnGateSubAgent(ctx, parentCallID, *act.SubAgentSpec)
		e.Facts.SyncUsage(e.currentUsage(core.Usage{}))
		if res.FatalErr != nil {
			return core.Outcome{}, res.FatalErr
		}
		meta := cloneMetadata(act.Metadata)
		meta["subagent_id"] = res.SubagentID
		meta["subagent_status"] = res.Status
		meta["subagent_steps"] = res.StepsUsed
		if res.ErrorCode != "" {
			meta["subagent_error"] = res.ErrorCode
		}
		if spawnErr != nil {
			meta["spawn_error"] = spawnErr.Error()
		}
		auditAct := act
		auditAct.Metadata = meta
		e.emitGateAudit(ctx, step, gates.EventAfterStep, auditAct)

		// Advisory sub-agent local failures are audited and silently skipped without crashing the root run.
		if spawnErr == nil && res.Status == "succeeded" && strings.TrimSpace(res.FinalText) != "" {
			source := act.SubAgentSpec.Role
			if source == "" {
				source = act.GateName
			}
			wrapped := fmt.Sprintf("<system-reminder source=%q>\n%s\n</system-reminder>", source, strings.TrimSpace(res.FinalText))
			if err := e.appendGateNotice(ctx, "gate_audit", act.GateName, wrapped, snap.LastCallID); err != nil {
				return core.Outcome{}, err
			}
		}
		return core.Outcome{}, nil
	}
	return core.Outcome{}, nil
}

func isSilentDeliveryCall(call core.ToolCall) bool {
	var payload struct {
		Level string `json:"level"`
	}
	if err := json.Unmarshal([]byte(call.Arguments), &payload); err != nil {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(payload.Level), "silent")
}

// evaluateStopGateAction runs EventBeforeStop gates against snap, executing any
// verdict sub-agent and recording stop-breaker telemetry. When it returns a non-nil
// blockedAct, the caller either rejects a pending FinalDelivery tool call or appends
// a standalone stop-block reminder message.
func (e *Executor) evaluateStopGateAction(ctx context.Context, step int, snap *gates.RunSnapshot) (*gates.GateAction, core.Outcome, error) {
	act, err := e.Gates.Evaluate(ctx, gates.EventBeforeStop, snap, e.EnvProbe)
	if err != nil {
		return nil, core.Outcome{}, err
	}

	if act.Type == gates.ActionSpawnSubAgent {
		if e.SubAgentSpawn == nil || act.SubAgentSpec == nil {
			return nil, core.Outcome{}, nil
		}
		parentCallID := fmt.Sprintf("gate:%s:step-%d", act.GateName, step)
		res, spawnErr := e.SubAgentSpawn.SpawnGateSubAgent(ctx, parentCallID, *act.SubAgentSpec)
		e.Facts.SyncUsage(e.currentUsage(core.Usage{}))
		if res.FatalErr != nil {
			return nil, core.Outcome{}, res.FatalErr
		}
		meta := cloneMetadata(act.Metadata)
		meta["subagent_id"] = res.SubagentID
		meta["subagent_status"] = res.Status
		meta["subagent_steps"] = res.StepsUsed
		if res.ErrorCode != "" {
			meta["subagent_error"] = res.ErrorCode
		}
		if spawnErr != nil || res.Status != "succeeded" {
			auditAct := act
			auditAct.Metadata = meta
			e.emitGateAudit(ctx, step, gates.EventBeforeStop, auditAct)
			return nil, core.Outcome{}, nil
		}

		verdict := gates.ParseSubAgentVerdict(res.FinalText)
		meta["verdict"] = verdict.Verdict
		if verdict.Verdict == "PASS" {
			auditAct := act
			auditAct.Type = gates.ActionNoop
			auditAct.Metadata = meta
			e.emitGateAudit(ctx, step, gates.EventBeforeStop, auditAct)
			return nil, core.Outcome{}, nil
		}

		evidence := strings.TrimSpace(verdict.Evidence)
		if evidence == "" {
			evidence = strings.TrimSpace(res.FinalText)
		}
		vHash := gates.NormalizeErrorHash(verdict.Verdict + ":" + evidence)
		meta["verifier_hash"] = vHash
		blockAct := gates.GateAction{
			Type:            gates.ActionBlockStop,
			GateName:        act.GateName,
			Priority:        act.Priority,
			FailOnStopLimit: act.FailOnStopLimit,
			Evidence:        evidence,
			ReminderText: fmt.Sprintf(
				"Independent verification returned %s: %s\nApply a minimal, targeted fix for ONLY the blocking defects above (avoid rewriting working code or adding bloated harnesses), run one concise executable verification command exiting 0, and then provide your final response.",
				verdict.Verdict, evidence,
			),
			Metadata: meta,
		}
		act = e.Gates.ApplyStopBreaker(blockAct, snap, vHash)
	}

	switch act.Type {
	case gates.ActionTerminate:
		e.emitGateAudit(ctx, step, gates.EventBeforeStop, act)
		out, terr := e.terminateOutcome(step+1, act)
		return nil, out, terr

	case gates.ActionBlockStop:
		vHash := ""
		if act.Metadata != nil {
			if h, ok := act.Metadata["verifier_hash"].(string); ok {
				vHash = h
			}
		}
		if vHash == "" && act.Evidence != "" {
			vHash = gates.NormalizeErrorHash(act.Evidence)
		}
		e.Facts.RecordStopBlock(act.GateName, vHash, act.Evidence)
		e.emitGateAudit(ctx, step, gates.EventBeforeStop, act)
		return &act, core.Outcome{}, nil

	case gates.ActionNoop:
		if act.Metadata != nil && act.Metadata["stop_limit_released"] == true {
			e.emitGateAudit(ctx, step, gates.EventBeforeStop, act)
		}
		return nil, core.Outcome{}, nil
	}

	return nil, core.Outcome{}, nil
}

func (e *Executor) handleBeforeStop(ctx context.Context, step int) (bool, core.Outcome, error) {
	snap := e.Facts.Snapshot()
	blockedAct, termOut, termErr := e.evaluateStopGateAction(ctx, step, &snap)
	if termErr != nil {
		return false, termOut, termErr
	}
	if blockedAct != nil {
		// EventBeforeStop appends a standalone user reminder strictly after text-only assistant.
		wrapped := fmt.Sprintf("<system-reminder source=%q>\n%s\n</system-reminder>", blockedAct.GateName, strings.TrimSpace(blockedAct.ReminderText))
		if err := e.appendGateNotice(ctx, "gate_stop_block", blockedAct.GateName, wrapped, ""); err != nil {
			return false, core.Outcome{}, err
		}
		return true, core.Outcome{}, nil
	}
	return false, core.Outcome{}, nil
}

func buildOutputTruncatedNotice(hasToolCalls bool) string {
	if hasToolCalls {
		return "Your previous response hit max_output_tokens (finish_reason=length), so the incomplete tool call was discarded with no side effects. Do not repeat an oversized single-shot write_file call. Split large code or test files into smaller modules, or write a concise skeleton with write_file first and populate sections incrementally using edit_file."
	}
	return "Your previous response hit max_output_tokens (finish_reason=length) and was discarded. Provide a more concise response, or break the remaining work into smaller incremental steps."
}

func (e *Executor) appendGateNotice(ctx context.Context, kind, gateName, text, attachToCallID string) error {
	if e.Store == nil || strings.TrimSpace(text) == "" {
		return nil
	}
	if kind == "" {
		kind = "gate_reminder"
	}
	if gateName != "" && !strings.HasPrefix(strings.TrimSpace(text), "<system-reminder") {
		text = fmt.Sprintf("<system-reminder source=%q>\n%s\n</system-reminder>", gateName, strings.TrimSpace(text))
	}
	return e.Store.Append(ctx, e.SessionID, core.Record{
		EventID:    uuid.NewString(),
		RunID:      e.RunID,
		OccurredAt: time.Now().UTC(),
		Kind:       core.RecordSystemNotice,
		SystemNotice: &core.SystemNoticeRecord{
			Kind:           kind,
			Text:           text,
			AttachToCallID: attachToCallID,
		},
	})
}

func (e *Executor) emitGateAudit(ctx context.Context, step int, event gates.EventType, act gates.GateAction) {
	e.obs().Emit(ctx, core.Event{
		Kind:      core.EventGateAction,
		Timestamp: time.Now().UTC(),
		SessionID: e.SessionID,
		RunID:     e.RunID,
		Step:      step,
		Status:    string(act.Type),
		Error:     act.TerminationCode,
		Message:   act.Evidence,
		GateAudit: &core.GateAuditRecord{
			Event:           string(event),
			GateName:        act.GateName,
			Action:          string(act.Type),
			Priority:        act.Priority,
			TerminationCode: act.TerminationCode,
			Evidence:        act.Evidence,
			Metadata:        act.Metadata,
		},
	})
}

func (e *Executor) terminateOutcome(stepsCompleted int, act gates.GateAction) (core.Outcome, error) {
	code := act.TerminationCode
	if code == "" {
		code = "verification_failed"
	}
	var sentinel error
	switch code {
	case "budget_exceeded":
		sentinel = core.ErrBudget
	case "verification_failed":
		sentinel = core.ErrVerificationFailed
	default:
		sentinel = errors.New(code)
	}
	summary := fmt.Sprintf("Run terminated by gate %q (%s).", act.GateName, code)
	if strings.TrimSpace(act.Evidence) != "" {
		summary += " Evidence: " + strings.TrimSpace(act.Evidence)
	}
	return core.Outcome{
		Status:         "failed",
		Error:          code,
		FinalText:      summary,
		StepsCompleted: stepsCompleted,
		Usage:          e.currentUsage(core.Usage{}),
	}, sentinel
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

func (e *Executor) dispatchRegular(ctx context.Context, regular []indexedCall) ([]gates.ToolExecFact, error) {
	compacted := false
	facts := make([]gates.ToolExecFact, 0, len(regular))
	for i := 0; i < len(regular); {
		ic := regular[i]
		if ic.ordinal > core.MaxToolCallsPerStep || !e.isParallelBatchCall(ic.call) {
			if e.Control != nil {
				if err := e.Control.Check(ctx); err != nil {
					return nil, err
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
			res, err := e.Tools.DispatchAndRecord(callCtx, ic.call)
			if err != nil {
				return nil, err
			}
			facts = append(facts, buildToolExecFact(ic.call, res))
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
					return nil, err
				}
			}
			res, err := e.Tools.DispatchAndRecord(ctx, batch[0].call)
			if err != nil {
				return nil, err
			}
			facts = append(facts, buildToolExecFact(batch[0].call, res))
			continue
		}

		if e.Control != nil {
			if err := e.Control.Check(ctx); err != nil {
				return nil, err
			}
		}
		batchCtx, cancel := context.WithCancelCause(ctx)
		results := make([]core.ToolResult, len(batch))
		errs := make([]error, len(batch))
		var wg sync.WaitGroup
		for idx, item := range batch {
			wg.Add(1)
			go func(pos int, c core.ToolCall) {
				defer wg.Done()
				res, err := e.Tools.DispatchAndRecord(batchCtx, c)
				results[pos] = res
				if err != nil {
					errs[pos] = err
					cancel(err)
				}
			}(idx, item.call)
		}
		wg.Wait()
		cancel(nil)
		if ctx.Err() != nil {
			if cause := context.Cause(ctx); cause != nil {
				return nil, cause
			}
			return nil, ctx.Err()
		}
		for _, err := range errs {
			if err != nil {
				return nil, err
			}
		}
		for idx, item := range batch {
			facts = append(facts, buildToolExecFact(item.call, results[idx]))
		}
	}
	return facts, nil
}

func buildToolExecFact(call core.ToolCall, res core.ToolResult) gates.ToolExecFact {
	var argsMap map[string]any
	_ = json.Unmarshal([]byte(call.Arguments), &argsMap)

	fact := gates.ToolExecFact{
		CallID:    call.ID,
		ToolName:  call.Name,
		Args:      argsMap,
		Status:    res.Status,
		ErrorCode: res.Error,
	}
	if p, ok := argsMap["path"].(string); ok {
		fact.TargetPath = p
	}
	if len(res.Data) > 0 {
		var payload struct {
			Path        string `json:"path"`
			ExitCode    *int   `json:"exit_code"`
			Stderr      string `json:"stderr"`
			ErrorDetail string `json:"error_detail"`
		}
		if json.Unmarshal(res.Data, &payload) == nil {
			if fact.TargetPath == "" && payload.Path != "" {
				fact.TargetPath = payload.Path
			}
			fact.ExitCode = payload.ExitCode
			switch {
			case payload.Stderr != "" && payload.ErrorDetail != "":
				fact.Stderr = payload.Stderr + "\n" + payload.ErrorDetail
			case payload.Stderr != "":
				fact.Stderr = payload.Stderr
			default:
				fact.Stderr = payload.ErrorDetail
			}
		}
	}
	return fact
}

func cloneMetadata(in map[string]any) map[string]any {
	out := make(map[string]any, len(in)+4)
	for k, v := range in {
		out[k] = v
	}
	return out
}
