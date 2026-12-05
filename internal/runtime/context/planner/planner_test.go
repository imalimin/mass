package planner_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/domain/storage"
	"github.com/imalimin/mass/internal/journal"
	"github.com/imalimin/mass/internal/resource"
	"github.com/imalimin/mass/internal/runtime/context/planner"
	"github.com/imalimin/mass/internal/runtime/context/projector"
	"github.com/imalimin/mass/tests/fakes"
)

type memRepo struct {
	objects map[string]storage.Object
	events  []journal.Event
}

func (m *memRepo) BeginObject(_ context.Context, _ string, o storage.Object) (storage.Object, error) {
	m.objects[o.ID] = o
	return o, nil
}
func (m *memRepo) ReadyObject(_ context.Context, _ string, o storage.Object) error {
	o.State = "ready"
	m.objects[o.ID] = o
	return nil
}
func (m *memRepo) Object(_ context.Context, _, space, id string, _ bool) (storage.Object, error) {
	o, ok := m.objects[id]
	if !ok || o.SpaceID != space {
		return o, storage.ErrIntegrity
	}
	return o, nil
}
func (m *memRepo) AppendEvents(_ context.Context, _ string, b journal.Batch) ([]journal.Event, error) {
	out := make([]journal.Event, 0, len(b.Events))
	for _, p := range b.Events {
		e := journal.Event{Proposed: p, SpaceID: b.SpaceID, SessionID: b.SessionID, Sequence: int64(len(m.events) + 1)}
		m.events = append(m.events, e)
		out = append(out, e)
	}
	return out, nil
}
func (m *memRepo) ReadEvents(_ context.Context, _, _, _ string, after int64, through *int64, limit int) (journal.Page, error) {
	var items []journal.Event
	var maxSeq int64
	for _, e := range m.events {
		maxSeq = e.Sequence
	}
	bound := maxSeq
	if through != nil && *through < bound {
		bound = *through
	}
	hasMore := false
	for _, e := range m.events {
		if e.Sequence <= after || e.Sequence > bound {
			continue
		}
		if limit > 0 && len(items) >= limit {
			hasMore = true
			break
		}
		items = append(items, e)
	}
	next := after
	if len(items) > 0 {
		next = items[len(items)-1].Sequence
	}
	return journal.Page{Events: items, Through: bound, Next: next, HasMore: hasMore}, nil
}

type staticTools struct{ specs []run.ToolSpec }

func (s staticTools) Describe([]run.ToolSpec) ([]run.ToolSpec, error) { return s.specs, nil }

type mockSummaryModel struct {
	repo    *memRepo
	content *resource.ContentStore
	calls   []run.Prepared
	respond func(idx int, p run.Prepared) (run.Reply, error)
}

func (m *mockSummaryModel) Call(ctx context.Context, s run.Snapshot, p run.Prepared) (run.Reply, error) {
	idx := len(m.calls)
	m.calls = append(m.calls, p)
	attemptID := uuid.NewString()
	msgID := uuid.NewString()
	startEv := journal.New(s.ActorID, "model.attempt.started", s.ID, journal.AttemptData{
		ID: attemptID, ProjectionEventID: p.EventID, MessageID: msgID, Purpose: p.Spec.Purpose, Source: "fake",
	})
	if _, err := resource.AppendRun(ctx, &journal.Journal{Repo: m.repo}, s, startEv); err != nil {
		return run.Reply{}, err
	}
	reply, err := m.respond(idx, p)
	if err != nil {
		failCode := "model_failed"
		if errors.Is(err, run.ErrOverflow) {
			failCode = "context_overflow"
		}
		failEv := journal.New(s.ActorID, "model.attempt.failed", s.ID, journal.AttemptFailedData{
			AttemptID: attemptID, MessageID: msgID, Error: failCode,
		})
		_, _ = resource.AppendRun(ctx, &journal.Journal{Repo: m.repo}, s, failEv)
		return run.Reply{}, err
	}
	reply.MessageID = msgID
	reply.ResponseEventID = uuid.NewString()
	raw, _ := json.Marshal(reply)
	obj, err := m.content.Put(ctx, s.ActorID, s.SpaceID, uuid.NewString(), "model.response", "application/json", bytes.NewReader(raw))
	if err != nil {
		return run.Reply{}, err
	}
	respEv := journal.New(s.ActorID, "model.response.completed", s.ID, journal.ResponseData{
		AttemptID: attemptID, MessageID: msgID, ContentID: obj.ID, FinishReason: reply.FinishReason, Usage: reply.Usage, Calls: reply.Message.ToolCalls,
	}, storage.Ref{Role: "response", ObjectID: obj.ID, SHA256: obj.SHA256})
	respEv.EventID = reply.ResponseEventID
	if _, err := resource.AppendRun(ctx, &journal.Journal{Repo: m.repo}, s, respEv); err != nil {
		return run.Reply{}, err
	}
	return reply, nil
}

