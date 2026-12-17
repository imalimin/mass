package gates

import (
	"context"
	"fmt"
	"strings"
	"sync"
)

const maxEmbeddedDiffBytes = 16 << 10

// DiffReviewGate performs an isolated read-only code review on EventBeforeStop
// using kernel tool-level ChangeLog records (git-free). It runs after local
// verification (Priority=55 < RedBeforeGreenGate=60) and only when source edits
// occurred and the lightweight step threshold is reached.
type DiffReviewGate struct {
	mu                 sync.Mutex
	minSteps           int
	maxReviews         int
	maxTotalStopBlocks int
	subAgentMaxSteps   int
	subAgentMaxOutput  int64
	enableReadOnlyExec bool
	reviews            int
}

func NewDiffReviewGate(cfg Config) *DiffReviewGate {
	c := cfg.DiffReview
	if c.MaxReviews <= 0 {
		c.MaxReviews = 1
	}
	if c.SubAgentMaxSteps <= 0 {
		c.SubAgentMaxSteps = 14
	}
	if c.SubAgentMaxOutput <= 0 {
		c.SubAgentMaxOutput = 20_000
	}
	maxTotal := cfg.MaxTotalStopBlocks
	if maxTotal <= 0 {
		maxTotal = DefaultMaxTotalStopBlocks
	}
	return &DiffReviewGate{
		minSteps:           c.MinSteps,
		maxReviews:         c.MaxReviews,
		maxTotalStopBlocks: maxTotal,
		subAgentMaxSteps:   c.SubAgentMaxSteps,
		subAgentMaxOutput:  c.SubAgentMaxOutput,
		enableReadOnlyExec: c.EnableReadOnlyExec,
	}
}

func (g *DiffReviewGate) Name() string                  { return "diff_review" }
func (g *DiffReviewGate) SubscribedEvents() []EventType { return []EventType{EventBeforeStop} }
func (g *DiffReviewGate) Priority() int                 { return 55 }
func (g *DiffReviewGate) CooldownSteps() int            { return 0 }

func (g *DiffReviewGate) Evaluate(_ context.Context, _ EventType, snap *RunSnapshot, _ EnvProbe) (GateAction, error) {
	if snap == nil || !snap.HasSourceEdits() {
		return GateAction{Type: ActionNoop}, nil
	}
	if g.minSteps > 0 && snap.Step < g.minSteps {
		return GateAction{Type: ActionNoop}, nil
	}
	// Pre-check global stop-block cap before spawning a sub-agent whose FAIL would be discarded.
	if g.maxTotalStopBlocks > 0 && snap.StopBlockCount >= g.maxTotalStopBlocks {
		return GateAction{Type: ActionNoop}, nil
	}

	g.mu.Lock()
	if g.reviews >= g.maxReviews {
		g.mu.Unlock()
		return GateAction{Type: ActionNoop}, nil
	}
	g.reviews++
	reviewNum := g.reviews
	g.mu.Unlock()

	prompt := buildDiffReviewPrompt(snap)
	return GateAction{
		Type:            ActionSpawnSubAgent,
		GateName:        g.Name(),
		Priority:        g.Priority(),
		FailOnStopLimit: false,
		SubAgentSpec: &SubAgentRequest{
			Mode: SubAgentVerdict,
			Role: "independent_diff_reviewer",
			SystemPrompt: "You are an independent, read-only code reviewer operating in a fresh context window. " +
				"Review the recorded source changes directly against the original task instruction. Focus strictly on: " +
				"(1) whether the changes directly address the root cause of the requirement rather than a workaround or unintended refactor; " +
				"(2) unhandled boundary conditions in modified code and surrounding callers (null/empty values, -1/out-of-bounds indices, state mismatches, truncation, error handling); " +
				"(3) whether verification genuinely exercised the core behavior. " +
				"For newly created, overwritten, truncated, or shell-modified files, actively use read_file and grep to inspect the full implementation before deciding. " +
				`Respond strictly with a single JSON object: {"verdict": "PASS" | "FAIL", "evidence": "<concise factual justification with file paths and line numbers>"}.`,
			Prompt:             prompt,
			MaxSteps:           g.subAgentMaxSteps,
			MaxOutputTokens:    g.subAgentMaxOutput,
			EnableReadOnlyExec: g.enableReadOnlyExec,
		},
		Metadata: map[string]any{
			"review_count":        reviewNum,
			"step":                snap.Step,
			"edited_source_count": len(snap.EditedSourceFiles),
			"change_log_count":    len(snap.ChangeLog),
		},
	}, nil
}

func buildDiffReviewPrompt(snap *RunSnapshot) string {
	var b strings.Builder
	b.WriteString("Perform an independent read-only review of the workspace source changes before the run finishes.\n")
	if snap.OriginalInstruction != "" {
		instr := snap.OriginalInstruction
		if len(instr) > 4000 {
			instr = instr[:4000] + "\n... [truncated]"
		}
		fmt.Fprintf(&b, "\n## Original Task Instruction\n%s\n", instr)
	}
	if len(snap.EditedSourceFiles) > 0 {
		fmt.Fprintf(&b, "\n## Modified Source Files\n- %s\n", strings.Join(snap.EditedSourceFiles, "\n- "))
	}
	if len(snap.ReadFiles) > 0 {
		fmt.Fprintf(&b, "\n## Files Inspected by Main Agent\n- %s\n", strings.Join(snap.ReadFiles, "\n- "))
	}
	if formatted := formatChangeLog(snap.ChangeLog, maxEmbeddedDiffBytes); formatted != "" {
		fmt.Fprintf(&b, "\n## Recorded Source Changes\n%s\n", formatted)
	}
	if snap.LastVerifyStep > 0 && snap.LastVerifyExitCode != nil {
		fmt.Fprintf(&b, "\n## Latest Verification Status\nstep=%d exit_code=%d\n", snap.LastVerifyStep, *snap.LastVerifyExitCode)
	}
	b.WriteString("\nUse read_file/grep to inspect modified or newly created files as needed, then output strictly {\"verdict\":\"PASS\"|\"FAIL\",\"evidence\":\"...\"}.")
	return b.String()
}

func formatChangeLog(records []ChangeRecord, budget int) string {
	if len(records) == 0 || budget <= 0 {
		return ""
	}
	formatted := make([]string, len(records))
	for i, r := range records {
		if r.Path != "" {
			formatted[i] = fmt.Sprintf("### Step %d [%s] %s\n%s", r.Step, r.Tool, r.Path, r.Summary)
		} else {
			formatted[i] = fmt.Sprintf("### Step %d [%s]\n%s", r.Step, r.Tool, r.Summary)
		}
	}

	// Keep the most recent records within budget.
	used := 0
	start := len(formatted)
	for i := len(formatted) - 1; i >= 0; i-- {
		cost := len(formatted[i]) + 2
		if start < len(formatted) && used+cost > budget {
			break
		}
		used += cost
		start = i
	}

	var b strings.Builder
	if start > 0 {
		b.WriteString("... [earlier changes omitted]\n\n")
	}
	for i := start; i < len(formatted); i++ {
		if i > start {
			b.WriteString("\n\n")
		}
		b.WriteString(formatted[i])
	}
	out := b.String()
	if len(out) > budget {
		return truncateSummary(out, budget)
	}
	return out
}
