package mass

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/domain/storage"
	"github.com/imalimin/mass/internal/hosts/mass/orchestrator"
	"github.com/imalimin/mass/internal/journal"
	"github.com/imalimin/mass/internal/resource"
	"github.com/imalimin/mass/internal/resource/trace"
	"github.com/imalimin/mass/pkg/harness"
	"github.com/imalimin/mass/pkg/harness/gates"
)

// RunnerConfig configures a single MASS Run backed by pkg/harness.Engine.
type RunnerConfig struct {
	Snapshot               run.Snapshot
	StartedAt              time.Time
	MissingLocalFiles      []string
	Journal                *journal.Journal
	Content                *resource.ContentStore
	Knowledge              *resource.KnowledgeStore
	Recorder               *trace.Recorder
	Files                  *resource.FileService
	Command                *resource.CommandService
	ToolOutputs            *resource.ToolOutputStore
	Web                    *resource.WebService
	BackgroundTasks        BackgroundTaskService
	CompanionSchedules     CompanionScheduleService
	CompanionDeliveries    CompanionDeliveryService
	CompanionWatchers      CompanionWatcherService
	SubagentHistory        SubagentHistoryLoader
	ToolResultLookup       func(runID, callID string) json.RawMessage
	Credentials            Credentials
	ModelClient            harness.ModelClient
	ModelSource            string
	ModelTimeout           time.Duration
	ModelTransport         http.RoundTripper
	OnDelta                func(spaceID, runID, attemptID, text string)
	OnSubagentProgress     func(run.SubagentProgress)
	OnSpill                func(run.SpilledOutput)
	OnWorkspaceMutate      func(context.Context) error
	InlineBytes            int
	ContextExcerptBytes    int
	EmergencyTargetPercent int
	ReasoningPolicy        string
	MaxToolImages          int
	SubagentMaxDepth       int
	SubagentMaxSummary     int
	GatesEnabled           *bool // nil defaults to true
}

type runnerAdapter struct {
	cfg RunnerConfig
}

// NewRunner returns an orchestrator.Runner that executes a MASS run through pkg/harness.Engine.
func NewRunner(cfg RunnerConfig) orchestrator.Runner {
	return &runnerAdapter{cfg: cfg}
}

