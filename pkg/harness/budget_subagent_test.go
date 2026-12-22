package harness_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/imalimin/mass/pkg/harness"
	"github.com/imalimin/mass/pkg/harness/gates"
	"github.com/imalimin/mass/pkg/harness/memstore"
)

func TestConcurrentSubagentsAbortImmediatelyOnMaxRunOutputTokens(t *testing.T) {
	for _, tc := range []struct {
		name         string
		gatesEnabled bool
		budgetCap    int64
		gateCap      int64
	}{
		{name: "via_gate_config", gatesEnabled: true, budgetCap: 0, gateCap: 1000},
		{name: "via_budget_config_with_gates_off", gatesEnabled: false, budgetCap: 1000, gateCap: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			env := &gateMockEnv{files: map[string]string{"app.go": "package main\n"}}

			var subCalls atomic.Int32
			var barrierMu sync.Mutex
			started := 0
			allStarted := make(chan struct{})

			model := &gateMockModel{
				handler: func(_ int, req harness.ModelRequest) (harness.ModelReply, error) {
					// Root call: spawn 3 concurrent subagents in one step.
					if len(req.Messages) > 0 && req.Messages[0].Role == "system" {
						isSubagent := false
						for _, m := range req.Messages {
							if m.Role == "user" && (m.Content == "worker-1" || m.Content == "worker-2" || m.Content == "worker-3") {
								isSubagent = true
								break
							}
						}
						if !isSubagent {
							return harness.ModelReply{
								MessageID:    "root-0",
								FinishReason: "tool_calls",
								Usage:        harness.Usage{Input: i64(100), Output: i64(100)},
								Message: harness.Message{
									Role: "assistant",
									ToolCalls: []harness.ToolCall{
										{ID: "sub-1", Name: harness.SubagentTool, Arguments: `{"task":"worker-1","role":"w1","mode":"read_only"}`},
										{ID: "sub-2", Name: harness.SubagentTool, Arguments: `{"task":"worker-2","role":"w2","mode":"read_only"}`},
										{ID: "sub-3", Name: harness.SubagentTool, Arguments: `{"task":"worker-3","role":"w3","mode":"read_only"}`},
									},
								},
							}, nil
						}
					}

					// Synchronize the first step of all 3 concurrent subagents so they overlap.
					barrierMu.Lock()
					if started < 3 {
						started++
						if started == 3 {
							close(allStarted)
						}
					}
					barrierMu.Unlock()
					select {
					case <-allStarted:
					case <-ctx.Done():
					}

					n := subCalls.Add(1)
					return harness.ModelReply{
						MessageID:    fmt.Sprintf("sub-msg-%d", n),
						FinishReason: "tool_calls",
						Usage:        harness.Usage{Input: i64(100), Output: i64(400)},
						Message: harness.Message{
							Role: "assistant",
							ToolCalls: []harness.ToolCall{{
								ID:        fmt.Sprintf("read-%d", n),
								Name:      harness.ReadFileTool,
								Arguments: `{"path":"app.go"}`,
							}},
						},
					}, nil
				},
			}

			gateCfg := gates.DefaultConfig()
			gateCfg.Enabled = tc.gatesEnabled
			gateCfg.Budget.MaxRunOutputTokens = tc.gateCap

			eng, err := harness.NewEngine(harness.EngineConfig{
				Model:      model,
				Store:      memstore.New(),
				Env:        env,
				GateConfig: &gateCfg,
			})
			if err != nil {
				t.Fatalf("NewEngine: %v", err)
			}

			_, err = eng.Run(ctx, harness.RunRequest{
				SessionID: "sess-concurrent-budget",
				RunID:     "run-concurrent-budget",
				Tools:     []string{harness.ReadFileTool, harness.SubagentTool},
				Model:     harness.ModelConfig{ModelID: "m", ContextWindow: 128000, MaxOutputTokens: 4096},
				Budget: harness.BudgetConfig{
					MaxSteps:           50,
					MaxInputTokens:     100000,
					MaxRunOutputTokens: tc.budgetCap,
					SubagentMaxDepth:   1,
				},
				InitialInput: &harness.UserInput{Text: "fan out 3 workers"},
			})
			if !errors.Is(err, harness.ErrBudget) {
				t.Fatalf("expected ErrBudget when concurrent subagents exceed MaxRunOutputTokens, got %v", err)
			}
			// 3 concurrent in-flight first steps (3*400=1200 > 1000) settle and immediately abort;
			// no subagent should continue looping into further steps.
			if got := subCalls.Load(); got > 4 {
				t.Fatalf("expected concurrent subagents to stop immediately once cap hit, got %d subagent model calls", got)
			}
		})
	}
}

