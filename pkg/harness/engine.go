package harness

import (
	"context"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/imalimin/mass/pkg/harness/budget"
	hcontext "github.com/imalimin/mass/pkg/harness/context"
	"github.com/imalimin/mass/pkg/harness/gates"
	"github.com/imalimin/mass/pkg/harness/loop"
	"github.com/imalimin/mass/pkg/harness/memstore"
	"github.com/imalimin/mass/pkg/harness/model"
	"github.com/imalimin/mass/pkg/harness/stdtools"
	"github.com/imalimin/mass/pkg/harness/subagent"
	"github.com/imalimin/mass/pkg/harness/tool"
)

// EngineConfig wires the 5 host Port implementations into the pure execution kernel.
type EngineConfig struct {
	Model         ModelClient
	Store         RunStore
	Env           Environment
	Observer      Observer
	Tools         []ToolHandler
	DisableStdEnv bool
	GateConfig    *gates.Config // nil defaults to gates.DefaultConfig()
	Gates         []gates.Gate  // optional custom/verifier gates appended alongside builtins
}

// Engine is the single entry point for executing Agent Runs on pkg/harness.
type Engine struct {
	cfg EngineConfig
}

// NewEngine validates and constructs an Engine. When Store is nil an isolated
// in-memory memstore.Store is provisioned automatically.
func NewEngine(cfg EngineConfig) (*Engine, error) {
	if cfg.Model == nil {
		return nil, ErrInvalid
	}
	if cfg.Store == nil {
		cfg.Store = memstore.New()
	}
	if cfg.Observer == nil {
		cfg.Observer = NopObserver{}
	}
	return &Engine{cfg: cfg}, nil
}

