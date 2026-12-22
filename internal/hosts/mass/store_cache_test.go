package mass

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/domain/storage"
	"github.com/imalimin/mass/internal/resource"
)

type countingInlineStore struct {
	data  map[string][]byte
	reads atomic.Int32
}

func (c *countingInlineStore) StoreInline(_ context.Context, o storage.Object, raw []byte) error {
	if c.data == nil {
		c.data = map[string][]byte{}
	}
	c.data[o.SpaceID+"/"+o.ID] = append([]byte(nil), raw...)
	return nil
}

func (c *countingInlineStore) OpenInline(_ context.Context, _, space, id string) (storage.Object, io.ReadCloser, error) {
	raw, ok := c.data[space+"/"+id]
	if !ok {
		return storage.Object{}, nil, storage.ErrBlobNotFound
	}
	c.reads.Add(1)
	return storage.Object{SpaceID: space, ID: id, State: "ready", Size: int64(len(raw))}, io.NopCloser(bytes.NewReader(raw)), nil
}

func TestStoreCacheBoundedLRUAndSeparateProjectionMetaCache(t *testing.T) {
	ctx := context.Background()
	inline := &countingInlineStore{data: map[string][]byte{}}
	content := &resource.ContentStore{Inline: inline, MaxBytes: 32 << 20}

	store := &Store{
		Snapshot:      run.Snapshot{ActorID: "act1", SpaceID: "sp1", ID: "run1", SessionID: "sess1"},
		Content:       content,
		CacheMaxBytes: 100, // Small limit to deterministically exercise LRU eviction.
	}

	put := func(id string, body []byte) {
		_ = inline.StoreInline(ctx, storage.Object{SpaceID: "sp1", ID: id}, body)
	}
	put("obj-a", bytes.Repeat([]byte("a"), 60))
	put("obj-b", bytes.Repeat([]byte("b"), 60))
	put("obj-huge", bytes.Repeat([]byte("h"), 150))

	// 1. Reading obj-a populates cache; second read hits cache (no extra backend read).
	if _, err := store.readContent(ctx, "obj-a", 1024); err != nil {
		t.Fatal(err)
	}
	if _, err := store.readContent(ctx, "obj-a", 1024); err != nil {
		t.Fatal(err)
	}
	if inline.reads.Load() != 1 {
		t.Fatalf("expected 1 backend read for cached obj-a, got %d", inline.reads.Load())
	}

	// 2. Reading obj-b (60B) exceeds 100B cap -> evicts obj-a, keeping cacheBytes == 60.
	if _, err := store.readContent(ctx, "obj-b", 1024); err != nil {
		t.Fatal(err)
	}
	store.cacheMu.Lock()
	cacheBytes := store.cacheBytes
	_, hasA := store.cache["obj-a"]
	_, hasB := store.cache["obj-b"]
	store.cacheMu.Unlock()
	if cacheBytes != 60 || hasA || !hasB {
		t.Fatalf("unexpected LRU state: cacheBytes=%d hasA=%v hasB=%v", cacheBytes, hasA, hasB)
	}

	// 3. Oversized object (150B > 100B cap) must bypass cache without evicting obj-b.
	if _, err := store.readContent(ctx, "obj-huge", 1024); err != nil {
		t.Fatal(err)
	}
	store.cacheMu.Lock()
	cacheBytes = store.cacheBytes
	_, hasHuge := store.cache["obj-huge"]
	_, hasB = store.cache["obj-b"]
	store.cacheMu.Unlock()
	if cacheBytes != 60 || hasHuge || !hasB {
		t.Fatalf("oversized read should not pollute cache: cacheBytes=%d hasHuge=%v hasB=%v", cacheBytes, hasHuge, hasB)
	}

	// 4. readProjectionMeta parses ProjectionMeta into projMetaCache without touching Store.cache.
	projRaw, err := json.Marshal(run.Prepared{
		ID:          "proj-1",
		EventID:     "ev-1",
		Fingerprint: "fp-1",
		Spec:        run.ProjectionSpec{Epoch: 2, Purpose: "task"},
		Messages:    []run.Message{{Role: "user", Content: strings.Repeat("x", 4096)}},
	})
	if err != nil {
		t.Fatal(err)
	}
	put("proj-obj", projRaw)
	readsBefore := inline.reads.Load()

	meta1, ok := store.readProjectionMeta(ctx, "proj-obj")
	if !ok || meta1.Epoch != 2 || meta1.ID != "proj-1" {
		t.Fatalf("unexpected projection meta: ok=%v meta=%+v", ok, meta1)
	}
	// Second read must hit projMetaCache (0 additional backend reads).
	meta2, ok := store.readProjectionMeta(ctx, "proj-obj")
	if !ok || meta2.Epoch != 2 || inline.reads.Load() != readsBefore+1 {
		t.Fatalf("expected projMetaCache hit: ok=%v reads=%d want=%d", ok, inline.reads.Load(), readsBefore+1)
	}
	store.cacheMu.Lock()
	_, projInRawCache := store.cache["proj-obj"]
	store.cacheMu.Unlock()
	if projInRawCache {
		t.Fatal("projection raw payload must never be stored in Store.cache")
	}
}
