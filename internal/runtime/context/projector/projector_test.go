package projector_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/domain/storage"
	"github.com/imalimin/mass/internal/journal"
	"github.com/imalimin/mass/internal/resource"
	"github.com/imalimin/mass/internal/runtime/context/projector"
	"github.com/imalimin/mass/tests/fakes"
)

type objects map[string]storage.Object

func (o objects) BeginObject(_ context.Context, _ string, v storage.Object) (storage.Object, error) {
	o[v.ID] = v
	return v, nil
}
func (o objects) ReadyObject(_ context.Context, _ string, v storage.Object) error {
	v.State = "ready"
	o[v.ID] = v
	return nil
}
func (o objects) Object(_ context.Context, _, space, id string, _ bool) (storage.Object, error) {
	v, ok := o[id]
	if !ok || v.SpaceID != space {
		return v, storage.ErrIntegrity
	}
	return v, nil
}
func TestCompleteGroupsAndExplicitFailures(t *testing.T) {
	ctx := context.Background()
	blobs := fakes.NewBlobs()
	repo := objects{}
	content := &resource.ContentStore{Repo: repo, Blobs: blobs, Prefix: "test", MaxBytes: 32 << 20}
	s := run.Snapshot{ID: uuid.NewString(), ActorID: uuid.NewString(), SpaceID: storage.NewShortID(), SessionID: storage.NewShortID(), Definition: run.Definition{Platform: "fixed", Instructions: "ordered", MaxInputTokens: 100000, OutputTokens: 256, Model: run.ModelConfig{ContextWindow: 120000}}}
	put := func(v any) storage.Ref {
		raw, _ := json.Marshal(v)
		o, e := content.Put(ctx, s.ActorID, s.SpaceID, uuid.NewString(), "test", "application/json", bytes.NewReader(raw))
		if e != nil {
			t.Fatal(e)
		}
		return storage.Ref{Role: "content", ObjectID: o.ID, SHA256: o.SHA256}
	}
	s.DefinitionRef = put(s.Definition)
	var history []journal.Event
	add := func(kind string, v any, refs ...storage.Ref) journal.Event {
		e := journal.New(s.ActorID, kind, s.ID, v, refs...)
		event := journal.Event{Proposed: e, SpaceID: s.SpaceID, SessionID: s.SessionID, Sequence: int64(len(history) + 1)}
		history = append(history, event)
		return event
	}
	attempt := uuid.NewString()
	add("model.attempt.started", journal.AttemptData{ID: attempt, ProjectionEventID: uuid.NewString(), MessageID: uuid.NewString(), Purpose: "task", Source: "fake"})
	responseID := uuid.NewString()
	calls := []run.Call{{ID: uuid.NewString(), NativeID: "wire-1", Name: "read_file", Arguments: `{"path":"a"}`, ResponseEventID: responseID}, {ID: uuid.NewString(), NativeID: "wire-2", Name: "write_file", Arguments: `{"path":"b"}`, ResponseEventID: responseID}}
	response := run.Reply{Message: run.Message{Role: "assistant", Content: "checking", ToolCalls: calls, Native: json.RawMessage(`{"role":"assistant","content":"checking","reasoning_content":"preserve protocol"}`)}, FinishReason: "tool_calls"}
	ref := put(response)
	e := add("model.response.completed", journal.ResponseData{AttemptID: attempt, MessageID: uuid.NewString(), ContentID: ref.ObjectID, FinishReason: "tool_calls", Calls: calls}, ref)
	history[len(history)-1].EventID = responseID
	_ = e
	result := run.ToolResult{CallID: calls[0].ID, Status: "completed", Complete: true, SideEffect: "none", Data: json.RawMessage(`{"text":"` + strings.Repeat("中", 5000) + `"}`)}
	ref = put(result)
	add("tool.execution.completed", journal.ToolData{CallID: calls[0].ID, ResponseEventID: responseID, Name: "read_file", Version: "1", ArgumentsSHA256: journal.Digest(calls[0].Arguments), ContentID: ref.ObjectID, Status: "completed", SideEffect: "none"}, ref)
	p := &projector.Projector{Content: content}
	if _, err := p.Project(ctx, s, history, int64(len(history)), nil); !errors.Is(err, run.ErrProtocol) {
		t.Fatal("open group accepted", err)
	}
	partial := append([]journal.Event(nil), history...)
	result = run.ToolResult{CallID: calls[1].ID, Status: "failed", Complete: true, SideEffect: "committed", Error: "after_write", Data: json.RawMessage(`{}`)}
	ref = put(result)
	add("tool.execution.completed", journal.ToolData{CallID: calls[1].ID, ResponseEventID: responseID, Name: "write_file", Version: "1", ArgumentsSHA256: journal.Digest(calls[1].Arguments), ContentID: ref.ObjectID, Status: "failed", SideEffect: "committed"}, ref)
	add("run.finished", journal.FinishData{Status: "failed", Error: "after_write"})
	a, err := p.Project(ctx, s, history, int64(len(history)), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(a.Messages) != 5 || a.Messages[1].Role != "assistant" || a.Messages[2].ToolCallID != "wire-1" || a.Messages[3].ToolCallID != "wire-2" || !strings.Contains(a.Messages[3].Content, "committed") {
		t.Fatal("complete failed-run facts dropped or reordered")
	}
	if a.Spec.Blocks[1].Reason != "fixed_result_excerpt" || !strings.Contains(a.Messages[2].Content, "original_content_id") || len(a.Messages[2].Content) > 6000 {
		t.Fatal("large result excerpt")
	}
	if !bytes.Equal(a.Messages[1].Native, response.Message.Native) {
		t.Fatal("native protocol lost")
	}
	for i := range history {
		history[i].OccurredAt = time.Now().Add(time.Duration(i) * time.Hour)
		history[i].RecordedAt = time.Now()
	}
	b, err := p.Project(ctx, s, history, int64(len(history)), nil)
	if err != nil || a.Fingerprint != b.Fingerprint {
		t.Fatal("clock changed content", err)
	}
	boundary := int64(len(history))
	add("run.finished", journal.FinishData{Status: "cancelled"})
	b, err = p.Project(ctx, s, history, boundary, nil)
	if err != nil || a.Fingerprint != b.Fingerprint {
		t.Fatal("future history changed projection", err)
	}
	// A terminal run with an incomplete tool group contributes no tool messages.
	history = partial
	add("run.finished", journal.FinishData{Status: "cancelled", Error: "cancelled"})
	b, err = p.Project(ctx, s, history, int64(len(history)), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range b.Messages {
		if m.Role == "tool" || len(m.ToolCalls) > 0 {
			t.Fatal("partial tool group leaked")
		}
	}
	if len(b.Spec.Blocks) < 2 || b.Spec.Blocks[1].Reason != "failed_run" {
		t.Fatal("missing terminal failure after discarding tool state")
	}
	// Bad parser/schema, broken bytes, cross-space refs all fail closed.
	spec := b.Spec
	spec.Parser = 999
	if _, err = p.Build(ctx, s, history, nil, spec); err == nil {
		t.Fatal("unknown parser accepted")
	}
	p = &projector.Projector{Content: content}
	blobs.Corrupt(repo[s.DefinitionRef.ObjectID].Key)
	if _, err = p.Project(ctx, s, history, int64(len(history)), nil); err == nil {
		t.Fatal("corrupt content accepted")
	}
}

func TestSkillResourcesInjectedIntoSystemPrompt(t *testing.T) {
	ctx := context.Background()
	blobs := fakes.NewBlobs()
	repo := objects{}
	content := &resource.ContentStore{Repo: repo, Blobs: blobs, Prefix: "test", MaxBytes: 32 << 20}
	s := run.Snapshot{
		ID: uuid.NewString(), ActorID: uuid.NewString(), SpaceID: storage.NewShortID(), SessionID: storage.NewShortID(),
		Definition: run.Definition{
			Platform: "platform", Instructions: "agent", MaxInputTokens: 100000, OutputTokens: 256,
			Model: run.ModelConfig{ContextWindow: 120000},
			Skills: []run.Skill{
				{ID: "s1", VersionID: "ver-1", Name: "rules", Version: "v1", Description: "Apply calculation rules.", Markdown: "# Skill One\nSECRET_BODY_DO_NOT_INLINE", Resources: []run.SkillResource{{Path: "assets/rules.txt", Size: 12}, {Path: "scripts/run.py", Size: 64}}},
				{ID: "s2", VersionID: "ver-2", Name: "helper", Version: "v1", Markdown: "# Skill Two\nSECOND_BODY_DO_NOT_INLINE"},
			},
		},
	}
	raw, _ := json.Marshal(s.Definition)
	o, err := content.Put(ctx, s.ActorID, s.SpaceID, uuid.NewString(), "test", "application/json", bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	s.DefinitionRef = storage.Ref{Role: "definition", ObjectID: o.ID, SHA256: o.SHA256}
	ev := journal.New(s.ActorID, "session.created", "", journal.SessionData{DefinitionRef: &s.DefinitionRef, DefinitionID: storage.NewShortID(), VersionID: uuid.NewString()}, s.DefinitionRef)
	history := []journal.Event{{Proposed: ev, SpaceID: s.SpaceID, SessionID: s.SessionID, Sequence: 1}}
	p := &projector.Projector{Content: content}
	prepared, err := p.Project(ctx, s, history, 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	sys := prepared.Messages[0].Content
	for _, want := range []string{
		"<available_skills>",
		`- name="rules" version="v1" entry="$MASS_SKILLS_DIR/rules/SKILL.md"`,
		"description: Apply calculation rules.",
		"  resources:\n  - $MASS_SKILLS_DIR/rules/assets/rules.txt (12 bytes)\n  - $MASS_SKILLS_DIR/rules/scripts/run.py (64 bytes)",
		`- name="helper" version="v1" entry="$MASS_SKILLS_DIR/helper/SKILL.md"`,
	} {
		if !strings.Contains(sys, want) {
			t.Fatalf("expected %q in system prompt, got:\n%s", want, sys)
		}
	}
	for _, forbidden := range []string{"SECRET_BODY_DO_NOT_INLINE", "SECOND_BODY_DO_NOT_INLINE"} {
		if strings.Contains(sys, forbidden) {
			t.Fatalf("skill body should not be injected eagerly (%q):\n%s", forbidden, sys)
		}
	}
	if strings.Count(sys, "  resources:\n") != 1 {
		t.Fatalf("skill without resources should not render resources block:\n%s", sys)
	}
}

func TestCrossRunPreservesToolContextAndPrefix(t *testing.T) {
	ctx := context.Background()
	blobs := fakes.NewBlobs()
	repo := objects{}
	content := &resource.ContentStore{Repo: repo, Blobs: blobs, Prefix: "test", MaxBytes: 32 << 20}
	spaceID := storage.NewShortID()
	sessionID := storage.NewShortID()
	actorID := uuid.NewString()
	run1ID := storage.NewShortID()
	run2ID := storage.NewShortID()
	def := run.Definition{
		Platform: "fixed", Instructions: "ordered",
		MaxInputTokens: 100000, OutputTokens: 256,
		Model: run.ModelConfig{ContextWindow: 120000},
	}
	put := func(v any) storage.Ref {
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		o, err := content.Put(ctx, actorID, spaceID, uuid.NewString(), "test", "application/json", bytes.NewReader(raw))
		if err != nil {
			t.Fatal(err)
		}
		return storage.Ref{Role: "content", ObjectID: o.ID, SHA256: o.SHA256}
	}
	putText := func(text string) storage.Ref {
		o, err := content.Put(ctx, actorID, spaceID, uuid.NewString(), "test", "text/plain", strings.NewReader(text))
		if err != nil {
			t.Fatal(err)
		}
		return storage.Ref{Role: "content", ObjectID: o.ID, SHA256: o.SHA256}
	}
	defRef := put(def)
	defRef.Role = "definition"

	var history []journal.Event
	add := func(runID, kind string, v any, refs ...storage.Ref) journal.Event {
		e := journal.New(actorID, kind, runID, v, refs...)
		event := journal.Event{Proposed: e, SpaceID: spaceID, SessionID: sessionID, Sequence: int64(len(history) + 1)}
		history = append(history, event)
		return event
	}
	toolResults := map[string]json.RawMessage{}
	lookupTool := func(runID, callID string) json.RawMessage {
		return toolResults[runID+"/"+callID]
	}

	add("", "session.created", journal.SessionData{DefinitionRef: &defRef, DefinitionID: storage.NewShortID(), VersionID: uuid.NewString()}, defRef)
	user1Ref := putText("first question")
	user1Event := add("", "user.message.accepted", journal.UserMessageData{ID: uuid.NewString(), ContentID: user1Ref.ObjectID}, user1Ref)
	s1 := run.Snapshot{ID: run1ID, ActorID: actorID, SpaceID: spaceID, SessionID: sessionID, UserEventID: user1Event.EventID, DefinitionRef: defRef, Definition: def, Profile: "mass-agui-v1", MapperVersion: 1, ParserVersion: 1}
	add(run1ID, "run.created", journal.RunData{Snapshot: &s1})

	// Run 1 step 1: model emits tool call with Native reasoning_content; tool result lives in memory/session.jsonl (not a durable journal event).
	attempt1 := uuid.NewString()
	add(run1ID, "model.attempt.started", journal.AttemptData{ID: attempt1, ProjectionEventID: uuid.NewString(), MessageID: uuid.NewString(), Purpose: "task", Source: "ark"})
	resp1ID := uuid.NewString()
	call1 := run.Call{ID: uuid.NewString(), NativeID: "call_wire_1", Name: "read_file", Arguments: `{"path":"a.txt"}`, ResponseEventID: resp1ID}
	native1 := json.RawMessage(`{"role":"assistant","content":"","reasoning_content":"need to read a.txt","tool_calls":[{"id":"call_wire_1","type":"function","function":{"name":"read_file","arguments":"{\"path\":\"a.txt\"}"}}]}`)
	reply1 := run.Reply{Message: run.Message{Role: "assistant", Content: "", ToolCalls: []run.Call{call1}, Native: native1}, FinishReason: "tool_calls"}
	reply1Ref := put(reply1)
	add(run1ID, "model.response.completed", journal.ResponseData{AttemptID: attempt1, MessageID: uuid.NewString(), ContentID: reply1Ref.ObjectID, FinishReason: "tool_calls", Calls: []run.Call{call1}}, reply1Ref)
	history[len(history)-1].EventID = resp1ID

	res1Raw, _ := json.Marshal(run.ToolResult{CallID: call1.ID, Status: "completed", Complete: true, SideEffect: "none", Data: json.RawMessage(`{"content":"hello from a.txt"}`)})
	toolResults[run1ID+"/"+call1.ID] = res1Raw

	p := &projector.Projector{Content: content, ToolResult: lookupTool}
	run1Step2, err := p.Project(ctx, s1, history, int64(len(history)), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(run1Step2.Messages) != 4 {
		t.Fatalf("run1 step 2 messages = %d, want 4", len(run1Step2.Messages))
	}
	// Persist Run 1 step 2 projection event so Run 2 sees it as parent projection.
	run1Step2.ID = uuid.NewString()
	projRef := put(run1Step2)
	add(run1ID, "context.projected", journal.ProjectionData{ID: run1Step2.ID, ContentID: projRef.ObjectID, Fingerprint: run1Step2.Fingerprint, Through: run1Step2.Spec.Through, Counter: run1Step2.Spec.Counter, Epoch: run1Step2.Spec.Epoch, Purpose: "task", PrefixChangeReason: run1Step2.Spec.PrefixChangeReason}, projRef)

	// Run 1 step 2: final assistant answer and run.finished.
	attempt2 := uuid.NewString()
	add(run1ID, "model.attempt.started", journal.AttemptData{ID: attempt2, ProjectionEventID: uuid.NewString(), MessageID: uuid.NewString(), Purpose: "task", Source: "ark"})
	native2 := json.RawMessage(`{"role":"assistant","content":"answer 1","reasoning_content":"got a.txt"}`)
	reply2 := run.Reply{Message: run.Message{Role: "assistant", Content: "answer 1", Native: native2}, FinishReason: "stop"}
	reply2Ref := put(reply2)
	add(run1ID, "model.response.completed", journal.ResponseData{AttemptID: attempt2, MessageID: uuid.NewString(), ContentID: reply2Ref.ObjectID, FinishReason: "stop"}, reply2Ref)
	add(run1ID, "run.finished", journal.FinishData{Status: "succeeded"})

	// Run 2 starts with a follow-up user prompt.
	user2Ref := putText("follow up question")
	user2Event := add("", "user.message.accepted", journal.UserMessageData{ID: uuid.NewString(), ContentID: user2Ref.ObjectID}, user2Ref)
	s2 := run.Snapshot{ID: run2ID, ActorID: actorID, SpaceID: spaceID, SessionID: sessionID, UserEventID: user2Event.EventID, DefinitionRef: defRef, Definition: def, Profile: "mass-agui-v1", MapperVersion: 1, ParserVersion: 1}
	add(run2ID, "run.created", journal.RunData{Snapshot: &s2})

	run2Step1, err := p.Project(ctx, s2, history, int64(len(history)), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(run2Step1.Messages) != len(run1Step2.Messages)+2 {
		t.Fatalf("run2 step 1 messages = %d, want %d (must retain run 1 tool group)", len(run2Step1.Messages), len(run1Step2.Messages)+2)
	}
	for i := range run1Step2.Messages {
		wantJSON, _ := json.Marshal(run1Step2.Messages[i])
		gotJSON, _ := json.Marshal(run2Step1.Messages[i])
		if !bytes.Equal(gotJSON, wantJSON) {
			t.Fatalf("prefix diverged at message %d:\nwant: %s\ngot:  %s", i, wantJSON, gotJSON)
		}
	}
	for i := range run1Step2.Spec.Blocks {
		if run2Step1.Spec.Blocks[i].Digest != run1Step2.Spec.Blocks[i].Digest {
			t.Fatalf("prefix block %d digest diverged: want %s, got %s", i, run1Step2.Spec.Blocks[i].Digest, run2Step1.Spec.Blocks[i].Digest)
		}
	}
	if run2Step1.Messages[4].Role != "assistant" || run2Step1.Messages[4].Content != "answer 1" || !bytes.Equal(run2Step1.Messages[4].Native, native2) {
		t.Fatalf("unexpected run 1 final reply in run 2: %+v", run2Step1.Messages[4])
	}
	if run2Step1.Messages[5].Role != "user" || run2Step1.Messages[5].Content != "follow up question" {
		t.Fatalf("unexpected run 2 user message: %+v", run2Step1.Messages[5])
	}
	if run2Step1.Spec.PrefixChangeReason != "append" {
		t.Fatalf("prefix_change_reason = %q, want append", run2Step1.Spec.PrefixChangeReason)
	}
}
