package context

import (
	gocontext "context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/imalimin/mass/pkg/harness/core"
)

func TestResponsesNativeReasoningStripAndWireBytes(t *testing.T) {
	nativeRaw := json.RawMessage(`{
		"protocol": "responses",
		"items": [
			{"type": "reasoning", "id": "rs_1", "summary": [{"type": "summary_text", "text": "deep reasoning step"}], "encrypted_content": "enc_secret_payload_12345"},
			{"type": "message", "role": "assistant", "content": [{"type": "output_text", "text": "checking now"}]},
			{"type": "function_call", "call_id": "call_1", "name": "read_file", "arguments": "{\"path\":\"main.go\"}"}
		]
	}`)

	if got := extractNativeReasoning(nativeRaw); !strings.Contains(got, "deep reasoning step") || !strings.Contains(got, "enc_secret_payload_12345") {
		t.Fatalf("expected extractNativeReasoning to include summary and encrypted_content, got %q", got)
	}

	stripped, changed := stripNativeReasoning(nativeRaw)
	if !changed {
		t.Fatal("expected stripNativeReasoning to report changed=true")
	}
	if strings.Contains(string(stripped), "enc_secret_payload_12345") || strings.Contains(string(stripped), `"type":"reasoning"`) {
		t.Fatalf("reasoning item was not stripped: %s", stripped)
	}
	if !strings.Contains(string(stripped), `"type":"function_call"`) || !strings.Contains(string(stripped), `"checking now"`) {
		t.Fatalf("non-reasoning items were unexpectedly lost: %s", stripped)
	}

	// Verify Projector preserves intra-turn reasoning and strips cross-turn reasoning.
	records := []core.Record{
		{
			Sequence: 1, EventID: "u1", RunID: "run-1", Kind: core.RecordUserTurn,
			UserTurn: &core.UserTurnRecord{Text: "first turn"},
		},
		{
			Sequence: 2, EventID: "a1", RunID: "run-1", Kind: core.RecordAssistantStep,
			AssistantStep: &core.AssistantStepRecord{
				Step: 1, Status: "succeeded",
				Message: core.Message{Role: "assistant", Content: "checking now", Native: nativeRaw},
			},
		},
		{
			Sequence: 3, EventID: "u2", RunID: "run-2", Kind: core.RecordUserTurn,
			UserTurn: &core.UserTurnRecord{Text: "second turn"},
		},
	}

	proj := &Projector{}
	// Run 2 with default CrossTurnStrip strips run-1's reasoning item.
	prepared, err := proj.Project(gocontext.Background(), core.RunRequest{
		RunID:        "run-2",
		SystemPrompt: "sys",
		Model:        core.ModelConfig{ModelID: "gpt-5", ContextWindow: 128000, MaxOutputTokens: 4096},
		Budget:       core.BudgetConfig{MaxInputTokens: 100000},
	}, records, nil)
	if err != nil {
		t.Fatalf("Project cross-turn: %v", err)
	}
	foundAssistant := false
	for _, m := range prepared.Messages {
		if m.Role == "assistant" {
			foundAssistant = true
			if strings.Contains(string(m.Native), "enc_secret_payload_12345") {
				t.Fatalf("cross-turn reasoning should be stripped, got %s", m.Native)
			}
		}
	}
	if !foundAssistant {
		t.Fatal("expected assistant message in projected context")
	}

	// Run 1 intra-turn preserves reasoning item with encrypted_content.
	preparedIntra, err := proj.Project(gocontext.Background(), core.RunRequest{
		RunID:        "run-1",
		SystemPrompt: "sys",
		Model:        core.ModelConfig{ModelID: "gpt-5", ContextWindow: 128000, MaxOutputTokens: 4096},
		Budget:       core.BudgetConfig{MaxInputTokens: 100000},
	}, records[:2], nil)
	if err != nil {
		t.Fatalf("Project intra-turn: %v", err)
	}
	foundIntra := false
	for _, m := range preparedIntra.Messages {
		if m.Role == "assistant" && strings.Contains(string(m.Native), "enc_secret_payload_12345") {
			foundIntra = true
		}
	}
	if !foundIntra {
		t.Fatalf("intra-turn encrypted reasoning should be preserved, got %+v", preparedIntra.Messages)
	}
}
