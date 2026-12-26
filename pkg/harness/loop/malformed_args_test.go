package loop

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	hctx "github.com/imalimin/mass/pkg/harness/context"
	"github.com/imalimin/mass/pkg/harness/core"
	"github.com/imalimin/mass/pkg/harness/memstore"
	"github.com/imalimin/mass/pkg/harness/model"
	"github.com/imalimin/mass/pkg/harness/tool"
)

type stubModelClient struct {
	fn func(ctx context.Context, req core.ModelRequest, onDelta func(core.TextDelta) error) (core.ModelReply, error)
}

func (s stubModelClient) Stream(ctx context.Context, req core.ModelRequest, onDelta func(core.TextDelta) error) (core.ModelReply, error) {
	return s.fn(ctx, req, onDelta)
}

type stubEditTool struct {
	calls int
}

func (s *stubEditTool) Spec() core.ToolSpec {
	return core.ToolSpec{
		Name:   "edit_file",
		Schema: json.RawMessage(`{"type":"object","required":["path","new_text"],"properties":{"path":{"type":"string"},"new_text":{"type":"string"}}}`),
	}
}

func (s *stubEditTool) Capabilities() core.ToolCapabilities { return core.ToolCapabilities{} }

func (s *stubEditTool) Execute(_ context.Context, call core.ToolCall, args map[string]any) (core.ToolResult, error) {
	s.calls++
	raw, _ := json.Marshal(map[string]any{"path": args["path"], "applied": true})
	return core.ToolResult{
		CallID:     call.ID,
		Status:     "completed",
		SideEffect: "committed",
		Complete:   true,
		Data:       raw,
	}, nil
}

type storeProjectPreparer struct {
	store     *memstore.Store
	projector *hctx.Projector
	req       core.RunRequest
	tools     []core.ToolSpec
}

func (p storeProjectPreparer) Prepare(ctx context.Context) (core.PreparedContext, error) {
	recs, err := p.store.LoadHistory(ctx, p.req.SessionID)
	if err != nil {
		return core.PreparedContext{}, err
	}
	return p.projector.Project(ctx, p.req, recs, p.tools)
}

func TestLoopRecoversFromMalformedToolArgumentsJSON(t *testing.T) {
	ctx := context.Background()
	store := memstore.New()
	if err := store.Append(ctx, "s1", core.Record{
		EventID: "u1",
		RunID:   "r1",
		Kind:    core.RecordUserTurn,
		UserTurn: &core.UserTurnRecord{
			Text: "Update enterprise/scheduler.py",
		},
	}); err != nil {
		t.Fatal(err)
	}

	editTool := &stubEditTool{}
	reg := tool.NewRegistry()
	reg.Register(editTool)
	disp := &tool.Dispatcher{
		Registry:  reg,
		Enabled:   []string{"edit_file"},
		Store:     store,
		SessionID: "s1",
		RunID:     "r1",
	}

	step := 0
	var sawInvalidToolResult bool
	gw := &model.Gateway{
		Client: stubModelClient{fn: func(_ context.Context, req core.ModelRequest, onDelta func(core.TextDelta) error) (core.ModelReply, error) {
			step++
			switch step {
			case 1:
				// Stream partial text before emitting malformed JSON arguments (exact az3lfgcclwpngint scenario).
				_ = onDelta(core.TextDelta{Text: "Now appending part 2..."})
				return core.ModelReply{
					FinishReason: "tool_calls",
					Message: core.Message{
						Role:    "assistant",
						Content: "Now appending part 2...",
						ToolCalls: []core.ToolCall{{
							ID:        "call_bad_1",
							Name:      "edit_file",
							Arguments: `{"path":"enterprise/scheduler.py","new_text":"normalise_artifact(\"/", x)"}`,
						}},
					},
				}, nil
			case 2:
				// Verify the model received the invalid_tool_input tool result.
				for _, m := range req.Messages {
					if m.Role == "tool" && strings.Contains(m.Content, "invalid_tool_input") && strings.Contains(m.Content, "malformed JSON") {
						sawInvalidToolResult = true
					}
				}
				return core.ModelReply{
					FinishReason: "tool_calls",
					Message: core.Message{
						Role: "assistant",
						ToolCalls: []core.ToolCall{{
							ID:        "call_good_2",
							Name:      "edit_file",
							Arguments: `{"path":"enterprise/scheduler.py","new_text":"normalise_artifact(\"/\", x)"}`,
						}},
					},
				}, nil
			default:
				return core.ModelReply{
					FinishReason: "stop",
					Message:      core.Message{Role: "assistant", Content: "Done."},
				}, nil
			}
		}},
		Store:     store,
		SessionID: "s1",
		RunID:     "r1",
		Model:     core.ModelConfig{ModelID: "m1", MaxOutputTokens: 1000, MaxAttempts: 2},
	}

	planner := storeProjectPreparer{
		store:     store,
		projector: &hctx.Projector{},
		req: core.RunRequest{
			SessionID: "s1",
			RunID:     "r1",
			Model:     core.ModelConfig{ModelID: "m1", ContextWindow: 32000, MaxOutputTokens: 1000},
		},
		tools: []core.ToolSpec{editTool.Spec()},
	}

	exec := &Executor{
		Planner:  planner,
		Model:    gw,
		Tools:    disp,
		MaxSteps: 5,
	}

	out, err := exec.Execute(ctx, 0)
	if err != nil {
		t.Fatalf("expected loop to recover from malformed JSON arguments, got err=%v", err)
	}
	if out.Status != "succeeded" || out.FinalText != "Done." {
		t.Fatalf("unexpected outcome: %+v", out)
	}
	if !sawInvalidToolResult {
		t.Fatal("model step 2 did not receive invalid_tool_input tool_result for malformed JSON")
	}
	if editTool.calls != 1 {
		t.Fatalf("expected edit_file to execute once (on repaired step 2), got %d", editTool.calls)
	}
}
