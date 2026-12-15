package harness_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/imalimin/mass/pkg/harness"
	"github.com/imalimin/mass/pkg/harness/memstore"
)

type scriptedModel struct {
	mu    sync.Mutex
	calls int
	fn    func(call int, req harness.ModelRequest) (harness.ModelReply, error)
}

func (m *scriptedModel) Stream(_ context.Context, req harness.ModelRequest, onDelta func(harness.TextDelta) error) (harness.ModelReply, error) {
	m.mu.Lock()
	m.calls++
	n := m.calls
	m.mu.Unlock()
	reply, err := m.fn(n, req)
	if err == nil && reply.Message.Content != "" && onDelta != nil {
		_ = onDelta(harness.TextDelta{Text: reply.Message.Content})
	}
	return reply, err
}

type askTool struct{}

func (askTool) Spec() harness.ToolSpec {
	return harness.ToolSpec{
		Name:         "ask_user",
		Version:      "1",
		Description:  "Ask user",
		Schema:       json.RawMessage(`{"type":"object","properties":{"question":{"type":"string"}},"required":["question"],"additionalProperties":false}`),
		Capabilities: harness.ToolCapabilities{SuspendsRun: true, SubagentAllowed: false},
	}
}

func (askTool) Execute(_ context.Context, call harness.ToolCall, args map[string]any) (harness.ToolResult, error) {
	return harness.ToolResult{}, &harness.WaitingInputError{
		Interaction: harness.PendingInteraction{
			CallID:          call.ID,
			ToolCallID:      call.NativeID,
			ResponseEventID: call.ResponseEventID,
			Questions:       []harness.Question{{ID: "q1", Prompt: args["question"].(string), Type: "text"}},
		},
	}
}

