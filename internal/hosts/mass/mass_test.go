package mass_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/domain/storage"
	"github.com/imalimin/mass/internal/hosts/mass"
	"github.com/imalimin/mass/internal/journal"
	"github.com/imalimin/mass/internal/resource"
	"github.com/imalimin/mass/internal/resource/trace"
	"github.com/imalimin/mass/pkg/harness"
)

type memJournalRepo struct {
	mu     sync.Mutex
	events []journal.Event
}

func (m *memJournalRepo) AppendEvents(_ context.Context, _ string, batch journal.Batch) ([]journal.Event, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if batch.ExpectedSequence != nil && *batch.ExpectedSequence != int64(len(m.events)) {
		return nil, storage.ErrConflict
	}
	out := make([]journal.Event, 0, len(batch.Events))
	for _, p := range batch.Events {
		ev := journal.Event{
			Proposed:   p,
			SpaceID:    batch.SpaceID,
			SessionID:  batch.SessionID,
			Sequence:   int64(len(m.events)) + 1,
			RecordedAt: time.Now().UTC(),
		}
		m.events = append(m.events, ev)
		out = append(out, ev)
	}
	return out, nil
}

func (m *memJournalRepo) ReadEvents(_ context.Context, _, space, session string, after int64, through *int64, limit int) (journal.Page, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var items []journal.Event
	var maxSeq int64
	for _, e := range m.events {
		if e.SpaceID != space || e.SessionID != session {
			continue
		}
		maxSeq = e.Sequence
		if e.Sequence <= after {
			continue
		}
		if through != nil && e.Sequence > *through {
			continue
		}
		items = append(items, e)
		if len(items) == limit {
			break
		}
	}
	next := after
	if len(items) > 0 {
		next = items[len(items)-1].Sequence
	}
	hasMore := next < maxSeq && (through == nil || next < *through)
	return journal.Page{Events: items, Through: maxSeq, Next: next, HasMore: hasMore}, nil
}

type memBlobRepo struct {
	mu   sync.Mutex
	objs map[string]storage.Object
	data map[string][]byte
}

func newMemBlobRepo() *memBlobRepo {
	return &memBlobRepo{objs: map[string]storage.Object{}, data: map[string][]byte{}}
}

func (r *memBlobRepo) BeginObject(_ context.Context, _ string, o storage.Object) (storage.Object, error) {
	r.mu.Lock()
	r.objs[o.SpaceID+"/"+o.ID] = o
	r.mu.Unlock()
	return o, nil
}

func (r *memBlobRepo) ReadyObject(_ context.Context, _ string, o storage.Object) error {
	r.mu.Lock()
	o.State = "ready"
	r.objs[o.SpaceID+"/"+o.ID] = o
	r.mu.Unlock()
	return nil
}

func (r *memBlobRepo) Object(_ context.Context, _, space, id string, _ bool) (storage.Object, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	o, ok := r.objs[space+"/"+id]
	if !ok {
		return storage.Object{}, storage.ErrIntegrity
	}
	return o, nil
}

func (r *memBlobRepo) PutNew(_ context.Context, key string, body io.Reader, _ int64, _ string) (storage.BlobInfo, error) {
	raw, err := io.ReadAll(body)
	if err != nil {
		return storage.BlobInfo{}, err
	}
	r.mu.Lock()
	r.data[key] = raw
	r.mu.Unlock()
	return storage.BlobInfo{ETag: "mem"}, nil
}

func (r *memBlobRepo) Overwrite(ctx context.Context, key string, body io.Reader, size int64, media string) (storage.BlobInfo, error) {
	return r.PutNew(ctx, key, body, size, media)
}

func (r *memBlobRepo) Open(_ context.Context, key, _ string) (io.ReadCloser, error) {
	r.mu.Lock()
	raw, ok := r.data[key]
	r.mu.Unlock()
	if !ok {
		return nil, storage.ErrIntegrity
	}
	return io.NopCloser(bytes.NewReader(raw)), nil
}

