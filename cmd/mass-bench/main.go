// Command mass-bench is a static, zero-DB headless Agent CLI designed for
// Harbor / Terminal-Bench 4.1 evaluation and local pure-harness smoke testing.
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/google/uuid"
	"github.com/imalimin/mass/internal/hosts/cli"
	"github.com/imalimin/mass/pkg/harness"
	"github.com/imalimin/mass/pkg/harness/gates"
	"github.com/imalimin/mass/pkg/harness/memstore"
)

var version = "dev"

const defaultBenchSystemPrompt = "You are an autonomous software engineering agent running in a Linux container. " +
	"Treat all workspace code as potentially defective: never exclude a file, dependency, or code path by memory or visual inspection alone — verify every invariant with executable tests/commands. " +
	"Solve the user task completely, verify your solution empirically, and finish with a concise summary."

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	fs := flag.NewFlagSet("mass-bench", flag.ContinueOnError)
	var (
		instruction             string
		instructionFile         string
		systemPrompt            string
		workDir                 string
		providerName            string
		modelID                 string
		baseURL                 string
		apiKey                  string
		timeout                 time.Duration
		cmdTimeout              time.Duration
		maxSteps                int
		maxInputTokens          int
		maxOutputTokens         int
		maxTotalTokens          int64
		maxRunOutputTokens      int64
		subagentMaxDepth        int
		subagentMaxSteps        int
		subagentMaxOutputTokens int64
		memLimit                string
		gatesEnabled            bool
		contextWindow           int
		temperature               float64
		reasoningEffort           string
		reasoningSummary          string
		disableEncryptedReasoning bool
		trajectoryPath            string
		spillDir                string
		showVersion             bool
	)
	fs.StringVar(&instruction, "instruction", "", "Task instruction text (reads stdin if both --instruction and --instruction-file are empty)")
	fs.StringVar(&instructionFile, "instruction-file", "", "Path to a file containing the task instruction")
	fs.StringVar(&systemPrompt, "system-prompt", defaultBenchSystemPrompt, "System instructions for the agent")
	fs.StringVar(&workDir, "workdir", "", "Working directory (defaults to current directory)")
	fs.StringVar(&providerName, "provider", "openai", "Model provider (openai, openai-responses, or ark)")
	fs.StringVar(&modelID, "model", "", "Model identifier (required)")
	fs.StringVar(&baseURL, "base-url", "", "Provider base URL")
	fs.StringVar(&apiKey, "api-key", "", "Provider API key (required)")
	fs.DurationVar(&timeout, "timeout", 8*time.Hour, "Overall run timeout")
	fs.DurationVar(&cmdTimeout, "cmd-timeout", 10*time.Minute, "Per-command execution timeout")
	fs.IntVar(&maxSteps, "max-steps", 300, "Maximum ReAct steps")
	fs.IntVar(&maxInputTokens, "max-input-tokens", 800000, "Maximum input tokens per step")
	fs.IntVar(&maxOutputTokens, "max-output-tokens", 16384, "Reserved maximum output tokens per step")
	fs.Int64Var(&maxTotalTokens, "max-total-tokens", 0, "Optional explicit total token budget across the run (0 = derived)")
	fs.Int64Var(&maxRunOutputTokens, "max-run-output-tokens", gates.DefaultMaxRunOutputTokens, "Cumulative output token hard cap across the run including reasoning tokens (0 = unlimited)")
	fs.IntVar(&subagentMaxDepth, "subagent-max-depth", 1, "Maximum nested sub-agent depth")
	fs.IntVar(&subagentMaxSteps, "subagent-max-steps", harness.DefaultSubagentMaxSteps, "Default maximum ReAct steps per run_subagent invocation")
	fs.Int64Var(&subagentMaxOutputTokens, "subagent-max-output-tokens", harness.DefaultSubagentMaxOutputTokens, "Default cumulative output token cap per run_subagent invocation")
	fs.StringVar(&memLimit, "mem-limit", "", "Optional Go soft memory limit (e.g. 4GiB; empty auto-detects cgroup 75% or falls back to 4GiB)")
	fs.BoolVar(&gatesEnabled, "gates", true, "Enable Event-driven Gates runtime guardrails")
	fs.IntVar(&contextWindow, "context-window", 1000000, "Model context window size")
	fs.Float64Var(&temperature, "temperature", 0.0, "Model sampling temperature")
	fs.StringVar(&reasoningEffort, "reasoning-effort", "", "Optional reasoning effort for OpenAI Responses models (e.g. low, medium, high)")
	fs.StringVar(&reasoningSummary, "reasoning-summary", "auto", "Reasoning summary mode for openai-responses models (auto, concise, detailed, none, or off)")
	fs.BoolVar(&disableEncryptedReasoning, "disable-encrypted-reasoning", false, "Omit include=[\"reasoning.encrypted_content\"] for openai-responses gateways that do not support it")
	fs.StringVar(&trajectoryPath, "trajectory", "/logs/agent/trajectory.json", "Path to write Harbor ATIF trajectory JSON (empty disables)")
	fs.StringVar(&spillDir, "spill-dir", "/tmp/mass-bench", "Directory for spilled tool outputs")
	fs.BoolVar(&showVersion, "version", false, "Print version and exit")

	if err := fs.Parse(args); err != nil {
		return 2
	}
	if showVersion {
		fmt.Println(version)
		return 0
	}
	if strings.TrimSpace(modelID) == "" {
		fmt.Fprintln(os.Stderr, "error: --model is required")
		return 2
	}
	if strings.TrimSpace(apiKey) == "" {
		fmt.Fprintln(os.Stderr, "error: --api-key is required")
		return 2
	}
	if _, err := harness.ApplyMemoryLimit(memLimit, harness.DefaultBenchMemoryLimitBytes); err != nil {
		fmt.Fprintf(os.Stderr, "error: invalid --mem-limit: %v\n", err)
		return 2
	}
	if instructionFile != "" {
		raw, err := os.ReadFile(instructionFile)
		if err != nil {
			fmt.Fprintf(os.Stderr, "error: read instruction file: %v\n", err)
			return 1
		}
		instruction = string(raw)
	}
	if strings.TrimSpace(instruction) == "" {
		raw, err := io.ReadAll(os.Stdin)
		if err != nil {
			fmt.Fprintf(os.Stderr, "error: read stdin: %v\n", err)
			return 1
		}
		instruction = string(raw)
	}
	instruction = strings.TrimSpace(instruction)
	if instruction == "" {
		fmt.Fprintln(os.Stderr, "error: task instruction is empty")
		return 2
	}

	creds, err := cli.NewStaticCredentials(apiKey, baseURL)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return 2
	}
	modelClient, err := cli.NewModelClientWithOptions(providerName, creds, cli.ModelClientOptions{
		DisableEncryptedReasoning: disableEncryptedReasoning,
		ReasoningSummary:          reasoningSummary,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return 2
	}
	env, err := cli.NewEnv(cli.EnvConfig{WorkDir: workDir, SpillRoot: spillDir})
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: init environment: %v\n", err)
		return 1
	}

	sessionID := uuid.NewString()
	runID := uuid.NewString()
	obs := cli.NewTrajectoryObserver(trajectoryPath, sessionID, version, modelID, instruction)
	defer func() { _ = obs.Flush() }()

	gateCfg := gates.DefaultConfig()
	gateCfg.Enabled = gatesEnabled
	gateCfg.Budget.MaxRunOutputTokens = maxRunOutputTokens

	engine, err := harness.NewEngine(harness.EngineConfig{
		Model:      modelClient,
		Store:      memstore.New(),
		Env:        env,
		Observer:   obs,
		GateConfig: &gateCfg,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: init harness engine: %v\n", err)
		return 1
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}

	outcome, err := engine.Run(ctx, harness.RunRequest{
		SessionID:    sessionID,
		RunID:        runID,
		SystemPrompt: systemPrompt,
		Tools: []string{
			harness.ReadFileTool,
			harness.WriteFileTool,
			harness.EditFileTool,
			harness.GlobTool,
			harness.GrepTool,
			harness.CommandTool,
			harness.CompactContextTool,
			harness.SubagentTool,
		},
		Model: harness.ModelConfig{
			Provider:        providerName,
			ModelID:         modelID,
			Endpoint:        baseURL,
			ContextWindow:   contextWindow,
			MaxOutputTokens: maxOutputTokens,
			Temperature:     temperature,
			ReasoningEffort: reasoningEffort,
			MaxAttempts:     3,
		},
		Budget: harness.BudgetConfig{
			MaxSteps:                maxSteps,
			Timeout:                 timeout,
			MaxInputTokens:          maxInputTokens,
			MaxTotalTokens:          maxTotalTokens,
			MaxRunOutputTokens:      maxRunOutputTokens,
			Compression:             harness.CompressionSummary,
			EmergencyTargetPercent:  harness.DefaultEmergencyTargetPercent,
			CommandTimeout:          cmdTimeout,
			SubagentMaxDepth:        subagentMaxDepth,
			SubagentMaxSteps:        subagentMaxSteps,
			SubagentMaxOutputTokens: subagentMaxOutputTokens,
		},
		InitialInput: &harness.UserInput{Text: instruction},
	})
	_ = obs.Flush()
	if err != nil {
		if outcome.FinalText != "" {
			fmt.Fprintf(os.Stderr, "%s\n", outcome.FinalText)
		}
		fmt.Fprintf(os.Stderr, "run failed: %v\n", err)
		return 1
	}
	if outcome.FinalText != "" {
		fmt.Println(outcome.FinalText)
	}
	if outcome.Status != "succeeded" {
		fmt.Fprintf(os.Stderr, "run ended with status=%s error=%s\n", outcome.Status, outcome.Error)
		return 1
	}
	return 0
}
