package archive

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/domain/storage"
	"github.com/imalimin/mass/internal/hosts/mass"
	"github.com/imalimin/mass/internal/journal"
	"github.com/imalimin/mass/internal/resource"
	"github.com/imalimin/mass/internal/resource/sessionlog"
	"github.com/imalimin/mass/internal/resource/trace"
	"github.com/imalimin/mass/pkg/harness"
	hcontext "github.com/imalimin/mass/pkg/harness/context"
	hmodel "github.com/imalimin/mass/pkg/harness/model"
	"github.com/imalimin/mass/pkg/harness/provider/ark"
	"github.com/imalimin/mass/tests/fakes"
)

func TestRehydrateAndCopySessionRelativeImageAttachment(t *testing.T) {
	ctx := context.Background()
	blobs := fakes.NewBlobs()
	spaceID := storage.NewShortID()
	sessionID := storage.NewShortID()
	actorID := uuid.NewString()
	objectID := uuid.NewString()
	legacyObjID := uuid.NewString()
	imgBytes := []byte("fake-png-bytes-for-storage-test")
	sum := sha256.Sum256(imgBytes)
	imgSHA := hex.EncodeToString(sum[:])
	relPath := "images/" + objectID + ".png"
	fullKey := Key("src", spaceID, "sessions", sessionID, relPath)
	if _, err := blobs.PutNew(ctx, fullKey, bytes.NewReader(imgBytes), int64(len(imgBytes)), "image/png"); err != nil {
		t.Fatal(err)
	}
	legacyBytes := []byte("legacy-txt")
	legacySum := sha256.Sum256(legacyBytes)
	legacySHA := hex.EncodeToString(legacySum[:])
	legacyKey := "src/" + spaceID + "/objects/" + legacyObjID
	if _, err := blobs.PutNew(ctx, legacyKey, bytes.NewReader(legacyBytes), int64(len(legacyBytes)), "text/plain"); err != nil {
		t.Fatal(err)
	}

	encode := func(v any) json.RawMessage {
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	created := sessionlog.Created{
		Header:        sessionlog.Header{Seq: 1, Type: sessionlog.SessionCreated, Role: "system"},
		SchemaVersion: 1,
		SessionID:     sessionID,
		SpaceID:       spaceID,
		AgentID:       storage.NewShortID(),
		VersionID:     uuid.NewString(),
		ActorID:       actorID,
		EventID:       uuid.NewString(),
		CreatedAt:     time.Now().UTC(),
		Definition:    sessionlog.Definition{ModelConfigID: uuid.NewString(), Platform: "p", PlatformVersion: "v2"},
	}
	imgAtt := sessionlog.Attachment{
		Header: sessionlog.Header{Seq: 2, Type: sessionlog.AttachmentAdded, Role: "system"},
		Value: run.Attachment{
			ID:        uuid.NewString(),
			SessionID: sessionID,
			Name:      "screen.png",
			MediaType: "image/png",
			Size:      int64(len(imgBytes)),
			Path:      relPath,
			Width:     1280,
			Height:    720,
			Ref:       storage.Ref{Role: "attachment", ObjectID: objectID, SHA256: imgSHA},
		},
	}
	legacyAtt := sessionlog.Attachment{
		Header: sessionlog.Header{Seq: 3, Type: sessionlog.AttachmentAdded, Role: "system"},
		Value: run.Attachment{
			ID:        uuid.NewString(),
			SessionID: sessionID,
			Name:      "notes.txt",
			MediaType: "text/plain",
			Size:      int64(len(legacyBytes)),
			Ref:       storage.Ref{Role: "attachment", ObjectID: legacyObjID, SHA256: legacySHA},
		},
	}

	rawImgRecord := encode(imgAtt)
	if strings.Contains(string(rawImgRecord), "src/") || strings.Contains(string(rawImgRecord), "tos://") {
		t.Fatalf("session.jsonl attachment record leaked absolute key/prefix: %s", rawImgRecord)
	}

	logStore := &sessionlog.Store{Root: t.TempDir(), Prefix: "src", Blobs: blobs}
	if err := logStore.Save(ctx, spaceID, sessionID, nil, created, imgAtt, legacyAtt); err != nil {
		t.Fatal(err)
	}
	if err := logStore.Upload(ctx, spaceID, sessionID); err != nil {
		t.Fatal(err)
	}

	rt := &Runtime{Log: logStore}
	s := newConversation()
	records, err := logStore.ReadRemote(ctx, spaceID, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if err := rt.rehydrate(s, records); err != nil {
		t.Fatalf("rehydrate failed: %v", err)
	}
	if got := s.blobs[objectID].Key; got != fullKey {
		t.Fatalf("rehydrated image key = %q, want %q", got, fullKey)
	}
	if got := s.blobs[legacyObjID].Key; got != legacyKey {
		t.Fatalf("rehydrated legacy key = %q, want %q", got, legacyKey)
	}

	// CopySession relocates sibling image blob under target prefix without rewriting session.jsonl.
	dstBlobs := fakes.NewBlobs()
	count, err := rt.CopySession(ctx, dstBlobs, "dst", spaceID, sessionID, func(ctx context.Context, o storage.Object) (storage.Object, error) {
		r, err := blobs.Open(ctx, o.Key, "")
		if err != nil {
			return o, err
		}
		defer r.Close()
		raw, err := io.ReadAll(r)
		if err != nil {
			return o, err
		}
		next := o
		next.Key = "dst/" + strings.TrimPrefix(o.Key, "src/")
		next.URI = dstBlobs.URI(next.Key)
		if _, err := dstBlobs.PutNew(ctx, next.Key, bytes.NewReader(raw), int64(len(raw)), o.MediaType); err != nil {
			return o, err
		}
		return next, nil
	})
	if err != nil || count != 3 {
		t.Fatalf("CopySession failed: count=%d err=%v", count, err)
	}
	dstImgKey := Key("dst", spaceID, "sessions", sessionID, relPath)
	r, err := dstBlobs.Open(ctx, dstImgKey, "")
	if err != nil {
		t.Fatalf("relocated image missing at %q: %v", dstImgKey, err)
	}
	gotBytes, _ := io.ReadAll(r)
	r.Close()
	if !bytes.Equal(gotBytes, imgBytes) {
		t.Fatal("relocated image content mismatch")
	}

	// Tampered relative path in session.jsonl must fail closed.
	badAtt := imgAtt
	badAtt.Value.Path = "../escape.png"
	badConv := newConversation()
	if err := rt.rehydrate(badConv, []json.RawMessage{encode(created), encode(badAtt)}); !errors.Is(err, storage.ErrIntegrity) {
		t.Fatalf("expected ErrIntegrity for path traversal, got %v", err)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type staticCreds struct{}

func (staticCreds) ResolveRunSecret(_ context.Context, _, _ string, m run.ModelConfig) ([]byte, string, int64, error) {
	return []byte("test-key"), m.Endpoint, 1, nil
}

// TestColdRestartNewRunRestoresImageContextAndSendsBase64 verifies that after a
// cold restart (rehydrating purely from session.jsonl + TOS), a new Run in the
// same session restores prior turns' image attachments, calibrates tokens cleanly,
// reloads image bytes from sessions/<id>/images/<obj>.png, and sends Base64 to Ark.
func TestColdRestartNewRunRestoresImageContextAndSendsBase64(t *testing.T) {
	ctx := context.Background()
	blobs := fakes.NewBlobs()
	spaceID := storage.NewShortID()
	sessionID := storage.NewShortID()
	actorID := uuid.NewString()
	run1ID := storage.NewShortID()
	run2ID := storage.NewShortID()
	modelID := uuid.NewString()
	now := time.Now().UTC().Truncate(time.Microsecond)

	// Persist Run 1's image in the sibling images/ directory on TOS.
	imgObjID := uuid.NewString()
	imgBytes := []byte("\x89PNG\r\n\x1a\nfake-cross-run-image-bytes")
	imgSum := sha256.Sum256(imgBytes)
	imgSHA := hex.EncodeToString(imgSum[:])
	relPath := "images/" + imgObjID + ".png"
	fullKey := Key("prod", spaceID, "sessions", sessionID, relPath)
	if _, err := blobs.PutNew(ctx, fullKey, bytes.NewReader(imgBytes), int64(len(imgBytes)), "image/png"); err != nil {
		t.Fatal(err)
	}

	modelCfg := run.ModelConfig{
		ID:              modelID,
		Provider:        "ark",
		ModelID:         "doubao-vision",
		Endpoint:        "https://ark.invalid/api/v3",
		ContextWindow:   128000,
		MaxOutputTokens: 4096,
	}
	att := run.Attachment{
		ID:        uuid.NewString(),
		SessionID: sessionID,
		Name:      "chart.png",
		MediaType: "image/png",
		Size:      int64(len(imgBytes)),
		Path:      relPath,
		Width:     1280,
		Height:    720,
		Ref:       storage.Ref{Role: "attachment", ObjectID: imgObjID, SHA256: imgSHA},
	}

	proj1EventID := uuid.NewString()
	attempt1ID := uuid.NewString()
	step1EventID := uuid.NewString()
	run1UserEventID := uuid.NewString()
	run2UserEventID := uuid.NewString()

	created := sessionlog.Created{
		Header:        sessionlog.Header{Seq: 1, Type: sessionlog.SessionCreated, Role: "system"},
		SchemaVersion: 1,
		SessionID:     sessionID,
		SpaceID:       spaceID,
		AgentID:       storage.NewShortID(),
		VersionID:     uuid.NewString(),
		ActorID:       actorID,
		EventID:       uuid.NewString(),
		CreatedAt:     now,
		Definition: sessionlog.Definition{
			Instructions:    "Analyze images carefully.",
			ModelConfigID:   modelID,
			MaxInputTokens:  100000,
			OutputTokens:    1024,
			Platform:        "MASS",
			PlatformVersion: run.PlatformVersion,
		},
	}
	attAdded := sessionlog.Attachment{
		Header: sessionlog.Header{Seq: 2, Type: sessionlog.AttachmentAdded, Role: "system"},
		Value:  att,
	}
	run1Accepted := sessionlog.Accepted{
		Header:      sessionlog.Header{Seq: 3, Type: sessionlog.RunAccepted, Role: "user", RunID: run1ID},
		AcceptedAt:  now,
		ActorID:     actorID,
		MessageID:   uuid.NewString(),
		UserEventID: run1UserEventID,
		EventID:     uuid.NewString(),
		Message:     sessionlog.Message{Text: "What does this chart show?", Attachments: []run.Attachment{att}},
		Execution:   sessionlog.Execution{Build: "test", Model: modelCfg, ModelAttempts: 1},
	}
	run1Context := &run.Prepared{
		ID:          uuid.NewString(),
		EventID:     proj1EventID,
		Fingerprint: strings.Repeat("a", 64),
		Spec: run.ProjectionSpec{
			Purpose:     "task",
			Through:     3,
			Counter:     "usage-calibrated-v3",
			Renderer:    "mass-context-v4",
			Parser:      1,
			Policy:      hcontext.Policy,
			Epoch:       1,
			ModelSHA256: journal.Digest(modelCfg),
		},
		WireBytes:   400,
		ImageTokens: 1228,
		InputTokens: 1800,
	}
	run1Step := sessionlog.Step{
		Header:            sessionlog.Header{Seq: 4, Type: sessionlog.ModelStep, Role: "assistant", RunID: run1ID},
		Step:              1,
		AttemptID:         attempt1ID,
		Purpose:           "task",
		StartedAt:         now.Add(time.Second),
		StartID:           uuid.NewString(),
		EventID:           step1EventID,
		MessageID:         uuid.NewString(),
		ProjectionEventID: proj1EventID,
		Context:           run1Context,
		Model: trace.Model{
			ID:           modelCfg.ModelID,
			Status:       "succeeded",
			HTTPStatus:   200,
			FinishReason: "stop",
			Text:         "Revenue increased steadily in Q4.",
			Usage:        &trace.Usage{InputTokens: 1400, OutputTokens: 12},
		},
		Tools: []sessionlog.Tool{},
	}
	run1Finished := sessionlog.Finished{
		Header:     sessionlog.Header{Seq: 5, Type: sessionlog.RunFinished, Role: "system", RunID: run1ID},
		Status:     "succeeded",
		EventID:    uuid.NewString(),
		FinishedAt: now.Add(2 * time.Second),
	}
	run2Accepted := sessionlog.Accepted{
		Header:      sessionlog.Header{Seq: 6, Type: sessionlog.RunAccepted, Role: "user", RunID: run2ID},
		AcceptedAt:  now.Add(3 * time.Second),
		ActorID:     actorID,
		MessageID:   uuid.NewString(),
		UserEventID: run2UserEventID,
		EventID:     uuid.NewString(),
		Message:     sessionlog.Message{Text: "Zoom in on the Q4 peak value.", Attachments: []run.Attachment{}},
		Execution:   sessionlog.Execution{Build: "test", Model: modelCfg, ModelAttempts: 1},
	}

	logStore := &sessionlog.Store{Root: t.TempDir(), Prefix: "prod", Blobs: blobs}
	if err := logStore.Save(ctx, spaceID, sessionID, nil, created, attAdded, run1Accepted, run1Step, run1Finished, run2Accepted); err != nil {
		t.Fatal(err)
	}
	if err := logStore.Upload(ctx, spaceID, sessionID); err != nil {
		t.Fatal(err)
	}

	// Simulate cold restart on a fresh instance (empty local dir, empty in-memory maps).
	coldLog := &sessionlog.Store{Root: t.TempDir(), Prefix: "prod", Blobs: blobs}
	coldObjects := &Objects{Authorize: func(context.Context, string, string, bool) error { return nil }}
	coldRT := &Runtime{Objects: coldObjects, Log: coldLog, Recorder: &trace.Recorder{}}

	// Load Run 2 snapshot from the cold rehydrated conversation.
	conv, err := coldRT.lock(ctx, spaceID, sessionID)
	if err != nil {
		t.Fatalf("cold lock/rehydrate failed: %v", err)
	}
	run2Snap := conv.runs[run2ID].view.Snapshot
	conv.Unlock()

	baseContent := &resource.ContentStore{Repo: coldObjects, Blobs: blobs, Prefix: "prod", MaxBytes: storage.MaxContentObjectBytes, Inline: coldRT}
	runJournal, runContent := coldRT.RunServices(run2Snap, baseContent)

	// Project Run 2 context from rehydrated history via mass.Store + pkg/harness/context.
	runStore := &mass.Store{
		Snapshot:         run2Snap,
		Journal:          runJournal,
		Content:          runContent,
		Recorder:         coldRT.Recorder,
		ToolResultLookup: coldRT.ToolResult,
		DefaultSource:    "ark",
	}
	req2 := harness.RunRequest{
		SessionID:      run2Snap.SessionID,
		RunID:          run2Snap.ID,
		PlatformPrompt: "MASS",
		SystemPrompt:   "Analyze images carefully.",
		Model: harness.ModelConfig{
			Provider:        modelCfg.Provider,
			ModelID:         modelCfg.ModelID,
			Endpoint:        modelCfg.Endpoint,
			ContextWindow:   modelCfg.ContextWindow,
			MaxOutputTokens: 1024,
			MaxAttempts:     1,
		},
		Budget: harness.BudgetConfig{MaxInputTokens: 100000, MaxSteps: 4},
	}
	planner := &hcontext.Planner{Store: runStore, Request: req2}
	prepared, err := planner.Prepare(ctx)
	if err != nil {
		t.Fatalf("Prepare for Run 2 failed: %v", err)
	}
	if len(prepared.Messages) != 4 {
		t.Fatalf("Run 2 messages len = %d, want 4 (system, run1 user+img, run1 assistant, run2 user)", len(prepared.Messages))
	}
	if len(prepared.Messages[1].Parts) != 2 || prepared.Messages[1].Parts[1].Type != "image" || prepared.Messages[1].Parts[1].Image.Path != relPath {
		t.Fatalf("Run 1 image part not restored in Run 2 context: %+v", prepared.Messages[1])
	}
	if prepared.Meta.ImageTokens != 1228 {
		t.Fatalf("Run 2 ImageTokens = %d, want 1228", prepared.Meta.ImageTokens)
	}
	// Run 2 should anchor to Run 1's real Usage.Input (1400) + tiny follow-up text delta (NOT re-add 1228).
	if prepared.Meta.InputTokens < 1400 || prepared.Meta.InputTokens > 1700 {
		t.Fatalf("Run 2 InputTokens = %d, expected calibrated near Run 1 anchor 1400", prepared.Meta.InputTokens)
	}

	// Execute Run 2 model call through pkg/harness/model.Gateway -> ark.Client and inspect wire JSON.
	var wireBody []byte
	arkClient := &ark.Client{
		Credentials: mass.NewCredentialFunc(staticCreds{}, run2Snap, nil),
		Base: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			wireBody, _ = io.ReadAll(r.Body)
			return &http.Response{
				StatusCode: 200,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader("data: {\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"Q4 peak is 42M.\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":1480,\"completion_tokens\":8}}\n\ndata: [DONE]\n\n")),
			}, nil
		}),
	}
	gw := &hmodel.Gateway{
		Client:    arkClient,
		Store:     runStore,
		SessionID: run2Snap.SessionID,
		RunID:     run2Snap.ID,
		Model:     req2.Model,
	}
	reply, err := gw.Call(ctx, prepared)
	if err != nil {
		t.Fatalf("Run 2 Gateway.Call failed: %v", err)
	}
	if reply.Message.Content != "Q4 peak is 42M." {
		t.Fatalf("unexpected Run 2 reply: %q", reply.Message.Content)
	}
	wantDataURL := "data:image/png;base64," + base64.StdEncoding.EncodeToString(imgBytes)
	if !bytes.Contains(wireBody, []byte(wantDataURL)) {
		t.Fatalf("Run 2 wire request did not include Run 1 base64 image data URL")
	}
	if !bytes.Contains(wireBody, []byte("Zoom in on the Q4 peak value.")) {
		t.Fatalf("Run 2 wire request missing follow-up text")
	}
}

func TestColdRestartRestoresToolReadImageAndCopySession(t *testing.T) {
	ctx := context.Background()
	blobs := fakes.NewBlobs()
	spaceID := storage.NewShortID()
	sessionID := storage.NewShortID()
	actorID := uuid.NewString()
	run1ID := storage.NewShortID()
	run2ID := storage.NewShortID()
	modelID := uuid.NewString()
	now := time.Now().UTC().Truncate(time.Microsecond)

	imgObjID := uuid.NewString()
	imgBytes := []byte("\xff\xd8\xff\xe0fake-tool-read-jpeg-bytes")
	sum := sha256.Sum256(imgBytes)
	imgSHA := hex.EncodeToString(sum[:])
	relPath := "images/" + imgObjID + ".jpg"
	fullKey := Key("prod", spaceID, "sessions", sessionID, relPath)
	if _, err := blobs.PutNew(ctx, fullKey, bytes.NewReader(imgBytes), int64(len(imgBytes)), "image/jpeg"); err != nil {
		t.Fatal(err)
	}

	modelCfg := run.ModelConfig{ID: modelID, Provider: "ark", ModelID: "doubao-vision", Endpoint: "https://ark.example/api/v3", ContextWindow: 128000, MaxOutputTokens: 4096}
	def := sessionlog.Definition{
		ModelConfigID: modelID,
		Platform:      "platform", Instructions: "agent", PlatformVersion: run.PlatformVersion,
		MaxInputTokens: 64000, OutputTokens: 2048,
	}
	created := sessionlog.Created{
		Header:        sessionlog.Header{Seq: 1, Type: sessionlog.SessionCreated, Role: "system"},
		SchemaVersion: 1,
		SessionID:     sessionID,
		SpaceID:       spaceID,
		AgentID:       storage.NewShortID(),
		VersionID:     uuid.NewString(),
		ActorID:       actorID,
		EventID:       uuid.NewString(),
		CreatedAt:     now,
		Definition:    def,
	}
	r1Accepted := sessionlog.Accepted{
		Header:      sessionlog.Header{Seq: 2, Type: sessionlog.RunAccepted, Role: "user", RunID: run1ID},
		EventID:     uuid.NewString(),
		UserEventID: uuid.NewString(),
		MessageID:   uuid.NewString(),
		ActorID:     actorID,
		AcceptedAt:  now.Add(time.Second),
		Message:     sessionlog.Message{Text: "Check the screenshot."},
		Execution:   sessionlog.Execution{Model: modelCfg, ModelAttempts: 1, Build: "test"},
	}

	callID := uuid.NewString()
	toolMeta, _ := json.Marshal(map[string]any{"path": ".android-ctl/screen-0.jpg", "image_attached": true, "width": 720, "height": 1280})
	toolRes, _ := json.Marshal(run.ToolResult{
		CallID:     callID,
		Status:     "completed",
		Data:       toolMeta,
		SideEffect: "none",
		Complete:   true,
		SourceRefs: []storage.Ref{{Role: "attachment", ObjectID: imgObjID, SHA256: imgSHA}},
		Images: []run.ImagePart{{
			Name:      ".android-ctl/screen-0.jpg",
			MediaType: "image/jpeg",
			Path:      relPath,
			Size:      int64(len(imgBytes)),
			Width:     720,
			Height:    1280,
			Ref:       storage.Ref{Role: "attachment", ObjectID: imgObjID, SHA256: imgSHA},
		}},
	})
	badObjID := uuid.NewString()
	badToolRes, _ := json.Marshal(run.ToolResult{
		CallID:     uuid.NewString(),
		Status:     "completed",
		Data:       json.RawMessage(`{}`),
		SideEffect: "none",
		Complete:   true,
		Images: []run.ImagePart{{
			Name:      "escape.jpg",
			MediaType: "image/jpeg",
			Path:      "../escape.jpg",
			Size:      10,
			Ref:       storage.Ref{Role: "attachment", ObjectID: badObjID, SHA256: imgSHA},
		}},
	})

	r1Step := sessionlog.Step{
		Header:            sessionlog.Header{Seq: 3, Type: sessionlog.ModelStep, Role: "assistant", RunID: run1ID},
		Step:              1,
		AttemptID:         uuid.NewString(),
		Purpose:           "task",
		StartedAt:         now.Add(2 * time.Second),
		StartID:           uuid.NewString(),
		EventID:           uuid.NewString(),
		MessageID:         uuid.NewString(),
		ProjectionEventID: uuid.NewString(),
		Model: trace.Model{
			Status: "succeeded", FinishReason: "tool_calls", DurationMS: 200,
			ToolCalls: []run.NativeToolCall{
				{ID: "call_1", Type: "function", Function: run.NativeFunctionCall{Name: "read_file", Arguments: `{"path":".android-ctl/screen-0.jpg"}`}},
				{ID: "call_2", Type: "function", Function: run.NativeFunctionCall{Name: "read_file", Arguments: `{"path":"escape.jpg"}`}},
			},
		},
		Tools: []sessionlog.Tool{
			{Role: "tool", ToolCallID: "call_1", CallID: callID, Name: "read_file", Status: "completed", Result: toolRes},
			{Role: "tool", ToolCallID: "call_2", CallID: uuid.NewString(), Name: "read_file", Status: "completed", Result: badToolRes},
		},
	}
	r1ReplyStep := sessionlog.Step{
		Header:            sessionlog.Header{Seq: 4, Type: sessionlog.ModelStep, Role: "assistant", RunID: run1ID},
		Step:              2,
		AttemptID:         uuid.NewString(),
		Purpose:           "task",
		StartedAt:         now.Add(3 * time.Second),
		StartID:           uuid.NewString(),
		EventID:           uuid.NewString(),
		MessageID:         uuid.NewString(),
		ProjectionEventID: uuid.NewString(),
		Model:             trace.Model{Status: "succeeded", Text: "I see the login screen.", FinishReason: "stop", DurationMS: 150},
	}
	finalSeq := int64(4)
	r1Finished := sessionlog.Finished{
		Header:        sessionlog.Header{Seq: 5, Type: sessionlog.RunFinished, Role: "system", RunID: run1ID},
		EventID:       uuid.NewString(),
		FinishedAt:    now.Add(4 * time.Second),
		Status:        "succeeded",
		FinalModelSeq: &finalSeq,
	}
	r2Accepted := sessionlog.Accepted{
		Header:      sessionlog.Header{Seq: 6, Type: sessionlog.RunAccepted, Role: "user", RunID: run2ID},
		EventID:     uuid.NewString(),
		UserEventID: uuid.NewString(),
		MessageID:   uuid.NewString(),
		ActorID:     actorID,
		AcceptedAt:  now.Add(5 * time.Second),
		Message:     sessionlog.Message{Text: "What button is at the bottom?"},
		Execution:   sessionlog.Execution{Model: modelCfg, ModelAttempts: 1, Build: "test"},
	}

	writerLog := &sessionlog.Store{Root: t.TempDir(), Prefix: "prod", Blobs: blobs}
	if err := writerLog.Save(ctx, spaceID, sessionID, nil, created, r1Accepted, r1Step, r1ReplyStep, r1Finished, r2Accepted); err != nil {
		t.Fatal(err)
	}
	if err := writerLog.Upload(ctx, spaceID, sessionID); err != nil {
		t.Fatal(err)
	}

	// Cold restart: rehydrate solely from TOS session.jsonl.
	coldObjects := &Objects{Authorize: func(context.Context, string, string, bool) error { return nil }}
	coldRT := &Runtime{
		Objects:  coldObjects,
		Recorder: &trace.Recorder{},
		Log:      &sessionlog.Store{Root: t.TempDir(), Prefix: "prod", Blobs: blobs},
	}
	coldObjects.Lookups = []ObjectLookup{coldRT.Lookup}

	conv, err := coldRT.lock(ctx, spaceID, sessionID)
	if err != nil {
		t.Fatalf("cold lock/rehydrate failed: %v", err)
	}
	if got := conv.blobs[imgObjID].Key; got != fullKey {
		conv.Unlock()
		t.Fatalf("rehydrated tool image key = %q, want %q", got, fullKey)
	}
	if _, leaked := conv.blobs[badObjID]; leaked {
		conv.Unlock()
		t.Fatalf("tampered traversal tool image path must not be registered in s.blobs")
	}
	run2Snap := conv.runs[run2ID].view.Snapshot
	conv.Unlock()

	// Project Run 2 and verify Gateway sends the rehydrated tool image bytes as Base64.
	baseContent := &resource.ContentStore{Repo: coldObjects, Blobs: blobs, Prefix: "prod", MaxBytes: storage.MaxContentObjectBytes, Inline: coldRT}
	runJournal, runContent := coldRT.RunServices(run2Snap, baseContent)
	runStore := &mass.Store{
		Snapshot:         run2Snap,
		Journal:          runJournal,
		Content:          runContent,
		Recorder:         coldRT.Recorder,
		ToolResultLookup: coldRT.ToolResult,
		DefaultSource:    "ark",
	}
	req2 := harness.RunRequest{
		SessionID:      run2Snap.SessionID,
		RunID:          run2Snap.ID,
		PlatformPrompt: "platform",
		SystemPrompt:   "agent",
		Model: harness.ModelConfig{
			Provider:        modelCfg.Provider,
			ModelID:         modelCfg.ModelID,
			Endpoint:        modelCfg.Endpoint,
			ContextWindow:   modelCfg.ContextWindow,
			MaxOutputTokens: 2048,
			MaxAttempts:     1,
		},
		Budget: harness.BudgetConfig{MaxInputTokens: 64000, MaxSteps: 4},
	}
	prepared, err := (&hcontext.Planner{Store: runStore, Request: req2}).Prepare(ctx)
	if err != nil {
		t.Fatalf("Prepare for Run 2 failed: %v", err)
	}

	var wireBody []byte
	arkClient := &ark.Client{
		Credentials: mass.NewCredentialFunc(staticCreds{}, run2Snap, nil),
		Base: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			wireBody, _ = io.ReadAll(r.Body)
			return &http.Response{
				StatusCode: 200,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader("data: {\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"Sign In.\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":1600,\"completion_tokens\":4}}\n\ndata: [DONE]\n\n")),
			}, nil
		}),
	}
	gw := &hmodel.Gateway{
		Client:    arkClient,
		Store:     runStore,
		SessionID: run2Snap.SessionID,
		RunID:     run2Snap.ID,
		Model:     req2.Model,
	}
	if _, err := gw.Call(ctx, prepared); err != nil {
		t.Fatalf("Run 2 Gateway.Call failed: %v", err)
	}
	wantDataURL := "data:image/jpeg;base64," + base64.StdEncoding.EncodeToString(imgBytes)
	if !bytes.Contains(wireBody, []byte(wantDataURL)) {
		t.Fatalf("Run 2 wire request missing Base64 data URL for rehydrated tool image")
	}

	// CopySession (on a finished session log without active run) migrates tool image blob too.
	r2Finished := sessionlog.Finished{
		Header:     sessionlog.Header{Seq: 7, Type: sessionlog.RunFinished, Role: "system", RunID: run2ID},
		Status:     "succeeded",
		EventID:    uuid.NewString(),
		FinishedAt: now.Add(time.Minute),
	}
	copyLog := &sessionlog.Store{Root: t.TempDir(), Prefix: "prod", Blobs: blobs}
	if err := copyLog.Save(ctx, spaceID, sessionID, nil, created, r1Accepted, r1Step, r1ReplyStep, r1Finished, r2Accepted, r2Finished); err != nil {
		t.Fatal(err)
	}
	if err := copyLog.Upload(ctx, spaceID, sessionID); err != nil {
		t.Fatal(err)
	}
	copyRT := &Runtime{Log: copyLog}
	dstBlobs := fakes.NewBlobs()
	if _, err := copyRT.CopySession(ctx, dstBlobs, "dst", spaceID, sessionID, func(ctx context.Context, o storage.Object) (storage.Object, error) {
		r, err := blobs.Open(ctx, o.Key, "")
		if err != nil {
			return o, err
		}
		defer r.Close()
		raw, err := io.ReadAll(r)
		if err != nil {
			return o, err
		}
		next := o
		next.Key = "dst/" + strings.TrimPrefix(o.Key, "prod/")
		next.URI = dstBlobs.URI(next.Key)
		if _, err := dstBlobs.PutNew(ctx, next.Key, bytes.NewReader(raw), int64(len(raw)), o.MediaType); err != nil {
			return o, err
		}
		return next, nil
	}); err != nil {
		t.Fatalf("CopySession failed: %v", err)
	}
	dstKey := Key("dst", spaceID, "sessions", sessionID, relPath)
	r, err := dstBlobs.Open(ctx, dstKey, "")
	if err != nil {
		t.Fatalf("copied tool image missing at %q: %v", dstKey, err)
	}
	copiedBytes, _ := io.ReadAll(r)
	r.Close()
	if !bytes.Equal(copiedBytes, imgBytes) {
		t.Fatalf("copied tool image bytes mismatch")
	}
}

