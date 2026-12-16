package gates

import (
	"context"
	"fmt"
)

// ExplorationStallGate detects prolonged read-only streaks (measured per step)
// and nudges the agent to articulate hypotheses and run a minimal falsification experiment.
type ExplorationStallGate struct {
	threshold int
	cooldown  int
}

func NewExplorationStallGate(readOnlyStreak, cooldownSteps int) *ExplorationStallGate {
	if readOnlyStreak <= 0 {
		readOnlyStreak = 12
	}
	if cooldownSteps <= 0 {
		cooldownSteps = 8
	}
	return &ExplorationStallGate{
		threshold: readOnlyStreak,
		cooldown:  cooldownSteps,
	}
}

func (g *ExplorationStallGate) Name() string                  { return "exploration_stall" }
func (g *ExplorationStallGate) SubscribedEvents() []EventType { return []EventType{EventAfterStep} }
func (g *ExplorationStallGate) Priority() int                 { return 50 }
func (g *ExplorationStallGate) CooldownSteps() int            { return g.cooldown }

func (g *ExplorationStallGate) Evaluate(_ context.Context, _ EventType, snap *RunSnapshot, _ EnvProbe) (GateAction, error) {
	if snap == nil || snap.ReadOnlyStreak < g.threshold {
		return GateAction{Type: ActionNoop}, nil
	}
	reminder := fmt.Sprintf(
		"You have spent %d consecutive steps on read-only inspection without executing a hypothesis-testing experiment or making progress toward a fix. Before reading more files:\n"+
			"1. State the exact invariants your current hypothesis assumes.\n"+
			"2. List any components or paths you mentally excluded without running them.\n"+
			"3. Run a minimal, executable falsification experiment or reproduction script in your next step.",
		snap.ReadOnlyStreak,
	)
	return GateAction{
		Type:         ActionInjectReminder,
		GateName:     g.Name(),
		Priority:     g.Priority(),
		ReminderText: reminder,
		Metadata: map[string]any{
			"read_only_streak": snap.ReadOnlyStreak,
			"threshold":        g.threshold,
		},
	}, nil
}