// Run executes a single Agent Run to completion, suspension (waiting_input), or error.
func (e *Engine) Run(ctx context.Context, req RunRequest) (Outcome, error) {
	if err := ctx.Err(); err != nil {
		if cause := context.Cause(ctx); cause != nil {
			return Outcome{}, cause
		}
		return Outcome{}, err
	}
	if req.SessionID == "" {
		req.SessionID = uuid.NewString()
	}
	if req.RunID == "" {
		req.RunID = uuid.NewString()
	}
	startedAt := req.StartedAt
	if startedAt.IsZero() {
		startedAt = time.Now().UTC()
	}
	if req.Budget.MaxSteps <= 0 {
		req.Budget.MaxSteps = 32
	}

	if req.InitialInput != nil {
		evID := req.InitialInput.EventID
		if evID == "" {
			evID = uuid.NewString()
		}
		if err := e.cfg.Store.Append(ctx, req.SessionID, Record{
			EventID:    evID,
			RunID:      req.RunID,
			OccurredAt: startedAt,
			Kind:       RecordUserTurn,
			UserTurn: &UserTurnRecord{
				Text:        req.InitialInput.Text,
				Attachments: req.InitialInput.Attachments,
				Images:      req.InitialInput.Images,
			},
		}); err != nil {
			return Outcome{}, err
		}
	}

	var spillMu sync.Mutex
	var runSpills []SpilledOutput
	addSpill := func(sp SpilledOutput) {
		if sp.Path == "" {
			return
		}
		spillMu.Lock()
		runSpills = append(runSpills, sp)
		spillMu.Unlock()
	}
	getSpills := func() []SpilledOutput {
		spillMu.Lock()
		defer spillMu.Unlock()
		out := make([]SpilledOutput, len(runSpills))
		copy(out, runSpills)
		return out
	}

	// Wrap observer to track spilled outputs generated during this Run for Exec hydration.
	wrappedObs := ObserverFunc(func(octx context.Context, ev Event) {
		if ev.Kind == EventToolCompleted && ev.ToolResult != nil {
			for _, sp := range ev.ToolResult.SpilledOutputs {
				addSpill(sp)
			}
		}
		e.cfg.Observer.Emit(octx, ev)
	})

	gateCfg := gates.DefaultConfig()
	if e.cfg.GateConfig != nil {
		gateCfg = *e.cfg.GateConfig
	}
	effectiveMaxRunOutput := req.Budget.MaxRunOutputTokens
	if effectiveMaxRunOutput <= 0 && gateCfg.Enabled && gateCfg.Budget.MaxRunOutputTokens > 0 {
		effectiveMaxRunOutput = gateCfg.Budget.MaxRunOutputTokens
	}
	effectiveMaxRunTotal := req.Budget.MaxTotalTokens
	if effectiveMaxRunTotal <= 0 && gateCfg.Enabled && gateCfg.Budget.MaxRunTotalTokens > 0 {
		effectiveMaxRunTotal = gateCfg.Budget.MaxRunTotalTokens
	}

	ctrl := budget.New(budget.Config{
		SessionID:          req.SessionID,
		RunID:              req.RunID,
		StartedAt:          startedAt,
		Timeout:            req.Budget.Timeout,
		MaxSteps:           req.Budget.MaxSteps,
		StepsCompleted:     req.StepsCompleted,
		MaxInputTokens:     req.Budget.MaxInputTokens,
		MaxOutput:          req.Model.MaxOutputTokens,
		MaxTotalTokens:     effectiveMaxRunTotal,
		MaxRunOutputTokens: effectiveMaxRunOutput,
		Observer:           wrappedObs,
	})

	reg := tool.NewRegistry()
	if e.cfg.Env != nil && !e.cfg.DisableStdEnv {
		for _, h := range stdtools.All(e.cfg.Env, e.cfg.Store, stdtools.Options{
			InlineBytes:         req.Budget.InlineBytes,
			ContextExcerptBytes: req.Budget.ContextExcerptBytes,
			CommandTimeout:      req.Budget.CommandTimeout,
			MaxLogBytes:         req.Budget.MaxLogBytes,
			SpilledRefs:         getSpills,
		}) {
			reg.Register(h)
		}
	}
	for _, h := range e.cfg.Tools {
		reg.Register(h)
	}

	planner := &hcontext.Planner{
		Store:                  e.cfg.Store,
		Env:                    e.cfg.Env,
		Observer:               wrappedObs,
		Tools:                  reg,
		Request:                req,
		EmergencyTargetPercent: req.Budget.EmergencyTargetPercent,
		OnArchive:              addSpill,
	}
	reg.Register(hcontext.NewCompactTool(planner))

	maxDepth := req.Budget.SubagentMaxDepth
	if maxDepth <= 0 {
		maxDepth = 1
	}
	subMaxOutput := req.Budget.SubagentMaxOutputTokens
	if subMaxOutput <= 0 {
		subMaxOutput = DefaultSubagentMaxOutputTokens
	}
	if effectiveMaxRunOutput > 0 && effectiveMaxRunOutput < subMaxOutput {
		subMaxOutput = effectiveMaxRunOutput
	}
	subRunner := &subagent.Runner{
		ParentRequest:          req,
		Depth:                  0,
		MaxDepth:               maxDepth,
		DefaultMaxSteps:        req.Budget.SubagentMaxSteps,
		DefaultMaxOutputTokens: subMaxOutput,
		MaxSummaryTokens:       req.Budget.SubagentMaxSummary,
		Client:                 e.cfg.Model,
		ParentStore:            e.cfg.Store,
		Env:                    e.cfg.Env,
		ParentBudget:           ctrl,
		Registry:               reg,
		Observer:               wrappedObs,
	}
	reg.Register(subRunner)

	// Align compact_context in explicit tool lists when compression == "summary".
	if len(req.Tools) > 0 {
		req.Tools = alignCompactTool(req.Tools, req.Budget.Compression)
		planner.Request = req
		subRunner.ParentRequest = req
	}

	gw := &model.Gateway{
		Client:    e.cfg.Model,
		Store:     e.cfg.Store,
		Budget:    ctrl,
		Observer:  wrappedObs,
		SessionID: req.SessionID,
		RunID:     req.RunID,
		Model:     req.Model,
	}
	gw.SetInitialStep(req.StepsCompleted)

	disp := &tool.Dispatcher{
		Registry:  reg,
		Enabled:   req.Tools,
		Budget:    ctrl,
		Store:     e.cfg.Store,
		Observer:  wrappedObs,
		SessionID: req.SessionID,
		RunID:     req.RunID,
	}

	var engineering bool
	if len(req.Tools) > 0 {
		engineering = gates.HasEngineeringToolNames(req.Tools)
	} else {
		if resolved, rerr := reg.Resolve(nil); rerr == nil {
			engineering = gates.HasEngineeringToolSpecs(resolved)
		}
	}

	activeGates := gates.BuildBuiltinGates(gateCfg, engineering)
	if len(e.cfg.Gates) > 0 {
		activeGates = append(activeGates, e.cfg.Gates...)
	}

	var gateEngine *gates.Engine
	var factTracker *gates.FactTracker
	var envProbe gates.EnvProbe
	if len(activeGates) > 0 {
		gateEngine = gates.NewEngine(activeGates, gates.EngineOption{
			GlobalCooldownSteps: gateCfg.GlobalCooldownSteps,
			MaxStopBlocks:       gateCfg.RedBeforeGreen.MaxStopBlocks,
			MaxTotalStopBlocks:  gateCfg.MaxTotalStopBlocks,
		})
		origInstr := ""
		if req.InitialInput != nil {
			origInstr = req.InitialInput.Text
		}
		effectiveContextBudget := int64(hcontext.BudgetTokens(req))
		factTracker = gates.NewFactTracker(
			req.Budget.MaxSteps,
			effectiveContextBudget,
			effectiveMaxRunOutput,
			origInstr,
		)
		if effectiveMaxRunTotal > 0 {
			factTracker.SetMaxRunTotalTokens(effectiveMaxRunTotal)
		}
		if _, ok := disp.Capabilities(CompactContextTool); ok {
			factTracker.SetCanCompactContext(true)
			targetPct := req.Budget.EmergencyTargetPercent
			if targetPct <= 0 || targetPct >= 100 {
				targetPct = DefaultEmergencyTargetPercent
			}
			factTracker.SetContextCompactThreshold(effectiveContextBudget * int64(targetPct) / 100)
		}
		envProbe = gates.NewEnvProbe(e.cfg.Env)
	}

	exec := &loop.Executor{
		Planner:       planner,
		Model:         gw,
		Tools:         disp,
		Control:       ctrl,
		Store:         e.cfg.Store,
		Observer:      wrappedObs,
		SessionID:     req.SessionID,
		RunID:         req.RunID,
		MaxSteps:      req.Budget.MaxSteps,
		Compression:   req.Budget.Compression,
		Gates:         gateEngine,
		Facts:         factTracker,
		EnvProbe:      envProbe,
		SubAgentSpawn: &gateSubAgentSpawner{runner: subRunner, env: e.cfg.Env, commandTimeout: req.Budget.CommandTimeout},
	}

	return exec.Execute(ctx, req.StepsCompleted)
}

