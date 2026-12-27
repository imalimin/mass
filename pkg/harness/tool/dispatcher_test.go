package tool

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/imalimin/mass/pkg/harness/core"
	"github.com/imalimin/mass/pkg/harness/memstore"
)

type funcTool struct {
	spec core.ToolSpec
	fn   func(ctx context.Context, call core.ToolCall, args map[string]any) (core.ToolResult, error)
}

func (f funcTool) Spec() core.ToolSpec { return f.spec }
func (f funcTool) Execute(ctx context.Context, call core.ToolCall, args map[string]any) (core.ToolResult, error) {
	return f.fn(ctx, call, args)
}

func TestDispatcherValidationWaitingInputAndUnknownEffect(t *testing.T) {
	ctx := context.Background()
	store := memstore.New()
	reg := NewRegistry(
		funcTool{
			spec: core.ToolSpec{
				Name:         "ask_user",
				Schema:       json.RawMessage(`{"type":"object","properties":{"q":{"type":"string"}},"required":["q"],"additionalProperties":false}`),
				Capabilities: core.ToolCapabilities{SuspendsRun: true, SubagentAllowed: false},
			},
			fn: func(_ context.Context, call core.ToolCall, args map[string]any) (core.ToolResult, error) {
				return core.ToolResult{}, &core.WaitingInputError{
					Interaction: core.PendingInteraction{
						CallID:          call.ID,
						ResponseEventID: call.ResponseEventID,
						Questions:       []core.Question{{ID: "q1", Prompt: args["q"].(string), Type: "text"}},
					},
				}
			},
		},
		funcTool{
			spec: core.ToolSpec{
				Name:   "boom",
				Schema: json.RawMessage(`{"type":"object"}`),
			},
			fn: func(_ context.Context, _ core.ToolCall, _ map[string]any) (core.ToolResult, error) {
				return core.ToolResult{}, errors.New("unexpected crash")
			},
		},
	)
	disp := &Dispatcher{Registry: reg, Store: store, SessionID: "s1", RunID: "r1"}

	// 1. WaitingInputError passes straight through without writing a ToolOutcome record.
	_, err := disp.DispatchAndRecord(ctx, core.ToolCall{
		ID:              "c1",
		Name:            "ask_user",
		Arguments:       `{"q":"continue?"}`,
		ResponseEventID: "resp1",
	})
	var waitErr *core.WaitingInputError
	if !errors.As(err, &waitErr) || waitErr.Interaction.CallID != "c1" {
		t.Fatalf("expected WaitingInputError, got %v", err)
	}
	hist, _ := store.LoadHistory(ctx, "s1")
	if len(hist) != 0 {
		t.Fatalf("expected no ToolOutcome appended on waiting_input, got %d", len(hist))
	}

	// 2. Invalid schema arguments produce recoverable failed ToolOutcome (nil returned).
	res, err := disp.DispatchAndRecord(ctx, core.ToolCall{
		ID:              "c2",
		Name:            "ask_user",
		Arguments:       `{}`,
		ResponseEventID: "resp1",
	})
	if err != nil {
		t.Fatalf("expected recoverable invalid_tool_input, got %v", err)
	}
	if res.Error != "invalid_tool_input" || res.Status != "failed" {
		t.Fatalf("unexpected returned ToolResult: %+v", res)
	}
	hist, _ = store.LoadHistory(ctx, "s1")
	if len(hist) != 1 || hist[0].ToolOutcome.Error != "invalid_tool_input" {
		t.Fatalf("unexpected history: %+v", hist)
	}

	// 3. Unclassified error triggers ErrUnknownEffect.
	_, err = disp.DispatchAndRecord(ctx, core.ToolCall{
		ID:              "c3",
		Name:            "boom",
		Arguments:       `{}`,
		ResponseEventID: "resp1",
	})
	if !errors.Is(err, core.ErrUnknownEffect) {
		t.Fatalf("expected ErrUnknownEffect, got %v", err)
	}
}

func TestDispatcherIntegrityAndReadOnlyErrorsHaveNoUnknownEffect(t *testing.T) {
	ctx := context.Background()
	store := memstore.New()
	reg := NewRegistry(
		funcTool{
			spec: core.ToolSpec{
				Name:         "read_integrity",
				Schema:       json.RawMessage(`{"type":"object"}`),
				Capabilities: core.ToolCapabilities{ReadOnly: true, SubagentAllowed: true},
			},
			fn: func(_ context.Context, _ core.ToolCall, _ map[string]any) (core.ToolResult, error) {
				return core.ToolResult{}, core.ErrIntegrity
			},
		},
		funcTool{
			spec: core.ToolSpec{
				Name:         "read_generic_err",
				Schema:       json.RawMessage(`{"type":"object"}`),
				Capabilities: core.ToolCapabilities{ReadOnly: true, SubagentAllowed: true},
			},
			fn: func(_ context.Context, _ core.ToolCall, _ map[string]any) (core.ToolResult, error) {
				return core.ToolResult{}, errors.New("read failed")
			},
		},
	)
	disp := &Dispatcher{Registry: reg, Store: store, SessionID: "s1", RunID: "r1"}

	res, err := disp.DispatchAndRecord(ctx, core.ToolCall{
		ID:              "c1",
		Name:            "read_integrity",
		Arguments:       `{}`,
		ResponseEventID: "resp1",
	})
	if err != nil {
		t.Fatalf("expected nil fatal err for core.ErrIntegrity, got %v", err)
	}
	if res.Error != "content_unavailable" || res.SideEffect != "none" {
		t.Fatalf("unexpected ToolResult for ErrIntegrity: %+v", res)
	}

	res, err = disp.DispatchAndRecord(ctx, core.ToolCall{
		ID:              "c2",
		Name:            "read_generic_err",
		Arguments:       `{}`,
		ResponseEventID: "resp1",
	})
	if err != nil {
		t.Fatalf("expected nil fatal err for ReadOnly tool error, got %v", err)
	}
	if res.Error != "tool_failed" || res.SideEffect != "none" {
		t.Fatalf("unexpected ToolResult for ReadOnly error: %+v", res)
	}
}
