package harness_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/imalimin/mass/pkg/harness"
	"github.com/imalimin/mass/pkg/harness/gates"
	"github.com/imalimin/mass/pkg/harness/memstore"
)

func i64(v int64) *int64 { return &v }
func iPtr(v int) *int    { return &v }

type gateMockEnv struct {
	files    map[string]string
	execFunc func(ctx context.Context, req harness.ExecReq) (harness.ExecResp, error)
}

func (e *gateMockEnv) ReadFile(_ context.Context, req harness.ReadFileReq) (harness.ReadFileResp, error) {
	if c, ok := e.files[req.Path]; ok {
		return harness.ReadFileResp{Path: req.Path, Content: c, Size: int64(len(c)), Complete: true}, nil
	}
	return harness.ReadFileResp{}, errors.New("not found")
}
func (e *gateMockEnv) WriteFile(_ context.Context, req harness.WriteFileReq) (harness.WriteFileResp, error) {
	if e.files == nil {
		e.files = map[string]string{}
	}
	e.files[req.Path] = req.Content
	return harness.WriteFileResp{Path: req.Path, Size: int64(len(req.Content))}, nil
}
func (e *gateMockEnv) EditFile(_ context.Context, req harness.EditFileReq) (harness.EditFileResp, error) {
	return harness.EditFileResp{Path: req.Path, Replacements: len(req.Edits)}, nil
}
func (e *gateMockEnv) Glob(_ context.Context, req harness.GlobReq) (harness.GlobResp, error) {
	return harness.GlobResp{Path: req.Path, Pattern: req.Pattern}, nil
}
func (e *gateMockEnv) Grep(_ context.Context, req harness.GrepReq) (harness.GrepResp, error) {
	return harness.GrepResp{Path: req.Path, Pattern: req.Pattern}, nil
}
func (e *gateMockEnv) Exec(ctx context.Context, req harness.ExecReq) (harness.ExecResp, error) {
	if e.execFunc != nil {
		return e.execFunc(ctx, req)
	}
	return harness.ExecResp{ExitCode: iPtr(0), Started: true}, nil
}
func (e *gateMockEnv) SaveSpill(_ context.Context, req harness.SpillReq) (harness.SpilledOutput, error) {
	return harness.SpilledOutput{Path: "tool-outputs/" + req.CallID + ".txt"}, nil
}

type gateMockModel struct {
	mu       sync.Mutex
	requests []harness.ModelRequest
	handler  func(callIdx int, req harness.ModelRequest) (harness.ModelReply, error)
}

func (m *gateMockModel) Stream(_ context.Context, req harness.ModelRequest, _ func(harness.TextDelta) error) (harness.ModelReply, error) {
	m.mu.Lock()
	idx := len(m.requests)
	m.requests = append(m.requests, req)
	m.mu.Unlock()
	return m.handler(idx, req)
}