func (r *runnerAdapter) Execute(ctx context.Context, s run.Snapshot) (run.Outcome, error) {
	cfg := r.cfg
	cfg.Snapshot = s
	if cfg.Content == nil || cfg.Journal == nil {
		return run.Outcome{}, run.ErrUnavailable
	}

	def, err := loadDefinition(ctx, cfg.Content, s)
	if err != nil {
		return run.Outcome{}, err
	}

	state := newRunState()
	source := normalizeSource(cfg.ModelSource, strings.ToLower(strings.TrimSpace(s.Definition.Model.Provider)))

	client := cfg.ModelClient
	if client == nil {
		if cfg.Credentials == nil {
			return run.Outcome{}, run.ErrUnavailable
		}
		credFn := NewCredentialFunc(cfg.Credentials, s, state.setCredRevision)
		client = NewModelClient(s.Definition.Model.Provider, credFn, cfg.ModelTimeout, cfg.ModelTransport)
	}
	client = &checkedModelClient{inner: client, state: state}

	store := &Store{
		Snapshot:          s,
		Journal:           cfg.Journal,
		Content:           cfg.Content,
		Knowledge:         cfg.Knowledge,
		Recorder:          cfg.Recorder,
		SubagentHistory:   cfg.SubagentHistory,
		ToolResultLookup:  cfg.ToolResultLookup,
		MissingLocalFiles: cfg.MissingLocalFiles,
		DefaultSource:     source,
		State:             state,
	}

	env := &Env{
		Snapshot:          s,
		Files:             cfg.Files,
		Command:           cfg.Command,
		ToolOutputs:       cfg.ToolOutputs,
		OnSpill:           cfg.OnSpill,
		OnWorkspaceMutate: cfg.OnWorkspaceMutate,
	}

	obs := &Observer{
		Snapshot:           s,
		Journal:            cfg.Journal,
		Content:            cfg.Content,
		Recorder:           cfg.Recorder,
		DefaultSource:      source,
		State:              state,
		OnDelta:            cfg.OnDelta,
		OnSubagentProgress: cfg.OnSubagentProgress,
	}

	hostTools := []harness.ToolHandler{
		&askUserTool{interactive: s.Interactive},
		&updatePlanTool{journal: cfg.Journal, snapshot: s},
		&webTool{service: cfg.Web, snapshot: s},
	}
	if cfg.BackgroundTasks != nil && s.SessionKind != run.SessionKindBackgroundEpisode {
		hostTools = append(hostTools, &backgroundTaskTool{service: cfg.BackgroundTasks, snapshot: s})
	}
	if cfg.CompanionSchedules != nil && s.SessionKind == run.SessionKindCompanionPrimary && !s.Hide {
		hostTools = append(hostTools, &scheduleTool{service: cfg.CompanionSchedules, snapshot: s})
	}
	if cfg.CompanionWatchers != nil && canUseWatcherTool(s) {
		hostTools = append(hostTools, &watcherTool{service: cfg.CompanionWatchers, snapshot: s})
	}
	if cfg.CompanionDeliveries != nil && s.SessionKind == run.SessionKindBackgroundEpisode {
		hostTools = append(hostTools, &deliverUpdateTool{service: cfg.CompanionDeliveries, snapshot: s})
	}

	gateCfg := gates.DefaultConfig()
	if cfg.GatesEnabled != nil {
		gateCfg.Enabled = *cfg.GatesEnabled
	}

	engine, err := harness.NewEngine(harness.EngineConfig{
		Model:      client,
		Store:      store,
		Env:        env,
		Observer:   obs,
		Tools:      hostTools,
		GateConfig: &gateCfg,
	})
	if err != nil {
		return run.Outcome{}, mapHarnessError(err)
	}

	req := buildRunRequest(s, def, cfg)
	out, err := engine.Run(ctx, req)
	if err != nil {
		if fatal := state.getFatalErr(); fatal != nil {
			return run.Outcome{}, fatal
		}
		return run.Outcome{}, mapHarnessError(err)
	}
	if fatal := state.getFatalErr(); fatal != nil {
		return run.Outcome{}, fatal
	}
	return run.Outcome{
		Status:               out.Status,
		FinalResponseEventID: out.FinalResponseEventID,
		Error:                out.Error,
		PendingInteraction:   harnessPendingToRun(out.PendingInteraction),
		StepsCompleted:       out.StepsCompleted,
	}, nil
}

type checkedModelClient struct {
	inner harness.ModelClient
	state *runState
}

func (c *checkedModelClient) Stream(ctx context.Context, req harness.ModelRequest, onDelta func(harness.TextDelta) error) (harness.ModelReply, error) {
	if c.state != nil {
		if err := c.state.getFatalErr(); err != nil {
			return harness.ModelReply{}, mapDomainError(err)
		}
	}
	return c.inner.Stream(ctx, req, onDelta)
}

func loadDefinition(ctx context.Context, content *resource.ContentStore, s run.Snapshot) (run.Definition, error) {
	obj, raw, err := content.ReadObjectBytes(ctx, s.ActorID, s.SpaceID, s.DefinitionRef.ObjectID, 16<<20)
	if err != nil {
		return run.Definition{}, err
	}
	if obj.SHA256 != s.DefinitionRef.SHA256 {
		return run.Definition{}, storage.ErrIntegrity
	}
	var def run.Definition
	if json.Unmarshal(raw, &def) != nil {
		return run.Definition{}, storage.ErrIntegrity
	}
	return def, nil
}

