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
	result := run.ToolResult{CallID: calls[0].ID, Status: "completed", Complete: true, SideEffect: "none", Data: json.RawMessage(`{"text":"` + strings.Repeat("中", 7000) + `"}`)}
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
	if a.Spec.Blocks[1].Reason != "fixed_result_excerpt" || !strings.Contains(a.Messages[2].Content, "original_content_id") || len(a.Messages[2].Content) > 20000 {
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

func TestBoundSubagentsInjectedIntoSystemPrompt(t *testing.T) {
	ctx := context.Background()
	blobs := fakes.NewBlobs()
	repo := objects{}
	content := &resource.ContentStore{Repo: repo, Blobs: blobs, Prefix: "test", MaxBytes: 32 << 20}

	makePrepared := func(tools []run.ToolSpec) string {
		s := run.Snapshot{
			ID: uuid.NewString(), ActorID: uuid.NewString(), SpaceID: storage.NewShortID(), SessionID: storage.NewShortID(),
			Definition: run.Definition{
				Platform: "platform", Instructions: "agent", MaxInputTokens: 100000, OutputTokens: 256,
				Model: run.ModelConfig{ContextWindow: 120000},
				Tools: tools,
				Subagents: []run.SubagentDefinition{
					{
						Alias:       "reviewer",
						AgentID:     storage.NewShortID(),
						AgentName:   "code-reviewer",
						VersionID:   uuid.NewString(),
						Version:     "v1",
						Description: "Reviews pull requests for correctness and security.",
						Tools:       []run.ToolSpec{{Name: "read_file"}, {Name: "grep"}},
					},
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
		prepared, err := p.Project(ctx, s, history, 1, tools)
		if err != nil {
			t.Fatal(err)
		}
		return prepared.Messages[0].Content
	}

	withTool := makePrepared([]run.ToolSpec{{Name: "read_file"}, {Name: run.SubagentTool}})
	for _, want := range []string{
		"<available_subagents>",
		`alias="reviewer"`,
		`version="v1"`,
		`tools="read_file,grep"`,
		"Reviews pull requests for correctness and security.",
		"</available_subagents>",
	} {
		if !strings.Contains(withTool, want) {
			t.Fatalf("expected %q in system prompt, got:\n%s", want, withTool)
		}
	}

	withoutTool := makePrepared([]run.ToolSpec{{Name: "read_file"}})
	if strings.Contains(withoutTool, "<available_subagents>") {
		t.Fatalf("expected <available_subagents> omitted when run_subagent is disabled:\n%s", withoutTool)
	}
}

func TestProjectorRespectsConfiguredSubagentExcerptBytes(t *testing.T) {
	ctx := context.Background()
	blobs := fakes.NewBlobs()
	repo := objects{}
	content := &resource.ContentStore{Repo: repo, Blobs: blobs, Prefix: "test", MaxBytes: 32 << 20}
	s := run.Snapshot{
		ID: uuid.NewString(), ActorID: uuid.NewString(), SpaceID: storage.NewShortID(), SessionID: storage.NewShortID(),
		Definition: run.Definition{
			Platform: "fixed", Instructions: "ordered", MaxInputTokens: 200000, OutputTokens: 256,
			Model: run.ModelConfig{ContextWindow: 256000},
		},
	}
	put := func(v any) storage.Ref {
		raw, _ := json.Marshal(v)
		o, err := content.Put(ctx, s.ActorID, s.SpaceID, uuid.NewString(), "test", "application/json", bytes.NewReader(raw))
		if err != nil {
			t.Fatal(err)
		}
		return storage.Ref{Role: "content", ObjectID: o.ID, SHA256: o.SHA256}
	}
	s.DefinitionRef = put(s.Definition)
	var history []journal.Event
	add := func(kind string, v any, refs ...storage.Ref) journal.Event {
		ev := journal.New(s.ActorID, kind, s.ID, v, refs...)
		item := journal.Event{Proposed: ev, SpaceID: s.SpaceID, SessionID: s.SessionID, Sequence: int64(len(history) + 1)}
		history = append(history, item)
		return item
	}
	attempt := uuid.NewString()
	add("model.attempt.started", journal.AttemptData{ID: attempt, ProjectionEventID: uuid.NewString(), MessageID: uuid.NewString(), Purpose: "task", Source: "fake"})
	responseID := uuid.NewString()
	call := run.Call{ID: uuid.NewString(), NativeID: "wire-sub", Name: run.SubagentTool, Arguments: `{"task":"audit"}`, ResponseEventID: responseID}
	resp := run.Reply{Message: run.Message{Role: "assistant", ToolCalls: []run.Call{call}}, FinishReason: "tool_calls"}
	ref := put(resp)
	add("model.response.completed", journal.ResponseData{AttemptID: attempt, MessageID: uuid.NewString(), ContentID: ref.ObjectID, FinishReason: "tool_calls", Calls: []run.Call{call}}, ref)
	history[len(history)-1].EventID = responseID

	// 25 KB subagent summary exceeds the default 4000-token ceiling (~24 KB) but fits in 8000 tokens (~44 KB).
	bigSummary := strings.Repeat("a", 25000)
	subData, _ := json.Marshal(run.SubagentOutput{SubagentID: "abcdef2345672345", Mode: "read_only", Status: "succeeded", Summary: bigSummary})
	resRef := put(run.ToolResult{CallID: call.ID, Status: "completed", Complete: true, SideEffect: "none", Data: subData})
	add("tool.execution.completed", journal.ToolData{CallID: call.ID, ResponseEventID: responseID, Name: run.SubagentTool, Version: "1", ArgumentsSHA256: journal.Digest(call.Arguments), ContentID: resRef.ObjectID, Status: "completed", SideEffect: "none"}, resRef)

	p := &projector.Projector{
		Content:              content,
		SubagentExcerptBytes: run.SubagentResultExcerptBytes(8000),
	}
	prepared, err := p.Project(ctx, s, history, int64(len(history)), nil)
	if err != nil {
		t.Fatal(err)
	}
	if prepared.Spec.Blocks[1].Reason == "fixed_result_excerpt" || !strings.Contains(prepared.Messages[2].Content, bigSummary) {
		t.Fatalf("expected full subagent result preserved under configured SubagentExcerptBytes, got reason=%s len=%d", prepared.Spec.Blocks[1].Reason, len(prepared.Messages[2].Content))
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

func TestWireBytesDeduplicatesToolCallsAndNativeReasoning(t *testing.T) {
	code := strings.Repeat("def f(): return 1\n", 1500)
	reasoning := strings.Repeat("thinking step by step. ", 1500)
	argsJSON, _ := json.Marshal(map[string]string{"path": "app.py", "content": code})
	nativeObj := map[string]any{
		"role":              "assistant",
		"content":           "",
		"reasoning_content": reasoning,
		"tool_calls": []map[string]any{{
			"id":       "wire-1",
			"type":     "function",
			"function": map[string]any{"name": "write_file", "arguments": string(argsJSON)},
		}},
		"extra": map[string]any{
			"ark-reasoning-content": reasoning,
			"ark-request-id":        "req-123",
		},
		"response_meta": map[string]any{"finish_reason": "tool_calls"},
	}
	nativeRaw, _ := json.Marshal(nativeObj)
	msg := run.Message{
		Role:      "assistant",
		Content:   "",
		ToolCalls: []run.Call{{ID: "internal-1", NativeID: "wire-1", Name: "write_file", Arguments: string(argsJSON), ResponseEventID: "resp-1"}},
		Native:    nativeRaw,
	}
	msgs := []run.Message{{Role: "system", Content: "sys"}, {Role: "user", Content: "write code"}, msg}
	wire := projector.WireBytes(msgs, nil)
	fullRaw, _ := json.Marshal(msgs)
	// Full json.Marshal includes 2x tool_calls + 2x reasoning_content; WireBytes keeps only 1x tool_calls.
	if wire >= len(fullRaw)/2 {
		t.Fatalf("expected WireBytes (%d) to be well below duplicated raw bytes (%d)", wire, len(fullRaw))
	}
	if wire < len(argsJSON) || wire > len(argsJSON)*2 {
		t.Fatalf("unexpected WireBytes=%d for argsJSON=%d", wire, len(argsJSON))
	}
}

func TestUsageCalibrationAndLegacyCounterReplay(t *testing.T) {
	ctx := context.Background()
	blobs := fakes.NewBlobs()
	repo := objects{}
	content := &resource.ContentStore{Repo: repo, Blobs: blobs, Prefix: "test", MaxBytes: 32 << 20}
	spaceID := storage.NewShortID()
	sessionID := storage.NewShortID()
	actorID := uuid.NewString()
	runID := storage.NewShortID()

	def := run.Definition{
		Platform: "platform", Instructions: "agent",
		MaxInputTokens: 200000, OutputTokens: 2048,
		Model: run.ModelConfig{ModelID: "deepseek-flash", ContextWindow: 256000},
	}
	put := func(v any) storage.Ref {
		raw, _ := json.Marshal(v)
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
	add := func(rid, kind string, v any, refs ...storage.Ref) journal.Event {
		e := journal.New(actorID, kind, rid, v, refs...)
		ev := journal.Event{Proposed: e, SpaceID: spaceID, SessionID: sessionID, Sequence: int64(len(history) + 1)}
		history = append(history, ev)
		return ev
	}

	add("", "session.created", journal.SessionData{DefinitionRef: &defRef, DefinitionID: storage.NewShortID(), VersionID: uuid.NewString()}, defRef)
	u1Ref := putText(strings.Repeat("python code line here. ", 1000)) // ~23,000 bytes
	u1Ev := add("", "user.message.accepted", journal.UserMessageData{ID: uuid.NewString(), ContentID: u1Ref.ObjectID}, u1Ref)
	s := run.Snapshot{ID: runID, ActorID: actorID, SpaceID: spaceID, SessionID: sessionID, UserEventID: u1Ev.EventID, DefinitionRef: defRef, Definition: def, Profile: "mass-agui-v1", MapperVersion: 1, ParserVersion: 1}
	add(runID, "run.created", journal.RunData{Snapshot: &s})

	p := &projector.Projector{Content: content}
	// Step 1: cold start (no prior usage) -> falls back to wire-byte upper bound.
	step1, err := p.Project(ctx, s, history, int64(len(history)), nil)
	if err != nil {
		t.Fatal(err)
	}
	if step1.Spec.Counter != projector.Counter || step1.WireBytes <= 20000 || step1.InputTokens < step1.WireBytes {
		t.Fatalf("cold start estimate unexpected: counter=%s wire=%d tokens=%d", step1.Spec.Counter, step1.WireBytes, step1.InputTokens)
	}
	// Persist step 1 projection and a realistic provider response (~0.33 tokens/byte).
	step1.ID = uuid.NewString()
	projRef := put(step1)
	projEv := add(runID, "context.projected", journal.ProjectionData{ID: step1.ID, ContentID: projRef.ObjectID, Fingerprint: step1.Fingerprint, Through: step1.Spec.Through, Counter: step1.Spec.Counter, Epoch: step1.Spec.Epoch, Purpose: "task", PrefixChangeReason: step1.Spec.PrefixChangeReason}, projRef)
	attempt1 := uuid.NewString()
	add(runID, "model.attempt.started", journal.AttemptData{ID: attempt1, ProjectionEventID: projEv.EventID, MessageID: uuid.NewString(), Purpose: "task", Source: "ark"})
	realIn := int64(step1.WireBytes / 3) // ~7,700 tokens
	realOut := int64(100)
	reply1 := run.Reply{Message: run.Message{Role: "assistant", Content: strings.Repeat("answer ", 100)}, FinishReason: "stop", Usage: run.Usage{Input: &realIn, Output: &realOut}}
	reply1Ref := put(reply1)
	add(runID, "model.response.completed", journal.ResponseData{AttemptID: attempt1, MessageID: uuid.NewString(), ContentID: reply1Ref.ObjectID, FinishReason: "stop", Usage: reply1.Usage}, reply1Ref)
	add(runID, "run.finished", journal.FinishData{Status: "succeeded"})

	// Step 2: follow-up turn in same Epoch -> anchored to realIn (~7,700) + calibrated delta!
	u2Ref := putText(strings.Repeat("more text ", 200)) // ~2,000 bytes
	u2Ev := add("", "user.message.accepted", journal.UserMessageData{ID: uuid.NewString(), ContentID: u2Ref.ObjectID}, u2Ref)
	s2 := s
	s2.ID = storage.NewShortID()
	s2.UserEventID = u2Ev.EventID
	add(s2.ID, "run.created", journal.RunData{Snapshot: &s2})

	step2, err := p.Project(ctx, s2, history, int64(len(history)), nil)
	if err != nil {
		t.Fatal(err)
	}
	// Uncalibrated wire bytes would be ~26,000; calibrated should be near realIn (~7,700) + ~1,000 = ~8,700..10,500.
	if step2.InputTokens < int(realIn) || step2.InputTokens > int(realIn)+4000 {
		t.Fatalf("calibrated step2 InputTokens=%d expected near anchor=%d (wire=%d)", step2.InputTokens, realIn, step2.WireBytes)
	}

	// Model change resets calibration -> falls back to wire-byte upper bound.
	sModelChanged := s2
	sModelChanged.Definition.Model.ModelID = "other-model"
	changed, err := p.Project(ctx, sModelChanged, history, int64(len(history)), nil)
	if err != nil {
		t.Fatal(err)
	}
	if changed.InputTokens < changed.WireBytes {
		t.Fatalf("model change should reset calibration to wire upper bound: tokens=%d wire=%d", changed.InputTokens, changed.WireBytes)
	}

	// Bogus tiny usage (ratio < 0.15, e.g. missing cache_read or hardcoded fixture 100) must be ignored.
	badAttempt := uuid.NewString()
	step2.ID = uuid.NewString()
	proj2Ref := put(step2)
	proj2Ev := add(s2.ID, "context.projected", journal.ProjectionData{ID: step2.ID, ContentID: proj2Ref.ObjectID, Fingerprint: step2.Fingerprint, Through: step2.Spec.Through, Counter: step2.Spec.Counter, Epoch: step2.Spec.Epoch, Purpose: "task", PrefixChangeReason: step2.Spec.PrefixChangeReason}, proj2Ref)
	add(s2.ID, "model.attempt.started", journal.AttemptData{ID: badAttempt, ProjectionEventID: proj2Ev.EventID, MessageID: uuid.NewString(), Purpose: "task", Source: "ark"})
	bogusIn := int64(100)
	reply2 := run.Reply{Message: run.Message{Role: "assistant", Content: "ok"}, FinishReason: "stop", Usage: run.Usage{Input: &bogusIn, Output: &realOut}}
	reply2Ref := put(reply2)
	add(s2.ID, "model.response.completed", journal.ResponseData{AttemptID: badAttempt, MessageID: uuid.NewString(), ContentID: reply2Ref.ObjectID, FinishReason: "stop", Usage: reply2.Usage}, reply2Ref)

	step3, err := p.Project(ctx, s2, history, int64(len(history)), nil)
	if err != nil {
		t.Fatal(err)
	}
	if step3.InputTokens < step3.WireBytes {
		t.Fatalf("bogus usage anchor was not rejected: tokens=%d wire=%d", step3.InputTokens, step3.WireBytes)
	}

	// Legacy utf8-byte-upper-bound-v2 projections still replay cleanly.
	legacySpec := step1.Spec
	legacySpec.Counter = projector.LegacyCounter
	legacy, err := p.Build(ctx, s, history, nil, legacySpec)
	if err != nil || legacy.Spec.Counter != projector.LegacyCounter {
		t.Fatalf("legacy counter replay failed: err=%v counter=%s", err, legacy.Spec.Counter)
	}
}

func TestProjectorV4HeadTailAndSpilledOutputsAndV3Compat(t *testing.T) {
	ctx := context.Background()
	blobs := fakes.NewBlobs()
	repo := objects{}
	content := &resource.ContentStore{Repo: repo, Blobs: blobs, Prefix: "test", MaxBytes: 32 << 20}
	s := run.Snapshot{
		ID: uuid.NewString(), ActorID: uuid.NewString(), SpaceID: storage.NewShortID(), SessionID: storage.NewShortID(),
		Definition: run.Definition{Platform: "p", Instructions: "i", MaxInputTokens: 100000, OutputTokens: 256, Model: run.ModelConfig{ContextWindow: 120000}},
	}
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
		ev := journal.Event{Proposed: e, SpaceID: s.SpaceID, SessionID: s.SessionID, Sequence: int64(len(history) + 1)}
		history = append(history, ev)
		return ev
	}
	attempt := uuid.NewString()
	add("model.attempt.started", journal.AttemptData{ID: attempt, ProjectionEventID: uuid.NewString(), MessageID: uuid.NewString(), Purpose: "task", Source: "fake"})
	responseID := uuid.NewString()
	calls := []run.Call{{ID: uuid.NewString(), NativeID: "wire-1", Name: "run_command", Arguments: `{"command":"echo hi"}`, ResponseEventID: responseID}}
	resp := run.Reply{Message: run.Message{Role: "assistant", ToolCalls: calls}, FinishReason: "tool_calls"}
	ref := put(resp)
	add("model.response.completed", journal.ResponseData{AttemptID: attempt, MessageID: uuid.NewString(), ContentID: ref.ObjectID, FinishReason: "tool_calls", Calls: calls}, ref)
	history[len(history)-1].EventID = responseID

	bigData := `{"stdout":"HEAD_MARKER_` + strings.Repeat("x", 10000) + `_TAIL_MARKER"}`
	tr := run.ToolResult{
		CallID: calls[0].ID, Status: "completed", Complete: false, Truncated: true, SideEffect: "committed",
		Data: json.RawMessage(bigData),
		SpilledOutputs: []run.SpilledOutput{{
			Field: "stdout", Path: "tool-outputs/call1.stdout.txt", Bytes: 200000, Lines: 5000,
		}},
	}
	rawTR, _ := json.Marshal(tr)

	// 1. v4 with configured ExcerptBytes=6000 triggers head+tail excerpt and preserves spilled_outputs.
	p := &projector.Projector{
		Content:      content,
		ExcerptBytes: 6000,
		ToolResult:   func(_, _ string) json.RawMessage { return rawTR },
	}
	v4, err := p.Project(ctx, s, history, int64(len(history)), nil)
	if err != nil {
		t.Fatal(err)
	}
	toolMsg := v4.Messages[2].Content
	if v4.Spec.Blocks[1].Reason != "fixed_result_excerpt" {
		t.Fatalf("expected fixed_result_excerpt, got %s", v4.Spec.Blocks[1].Reason)
	}
	if !strings.Contains(toolMsg, "HEAD_MARKER") || !strings.Contains(toolMsg, "TAIL_MARKER") {
		t.Fatalf("expected both head and tail preserved in v4 excerpt, got: %s", toolMsg)
	}
	if !strings.Contains(toolMsg, `"$MASS_SESSION_DIR/tool-outputs/call1.stdout.txt"`) {
		t.Fatalf("expected spilled_outputs path prefixed with $MASS_SESSION_DIR in v4 excerpt, got: %s", toolMsg)
	}

	// 2. v4 with default 16 KiB preserves the 10 KiB tool result without fixed_result_excerpt,
	// and still renders spilled_outputs[].path with $MASS_SESSION_DIR/ for the model.
	pDefault := &projector.Projector{
		Content:    content,
		ToolResult: func(_, _ string) json.RawMessage { return rawTR },
	}
	v4Full, err := pDefault.Project(ctx, s, history, int64(len(history)), nil)
	if err != nil {
		t.Fatal(err)
	}
	if v4Full.Spec.Blocks[1].Reason == "fixed_result_excerpt" {
		t.Fatalf("expected 10 KiB result preserved under 16 KiB limit")
	}
	if !strings.Contains(v4Full.Messages[2].Content, `"$MASS_SESSION_DIR/tool-outputs/call1.stdout.txt"`) {
		t.Fatalf("expected model-visible spilled_outputs path prefixed with $MASS_SESSION_DIR, got: %s", v4Full.Messages[2].Content)
	}
	// Stored raw ToolResult stays pure relative path.
	if strings.Contains(string(rawTR), "$MASS_SESSION_DIR") {
		t.Fatalf("stored raw tool result must remain relative path, got: %s", rawTR)
	}

	// 3. Legacy v3 spec replays with 4096 B prefix-only truncation.
	v3Spec := v4.Spec
	v3Spec.Renderer = projector.LegacyRendererV3
	v3, err := pDefault.Build(ctx, s, history, nil, v3Spec)
	if err != nil {
		t.Fatal(err)
	}
	if v3.Spec.Blocks[1].Reason != "fixed_result_excerpt" || strings.Contains(v3.Messages[2].Content, "TAIL_MARKER") {
		t.Fatalf("expected v3 legacy prefix-only behavior, got reason=%s", v3.Spec.Blocks[1].Reason)
	}
}
