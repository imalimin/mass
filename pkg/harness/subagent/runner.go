// Package subagent implements the built-in run_subagent ToolHandler and the shared
// Runner.Run execution kernel reused by Event-driven Gate sub-agents (advisory audits
// and pre-stop verifiers), using isolated per-invocation memstores plus RunStore-backed
// cross-turn resume_id persistence.
package subagent

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/imalimin/mass/pkg/harness/budget"
	hcontext "github.com/imalimin/mass/pkg/harness/context"
	"github.com/imalimin/mass/pkg/harness/core"
	"github.com/imalimin/mass/pkg/harness/loop"
	"github.com/imalimin/mass/pkg/harness/memstore"
	"github.com/imalimin/mass/pkg/harness/model"
	"github.com/imalimin/mass/pkg/harness/tool"
)

const shortIDAlphabet = "abcdefghijklmnopqrstuvwxyz234567"

func newShortID() string {
	var raw [16]byte
	_, _ = rand.Read(raw[:])
	var out [16]byte
	for i, b := range raw {
		out[i] = shortIDAlphabet[int(b)%len(shortIDAlphabet)]
	}
	return string(out[:])
}

// RunSpec describes a single isolated sub-agent execution executed by Runner.Run.
// Shared by both the run_subagent tool and Event-driven Gate sub-agents.
type RunSpec struct {
	SubagentID      string             // auto-generated shortID when empty
	ParentCallID    string             // call.ID for run_subagent; synthetic ID e.g. "gate:<name>:step-<n>" for Gates
	Role            string             // e.g. "independent_audit" / "task_verifier"
	Mode            string             // "read_only" | "workspace"
	Task            string             // injected as the child memstore's UserTurn
	PlatformPrompt  string             // non-empty overrides default subagentPlatformInstructions
	SystemPrompt    string             // child system prompt
	Instructions    string             // persisted on SubagentTurn.Instructions
	Skills          []core.SkillMeta   // optional bound skills (overrides parent skills when non-nil)
	AllowedTools    []string           // explicit tool allowlist cloned from parent Registry
	ExtraTools      []core.ToolHandler // optional extra handlers (e.g. Gate's read_only_command)
	MaxSteps        int                // >0 overrides parent MaxSteps
	MaxOutputTokens int64              // >0 imposes child cumulative output token hard cap
	AllowNested     bool               // Gate sub-agents always set false
	EnableCompact   bool               // Gate sub-agents always set false
	PriorRecords    []core.Record      // populated only by run_subagent resume_id; Gate sets nil

	AgentAlias  string
	AgentID     string
	VersionID   string
	ResumedFrom string
}

// RunResult is the structured execution summary returned by Runner.Run.
type RunResult struct {
	SubagentID   string
	Status       string // "succeeded" | "failed" | "cancelled"
	FinalText    string
	ErrorCode    string
	ErrorDetail  string
	SideEffect   string
	StepsUsed    int
	DurationMS   int64
	TouchedFiles []string
	Usage        core.Usage
	FatalErr     error // non-nil only on parent cancellation/timeout/parent global budget exhaustion/unknown effect
}

// Runner implements core.ToolHandler for run_subagent and serves as the unified
// execution engine for Gate-spawned isolated sub-agents.
type Runner struct {
	ParentRequest          core.RunRequest
	ParentSubagentID       string
	Depth                  int
	MaxDepth               int
	DefaultMaxSteps        int
	DefaultMaxOutputTokens int64
	MaxSummaryTokens       int
	Client                 core.ModelClient
	ParentStore            core.RunStore
	Env                    core.Environment
	ParentBudget           *budget.Controller
	Registry               *tool.Registry
	Observer               core.Observer
}

func (r *Runner) obs() core.Observer {
	if r.Observer != nil {
		return r.Observer
	}
	return core.NopObserver{}
}

