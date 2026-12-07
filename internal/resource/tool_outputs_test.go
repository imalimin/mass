package resource

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/imalimin/mass/internal/domain/storage"
)

type countingBlobs struct {
	mu         sync.Mutex
	data       map[string][]byte
	openCount  atomic.Int32
	putCount   atomic.Int32
	failUpload atomic.Bool
	openDelay  time.Duration
}

func newCountingBlobs() *countingBlobs {
	return &countingBlobs{data: map[string][]byte{}}
}

func (b *countingBlobs) PutNew(_ context.Context, key string, r io.Reader, _ int64, _ string) (storage.BlobInfo, error) {
	return b.Overwrite(context.Background(), key, r, 0, "")
}

func (b *countingBlobs) Overwrite(_ context.Context, key string, r io.Reader, _ int64, _ string) (storage.BlobInfo, error) {
	b.putCount.Add(1)
	if b.failUpload.Load() {
		return storage.BlobInfo{}, errors.New("tos unavailable")
	}
	raw, err := io.ReadAll(r)
	if err != nil {
		return storage.BlobInfo{}, err
	}
	b.mu.Lock()
	b.data[key] = raw
	b.mu.Unlock()
	return storage.BlobInfo{ETag: "etag"}, nil
}

func (b *countingBlobs) Open(_ context.Context, key, _ string) (io.ReadCloser, error) {
	b.openCount.Add(1)
	if b.openDelay > 0 {
		time.Sleep(b.openDelay)
	}
	b.mu.Lock()
	raw, ok := b.data[key]
	b.mu.Unlock()
	if !ok {
		return nil, storage.ErrBlobNotFound
	}
	return io.NopCloser(bytes.NewReader(raw)), nil
}

func (b *countingBlobs) URI(key string) string         { return "tos://test/" + key }
func (b *countingBlobs) Check(_ context.Context) error { return nil }

func TestToolOutputStoreWriteThroughAndReadThroughCache(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	blobs := newCountingBlobs()
	store := &ToolOutputStore{
		Root:          root,
		Prefix:        "mass",
		Blobs:         blobs,
		MaxSpillBytes: 1 << 20,
		CacheTTL:      time.Hour,
	}
	space := storage.NewShortID()
	session := storage.NewShortID()

	// 1. JSON payload gets .json extension and uploads to sibling tool-outputs/ dir.
	jsonPayload := []byte(`{"items":[1,2,3],"status":"ok"}`)
	spilled, err := store.SaveBytes(ctx, space, session, "call-1", "stdout", jsonPayload, false)
	if err != nil {
		t.Fatalf("SaveBytes failed: %v", err)
	}
	if spilled.Path != "tool-outputs/call-1.stdout.json" {
		t.Fatalf("unexpected relPath: %q", spilled.Path)
	}
	wantKey := "mass/" + space + "/sessions/" + session + "/tool-outputs/call-1.stdout.json"
	if got := blobs.data[wantKey]; !bytes.Equal(got, jsonPayload) {
		t.Fatalf("TOS object mismatch at %q: got %q", wantKey, got)
	}

	// 2. Local cache hit must NOT call TOS Open.
	localPath, err := store.EnsureLocal(ctx, space, session, spilled.Path, spilled.SHA256)
	if err != nil {
		t.Fatalf("EnsureLocal cache hit failed: %v", err)
	}
	if blobs.openCount.Load() != 0 {
		t.Fatalf("expected 0 TOS opens on local cache hit, got %d", blobs.openCount.Load())
	}
	raw, err := os.ReadFile(localPath)
	if err != nil || !bytes.Equal(raw, jsonPayload) {
		t.Fatalf("local cache content mismatch: %q, err=%v", raw, err)
	}

	// 3. Delete local cache -> concurrent EnsureLocal calls trigger only ONE TOS download (singleflight).
	if err := os.Remove(localPath); err != nil {
		t.Fatal(err)
	}
	blobs.openDelay = 30 * time.Millisecond
	var wg sync.WaitGroup
	errs := make([]error, 4)
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			_, errs[idx] = store.EnsureLocal(ctx, space, session, spilled.Path, spilled.SHA256)
		}(i)
	}
	wg.Wait()
	for i, e := range errs {
		if e != nil {
			t.Fatalf("concurrent EnsureLocal[%d] failed: %v", i, e)
		}
	}
	if blobs.openCount.Load() != 1 {
		t.Fatalf("expected singleflight 1 TOS open on cache miss, got %d", blobs.openCount.Load())
	}
	// Subsequent read hits local cache again.
	if _, err := store.EnsureLocal(ctx, space, session, spilled.Path, spilled.SHA256); err != nil {
		t.Fatal(err)
	}
	if blobs.openCount.Load() != 1 {
		t.Fatalf("expected cache hit after download, opens=%d", blobs.openCount.Load())
	}
}

