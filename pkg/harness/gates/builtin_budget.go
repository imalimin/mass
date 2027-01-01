package gates

import (
	"context"
	"fmt"
	"sync"
)

// BudgetHardStopGate enforces hard step and cumulative output token caps
// before Planner.Prepare on EventBeforeModelCall (never injects messages).
type BudgetHardStopGate struct{}

func NewBudgetHardStopGate() *BudgetHardStopGate { return &BudgetHardStopGate{} }

func (g *BudgetHardStopGate) Name() string                  { return "budget_hard_stop" }
func (g *BudgetHardStopGate) SubscribedEvents() []EventType { return []EventType{EventBeforeModelCall} }
func (g *BudgetHardStopGate) Priority() int                 { return 100 }
func (g *BudgetHardStopGate) CooldownSteps() int            { return 0 }

func (g *BudgetHardStopGate) Evaluate(_ context.Context, _ EventType, snap *RunSnapshot, _ EnvProbe) (GateAction, error) {
	if snap == nil {
		return GateAction{Type: ActionNoop}, nil
	}
	if snap.MaxRunTotalTokens > 0 && snap.TotalTokens() >= snap.MaxRunTotalTokens {
		ev := fmt.Sprintf("Cumulative total tokens (%d) reached MaxRunTotalTokens hard limit (%d).",
			snap.TotalTokens(), snap.MaxRunTotalTokens)
		return GateAction{
			Type:            ActionTerminate,
			GateName:        g.Name(),
			Priority:        g.Priority(),
			TerminationCode: "budget_exceeded",
			Evidence:        ev,
			Metadata: map[string]any{
				"reason":               "max_run_total_tokens",
				"total_tokens":         snap.TotalTokens(),
				"total_input_tokens":   snap.TotalInputTokens,
				"total_output_tokens":  snap.TotalOutputTokens,
				"max_run_total_tokens": snap.MaxRunTotalTokens,
			},
		}, nil
	}
	if snap.MaxRunOutputTokens > 0 && snap.TotalOutputTokens >= snap.MaxRunOutputTokens {
		ev := fmt.Sprintf("Cumulative output tokens (%d) reached MaxRunOutputTokens hard limit (%d).",
			snap.TotalOutputTokens, snap.MaxRunOutputTokens)
		return GateAction{
			Type:            ActionTerminate,
			GateName:        g.Name(),
			Priority:        g.Priority(),
			TerminationCode: "budget_exceeded",
			Evidence:        ev,
			Metadata: map[string]any{
				"reason":                "max_run_output_tokens",
				"total_output_tokens":   snap.TotalOutputTokens,
				"max_run_output_tokens": snap.MaxRunOutputTokens,
			},
		}, nil
	}
	if snap.MaxSteps > 0 && snap.Step >= snap.MaxSteps {
		ev := fmt.Sprintf("Completed steps (%d) reached MaxSteps hard limit (%d).", snap.Step, snap.MaxSteps)
		return GateAction{
			Type:            ActionTerminate,
			GateName:        g.Name(),
			Priority:        g.Priority(),
			TerminationCode: "budget_exceeded",
			Evidence:        ev,
			Metadata: map[string]any{
				"reason":    "max_steps",
				"step":      snap.Step,
				"max_steps": snap.MaxSteps,
			},
		}, nil
	}
	return GateAction{Type: ActionNoop}, nil
}

// BudgetWindDownGate injects a one-shot convergence reminder via ToolSuffix when
// step/token execution budgets reach SoftRatio (default 80%), and a separate
// one-shot context compaction reminder when live prompt tokens reach the
// agent-configured context threshold (ContextCompactThreshold, falling back to
// SoftRatio * MaxContextWindow) while compact_context is enabled.
type BudgetWindDownGate struct {
	mu            sync.Mutex
	softRatio     float64
	fired         bool
	contextWarned bool
}

func NewBudgetWindDownGate(softRatio float64) *BudgetWindDownGate {
	if softRatio <= 0 || softRatio >= 1 {
		softRatio = DefaultBudgetSoftRatio
	}
	return &BudgetWindDownGate{softRatio: softRatio}
}

func (g *BudgetWindDownGate) Name() string                  { return "budget_wind_down" }
func (g *BudgetWindDownGate) SubscribedEvents() []EventType { return []EventType{EventAfterStep} }
func (g *BudgetWindDownGate) Priority() int                 { return 95 }
func (g *BudgetWindDownGate) CooldownSteps() int            { return 0 }