func (r *Runner) Spec() core.ToolSpec {
	schema, _ := json.Marshal(map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties": map[string]any{
			"task":         map[string]any{"type": "string", "minLength": 1, "maxLength": 32768},
			"role":         map[string]any{"type": "string", "minLength": 1, "maxLength": 64},
			"instructions": map[string]any{"type": "string", "maxLength": 16384},
			"mode":         map[string]any{"type": "string", "enum": []string{core.SubagentModeReadOnly, core.SubagentModeWorkspace}},
			"subagent":     map[string]any{"type": "string", "pattern": "^[a-z][a-z0-9_-]{0,63}$"},
			"resume_id":    map[string]any{"type": "string", "pattern": "^[a-z2-7]{16}$"},
		},
		"required": []string{"task"},
	})
	return core.ToolSpec{
		Name:        core.SubagentTool,
		Version:     "1",
		Description: "Delegate a focused sub-task to an isolated Sub-Agent with its own clean context window. Omit 'subagent' for a general-purpose Sub-Agent, or pass subagent='<alias>' to invoke a pre-configured Sub-Agent listed in <available_subagents>. Pass resume_id='<subagent_id>' to continue a previous Sub-Agent conversation from this session with full prior history. Use mode='read_only' (default for general-purpose) for concurrent research/analysis, or mode='workspace' to modify files or run commands in the shared workspace. Multiple consecutive read_only run_subagent calls (without resume_id) execute in parallel.",
		Schema:      schema,
		Capabilities: core.ToolCapabilities{
			ReadOnly:        true,
			SubagentAllowed: true,
			ParallelSafe:    true,
		},
	}
}