func TestToolOutputStoreRetryAndSafeSweep(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	blobs := newCountingBlobs()
	blobs.failUpload.Store(true)
	store := &ToolOutputStore{
		Root:          root,
		Prefix:        "mass",
		Blobs:         blobs,
		MaxSpillBytes: 1 << 20,
		CacheTTL:      time.Hour,
	}
	space := storage.NewShortID()
	session := storage.NewShortID()

	// Text payload -> .txt; upload fails -> queued for retry, local file still valid.
	spilled, err := store.SaveBytes(ctx, space, session, "call-2", "", []byte("line1\nline2\n"), false)
	if err != nil {
		t.Fatalf("SaveBytes failed: %v", err)
	}
	if spilled.Path != "tool-outputs/call-2.txt" || spilled.Lines != 2 {
		t.Fatalf("unexpected spilled metadata: %+v", spilled)
	}
	local, remote, _ := store.Paths(space, session, spilled.Path)
	// Backdate mtime to test SweepCache refuses to evict pending-upload files.
	oldTime := time.Now().Add(-48 * time.Hour)
	_ = os.Chtimes(local, oldTime, oldTime)
	store.SweepCache(time.Now())
	if _, err := os.Stat(local); err != nil {
		t.Fatalf("pending upload file must not be evicted by SweepCache: %v", err)
	}

	// Recover TOS -> RetryUploads succeeds -> SweepCache now safely evicts local copy.
	blobs.failUpload.Store(false)
	if err := store.RetryUploads(ctx); err != nil {
		t.Fatalf("RetryUploads failed: %v", err)
	}
	if _, ok := blobs.data[remote]; !ok {
		t.Fatalf("expected object %q uploaded after retry", remote)
	}
	store.SweepCache(time.Now())
	if _, err := os.Stat(local); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected uploaded cold cache file to be evicted, err=%v", err)
	}
	// Reading again hydrates from TOS cleanly!
	hydrated, err := store.EnsureLocal(ctx, space, session, spilled.Path, spilled.SHA256)
	if err != nil {
		t.Fatalf("re-hydrate after sweep failed: %v", err)
	}
	if got, _ := os.ReadFile(hydrated); string(got) != "line1\nline2\n" {
		t.Fatalf("re-hydrated content = %q", got)
	}
}

func TestSniffExtensions(t *testing.T) {
	if ext, _ := SniffToolOutputExtension([]byte(`  [{"a":1}]  `)); ext != ".json" {
		t.Fatalf("json ext = %q", ext)
	}
	if ext, _ := SniffToolOutputExtension([]byte("hello world\n")); ext != ".txt" {
		t.Fatalf("txt ext = %q", ext)
	}
	if ext, _ := SniffToolOutputExtension([]byte{0x89, 'P', 'N', 'G', 0x00, 0xff}); ext != ".bin" {
		t.Fatalf("bin ext = %q", ext)
	}
	dir := t.TempDir()
	for name, content := range map[string][]byte{
		"a.tmp": []byte(`{"ok":true}`),
		"b.tmp": []byte(strings.Repeat("日志行\n", 1000)),
		"c.tmp": {0x00, 0x01, 0x02},
	} {
		p := filepath.Join(dir, name)
		_ = os.WriteFile(p, content, 0600)
		got, _ := SniffToolOutputFileExtension(p)
		want := map[string]string{"a.tmp": ".json", "b.tmp": ".txt", "c.tmp": ".bin"}[name]
		if got != want {
			t.Fatalf("SniffToolOutputFileExtension(%s) = %q, want %q", name, got, want)
		}
	}
}

func TestValidateJSONStreamEdgeCases(t *testing.T) {
	largeItems := strings.Repeat(`{"k":"值","n":12345678901234567890},`, 2500)
	largeValidJSON := "[" + strings.TrimSuffix(largeItems, ",") + "]"
	largeTruncatedJSON := "[" + largeItems

	cases := []struct {
		name string
		body string
		want bool
	}{
		{name: "empty_object", body: `{}`, want: true},
		{name: "empty_array", body: `[]`, want: true},
		{name: "whitespace_nested", body: " \n\t {\"a\":[1,true,null,\"x\"]} \n", want: true},
		{name: "large_valid_array", body: largeValidJSON, want: true},
		{name: "unclosed_object", body: `{`, want: false},
		{name: "unclosed_array", body: `[1,`, want: false},
		{name: "unclosed_nested", body: `{"a":[1,2]`, want: false},
		{name: "missing_value", body: `{"a"}`, want: false},
		{name: "missing_value_after_colon", body: `{"a":}`, want: false},
		{name: "non_string_key", body: `{1:2}`, want: false},
		{name: "trailing_comma", body: `{"a":1,}`, want: false},
		{name: "missing_array_comma", body: `[1 2]`, want: false},
		{name: "two_top_level_objects", body: `{} {}`, want: false},
		{name: "trailing_garbage", body: `{"a":1} trailing`, want: false},
		{name: "large_truncated_array", body: largeTruncatedJSON, want: false},
	}

	dir := t.TempDir()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := validateJSONStream(strings.NewReader(tc.body)); got != tc.want {
				t.Fatalf("validateJSONStream(%s) = %v, want %v", tc.name, got, tc.want)
			}
			p := filepath.Join(dir, tc.name+".tmp")
			if err := os.WriteFile(p, []byte(tc.body), 0600); err != nil {
				t.Fatal(err)
			}
			gotExt, _ := SniffToolOutputFileExtension(p)
			wantExt := ".txt"
			if tc.want {
				wantExt = ".json"
			}
			if gotExt != wantExt {
				t.Fatalf("SniffToolOutputFileExtension(%s) = %q, want %q", tc.name, gotExt, wantExt)
			}
		})
	}
}
