package projector_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/domain/storage"
	"github.com/imalimin/mass/internal/journal"
	"github.com/imalimin/mass/internal/resource"
	"github.com/imalimin/mass/internal/runtime/context/projector"
	"github.com/imalimin/mass/tests/fakes"
)

func TestEstimateImagePartTokensAccuracy(t *testing.T) {
	cases := []struct {
		name   string
		img    *run.ImagePart
		wantLo int
		wantHi int
	}{
		{"small_icon_200x200", &run.ImagePart{Width: 200, Height: 200}, 96, 96},
		{"square_512x512", &run.ImagePart{Width: 512, Height: 512}, 393, 393},
		{"square_1024x1024", &run.ImagePart{Width: 1024, Height: 1024}, 1401, 1401},
		{"hd_1280x720", &run.ImagePart{Width: 1280, Height: 720}, 1228, 1228},
		{"fullhd_1920x1080", &run.ImagePart{Width: 1920, Height: 1080}, 2723, 2723},
		{"4k_downscaled_3840x2160", &run.ImagePart{Width: 3840, Height: 2160}, 5000, 5400},
		{"low_detail_2560x1440", &run.ImagePart{Width: 2560, Height: 1440, Detail: "low"}, 1300, 1460},
		{"unknown_dims_fallback", &run.ImagePart{Width: 0, Height: 0}, 1401, 1401},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := projector.EstimateImagePartTokens(tc.img)
			if got < tc.wantLo || got > tc.wantHi {
				t.Fatalf("EstimateImagePartTokens(%+v) = %d, want [%d, %d]", tc.img, got, tc.wantLo, tc.wantHi)
			}
		})
	}
}