// Run executes an isolated sub-agent according to spec.
// Child loop.Executor always runs with Gates: nil to prevent recursive gate triggers.
func (r *Runner) Run(ctx context.Context, spec RunSpec) (RunResult, error) {
	if err := ctx.Err(); err != nil {
		if cause := context.Cause(ctx); cause != nil {
			return RunResult{FatalErr: cause}, cause
		}
		return RunResult{FatalErr: err}, err
	}

	startedAt := time.Now().UTC()
	subagentID := spec.SubagentID
	if subagentID == "" {
		subagentID = newShortID()
	}
	mode := spec.Mode
	if mode == "" {
		mode = core.SubagentModeReadOnly
	}
	nextDepth := r.Depth + 1
	maxDepth := r.MaxDepth
	if maxDepth < 1 {
		maxDepth = 1
	}

	// Isolated memstore for this turn, falling back to ParentStore for shared blobs & subagent history.
	childStore := memstore.NewWithParent(r.ParentStore)
	if len(spec.PriorRecords) > 0 {
		if err := childStore.Append(ctx, r.ParentRequest.SessionID, spec.PriorRecords...); err != nil {
			return RunResult{SubagentID: subagentID, FatalErr: err}, err
		}
	}
	userEventID := uuid.NewString()
	if err := childStore.Append(ctx, r.ParentRequest.SessionID, core.Record{
		EventID:    userEventID,
		RunID:      subagentID,
		OccurredAt: startedAt,
		Kind:       core.RecordUserTurn,
		UserTurn:   &core.UserTurnRecord{Text: spec.Task},
	}); err != nil {
		return RunResult{SubagentID: subagentID, FatalErr: err}, err
	}

	// Assemble child Registry strictly from spec.AllowedTools + spec.ExtraTools (never leaking parent tools).
	childReg := tool.NewRegistry()
	seenTool := make(map[string]bool, len(spec.AllowedTools)+len(spec.ExtraTools))
	effectiveAllowed := make([]string, 0, len(spec.AllowedTools)+len(spec.ExtraTools))
	for _, name := range spec.AllowedTools {
		if seenTool[name] || name == "" {
			continue
		}
		if name == core.CompactContextTool && !spec.EnableCompact {
			continue
		}
		if name == core.SubagentTool && !spec.AllowNested {
			continue
		}
		if r.Registry != nil {
			if h, ok := r.Registry.Get(name); ok {
				childReg.Register(h)
				seenTool[name] = true
				effectiveAllowed = append(effectiveAllowed, name)
			}
		}
	}
	for _, extra := range spec.ExtraTools {
		if extra == nil {
			continue
		}
		name := extra.Spec().Name
		if name == "" {
			continue
		}
		childReg.Register(extra)
		if !seenTool[name] {
			seenTool[name] = true
			effectiveAllowed = append(effectiveAllowed, name)
		}
	}

	childReq := r.ParentRequest
	childReq.RunID = subagentID
	if spec.PlatformPrompt != "" {
		childReq.PlatformPrompt = spec.PlatformPrompt
	} else {
		childReq.PlatformPrompt = subagentPlatformInstructions(mode, spec.Role, r.ParentRequest.Budget.ContextExcerptBytes)
	}
	childReq.SystemPrompt = spec.SystemPrompt
	childReq.Subagents = nil
	childReq.Tools = effectiveAllowed
	childReq.InitialInput = nil
	childReq.StepsCompleted = 0
	if spec.Skills != nil {
		childReq.Skills = append([]core.SkillMeta(nil), spec.Skills...)
	}
	if spec.MaxSteps > 0 {
		childReq.Budget.MaxSteps = spec.MaxSteps
	}
	if childReq.Budget.MaxSteps <= 0 {
		childReq.Budget.MaxSteps = 8
	}
	if !spec.EnableCompact {
		childReq.Budget.Compression = ""
	}

	var childBudget *budget.Controller
	if r.ParentBudget != nil {
		childBudget = r.ParentBudget.SpawnChild(subagentID, budget.ChildOptions{
			MaxSteps:           childReq.Budget.MaxSteps,
			MaxRunOutputTokens: spec.MaxOutputTokens,
		})
	} else {
		childBudget = budget.New(budget.Config{
			SessionID:          childReq.SessionID,
			RunID:              subagentID,
			StartedAt:          startedAt,
			Timeout:            childReq.Budget.Timeout,
			MaxSteps:           childReq.Budget.MaxSteps,
			MaxInputTokens:     childReq.Budget.MaxInputTokens,
			MaxOutput:          childReq.Model.MaxOutputTokens,
			MaxTotalTokens:     childReq.Budget.MaxTotalTokens,
			MaxRunOutputTokens: spec.MaxOutputTokens,
			Observer:           r.obs(),
		})
	}

	tracker := &progressTracker{
		sessionID:    r.ParentRequest.SessionID,
		rootRunID:    r.ParentRequest.RunID,
		subagentID:   subagentID,
		parentCallID: spec.ParentCallID,
		role:         spec.Role,
		agentAlias:   spec.AgentAlias,
		resumedFrom:  spec.ResumedFrom,
		mode:         mode,
		startedAt:    startedAt,
		observer:     r.obs(),
		touched:      map[string]bool{},
	}
	tracker.emit(ctx, "running", "")

	childPlanner := &hcontext.Planner{
		Store:                  childStore,
		Env:                    r.Env,
		Observer:               tracker,
		Tools:                  childReg,
		Request:                childReq,
		SubagentID:             subagentID,
		EmergencyTargetPercent: childReq.Budget.EmergencyTargetPercent,
	}
	if spec.EnableCompact && hasName(effectiveAllowed, core.CompactContextTool) {
		childReg.Register(hcontext.NewCompactTool(childPlanner))
	}
	if spec.AllowNested && nextDepth < maxDepth && hasName(effectiveAllowed, core.SubagentTool) {
		childReg.Register(&Runner{
			ParentRequest:          childReq,
			ParentSubagentID:       subagentID,
			Depth:                  nextDepth,
			MaxDepth:               maxDepth,
			DefaultMaxSteps:        r.DefaultMaxSteps,
			DefaultMaxOutputTokens: r.DefaultMaxOutputTokens,
			MaxSummaryTokens:       r.MaxSummaryTokens,
			Client:                 r.Client,
			ParentStore:            r.ParentStore,
			Env:                    r.Env,
			ParentBudget:           childBudget,
			Registry:               childReg,
			Observer:               r.obs(),
		})
	}

	childModel := &model.Gateway{
		Client:     r.Client,
		Store:      childStore,
		Budget:     childBudget,
		Observer:   tracker,
		SessionID:  childReq.SessionID,
		RunID:      subagentID,
		SubagentID: subagentID,
		Model:      childReq.Model,
	}
	childDisp := &tool.Dispatcher{
		Registry:   childReg,
		Enabled:    effectiveAllowed,
		Budget:     childBudget,
		Store:      childStore,
		Observer:   tracker,
		SessionID:  childReq.SessionID,
		RunID:      subagentID,
		SubagentID: subagentID,
	}
	// Invariant: child loops ALWAYS run with Gates: nil to eliminate recursive gate triggers.
	childLoop := &loop.Executor{
		Planner:              childPlanner,
		Model:                childModel,
		Tools:                childDisp,
		Control:              childBudget,
		Store:                childStore,
		Observer:             tracker,
		SessionID:            childReq.SessionID,
		RunID:                subagentID,
		MaxSteps:             childReq.Budget.MaxSteps,
		Compression:          childReq.Budget.Compression,
		ForceFinalOnLastStep: true,
		Gates:                nil,
	}

	outcome, execErr := childLoop.Execute(ctx, 0)
	finishedAt := time.Now().UTC()
	durationMS := finishedAt.Sub(startedAt).Milliseconds()

	stepsUsed, touchedFiles, sideEffect := tracker.snapshot()
	usage := childBudget.Usage()
	if mode == core.SubagentModeReadOnly {
		sideEffect = "none"
	}

	status := "succeeded"
	errCode := ""
	errDetail := ""
	var fatalErr error

	if execErr != nil {
		status = "failed"
		switch {
		case ctx.Err() != nil:
			if errors.Is(context.Cause(ctx), core.ErrCancelled) {
				status = "cancelled"
				errCode = "run_cancelled"
			} else if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				errCode = "run_timeout"
			} else {
				errCode = "interrupted"
			}
			fatalErr = context.Cause(ctx)
			if fatalErr == nil {
				fatalErr = ctx.Err()
			}
		case errors.Is(execErr, core.ErrCancelled):
			status = "cancelled"
			errCode = "run_cancelled"
			fatalErr = execErr
		case errors.Is(execErr, core.ErrUnknownEffect) || sideEffect == "unknown":
			if mode == core.SubagentModeReadOnly {
				errCode = "subagent_tool_failed"
				errDetail = "Read-only Sub-Agent encountered a tool failure."
			} else {
				errCode = "tool_effect_unknown"
				sideEffect = "unknown"
				fatalErr = core.ErrUnknownEffect
			}
		case errors.Is(execErr, core.ErrBudget):
			if r.ParentBudget != nil && (r.ParentBudget.Check(ctx) != nil || r.ParentBudget.TokenBudgetExceeded() || r.ParentBudget.OutputBudgetExceeded()) {
				errCode = "budget_exceeded"
				fatalErr = core.ErrBudget
			} else if childBudget.OutputBudgetExceeded() {
				errCode = "subagent_max_output"
				errDetail = fmt.Sprintf("Sub-Agent reached its output token cap (%d tokens) without a final response.", spec.MaxOutputTokens)
			} else {
				errCode = "subagent_max_steps"
				errDetail = fmt.Sprintf("Sub-Agent reached the step limit (%d steps) without a final response.", childReq.Budget.MaxSteps)
			}
		case errors.Is(execErr, core.ErrOverflow):
			errCode = "subagent_context_overflow"
			errDetail = "Sub-Agent exceeded its context window."
		default:
			errCode = "subagent_model_failed"
			errDetail = fmt.Sprintf("Sub-Agent failed (%v).", execErr)
		}
	}

	// Collect records produced exclusively in this turn for cross-turn resume_id persistence.
	allChildRecords, _ := childStore.LoadHistory(context.WithoutCancel(ctx), childReq.SessionID)
	turnRecords := make([]core.Record, 0)
	var turnSummaries []core.ContextSummaryRecord
	seenUser := false
	for _, rec := range allChildRecords {
		if rec.EventID == userEventID {
			seenUser = true
		}
		if !seenUser {
			continue
		}
		turnRecords = append(turnRecords, rec)
		if rec.Kind == core.RecordContextSummary && rec.ContextSummary != nil {
			turnSummaries = append(turnSummaries, *rec.ContextSummary)
		}
	}

	turn := core.SubagentTurn{
		RunID:            r.ParentRequest.RunID,
		UserEventID:      userEventID,
		SubagentID:       subagentID,
		ParentCallID:     spec.ParentCallID,
		ParentSubagentID: r.ParentSubagentID,
		Depth:            nextDepth,
		Role:             spec.Role,
		Mode:             mode,
		Tools:            effectiveAllowed,
		Task:             spec.Task,
		Instructions:     spec.Instructions,
		AgentAlias:       spec.AgentAlias,
		AgentID:          spec.AgentID,
		VersionID:        spec.VersionID,
		ResumedFrom:      spec.ResumedFrom,
		StartedAt:        startedAt,
		FinishedAt:       finishedAt,
		DurationMS:       durationMS,
		Status:           status,
		Error:            errCode,
		SideEffect:       sideEffect,
		StepsUsed:        stepsUsed,
		FinalEventID:     outcome.FinalResponseEventID,
		TouchedFiles:     touchedFiles,
		Usage:            usage,
		Records:          turnRecords,
		Summaries:        turnSummaries,
	}
	if r.ParentStore != nil {
		saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		_ = r.ParentStore.SaveSubagentTurn(saveCtx, r.ParentRequest.SessionID, turn)
		cancel()
	}

	turnCopy := turn
	tracker.emit(context.WithoutCancel(ctx), status, errCode)
	r.obs().Emit(context.WithoutCancel(ctx), core.Event{
		Kind:         core.EventSubagentFinished,
		Timestamp:    finishedAt,
		SessionID:    r.ParentRequest.SessionID,
		RunID:        r.ParentRequest.RunID,
		SubagentID:   subagentID,
		CallID:       spec.ParentCallID,
		Status:       status,
		Error:        errCode,
		DurationMS:   &durationMS,
		SubagentTurn: &turnCopy,
	})

	return RunResult{
		SubagentID:   subagentID,
		Status:       status,
		FinalText:    outcome.FinalText,
		ErrorCode:    errCode,
		ErrorDetail:  errDetail,
		SideEffect:   sideEffect,
		StepsUsed:    stepsUsed,
		DurationMS:   durationMS,
		TouchedFiles: touchedFiles,
		Usage:        usage,
		FatalErr:     fatalErr,
	}, fatalErr
}