func (r *memBlobRepo) URI(key string) string       { return "mem://" + key }
func (r *memBlobRepo) Check(context.Context) error { return nil }

type scriptedModel struct {
	mu      sync.Mutex
	replies []harness.ModelReply
	idx     int
}

func (m *scriptedModel) Stream(_ context.Context, _ harness.ModelRequest, onDelta func(harness.TextDelta) error) (harness.ModelReply, error) {
	m.mu.Lock()
	r := m.replies[m.idx]
	m.idx++
	m.mu.Unlock()
	if r.Message.Content != "" && onDelta != nil {
		_ = onDelta(harness.TextDelta{Text: r.Message.Content})
	}
	return r, nil
}

func TestSpecsAndDescribeTools(t *testing.T) {
	specs := mass.Specs()
	if len(specs) != 12 {
		t.Fatalf("expected 12 active platform tools, got %d", len(specs))
	}
	if _, err := mass.DescribeTools([]run.ToolSpec{{Name: "run_code", Version: "1"}}); err == nil {
		t.Fatal("expected removed legacy tool run_code to be rejected")
	}
	resolved, err := mass.DescribeTools([]run.ToolSpec{
		{Name: "read_file", Version: "1"},
		{Name: "ask_user", Version: "1"},
		{Name: "update_plan", Version: "1"},
		{Name: "web", Version: "1"},
		{Name: run.BackgroundTaskTool, Version: "1"},
	})
	if err != nil {
		t.Fatalf("DescribeTools failed: %v", err)
	}
	if len(resolved) != 5 {
		t.Fatalf("expected 5 resolved tools, got %d", len(resolved))
	}
}