func TestEngineSubagentCrossTurnResumeAndAskUserSuspendResume(t *testing.T) {
	ctx := context.Background()
	store := memstore.New()

	var capturedSubID string
	var sawPriorSubagentTask bool

	model := &scriptedModel{fn: func(call int, req harness.ModelRequest) (harness.ModelReply, error) {
		in, out := int64(40), int64(15)
		u := harness.Usage{Input: &in, Output: &out}
		// Distinguish child subagent calls from parent calls by system prompt.
		isSub := len(req.Messages) > 0 && strings.Contains(req.Messages[0].Content, "delegated Sub-Agent")
		if isSub {
			for _, m := range req.Messages {
				if m.Role == "user" && strings.Contains(m.Content, "discover fact A") {
					sawPriorSubagentTask = true
				}
			}
			// Verify ask_user was filtered out of subagent tools via SubagentAllowed=false.
			for _, ts := range req.Tools {
				if ts.Name == "ask_user" {
					return harness.ModelReply{}, errors.New("ask_user leaked into subagent")
				}
			}
			return harness.ModelReply{
				FinishReason: "stop",
				Message:      harness.Message{Role: "assistant", Content: "subagent-summary"},
				Usage:        u,
			}, nil
		}

		// Parent Run 1, Step 1: invoke run_subagent
		if call == 1 {
			return harness.ModelReply{
				FinishReason: "tool_calls",
				Message: harness.Message{
					Role: "assistant",
					ToolCalls: []harness.ToolCall{{
						ID:        "tc-sub-1",
						Name:      harness.SubagentTool,
						Arguments: `{"task":"discover fact A","mode":"read_only"}`,
					}},
				},
				Usage: u,
			}, nil
		}
		// Parent Run 1, Step 2: extract subagent_id from tool result and suspend with ask_user
		if call == 3 {
			for _, m := range req.Messages {
				if m.Role == "tool" {
					var tr struct {
						Data struct {
							SubagentID string `json:"subagent_id"`
						} `json:"data"`
					}
					if json.Unmarshal([]byte(m.Content), &tr) == nil && tr.Data.SubagentID != "" {
						capturedSubID = tr.Data.SubagentID
					}
				}
			}
			return harness.ModelReply{
				FinishReason: "tool_calls",
				Message: harness.Message{
					Role: "assistant",
					ToolCalls: []harness.ToolCall{{
						ID:        "tc-ask-1",
						Name:      "ask_user",
						Arguments: `{"question":"proceed?"}`,
					}},
				},
				Usage: u,
			}, nil
		}
		// Parent Run 1 resumed after answer -> finish Run 1
		if call == 4 {
			return harness.ModelReply{
				FinishReason: "stop",
				Message:      harness.Message{Role: "assistant", Content: "run1-done"},
				Usage:        u,
			}, nil
		}
		// Parent Run 2, Step 1: resume the exact subagent from Run 1 across turns!
		if call == 5 {
			args, _ := json.Marshal(map[string]any{
				"task":      "follow-up on fact A",
				"resume_id": capturedSubID,
			})
			return harness.ModelReply{
				FinishReason: "tool_calls",
				Message: harness.Message{
					Role: "assistant",
					ToolCalls: []harness.ToolCall{{
						ID:        "tc-sub-2",
						Name:      harness.SubagentTool,
						Arguments: string(args),
					}},
				},
				Usage: u,
			}, nil
		}
		return harness.ModelReply{
			FinishReason: "stop",
			Message:      harness.Message{Role: "assistant", Content: "run2-done"},
			Usage:        u,
		}, nil
	}}

	engine, err := harness.NewEngine(harness.EngineConfig{
		Model: model,
		Store: store,
		Tools: []harness.ToolHandler{askTool{}},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Run 1 suspends on ask_user after delegating to a subagent.
	out1, err := engine.Run(ctx, harness.RunRequest{
		SessionID:    "sess-1",
		RunID:        "run-1",
		SystemPrompt: "Main agent",
		Tools:        []string{harness.SubagentTool, "ask_user"},
		Model:        harness.ModelConfig{ModelID: "fake", ContextWindow: 32000, MaxOutputTokens: 1000},
		Budget:       harness.BudgetConfig{MaxSteps: 8, Timeout: time.Minute, MaxInputTokens: 16000},
		InitialInput: &harness.UserInput{Text: "start"},
	})
	if err != nil {
		t.Fatalf("run 1 failed: %v", err)
	}
	if out1.Status != "waiting_input" || out1.PendingInteraction == nil || out1.StepsCompleted != 2 {
		t.Fatalf("expected waiting_input at step 2, got %+v", out1)
	}
	if capturedSubID == "" {
		t.Fatal("expected captured subagent_id from Run 1")
	}

	// Host backfills user's answer as ToolOutcome for the pending interaction call.
	_ = store.Append(ctx, "sess-1", harness.Record{
		RunID: "run-1",
		Kind:  harness.RecordToolOutcome,
		ToolOutcome: &harness.ToolOutcomeRecord{
			CallID:          out1.PendingInteraction.CallID,
			NativeCallID:    out1.PendingInteraction.ToolCallID,
			ResponseEventID: out1.PendingInteraction.ResponseEventID,
			ToolName:        "ask_user",
			Status:          "completed",
			SideEffect:      "none",
			Complete:        true,
			Data:            json.RawMessage(`{"status":"answered","answers":[{"question_id":"q1","text":"yes"}]}`),
		},
	})

	// Resume Run 1 from StepsCompleted.
	out1Resumed, err := engine.Run(ctx, harness.RunRequest{
		SessionID:      "sess-1",
		RunID:          "run-1",
		SystemPrompt:   "Main agent",
		Tools:          []string{harness.SubagentTool, "ask_user"},
		Model:          harness.ModelConfig{ModelID: "fake", ContextWindow: 32000, MaxOutputTokens: 1000},
		Budget:         harness.BudgetConfig{MaxSteps: 8, Timeout: time.Minute, MaxInputTokens: 16000},
		StepsCompleted: out1.StepsCompleted,
	})
	if err != nil || out1Resumed.Status != "succeeded" || out1Resumed.FinalText != "run1-done" {
		t.Fatalf("resume run 1 failed: out=%+v err=%v", out1Resumed, err)
	}

	// Run 2 resumes the previous subagent via resume_id across separate Engine.Run turns!
	out2, err := engine.Run(ctx, harness.RunRequest{
		SessionID:    "sess-1",
		RunID:        "run-2",
		SystemPrompt: "Main agent",
		Tools:        []string{harness.SubagentTool, "ask_user"},
		Model:        harness.ModelConfig{ModelID: "fake", ContextWindow: 32000, MaxOutputTokens: 1000},
		Budget:       harness.BudgetConfig{MaxSteps: 8, Timeout: time.Minute, MaxInputTokens: 16000},
		InitialInput: &harness.UserInput{Text: "continue with subagent"},
	})
	if err != nil || out2.Status != "succeeded" || out2.FinalText != "run2-done" {
		t.Fatalf("run 2 failed: out=%+v err=%v", out2, err)
	}
	if !sawPriorSubagentTask {
		t.Fatal("expected resumed subagent in Run 2 to receive Run 1 subagent task history")
	}
}

func TestEnginePropagatesCancelCause(t *testing.T) {
	sentinel := errors.New("permission_revoked")
	ctx, cancel := context.WithCancelCause(context.Background())
	cancel(sentinel)

	engine, err := harness.NewEngine(harness.EngineConfig{
		Model: &scriptedModel{},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = engine.Run(ctx, harness.RunRequest{SessionID: "s1", RunID: "r1"})
	if !errors.Is(err, sentinel) {
		t.Fatalf("expected cancel cause %v, got %v", sentinel, err)
	}
}