func (r *Runner) Execute(ctx context.Context, call core.ToolCall, args map[string]any) (core.ToolResult, error) {
	if err := ctx.Err(); err != nil {
		if cause := context.Cause(ctx); cause != nil {
			return core.ToolResult{}, cause
		}
		return core.ToolResult{}, err
	}

	task, _ := args["task"].(string)
	role, _ := args["role"].(string)
	instructions, _ := args["instructions"].(string)
	requestedMode, _ := args["mode"].(string)
	alias, _ := args["subagent"].(string)
	resumeID, _ := args["resume_id"].(string)

	maxDepth := r.MaxDepth
	if maxDepth < 1 {
		maxDepth = 1
	}
	nextDepth := r.Depth + 1
	if nextDepth > maxDepth {
		mode := requestedMode
		if mode == "" {
			mode = core.SubagentModeReadOnly
		}
		return failedResult("", role, alias, "", "", resumeID, mode, "subagent_depth_exceeded",
			fmt.Sprintf("Sub-Agent nesting depth %d exceeds max_depth %d.", nextDepth, maxDepth), "none", 0, 0, core.Usage{}, nil), nil
	}

	var resumed *core.SubagentHistory
	var resumedFrom string
	var subagentID string
	var agentAlias, agentID, versionID string
	var namedSpec *core.SubagentSpec
	var priorToolFilter map[string]bool
	var priorRecords []core.Record

	if resumeID != "" {
		if r.ParentStore == nil {
			mode := requestedMode
			if mode == "" {
				mode = core.SubagentModeReadOnly
			}
			return failedResult("", role, alias, "", "", resumeID, mode, "subagent_not_found",
				fmt.Sprintf("Sub-Agent %q was not found in this session.", resumeID), "none", 0, 0, core.Usage{}, nil), nil
		}
		hist, found, err := r.ParentStore.LoadSubagentHistory(ctx, r.ParentRequest.SessionID, resumeID)
		if err != nil {
			return core.ToolResult{}, err
		}
		if !found {
			mode := requestedMode
			if mode == "" {
				mode = core.SubagentModeReadOnly
			}
			return failedResult("", role, alias, "", "", resumeID, mode, "subagent_not_found",
				fmt.Sprintf("Sub-Agent %q was not found in this session.", resumeID), "none", 0, 0, core.Usage{}, nil), nil
		}
		resumed = &hist
		subagentID = hist.SubagentID
		resumedFrom = hist.SubagentID
		if role == "" {
			role = hist.Role
		}
		if instructions == "" {
			instructions = hist.Instructions
		}
		agentAlias, agentID, versionID = hist.AgentAlias, hist.AgentID, hist.VersionID
		if agentAlias != "" {
			namedSpec = findNamedSubagent(r.ParentRequest.Subagents, agentAlias)
		}
		if len(hist.Tools) > 0 {
			priorToolFilter = make(map[string]bool, len(hist.Tools))
			for _, name := range hist.Tools {
				priorToolFilter[name] = true
			}
		}
		for _, prevTurn := range hist.Turns {
			priorRecords = append(priorRecords, prevTurn.Records...)
		}
	} else {
		subagentID = newShortID()
		if alias != "" {
			namedSpec = findNamedSubagent(r.ParentRequest.Subagents, alias)
			if namedSpec == nil {
				avail := make([]string, 0, len(r.ParentRequest.Subagents))
				for _, s := range r.ParentRequest.Subagents {
					avail = append(avail, s.Alias)
				}
				detail := fmt.Sprintf("Named Sub-Agent %q is not bound on this Agent.", alias)
				if len(avail) > 0 {
					detail += " Available subagents: " + strings.Join(avail, ", ") + "."
				}
				mode := requestedMode
				if mode == "" {
					mode = core.SubagentModeReadOnly
				}
				return failedResult("", role, alias, "", "", "", mode, "unknown_subagent", detail, "none", 0, 0, core.Usage{}, nil), nil
			}
			agentAlias = namedSpec.Alias
			agentID = namedSpec.AgentID
			versionID = namedSpec.VersionID
			if role == "" {
				role = namedSpec.Alias
			}
		}
	}

	parentSpecs, err := r.Registry.Resolve(r.ParentRequest.Tools)
	if err != nil {
		return core.ToolResult{}, err
	}
	mode := resolveMode(requestedMode, resumed, namedSpec, parentSpecs)
	allowedNames := r.filterToolNames(parentSpecs, namedSpec, priorToolFilter, mode, nextDepth, maxDepth)

	var skills []core.SkillMeta
	if namedSpec != nil {
		skills = append([]core.SkillMeta(nil), namedSpec.Skills...)
	}

	childMaxSteps := r.DefaultMaxSteps
	if childMaxSteps <= 0 {
		childMaxSteps = core.DefaultSubagentMaxSteps
	}
	if r.ParentRequest.Budget.MaxSteps > 0 && r.ParentRequest.Budget.MaxSteps < childMaxSteps {
		childMaxSteps = r.ParentRequest.Budget.MaxSteps
	}
	childMaxOutput := r.DefaultMaxOutputTokens
	if childMaxOutput <= 0 {
		childMaxOutput = core.DefaultSubagentMaxOutputTokens
	}
	if r.ParentRequest.Budget.MaxRunOutputTokens > 0 && r.ParentRequest.Budget.MaxRunOutputTokens < childMaxOutput {
		childMaxOutput = r.ParentRequest.Budget.MaxRunOutputTokens
	}

	res, runErr := r.Run(ctx, RunSpec{
		SubagentID:      subagentID,
		ParentCallID:    call.ID,
		Role:            role,
		Mode:            mode,
		Task:            task,
		SystemPrompt:    buildChildInstructions(namedSpec, instructions, role, mode),
		Instructions:    instructions,
		Skills:          skills,
		AllowedTools:    allowedNames,
		MaxSteps:        childMaxSteps,
		MaxOutputTokens: childMaxOutput,
		AllowNested:     nextDepth < maxDepth,
		EnableCompact:   hasName(allowedNames, core.CompactContextTool),
		PriorRecords:    priorRecords,
		AgentAlias:      agentAlias,
		AgentID:         agentID,
		VersionID:       versionID,
		ResumedFrom:     resumedFrom,
	})
	if res.Status != "succeeded" {
		if res.Status == "" && runErr != nil {
			return core.ToolResult{}, runErr
		}
		return failedResult(res.SubagentID, role, agentAlias, agentID, versionID, resumedFrom, mode, res.ErrorCode, res.ErrorDetail, res.SideEffect, res.StepsUsed, res.DurationMS, res.Usage, res.TouchedFiles), res.FatalErr
	}

	maxSummary := r.MaxSummaryTokens
	if maxSummary <= 0 {
		maxSummary = core.DefaultSubagentMaxSummaryTokens
	}
	summary, truncated := truncateToTokens(res.FinalText, maxSummary)
	out := core.SubagentOutput{
		SubagentID:   res.SubagentID,
		Role:         role,
		AgentAlias:   agentAlias,
		AgentID:      agentID,
		VersionID:    versionID,
		ResumedFrom:  resumedFrom,
		Mode:         mode,
		Status:       "succeeded",
		Summary:      summary,
		Truncated:    truncated,
		StepsUsed:    res.StepsUsed,
		DurationMS:   res.DurationMS,
		Usage:        res.Usage,
		TouchedFiles: res.TouchedFiles,
	}
	raw, _ := json.Marshal(out)
	return core.ToolResult{
		CallID:     call.ID,
		Status:     "completed",
		Data:       raw,
		SideEffect: res.SideEffect,
		Complete:   !truncated,
		Truncated:  truncated,
	}, nil
}