func setupPlannerRig(t *testing.T, maxInput int, turns []string) (*planner.Planner, *memRepo, *resource.ContentStore, *mockSummaryModel, run.Snapshot, []run.ToolSpec) {
	t.Helper()
	ctx := context.Background()
	repo := &memRepo{objects: map[string]storage.Object{}}
	content := &resource.ContentStore{Repo: repo, Blobs: fakes.NewBlobs(), Prefix: "test/", MaxBytes: 32 << 20}
	j := &journal.Journal{Repo: repo}
	spaceID := storage.NewShortID()
	sessionID := storage.NewShortID()
	actorID := uuid.NewString()
	tools := []run.ToolSpec{{Name: "read_file", Version: "1", Description: "Read file", Schema: json.RawMessage(`{"type":"object"}`)}}
	def := run.Definition{
		Platform: "platform prompt", Instructions: "agent instructions",
		Compression: "summary", MaxInputTokens: maxInput, OutputTokens: 256,
		Model: run.ModelConfig{ModelID: "deepseek-flash", ContextWindow: maxInput + 256},
		Tools: tools,
	}
	defRaw, _ := json.Marshal(def)
	defObj, err := content.Put(ctx, actorID, spaceID, uuid.NewString(), "session.definition", "application/json", bytes.NewReader(defRaw))
	if err != nil {
		t.Fatal(err)
	}
	defRef := storage.Ref{Role: "definition", ObjectID: defObj.ID, SHA256: defObj.SHA256}
	appendEv := func(runID, kind string, data any, refs ...storage.Ref) journal.Event {
		ev := journal.New(actorID, kind, runID, data, refs...)
		out, err := repo.AppendEvents(ctx, actorID, journal.Batch{Request: journal.Request{SpaceID: spaceID, SessionID: sessionID, Events: []journal.Proposed{ev}}})
		if err != nil {
			t.Fatal(err)
		}
		return out[0]
	}
	appendEv("", "session.created", journal.SessionData{DefinitionRef: &defRef, DefinitionID: storage.NewShortID(), VersionID: uuid.NewString()}, defRef)

	var lastSnap run.Snapshot
	for idx, text := range turns {
		runID := storage.NewShortID()
		uObj, err := content.Put(ctx, actorID, spaceID, uuid.NewString(), "user.message", "text/plain", strings.NewReader(text))
		if err != nil {
			t.Fatal(err)
		}
		uRef := storage.Ref{Role: "user", ObjectID: uObj.ID, SHA256: uObj.SHA256}
		uEv := appendEv("", "user.message.accepted", journal.UserMessageData{ID: uuid.NewString(), ContentID: uObj.ID}, uRef)
		snap := run.Snapshot{ID: runID, ActorID: actorID, SpaceID: spaceID, SessionID: sessionID, UserEventID: uEv.EventID, DefinitionRef: defRef, Definition: def, Profile: "mass-agui-v1", MapperVersion: 1, ParserVersion: 1}
		appendEv(runID, "run.created", journal.RunData{Snapshot: &snap})
		lastSnap = snap
		if idx < len(turns)-1 {
			attID := uuid.NewString()
			msgID := uuid.NewString()
			appendEv(runID, "model.attempt.started", journal.AttemptData{ID: attID, ProjectionEventID: uuid.NewString(), MessageID: msgID, Purpose: "task", Source: "fake"})
			rep := run.Reply{Message: run.Message{Role: "assistant", Content: "reply " + strings.Repeat("r", 400)}, FinishReason: "stop"}
			rRaw, _ := json.Marshal(rep)
			rObj, _ := content.Put(ctx, actorID, spaceID, uuid.NewString(), "model.response", "application/json", bytes.NewReader(rRaw))
			rRef := storage.Ref{Role: "response", ObjectID: rObj.ID, SHA256: rObj.SHA256}
			appendEv(runID, "model.response.completed", journal.ResponseData{AttemptID: attID, MessageID: msgID, ContentID: rObj.ID, FinishReason: "stop"}, rRef)
			appendEv(runID, "run.finished", journal.FinishData{Status: "succeeded"})
		}
	}
	model := &mockSummaryModel{repo: repo, content: content}
	pl := &planner.Planner{
		Journal:   j,
		Content:   content,
		Projector: &projector.Projector{Content: content},
		Tools:     staticTools{specs: tools},
		Model:     model,
	}
	return pl, repo, content, model, lastSnap, tools
}

