package evaluation

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"math/rand/v2"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/imalimin/mass/internal/app/identity"
	sessionapp "github.com/imalimin/mass/internal/app/session"
	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/domain/storage"
)

type memoryBlobStore struct {
	mu    sync.Mutex
	blobs map[string][]byte
}

func newMemoryBlobStore() *memoryBlobStore {
	return &memoryBlobStore{blobs: map[string][]byte{}}
}

func (m *memoryBlobStore) PutNew(_ context.Context, key string, r io.Reader, _ int64, _ string) (storage.BlobInfo, error) {
	data, err := io.ReadAll(r)
	if err != nil {
		return storage.BlobInfo{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.blobs[key] = append([]byte(nil), data...)
	return storage.BlobInfo{ETag: "etag", VersionID: "v1"}, nil
}

func (m *memoryBlobStore) Overwrite(ctx context.Context, key string, r io.Reader, size int64, media string) (storage.BlobInfo, error) {
	return m.PutNew(ctx, key, r, size, media)
}

func (m *memoryBlobStore) Open(_ context.Context, key, _ string) (io.ReadCloser, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	data, ok := m.blobs[key]
	if !ok {
		return nil, storage.ErrBlobNotFound
	}
	return io.NopCloser(bytes.NewReader(append([]byte(nil), data...))), nil
}

func (m *memoryBlobStore) URI(key string) string       { return "tos://test/" + key }
func (m *memoryBlobStore) Check(context.Context) error { return nil }

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func makeTestPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, color.RGBA{R: uint8((x * 13) % 256), G: uint8((y * 29) % 256), B: 180, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func makeLargeNoisyJPEG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	rng := rand.New(rand.NewPCG(42, 99))
	for i := 0; i < len(img.Pix); i += 4 {
		v := rng.Uint32()
		img.Pix[i] = uint8(v)
		img.Pix[i+1] = uint8(v >> 8)
		img.Pix[i+2] = uint8(v >> 16)
		img.Pix[i+3] = 255
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 98}); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestUploadAndOpenEvaluationImage(t *testing.T) {
	blobs := newMemoryBlobStore()
	space := storage.NewShortID()
	svc := &Service{
		Blobs:  blobs,
		Prefix: "mass",
		CheckAccess: func(_ context.Context, actor, targetSpace string, _ bool) error {
			if actor == "actor-1" && targetSpace == space {
				return nil
			}
			return identity.ErrForbidden
		},
	}

	pngBytes := makeTestPNG(t, 64, 48)
	uploaded, err := svc.UploadImage(context.Background(), "actor-1", space, "sample.png", "image/png", bytes.NewReader(pngBytes))
	if err != nil {
		t.Fatalf("UploadImage failed: %v", err)
	}
	if uploaded.Width != 64 || uploaded.Height != 48 || uploaded.MediaType != "image/png" || uploaded.Size != int64(len(pngBytes)) {
		t.Fatalf("unexpected uploaded metadata: %+v", uploaded)
	}
	imgSpace, filename, mediaType, ok := ParseSpaceImageURL(uploaded.URL)
	if !ok || imgSpace != space || mediaType != "image/png" {
		t.Fatalf("unexpected image URL: %s", uploaded.URL)
	}
	if _, exists := blobs.blobs[ImageObjectKey("mass", space, filename)]; !exists {
		t.Fatalf("image not persisted at expected TOS key")
	}

	rc, openMedia, err := svc.OpenImage(context.Background(), "actor-1", space, filename)
	if err != nil {
		t.Fatalf("OpenImage failed: %v", err)
	}
	got, _ := io.ReadAll(rc)
	_ = rc.Close()
	if openMedia != "image/png" || !bytes.Equal(got, pngBytes) {
		t.Fatalf("OpenImage returned wrong bytes or media type: %s (%d bytes)", openMedia, len(got))
	}

	if _, _, err := svc.OpenImage(context.Background(), "stranger", space, filename); !errors.Is(err, identity.ErrForbidden) {
		t.Fatalf("expected ErrForbidden for stranger, got: %v", err)
	}
	if _, _, err := svc.OpenImage(context.Background(), "actor-1", space, "../escape.png"); !errors.Is(err, identity.ErrInvalid) {
		t.Fatalf("expected ErrInvalid for bad filename, got: %v", err)
	}

	largeJPEG := makeLargeNoisyJPEG(t, 3840, 2160)
	if int64(len(largeJPEG)) <= run.MaxImageBytes {
		t.Fatalf("expected test JPEG > 3 MiB, got %d", len(largeJPEG))
	}
	downgraded, err := svc.UploadImage(context.Background(), "actor-1", space, "huge.jpg", "image/jpeg", bytes.NewReader(largeJPEG))
	if err != nil {
		t.Fatalf("UploadImage downgrade failed: %v", err)
	}
	if downgraded.MediaType != "image/jpeg" || downgraded.Size > run.MaxImageBytes || downgraded.Size == 0 {
		t.Fatalf("expected downgraded JPEG <= 3 MiB, got %+v", downgraded)
	}
}

func TestRunCaseUploadsSpaceAndExternalImages(t *testing.T) {
	blobs := newMemoryBlobStore()
	space := storage.NewShortID()
	actor := uuid.NewString()
	agentID := storage.NewShortID()
	versionID := uuid.NewString()

	spacePNG := makeTestPNG(t, 32, 24)
	extPNG := makeTestPNG(t, 40, 30)

	repo := newMemoryRepository()
	var mu sync.Mutex
	type uploadedRec struct {
		session string
		name    string
		media   string
		bytes   []byte
	}
	type submittedRec struct {
		session     string
		text        string
		attachments []string
	}
	var uploads []uploadedRec
	var submits []submittedRec

	var svc *Service
	svc = &Service{
		Repo:   repo,
		Blobs:  blobs,
		Prefix: "mass",
		CheckAccess: func(context.Context, string, string, bool) error {
			return nil
		},
		HTTPClient: &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				switch req.URL.String() {
				case "https://example.test/chart.png":
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"image/png"}},
						Body:       io.NopCloser(bytes.NewReader(extPNG)),
					}, nil
				default:
					return &http.Response{
						StatusCode: http.StatusNotFound,
						Header:     http.Header{},
						Body:       io.NopCloser(strings.NewReader("not found")),
					}, nil
				}
			}),
		},
		Calls: Calls{
			CheckAgent: func(context.Context, string, string, string, string) error { return nil },
			Create: func(_ context.Context, _, _ string, _ sessionapp.CreateInput) (run.Session, error) {
				return run.Session{ID: storage.NewShortID()}, nil
			},
			UploadAttachment: func(_ context.Context, _, _, session, name, media string, source io.Reader) (run.Attachment, error) {
				raw, err := io.ReadAll(source)
				if err != nil {
					return run.Attachment{}, err
				}
				attID := uuid.NewString()
				mu.Lock()
				uploads = append(uploads, uploadedRec{session: session, name: name, media: media, bytes: raw})
				mu.Unlock()
				return run.Attachment{ID: attID, SessionID: session, Name: name, MediaType: media, Size: int64(len(raw))}, nil
			},
			Submit: func(_ context.Context, _, _, session string, in sessionapp.SubmitInput) (run.View, error) {
				mu.Lock()
				submits = append(submits, submittedRec{session: session, text: in.Text, attachments: append([]string(nil), in.Attachments...)})
				mu.Unlock()
				return run.View{Snapshot: run.Snapshot{ID: storage.NewShortID(), CreatedAt: time.Now()}, Status: "succeeded"}, nil
			},
			Run: func(context.Context, string, string, string) (run.View, error) {
				return run.View{Status: "succeeded"}, nil
			},
			Diagnostics: func(context.Context, string, string, []string) ([]json.RawMessage, error) {
				return nil, nil
			},
		},
		pollInterval: 2 * time.Millisecond,
	}

	uploaded, err := svc.UploadImage(context.Background(), actor, space, "local.png", "image/png", bytes.NewReader(spacePNG))
	if err != nil {
		t.Fatal(err)
	}

	repo.dataset = Dataset{
		ID:      storage.NewShortID(),
		SpaceID: space,
		Version: 1,
		Name:    "vision-eval",
		Cases: []Case{
			{
				Turns: []Turn{
					{Content: []Part{
						{Type: "text", Text: "描述本地图"},
						{Type: "image_url", ImageURL: &URL{URL: uploaded.URL}},
					}},
					{Content: []Part{
						{Type: "image_url", ImageURL: &URL{URL: "https://example.test/chart.png"}},
					}},
				},
			},
			{
				Turns: []Turn{
					{Content: []Part{
						{Type: "text", Text: "失效外链"},
						{Type: "image_url", ImageURL: &URL{URL: "https://example.test/missing.png"}},
					}},
				},
			},
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	svc.Start(ctx)
	defer svc.Close(context.Background())

	exp, err := svc.CreateExperiment(context.Background(), actor, space, ExperimentInput{
		DatasetID:      repo.dataset.ID,
		AgentID:        agentID,
		AgentVersionID: versionID,
		Concurrency:    1,
		Key:            "eval-vision-test",
	})
	if err != nil {
		t.Fatalf("CreateExperiment failed: %v", err)
	}
	done := awaitExperiment(t, svc, actor, space, exp.ID, "completed")
	if done.Succeeded != 1 || done.Failed != 1 {
		t.Fatalf("expected 1 succeeded + 1 failed, got %+v", done)
	}
	case1 := done.Result["1"]
	case2 := done.Result["2"]
	if case1.Status != "succeeded" || len(case1.RunIDs) != 2 {
		t.Fatalf("unexpected case 1 progress: %+v", case1)
	}
	if case2.Status != "failed" || case2.FailureStage != "submit_run" || case2.FailureCode != ErrImageFetch.Error() {
		t.Fatalf("unexpected case 2 progress: %+v", case2)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(uploads) != 2 {
		t.Fatalf("expected 2 attachment uploads, got %d", len(uploads))
	}
	if !bytes.Equal(uploads[0].bytes, spacePNG) || uploads[0].media != "image/png" {
		t.Fatalf("first upload mismatch: media=%s len=%d", uploads[0].media, len(uploads[0].bytes))
	}
	if !bytes.Equal(uploads[1].bytes, extPNG) || uploads[1].name != "chart.png" || uploads[1].media != "image/png" {
		t.Fatalf("second upload mismatch: name=%s media=%s len=%d", uploads[1].name, uploads[1].media, len(uploads[1].bytes))
	}
	if len(submits) != 2 {
		t.Fatalf("expected 2 submits, got %d", len(submits))
	}
	if submits[0].text != "描述本地图" || len(submits[0].attachments) != 1 {
		t.Fatalf("unexpected turn 1 submit: %+v", submits[0])
	}
	if submits[1].text != "" || len(submits[1].attachments) != 1 {
		t.Fatalf("unexpected image-only turn 2 submit: %+v", submits[1])
	}
}
