// Package gates provides generic Event-driven Gates for runtime steering,
// independent fresh-context auditing, budget enforcement, and pre-stop verification.
// This package depends exclusively on pkg/harness/core to guarantee a strict
// acyclic dependency graph inside pkg/harness.
package gates

import (
	"context"
	"encoding/json"
	"strings"
)

// EventType enumerates the 3 conflict-free lifecycle hook points in loop.Executor.
type EventType string

const (
	// EventBeforeModelCall fires before Planner.Prepare.
	// Invariant: ONLY ActionNoop or ActionTerminate (hard budget stop) is allowed;
	// message injection is forbidden to preserve prefix KV Cache.
	EventBeforeModelCall EventType = "before_model_call"

	// EventAfterStep fires once after all tool calls in a step finish (including parallel batches).
	// Reminders attach to the step's last tool message via ToolSuffix.
	EventAfterStep EventType = "after_step"

	// EventBeforeStop fires when the model returns a text-only response with FinishReason=="stop".
	// Block reminders are appended as a standalone user message immediately after assistant.
	EventBeforeStop EventType = "before_stop"
)

// EnvProbe exposes read-only environment inspection for deterministic Verifier gates.
type EnvProbe interface {
	ReadFile(ctx context.Context, path string) (string, error)
	// ExecReadOnly validates cmd via ValidateReadOnlyCommand before executing it.
	ExecReadOnly(ctx context.Context, cmd string) (stdout, stderr string, exitCode int, err error)
}

// ToolExecFact is the strongly-typed execution summary of one tool invocation in a step.
type ToolExecFact struct {
	CallID     string
	ToolName   string
	Args       map[string]any
	Status     string // "completed" | "failed"
	ErrorCode  string
	ExitCode   *int   // nil for non-command tools or commands that did not exit normally
	Stderr     string // includes preview or error_detail when available
	TargetPath string // target path for read_file / write_file / edit_file
}

// RunSnapshot is a point-in-time deterministic snapshot of factual execution state.
type RunSnapshot struct {
	Step                int
	MaxSteps            int
	MaxContextWindow    int64
	OriginalInstruction string

	// Token accounting (MainOutputTokens excludes Gate Sub-agent spend to prevent self-triggering).
	LastPromptTokens   int64
	TotalInputTokens   int64
	MainOutputTokens   int64
	TotalOutputTokens  int64 // global output tokens including all sub-agents
	MaxRunOutputTokens int64 // cumulative run output token hard cap (0 = disabled)

	// Per-step tool execution summary (populated for EventAfterStep).
	LastCallID        string
	StepTools         []ToolExecFact
	StepHadError      bool
	StepHadSourceEdit bool
	StepHadTestPass   bool
	StepHadTestFail   bool
	LastStderrHash    string

	// Deterministic factual state maintained by FactTracker.
	ReadOnlyStreak     int
	EditedSourceFiles  []string
	EditedTestFiles    []string
	HasFailingRepro    bool
	LastSourceEditStep int
	LastTestStep       int
	LastTestExitCode   *int
	RecentErrorHashes  []string

	// Independent BeforeStop circuit-breaker state.
	StopBlockCount       int
	RecentVerifierHashes []string
	LastVerifierEvidence string
}

// ActionType enumerates the actions a Gate may request.
type ActionType string

const (
	ActionNoop           ActionType = "noop"
	ActionInjectReminder ActionType = "inject_reminder"
	ActionBlockStop      ActionType = "block_stop"
	ActionSpawnSubAgent  ActionType = "spawn_sub_agent"
	ActionTerminate      ActionType = "terminate"
)

// SubAgentMode distinguishes mid-run advisory audits from pre-stop verdict judges.
type SubAgentMode string

const (
	SubAgentAdvisory SubAgentMode = "advisory"
	SubAgentVerdict  SubAgentMode = "verdict"
)

// SubAgentRequest describes an isolated-context sub-agent execution requested by a Gate.
type SubAgentRequest struct {
	Mode               SubAgentMode
	Role               string
	SystemPrompt       string
	Prompt             string
	MaxSteps           int
	MaxOutputTokens    int64
	EnableReadOnlyExec bool
}

// SubAgentResult is the normalized result returned by a Gate Sub-agent spawner.
type SubAgentResult struct {
	SubagentID string
	Status     string // "succeeded" | "failed" | "cancelled"
	FinalText  string
	ErrorCode  string
	StepsUsed  int
	FatalErr   error
}

// GateAction is the outcome produced by Gate.Evaluate or Engine.Evaluate.
type GateAction struct {
	Type            ActionType
	GateName        string
	Priority        int
	ReminderText    string
	SubAgentSpec    *SubAgentRequest
	FailOnStopLimit bool
	TerminationCode string
	Evidence        string
	Metadata        map[string]any
}

// Gate is the single extension interface for built-in and custom Event-driven Gates.
type Gate interface {
	Name() string
	SubscribedEvents() []EventType
	Priority() int
	CooldownSteps() int
	Evaluate(ctx context.Context, event EventType, snap *RunSnapshot, probe EnvProbe) (GateAction, error)
}

// VerdictResult represents a parsed JSON verdict from a Verifier Sub-agent.
type VerdictResult struct {
	Verdict  string `json:"verdict"`  // "PASS" | "FAIL" | "BLOCKED"
	Evidence string `json:"evidence"` // concise factual justification
	Summary  string `json:"summary,omitempty"`
}

// ParseSubAgentVerdict extracts a structured {verdict, evidence} JSON object from
// a verifier sub-agent's final response (handling optional markdown code fences).
func ParseSubAgentVerdict(text string) VerdictResult {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return VerdictResult{Verdict: "BLOCKED", Evidence: "verifier returned empty output"}
	}
	// Try direct JSON first, then fenced JSON block, then last {...} object.
	candidates := []string{trimmed}
	if start := strings.Index(trimmed, "{"); start >= 0 {
		if end := strings.LastIndex(trimmed, "}"); end > start {
			candidates = append(candidates, trimmed[start:end+1])
		}
	}
	for _, raw := range candidates {
		var parsed VerdictResult
		if err := json.Unmarshal([]byte(raw), &parsed); err == nil && strings.TrimSpace(parsed.Verdict) != "" {
			v := strings.ToUpper(strings.TrimSpace(parsed.Verdict))
			if v == "PASS" || v == "FAIL" || v == "BLOCKED" {
				parsed.Verdict = v
				if parsed.Evidence == "" {
					parsed.Evidence = parsed.Summary
				}
				return parsed
			}
		}
	}
	upper := strings.ToUpper(trimmed)
	switch {
	case strings.Contains(upper, `"VERDICT": "PASS"`) || strings.Contains(upper, `"VERDICT":"PASS"`):
		return VerdictResult{Verdict: "PASS", Evidence: trimmed}
	case strings.Contains(upper, `"VERDICT": "FAIL"`) || strings.Contains(upper, `"VERDICT":"FAIL"`):
		return VerdictResult{Verdict: "FAIL", Evidence: trimmed}
	default:
		return VerdictResult{Verdict: "BLOCKED", Evidence: "unparseable verifier response: " + trimmed}
	}
}
