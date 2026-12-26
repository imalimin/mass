package openai

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/imalimin/mass/pkg/harness/core"
)

func TestSanitizeMalformedHistoricalToolArgumentsOnWire(t *testing.T) {
	malformed := `{"path":"a.py","new_text":"normalise_artifact(\"/", x)"}`
	valid := `{"path":"b.py"}`

	nativeChat, _ := json.Marshal(map[string]any{
		"role":    "assistant",
		"content": "step",
		"tool_calls": []map[string]any{
			{"id": "c1", "type": "function", "function": map[string]any{"name": "edit_file", "arguments": malformed}},
			{"id": "c2", "type": "function", "function": map[string]any{"name": "read_file", "arguments": valid}},
		},
	})
	msgs, _, err := buildMessages(context.Background(), []core.Message{
		{Role: "assistant", Native: nativeChat},
		{Role: "assistant", ToolCalls: []core.ToolCall{{ID: "c3", Name: "edit_file", Arguments: malformed}}},
	}, nil)
	if err != nil {
		t.Fatalf("buildMessages failed: %v", err)
	}
	tcList := msgs[0].(map[string]any)["tool_calls"].([]any)
	if got := tcList[0].(map[string]any)["function"].(map[string]any)["arguments"]; got != "{}" {
		t.Fatalf("native malformed arguments = %v, want {}", got)
	}
	if got := tcList[1].(map[string]any)["function"].(map[string]any)["arguments"]; got != valid {
		t.Fatalf("native valid arguments = %v, want %s", got, valid)
	}
	tcPlain := msgs[1].(map[string]any)["tool_calls"].([]map[string]any)
	if got := tcPlain[0]["function"].(map[string]any)["arguments"]; got != "{}" {
		t.Fatalf("plain malformed arguments = %v, want {}", got)
	}

	nativeRespItem, _ := json.Marshal(map[string]any{
		"type":      "function_call",
		"call_id":   "c4",
		"name":      "edit_file",
		"arguments": malformed,
	})
	nativeResp, _ := json.Marshal(responsesNativeEnvelope{
		Protocol: "responses",
		Items:    []json.RawMessage{nativeRespItem},
	})
	_, input, _, err := buildResponsesInput(context.Background(), []core.Message{
		{Role: "assistant", Native: nativeResp},
		{Role: "assistant", ToolCalls: []core.ToolCall{{ID: "c5", Name: "edit_file", Arguments: malformed}}},
	}, nil)
	if err != nil {
		t.Fatalf("buildResponsesInput failed: %v", err)
	}
	if got := input[0].(map[string]any)["arguments"]; got != "{}" {
		t.Fatalf("responses native malformed arguments = %v, want {}", got)
	}
	if got := input[1].(map[string]any)["arguments"]; got != "{}" {
		t.Fatalf("responses plain malformed arguments = %v, want {}", got)
	}
}
