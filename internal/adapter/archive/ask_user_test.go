package archive

import (
	"bytes"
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

func TestRehydrateWaitingAndAnsweredPreservesToolResultAndStepCount(t *testing.T) {
	sessionID := storage.NewShortID()
	spaceID := storage.NewShortID()
	actorID := uuid.NewString()
	runID := storage.NewShortID()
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
	interaction := run.PendingInteraction{
		CallID:          callID,
		ToolCallID:      "wire-ask-1",
		ResponseEventID: step1EventID,
		Questions: []run.Question{{
			ID: "q1", Prompt: "目标环境？", Type: "single_select",
			Options: []run.QuestionOption{{Label: "开发"}, {Label: "生产"}}, AllowCustom: true, Required: true,
		}},
		PausedAt:  now,
		ExpiresAt: now.Add(2 * time.Hour),
	}
	answerResult, _ := json.Marshal(run.BuildInteractionToolResult(callID, "answered", []run.InteractionAnswerItem{
		{QuestionID: "q1", Selected: []string{"生产"}},
	}, ""))

	records := []json.RawMessage{
		encode(sessionlog.Created{
			Header:        sessionlog.Header{Seq: 1, Type: sessionlog.SessionCreated, Role: "system"},
			SchemaVersion: 1, SessionID: sessionID, SpaceID: spaceID, ActorID: actorID,
			AgentID: storage.NewShortID(), VersionID: uuid.NewString(), Title: sessionID,
			EventID: uuid.NewString(), Interactive: true, InteractionTimeoutSeconds: 7200, CreatedAt: now,
		}),
		encode(sessionlog.Accepted{
			Header:     sessionlog.Header{Seq: 2, Type: sessionlog.RunAccepted, Role: "user", RunID: runID},
			AcceptedAt: now, ActorID: actorID, MessageID: uuid.NewString(), UserEventID: uuid.NewString(), EventID: uuid.NewString(),
			Interactive: true, InteractionTimeoutSeconds: 7200,
			Message: sessionlog.Message{Text: "帮我部署"},
		}),
		encode(sessionlog.Step{
			Header: sessionlog.Header{Seq: 3, Type: sessionlog.ModelStep, Role: "assistant", RunID: runID},
			Step:   1, AttemptID: uuid.NewString(), Purpose: "task", StartedAt: now,
			StartID: uuid.NewString(), EventID: step1EventID, MessageID: uuid.NewString(), ProjectionEventID: uuid.NewString(),
			Model: trace.Model{
				Status: "succeeded", FinishReason: "tool_calls",
				ToolCalls: []run.NativeToolCall{{ID: "wire-ask-1", Type: "function", Function: run.NativeFunctionCall{Name: run.AskUserTool, Arguments: `{"questions":[]}`}}},
			},
			Tools: []sessionlog.Tool{{
				Role: "tool", ToolCallID: "wire-ask-1", CallID: callID, Name: run.AskUserTool, Status: "waiting_input",
			}},
		}),
		encode(sessionlog.Waiting{
			Header:         sessionlog.Header{Seq: 4, Type: sessionlog.RunWaiting, Role: "system", RunID: runID},
			EventID:        uuid.NewString(),
			CallID:         callID,
			StepsCompleted: 1,
			Interaction:    interaction,
		}),
	}

	// Rehydrate at waiting_input checkpoint (cold restart while waiting).
	rt := &Runtime{
		Log:      &sessionlog.Store{Prefix: "test", Blobs: fakes.NewBlobs()},
		Recorder: &trace.Recorder{},
	}
	paused := newConversation()
	if err := rt.rehydrate(paused, records); err != nil {
		t.Fatalf("rehydrate waiting failed: %v", err)
	}
	if !paused.session.Interactive || paused.session.InteractionTimeoutSeconds != 7200 {
		t.Fatalf("session interactive flags not restored: %+v", paused.session)
	}
	st := paused.runs[runID]
	if st == nil || st.view.Status != "waiting_input" || st.view.PendingInteraction == nil || st.view.PendingInteraction.CallID != callID || st.view.StepsCompleted != 1 {
		t.Fatalf("unexpected paused state: %+v", st)
	}
	if len(rt.ToolResult(runID, callID)) != 0 {
		t.Fatalf("unanswered ask_user should have empty tool result, got %s", rt.ToolResult(runID, callID))
	}

	// Append answered record and rehydrate again -> backfills exact ToolResult and resets to queued.
	records = append(records, encode(sessionlog.Answered{
		Header:        sessionlog.Header{Seq: 5, Type: sessionlog.InteractionAnswered, Role: "user", RunID: runID},
		EventID:       uuid.NewString(),
		AnsweredAt:    now.Add(time.Minute),
		RequestKey:    "ans-key-1",
		RequestDigest: "digest-1",
		ActorID:       actorID,
		CallID:        callID,
		ToolCallID:    "wire-ask-1",
		Status:        "answered",
		Answers:       []run.InteractionAnswerItem{{QuestionID: "q1", Selected: []string{"生产"}}},
		Result:        answerResult,
	}))
	rt2 := &Runtime{Recorder: &trace.Recorder{}}
	resumed := newConversation()
	if err := rt2.rehydrate(resumed, records); err != nil {
		t.Fatalf("rehydrate answered failed: %v", err)
	}
	st2 := resumed.runs[runID]
	if st2.view.Status != "queued" || st2.view.PendingInteraction != nil || st2.view.StepsCompleted != 1 {
		t.Fatalf("unexpected resumed state: %+v", st2.view)
	}
	if st2.answered["ans-key-1"] != "digest-1" {
		t.Fatalf("idempotency key not restored: %v", st2.answered)
	}
	if got := rt2.ToolResult(runID, callID); !bytes.Equal(got, answerResult) {
		t.Fatalf("backfilled ToolResult mismatch:\ngot:  %s\nwant: %s", got, answerResult)
	}

	// Verify Diagnostic strips request_key/request_digest and workspace_snapshot.
	diag, err := sessionlog.Diagnostic(records, runID)
	if err != nil {
		t.Fatalf("Diagnostic failed: %v", err)
	}
	for _, raw := range diag {
		var m map[string]any
		_ = json.Unmarshal(raw, &m)
		if m["type"] == sessionlog.InteractionAnswered {
			if _, ok := m["request_key"]; ok {
				t.Fatal("Diagnostic leaked request_key on interaction_answered")
			}
		}
		if m["type"] == sessionlog.RunWaiting {
			if _, ok := m["workspace_snapshot"]; ok {
				t.Fatal("Diagnostic leaked workspace_snapshot on run_waiting")
			}
			if _, ok := m["workspace_snapshot_committed"]; !ok {
				t.Fatal("Diagnostic missing workspace_snapshot_committed on run_waiting")
			}
		}
	}
}

func TestValidateInteractionAnswers(t *testing.T) {
	questions := []run.Question{
		{
			ID: "q1", Prompt: "环境", Type: "single_select",
			Options: []run.QuestionOption{{Label: "开发"}, {Label: "生产"}}, AllowCustom: true, Required: true,
		},
		{
			ID: "q2", Prompt: "功能", Type: "multi_select",
			Options: []run.QuestionOption{{Label: "日志"}, {Label: "监控"}}, AllowCustom: false, Required: false,
		},
		{
			ID: "q3", Prompt: "域名", Type: "text", Required: true,
		},
	}

	// Valid structured answers including custom_text for q1.
	got, err := validateInteractionAnswers(questions, []run.InteractionAnswerItem{
		{QuestionID: "q1", CustomText: "预发环境"},
		{QuestionID: "q2", Selected: []string{"日志", "监控"}},
		{QuestionID: "q3", Text: "api.example.com"},
	}, "")
	if err != nil || len(got) != 3 {
		t.Fatalf("expected valid answers, got %v err=%v", got, err)
	}

	// Valid freeform note (chat composer reply) without structured answers.
	if _, err := validateInteractionAnswers(questions, nil, "先按生产环境 api.example.com 部署"); err != nil {
		t.Fatalf("expected freeform note accepted, got %v", err)
	}

	// Reject empty answers + empty note.
	if _, err := validateInteractionAnswers(questions, nil, ""); err == nil {
		t.Fatal("expected error for empty answers and empty note")
	}

	// Reject custom_text when allow_custom=false.
	if _, err := validateInteractionAnswers(questions, []run.InteractionAnswerItem{
		{QuestionID: "q1", Selected: []string{"生产"}},
		{QuestionID: "q2", CustomText: "不允许自定义"},
		{QuestionID: "q3", Text: "a.com"},
	}, ""); err == nil {
		t.Fatal("expected error when allow_custom=false")
	}

	// Reject missing required question when note is empty.
	if _, err := validateInteractionAnswers(questions, []run.InteractionAnswerItem{
		{QuestionID: "q1", Selected: []string{"生产"}},
	}, ""); err == nil {
		t.Fatal("expected error when required q3 missing")
	}

	// Reject unknown option label.
	if _, err := validateInteractionAnswers(questions, []run.InteractionAnswerItem{
		{QuestionID: "q1", Selected: []string{"不存在"}},
		{QuestionID: "q3", Text: "a.com"},
	}, ""); err == nil {
		t.Fatal("expected error for unknown option label")
	}
}

func TestSnapshotEventDoesNotConfuseWaitSnapshotWithFinalSnapshot(t *testing.T) {
	sessionID := storage.NewShortID()
	spaceID := storage.NewShortID()
	actorID := uuid.NewString()
	runID := storage.NewShortID()
	callID := uuid.NewString()
	now := time.Now().UTC().Truncate(time.Microsecond)

	waitSnapID := stable(runID, "snapshot:wait:"+callID)
	waitEventID := stable(runID, "snapshot.event:wait:"+callID)
	finalSnapID := stable(runID, "snapshot")
	finalEventID := stable(runID, "snapshot.event")

	encode := func(v any) json.RawMessage {
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}

	records := []json.RawMessage{
		encode(sessionlog.Created{
			Header:        sessionlog.Header{Seq: 1, Type: sessionlog.SessionCreated, Role: "system"},
			SchemaVersion: 1, SessionID: sessionID, SpaceID: spaceID, ActorID: actorID,
			AgentID: storage.NewShortID(), VersionID: uuid.NewString(), Title: sessionID,
			EventID: uuid.NewString(), Interactive: true, InteractionTimeoutSeconds: 7200, CreatedAt: now,
		}),
		encode(sessionlog.Accepted{
			Header:     sessionlog.Header{Seq: 2, Type: sessionlog.RunAccepted, Role: "user", RunID: runID},
			AcceptedAt: now, ActorID: actorID, MessageID: uuid.NewString(), UserEventID: uuid.NewString(), EventID: uuid.NewString(),
			Interactive: true, InteractionTimeoutSeconds: 7200,
			Message: sessionlog.Message{Text: "run with ask_user"},
		}),
		encode(sessionlog.Waiting{
			Header:         sessionlog.Header{Seq: 3, Type: sessionlog.RunWaiting, Role: "system", RunID: runID},
			EventID:        uuid.NewString(),
			CallID:         callID,
			StepsCompleted: 1,
			Interaction: run.PendingInteraction{
				CallID: callID, ToolCallID: "wire-ask-1", ResponseEventID: uuid.NewString(),
				PausedAt: now, ExpiresAt: now.Add(time.Hour),
			},
			WorkspaceSnapshot: &sessionlog.WorkspaceSnapshot{
				ID:            waitSnapID,
				ArchiveSHA256: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
				ArchiveSize:   128,
				Manifest:      storage.Manifest{FormatVersion: 1},
			},
		}),
	}

	rt := &Runtime{
		Log:      &sessionlog.Store{Prefix: "test", Blobs: fakes.NewBlobs()},
		Recorder: &trace.Recorder{},
	}
	conv := newConversation()
	if err := rt.rehydrate(conv, records); err != nil {
		t.Fatalf("rehydrate failed: %v", err)
	}

	// Wait snapshot must be found by its own wait event ID.
	gotWait, found, err := snapshotEvent(conv, waitEventID)
	if err != nil || !found || gotWait.ID != waitSnapID {
		t.Fatalf("expected wait snapshot %s, got id=%q found=%v err=%v", waitSnapID, gotWait.ID, found, err)
	}

	// Final snapshot lookup before terminal save must NOT match the wait snapshot.
	gotFinal, found, err := snapshotEvent(conv, finalEventID)
	if err != nil || found {
		t.Fatalf("final snapshot lookup unexpectedly matched %+v (found=%v err=%v)", gotFinal, found, err)
	}

	// Once the terminal snapshot exists in s.snapshots, final lookup must return it.
	conv.snapshots[finalSnapID] = storage.Snapshot{
		ID:             finalSnapID,
		SpaceID:        spaceID,
		SessionID:      sessionID,
		SourceRunID:    runID,
		BaseSnapshotID: waitSnapID,
		ObjectID:       stable(runID, "archive"),
		ManifestRef:    stable(runID, "manifest"),
	}
	gotFinal, found, err = snapshotEvent(conv, finalEventID)
	if err != nil || !found || gotFinal.ID != finalSnapID {
		t.Fatalf("expected final snapshot %s, got id=%q found=%v err=%v", finalSnapID, gotFinal.ID, found, err)
	}
}