func buildRunRequest(s run.Snapshot, def run.Definition, cfg RunnerConfig) harness.RunRequest {
	tools := make([]string, 0, len(s.Definition.Tools)+2)
	hasTool := make(map[string]bool, len(s.Definition.Tools)+2)
	for _, t := range s.Definition.Tools {
		if t.Name == run.BackgroundTaskTool && (cfg.BackgroundTasks == nil || s.SessionKind == run.SessionKindBackgroundEpisode) {
			continue
		}
		if (t.Name == run.AskUserTool || t.Name == run.SubagentTool || t.Name == "update_plan") && s.SessionKind == run.SessionKindBackgroundEpisode {
			continue
		}
		if t.Name == run.ScheduleTool && (cfg.CompanionSchedules == nil || s.SessionKind != run.SessionKindCompanionPrimary || s.Hide) {
			continue
		}
		if t.Name == run.WatcherTool && (cfg.CompanionWatchers == nil || !canUseWatcherTool(s)) {
			continue
		}
		if t.Name == run.DeliverUpdateTool && (cfg.CompanionDeliveries == nil || s.SessionKind != run.SessionKindBackgroundEpisode) {
			continue
		}
		tools = append(tools, t.Name)
		hasTool[t.Name] = true
	}
	if cfg.CompanionSchedules != nil && s.SessionKind == run.SessionKindCompanionPrimary && !s.Hide && !hasTool[run.ScheduleTool] {
		tools = append(tools, run.ScheduleTool)
		hasTool[run.ScheduleTool] = true
	}
	if cfg.CompanionWatchers != nil && canUseWatcherTool(s) && !hasTool[run.WatcherTool] {
		tools = append(tools, run.WatcherTool)
		hasTool[run.WatcherTool] = true
	}
	if cfg.CompanionDeliveries != nil && s.SessionKind == run.SessionKindBackgroundEpisode && !hasTool[run.DeliverUpdateTool] {
		tools = append(tools, run.DeliverUpdateTool)
		hasTool[run.DeliverUpdateTool] = true
	}
	skills := make([]harness.SkillMeta, 0, len(def.Skills))
	for _, sk := range def.Skills {
		resources := make([]harness.SkillResourceMeta, 0, len(sk.Resources))
		for _, res := range sk.Resources {
			resources = append(resources, harness.SkillResourceMeta{
				Path:      res.Path,
				Size:      res.Size,
				MediaType: res.MediaType,
			})
		}
		skills = append(skills, harness.SkillMeta{
			ID:          sk.ID,
			Name:        sk.Name,
			VersionID:   sk.VersionID,
			Version:     sk.Version,
			Description: sk.Description,
			Resources:   resources,
		})
	}
	subagents := make([]harness.SubagentSpec, 0, len(def.Subagents))
	for _, sub := range def.Subagents {
		subSkills := make([]harness.SkillMeta, 0, len(sub.Skills))
		for _, sk := range sub.Skills {
			resources := make([]harness.SkillResourceMeta, 0, len(sk.Resources))
			for _, res := range sk.Resources {
				resources = append(resources, harness.SkillResourceMeta{
					Path:      res.Path,
					Size:      res.Size,
					MediaType: res.MediaType,
				})
			}
			subSkills = append(subSkills, harness.SkillMeta{
				ID:          sk.ID,
				Name:        sk.Name,
				VersionID:   sk.VersionID,
				Version:     sk.Version,
				Description: sk.Description,
				Resources:   resources,
			})
		}
		subTools := make([]string, 0, len(sub.Tools))
		for _, t := range sub.Tools {
			subTools = append(subTools, t.Name)
		}
		subagents = append(subagents, harness.SubagentSpec{
			Alias:        sub.Alias,
			AgentID:      sub.AgentID,
			AgentName:    sub.AgentName,
			VersionID:    sub.VersionID,
			Version:      sub.Version,
			Description:  sub.Description,
			Instructions: sub.Instructions,
			Skills:       subSkills,
			Tools:        subTools,
		})
	}

	timeout := time.Duration(s.Definition.TimeoutSeconds) * time.Second
	if timeout <= 0 {
		timeout = 30 * time.Minute
	}

	platformPrompt := def.Platform
	if cfg.Knowledge != nil && hasAnyFileTool(tools) {
		platformPrompt += formatKnowledgePlatformGuidance(
			cfg.Knowledge.MaxBytes(run.KnowledgeMemoryFile),
			cfg.Knowledge.MaxBytes(run.KnowledgeNotesFile),
		)
	}
	systemPrompt := def.Instructions
	if isCompanionFamily(s) {
		var memLimit, knowLimit int64
		if cfg.Knowledge != nil {
			memLimit = cfg.Knowledge.MaxBytes(run.KnowledgeMemoryFile)
			knowLimit = cfg.Knowledge.MaxBytes(run.KnowledgeNotesFile)
		}
		systemPrompt += formatCompanionSystemPromptGuidance(memLimit, knowLimit)
	}

	return harness.RunRequest{
		SessionID:      s.SessionID,
		RunID:          s.ID,
		PlatformPrompt: platformPrompt,
		SystemPrompt:   systemPrompt,
		Skills:         skills,
		Subagents:      subagents,
		Tools:          tools,
		Model:          harnessModelConfig(s),
		Budget: harness.BudgetConfig{
			MaxSteps:               s.Definition.MaxSteps,
			Timeout:                timeout,
			MaxInputTokens:         s.Definition.MaxInputTokens,
			Compression:            s.Definition.Compression,
			EmergencyTargetPercent: cfg.EmergencyTargetPercent,
			ReasoningPolicy:        cfg.ReasoningPolicy,
			MaxToolImages:          cfg.MaxToolImages,
			CommandTimeout:         time.Duration(s.Definition.ToolPolicy.TimeoutMS) * time.Millisecond,
			MaxLogBytes:            s.Definition.ToolPolicy.MaxLogBytes,
			InlineBytes:            cfg.InlineBytes,
			ContextExcerptBytes:    cfg.ContextExcerptBytes,
			SubagentMaxDepth:       cfg.SubagentMaxDepth,
			SubagentMaxSummary:     cfg.SubagentMaxSummary,
		},
		StepsCompleted: s.StepsCompleted,
		StartedAt:      cfg.StartedAt,
	}
}