func (r *Runner) filterToolNames(parentSpecs []core.ToolSpec, named *core.SubagentSpec, priorFilter map[string]bool, mode string, nextDepth, maxDepth int) []string {
	var namedSet map[string]bool
	if named != nil && len(named.Tools) > 0 {
		namedSet = make(map[string]bool, len(named.Tools))
		for _, n := range named.Tools {
			namedSet[n] = true
		}
	}
	out := make([]string, 0, len(parentSpecs))
	for _, spec := range parentSpecs {
		if !spec.Capabilities.SubagentAllowed {
			continue
		}
		if spec.Name == core.SubagentTool && nextDepth >= maxDepth {
			continue
		}
		if namedSet != nil && !namedSet[spec.Name] && spec.Name != core.CompactContextTool {
			continue
		}
		if priorFilter != nil && !priorFilter[spec.Name] {
			continue
		}
		if mode == core.SubagentModeReadOnly && !spec.Capabilities.ReadOnly {
			continue
		}
		out = append(out, spec.Name)
	}
	return out
}

func findNamedSubagent(list []core.SubagentSpec, alias string) *core.SubagentSpec {
	for i := range list {
		if list[i].Alias == alias {
			return &list[i]
		}
	}
	return nil
}

func hasWriteCapabilities(specs []core.ToolSpec) bool {
	for _, s := range specs {
		if s.Capabilities.SubagentAllowed && !s.Capabilities.ReadOnly {
			return true
		}
	}
	return false
}

