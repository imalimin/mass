package archive

import (
	"bytes"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/domain/storage"
	"github.com/imalimin/mass/internal/journal"
	"github.com/imalimin/mass/internal/resource/sessionlog"
	"github.com/imalimin/mass/internal/resource/trace"
)

func TestRehydrateFaithfullyRestoresToolResultsAndNativeMessages(t *testing.T) {
	sessionID := storage.NewShortID()
	spaceID := storage.NewShortID()
	actorID := uuid.NewString()
	run1 := storage.NewShortID()
	run2 := storage.NewShortID()
	now := time.Now().UTC().Truncate(time.Microsecond)

	encode := func(v any) json.RawMessage {
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}

	callID := uuid.NewString()
	step1EventID := uuid.NewString()
	step2EventID := uuid.NewString()
	nativeMsg1 := json.RawMessage(`{"role":"assistant","content":"","reasoning_content":"check file","tool_calls":[{"id":"wire-1","type":"function","function":{"name":"read_file","arguments":"{\"path\":\"a.txt\"}"}}],"extra":{"ark-reasoning-content":"check file"}}`)
	nativeMsg2 := json.RawMessage(`{"role":"assistant","content":"final answer","reasoning_content":"done","extra":{"ark-reasoning-content":"done"}}`)
	toolResult1 := json.RawMessage(`{"call_id":"` + callID + `","status":"completed","side_effect":"none","complete":true,"data":{"text":"hello"}}`)

	records := []json.RawMessage{
		encode(sessionlog.Created{
			Header:        sessionlog.Header{Seq: 1, Type: sessionlog.SessionCreated, Role: "system"},
			SchemaVersion: 1, SessionID: sessionID, SpaceID: spaceID, ActorID: actorID,
			AgentID: storage.NewShortID(), VersionID: uuid.NewString(), Title: sessionID,
			EventID: uuid.NewString(), CreatedAt: now,
		}),
		encode(sessionlog.Accepted{
			Header:     sessionlog.Header{Seq: 2, Type: sessionlog.RunAccepted, Role: "user", RunID: run1},
			AcceptedAt: now, ActorID: actorID, MessageID: uuid.NewString(), UserEventID: uuid.NewString(), EventID: uuid.NewString(),
			Message: sessionlog.Message{Text: "first turn"},
		}),
		encode(sessionlog.Step{
			Header: sessionlog.Header{Seq: 3, Type: sessionlog.ModelStep, Role: "assistant", RunID: run1},
			Step:   1, AttemptID: uuid.NewString(), Purpose: "task", StartedAt: now,
			StartID: uuid.NewString(), EventID: step1EventID, MessageID: uuid.NewString(), ProjectionEventID: uuid.NewString(),
			NativeMessage: nativeMsg1,
			Model: trace.Model{
				Status: "succeeded", FinishReason: "tool_calls", Text: "",
				ToolCalls: []run.NativeToolCall{{ID: "wire-1", Type: "function", Function: run.NativeFunctionCall{Name: "read_file", Arguments: `{"path":"a.txt"}`}}},
			},
			Tools: []sessionlog.Tool{{
				Role: "tool", ToolCallID: "wire-1", CallID: callID, Name: "read_file",
				Status: "completed", Result: toolResult1,
			}},
		}),
		encode(sessionlog.Step{
			Header: sessionlog.Header{Seq: 4, Type: sessionlog.ModelStep, Role: "assistant", RunID: run1},
			Step:   2, AttemptID: uuid.NewString(), Purpose: "task", StartedAt: now,
			StartID: uuid.NewString(), EventID: step2EventID, MessageID: uuid.NewString(), ProjectionEventID: uuid.NewString(),
			NativeMessage: nativeMsg2,
			Model: trace.Model{
				Status: "succeeded", FinishReason: "stop", Text: "final answer",
				ToolCalls: []run.NativeToolCall{},
			},
			Tools: []sessionlog.Tool{},
		}),
		encode(sessionlog.Finished{
			Header: sessionlog.Header{Seq: 5, Type: sessionlog.RunFinished, Role: "system", RunID: run1},
			Status: "succeeded", EventID: uuid.NewString(), FinishedAt: now,
		}),
		encode(sessionlog.Accepted{
			Header:     sessionlog.Header{Seq: 6, Type: sessionlog.RunAccepted, Role: "user", RunID: run2},
			AcceptedAt: now, ActorID: actorID, MessageID: uuid.NewString(), UserEventID: uuid.NewString(), EventID: uuid.NewString(),
			Message: sessionlog.Message{Text: "second turn"},
		}),
	}

	rt := &Runtime{Recorder: &trace.Recorder{}}
	restored := newConversation()
	if err := rt.rehydrate(restored, records); err != nil {
		t.Fatal(err)
	}

	// Cross-run tool result is faithfully restored from session.jsonl for Projector.ToolResult.
	if got := rt.ToolResult(run1, callID); !bytes.Equal(got, toolResult1) {
		t.Fatalf("ToolResult = %s, want %s", got, toolResult1)
	}

	// Step responses restore exact NativeMessage and keep message ToolCalls free of ArgumentsSHA256 (matching live gateway.go).
	var resp1, resp2 run.Reply
	for _, e := range restored.events {
		if e.Type != "model.response.completed" {
			continue
		}
		d := fromJSON[journal.ResponseData](e.Data)
		raw, err := rt.inlineBytes(spaceID, d.ContentID)
		if err != nil {
			t.Fatal(err)
		}
		if e.EventID == step1EventID {
			resp1 = fromJSON[run.Reply](raw)
		}
		if e.EventID == step2EventID {
			resp2 = fromJSON[run.Reply](raw)
		}
	}
	if !bytes.Equal(resp1.Message.Native, nativeMsg1) {
		t.Fatalf("step 1 Native = %s, want %s", resp1.Message.Native, nativeMsg1)
	}
	if len(resp1.Message.ToolCalls) != 1 || resp1.Message.ToolCalls[0].ID != callID || resp1.Message.ToolCalls[0].NativeID != "wire-1" || resp1.Message.ToolCalls[0].ArgumentsSHA256 != "" {
		t.Fatalf("unexpected step 1 message tool calls: %+v", resp1.Message.ToolCalls)
	}
	if !bytes.Equal(resp2.Message.Native, nativeMsg2) {
		t.Fatalf("step 2 Native = %s, want %s", resp2.Message.Native, nativeMsg2)
	}

	// Sanitized diagnostic endpoint omits native_message while raw session.jsonl retains it.
	diag, err := sessionlog.Diagnostic(records, run1)
	if err != nil {
		t.Fatal(err)
	}
	for _, raw := range diag {
		var row map[string]json.RawMessage
		if err := json.Unmarshal(raw, &row); err != nil {
			t.Fatal(err)
		}
		if _, exists := row["native_message"]; exists {
			t.Fatalf("diagnostic record leaked native_message: %s", raw)
		}
	}
}