func TestPrefixReusingSummaryPreservesTaskPrefixAndTools(t *testing.T) {
	turns := []string{
		"turn-1 " + strings.Repeat("a", 1800),
		"turn-2 " + strings.Repeat("b", 1800),
		"turn-3 " + strings.Repeat("c", 1800),
		"turn-4 current short question",
	}
	pl, _, _, model, snap, tools := setupPlannerRig(t, 7000, turns)
	model.respond = func(_ int, p run.Prepared) (run.Reply, error) {
		return run.Reply{Message: run.Message{Role: "assistant", Content: "concise summary of turns 1-3"}, FinishReason: "stop"}, nil
	}

	compacted, err := pl.Prepare(context.Background(), snap)
	if err != nil {
		t.Fatalf("Prepare failed: %v", err)
	}
	if len(model.calls) != 1 {
		t.Fatalf("expected 1 summary call, got %d", len(model.calls))
	}
	sumReq := model.calls[0]
	if sumReq.Spec.Purpose != "summary" {
		t.Fatalf("purpose = %q, want summary", sumReq.Spec.Purpose)
	}
	// Prefix-cache contract: exact same System prompt and exact same Tools list!
	if sumReq.Messages[0].Role != "system" || sumReq.Messages[0].Content != compacted.Messages[0].Content {
		t.Fatalf("summary system prompt diverged from task system prompt:\nsum:  %q\ntask: %q", sumReq.Messages[0].Content, compacted.Messages[0].Content)
	}
	if len(sumReq.Tools) != len(tools) || sumReq.Tools[0].Name != tools[0].Name {
		t.Fatalf("summary tools = %+v, want %+v", sumReq.Tools, tools)
	}
	// Historical messages are kept verbatim (not JSON-marshaled into a single string), followed by SummaryPrompt.
	if sumReq.Messages[1].Role != "user" || !strings.HasPrefix(sumReq.Messages[1].Content, "turn-1 ") {
		t.Fatalf("expected verbatim turn-1 message at index 1, got %+v", sumReq.Messages[1])
	}
	lastMsg := sumReq.Messages[len(sumReq.Messages)-1]
	if lastMsg.Role != "user" || lastMsg.Content != planner.SummaryPrompt {
		t.Fatalf("expected SummaryPrompt as tail user message, got %+v", lastMsg)
	}
	for _, heading := range []string{
		"## Primary Request and Intent",
		"## Key Technical Concepts",
		"## Files and Code",
		"## Errors and Fixes",
		"## Pending Jobs",
		"## Critical Context",
		"## Visual Context",
	} {
		if !strings.Contains(lastMsg.Content, heading) {
			t.Fatalf("SummaryPrompt missing section heading %q", heading)
		}
	}
	if compacted.Spec.Epoch != 2 || compacted.Spec.PrefixChangeReason != "history_compressed" || compacted.Spec.SummaryRef == nil {
		t.Fatalf("expected Epoch 2 compacted projection, got %+v", compacted.Spec)
	}
}

