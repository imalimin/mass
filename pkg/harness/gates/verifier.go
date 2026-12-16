package gates

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
)

// DeclarativeRuleKind enumerates built-in deterministic verification rule kinds.
type DeclarativeRuleKind string

const (
	RuleFileExists        DeclarativeRuleKind = "file_exists"
	RuleFileContains      DeclarativeRuleKind = "file_contains"
	RuleFileNotContains   DeclarativeRuleKind = "file_not_contains"
	RuleReadOnlyCommand   DeclarativeRuleKind = "read_only_command"
	RuleForbiddenPathEdit DeclarativeRuleKind = "forbidden_path_edit"
	RuleCustom            DeclarativeRuleKind = "custom"
)

// DeclarativeRule defines one deterministic pre-stop assertion executed via EnvProbe.
type DeclarativeRule struct {
	Name                 string
	Kind                 DeclarativeRuleKind
	Path                 string
	Contains             string
	Command              string
	ExpectExitCode       int
	ExpectStdoutContains string
	ForbiddenPrefixes    []string
	Check                func(ctx context.Context, snap *RunSnapshot, probe EnvProbe) (passed bool, evidence string, err error)
}

// DeclarativeVerifierGate runs deterministic pre-stop acceptance rules via EnvProbe.
// Uses Priority=90 and FailOnStopLimit=true so repeated or exhausted failures
// cleanly escalate to honest degradation ActionTerminate("verification_failed").
type DeclarativeVerifierGate struct {
	name  string
	rules []DeclarativeRule
}

// NewDeclarativeVerifierGate creates a deterministic pre-stop Verifier gate.
func NewDeclarativeVerifierGate(name string, rules ...DeclarativeRule) *DeclarativeVerifierGate {
	if name == "" {
		name = "declarative_verifier"
	}
	return &DeclarativeVerifierGate{
		name:  name,
		rules: append([]DeclarativeRule(nil), rules...),
	}
}

func (g *DeclarativeVerifierGate) Name() string                  { return g.name }
func (g *DeclarativeVerifierGate) SubscribedEvents() []EventType { return []EventType{EventBeforeStop} }
func (g *DeclarativeVerifierGate) Priority() int                 { return 90 }
func (g *DeclarativeVerifierGate) CooldownSteps() int            { return 0 }

func (g *DeclarativeVerifierGate) Evaluate(ctx context.Context, _ EventType, snap *RunSnapshot, probe EnvProbe) (GateAction, error) {
	if len(g.rules) == 0 {
		return GateAction{Type: ActionNoop}, nil
	}
	var failures []string
	var failedRules []string

	for i, rule := range g.rules {
		label := rule.Name
		if label == "" {
			label = fmt.Sprintf("rule_%d(%s)", i+1, rule.Kind)
		}
		ok, detail, err := evalDeclarativeRule(ctx, rule, snap, probe)
		if err != nil {
			failures = append(failures, fmt.Sprintf("%s: error: %v", label, err))
			failedRules = append(failedRules, label)
			continue
		}
		if !ok {
			if detail == "" {
				detail = "assertion failed"
			}
			failures = append(failures, fmt.Sprintf("%s: %s", label, detail))
			failedRules = append(failedRules, label)
		}
	}

	if len(failures) == 0 {
		return GateAction{Type: ActionNoop}, nil
	}

	evidence := strings.Join(failures, "; ")
	vHash := NormalizeErrorHash(evidence)
	reminder := fmt.Sprintf(
		"Deterministic verification failed (%d/%d rules):\n- %s\nFix all failed checks and verify before finishing.",
		len(failures), len(g.rules), strings.Join(failures, "\n- "),
	)
	return GateAction{
		Type:            ActionBlockStop,
		GateName:        g.name,
		Priority:        g.Priority(),
		FailOnStopLimit: true,
		ReminderText:    reminder,
		Evidence:        evidence,
		Metadata: map[string]any{
			"failed_rules":  failedRules,
			"verifier_hash": vHash,
		},
	}, nil
}