// TestSameRunToolReadImageLoadsInNextModelStep verifies that an image persisted
// by FileService.Read (via activeRun.ReadyObject) is immediately readable via
// ContentStore.Read (committed=true) by Gateway.loadImage on the very next step
// of the SAME Run, before collectStepRecords runs at Run completion.
func TestSameRunToolReadImageLoadsInNextModelStep(t *testing.T) {
	ctx := context.Background()
	blobs := fakes.NewBlobs()
	spaceID := storage.NewShortID()
	sessionID := storage.NewShortID()
	actorID := uuid.NewString()
	runID := storage.NewShortID()
	modelID := uuid.NewString()
	now := time.Now().UTC().Truncate(time.Microsecond)

	modelCfg := run.ModelConfig{
		ID: modelID, Provider: "ark", ModelID: "doubao-vision",
		Endpoint: "https://ark.example/api/v3", ContextWindow: 128000, MaxOutputTokens: 4096,
	}
	created := sessionlog.Created{
		Header:        sessionlog.Header{Seq: 1, Type: sessionlog.SessionCreated, Role: "system"},
		SchemaVersion: 1,
		SessionID:     sessionID,
		SpaceID:       spaceID,
		AgentID:       storage.NewShortID(),
		VersionID:     uuid.NewString(),
		ActorID:       actorID,
		EventID:       uuid.NewString(),
		CreatedAt:     now,
		Definition: sessionlog.Definition{
			ModelConfigID: modelID, Platform: "platform", Instructions: "agent",
			PlatformVersion: run.PlatformVersion, MaxInputTokens: 64000, OutputTokens: 2048,
		},
	}
	accepted := sessionlog.Accepted{
		Header:      sessionlog.Header{Seq: 2, Type: sessionlog.RunAccepted, Role: "user", RunID: runID},
		EventID:     uuid.NewString(),
		UserEventID: uuid.NewString(),
		MessageID:   uuid.NewString(),
		ActorID:     actorID,
		AcceptedAt:  now.Add(time.Second),
		Message:     sessionlog.Message{Text: "Take a screenshot and read it."},
		Execution:   sessionlog.Execution{Model: modelCfg, ModelAttempts: 1, Build: "test"},
	}

	logStore := &sessionlog.Store{Root: t.TempDir(), Prefix: "mass", Blobs: blobs}
	if err := logStore.Save(ctx, spaceID, sessionID, nil, created, accepted); err != nil {
		t.Fatal(err)
	}
	if err := logStore.Upload(ctx, spaceID, sessionID); err != nil {
		t.Fatal(err)
	}

	objs := &Objects{Authorize: func(context.Context, string, string, bool) error { return nil }}
	rt := &Runtime{Objects: objs, Recorder: &trace.Recorder{}, Log: logStore}
	objs.Lookups = []ObjectLookup{rt.Lookup}

	conv, err := rt.lock(ctx, spaceID, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	snap := conv.runs[runID].view.Snapshot
	conv.Unlock()

	baseContent := &resource.ContentStore{
		Repo: objs, Blobs: blobs, Prefix: "mass",
		MaxBytes: storage.MaxContentObjectBytes, Inline: rt,
	}
	runJournal, runContent := rt.RunServices(snap, baseContent)

	// Simulate read_file persisting an image during the active Run via runContent.PutAt.
	imgObjID := uuid.NewString()
	imgBytes := []byte("\xff\xd8\xff\xe0same-run-screenshot-jpeg-bytes")
	relPath := "images/" + imgObjID + ".jpg"
	key := Key("mass", spaceID, "sessions", sessionID, relPath)
	obj, err := runContent.PutAt(ctx, actorID, spaceID, imgObjID, "attachment", "image/jpeg", key, bytes.NewReader(imgBytes))
	if err != nil {
		t.Fatalf("PutAt during active run failed: %v", err)
	}

	// Immediately in the SAME Run (before run finishes), Gateway.Call must be able to load
	// the image through runContent.Read (committed=true) without returning not_found / permission_revoked.
	prepared := harness.PreparedContext{
		Meta: harness.ProjectionMeta{
			ID:      uuid.NewString(),
			EventID: uuid.NewString(),
			Purpose: "task",
			Through: 2,
			Epoch:   1,
		},
		Messages: []harness.Message{
			{Role: "system", Content: "agent"},
			{
				Role:    "user",
				Content: "[MASS tool image (read_file): .android-ctl/screen-0.jpg (image/jpeg, 720x1600)]",
				Parts: []harness.ContentPart{
					{Type: "text", Text: "[MASS tool image (read_file): .android-ctl/screen-0.jpg (image/jpeg, 720x1600)]"},
					{
						Type: "image",
						Image: &harness.ImagePart{
							Name:      ".android-ctl/screen-0.jpg",
							MediaType: "image/jpeg",
							Path:      relPath,
							Size:      obj.Size,
							Width:     720,
							Height:    1600,
							Ref:       harness.BlobRef{ID: obj.ID, SHA256: obj.SHA256, MediaType: "image/jpeg", Size: obj.Size, Path: relPath},
						},
					},
				},
			},
		},
	}

	var wireBody []byte
	arkClient := &ark.Client{
		Credentials: mass.NewCredentialFunc(staticCreds{}, snap, nil),
		Base: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			wireBody, _ = io.ReadAll(r.Body)
			return &http.Response{
				StatusCode: 200,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader("data: {\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"I see the screenshot.\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":1200,\"completion_tokens\":5}}\n\ndata: [DONE]\n\n")),
			}, nil
		}),
	}
	runStore := &mass.Store{
		Snapshot:      snap,
		Journal:       runJournal,
		Content:       runContent,
		Recorder:      rt.Recorder,
		DefaultSource: "ark",
	}
	gw := &hmodel.Gateway{
		Client:    arkClient,
		Store:     runStore,
		SessionID: snap.SessionID,
		RunID:     snap.ID,
		Model: harness.ModelConfig{
			Provider:        modelCfg.Provider,
			ModelID:         modelCfg.ModelID,
			Endpoint:        modelCfg.Endpoint,
			ContextWindow:   modelCfg.ContextWindow,
			MaxOutputTokens: 2048,
			MaxAttempts:     1,
		},
	}
	if _, err := gw.Call(ctx, prepared); err != nil {
		t.Fatalf("same-run Gateway.Call failed to load tool-read image: %v", err)
	}
	wantDataURL := "data:image/jpeg;base64," + base64.StdEncoding.EncodeToString(imgBytes)
	if !bytes.Contains(wireBody, []byte(wantDataURL)) {
		t.Fatalf("same-run wire request missing Base64 data URL for tool-read image")
	}
}
