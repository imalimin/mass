package gates

import (
	"context"
	"fmt"
	"strings"
	"sync"
)

// FreshContextAuditGate triggers an isolated-context read-only investigator sub-agent
// when the main agent exhibits tunnel vision (repeated identical errors) or prolonged
// high token/context spend without reproducing the failure or editing source files.
type FreshContextAuditGate struct {
	mu                   sync.Mutex
	minStepForContextRot int
	outputTokenThreshold int64
	sameErrorThreshold   int
	maxTriggers          int
	subAgentMaxSteps     int
	subAgentMaxOutput    int64
	enableReadOnlyExec   bool
	triggers             int
}

func NewFreshContextAuditGate(cfg Config) *FreshContextAuditGate {
	c := cfg.FreshContextAudit
	if c.MinStepForContextRot <= 0 {
		c.MinStepForContextRot = 10
	}
	if c.OutputTokenThreshold <= 0 {
		c.OutputTokenThreshold = 40_000
	}
	if c.SameErrorThreshold <= 0 {
		c.SameErrorThreshold = 3
	}
	if c.MaxTriggers <= 0 {
		c.MaxTriggers = 2
	}
	if c.SubAgentMaxSteps <= 0 {
		c.SubAgentMaxSteps = 8
	}
	if c.SubAgentMaxOutput <= 0 {
		c.SubAgentMaxOutput = 15_000
	}
	return &FreshContextAuditGate{
		minStepForContextRot: c.MinStepForContextRot,
		outputTokenThreshold: c.OutputTokenThreshold,
		sameErrorThreshold:   c.SameErrorThreshold,
		maxTriggers:          c.MaxTriggers,
		subAgentMaxSteps:     c.SubAgentMaxSteps,
		subAgentMaxOutput:    c.SubAgentMaxOutput,
		enableReadOnlyExec:   c.EnableReadOnlyExec,
	}
}

func (g *FreshContextAuditGate) Name() string                  { return "fresh_context_audit" }
func (g *FreshContextAuditGate) SubscribedEvents() []EventType { return []EventType{EventAfterStep} }
func (g *FreshContextAuditGate) Priority() int                 { return 80 }
func (g *FreshContextAuditGate) CooldownSteps() int            { return 6 }

func (g *FreshContextAuditGate) Evaluate(_ context.Context, _ EventType, snap *RunSnapshot, _ EnvProbe) (GateAction, error) {
	if snap == nil {
		return GateAction{Type: ActionNoop}, nil
	}
	g.mu.Lock()
	if g.triggers >= g.maxTriggers {
		g.mu.Unlock()
		return GateAction{Type: ActionNoop}, nil
	}

	reason := ""
	noProgress := !snap.HasFailingRepro && len(snap.EditedSourceFiles) == 0
	switch {
	case snap.StepHadError && hasRepeatedTailHash(snap.RecentErrorHashes, g.sameErrorThreshold):
		reason = "repeated_same_error"
	case noProgress && snap.MainOutputTokens >= g.outputTokenThreshold:
		reason = "high_output_without_progress"
	case noProgress && snap.Step >= g.minStepForContextRot &&
		snap.LastPromptTokens >= DeriveContextRotAuditTokens(snap.MaxContextWindow):
		reason = "high_context_without_progress"
	}
	if reason == "" {
		g.mu.Unlock()
		return GateAction{Type: ActionNoop}, nil
	}
	g.triggers++
	triggerNum := g.triggers
	g.mu.Unlock()

	prompt := buildAuditPrompt(snap, reason)
	return GateAction{
		Type:     ActionSpawnSubAgent,
		GateName: g.Name(),
		Priority: g.Priority(),
		SubAgentSpec: &SubAgentRequest{
			Mode: SubAgentAdvisory,
			Role: "independent_audit",
			SystemPrompt: "You are an independent read-only software engineering auditor with a fresh context window. " +
				"You have zero prior bias from the main agent's reasoning chain. Inspect the workspace directly with your read-only tools, " +
				"challenge hidden assumptions, identify overlooked root causes or failure modes, and return a concise, actionable diagnostic brief (max 300 words) with exact file paths, line numbers, and the single highest-value next experiment.",
			Prompt:             prompt,
			MaxSteps:           g.subAgentMaxSteps,
			MaxOutputTokens:    g.subAgentMaxOutput,
			EnableReadOnlyExec: g.enableReadOnlyExec,
		},
		Metadata: map[string]any{
			"trigger":              reason,
			"trigger_count":        triggerNum,
			"main_output_tokens":   snap.MainOutputTokens,
			"last_prompt_tokens":   snap.LastPromptTokens,
			"step":                 snap.Step,
			"enable_readonly_exec": g.enableReadOnlyExec,
		},
	}, nil
}

func hasRepeatedTailHash(hashes []string, n int) bool {
	if n <= 0 || len(hashes) < n {
		return false
	}
	target := hashes[len(hashes)-1]
	if target == "" {
		return false
	}
	for i := len(hashes) - n; i < len(hashes); i++ {
		if hashes[i] != target {
			return false
		}
	}
	return true
}

func buildAuditPrompt(snap *RunSnapshot, reason string) string {
	var b strings.Builder
	b.WriteString("Perform an independent read-only audit for the following task.\n\n")
	fmt.Fprintf(&b, "Trigger reason: %s (step=%d, main_output_tokens=%d, last_prompt_tokens=%d)\n",
		reason, snap.Step, snap.MainOutputTokens, snap.LastPromptTokens)
	if snap.OriginalInstruction != "" {
		instr := snap.OriginalInstruction
		if len(instr) > 4000 {
			instr = instr[:4000] + "\n... [truncated]"
		}
		fmt.Fprintf(&b, "\n## Original Task Instruction\n%s\n", instr)
	}
	if len(snap.EditedSourceFiles) > 0 {
		fmt.Fprintf(&b, "\n## Modified Source Files\n- %s\n", strings.Join(snap.EditedSourceFiles, "\n- "))
	} else {
		b.WriteString("\n## Modified Source Files\n(none yet)\n")
	}
	if len(snap.EditedTestFiles) > 0 {
		fmt.Fprintf(&b, "\n## Modified Test/Repro Files\n- %s\n", strings.Join(snap.EditedTestFiles, "\n- "))
	}
	var errSnippets []string
	for _, tf := range snap.StepTools {
		if tf.Status == "failed" || (tf.ExitCode != nil && *tf.ExitCode != 0) {
			snippet := strings.TrimSpace(tf.Stderr)
			if len(snippet) > 1000 {
				snippet = snippet[:1000] + "..."
			}
			errSnippets = append(errSnippets, fmt.Sprintf("- tool=%s status=%s code=%s stderr=%s", tf.ToolName, tf.Status, tf.ErrorCode, snippet))
		}
	}
	if len(errSnippets) > 0 {
		fmt.Fprintf(&b, "\n## Recent Failure Evidence\n%s\n", strings.Join(errSnippets, "\n"))
	}
	b.WriteString("\nInspect the relevant workspace files independently and recommend the most likely overlooked root cause and next minimal verification step.")
	return b.String()
}
