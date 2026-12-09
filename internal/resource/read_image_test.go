package resource_test

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/imalimin/mass/internal/adapter/workspace"
	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/domain/storage"
	"github.com/imalimin/mass/internal/resource"
	"github.com/imalimin/mass/tests/fakes"
)

type memContentRepo struct {
	mu      sync.Mutex
	objects map[string]storage.Object
}

func newMemContentRepo() *memContentRepo {
	return &memContentRepo{objects: map[string]storage.Object{}}
}

func (m *memContentRepo) Object(_ context.Context, _, space, id string, readyOnly bool) (storage.Object, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	o, ok := m.objects[space+"/"+id]
	if !ok || (readyOnly && o.State != "ready") {
		return storage.Object{}, storage.ErrBlobNotFound
	}
	return o, nil
}

func (m *memContentRepo) BeginObject(_ context.Context, _ string, o storage.Object) (storage.Object, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if prev, ok := m.objects[o.SpaceID+"/"+o.ID]; ok {
		return prev, nil
	}
	m.objects[o.SpaceID+"/"+o.ID] = o
	return o, nil
}

func (m *memContentRepo) ReadyObject(_ context.Context, _ string, o storage.Object) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	o.State = "ready"
	m.objects[o.SpaceID+"/"+o.ID] = o
	return nil
}

type stubInline struct{}

func (stubInline) StoreInline(context.Context, storage.Object, []byte) error { return nil }
func (stubInline) OpenInline(context.Context, string, string, string) (storage.Object, io.ReadCloser, error) {
	return storage.Object{}, nil, storage.ErrBlobNotFound
}