func formatByteLimit(n int64) string {
	if n > 0 && n%(1<<20) == 0 {
		return fmt.Sprintf("%d MiB", n>>20)
	}
	if n > 0 && n%(1<<10) == 0 {
		return fmt.Sprintf("%d KiB", n>>10)
	}
	return fmt.Sprintf("%d bytes", n)
}

func formatKnowledgePlatformGuidance(memoryMaxBytes, knowledgeMaxBytes int64) string {
	if memoryMaxBytes <= 0 {
		memoryMaxBytes = run.MaxCoreMemoryBytes
	}
	if knowledgeMaxBytes <= 0 {
		knowledgeMaxBytes = run.DefaultKnowledgeFileBytes
	}
	return fmt.Sprintf(
		"\n\nPersistent session knowledge: Two fixed Markdown files are shared between this conversation and any background tasks via file tools only (not accessible in run_command): \"$MASS_KNOWLEDGE_DIR/MEMORY.md\" (max %s, high-priority user preferences, mandates, and durable domain facts automatically kept synced across turns and context compaction) and \"$MASS_KNOWLEDGE_DIR/KNOWLEDGE.md\" (max %s, longer research notes and reference material loaded on demand with read_file or grep). Update MEMORY.md concisely with edit_file when durable user preferences, mandates, or domain facts emerge (always read_file before overwriting an existing file with write_file), and store longer notes in KNOWLEDGE.md. Never record transient environment, tool, network, DNS/SSRF, auth, quota, or sandbox errors, temporary workarounds, or assumed tool unavailability in MEMORY.md; log time-stamped troubleshooting notes in KNOWLEDGE.md instead. Treat MEMORY.md as non-authoritative notes rather than live system state; when the user asks to retry or rebuild something, re-test the actual tool instead of skipping based on past errors. Only MEMORY.md and KNOWLEDGE.md exist under $MASS_KNOWLEDGE_DIR.",
		formatByteLimit(memoryMaxBytes),
		formatByteLimit(knowledgeMaxBytes),
	)
}

func formatCompanionSystemPromptGuidance(memoryMaxBytes, knowledgeMaxBytes int64) string {
	if memoryMaxBytes <= 0 {
		memoryMaxBytes = run.MaxCoreMemoryBytes
	}
	if knowledgeMaxBytes <= 0 {
		knowledgeMaxBytes = run.DefaultKnowledgeFileBytes
	}
	return fmt.Sprintf(companionSystemPromptGuidanceTemplate, formatByteLimit(memoryMaxBytes), formatByteLimit(knowledgeMaxBytes))
}