func TestRunnerAskUserSuspendResumeAndPlan(t *testing.T) {
	ctx := t.Context()
	actorID := uuid.NewString()
	spaceID := storage.NewShortID()
	sessionID := storage.NewShortID()
	runID := storage.NewShortID()

	jRepo := &memJournalRepo{}
	j := &journal.Journal{Repo: jRepo}
	bRepo := newMemBlobRepo()
	content := &resource.ContentStore{Repo: bRepo, Blobs: bRepo, MaxBytes: 16 << 20}
	recorder := &trace.Recorder{}

	selectedTools, err := mass.DescribeTools([]run.ToolSpec{
		{Name: "ask_user", Version: "1"},
		{Name: "update_plan", Version: "1"},
	})
	if err != nil {
		t.Fatalf("DescribeTools: %v", err)
	}

	def := run.Definition{
		VersionID:      uuid.NewString(),
		AgentID:        storage.NewShortID(),
		Platform:       run.PlatformInstructions,
		Instructions:   "Be concise.",
		Tools:          selectedTools,
		Model:          run.ModelConfig{ID: uuid.NewString(), Provider: "ark", ModelID: "test-model", ContextWindow: 128000, MaxOutputTokens: 4096},
		MaxInputTokens: 64000,
		OutputTokens:   4096,
		MaxSteps:       8,
		TimeoutSeconds: 60,
	}
	defRaw, _ := json.Marshal(def)
	defObj, err := content.Put(ctx, actorID, spaceID, uuid.NewString(), "agent.definition", "application/json", bytes.NewReader(defRaw))
	if err != nil {
		t.Fatalf("put def: %v", err)
	}
	userObj, err := content.Put(ctx, actorID, spaceID, uuid.NewString(), "user.message", "text/plain", bytes.NewReader([]byte("Deploy now")))
	if err != nil {
		t.Fatalf("put user msg: %v", err)
	}

	sessEv := journal.New(actorID, "session.created", "", journal.SessionData{
		DefinitionID:  def.AgentID,
		VersionID:     def.VersionID,
		DefinitionRef: &storage.Ref{Role: "definition", ObjectID: defObj.ID, SHA256: defObj.SHA256},
		Interactive:   true,
	})
	userEv := journal.New(actorID, "user.message.accepted", "", journal.UserMessageData{
		ID:        uuid.NewString(),
		ContentID: userObj.ID,
	})
	if _, err := j.Append(ctx, actorID, journal.Request{
		SpaceID: spaceID, SessionID: sessionID, AppendKey: "seed-1",
		Events: []journal.Proposed{sessEv, userEv},
	}); err != nil {
		t.Fatalf("seed journal: %v", err)
	}

	snap := run.Snapshot{
		ID:            runID,
		SpaceID:       spaceID,
		SessionID:     sessionID,
		ActorID:       actorID,
		DefinitionRef: storage.Ref{Role: "definition", ObjectID: defObj.ID, SHA256: defObj.SHA256},
		UserEventID:   userEv.EventID,
		Definition:    def,
		Profile:       "mass-agui-v1",
		MapperVersion: 1,
		ParserVersion: 1,
		Interactive:   true,
		CreatedAt:     time.Now().UTC(),
	}

	inTok, outTok := int64(100), int64(20)
	model := &scriptedModel{
		replies: []harness.ModelReply{
			{
				FinishReason: "tool_calls",
				Usage:        harness.Usage{Input: &inTok, Output: &outTok},
				Source:       "fake",
				Message: harness.Message{
					Role: "assistant",
					ToolCalls: []harness.ToolCall{
						{
							ID:        "tc_plan",
							Name:      "update_plan",
							Arguments: `{"steps":[{"id":"s1","title":"Ask target env","status":"in_progress"}]}`,
						},
						{
							ID:        "tc_ask",
							Name:      "ask_user",
							Arguments: `{"questions":[{"id":"env","prompt":"Which env?","type":"single_select","options":[{"label":"staging"},{"label":"prod"}]}]}`,
						},
					},
				},
			},
			{
				FinishReason: "stop",
				Usage:        harness.Usage{Input: &inTok, Output: &outTok},
				Source:       "fake",
				Message:      harness.Message{Role: "assistant", Content: "Deploying to staging."},
			},
		},
	}

	var deltas string
	runner := mass.NewRunner(mass.RunnerConfig{
		Snapshot:         snap,
		StartedAt:        time.Now().UTC(),
		Journal:          j,
		Content:          content,
		Recorder:         recorder,
		ToolResultLookup: recorder.ToolResult,
		ModelClient:      model,
		ModelSource:      "fake",
		OnDelta: func(_, _, _, text string) {
			deltas += text
		},
	})

	out1, err := runner.Execute(ctx, snap)
	if err != nil {
		t.Fatalf("first execute failed: %v", err)
	}
	if out1.Status != "waiting_input" || out1.PendingInteraction == nil || out1.StepsCompleted != 1 {
		t.Fatalf("expected waiting_input with StepsCompleted=1, got %+v", out1)
	}

	// Simulate user answering ask_user: backfill ToolResult in Recorder and resume with StepsCompleted=1.
	ans := run.BuildInteractionToolResult(out1.PendingInteraction.CallID, "answered", []run.InteractionAnswerItem{
		{QuestionID: "env", Selected: []string{"staging"}},
	}, "")
	ansRaw, _ := json.Marshal(ans)
	recorder.Tool(runID, out1.PendingInteraction.CallID, ans.Status, nil, ansRaw)

	snap.StepsCompleted = out1.StepsCompleted
	out2, err := runner.Execute(ctx, snap)
	if err != nil {
		t.Fatalf("resume execute failed: %v", err)
	}
	if out2.Status != "succeeded" || out2.FinalResponseEventID == "" {
		t.Fatalf("expected succeeded with FinalResponseEventID, got %+v", out2)
	}
	if deltas != "Deploying to staging." {
		t.Fatalf("expected live delta text, got %q", deltas)
	}

	// Verify journal recorded plan.updated, context.projected, model.attempt.started, and 2x model.response.completed.
	counts := map[string]int{}
	for _, ev := range jRepo.events {
		counts[ev.Type]++
	}
	if counts["plan.updated"] != 1 || counts["context.projected"] != 2 || counts["model.attempt.started"] != 2 || counts["model.response.completed"] != 2 {
		t.Fatalf("unexpected journal event counts: %+v", counts)
	}
}