func TestImageProjectionAndUsageCalibration(t *testing.T) {
	ctx := context.Background()
	blobs := fakes.NewBlobs()
	repo := objects{}
	content := &resource.ContentStore{Repo: repo, Blobs: blobs, Prefix: "test", MaxBytes: 32 << 20}
	spaceID := storage.NewShortID()
	sessionID := storage.NewShortID()
	actorID := uuid.NewString()

	def := run.Definition{
		Platform: "platform", Instructions: "agent",
		MaxInputTokens: 200000, OutputTokens: 2048,
		Model: run.ModelConfig{ModelID: "doubao-vision", ContextWindow: 256000},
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
	add := func(rid, kind string, v any, refs ...storage.Ref) journal.Event {
		e := journal.New(actorID, kind, rid, v, refs...)
		ev := journal.Event{Proposed: e, SpaceID: spaceID, SessionID: sessionID, Sequence: int64(len(history) + 1)}
		history = append(history, ev)
		return ev
	}

	makeImgAtt := func(name string, w, h int, size int64) run.Attachment {
		objID := uuid.NewString()
		sum := sha256.Sum256([]byte(name + objID))
		return run.Attachment{
			ID:        uuid.NewString(),
			SessionID: sessionID,
			Name:      name,
			MediaType: "image/png",
			Size:      size,
			Path:      "images/" + objID + ".png",
			Width:     w,
			Height:    h,
			Ref:       storage.Ref{Role: "attachment", ObjectID: objID, SHA256: hex.EncodeToString(sum[:])},
		}
	}

	add("", "session.created", journal.SessionData{DefinitionRef: &defRef, DefinitionID: storage.NewShortID(), VersionID: uuid.NewString()}, defRef)

	// Turn 1: text (~4KB) + 1280x720 image (2.5 MiB binary, must NOT bloat WireBytes).
	img1 := makeImgAtt("screen1.png", 1280, 720, 2500000)
	u1Ref := putText(strings.Repeat("analyze this ui bug ", 200))
	u1Ev := add("", "user.message.accepted", journal.UserMessageData{
		ID: uuid.NewString(), ContentID: u1Ref.ObjectID, Attachments: []run.Attachment{img1},
	}, u1Ref, img1.Ref)
	run1 := storage.NewShortID()
	s1 := run.Snapshot{ID: run1, ActorID: actorID, SpaceID: spaceID, SessionID: sessionID, UserEventID: u1Ev.EventID, DefinitionRef: defRef, Definition: def, Profile: "mass-agui-v1", MapperVersion: 1, ParserVersion: 1}
	add(run1, "run.created", journal.RunData{Snapshot: &s1})

	p := &projector.Projector{Content: content}
	step1, err := p.Project(ctx, s1, history, int64(len(history)), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(step1.Messages) != 2 || len(step1.Messages[1].Parts) != 2 {
		t.Fatalf("expected multimodal user message with 2 parts, got %+v", step1.Messages)
	}
	if step1.Messages[1].Parts[0].Type != "text" || step1.Messages[1].Parts[1].Type != "image" || step1.Messages[1].Parts[1].Image.Path != img1.Path {
		t.Fatalf("unexpected parts: %+v", step1.Messages[1].Parts)
	}
	if strings.Contains(step1.Messages[1].Parts[0].Text, "[MASS accepted attachments:") {
		t.Fatalf("image attachment should not be duplicated in text attachment marker: %s", step1.Messages[1].Parts[0].Text)
	}
	if step1.WireBytes > 10000 {
		t.Fatalf("WireBytes polluted by image size: %d", step1.WireBytes)
	}
	if step1.ImageTokens != 1228 {
		t.Fatalf("step1.ImageTokens = %d, want 1228", step1.ImageTokens)
	}
	if step1.InputTokens != step1.WireBytes+len(step1.Messages)*32+128+1228 {
		t.Fatalf("unexpected cold-start InputTokens=%d (wire=%d, img=%d)", step1.InputTokens, step1.WireBytes, step1.ImageTokens)
	}

	// Persist step1 projection and provider usage (~1400 text tokens + ~1180 actual image tokens = 2580).
	step1.ID = uuid.NewString()
	proj1Ref := put(step1)
	proj1Ev := add(run1, "context.projected", journal.ProjectionData{ID: step1.ID, ContentID: proj1Ref.ObjectID, Fingerprint: step1.Fingerprint, Through: step1.Spec.Through, Counter: step1.Spec.Counter, Epoch: step1.Spec.Epoch, Purpose: "task", PrefixChangeReason: step1.Spec.PrefixChangeReason}, proj1Ref)
	attempt1 := uuid.NewString()
	add(run1, "model.attempt.started", journal.AttemptData{ID: attempt1, ProjectionEventID: proj1Ev.EventID, MessageID: uuid.NewString(), Purpose: "task", Source: "ark"})
	realIn1 := int64(2580)
	realOut1 := int64(80)
	reply1 := run.Reply{Message: run.Message{Role: "assistant", Content: "I see the layout overflow."}, FinishReason: "stop", Usage: run.Usage{Input: &realIn1, Output: &realOut1}}
	reply1Ref := put(reply1)
	add(run1, "model.response.completed", journal.ResponseData{AttemptID: attempt1, MessageID: uuid.NewString(), ContentID: reply1Ref.ObjectID, FinishReason: "stop", Usage: reply1.Usage}, reply1Ref)
	add(run1, "run.finished", journal.FinishData{Status: "succeeded"})

	// Turn 2 (same epoch): follow-up text ONLY (no new image). Existing image tokens must NOT be double-counted!
	u2Ref := putText(strings.Repeat("explain the root cause ", 40)) // ~920 bytes
	u2Ev := add("", "user.message.accepted", journal.UserMessageData{ID: uuid.NewString(), ContentID: u2Ref.ObjectID}, u2Ref)
	s2 := s1
	s2.ID = storage.NewShortID()
	s2.UserEventID = u2Ev.EventID
	add(s2.ID, "run.created", journal.RunData{Snapshot: &s2})

	step2, err := p.Project(ctx, s2, history, int64(len(history)), nil)
	if err != nil {
		t.Fatal(err)
	}
	// Expected: AnchorTokens (2580) + ~400 text delta + 0 image delta ≈ 2900..3200.
	if step2.InputTokens < int(realIn1) || step2.InputTokens > int(realIn1)+1200 {
		t.Fatalf("calibrated step2 InputTokens=%d expected near anchor=%d + small text delta", step2.InputTokens, realIn1)
	}

	// Turn 3 (same epoch): image-only turn (empty text + 1024x1024 image = +1401 tokens).
	img2 := makeImgAtt("screen2.png", 1024, 1024, 1800000)
	u3Ref := putText("")
	u3Ev := add("", "user.message.accepted", journal.UserMessageData{
		ID: uuid.NewString(), ContentID: u3Ref.ObjectID, Attachments: []run.Attachment{img2},
	}, u3Ref, img2.Ref)
	s3 := s2
	s3.ID = storage.NewShortID()
	s3.UserEventID = u3Ev.EventID
	add(s3.ID, "run.created", journal.RunData{Snapshot: &s3})

	step3, err := p.Project(ctx, s3, history, int64(len(history)), nil)
	if err != nil {
		t.Fatal(err)
	}
	lastMsg := step3.Messages[len(step3.Messages)-1]
	if len(lastMsg.Parts) != 1 || lastMsg.Parts[0].Type != "image" {
		t.Fatalf("image-only turn should have single image part, got %+v", lastMsg.Parts)
	}
	if step3.ImageTokens != 1228+1401 {
		t.Fatalf("step3.ImageTokens = %d, want %d", step3.ImageTokens, 1228+1401)
	}
	// Delta from step2 should be approximately +1401 (plus tiny message JSON overhead).
	deltaFromStep2 := step3.InputTokens - step2.InputTokens
	if deltaFromStep2 < 1401 || deltaFromStep2 > 1600 {
		t.Fatalf("adding 1024x1024 image increased InputTokens by %d, want ~1401..1600", deltaFromStep2)
	}

	// Short-text + large-image calibration fallback: when actual provider input is
	// smaller than estimated ImageTokens (e.g. a low-cost vision encoder), Calibrate
	// must still preserve AnchorTokens and fall back to a valid text ratio.
	step3.ID = uuid.NewString()
	proj3Ref := put(step3)
	proj3Ev := add(s3.ID, "context.projected", journal.ProjectionData{ID: step3.ID, ContentID: proj3Ref.ObjectID, Fingerprint: step3.Fingerprint, Through: step3.Spec.Through, Counter: step3.Spec.Counter, Epoch: step3.Spec.Epoch, Purpose: "task", PrefixChangeReason: step3.Spec.PrefixChangeReason}, proj3Ref)
	attempt3 := uuid.NewString()
	add(s3.ID, "model.attempt.started", journal.AttemptData{ID: attempt3, ProjectionEventID: proj3Ev.EventID, MessageID: uuid.NewString(), Purpose: "task", Source: "ark"})
	lowVisionIn := int64(2000) // < step3.ImageTokens (2629), still >= WireBytes*0.15
	reply3 := run.Reply{Message: run.Message{Role: "assistant", Content: "noted"}, FinishReason: "stop", Usage: run.Usage{Input: &lowVisionIn, Output: &realOut1}}
	reply3Ref := put(reply3)
	add(s3.ID, "model.response.completed", journal.ResponseData{AttemptID: attempt3, MessageID: uuid.NewString(), ContentID: reply3Ref.ObjectID, FinishReason: "stop", Usage: reply3.Usage}, reply3Ref)
	add(s3.ID, "run.finished", journal.FinishData{Status: "succeeded"})

	cal := p.Calibrate(ctx, s3, history, int64(len(history)), step3.Spec.ModelSHA256)
	if cal == nil || cal.AnchorTokens != int(lowVisionIn) || cal.AnchorImageTokens != step3.ImageTokens {
		t.Fatalf("expected valid multimodal calibration anchor=%d img=%d, got %+v", lowVisionIn, step3.ImageTokens, cal)
	}
	// Cross-epoch trial (ForTrial) dropping Turn 1's image only counts Turn 3's image + calibrated text.
	trial := run.Prepared{
		Spec:     run.ProjectionSpec{Counter: projector.Counter, Epoch: step3.Spec.Epoch + 1},
		Messages: []run.Message{step3.Messages[0], lastMsg},
	}
	projector.FinalizeWithCalibration(&trial, cal.ForTrial())
	if trial.ImageTokens != 1401 {
		t.Fatalf("trial.ImageTokens = %d, want 1401", trial.ImageTokens)
	}
	if trial.InputTokens <= 1401 || trial.InputTokens > 1401+trial.WireBytes+len(trial.Messages)*4+32 {
		t.Fatalf("unexpected cross-epoch trial InputTokens=%d (wire=%d, img=%d)", trial.InputTokens, trial.WireBytes, trial.ImageTokens)
	}
}