func TestForceCompactBypasses85PercentAndRecoversSummaryOverflowBySteppingBackCut(t *testing.T) {
	// Budget is huge (50000), so normal Prepare does NOT trigger 85% compaction.
	// Simulate upstream returning context_overflow on task, then also returning context_overflow
	// on the first summary attempt (forcing cut to step back 1 turn and succeed on attempt 2).
	turns := []string{
		"turn-1 " + strings.Repeat("a", 1500),
		"turn-2 " + strings.Repeat("b", 1500),
		"turn-3 " + strings.Repeat("c", 1500),
		"turn-4 current request",
	}
	pl, _, _, model, snap, _ := setupPlannerRig(t, 50000, turns)

	initial, err := pl.Prepare(context.Background(), snap)
	if err != nil {
		t.Fatalf("initial Prepare failed: %v", err)
	}
	if len(model.calls) != 0 || initial.Spec.Epoch != 1 {
		t.Fatalf("expected no proactive compaction under 85%% budget: calls=%d epoch=%d", len(model.calls), initial.Spec.Epoch)
	}

	model.respond = func(idx int, p run.Prepared) (run.Reply, error) {
		if idx == 0 {
			// First summary attempt overflows upstream -> Planner must step cut back 1 turn.
			return run.Reply{}, run.ErrOverflow
		}
		return run.Reply{Message: run.Message{Role: "assistant", Content: "summary of turns 1-2"}, FinishReason: "stop"}, nil
	}

	compacted, err := pl.ForceCompact(context.Background(), snap, initial)
	if err != nil {
		t.Fatalf("ForceCompact failed: %v", err)
	}
	if len(model.calls) != 2 {
		t.Fatalf("expected 2 summary calls (1 overflow + 1 stepped-back retry), got %d", len(model.calls))
	}
	if len(model.calls[1].Messages) >= len(model.calls[0].Messages) {
		t.Fatalf("second summary attempt did not step cut back: first=%d msgs, second=%d msgs", len(model.calls[0].Messages), len(model.calls[1].Messages))
	}
	if model.calls[1].Spec.Through <= model.calls[0].Spec.Through {
		t.Fatalf("second summary attempt did not advance through_sequence: first=%d second=%d", model.calls[0].Spec.Through, model.calls[1].Spec.Through)
	}
	if compacted.Spec.Epoch != 2 || compacted.WireBytes >= initial.WireBytes {
		t.Fatalf("ForceCompact did not shrink payload / advance epoch: epoch=%d wire=%d initialWire=%d", compacted.Spec.Epoch, compacted.WireBytes, initial.WireBytes)
	}
}

func TestSummaryEmittingToolCallIsRejectedWithoutActivatingEpoch(t *testing.T) {
	turns := []string{
		"turn-1 " + strings.Repeat("a", 2000),
		"turn-2 " + strings.Repeat("b", 2000),
		"turn-3 " + strings.Repeat("c", 2000),
		"turn-4 current",
	}
	pl, _, _, model, snap, _ := setupPlannerRig(t, 6000, turns)
	model.respond = func(_ int, _ run.Prepared) (run.Reply, error) {
		return run.Reply{
			Message:      run.Message{Role: "assistant", ToolCalls: []run.Call{{ID: "c1", Name: "read_file", Arguments: `{"path":"a"}`}}},
			FinishReason: "tool_calls",
		}, nil
	}
	if _, err := pl.Prepare(context.Background(), snap); !errors.Is(err, run.ErrSummary) {
		t.Fatalf("expected ErrSummary when summary emits tool call, got %v", err)
	}
}