func resolveMode(requested string, resumed *core.SubagentHistory, named *core.SubagentSpec, parentSpecs []core.ToolSpec) string {
	parentCanWrite := hasWriteCapabilities(parentSpecs)
	if resumed != nil {
		base := resumed.Mode
		if base == "" {
			base = core.SubagentModeReadOnly
		}
		if requested == core.SubagentModeReadOnly || !parentCanWrite {
			return core.SubagentModeReadOnly
		}
		return base
	}
	if requested != "" {
		if requested == core.SubagentModeWorkspace && !parentCanWrite {
			return core.SubagentModeReadOnly
		}
		return requested
	}
	if named != nil && parentCanWrite {
		for _, n := range named.Tools {
			if n == core.WriteFileTool || n == core.EditFileTool || n == core.CommandTool {
				return core.SubagentModeWorkspace
			}
		}
	}
	return core.SubagentModeReadOnly
}

func hasName(list []string, target string) bool {
	for _, s := range list {
		if s == target {
			return true
		}
	}
	return false
}

func subagentPlatformInstructions(mode, role string, excerptBytes int) string {
	base := core.FormatPlatformInstructions(excerptBytes)
	roleNote := ""
	if role != "" {
		roleNote = fmt.Sprintf(" Your delegated role is %q.", role)
	}
	return fmt.Sprintf("%s You are a delegated Sub-Agent operating in %s mode.%s Focus strictly on the assigned task and return a concise, factual summary of findings and actions taken.", base, mode, roleNote)
}

