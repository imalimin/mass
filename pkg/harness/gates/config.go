package gates

import "github.com/imalimin/mass/pkg/harness/core"

const (
	DefaultMaxRunOutputTokens = int64(200_000)
	DefaultBudgetSoftRatio    = 0.80
	DefaultGlobalCooldown     = 2
	DefaultMaxStopBlocks      = 2
	DefaultMaxTotalStopBlocks = 4
	DefaultDiffReviewMinSteps = 4
)

// Config holds code-cohesive defaults and tuning knobs for built-in Event-driven Gates.
// Only runtime.gates.enabled is surfaced in mass.yaml; all other thresholds stay here.
type Config struct {
	Enabled             bool
	GlobalCooldownSteps int
	MaxTotalStopBlocks  int

	Budget struct {
		MaxRunOutputTokens int64
		MaxRunTotalTokens  int64
		SoftRatio          float64
	}

	ExplorationStall struct {
		ReadOnlyStreak int
		CooldownSteps  int
	}

	RedBeforeGreen struct {
		CooldownSteps int
		MaxStopBlocks int
	}

	FreshContextAudit struct {
		OutputTokenThreshold int64
		SameErrorThreshold   int
		MaxTriggers          int
		SubAgentMaxSteps     int
		SubAgentMaxOutput    int64
		EnableReadOnlyExec   bool
	}

	DiffReview struct {
		MinSteps           int
		MaxReviews         int
		SubAgentMaxSteps   int
		SubAgentMaxOutput  int64
		EnableReadOnlyExec bool
	}
}

// DefaultConfig returns the production-ready default Gate configuration (enabled by default).
func DefaultConfig() Config {
	var cfg Config
	cfg.Enabled = true
	cfg.GlobalCooldownSteps = DefaultGlobalCooldown
	cfg.MaxTotalStopBlocks = DefaultMaxTotalStopBlocks

	cfg.Budget.MaxRunOutputTokens = DefaultMaxRunOutputTokens
	cfg.Budget.SoftRatio = DefaultBudgetSoftRatio

	cfg.ExplorationStall.ReadOnlyStreak = 12
	cfg.ExplorationStall.CooldownSteps = 8

	cfg.RedBeforeGreen.CooldownSteps = 6
	cfg.RedBeforeGreen.MaxStopBlocks = DefaultMaxStopBlocks

	cfg.FreshContextAudit.OutputTokenThreshold = 40_000
	cfg.FreshContextAudit.SameErrorThreshold = 3
	cfg.FreshContextAudit.MaxTriggers = 2
	cfg.FreshContextAudit.SubAgentMaxSteps = 14
	cfg.FreshContextAudit.SubAgentMaxOutput = 20_000
	cfg.FreshContextAudit.EnableReadOnlyExec = false

	cfg.DiffReview.MinSteps = DefaultDiffReviewMinSteps
	cfg.DiffReview.MaxReviews = 1
	cfg.DiffReview.SubAgentMaxSteps = 14
	cfg.DiffReview.SubAgentMaxOutput = 20_000
	cfg.DiffReview.EnableReadOnlyExec = false
	return cfg
}

// HasEngineeringToolNames reports whether any engineering write/exec tool is present.
func HasEngineeringToolNames(tools []string) bool {
	for _, name := range tools {
		switch name {
		case core.WriteFileTool, core.EditFileTool, core.CommandTool:
			return true
		}
	}
	return false
}

// HasEngineeringToolSpecs reports whether any resolved tool spec is an engineering write/exec tool.
func HasEngineeringToolSpecs(specs []core.ToolSpec) bool {
	for _, s := range specs {
		switch s.Name {
		case core.WriteFileTool, core.EditFileTool, core.CommandTool:
			return true
		}
	}
	return false
}

// BuildBuiltinGates assembles the built-in Gate set for cfg.
// Engineering-oriented gates (FreshContextAudit, RedBeforeGreen, DiffReview, ExplorationStall)
// are activated ONLY when engineering == true (i.e. write_file, edit_file, or run_command enabled).
func BuildBuiltinGates(cfg Config, engineering bool) []Gate {
	if !cfg.Enabled {
		return nil
	}
	out := []Gate{
		NewBudgetHardStopGate(),
		NewBudgetWindDownGate(cfg.Budget.SoftRatio),
	}
	if engineering {
		out = append(out,
			NewFreshContextAuditGate(cfg),
			NewRedBeforeGreenGate(cfg.RedBeforeGreen.CooldownSteps),
			NewDiffReviewGate(cfg),
			NewExplorationStallGate(cfg.ExplorationStall.ReadOnlyStreak, cfg.ExplorationStall.CooldownSteps),
		)
	}
	return out
}