func (g *BudgetWindDownGate) Evaluate(_ context.Context, _ EventType, snap *RunSnapshot, _ EnvProbe) (GateAction, error) {
	if snap == nil {
		return GateAction{Type: ActionNoop}, nil
	}
	g.mu.Lock()
	stepHit := snap.MaxSteps > 0 && float64(snap.Step) >= float64(snap.MaxSteps)*g.softRatio
	outHit := snap.MaxRunOutputTokens > 0 && float64(snap.TotalOutputTokens) >= float64(snap.MaxRunOutputTokens)*g.softRatio
	totalHit := snap.MaxRunTotalTokens > 0 && float64(snap.TotalTokens()) >= float64(snap.MaxRunTotalTokens)*g.softRatio
	execBudgetHit := !g.fired && (stepHit || outHit || totalHit)
	if execBudgetHit {
		g.fired = true
	}

	contextThreshold := snap.ContextCompactThreshold
	if contextThreshold <= 0 && snap.MaxContextWindow > 0 {
		contextThreshold = int64(float64(snap.MaxContextWindow) * g.softRatio)
	}
	ctxWatermarkHit := !execBudgetHit && !g.contextWarned && snap.CanCompactContext &&
		contextThreshold > 0 && snap.LastPromptTokens >= contextThreshold
	if ctxWatermarkHit {
		g.contextWarned = true
	}
	g.mu.Unlock()

	if ctxWatermarkHit {
		pct := 0.0
		if snap.MaxContextWindow > 0 {
			pct = (float64(snap.LastPromptTokens) / float64(snap.MaxContextWindow)) * 100
		}
		reminder := fmt.Sprintf(
			"Context notice: current prompt size reached %d/%d input tokens (%.0f%%). To prevent context rot and keep remaining steps fast and accurate, call compact_context alone in its own step (e.g. scope=\"up_to_recent_steps\", keep_recent_steps=3) at your next phase boundary to summarize completed work and drop bulky historical tool outputs.",
			snap.LastPromptTokens, snap.MaxContextWindow, pct,
		)
		return GateAction{
			Type:         ActionInjectReminder,
			GateName:     g.Name(),
			Priority:     g.Priority(),
			ReminderText: reminder,
			Metadata: map[string]any{
				"reason":                    "context_watermark",
				"step":                      snap.Step,
				"last_prompt_tokens":        snap.LastPromptTokens,
				"context_compact_threshold": contextThreshold,
				"max_context_window":        snap.MaxContextWindow,
			},
		}, nil
	}

	if !execBudgetHit {
		return GateAction{Type: ActionNoop}, nil
	}

	var reasons []string
	if stepHit {
		reasons = append(reasons, "steps")
	}
	if outHit {
		reasons = append(reasons, "output_tokens")
	}
	if totalHit {
		reasons = append(reasons, "total_tokens")
	}
	reason := ""
	for i, r := range reasons {
		if i > 0 {
			reason += "_and_"
		}
		reason += r
	}
	totalDetail := ""
	if snap.MaxRunTotalTokens > 0 {
		totalDetail = fmt.Sprintf(", total tokens %d/%d", snap.TotalTokens(), snap.MaxRunTotalTokens)
	}
	reminder := fmt.Sprintf(
		"Budget notice: you have reached %.0f%% of your execution budget (step %d/%d, output tokens %d/%d%s). Stop open-ended exploration, converge on your highest-confidence fix, run verification now, and prepare a concise final response.",
		g.softRatio*100, snap.Step, snap.MaxSteps, snap.TotalOutputTokens, snap.MaxRunOutputTokens, totalDetail,
	)
	return GateAction{
		Type:         ActionInjectReminder,
		GateName:     g.Name(),
		Priority:     g.Priority(),
		ReminderText: reminder,
		Metadata: map[string]any{
			"reason":                reason,
			"step":                  snap.Step,
			"max_steps":             snap.MaxSteps,
			"total_tokens":          snap.TotalTokens(),
			"max_run_total_tokens":  snap.MaxRunTotalTokens,
			"total_output_tokens":   snap.TotalOutputTokens,
			"max_run_output_tokens": snap.MaxRunOutputTokens,
		},
	}, nil
}