type gateSubAgentSpawner struct {
	runner         *subagent.Runner
	env            Environment
	commandTimeout time.Duration
}

func (s *gateSubAgentSpawner) SpawnGateSubAgent(ctx context.Context, parentCallID string, req gates.SubAgentRequest) (gates.SubAgentResult, error) {
	allowed := []string{ReadFileTool, GlobTool, GrepTool}
	var extra []ToolHandler
	if req.EnableReadOnlyExec && s.env != nil {
		extra = append(extra, gates.NewReadOnlyCommandTool(s.env, s.commandTimeout))
		allowed = append(allowed, gates.ReadOnlyCommandToolName)
	}
	maxSteps := req.MaxSteps
	if maxSteps <= 0 {
		maxSteps = 8
	}
	maxOut := req.MaxOutputTokens
	if maxOut <= 0 {
		maxOut = 15_000
	}
	role := req.Role
	if role == "" {
		role = string(req.Mode)
	}
	res, err := s.runner.Run(ctx, subagent.RunSpec{
		ParentCallID:    parentCallID,
		Role:            role,
		Mode:            SubagentModeReadOnly,
		Task:            req.Prompt,
		SystemPrompt:    req.SystemPrompt,
		Instructions:    req.SystemPrompt,
		AllowedTools:    allowed,
		ExtraTools:      extra,
		MaxSteps:        maxSteps,
		MaxOutputTokens: maxOut,
		AllowNested:     false,
		EnableCompact:   false,
		PriorRecords:    nil,
	})
	return gates.SubAgentResult{
		SubagentID: res.SubagentID,
		Status:     res.Status,
		FinalText:  res.FinalText,
		ErrorCode:  res.ErrorCode,
		StepsUsed:  res.StepsUsed,
		FatalErr:   res.FatalErr,
	}, err
}

func alignCompactTool(tools []string, compression string) []string {
	out := make([]string, 0, len(tools)+1)
	hasCompact := false
	for _, name := range tools {
		if name == CompactContextTool {
			if compression != CompressionSummary {
				continue
			}
			hasCompact = true
		}
		out = append(out, name)
	}
	if compression == CompressionSummary && !hasCompact {
		out = append(out, CompactContextTool)
	}
	return out
}