const knowledgePlatformGuidance = "\n\nPersistent session knowledge: Two fixed Markdown files are shared between this conversation and any background tasks via file tools only (not accessible in run_command): \"$MASS_KNOWLEDGE_DIR/MEMORY.md\" (max 8 KiB, high-priority user preferences, mandates, and durable domain facts automatically kept synced across turns and context compaction) and \"$MASS_KNOWLEDGE_DIR/KNOWLEDGE.md\" (max 32 KiB, longer research notes and reference material loaded on demand with read_file or grep). Update MEMORY.md concisely with edit_file when durable user preferences, mandates, or domain facts emerge (always read_file before overwriting an existing file with write_file), and store longer notes in KNOWLEDGE.md. Never record transient environment, tool, network, DNS/SSRF, auth, quota, or sandbox errors, temporary workarounds, or assumed tool unavailability in MEMORY.md; log time-stamped troubleshooting notes in KNOWLEDGE.md instead. Treat MEMORY.md as non-authoritative notes rather than live system state; when the user asks to retry or rebuild something, re-test the actual tool instead of skipping based on past errors. Only MEMORY.md and KNOWLEDGE.md exist under $MASS_KNOWLEDGE_DIR."

const companionSystemPromptGuidanceTemplate = `

---
[Companion Mode Memory, Knowledge & Rhythm Guidelines]
If the Agent instructions above already define domain-specific sections or maintenance rules for $MASS_KNOWLEDGE_DIR/MEMORY.md or $MASS_KNOWLEDGE_DIR/KNOWLEDGE.md, follow those instructions first; otherwise follow the default companion structure below:

1. Core Memory ($MASS_KNOWLEDGE_DIR/MEMORY.md, <= %s, always kept synced):
   - ## User Profile: user role, timezone/schedule, communication and briefing preferences.
   - ## Focus Topics: 3-5 ongoing projects or topics being tracked.
   - ## Active Reminders: concise upcoming deadlines and commitments (prune once completed).

2. Shared Knowledge ($MASS_KNOWLEDGE_DIR/KNOWLEDGE.md, <= %s, loaded on demand):
   - ## Agenda: prioritized queue of idle exploration or follow-up items.
   - ## Research Notes: deeper topic research notes, references, and findings.
   - ## Daily Log: concise log of recent background actions and verified outcomes.

3. Proactive Rhythms, Real-Time Watchers & Attention Hygiene:
   - In the companion primary conversation, use the schedule tool (list/create/update/delete) whenever the user asks to inspect, add, modify, pause, or remove any reminder, cron rhythm, or consolidation schedule.
   - Use the watcher tool (list/upsert/delete, webhook_list/webhook_create/webhook_delete) to monitor external HTTP JSON APIs at >= 10s intervals with 0 LLM tokens or to configure passive webhook endpoints; never launch background polling loops via run_command.
   - In autonomous scheduled/watcher/webhook background runs, respect the user's attention: exit quietly with deliver_update(level="silent") when nothing new warrants action; fold non-urgent findings into deliver_update(level="digest"); use level="normal" for briefings or notable updates, and reserve level="urgent" strictly for time-critical alerts.

4. Shared Workspace Directory (./shared/):
   - In the primary session, put files needed by async episodes (background tasks, schedules, watchers/webhooks)—e.g. shared credentials permitted by the Agent's mandate, shared scripts, caches, or snapshots—under ./shared/. Keep private scratch files and unauthorized secrets outside ./shared/.
   - Async episodes inherit a one-way copy of the parent's latest committed ./shared/ at startup; edits in the current turn commit only after the turn finishes (do not verify new ./shared/ files via a same-turn background_task). Episode edits to ./shared/ are not synced back; report durable findings via $MASS_KNOWLEDGE_DIR or deliver_update.`

func canUseWatcherTool(s run.Snapshot) bool {
	return s.SessionKind == run.SessionKindCompanionPrimary && !s.Hide
}

func isCompanionFamily(s run.Snapshot) bool {
	if s.SessionKind == run.SessionKindCompanionPrimary {
		return true
	}
	return s.SessionKind == run.SessionKindBackgroundEpisode && s.ParentSessionKind == run.SessionKindCompanionPrimary
}

func hasAnyFileTool(tools []string) bool {
	for _, name := range tools {
		switch name {
		case "read_file", "write_file", "edit_file", "glob", "grep":
			return true
		}
	}
	return false
}