func TestFreshContextAuditSubAgentIsolationBudgetAndKVPrefix(t *testing.T) {
	ctx := context.Background()
	env := &gateMockEnv{
		files: map[string]string{"app.go": "package main\nfunc broken() {}\n"},
		execFunc: func(_ context.Context, req harness.ExecReq) (harness.ExecResp, error) {
			return harness.ExecResp{
				ExitCode: iPtr(1),
				Stderr:   "panic: nil pointer dereference in app.go:2",
				Started:  true,
			}, nil
		},
	}

	var auditReq harness.ModelRequest
	var postAuditReq harness.ModelRequest
	var auditSawMainHistory bool
	var auditToolNames []string

	model := &gateMockModel{
		handler: func(idx int, req harness.ModelRequest) (harness.ModelReply, error) {
			switch idx {
			case 0, 1, 2:
				// Main agent runs the same failing command 3 times -> triggers FreshContextAuditGate!
				return harness.ModelReply{
					MessageID:    "m" + string(rune('0'+idx)),
					FinishReason: "tool_calls",
					Usage:        harness.Usage{Input: i64(1000), Output: i64(500)},
					Message: harness.Message{
						Role:    "assistant",
						Content: "MAIN_SECRET_REASONING_TOKEN",
						ToolCalls: []harness.ToolCall{{
							ID:        "call-" + string(rune('0'+idx)),
							Name:      harness.CommandTool,
							Arguments: `{"command":"go test ./..."}`,
						}},
					},
				}, nil
			case 3:
				// This call is the isolated FreshContextAuditGate sub-agent!
				auditReq = req
				for _, msg := range req.Messages {
					if strings.Contains(msg.Content, "MAIN_SECRET_REASONING_TOKEN") {
						auditSawMainHistory = true
					}
				}
				for _, ts := range req.Tools {
					auditToolNames = append(auditToolNames, ts.Name)
				}
				// Output 10_000 tokens in audit sub-agent: must roll up to TotalOutputTokens
				// and ATIF FinalMetrics, but NOT into MainOutputTokens.
				return harness.ModelReply{
					MessageID:    "audit-1",
					FinishReason: "stop",
					Usage:        harness.Usage{Input: i64(400), Output: i64(10_000)},
					Message: harness.Message{
						Role:    "assistant",
						Content: "Audit finding: inspect app.go line 2 for nil pointer.",
					},
				}, nil
			default:
				// Main agent step after audit: inspect projected messages for ToolSuffix reminder.
				postAuditReq = req
				return harness.ModelReply{
					MessageID:    "final",
					FinishReason: "stop",
					Usage:        harness.Usage{Input: i64(1500), Output: i64(200)},
					Message: harness.Message{
						Role:    "assistant",
						Content: "Fixed based on audit.",
					},
				}, nil
			}
		},
	}

	gateCfg := gates.DefaultConfig()
	// Set OutputTokenThreshold low enough that if audit's 10_000 output tokens leaked into
	// MainOutputTokens, a second audit would self-trigger.
	gateCfg.FreshContextAudit.OutputTokenThreshold = 8_000
	gateCfg.FreshContextAudit.MaxTriggers = 2
	gateCfg.FreshContextAudit.EnableReadOnlyExec = false

	var epochs []int
	var gateActions []harness.GateAuditRecord
	var subagentTurns []harness.SubagentTurn
	obs := harness.ObserverFunc(func(_ context.Context, ev harness.Event) {
		if ev.Kind == harness.EventContextProjected && ev.SubagentID == "" && ev.Projection != nil {
			epochs = append(epochs, ev.Projection.Meta.Epoch)
		}
		if ev.Kind == harness.EventGateAction && ev.GateAudit != nil {
			gateActions = append(gateActions, *ev.GateAudit)
		}
		if ev.Kind == harness.EventSubagentFinished && ev.SubagentTurn != nil {
			subagentTurns = append(subagentTurns, *ev.SubagentTurn)
		}
	})

	eng, err := harness.NewEngine(harness.EngineConfig{
		Model:      model,
		Store:      memstore.New(),
		Env:        env,
		Observer:   obs,
		GateConfig: &gateCfg,
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}

	out, err := eng.Run(ctx, harness.RunRequest{
		SessionID: "sess-audit",
		RunID:     "run-audit",
		Tools:     []string{harness.ReadFileTool, harness.GlobTool, harness.GrepTool, harness.WriteFileTool, harness.EditFileTool, harness.CommandTool},
		Model:     harness.ModelConfig{ModelID: "fake-model", ContextWindow: 128000, MaxOutputTokens: 4096},
		Budget:    harness.BudgetConfig{MaxSteps: 20, MaxInputTokens: 100000},
		InitialInput: &harness.UserInput{
			Text: "fix nil pointer in app.go",
		},
	})
	if err != nil {
		t.Fatalf("Engine.Run failed: %v", err)
	}
	if out.Status != "succeeded" {
		t.Fatalf("expected succeeded, got %+v", out)
	}

	// 1. Audit sub-agent must have 100% isolated context (no main history / reasoning chain).
	if auditSawMainHistory {
		t.Fatal("audit sub-agent leaked main agent history/reasoning")
	}
	if len(auditReq.Messages) != 2 { // system + user task prompt only
		t.Fatalf("expected fresh audit context with 2 messages (system+user), got %d", len(auditReq.Messages))
	}

	// 2. Audit sub-agent must ONLY receive read_file/glob/grep (never run_command/write_file/edit_file).
	for _, name := range auditToolNames {
		if name == harness.CommandTool || name == harness.WriteFileTool || name == harness.EditFileTool || name == harness.SubagentTool {
			t.Fatalf("audit sub-agent received forbidden tool %q (all=%v)", name, auditToolNames)
		}
	}

	// 3. Audit conclusion injected via ToolSuffix onto the last tool message, preserving Epoch=1 (KV Cache).
	foundAuditSuffix := false
	for _, m := range postAuditReq.Messages {
		if m.Role == "tool" && strings.Contains(m.Content, `<system-reminder source="independent_audit">`) && strings.Contains(m.Content, "inspect app.go line 2") {
			foundAuditSuffix = true
		}
	}
	if !foundAuditSuffix {
		raw, _ := json.Marshal(postAuditReq.Messages)
		t.Fatalf("expected independent_audit ToolSuffix in post-audit messages, got: %s", string(raw))
	}
	for i, ep := range epochs {
		if ep != 1 {
			t.Fatalf("expected KV-cache-safe Epoch=1 on all steps, step %d had Epoch=%d (all=%v)", i, ep, epochs)
		}
	}

	// 4. Audit sub-agent executed once, rolled up into EventSubagentFinished and root Usage (without self-triggering).
	if len(subagentTurns) != 1 {
		t.Fatalf("expected exactly 1 audit subagent turn (no self-trigger), got %d", len(subagentTurns))
	}
	if len(gateActions) == 0 || gateActions[0].GateName != "fresh_context_audit" {
		t.Fatalf("expected fresh_context_audit EventGateAction, got %+v", gateActions)
	}
	// Main: 500*3 + 200 = 1700; Audit subagent: 10000 -> total 11700.
	if out.Usage.Output == nil || *out.Usage.Output != 11700 {
		t.Fatalf("expected root Outcome.Usage.Output=11700, got %+v", out.Usage)
	}
}

func TestVerifierSubAgentAndHonestDegradationEndToEnd(t *testing.T) {
	ctx := context.Background()
	env := &gateMockEnv{files: map[string]string{"result.txt": "incomplete"}}

	// Scenario 1: VerifierSubAgentGate returns FAIL -> blocks stop with standalone user reminder
	// strictly after assistant (no user->user) -> main agent fixes -> Verifier returns PASS.
	var secondMainReq harness.ModelRequest
	model1 := &gateMockModel{
		handler: func(idx int, req harness.ModelRequest) (harness.ModelReply, error) {
			switch idx {
			case 0: // Main agent attempts early stop.
				return harness.ModelReply{
					MessageID: "m0", FinishReason: "stop",
					Usage:   harness.Usage{Input: i64(200), Output: i64(50)},
					Message: harness.Message{Role: "assistant", Content: "I am done."},
				}, nil
			case 1: // Verifier sub-agent #1 rejects.
				return harness.ModelReply{
					MessageID: "v0", FinishReason: "stop",
					Usage:   harness.Usage{Input: i64(150), Output: i64(40)},
					Message: harness.Message{Role: "assistant", Content: `{"verdict":"FAIL","evidence":"result.txt is incomplete"}`},
				}, nil
			case 2: // Main agent receives standalone user reminder after assistant, then finishes.
				secondMainReq = req
				return harness.ModelReply{
					MessageID: "m1", FinishReason: "stop",
					Usage:   harness.Usage{Input: i64(300), Output: i64(60)},
					Message: harness.Message{Role: "assistant", Content: "Fixed result.txt and verified."},
				}, nil
			default: // Verifier sub-agent #2 passes.
				return harness.ModelReply{
					MessageID: "v1", FinishReason: "stop",
					Usage:   harness.Usage{Input: i64(150), Output: i64(30)},
					Message: harness.Message{Role: "assistant", Content: `{"verdict":"PASS","evidence":"result.txt verified"}`},
				}, nil
			}
		},
	}

	gateCfg := gates.DefaultConfig()
	verifierGate := gates.NewVerifierSubAgentGate(gates.VerifierSubAgentConfig{
		Criteria: "result.txt must be complete",
	})
	eng1, err := harness.NewEngine(harness.EngineConfig{
		Model:      model1,
		Store:      memstore.New(),
		Env:        env,
		GateConfig: &gateCfg,
		Gates:      []gates.Gate{verifierGate},
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	out1, err := eng1.Run(ctx, harness.RunRequest{
		SessionID:    "s-ver-1",
		RunID:        "r-ver-1",
		Tools:        []string{harness.ReadFileTool},
		Model:        harness.ModelConfig{ModelID: "m", ContextWindow: 128000, MaxOutputTokens: 4096},
		Budget:       harness.BudgetConfig{MaxSteps: 10, MaxInputTokens: 100000},
		InitialInput: &harness.UserInput{Text: "complete result.txt"},
	})
	if err != nil || out1.Status != "succeeded" {
		t.Fatalf("expected verifier PASS recovery, got out=%+v err=%v", out1, err)
	}
	// Verify strict assistant -> user alternation (never user -> user).
	for i := 1; i < len(secondMainReq.Messages); i++ {
		if secondMainReq.Messages[i-1].Role == "user" && secondMainReq.Messages[i].Role == "user" {
			t.Fatalf("forbidden consecutive user->user messages detected: %+v", secondMainReq.Messages)
		}
	}
	lastMsg := secondMainReq.Messages[len(secondMainReq.Messages)-1]
	if lastMsg.Role != "user" || !strings.Contains(lastMsg.Content, "result.txt is incomplete") {
		t.Fatalf("expected standalone user block reminder after assistant, got %+v", lastMsg)
	}

	// Scenario 2: Repeated FAIL triggers honest degradation with ErrVerificationFailed.
	model2 := &gateMockModel{
		handler: func(idx int, req harness.ModelRequest) (harness.ModelReply, error) {
			if idx%2 == 0 {
				return harness.ModelReply{
					MessageID: "m", FinishReason: "stop",
					Usage:   harness.Usage{Input: i64(100), Output: i64(20)},
					Message: harness.Message{Role: "assistant", Content: "Done."},
				}, nil
			}
			return harness.ModelReply{
				MessageID: "v", FinishReason: "stop",
				Usage:   harness.Usage{Input: i64(100), Output: i64(20)},
				Message: harness.Message{Role: "assistant", Content: `{"verdict":"FAIL","evidence":"still missing output"}`},
			}, nil
		},
	}
	eng2, err := harness.NewEngine(harness.EngineConfig{
		Model:      model2,
		Store:      memstore.New(),
		Env:        env,
		GateConfig: &gateCfg,
		Gates:      []gates.Gate{verifierGate},
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	out2, err := eng2.Run(ctx, harness.RunRequest{
		SessionID:    "s-ver-2",
		RunID:        "r-ver-2",
		Tools:        []string{harness.ReadFileTool},
		Model:        harness.ModelConfig{ModelID: "m", ContextWindow: 128000, MaxOutputTokens: 4096},
		Budget:       harness.BudgetConfig{MaxSteps: 10, MaxInputTokens: 100000},
		InitialInput: &harness.UserInput{Text: "complete result.txt"},
	})
	if !errors.Is(err, harness.ErrVerificationFailed) {
		t.Fatalf("expected ErrVerificationFailed on repeated verifier failure, got out=%+v err=%v", out2, err)
	}
	if out2.Status != "failed" || out2.Error != "verification_failed" || !strings.Contains(out2.FinalText, "still missing output") {
		t.Fatalf("unexpected honest degradation outcome: %+v", out2)
	}
}