func evalDeclarativeRule(ctx context.Context, rule DeclarativeRule, snap *RunSnapshot, probe EnvProbe) (bool, string, error) {
	switch rule.Kind {
	case RuleFileExists:
		if probe == nil {
			return false, "env probe unavailable", nil
		}
		if _, err := probe.ReadFile(ctx, rule.Path); err != nil {
			return false, fmt.Sprintf("required file %q unreadable or missing (%v)", rule.Path, err), nil
		}
		return true, "", nil

	case RuleFileContains:
		if probe == nil {
			return false, "env probe unavailable", nil
		}
		content, err := probe.ReadFile(ctx, rule.Path)
		if err != nil {
			return false, fmt.Sprintf("cannot read %q (%v)", rule.Path, err), nil
		}
		if !strings.Contains(content, rule.Contains) {
			return false, fmt.Sprintf("file %q does not contain expected text %q", rule.Path, rule.Contains), nil
		}
		return true, "", nil

	case RuleFileNotContains:
		if probe == nil {
			return false, "env probe unavailable", nil
		}
		content, err := probe.ReadFile(ctx, rule.Path)
		if err != nil {
			return false, fmt.Sprintf("cannot read %q (%v)", rule.Path, err), nil
		}
		if strings.Contains(content, rule.Contains) {
			return false, fmt.Sprintf("file %q contains forbidden text %q", rule.Path, rule.Contains), nil
		}
		return true, "", nil

	case RuleReadOnlyCommand:
		if probe == nil {
			return false, "env probe unavailable", nil
		}
		stdout, stderr, exitCode, err := probe.ExecReadOnly(ctx, rule.Command)
		if err != nil {
			return false, fmt.Sprintf("read-only command %q failed to run: %v", rule.Command, err), nil
		}
		if exitCode != rule.ExpectExitCode {
			msg := fmt.Sprintf("command %q exited %d (expected %d)", rule.Command, exitCode, rule.ExpectExitCode)
			if strings.TrimSpace(stderr) != "" {
				msg += ": " + strings.TrimSpace(stderr)
			}
			return false, msg, nil
		}
		if rule.ExpectStdoutContains != "" && !strings.Contains(stdout, rule.ExpectStdoutContains) {
			return false, fmt.Sprintf("command %q stdout missing %q", rule.Command, rule.ExpectStdoutContains), nil
		}
		return true, "", nil

	case RuleForbiddenPathEdit:
		if snap == nil {
			return true, "", nil
		}
		allEdited := append(append([]string(nil), snap.EditedSourceFiles...), snap.EditedTestFiles...)
		var violations []string
		for _, edited := range allEdited {
			norm := strings.TrimPrefix(filepath.ToSlash(edited), "./")
			for _, prefix := range rule.ForbiddenPrefixes {
				p := strings.TrimPrefix(filepath.ToSlash(prefix), "./")
				if p != "" && (norm == p || strings.HasPrefix(norm, strings.TrimSuffix(p, "/")+"/")) {
					violations = append(violations, norm)
					break
				}
			}
		}
		if len(violations) > 0 {
			return false, fmt.Sprintf("forbidden paths were modified: %s", strings.Join(violations, ", ")), nil
		}
		return true, "", nil

	case RuleCustom:
		if rule.Check == nil {
			return true, "", nil
		}
		return rule.Check(ctx, snap, probe)

	default:
		return false, fmt.Sprintf("unknown declarative rule kind %q", rule.Kind), nil
	}
}

// VerifierSubAgentConfig configures an isolated pre-stop judge sub-agent gate.
type VerifierSubAgentConfig struct {
	Name               string
	SystemPrompt       string
	Criteria           string
	MaxSteps           int
	MaxOutputTokens    int64
	EnableReadOnlyExec bool
}