func TestRunnerPreservesSameEpochAppendAndIncrementalCalibration(t *testing.T) {
	ctx := t.Context()
	actorID := uuid.NewString()
	spaceID := storage.NewShortID()
	sessionID := storage.NewShortID()
	run1ID := storage.NewShortID()
	run2ID := storage.NewShortID()

	jRepo := &memJournalRepo{}
	j := &journal.Journal{Repo: jRepo}
	bRepo := newMemBlobRepo()
	content := &resource.ContentStore{Repo: bRepo, Blobs: bRepo, MaxBytes: 16 << 20}
	recorder := &trace.Recorder{}

	selectedTools, err := mass.DescribeTools([]run.ToolSpec{
		{Name: "update_plan", Version: "1"},
		{Name: "compact_context", Version: "1"},
	})
	if err != nil {
		t.Fatalf("DescribeTools: %v", err)
	}

	def := run.Definition{
		VersionID:      uuid.NewString(),
		AgentID:        storage.NewShortID(),
		Platform:       run.PlatformInstructions,
		Instructions:   "Be concise.",
		Tools:          selectedTools,
		Model:          run.ModelConfig{ID: uuid.NewString(), Provider: "ark", ModelID: "deepseek-flash", ContextWindow: 128000, MaxOutputTokens: 4096, Temperature: 0.7},
		Compression:    "summary",
		MaxInputTokens: 64000,
		OutputTokens:   4096,
		MaxSteps:       8,
		TimeoutSeconds: 60,
	}
	defRaw, _ := json.Marshal(def)
	defObj, err := content.Put(ctx, actorID, spaceID, uuid.NewString(), "agent.definition", "application/json", bytes.NewReader(defRaw))
	if err != nil {
		t.Fatalf("put def: %v", err)
	}
	user1Obj, err := content.Put(ctx, actorID, spaceID, uuid.NewString(), "user.message", "text/plain", bytes.NewReader([]byte("First turn prompt")))
	if err != nil {
		t.Fatalf("put user1: %v", err)
	}

	sessEv := journal.New(actorID, "session.created", "", journal.SessionData{
		DefinitionID:  def.AgentID,
		VersionID:     def.VersionID,
		DefinitionRef: &storage.Ref{Role: "definition", ObjectID: defObj.ID, SHA256: defObj.SHA256},
	})
	user1Ev := journal.New(actorID, "user.message.accepted", "", journal.UserMessageData{
		ID:        uuid.NewString(),
		ContentID: user1Obj.ID,
	})
	if _, err := j.Append(ctx, actorID, journal.Request{
		SpaceID: spaceID, SessionID: sessionID, AppendKey: "seed-epoch-1",
		Events: []journal.Proposed{sessEv, user1Ev},
	}); err != nil {
		t.Fatalf("seed journal: %v", err)
	}

	snap1 := run.Snapshot{
		ID:            run1ID,
		SpaceID:       spaceID,
		SessionID:     sessionID,
		ActorID:       actorID,
		DefinitionRef: storage.Ref{Role: "definition", ObjectID: defObj.ID, SHA256: defObj.SHA256},
		UserEventID:   user1Ev.EventID,
		Definition:    def,
		Profile:       "mass-agui-v1",
		MapperVersion: 1,
		ParserVersion: 1,
		CreatedAt:     time.Now().UTC(),
	}

	// Report realistic compressed token usage (~0.40 tokens/byte) so same-epoch
	// incremental calibration is clearly distinguishable from cross-epoch (1.15x).
	in1, in2, in3, outTok := int64(1200), int64(1350), int64(1450), int64(40)
	model := &scriptedModel{
		replies: []harness.ModelReply{
			{
				FinishReason: "tool_calls",
				Usage:        harness.Usage{Input: &in1, Output: &outTok},
				Source:       "fake",
				Message: harness.Message{
					Role: "assistant",
					ToolCalls: []harness.ToolCall{
						{ID: "tc_plan_1", Name: "update_plan", Arguments: `{"steps":[{"id":"s1","title":"Step 1","status":"completed"}]}`},
					},
				},
			},
			{
				FinishReason: "stop",
				Usage:        harness.Usage{Input: &in2, Output: &outTok},
				Source:       "fake",
				Message:      harness.Message{Role: "assistant", Content: "Turn 1 done."},
			},
			{
				FinishReason: "tool_calls",
				Usage:        harness.Usage{Input: &in3, Output: &outTok},
				Source:       "fake",
				Message: harness.Message{
					Role: "assistant",
					ToolCalls: []harness.ToolCall{
						{ID: "tc_compact", Name: "compact_context", Arguments: `{"scope":"all_prior","summary":"Turn 1 summary."}`},
					},
				},
			},
			{
				FinishReason: "stop",
				Usage:        harness.Usage{Input: &in1, Output: &outTok},
				Source:       "fake",
				Message:      harness.Message{Role: "assistant", Content: "Turn 2 done after compact."},
			},
		},
	}

	r1 := mass.NewRunner(mass.RunnerConfig{
		Snapshot:         snap1,
		StartedAt:        time.Now().UTC(),
		Journal:          j,
		Content:          content,
		Recorder:         recorder,
		ToolResultLookup: recorder.ToolResult,
		ModelClient:      model,
		ModelSource:      "fake",
	})
	if out, err := r1.Execute(ctx, snap1); err != nil || out.Status != "succeeded" {
		t.Fatalf("run 1 failed: out=%+v err=%v", out, err)
	}

	// Start Run 2 in the same session with identical config -> must stay Epoch 1 ("append"),
	// then compact_context moves to Epoch 2 ("history_compressed").
	user2Obj, err := content.Put(ctx, actorID, spaceID, uuid.NewString(), "user.message", "text/plain", bytes.NewReader([]byte("Second turn follow-up")))
	if err != nil {
		t.Fatalf("put user2: %v", err)
	}
	user2Ev := journal.New(actorID, "user.message.accepted", "", journal.UserMessageData{
		ID:        uuid.NewString(),
		ContentID: user2Obj.ID,
	})
	if _, err := j.Append(ctx, actorID, journal.Request{
		SpaceID: spaceID, SessionID: sessionID, AppendKey: "seed-epoch-2",
		Events: []journal.Proposed{user2Ev},
	}); err != nil {
		t.Fatalf("append user2: %v", err)
	}
	snap2 := snap1
	snap2.ID = run2ID
	snap2.UserEventID = user2Ev.EventID
	r2 := mass.NewRunner(mass.RunnerConfig{
		Snapshot:         snap2,
		StartedAt:        time.Now().UTC(),
		Journal:          j,
		Content:          content,
		Recorder:         recorder,
		ToolResultLookup: recorder.ToolResult,
		ModelClient:      model,
		ModelSource:      "fake",
	})
	if out, err := r2.Execute(ctx, snap2); err != nil || out.Status != "succeeded" {
		t.Fatalf("run 2 failed: out=%+v err=%v", out, err)
	}

	var projs []journal.ProjectionData
	for _, ev := range jRepo.events {
		if ev.Type == "context.projected" {
			var pd journal.ProjectionData
			if err := journal.Decode(ev.Data, &pd); err != nil {
				t.Fatalf("decode projection: %v", err)
			}
			projs = append(projs, pd)
		}
	}
	if len(projs) != 4 {
		t.Fatalf("expected 4 projections, got %d: %+v", len(projs), projs)
	}
	want := []struct {
		epoch  int
		reason string
	}{
		{1, "initial"},
		{1, "append"},
		{1, "append"},
		{2, "history_compressed"},
	}
	for i, w := range want {
		if projs[i].Epoch != w.epoch || projs[i].PrefixChangeReason != w.reason {
			t.Fatalf("projection[%d] = (epoch=%d, reason=%q), want (epoch=%d, reason=%q)",
				i, projs[i].Epoch, projs[i].PrefixChangeReason, w.epoch, w.reason)
		}
	}

	// Verify Run 3 with changed model temperature DOES increment epoch to 3 with "configuration_changed".
	user3Obj, err := content.Put(ctx, actorID, spaceID, uuid.NewString(), "user.message", "text/plain", bytes.NewReader([]byte("Third turn after temp change")))
	if err != nil {
		t.Fatalf("put user3: %v", err)
	}
	user3Ev := journal.New(actorID, "user.message.accepted", "", journal.UserMessageData{
		ID:        uuid.NewString(),
		ContentID: user3Obj.ID,
	})
	if _, err := j.Append(ctx, actorID, journal.Request{
		SpaceID: spaceID, SessionID: sessionID, AppendKey: "seed-epoch-3",
		Events: []journal.Proposed{user3Ev},
	}); err != nil {
		t.Fatalf("append user3: %v", err)
	}
	snap3 := snap2
	snap3.ID = storage.NewShortID()
	snap3.UserEventID = user3Ev.EventID
	snap3.Definition.Model.Temperature = 0.2
	model.replies = append(model.replies, harness.ModelReply{
		FinishReason: "stop",
		Usage:        harness.Usage{Input: &in1, Output: &outTok},
		Source:       "fake",
		Message:      harness.Message{Role: "assistant", Content: "Turn 3 done."},
	})
	r3 := mass.NewRunner(mass.RunnerConfig{
		Snapshot:         snap3,
		StartedAt:        time.Now().UTC(),
		Journal:          j,
		Content:          content,
		Recorder:         recorder,
		ToolResultLookup: recorder.ToolResult,
		ModelClient:      model,
		ModelSource:      "fake",
	})
	if out, err := r3.Execute(ctx, snap3); err != nil || out.Status != "succeeded" {
		t.Fatalf("run 3 failed: out=%+v err=%v", out, err)
	}

	var lastPD journal.ProjectionData
	for _, ev := range jRepo.events {
		if ev.Type == "context.projected" {
			_ = journal.Decode(ev.Data, &lastPD)
		}
	}
	if lastPD.Epoch != 3 || lastPD.PrefixChangeReason != "configuration_changed" {
		t.Fatalf("projection after temp change = (epoch=%d, reason=%q), want (epoch=3, reason=configuration_changed)",
			lastPD.Epoch, lastPD.PrefixChangeReason)
	}
}