func TestSubagentPerInvocationCapsDoNotAbortParent(t *testing.T) {
	ctx := context.Background()
	env := &gateMockEnv{files: map[string]string{"app.go": "package main\n"}}

	var subStepCalls atomic.Int32
	var toolResultContent string

	model := &gateMockModel{
		handler: func(idx int, req harness.ModelRequest) (harness.ModelReply, error) {
			switch idx {
			case 0:
				return harness.ModelReply{
					MessageID:    "root-0",
					FinishReason: "tool_calls",
					Usage:        harness.Usage{Input: i64(100), Output: i64(20)},
					Message: harness.Message{
						Role: "assistant",
						ToolCalls: []harness.ToolCall{{
							ID:        "sub-cap-1",
							Name:      harness.SubagentTool,
							Arguments: `{"task":"verbose worker","role":"worker","mode":"read_only"}`,
						}},
					},
				}, nil
			case 1:
				// Child step 1 emits 250 output tokens, exceeding SubagentMaxOutputTokens=150
				// while staying far below parent MaxRunOutputTokens=5000.
				subStepCalls.Add(1)
				return harness.ModelReply{
					MessageID:    "child-0",
					FinishReason: "tool_calls",
					Usage:        harness.Usage{Input: i64(100), Output: i64(250)},
					Message: harness.Message{
						Role: "assistant",
						ToolCalls: []harness.ToolCall{{
							ID:        "r-0",
							Name:      harness.ReadFileTool,
							Arguments: `{"path":"app.go"}`,
						}},
					},
				}, nil
			default:
				for _, m := range req.Messages {
					if m.Role == "tool" {
						toolResultContent = m.Content
					}
				}
				return harness.ModelReply{
					MessageID:    "root-final",
					FinishReason: "stop",
					Usage:        harness.Usage{Input: i64(150), Output: i64(30)},
					Message:      harness.Message{Role: "assistant", Content: "Handled child output cap gracefully."},
				}, nil
			}
		},
	}

	gateCfg := gates.DefaultConfig()
	gateCfg.Enabled = false
	eng, err := harness.NewEngine(harness.EngineConfig{
		Model:      model,
		Store:      memstore.New(),
		Env:        env,
		GateConfig: &gateCfg,
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}

	out, err := eng.Run(ctx, harness.RunRequest{
		SessionID: "sess-sub-cap",
		RunID:     "run-sub-cap",
		Tools:     []string{harness.ReadFileTool, harness.SubagentTool},
		Model:     harness.ModelConfig{ModelID: "m", ContextWindow: 128000, MaxOutputTokens: 4096},
		Budget: harness.BudgetConfig{
			MaxSteps:                100,
			MaxInputTokens:          100000,
			MaxRunOutputTokens:      5000,
			SubagentMaxDepth:        1,
			SubagentMaxSteps:        5,
			SubagentMaxOutputTokens: 150,
		},
		InitialInput: &harness.UserInput{Text: "run capped subagent"},
	})
	if err != nil || out.Status != "succeeded" {
		t.Fatalf("expected parent run to recover and succeed, got out=%+v err=%v", out, err)
	}
	if subStepCalls.Load() != 1 {
		t.Fatalf("expected child to stop after 1 step exceeding child output cap, got %d", subStepCalls.Load())
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(toolResultContent), &payload); err != nil {
		t.Fatalf("expected JSON tool result from capped subagent, got %q (%v)", toolResultContent, err)
	}
	if payload["error"] != "subagent_max_output" {
		t.Fatalf("expected subagent_max_output error in tool result, got %+v", payload)
	}
}
