package gates

import (
	"context"
	"sort"
	"sync"
)

// Engine coordinates ordered Gate evaluation, two-level cooldowns for EventAfterStep,
// strict no-injection enforcement on EventBeforeModelCall, and independent circuit
// breaking on EventBeforeStop.
type Engine struct {
	mu                   sync.Mutex
	gates                []Gate
	globalCooldownSteps  int
	maxStopBlocks        int
	maxTotalStopBlocks   int
	lastGlobalActionStep int
	lastGateStep         map[string]int
}

// EngineOption configures an Engine.
type EngineOption struct {
	GlobalCooldownSteps int
	MaxStopBlocks       int
	MaxTotalStopBlocks  int
}

// NewEngine constructs a GateEngine sorted by Priority descending.
func NewEngine(gatesList []Gate, opts EngineOption) *Engine {
	sorted := make([]Gate, 0, len(gatesList))
	for _, g := range gatesList {
		if g != nil {
			sorted = append(sorted, g)
		}
	}
	sort.SliceStable(sorted, func(i, j int) bool {
		return sorted[i].Priority() > sorted[j].Priority()
	})
	maxBlocks := opts.MaxStopBlocks
	if maxBlocks <= 0 {
		maxBlocks = DefaultMaxStopBlocks
	}
	maxTotalBlocks := opts.MaxTotalStopBlocks
	if maxTotalBlocks <= 0 {
		maxTotalBlocks = DefaultMaxTotalStopBlocks
	}
	if maxTotalBlocks < maxBlocks {
		maxTotalBlocks = maxBlocks
	}
	return &Engine{
		gates:                sorted,
		globalCooldownSteps:  max(0, opts.GlobalCooldownSteps),
		maxStopBlocks:        maxBlocks,
		maxTotalStopBlocks:   maxTotalBlocks,
		lastGlobalActionStep: -1000,
		lastGateStep:         make(map[string]int),
	}
}

// HasGates reports whether at least one Gate is registered.
func (e *Engine) HasGates() bool {
	if e == nil {
		return false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.gates) > 0
}

// Evaluate runs all gates subscribed to event in descending Priority order and
// returns the single winning action (or ActionNoop).
func (e *Engine) Evaluate(ctx context.Context, event EventType, snap *RunSnapshot, probe EnvProbe) (GateAction, error) {
	if e == nil || snap == nil {
		return GateAction{Type: ActionNoop}, nil
	}

	e.mu.Lock()
	candidates := make([]Gate, 0, len(e.gates))
	inGlobalCooldown := event == EventAfterStep && e.globalCooldownSteps > 0 &&
		e.lastGlobalActionStep >= 0 && (snap.Step-e.lastGlobalActionStep) < e.globalCooldownSteps
	for _, g := range e.gates {
		if !subscribesTo(g, event) {
			continue
		}
		if event == EventAfterStep {
			// High-priority budget wind-down (>=90) bypasses global quiet window; normal steering respects it.
			if inGlobalCooldown && g.Priority() < 90 {
				continue
			}
			if cd := g.CooldownSteps(); cd > 0 {
				if last, ok := e.lastGateStep[g.Name()]; ok && (snap.Step-last) < cd {
					continue
				}
			}
		}
		candidates = append(candidates, g)
	}
	e.mu.Unlock()

	for _, g := range candidates {
		action, err := g.Evaluate(ctx, event, snap, probe)
		if err != nil {
			return GateAction{}, err
		}
		if action.Type == "" || action.Type == ActionNoop {
			continue
		}
		if action.GateName == "" {
			action.GateName = g.Name()
		}
		if action.Priority == 0 {
			action.Priority = g.Priority()
		}

		// Rule 1: EventBeforeModelCall strictly forbids message injection or sub-agents.
		if event == EventBeforeModelCall && action.Type != ActionTerminate {
			return GateAction{
				Type:     ActionNoop,
				GateName: action.GateName,
				Metadata: map[string]any{
					"downgraded_from": string(action.Type),
					"reason":          "before_model_call_forbids_injection",
				},
			}, nil
		}

		// Rule 2 & 3: Record cooldown stamps for EventAfterStep.
		if event == EventAfterStep {
			e.mu.Lock()
			e.lastGateStep[g.Name()] = snap.Step
			e.lastGlobalActionStep = snap.Step
			e.mu.Unlock()
			return action, nil
		}

		// Rule 4: EventBeforeStop circuit breaker for direct ActionBlockStop results.
		if event == EventBeforeStop && action.Type == ActionBlockStop {
			hash := ""
			if action.Metadata != nil {
				if h, ok := action.Metadata["verifier_hash"].(string); ok {
					hash = h
				}
			}
			if hash == "" && action.Evidence != "" {
				hash = NormalizeErrorHash(action.Evidence)
			}
			return e.ApplyStopBreaker(action, snap, hash), nil
		}

		return action, nil
	}
	return GateAction{Type: ActionNoop}, nil
}