func buildChildInstructions(named *core.SubagentSpec, extra, role, mode string) string {
	var parts []string
	if named != nil && strings.TrimSpace(named.Instructions) != "" {
		parts = append(parts, strings.TrimSpace(named.Instructions))
	}
	if strings.TrimSpace(extra) != "" {
		parts = append(parts, strings.TrimSpace(extra))
	}
	if len(parts) == 0 {
		if role != "" {
			return fmt.Sprintf("Act as %s in %s mode and complete the delegated task accurately.", role, mode)
		}
		return fmt.Sprintf("Complete the delegated task accurately in %s mode.", mode)
	}
	return strings.Join(parts, "\n\n")
}

func truncateToTokens(s string, maxTokens int) (string, bool) {
	maxBytes := maxTokens * 4
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s, false
	}
	s = s[:maxBytes]
	for len(s) > 0 && !utf8.ValidString(s) {
		s = s[:len(s)-1]
	}
	return s + "\n... [summary truncated]", true
}

func failedResult(id, role, alias, agentID, versionID, resumedFrom, mode, code, detail, effect string, steps int, durationMS int64, usage core.Usage, touched []string) core.ToolResult {
	out := core.SubagentOutput{
		SubagentID:   id,
		Role:         role,
		AgentAlias:   alias,
		AgentID:      agentID,
		VersionID:    versionID,
		ResumedFrom:  resumedFrom,
		Mode:         mode,
		Status:       "failed",
		StepsUsed:    steps,
		DurationMS:   durationMS,
		Usage:        usage,
		TouchedFiles: touched,
		Error:        code,
		ErrorDetail:  detail,
	}
	raw, _ := json.Marshal(out)
	return core.ToolResult{
		Status:     "failed",
		Error:      code,
		Data:       raw,
		SideEffect: effect,
		Complete:   true,
	}
}

