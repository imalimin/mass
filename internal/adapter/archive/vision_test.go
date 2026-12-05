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
	einoadapter "github.com/imalimin/mass/internal/adapter/eino"
	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/domain/storage"
	"github.com/imalimin/mass/internal/journal"
	"github.com/imalimin/mass/internal/resource"
	"github.com/imalimin/mass/internal/resource/sessionlog"
	"github.com/imalimin/mass/internal/resource/trace"
	"github.com/imalimin/mass/internal/runtime/context/projector"
	"github.com/imalimin/mass/internal/runtime/modelgateway"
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

type noopControl struct{}

func (noopControl) Check(context.Context) error                          { return nil }
func (noopControl) Reserve(context.Context, string, string, int64) error { return nil }
func (noopControl) Settle(string, run.Usage) error                       { return nil }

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
			Counter:     projector.Counter,
			Renderer:    projector.Renderer,
			Parser:      1,
			Policy:      projector.Policy,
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

	// Project Run 2 context from rehydrated history.
	events, ranges, through, err := projector.ReadHistory(ctx, runJournal, run2Snap)
	if err != nil {
		t.Fatalf("ReadHistory failed: %v", err)
	}
	proj := &projector.Projector{Content: runContent, ToolResult: coldRT.ToolResult}
	prepared, err := proj.Project(ctx, run2Snap, events, through, nil, ranges)
	if err != nil {
		t.Fatalf("Project for Run 2 failed: %v", err)
	}
	if len(prepared.Messages) != 4 {
		t.Fatalf("Run 2 messages len = %d, want 4 (system, run1 user+img, run1 assistant, run2 user)", len(prepared.Messages))
	}
	if len(prepared.Messages[1].Parts) != 2 || prepared.Messages[1].Parts[1].Type != "image" || prepared.Messages[1].Parts[1].Image.Path != relPath {
		t.Fatalf("Run 1 image part not restored in Run 2 context: %+v", prepared.Messages[1])
	}
	if prepared.ImageTokens != 1228 {
		t.Fatalf("Run 2 ImageTokens = %d, want 1228", prepared.ImageTokens)
	}
	// Run 2 should anchor to Run 1's real Usage.Input (1400) + tiny follow-up text delta (NOT re-add 1228).
	if prepared.InputTokens < 1400 || prepared.InputTokens > 1700 {
		t.Fatalf("Run 2 InputTokens = %d, expected calibrated near Run 1 anchor 1400", prepared.InputTokens)
	}
	prepared.EventID = uuid.NewString()

	// Execute Run 2 model call through Gateway -> ModelTransport and inspect wire JSON.
	var wireBody []byte
	transport := &einoadapter.ModelTransport{
		Base: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			wireBody, _ = io.ReadAll(r.Body)
			return &http.Response{
				StatusCode: 200,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader("data: {\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"Q4 peak is 42M.\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":1480,\"completion_tokens\":8}}\n\ndata: [DONE]\n\n")),
			}, nil
		}),
	}
	gw := &modelgateway.Gateway{
		Journal:     runJournal,
		Content:     runContent,
		Transport:   transport,
		Credentials: staticCreds{},
		Control:     noopControl{},
		Trace:       coldRT.Recorder,
	}
	reply, err := gw.Call(ctx, run2Snap, prepared)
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