func TestStoreRunScopedSystemNoticesPreserveAnchorOrder(t *testing.T) {
	ctx := t.Context()
	actorID := uuid.NewString()
	spaceID := storage.NewShortID()
	sessionID := storage.NewShortID()
	runID := storage.NewShortID()

	jRepo := &memJournalRepo{}
	j := &journal.Journal{Repo: jRepo}
	bRepo := newMemBlobRepo()
	content := &resource.ContentStore{Repo: bRepo, Blobs: bRepo, MaxBytes: 16 << 20}
	recorder := &trace.Recorder{}

	uObj, err := content.Put(ctx, actorID, spaceID, uuid.NewString(), "user.message", "text/plain", bytes.NewReader([]byte("Check bug")))
	if err != nil {
		t.Fatalf("put user: %v", err)
	}
	uEv := journal.New(actorID, "user.message.accepted", "", journal.UserMessageData{ID: uuid.NewString(), ContentID: uObj.ID})
	if _, err := j.Append(ctx, actorID, journal.Request{
		SpaceID: spaceID, SessionID: sessionID, AppendKey: "seed-notice-order",
		Events: []journal.Proposed{uEv},
	}); err != nil {
		t.Fatalf("seed user: %v", err)
	}

	snap := run.Snapshot{
		ID:        runID,
		ActorID:   actorID,
		SpaceID:   spaceID,
		SessionID: sessionID,
		Definition: run.Definition{
			Model: run.ModelConfig{Provider: "ark", ModelID: "m1"},
		},
	}
	store := &mass.Store{
		Snapshot:         snap,
		Journal:          j,
		Content:          content,
		Recorder:         recorder,
		ToolResultLookup: recorder.ToolResult,
		DefaultSource:    "fake",
		State:            nil,
	}

	// Simulate Step 1 attempt + response completed -> Append standalone BeforeStop notice -> Step 2 attempt + response.
	att1 := uuid.NewString()
	msg1 := uuid.NewString()
	proj1 := uuid.NewString()
	attEv1 := journal.New(actorID, "model.attempt.started", runID, journal.AttemptData{
		ID: att1, ProjectionEventID: proj1, MessageID: msg1, Purpose: "task", Source: "fake",
	})
	attEv1.OperationID = att1
	attEv1.CausationID = proj1
	if _, err := resource.AppendRun(ctx, j, snap, attEv1); err != nil {
		t.Fatalf("attempt 1: %v", err)
	}
	resp1ID := uuid.NewString()
	if err := store.Append(ctx, sessionID, harness.Record{
		EventID: resp1ID,
		RunID:   runID,
		Kind:    harness.RecordAssistantStep,
		AssistantStep: &harness.AssistantStepRecord{
			Step: 1, AttemptID: att1, MessageID: msg1, Purpose: "task", Status: "succeeded", FinishReason: "stop",
			Message: harness.Message{Role: "assistant", Content: "early stop"},
		},
	}); err != nil {
		t.Fatalf("append step 1: %v", err)
	}
	if err := store.Append(ctx, sessionID, harness.Record{
		EventID: "notice-after-step1",
		RunID:   runID,
		Kind:    harness.RecordSystemNotice,
		SystemNotice: &harness.SystemNoticeRecord{
			Kind: "gate_stop_block",
			Text: "Please verify your edit first.",
		},
	}); err != nil {
		t.Fatalf("append notice: %v", err)
	}

	att2 := uuid.NewString()
	msg2 := uuid.NewString()
	proj2 := uuid.NewString()
	attEv2 := journal.New(actorID, "model.attempt.started", runID, journal.AttemptData{
		ID: att2, ProjectionEventID: proj2, MessageID: msg2, Purpose: "task", Source: "fake",
	})
	attEv2.OperationID = att2
	attEv2.CausationID = proj2
	if _, err := resource.AppendRun(ctx, j, snap, attEv2); err != nil {
		t.Fatalf("attempt 2: %v", err)
	}
	resp2ID := uuid.NewString()
	if err := store.Append(ctx, sessionID, harness.Record{
		EventID: resp2ID,
		RunID:   runID,
		Kind:    harness.RecordAssistantStep,
		AssistantStep: &harness.AssistantStepRecord{
			Step: 2, AttemptID: att2, MessageID: msg2, Purpose: "task", Status: "succeeded", FinishReason: "stop",
			Message: harness.Message{Role: "assistant", Content: "verified stop"},
		},
	}); err != nil {
		t.Fatalf("append step 2: %v", err)
	}

	// Verify LoadHistory keeps notice strictly between step 1 and step 2 (immutable prefix!),
	// and never writes any new journal event type (zero DB schema / journal whitelist changes).
	recs, err := store.LoadHistory(ctx, sessionID)
	if err != nil {
		t.Fatalf("LoadHistory: %v", err)
	}
	wantKinds := []harness.RecordKind{
		harness.RecordUserTurn,
		harness.RecordAssistantStep,
		harness.RecordSystemNotice,
		harness.RecordAssistantStep,
	}
	if len(recs) != len(wantKinds) {
		t.Fatalf("got %d records, want %d: %+v", len(recs), len(wantKinds), recs)
	}
	for i, wk := range wantKinds {
		if recs[i].Kind != wk {
			t.Fatalf("record[%d].Kind = %s, want %s", i, recs[i].Kind, wk)
		}
	}
	if recs[1].EventID != resp1ID || recs[2].EventID != "notice-after-step1" || recs[3].EventID != resp2ID {
		t.Fatalf("notice was not anchored strictly between step 1 and step 2: ids=[%s, %s, %s]", recs[1].EventID, recs[2].EventID, recs[3].EventID)
	}
}
