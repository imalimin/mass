package archive

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/domain/storage"
	"github.com/imalimin/mass/internal/resource/sessionlog"
	"github.com/imalimin/mass/internal/resource/trace"
	"github.com/imalimin/mass/tests/fakes"
)

func TestRehydrateSubagentRecordsIsolatesMainEventsAndSumsUsage(t *testing.T) {
	sessionID := storage.NewShortID()
	spaceID := storage.NewShortID()
	actorID := uuid.NewString()
	runID := storage.NewShortID()
	subID := storage.NewShortID()
	now := time.Now().UTC().Truncate(time.Microsecond)

	encode := func(v any) json.RawMessage {
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}

	parentCallID := uuid.NewString()
	parentStep1EventID := uuid.NewString()
	parentStep2EventID := uuid.NewString()
	subStep1EventID := uuid.NewString()
	subStep1Result, _ := json.Marshal(run.ToolResult{
		CallID:     parentCallID,
		Status:     "completed",
		SideEffect: "none",
		Complete:   true,
		Data:       json.RawMessage(`{"subagent_id":"` + subID + `","mode":"read_only","status":"succeeded","summary":"ok","steps_used":1}`),
	})

	finalSubSeq := int64(4)
	finalParentSeq := int64(6)

	records := []json.RawMessage{
		encode(sessionlog.Created{
			Header:        sessionlog.Header{Seq: 1, Type: sessionlog.SessionCreated, Role: "system"},
			SchemaVersion: 1, SessionID: sessionID, SpaceID: spaceID, ActorID: actorID,
			AgentID: storage.NewShortID(), VersionID: uuid.NewString(), Title: sessionID,
			EventID: uuid.NewString(), CreatedAt: now,
		}),
		encode(sessionlog.Accepted{
			Header:     sessionlog.Header{Seq: 2, Type: sessionlog.RunAccepted, Role: "user", RunID: runID},
			AcceptedAt: now, ActorID: actorID, MessageID: uuid.NewString(), UserEventID: uuid.NewString(), EventID: uuid.NewString(),
			Message: sessionlog.Message{Text: "Run subagent"},
		}),
		encode(sessionlog.Step{
			Header: sessionlog.Header{Seq: 3, Type: sessionlog.ModelStep, Role: "assistant", RunID: runID},
			Step:   1, AttemptID: uuid.NewString(), Purpose: "task", StartedAt: now,
			StartID: uuid.NewString(), EventID: parentStep1EventID, MessageID: uuid.NewString(), ProjectionEventID: uuid.NewString(),
			Model: trace.Model{
				Status: "succeeded", FinishReason: "tool_calls",
				ToolCalls: []run.NativeToolCall{{ID: "tc-sub", Type: "function", Function: run.NativeFunctionCall{Name: run.SubagentTool, Arguments: `{"task":"inspect"}`}}},
				Usage:     &trace.Usage{InputTokens: 1000, OutputTokens: 100, InputCachedTokens: 200},
			},
			Tools: []sessionlog.Tool{{
				Role: "tool", ToolCallID: "tc-sub", CallID: parentCallID, Name: run.SubagentTool, Status: "completed", Result: subStep1Result,
			}},
		}),
		encode(sessionlog.Step{
			Header:       sessionlog.Header{Seq: 4, Type: sessionlog.ModelStep, Role: "assistant", RunID: runID},
			SubagentID:   subID,
			ParentCallID: parentCallID,
			Step:         1, AttemptID: uuid.NewString(), Purpose: "task", StartedAt: now,
			StartID: uuid.NewString(), EventID: subStep1EventID, MessageID: uuid.NewString(), ProjectionEventID: uuid.NewString(),
			Model: trace.Model{
				Status: "succeeded", FinishReason: "stop", Text: "subagent answer",
				ToolCalls: []run.NativeToolCall{},
				Usage:     &trace.Usage{InputTokens: 500, OutputTokens: 50, InputCachedTokens: 100},
			},
			Tools: []sessionlog.Tool{},
		}),
		encode(sessionlog.Subagent{
			Header:        sessionlog.Header{Seq: 5, Type: sessionlog.SubagentRun, Role: "system", RunID: runID},
			SubagentID:    subID,
			ParentCallID:  parentCallID,
			Depth:         1,
			SubagentRole:  "Explorer",
			Mode:          "read_only",
			Tools:         []string{"read_file", "glob", "grep"},
			Task:          "inspect",
			StartedAt:     now,
			FinishedAt:    now.Add(time.Second),
			DurationMS:    1000,
			Status:        "succeeded",
			SideEffect:    "none",
			StepsUsed:     1,
			FinalModelSeq: &finalSubSeq,
			Usage:         &trace.Usage{InputTokens: 500, OutputTokens: 50, InputCachedTokens: 100},
		}),
		encode(sessionlog.Step{
			Header: sessionlog.Header{Seq: 6, Type: sessionlog.ModelStep, Role: "assistant", RunID: runID},
			Step:   2, AttemptID: uuid.NewString(), Purpose: "task", StartedAt: now.Add(time.Second),
			StartID: uuid.NewString(), EventID: parentStep2EventID, MessageID: uuid.NewString(), ProjectionEventID: uuid.NewString(),
			Model: trace.Model{
				Status: "succeeded", FinishReason: "stop", Text: "parent final answer",
				ToolCalls: []run.NativeToolCall{},
				Usage:     &trace.Usage{InputTokens: 1200, OutputTokens: 80, InputCachedTokens: 400},
			},
			Tools: []sessionlog.Tool{},
		}),
		encode(sessionlog.Finished{
			Header:        sessionlog.Header{Seq: 7, Type: sessionlog.RunFinished, Role: "system", RunID: runID},
			Status:        "succeeded",
			EventID:       uuid.NewString(),
			StartedAt:     &now,
			FinishedAt:    now.Add(2 * time.Second),
			FinalModelSeq: &finalParentSeq,
		}),
	}

	// Verify sessionlog.Store.Save validates the new subagent_run header and reads back cleanly.
	store := &sessionlog.Store{Root: t.TempDir(), Prefix: "test", Blobs: fakes.NewBlobs()}
	var anyRecords []any
	for _, r := range records {
		anyRecords = append(anyRecords, r)
	}
	if err := store.Save(t.Context(), spaceID, sessionID, nil, anyRecords...); err != nil {
		t.Fatalf("sessionlog.Save rejected subagent records: %v", err)
	}
	loaded, err := store.Read(t.Context(), spaceID, sessionID)
	if err != nil || len(loaded) != len(records) {
		t.Fatalf("sessionlog.Read failed: len=%d err=%v", len(loaded), err)
	}

	// Verify Diagnostic returns all records for the run including subagent_run and child model_step.
	diag, err := sessionlog.Diagnostic(loaded, runID)
	if err != nil || len(diag) != 6 {
		t.Fatalf("Diagnostic expected 6 run records (run_accepted..run_finished), got %d err=%v", len(diag), err)
	}

	// Verify rehydrate keeps parent s.events completely isolated from child model_step events,
	// while summing subagent usage into run.View.Usage.
	rt := &Runtime{Log: store, Recorder: &trace.Recorder{}}
	conv := newConversation()
	if err := rt.rehydrate(conv, loaded); err != nil {
		t.Fatalf("rehydrate failed: %v", err)
	}
	for _, ev := range conv.events {
		if ev.EventID == subStep1EventID {
			t.Fatal("subagent model_step leaked into parent conversation events")
		}
	}
	v, err := view(conv, runID)
	if err != nil {
		t.Fatal(err)
	}
	if v.Usage.Input == nil || *v.Usage.Input != 2700 || v.Usage.Output == nil || *v.Usage.Output != 230 || v.Usage.CacheRead == nil || *v.Usage.CacheRead != 700 {
		t.Fatalf("expected rolled-up usage (2700/230/700), got %+v", v.Usage)
	}
}
