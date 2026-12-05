package session_test

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/png"
	"io"
	"math/rand/v2"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/imalimin/mass/internal/app/identity"
	"github.com/imalimin/mass/internal/app/session"
	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/domain/storage"
	"github.com/imalimin/mass/internal/journal"
	"github.com/imalimin/mass/internal/resource"
	"github.com/imalimin/mass/tests/fakes"
)

type fakeContentRepo struct {
	objects map[string]storage.Object
	inline  map[string][]byte
}

func (f *fakeContentRepo) BeginObject(_ context.Context, _ string, o storage.Object) (storage.Object, error) {
	f.objects[o.ID] = o
	return o, nil
}
func (f *fakeContentRepo) ReadyObject(_ context.Context, _ string, o storage.Object) error {
	o.State = "ready"
	f.objects[o.ID] = o
	return nil
}
func (f *fakeContentRepo) Object(_ context.Context, _, space, id string, _ bool) (storage.Object, error) {
	o, ok := f.objects[id]
	if !ok || o.SpaceID != space {
		return o, identity.ErrNotFound
	}
	return o, nil
}
func (f *fakeContentRepo) StoreInline(_ context.Context, o storage.Object, raw []byte) error {
	f.inline[o.ID] = append([]byte(nil), raw...)
	return nil
}
func (f *fakeContentRepo) OpenInline(_ context.Context, _, _, id string) (storage.Object, io.ReadCloser, error) {
	raw, ok := f.inline[id]
	if !ok {
		return storage.Object{}, nil, storage.ErrBlobNotFound
	}
	return storage.Object{ID: id, Size: int64(len(raw))}, io.NopCloser(bytes.NewReader(raw)), nil
}

type fakeSessionRepo struct {
	session.Repository
	sess        run.Session
	attachments map[string]run.Attachment
}

func (f *fakeSessionRepo) RuntimeSession(_ context.Context, _, space, id string) (run.Session, error) {
	if space != f.sess.SpaceID || id != f.sess.ID {
		return run.Session{}, identity.ErrNotFound
	}
	return f.sess, nil
}
func (f *fakeSessionRepo) RegisterAttachment(_ context.Context, _, _ string, a run.Attachment) error {
	f.attachments[a.ID] = a
	return nil
}
func (f *fakeSessionRepo) RuntimeAttachment(_ context.Context, _, _, _, id string) (run.Attachment, error) {
	a, ok := f.attachments[id]
	if !ok {
		return a, identity.ErrNotFound
	}
	return a, nil
}
func (f *fakeSessionRepo) FindRuntimeRequest(_ context.Context, _, _, _, _, _ string) (string, string, bool, error) {
	return "", "", false, nil
}
func (f *fakeSessionRepo) AcceptRuntimeRequest(_ context.Context, _, _, _, _, _ string, _ journal.Batch) (string, string, error) {
	return "", "", nil
}

func samplePNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	img.Set(0, 0, color.RGBA{G: 200, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestUploadImageStoresInSessionImagesSubdirAndValidatesLimits(t *testing.T) {
	ctx := context.Background()
	spaceID := storage.NewShortID()
	sessionID := storage.NewShortID()
	actorID := uuid.NewString()

	blobs := fakes.NewBlobs()
	contentRepo := &fakeContentRepo{objects: map[string]storage.Object{}, inline: map[string][]byte{}}
	content := &resource.ContentStore{
		Repo:     contentRepo,
		Blobs:    blobs,
		Prefix:   "prod",
		MaxBytes: storage.MaxContentObjectBytes,
		Inline:   contentRepo,
	}
	sessRepo := &fakeSessionRepo{
		sess:        run.Session{ID: sessionID, SpaceID: spaceID, ActorID: actorID},
		attachments: map[string]run.Attachment{},
	}
	svc := &session.Service{Repo: sessRepo, Content: content}

	pngBytes := samplePNG(t, 640, 360)
	att, err := svc.UploadAttachment(ctx, actorID, spaceID, sessionID, "shot.png", "image/png", bytes.NewReader(pngBytes))
	if err != nil {
		t.Fatalf("UploadAttachment png failed: %v", err)
	}
	wantRel := "images/" + att.Ref.ObjectID + ".png"
	if att.Path != wantRel {
		t.Fatalf("attachment path = %q, want %q", att.Path, wantRel)
	}
	if att.Width != 640 || att.Height != 360 || att.MediaType != "image/png" {
		t.Fatalf("unexpected image metadata: %+v", att)
	}
	storedObj := contentRepo.objects[att.Ref.ObjectID]
	wantKey := "prod/" + spaceID + "/sessions/" + sessionID + "/" + wantRel
	if storedObj.Key != wantKey {
		t.Fatalf("stored TOS key = %q, want %q", storedObj.Key, wantKey)
	}

	// Auto-downgrade a > 3 MiB PNG photo to JPEG <= 3 MiB before persisting to TOS.
	rng := rand.New(rand.NewPCG(7, 13))
	bigImg := image.NewRGBA(image.Rect(0, 0, 1400, 900))
	for i := 0; i < len(bigImg.Pix); i += 4 {
		v := rng.Uint32()
		bigImg.Pix[i] = byte(v)
		bigImg.Pix[i+1] = byte(v >> 8)
		bigImg.Pix[i+2] = byte(v >> 16)
		bigImg.Pix[i+3] = 255
	}
	var bigBuf bytes.Buffer
	if err := (&png.Encoder{CompressionLevel: png.NoCompression}).Encode(&bigBuf, bigImg); err != nil {
		t.Fatal(err)
	}
	if int64(bigBuf.Len()) <= run.MaxImageBytes {
		t.Fatalf("fixture should exceed 3 MiB, got %d", bigBuf.Len())
	}
	downgraded, err := svc.UploadAttachment(ctx, actorID, spaceID, sessionID, "photo.png", "image/png", bytes.NewReader(bigBuf.Bytes()))
	if err != nil {
		t.Fatalf("expected >3 MiB PNG to auto-downgrade to JPEG, got %v", err)
	}
	if downgraded.MediaType != "image/jpeg" || !strings.HasSuffix(downgraded.Path, ".jpg") || downgraded.Size > run.MaxImageBytes {
		t.Fatalf("unexpected downgraded attachment: %+v", downgraded)
	}
	downgradedObj := contentRepo.objects[downgraded.Ref.ObjectID]
	if downgradedObj.Key != "prod/"+spaceID+"/sessions/"+sessionID+"/"+downgraded.Path {
		t.Fatalf("downgraded TOS key = %q, want sibling images/*.jpg", downgradedObj.Key)
	}

	// Reject > MaxImageUploadBytes (20 MiB) raw upload.
	oversize := make([]byte, run.MaxImageUploadBytes+1)
	copy(oversize, pngBytes)
	if _, err := svc.UploadAttachment(ctx, actorID, spaceID, sessionID, "huge.png", "image/png", bytes.NewReader(oversize)); !errors.Is(err, identity.ErrInvalid) {
		t.Fatalf("expected oversize image rejection, got %v", err)
	}
	// Reject SVG image.
	if _, err := svc.UploadAttachment(ctx, actorID, spaceID, sessionID, "bad.svg", "image/svg+xml", strings.NewReader("<svg/>")); !errors.Is(err, identity.ErrInvalid) {
		t.Fatalf("expected svg rejection, got %v", err)
	}
	// Reject spoofed MIME (PNG bytes declared as JPEG).
	if _, err := svc.UploadAttachment(ctx, actorID, spaceID, sessionID, "fake.jpg", "image/jpeg", bytes.NewReader(pngBytes)); !errors.Is(err, identity.ErrInvalid) {
		t.Fatalf("expected mismatched MIME rejection, got %v", err)
	}
	// Reject corrupt bytes declared as PNG.
	if _, err := svc.UploadAttachment(ctx, actorID, spaceID, sessionID, "corrupt.png", "image/png", strings.NewReader("not-a-png")); !errors.Is(err, identity.ErrInvalid) {
		t.Fatalf("expected corrupt png rejection, got %v", err)
	}
}