// VerifierSubAgentGate spawns an isolated read-only judge sub-agent on EventBeforeStop
// after deterministic verifiers pass (Priority=85, FailOnStopLimit=true).
type VerifierSubAgentGate struct {
	cfg VerifierSubAgentConfig
}

// NewVerifierSubAgentGate creates a reusable isolated-context pre-stop judge gate.
func NewVerifierSubAgentGate(cfg VerifierSubAgentConfig) *VerifierSubAgentGate {
	if cfg.Name == "" {
		cfg.Name = "verifier_subagent"
	}
	if cfg.SystemPrompt == "" {
		cfg.SystemPrompt = "You are an independent, strict, read-only task verifier operating in a fresh context window. " +
			"Inspect the deliverables and workspace directly using only your read-only tools. Do NOT trust claims without evidence. " +
			`Respond ONLY with a single JSON object: {"verdict": "PASS" | "FAIL" | "BLOCKED", "evidence": "<concise factual justification>"}.`
	}
	if cfg.MaxSteps <= 0 {
		cfg.MaxSteps = 8
	}
	if cfg.MaxOutputTokens <= 0 {
		cfg.MaxOutputTokens = 15_000
	}
	return &VerifierSubAgentGate{cfg: cfg}
}

func (g *VerifierSubAgentGate) Name() string                  { return g.cfg.Name }
func (g *VerifierSubAgentGate) SubscribedEvents() []EventType { return []EventType{EventBeforeStop} }
func (g *VerifierSubAgentGate) Priority() int                 { return 85 }
func (g *VerifierSubAgentGate) CooldownSteps() int            { return 0 }

func (g *VerifierSubAgentGate) Evaluate(_ context.Context, _ EventType, snap *RunSnapshot, _ EnvProbe) (GateAction, error) {
	var b strings.Builder
	b.WriteString("Independently verify whether the workspace deliverables satisfy the task requirements.\n")
	if snap != nil && snap.OriginalInstruction != "" {
		instr := snap.OriginalInstruction
		if len(instr) > 4000 {
			instr = instr[:4000] + "\n... [truncated]"
		}
		fmt.Fprintf(&b, "\n## Task Instruction\n%s\n", instr)
	}
	if strings.TrimSpace(g.cfg.Criteria) != "" {
		fmt.Fprintf(&b, "\n## Acceptance Criteria\n%s\n", strings.TrimSpace(g.cfg.Criteria))
	}
	if snap != nil {
		if len(snap.EditedSourceFiles) > 0 {
			fmt.Fprintf(&b, "\n## Modified Source Files\n- %s\n", strings.Join(snap.EditedSourceFiles, "\n- "))
		}
		if len(snap.EditedTestFiles) > 0 {
			fmt.Fprintf(&b, "\n## Modified Test Files\n- %s\n", strings.Join(snap.EditedTestFiles, "\n- "))
		}
		if snap.LastTestStep > 0 && snap.LastTestExitCode != nil {
			fmt.Fprintf(&b, "\n## Latest Test Observation\nstep=%d exit_code=%d\n", snap.LastTestStep, *snap.LastTestExitCode)
		}
	}
	b.WriteString("\nInspect the files directly and output strictly {\"verdict\":\"PASS\"|\"FAIL\"|\"BLOCKED\",\"evidence\":\"...\"}.")

	return GateAction{
		Type:            ActionSpawnSubAgent,
		GateName:        g.cfg.Name,
		Priority:        g.Priority(),
		FailOnStopLimit: true,
		SubAgentSpec: &SubAgentRequest{
			Mode:               SubAgentVerdict,
			Role:               "task_verifier",
			SystemPrompt:       g.cfg.SystemPrompt,
			Prompt:             b.String(),
			MaxSteps:           g.cfg.MaxSteps,
			MaxOutputTokens:    g.cfg.MaxOutputTokens,
			EnableReadOnlyExec: g.cfg.EnableReadOnlyExec,
		},
	}, nil
}