type progressTracker struct {
	mu           sync.Mutex
	sessionID    string
	rootRunID    string
	subagentID   string
	parentCallID string
	role         string
	agentAlias   string
	resumedFrom  string
	mode         string
	startedAt    time.Time
	observer     core.Observer
	steps        int
	activeTool   string
	sideEffect   string
	touched      map[string]bool
	usage        core.Usage
}

func (p *progressTracker) Emit(ctx context.Context, ev core.Event) {
	p.mu.Lock()
	switch ev.Kind {
	case core.EventModelAttemptCompleted:
		p.steps++
		if ev.Reply != nil {
			addUsage(&p.usage, ev.Reply.Usage)
		}
	case core.EventToolStarted:
		p.activeTool = ev.ToolName
	case core.EventToolCompleted:
		p.activeTool = ""
		if ev.ToolResult != nil {
			switch ev.ToolResult.SideEffect {
			case "unknown":
				p.sideEffect = "unknown"
			case "committed":
				if p.sideEffect != "unknown" {
					p.sideEffect = "committed"
				}
			}
			if (ev.ToolName == core.WriteFileTool || ev.ToolName == core.EditFileTool) && ev.ToolResult.Status == "completed" {
				var d struct{ Path string }
				if json.Unmarshal(ev.ToolResult.Data, &d) == nil && d.Path != "" {
					p.touched[d.Path] = true
				}
			}
		}
	}
	p.mu.Unlock()
	if ev.Kind == core.EventModelAttemptCompleted || ev.Kind == core.EventToolStarted || ev.Kind == core.EventToolCompleted {
		p.emit(ctx, "running", "")
	}
}

func (p *progressTracker) emit(ctx context.Context, status, errCode string) {
	p.mu.Lock()
	prog := core.SubagentProgress{
		SubagentID:     p.subagentID,
		ParentCallID:   p.parentCallID,
		Role:           p.role,
		AgentAlias:     p.agentAlias,
		ResumedFrom:    p.resumedFrom,
		Mode:           p.mode,
		Status:         status,
		StepsCompleted: p.steps,
		ActiveTool:     p.activeTool,
		Usage:          p.usage,
		DurationMS:     time.Since(p.startedAt).Milliseconds(),
		Error:          errCode,
	}
	obs := p.observer
	p.mu.Unlock()
	if obs != nil {
		obs.Emit(ctx, core.Event{
			Kind:             core.EventSubagentProgress,
			Timestamp:        time.Now().UTC(),
			SessionID:        p.sessionID,
			RunID:            p.rootRunID,
			SubagentID:       p.subagentID,
			CallID:           p.parentCallID,
			Status:           status,
			Error:            errCode,
			SubagentProgress: &prog,
		})
	}
}

func (p *progressTracker) snapshot() (int, []string, string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	effect := p.sideEffect
	if effect == "" {
		effect = "none"
	}
	files := make([]string, 0, len(p.touched))
	for f := range p.touched {
		files = append(files, f)
	}
	sort.Strings(files)
	return p.steps, files, effect
}

func addUsage(dst *core.Usage, add core.Usage) {
	merge := func(target **int64, delta *int64) {
		if delta == nil {
			return
		}
		if *target == nil {
			v := *delta
			*target = &v
			return
		}
		v := **target + *delta
		*target = &v
	}
	merge(&dst.Input, add.Input)
	merge(&dst.Output, add.Output)
	merge(&dst.CacheRead, add.CacheRead)
	merge(&dst.CacheWrite, add.CacheWrite)
	merge(&dst.ReasoningTokens, add.ReasoningTokens)
}