// ApplyStopBreaker enforces per-gate MaxStopBlocks, global MaxTotalStopBlocks, and
// repeated-failure circuit breaking on EventBeforeStop. When tripped:
//   - FailOnStopLimit == true  -> escalates to ActionTerminate("verification_failed").
//   - FailOnStopLimit == false -> downgrades to ActionNoop (with stop_limit_released metadata).
func (e *Engine) ApplyStopBreaker(action GateAction, snap *RunSnapshot, verifierHash string) GateAction {
	if action.Type != ActionBlockStop || snap == nil {
		return action
	}
	maxBlocks := DefaultMaxStopBlocks
	maxTotalBlocks := DefaultMaxTotalStopBlocks
	if e != nil {
		if e.maxStopBlocks > 0 {
			maxBlocks = e.maxStopBlocks
		}
		if e.maxTotalStopBlocks > 0 {
			maxTotalBlocks = e.maxTotalStopBlocks
		}
	}

	gateBlocks := snap.StopBlockCount
	if snap.StopBlocksByGate != nil {
		gateBlocks = snap.StopBlocksByGate[action.GateName]
	}

	repeatedFailure := verifierHash != "" && len(snap.RecentVerifierHashes) > 0 &&
		snap.RecentVerifierHashes[len(snap.RecentVerifierHashes)-1] == verifierHash
	gateLimitReached := gateBlocks >= maxBlocks
	totalLimitReached := !action.FailOnStopLimit && snap.StopBlockCount >= maxTotalBlocks

	if !gateLimitReached && !totalLimitReached && !repeatedFailure {
		return action
	}

	meta := copyMeta(action.Metadata)
	meta["gate_stop_block_count"] = gateBlocks
	meta["stop_block_count"] = snap.StopBlockCount
	meta["max_stop_blocks"] = maxBlocks
	meta["max_total_stop_blocks"] = maxTotalBlocks
	meta["repeated_failure"] = repeatedFailure

	if action.FailOnStopLimit {
		ev := action.Evidence
		if ev == "" {
			ev = action.ReminderText
		}
		meta["escalated_from"] = string(ActionBlockStop)
		return GateAction{
			Type:            ActionTerminate,
			GateName:        action.GateName,
			Priority:        action.Priority,
			TerminationCode: "verification_failed",
			Evidence:        ev,
			Metadata:        meta,
		}
	}

	meta["stop_limit_released"] = true
	return GateAction{
		Type:     ActionNoop,
		GateName: action.GateName,
		Priority: action.Priority,
		Metadata: meta,
	}
}

func subscribesTo(g Gate, ev EventType) bool {
	for _, s := range g.SubscribedEvents() {
		if s == ev {
			return true
		}
	}
	return false
}

func copyMeta(in map[string]any) map[string]any {
	out := make(map[string]any, len(in)+6)
	for k, v := range in {
		out[k] = v
	}
	return out
}
