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
// either step count or cumulative output tokens reach SoftRatio (default 80%).
type BudgetWindDownGate struct {
	mu        sync.Mutex
	softRatio float64
	fired     bool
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
	if g.fired {
		g.mu.Unlock()
		return GateAction{Type: ActionNoop}, nil
	}

	stepHit := snap.MaxSteps > 0 && float64(snap.Step+1) >= float64(snap.MaxSteps)*g.softRatio
	outHit := snap.MaxRunOutputTokens > 0 && float64(snap.TotalOutputTokens) >= float64(snap.MaxRunOutputTokens)*g.softRatio
	if !stepHit && !outHit {
		g.mu.Unlock()
		return GateAction{Type: ActionNoop}, nil
	}
	g.fired = true
	g.mu.Unlock()

	reason := "steps"
	if outHit && stepHit {
		reason = "steps_and_output_tokens"
	} else if outHit {
		reason = "output_tokens"
	}
	reminder := fmt.Sprintf(
		"Budget notice: you have reached %.0f%% of your execution budget (step %d/%d, output tokens %d/%d). Stop open-ended exploration, converge on your highest-confidence fix, run verification now, and prepare a concise final response.",
		g.softRatio*100, snap.Step+1, snap.MaxSteps, snap.TotalOutputTokens, snap.MaxRunOutputTokens,
	)
	return GateAction{
		Type:         ActionInjectReminder,
		GateName:     g.Name(),
		Priority:     g.Priority(),
		ReminderText: reminder,
		Metadata: map[string]any{
			"reason":                reason,
			"step":                  snap.Step + 1,
			"max_steps":             snap.MaxSteps,
			"total_output_tokens":   snap.TotalOutputTokens,
			"max_run_output_tokens": snap.MaxRunOutputTokens,
		},
	}, nil
}
