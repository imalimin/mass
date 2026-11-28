package builtin

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/imalimin/mass/internal/domain/run"
)

func TestAskUserInteractiveAndNonInteractive(t *testing.T) {
	h := &Handler{}
	call := run.Call{ID: "call-1", NativeID: "wire-1", Name: run.AskUserTool, ResponseEventID: "resp-1"}
	args := map[string]any{
		"questions": []any{
			map[string]any{
				"header": "环境",
				"prompt": "目标部署环境是？",
				"type":   "single_select",
				"options": []any{
					map[string]any{"label": "开发环境", "description": "本地或测试集群"},
					map[string]any{"label": "生产环境"},
				},
			},
			map[string]any{
				"id":       "domain",
				"prompt":   "请填写域名",
				"type":     "text",
				"required": false,
			},
		},
	}

	// Interactive run pauses with normalized questions.
	res, err := h.Execute(context.Background(), run.Snapshot{Interactive: true}, call, args)
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if res.Status != "waiting_input" || res.Interaction == nil {
		t.Fatalf("expected waiting_input interaction, got %+v", res)
	}
	if res.Interaction.CallID != "call-1" || res.Interaction.ToolCallID != "wire-1" {
		t.Fatalf("unexpected call ids: %+v", res.Interaction)
	}
	if len(res.Interaction.Questions) != 2 {
		t.Fatalf("expected 2 questions, got %d", len(res.Interaction.Questions))
	}
	q1, q2 := res.Interaction.Questions[0], res.Interaction.Questions[1]
	if q1.ID != "q1" || !q1.AllowCustom || !q1.Required {
		t.Fatalf("unexpected normalized q1: %+v", q1)
	}
	if q2.ID != "domain" || q2.AllowCustom || q2.Required {
		t.Fatalf("unexpected normalized q2: %+v", q2)
	}

	// Non-interactive run returns immediate unavailable ToolResult.
	nonIntRes, err := h.Execute(context.Background(), run.Snapshot{Interactive: false}, call, args)
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if nonIntRes.Status != "completed" || nonIntRes.Interaction != nil || !nonIntRes.Complete {
		t.Fatalf("expected immediate completed fallback, got %+v", nonIntRes)
	}
	var payload map[string]any
	if err := json.Unmarshal(nonIntRes.Data, &payload); err != nil {
		t.Fatal(err)
	}
	if payload["status"] != "unavailable" || payload["reason"] != "non_interactive" {
		t.Fatalf("unexpected non-interactive payload: %v", payload)
	}
}

func TestAskUserValidationAndDuplicateRejection(t *testing.T) {
	h := &Handler{}
	call := run.Call{ID: "call-1", Name: run.AskUserTool, ResponseEventID: "resp-1"}
	snap := run.Snapshot{Interactive: true}

	cases := []struct {
		name string
		ctx  context.Context
		args map[string]any
	}{
		{
			name: "select missing options",
			ctx:  context.Background(),
			args: map[string]any{"questions": []any{map[string]any{"prompt": "choose", "type": "single_select"}}},
		},
		{
			name: "text with options",
			ctx:  context.Background(),
			args: map[string]any{"questions": []any{map[string]any{
				"prompt":  "enter",
				"type":    "text",
				"options": []any{map[string]any{"label": "A"}, map[string]any{"label": "B"}},
			}}},
		},
		{
			name: "duplicate option labels",
			ctx:  context.Background(),
			args: map[string]any{"questions": []any{map[string]any{
				"prompt":  "choose",
				"type":    "multi_select",
				"options": []any{map[string]any{"label": "Same"}, map[string]any{"label": "Same"}},
			}}},
		},
		{
			name: "duplicate question ids",
			ctx:  context.Background(),
			args: map[string]any{"questions": []any{
				map[string]any{"id": "dup", "prompt": "a", "type": "text"},
				map[string]any{"id": "dup", "prompt": "b", "type": "text"},
			}},
		},
		{
			name: "duplicate ask_user calls in one step",
			ctx:  run.WithRejectAskUser(context.Background()),
			args: map[string]any{"questions": []any{map[string]any{"prompt": "ok", "type": "text"}}},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, err := h.Execute(tc.ctx, snap, call, tc.args)
			if err != nil {
				t.Fatalf("expected recoverable tool result, got error: %v", err)
			}
			if res.Status != "failed" || res.Error != "invalid_tool_input" || res.Interaction != nil {
				t.Fatalf("unexpected result: %+v", res)
			}
		})
	}
}