func makeTestPNG(t *testing.T, w, h int, noisy bool) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	if noisy {
		rng := rand.New(rand.NewSource(42))
		for i := range img.Pix {
			img.Pix[i] = byte(rng.Intn(256))
		}
	} else {
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				img.SetRGBA(x, y, color.RGBA{R: uint8(x), G: uint8(y), B: 180, A: 255})
			}
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func makeTestJPEG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, color.RGBA{R: 40, G: 120, B: 220, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 85}); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestFileServiceReadImage(t *testing.T) {
	ctx := context.Background()
	ws, err := workspace.New(t.TempDir(), storage.Limits{MaxArchiveFileBytes: 10 << 20, MaxTotalBytes: 64 << 20})
	if err != nil {
		t.Fatal(err)
	}
	defer ws.Close()

	blobs := fakes.NewBlobs()
	repo := newMemContentRepo()
	content := &resource.ContentStore{
		Repo:     repo,
		Blobs:    blobs,
		Prefix:   "prod",
		MaxBytes: storage.MaxContentObjectBytes,
		Inline:   stubInline{},
	}
	fs := &resource.FileService{
		Workspaces: ws,
		Content:    content,
		MaxBytes:   1 << 20,
		Limits:     storage.Limits{MaxArchiveFileBytes: 10 << 20, MaxTotalBytes: 64 << 20},
		Check:      func(context.Context, run.Snapshot) error { return nil },
	}
	snap := run.Snapshot{
		ID:        storage.NewShortID(),
		SpaceID:   storage.NewShortID(),
		SessionID: storage.NewShortID(),
		ActorID:   uuid.NewString(),
	}

	pngBytes := makeTestPNG(t, 64, 48, false)
	jpgBytes := makeTestJPEG(t, 80, 60)
	noisyPNG := makeTestPNG(t, 1200, 1000, true) // > 3 MiB uncompressed noise PNG -> auto-downscaled
	if len(noisyPNG) <= run.MaxImageBytes {
		t.Fatalf("expected noisy PNG > %d bytes, got %d", run.MaxImageBytes, len(noisyPNG))
	}
	corruptPNG := append([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}, []byte("not-valid-ihdr-data")...)

	err = ws.With(ctx, snap.SpaceID, snap.SessionID, func(dir resource.WorkspaceDir) error {
		root := dir.Root().Name()
		if err := os.MkdirAll(filepath.Join(root, ".android-ctl"), 0o755); err != nil {
			return err
		}
		files := map[string][]byte{
			".android-ctl/screen-0.png": pngBytes,
			"capture_no_ext":            jpgBytes,
			"oversized.png":             noisyPNG,
			"corrupt.png":               corruptPNG,
			"notes.txt":                 []byte("hello plain text\n"),
			"blob.bin":                  {0x00, 0x01, 0x02, 0x03, 0xff, 0xfe},
		}
		for rel, body := range files {
			if err := os.WriteFile(filepath.Join(root, rel), body, 0o644); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Standard workspace PNG read -> persists to session images/ & returns ToolResult.Images.
	res, err := fs.Read(ctx, snap, resource.ReadFileInput{Path: ".android-ctl/screen-0.png"})
	if err != nil {
		t.Fatalf("Read png failed: %v", err)
	}
	if res.Status != "completed" || !res.Complete || len(res.Images) != 1 {
		t.Fatalf("unexpected png result: %+v", res)
	}
	img := res.Images[0]
	if img.MediaType != "image/png" || img.Width != 64 || img.Height != 48 || img.Name != ".android-ctl/screen-0.png" {
		t.Fatalf("unexpected ImagePart: %+v", img)
	}
	if !strings.HasPrefix(img.Path, "images/") || !strings.HasSuffix(img.Path, ".png") {
		t.Fatalf("unexpected relative image path: %q", img.Path)
	}
	if len(res.SourceRefs) != 1 || res.SourceRefs[0].ObjectID != img.Ref.ObjectID {
		t.Fatalf("missing SourceRefs: %+v", res.SourceRefs)
	}
	var meta map[string]any
	if err := json.Unmarshal(res.Data, &meta); err != nil {
		t.Fatal(err)
	}
	if meta["image_attached"] != true || meta["path"] != ".android-ctl/screen-0.png" || meta["media_type"] != "image/png" {
		t.Fatalf("unexpected metadata: %+v", meta)
	}
	// Verify stored blob bytes match exactly through ContentStore.Read.
	obj, f, err := content.Read(ctx, snap.ActorID, snap.SpaceID, img.Ref.ObjectID)
	if err != nil {
		t.Fatalf("ContentStore.Read failed: %v", err)
	}
	gotStored, _ := io.ReadAll(f)
	f.Close()
	if !bytes.Equal(gotStored, pngBytes) || obj.SHA256 != img.Ref.SHA256 {
		t.Fatalf("stored png mismatch")
	}

	// 2. Magic-header sniffing works even with no filename extension.
	noExtRes, err := fs.Read(ctx, snap, resource.ReadFileInput{Path: "capture_no_ext"})
	if err != nil {
		t.Fatalf("Read jpeg without ext failed: %v", err)
	}
	if len(noExtRes.Images) != 1 || noExtRes.Images[0].MediaType != "image/jpeg" || !strings.HasSuffix(noExtRes.Images[0].Path, ".jpg") {
		t.Fatalf("expected jpeg detection without extension, got %+v", noExtRes)
	}

	// 3. Explicit byte range bypasses image mode and returns normal range view.
	offset, length := int64(0), int64(16)
	rangeRes, err := fs.Read(ctx, snap, resource.ReadFileInput{
		Path:  ".android-ctl/screen-0.png",
		Range: &run.Range{Offset: &offset, Length: &length},
	})
	if err != nil {
		t.Fatalf("Read png with range failed: %v", err)
	}
	if len(rangeRes.Images) != 0 {
		t.Fatalf("expected no Images when range is specified, got %+v", rangeRes.Images)
	}

	// 4. Oversized (> 3 MiB) PNG is automatically downscaled/compressed to <= 3 MiB.
	bigRes, err := fs.Read(ctx, snap, resource.ReadFileInput{Path: "oversized.png"})
	if err != nil {
		t.Fatalf("Read oversized png failed: %v", err)
	}
	if bigRes.Status != "completed" || len(bigRes.Images) != 1 {
		t.Fatalf("expected downscaled image result, got %+v", bigRes)
	}
	if bigRes.Images[0].Size > run.MaxImageBytes || bigRes.Images[0].MediaType != "image/jpeg" {
		t.Fatalf("expected <= %d bytes jpeg after downscale, got %+v", run.MaxImageBytes, bigRes.Images[0])
	}

	// 5. Corrupt image returns recoverable failed ToolResult.
	corruptRes, err := fs.Read(ctx, snap, resource.ReadFileInput{Path: "corrupt.png"})
	if err != nil {
		t.Fatalf("expected recoverable ToolResult for corrupt image, got error: %v", err)
	}
	if corruptRes.Status != "failed" || corruptRes.Error != "invalid_image" || corruptRes.SideEffect != "none" || len(corruptRes.Images) != 0 {
		t.Fatalf("unexpected corrupt image result: %+v", corruptRes)
	}

	// 6. Plain text and non-image binary files remain unaffected.
	txtRes, err := fs.Read(ctx, snap, resource.ReadFileInput{Path: "notes.txt"})
	if err != nil || len(txtRes.Images) != 0 || txtRes.Status != "completed" {
		t.Fatalf("unexpected text read: res=%+v err=%v", txtRes, err)
	}
	binRes, err := fs.Read(ctx, snap, resource.ReadFileInput{Path: "blob.bin"})
	if err != nil || len(binRes.Images) != 0 || binRes.Status != "completed" {
		t.Fatalf("unexpected binary read: res=%+v err=%v", binRes, err)
	}
}
