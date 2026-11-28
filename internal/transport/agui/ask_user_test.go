package agui

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/domain/storage"
	"github.com/imalimin/mass/internal/journal"
)

func TestMapProjectsWaitingInputAndAnsweredFlow(t *testing.T) {
	sessionID := storage.NewShortID()
	runID := storage.NewShortID()
	actorID := uuid.NewString()
	now := time.Now().UTC().Truncate(time.Microsecond)
	callID := "ask-call-1"
	respID := uuid.NewString()
	attemptID := uuid.NewString()
	msgID := uuid.NewString()

	mk := func(seq int64, kind string, data any) journal.Event {
		p := journal.New(actorID, kind, runID, data)
		p.OccurredAt = now
		if kind == "run.waiting" || kind == "run.finished" {
			p.Actor.Kind = "system"
		}
		return journal.Event{Proposed: p, SpaceID: storage.NewShortID(), SessionID: sessionID, Sequence: seq, RecordedAt: now}
	}

	interaction := run.PendingInteraction{
		CallID:          callID,
		ToolCallID:      "wire-ask-1",
		ResponseEventID: respID,
		Questions: []run.Question{{
			ID: "q1", Prompt: "目标环境？", Type: "single_select",
			Options:     []run.QuestionOption{{Label: "开发"}, {Label: "生产"}},
			AllowCustom: true, Required: true,
		}},
		PausedAt:  now,
		ExpiresAt: now.Add(2 * time.Hour),
	}

	cp := Checkpoint{SessionID: sessionID, Profile: Profile, Mapper: 1, Parser: 1}
	respEvt := mk(4, "model.response.completed", journal.ResponseData{
		AttemptID: attemptID, MessageID: msgID, ContentID: uuid.NewString(), FinishReason: "tool_calls",
		Calls: []run.Call{{ID: callID, NativeID: "wire-ask-1", Name: run.AskUserTool, Arguments: `{"questions":[]}`, ResponseEventID: respID}},
	})
	respEvt.EventID = respID

	pauseEvents := []journal.Event{
		mk(1, "run.created", journal.RunData{}),
		mk(2, "run.started", journal.StartData{}),
		mk(3, "model.attempt.started", journal.AttemptData{ID: attemptID, ProjectionEventID: uuid.NewString(), MessageID: msgID, Purpose: "task", Source: "ark"}),
		respEvt,
		mk(5, "run.waiting", journal.WaitingData{Interaction: interaction, StepsCompleted: 1}),
	}
	cp, frames, err := Map(cp, runID, pauseEvents)
	if err != nil {
		t.Fatalf("Map pause failed: %v", err)
	}
	if cp.Closed {
		t.Fatal("stream must stay open while waiting_input")
	}
	if cp.State.Status != "waiting_input" || cp.State.PendingInteraction == nil || cp.State.PendingInteraction.CallID != callID {
		t.Fatalf("unexpected waiting state: %+v", cp.State)
	}
	if len(cp.State.Tools) != 1 || cp.State.Tools[0].Status != "waiting_input" {
		t.Fatalf("expected ask_user tool status waiting_input, got %+v", cp.State.Tools)
	}
	sawInteractionFrame := false
	for _, f := range frames {
		var ev map[string]any
		if json.Unmarshal(f.JSON, &ev) == nil && ev["name"] == "mass.interaction.v1" {
			sawInteractionFrame = true
		}
	}
	if !sawInteractionFrame {
		t.Fatal("expected mass.interaction.v1 custom frame")
	}

	// Answer resumes stream and emits TOOL_CALL_RESULT + clears pending_interaction.
	resumeEvents := []journal.Event{
		mk(6, "interaction.answered", journal.AnsweredData{
			CallID: callID, ToolCallID: "wire-ask-1", Status: "answered",
			Answers: []run.InteractionAnswerItem{{QuestionID: "q1", Selected: []string{"生产"}}},
		}),
		mk(7, "run.started", journal.StartData{}),
		mk(8, "run.finished", journal.FinishData{Status: "succeeded"}),
	}
	cp, resumeFrames, err := Map(cp, runID, resumeEvents)
	if err != nil {
		t.Fatalf("Map resume failed: %v", err)
	}
	if !cp.Closed || cp.State.Status != "succeeded" || cp.State.PendingInteraction != nil {
		t.Fatalf("unexpected final state: closed=%v state=%+v", cp.Closed, cp.State)
	}
	if cp.State.Tools[0].Status != "completed" || cp.State.Tools[0].Result == "" {
		t.Fatalf("expected completed ask_user tool result, got %+v", cp.State.Tools[0])
	}
	sawToolResult := false
	for _, f := range resumeFrames {
		var ev map[string]any
		if json.Unmarshal(f.JSON, &ev) == nil && ev["type"] == "TOOL_CALL_RESULT" && ev["toolCallId"] == callID {
			sawToolResult = true
		}
	}
	if !sawToolResult {
		t.Fatal("expected TOOL_CALL_RESULT frame on interaction.answered")
	}
}
