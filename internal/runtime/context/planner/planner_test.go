package planner_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/imalimin/mass/internal/diagnostic"
	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/domain/storage"
	"github.com/imalimin/mass/internal/journal"
	"github.com/imalimin/mass/internal/resource"
	"github.com/imalimin/mass/internal/runtime/context/planner"
	"github.com/imalimin/mass/internal/runtime/context/projector"
	"github.com/imalimin/mass/internal/runtime/tool/builtin"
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

func setupPlannerRig(t *testing.T, maxInput int, turns []string) (*planner.Planner, *memRepo, run.Snapshot) {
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

	pl := &planner.Planner{
		Journal:     j,
		Content:     content,
		Projector:   &projector.Projector{Content: content},
		Tools:       staticTools{specs: tools},
		ToolOutputs: &resource.ToolOutputStore{Root: t.TempDir(), Blobs: fakes.NewBlobs()},
	}
	return pl, repo, lastSnap
}

func recordCall(t *testing.T, p *planner.Planner, s run.Snapshot, input run.Prepared, name, args string) run.Call {
	t.Helper()
	ctx := t.Context()
	attempt, msg := uuid.NewString(), uuid.NewString()
	call := run.Call{ID: uuid.NewString(), Name: name, Arguments: args, ResponseEventID: uuid.NewString()}
	start := journal.New(s.ActorID, "model.attempt.started", s.ID, journal.AttemptData{ID: attempt, MessageID: msg, Purpose: "task", Source: "fake", ProjectionEventID: input.EventID})
	reply := run.Reply{Message: run.Message{Role: "assistant", ToolCalls: []run.Call{call}}, FinishReason: "tool_calls", ResponseEventID: call.ResponseEventID}
	raw, _ := json.Marshal(reply)
	obj, err := p.Content.Put(ctx, s.ActorID, s.SpaceID, uuid.NewString(), "model.response", "application/json", bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	response := journal.New(s.ActorID, "model.response.completed", s.ID, journal.ResponseData{AttemptID: attempt, MessageID: msg, ContentID: obj.ID, FinishReason: reply.FinishReason, Calls: reply.Message.ToolCalls}, storage.Ref{Role: "response", ObjectID: obj.ID, SHA256: obj.SHA256})
	response.EventID = call.ResponseEventID
	if _, err := resource.AppendRun(ctx, p.Journal, s, start, response); err != nil {
		t.Fatal(err)
	}
	return call
}

func compact(t *testing.T, p *planner.Planner, s run.Snapshot, input run.Prepared, args string) run.ToolResult {
	t.Helper()
	call := recordCall(t, p, s, input, run.CompactContextTool, args)
	var parsed map[string]any
	if err := json.Unmarshal([]byte(args), &parsed); err != nil {
		t.Fatal(err)
	}
	result, err := (&builtin.Handler{Compactor: p}).Execute(t.Context(), s, call, parsed)
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func TestToolCompactionScopes(t *testing.T) {
	for _, tc := range []struct {
		args     string
		retained int
	}{
		{`{"scope":"older_turns","summary":"  plain  "}`, 1},
		{`{"scope":"older_turns","keep_recent_turns":2,"summary":"plain"}`, 3},
		{`{"scope":"up_to_recent_steps","summary":"plain"}`, 4},
		{`{"scope":"up_to_recent_steps","keep_recent_steps":0,"summary":"plain"}`, 0},
		{`{"scope":"all_prior","summary":"plain"}`, 0},
	} {
		t.Run(tc.args, func(t *testing.T) {
			p, _, s := setupPlannerRig(t, 16384, []string{"one", "two", "three"})
			p.Projector.ToolResult = func(string, string) json.RawMessage { return json.RawMessage(`{"status":"completed"}`) }
			before, err := p.Prepare(t.Context(), s)
			if err != nil {
				t.Fatal(err)
			}
			res := compact(t, p, s, before, tc.args)
			if !bytes.Contains(res.Data, []byte(`"compacted":true`)) {
				t.Fatal(string(res.Data))
			}
			after, err := p.Prepare(t.Context(), s)
			if err != nil {
				t.Fatal(err)
			}
			if after.Spec.Epoch != 2 || after.Spec.BaseProjectionID != before.ID || after.Spec.PrefixChangeReason != "history_compressed" ||
				len(after.Spec.Blocks) != tc.retained+3 || after.Messages[1].Content != projector.SummaryMessage("plain").Content ||
				after.Messages[len(after.Messages)-2].Role != "assistant" || after.Messages[len(after.Messages)-1].Role != "tool" {
				t.Fatalf("wrong projection: %+v", after)
			}
			again, err := p.Prepare(t.Context(), s)
			if err != nil || again.Spec.Epoch != 2 || again.Spec.PrefixChangeReason != "append" {
				t.Fatal(err, again.Spec)
			}
		})
	}
}

func TestNoProactiveThresholdAndNothingToCompact(t *testing.T) {
	p, repo, s := setupPlannerRig(t, 4000, []string{strings.Repeat("x", 2800), "continue"})
	before, err := p.Prepare(t.Context(), s)
	if err != nil || before.InputTokens <= 3400 || before.Spec.SummaryRef != nil {
		t.Fatal(err, before.InputTokens)
	}
	res := compact(t, p, s, before, `{"scope":"older_turns","keep_recent_turns":2,"summary":"plain"}`)
	if !bytes.Contains(res.Data, []byte("nothing_to_compact")) || repo.events[len(repo.events)-1].Type != "model.response.completed" {
		t.Fatal(string(res.Data))
	}
}

func TestEmergencyOverflowAndSemanticReplacement(t *testing.T) {
	ctx := t.Context()
	p, _, s := setupPlannerRig(t, 6000, []string{"goal"})
	before, err := p.Prepare(ctx, s)
	if err != nil {
		t.Fatal(err)
	}
	call := recordCall(t, p, s, before, "read_file", `{"path":"file.txt"}`)
	full := strings.Repeat("原文", 1400)
	p.Projector.ToolResult = func(_, id string) json.RawMessage {
		if id == call.ID {
			return json.RawMessage(`{"status":"completed","side_effect":"none","data":"` + full + `"}`)
		}
		return json.RawMessage(`{"status":"completed"}`)
	}
	failed, err := p.Prepare(ctx, s)
	if !errors.Is(err, run.ErrOverflow) {
		t.Fatal(err)
	}
	var sp run.SpilledOutput
	p.OnArchive = func(output run.SpilledOutput) { sp = output }
	recovered, err := p.EmergencyCompact(ctx, s, failed)
	if err != nil {
		t.Fatal(err)
	}
	if recovered.Spec.Epoch != 2 || len(recovered.Messages) != 3 || recovered.Spec.Blocks[2].Reason != "overflow_notice" ||
		!strings.Contains(recovered.Messages[2].Content, "$MASS_SESSION_DIR/"+sp.Path) || !strings.HasSuffix(sp.Path, ".txt") ||
		!strings.Contains(recovered.Messages[1].Content, "file.txt") || strings.Contains(recovered.Messages[1].Content, "原文") {
		t.Fatal(recovered.Messages, sp)
	}
	local, err := p.ToolOutputs.EnsureLocal(ctx, s.SpaceID, s.SessionID, sp.Path, sp.SHA256)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(local)
	if err != nil || !bytes.Contains(raw, []byte(full)) {
		t.Fatal("missing raw history", err)
	}
	compact(t, p, s, recovered, `{"scope":"all_prior","summary":"goal and results"}`)
	next, err := p.Prepare(ctx, s)
	if err != nil || next.Spec.Epoch != 3 || len(next.Messages) != 4 || next.Messages[1].Content != projector.SummaryMessage("goal and results").Content {
		t.Fatal(err, next.Messages)
	}
}

func TestUpstreamOverflowKeepsLargestTail(t *testing.T) {
	p, _, s := setupPlannerRig(t, 20000, []string{strings.Repeat("x", 10000), "keep this"})
	before, err := p.Prepare(t.Context(), s)
	if err != nil {
		t.Fatal(err)
	}
	after, err := p.EmergencyCompact(t.Context(), s, before)
	if err != nil || len(after.Spec.Blocks) != 5 || after.Messages[2].Role != "assistant" || after.Messages[3].Content != "keep this" ||
		after.WireBytes*100 >= before.WireBytes*80 {
		t.Fatal(err, after.Spec.Blocks)
	}
}

func TestEmergencyOverflowSecondPassSkipsOldNotice(t *testing.T) {
	ctx := t.Context()
	p, _, s := setupPlannerRig(t, 8000, []string{strings.Repeat("a", 3000), "keep step 1"})
	first, err := p.Prepare(ctx, s)
	if err != nil {
		t.Fatal(err)
	}
	recovered1, err := p.EmergencyCompact(ctx, s, first)
	if err != nil {
		t.Fatal(err)
	}
	call := recordCall(t, p, s, recovered1, "read_file", `{"path":"big.txt"}`)
	p.Projector.ToolResult = func(_, id string) json.RawMessage {
		if id == call.ID {
			return json.RawMessage(`{"status":"completed","side_effect":"none","data":"` + strings.Repeat("b", 5500) + `"}`)
		}
		return json.RawMessage(`{"status":"completed"}`)
	}
	failed2, err := p.Prepare(ctx, s)
	if !errors.Is(err, run.ErrOverflow) {
		t.Fatalf("expected overflow on second pass, got %v", err)
	}
	var sp run.SpilledOutput
	p.OnArchive = func(output run.SpilledOutput) { sp = output }
	recovered2, err := p.EmergencyCompact(ctx, s, failed2)
	if err != nil {
		t.Fatal(err)
	}
	if recovered2.Spec.Epoch != 3 || recovered2.Spec.SummaryThrough <= recovered1.Spec.SummaryThrough {
		t.Fatalf("expected second emergency summary to advance coverage: %+v", recovered2.Spec)
	}
	local, err := p.ToolOutputs.EnsureLocal(ctx, s.SpaceID, s.SessionID, sp.Path, sp.SHA256)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(local)
	if err != nil || bytes.Contains(raw, []byte("MASS URGENT:")) {
		t.Fatalf("archive should exclude old overflow_notice: %v %s", err, string(raw))
	}
}

func TestEmergencyOverflowTruncatesOversizedArchive(t *testing.T) {
	ctx := t.Context()
	p, _, s := setupPlannerRig(t, 6000, []string{"goal"})
	p.ToolOutputs.MaxSpillBytes = 512
	before, err := p.Prepare(ctx, s)
	if err != nil {
		t.Fatal(err)
	}
	call := recordCall(t, p, s, before, "read_file", `{"path":"utf8.txt"}`)
	p.Projector.ToolResult = func(_, id string) json.RawMessage {
		if id == call.ID {
			return json.RawMessage(`{"status":"completed","side_effect":"none","data":"` + strings.Repeat("中文日志", 1200) + `"}`)
		}
		return json.RawMessage(`{"status":"completed"}`)
	}
	failed, err := p.Prepare(ctx, s)
	if !errors.Is(err, run.ErrOverflow) {
		t.Fatal(err)
	}
	var sp run.SpilledOutput
	p.OnArchive = func(output run.SpilledOutput) { sp = output }
	recovered, err := p.EmergencyCompact(ctx, s, failed)
	if err != nil {
		t.Fatalf("oversized archive should truncate instead of failing recovery: %v", err)
	}
	if !sp.CaptureTruncated || sp.Bytes > 512 || !strings.HasSuffix(sp.Path, ".txt") || recovered.Spec.Epoch != 2 {
		t.Fatalf("unexpected archive metadata: %+v", sp)
	}
}

func TestEmergencyOverflowUsesMinimalFallbackCutWhenTargetUnreachable(t *testing.T) {
	ctx := t.Context()
	p, _, s := setupPlannerRig(t, 12000, []string{strings.Repeat("x", 4000), strings.Repeat("y", 4000), "keep tail"})
	p.EmergencyTargetPercent = 10 // unreachable without collapsing everything
	before, err := p.Prepare(ctx, s)
	if err != nil {
		t.Fatal(err)
	}
	after, err := p.EmergencyCompact(ctx, s, before)
	if err != nil {
		t.Fatal(err)
	}
	// Should stop at the first feasible cut rather than collapsing all prior blocks.
	if len(after.Spec.Blocks) <= 3 || !strings.Contains(after.Messages[len(after.Messages)-2].Content, "keep tail") {
		t.Fatalf("expected minimal fallback cut preserving tail, got blocks=%d msgs=%+v", len(after.Spec.Blocks), after.Messages)
	}
}

func TestCompactionDiagnosticLogs(t *testing.T) {
	p, _, s := setupPlannerRig(t, 6000, []string{"goal"})
	diagRoot := t.TempDir()
	diagStore := diagnostic.NewStore(diagRoot, "mass", nil, slog.New(slog.DiscardHandler))
	ctx := diagnostic.WithRun(t.Context(), diagStore, s)

	before, err := p.Prepare(ctx, s)
	if err != nil {
		t.Fatal(err)
	}
	call := recordCall(t, p, s, before, "read_file", `{"path":"big.txt"}`)
	p.Projector.ToolResult = func(_, id string) json.RawMessage {
		if id == call.ID {
			return json.RawMessage(`{"status":"completed","side_effect":"none","data":"` + strings.Repeat("x", 7000) + `"}`)
		}
		return json.RawMessage(`{"status":"completed"}`)
	}
	failed, err := p.Prepare(ctx, s)
	if !errors.Is(err, run.ErrOverflow) {
		t.Fatal(err)
	}
	recovered, err := p.EmergencyCompact(ctx, s, failed)
	if err != nil {
		t.Fatal(err)
	}
	compactCall := recordCall(t, p, s, recovered, run.CompactContextTool, `{"scope":"all_prior","summary":"merged goal"}`)
	if _, err := p.Compact(ctx, s, compactCall, run.CompactRequest{Scope: run.CompactAllPrior, Summary: "merged goal"}); err != nil {
		t.Fatal(err)
	}
	// Trigger emergency_compact_failed with insufficient blocks.
	if _, err := p.EmergencyCompact(ctx, s, run.Prepared{}); !errors.Is(err, run.ErrOverflow) {
		t.Fatalf("expected overflow error, got %v", err)
	}

	logPath := filepath.Join(diagRoot, "mass", s.SpaceID, "sessions", s.SessionID, s.SessionID+".jsonl")
	raw, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	content := string(raw)
	for _, want := range []string{
		`"event":"context.emergency_compacted"`,
		`trigger=prepare target_percent=80`,
		`archive_path=tool-outputs/overflow-`,
		`"event":"context.compacted"`,
		`scope=all_prior call_id=` + compactCall.ID,
		`"event":"context.emergency_compact_failed"`,
		`stage=validate trigger=prepare`,
	} {
		if !strings.Contains(content, want) {
			t.Fatalf("diagnostic log missing %q:\n%s", want, content)
		}
	}
}
