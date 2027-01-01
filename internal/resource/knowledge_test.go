package resource

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"hash/crc64"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/domain/storage"
)

type memKnowledgeBlobs struct {
	mu        sync.Mutex
	objects   map[string][]byte
	openCalls atomic.Int64
	headCalls atomic.Int64
}

func newMemKnowledgeBlobs() *memKnowledgeBlobs {
	return &memKnowledgeBlobs{objects: map[string][]byte{}}
}

func (m *memKnowledgeBlobs) PutNew(_ context.Context, key string, r io.Reader, _ int64, _ string) (storage.BlobInfo, error) {
	b, err := io.ReadAll(r)
	if err != nil {
		return storage.BlobInfo{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, exists := m.objects[key]; exists {
		return storage.BlobInfo{}, storage.ErrConflict
	}
	m.objects[key] = append([]byte(nil), b...)
	return storage.BlobInfo{}, nil
}

func (m *memKnowledgeBlobs) Overwrite(_ context.Context, key string, r io.Reader, _ int64, _ string) (storage.BlobInfo, error) {
	b, err := io.ReadAll(r)
	if err != nil {
		return storage.BlobInfo{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.objects[key] = append([]byte(nil), b...)
	return storage.BlobInfo{}, nil
}

func (m *memKnowledgeBlobs) Open(_ context.Context, key, _ string) (io.ReadCloser, error) {
	m.openCalls.Add(1)
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.objects[key]
	if !ok {
		return nil, storage.ErrBlobNotFound
	}
	return io.NopCloser(bytes.NewReader(append([]byte(nil), b...))), nil
}

func (m *memKnowledgeBlobs) ObjectChecksum(_ context.Context, key string) (int64, uint64, bool, error) {
	m.headCalls.Add(1)
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.objects[key]
	if !ok {
		return 0, 0, false, storage.ErrBlobNotFound
	}
	tbl := crc64.MakeTable(crc64.ECMA)
	return int64(len(b)), crc64.Checksum(b, tbl), true, nil
}

func (m *memKnowledgeBlobs) URI(key string) string       { return "tos://" + key }
func (m *memKnowledgeBlobs) Check(context.Context) error { return nil }

type trackingKnowledgeLocker struct {
	mu   sync.Mutex
	held map[string]bool
}

func (l *trackingKnowledgeLocker) WithKnowledgeLock(_ context.Context, rootSessionID, name string, fn func(context.Context) error) error {
	key := rootSessionID + "/" + name
	l.mu.Lock()
	if l.held == nil {
		l.held = map[string]bool{}
	}
	l.held[key] = true
	l.mu.Unlock()
	defer func() {
		l.mu.Lock()
		delete(l.held, key)
		l.mu.Unlock()
	}()
	return fn(context.Background())
}

func (l *trackingKnowledgeLocker) isHeld(rootSessionID, name string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.held[rootSessionID+"/"+name]
}

func TestKnowledgeStorePathWhitelistKeysQuotaAndLockOrdering(t *testing.T) {
	ctx := context.Background()
	spaceID := "sp22222222222222"
	parentSession := "ss22222222222222"
	epSession := "ep22222222222222"
	blobs := newMemKnowledgeBlobs()
	locker := &trackingKnowledgeLocker{}

	var callbackCalled atomic.Bool
	var lockHeldDuringCallback atomic.Bool
	ks := &KnowledgeStore{
		Prefix:          "prod",
		Blobs:           blobs,
		DistributedLock: locker,
		OnMemoryUpdated: func(_ context.Context, _, rootID, _, _, _, _ string) {
			callbackCalled.Store(true)
			if locker.isHeld(rootID, run.KnowledgeMemoryFile) {
				lockHeldDuringCallback.Store(true)
			}
		},
	}

	parentSnap := run.Snapshot{ID: "rn22222222222222", SpaceID: spaceID, SessionID: parentSession, SessionKind: run.SessionKindStandard}
	epSnap := run.Snapshot{ID: "rn33333333333333", SpaceID: spaceID, SessionID: epSession, ParentSessionID: parentSession, SessionKind: run.SessionKindBackgroundEpisode}

	parentFS := &FileService{Knowledge: ks, Check: func(context.Context, run.Snapshot) error { return nil }}
	epFS := &FileService{Knowledge: ks, Check: func(context.Context, run.Snapshot) error { return nil }}

	// 1. Disallowed paths under $MASS_KNOWLEDGE_DIR must fail deterministically.
	for _, bad := range []string{
		"$MASS_KNOWLEDGE_DIR/other.md",
		"$MASS_KNOWLEDGE_DIR/notes/a.md",
		"$MASS_KNOWLEDGE_DIR/../secret.txt",
		"$MASS_KNOWLEDGE_DIR/AGENDA.md",
	} {
		if _, err := parentFS.Write(ctx, parentSnap, WriteFileInput{Path: bad, Content: "x"}); err == nil || !strings.Contains(err.Error(), "invalid_knowledge_path") {
			t.Fatalf("expected invalid_knowledge_path for %q, got %v", bad, err)
		}
	}

	// 2. MEMORY.md quota (8 KiB) enforced.
	if _, err := parentFS.Write(ctx, parentSnap, WriteFileInput{
		Path:    "$MASS_KNOWLEDGE_DIR/MEMORY.md",
		Content: strings.Repeat("a", run.MaxCoreMemoryBytes+1),
	}); err == nil || !strings.Contains(err.Error(), "knowledge_quota_exceeded") {
		t.Fatalf("expected knowledge_quota_exceeded for oversized MEMORY.md, got %v", err)
	}

	// 3. Parent writes MEMORY.md -> exact TOS key, callback fires AFTER lock release.
	if _, err := parentFS.Write(ctx, parentSnap, WriteFileInput{
		Path:    "$MASS_KNOWLEDGE_DIR/MEMORY.md",
		Content: "## Prefs\n- concise replies\n",
	}); err != nil {
		t.Fatalf("write MEMORY.md: %v", err)
	}
	wantKey := "prod/" + spaceID + "/sessions/" + parentSession + "/knowledge/MEMORY.md"
	if _, ok := blobs.objects[wantKey]; !ok {
		t.Fatalf("expected TOS key %q, got keys=%v", wantKey, blobs.objects)
	}
	if !callbackCalled.Load() {
		t.Fatal("expected OnMemoryUpdated callback to fire")
	}
	if lockHeldDuringCallback.Load() {
		t.Fatal("OnMemoryUpdated MUST run strictly outside the knowledge lock")
	}

	// 4. Episode shares parent's MEMORY.md and KNOWLEDGE.md via ParentSessionID.
	res, err := epFS.Read(ctx, epSnap, ReadFileInput{Path: "$MASS_KNOWLEDGE_DIR/MEMORY.md"})
	if err != nil || !strings.Contains(string(res.Data), "concise replies") {
		t.Fatalf("episode read MEMORY.md failed: res=%s err=%v", res.Data, err)
	}

	// 5. Repeated reads hit CRC64 in-memory cache without extra Blobs.Open downloads.
	opensBefore := blobs.openCalls.Load()
	if _, err := epFS.Read(ctx, epSnap, ReadFileInput{Path: "$MASS_KNOWLEDGE_DIR/MEMORY.md"}); err != nil {
		t.Fatalf("second read failed: %v", err)
	}
	if blobs.openCalls.Load() != opensBefore {
		t.Fatalf("expected CRC64 cache hit with 0 extra Blobs.Open calls, got +%d", blobs.openCalls.Load()-opensBefore)
	}
}

func TestKnowledgeStoreConcurrentImplicitCASGlobAndGrep(t *testing.T) {
	ctx := context.Background()
	spaceID := "sp22222222222222"
	parentSession := "ss22222222222222"
	epSession := "ep22222222222222"
	blobs := newMemKnowledgeBlobs()
	ks := &KnowledgeStore{Blobs: blobs}

	parentSnap := run.Snapshot{ID: "rn22222222222222", SpaceID: spaceID, SessionID: parentSession, SessionKind: run.SessionKindCompanionPrimary}
	epSnap := run.Snapshot{ID: "rn33333333333333", SpaceID: spaceID, SessionID: epSession, ParentSessionID: parentSession, SessionKind: run.SessionKindBackgroundEpisode}

	parentFS := &FileService{Knowledge: ks, Check: func(context.Context, run.Snapshot) error { return nil }}
	epFS := &FileService{Knowledge: ks, Check: func(context.Context, run.Snapshot) error { return nil }}

	// Create KNOWLEDGE.md with two sections.
	initial := "## Section A\nalpha=1\n\n## Section B\nbeta=1\n"
	if _, err := parentFS.Write(ctx, parentSnap, WriteFileInput{Path: "$MASS_KNOWLEDGE_DIR/KNOWLEDGE.md", Content: initial}); err != nil {
		t.Fatalf("initial write: %v", err)
	}

	// Episode reads KNOWLEDGE.md (recording baseline sha).
	if _, err := epFS.Read(ctx, epSnap, ReadFileInput{Path: "$MASS_KNOWLEDGE_DIR/KNOWLEDGE.md"}); err != nil {
		t.Fatalf("ep read: %v", err)
	}

	// Parent edits Section A; Episode concurrently edits Section B -> both succeed without lost update!
	if _, err := parentFS.Edit(ctx, parentSnap, EditInput{
		Path:  "$MASS_KNOWLEDGE_DIR/KNOWLEDGE.md",
		Edits: []Edit{{Old: "alpha=1", New: "alpha=2"}},
	}); err != nil {
		t.Fatalf("parent edit section A: %v", err)
	}
	if _, err := epFS.Edit(ctx, epSnap, EditInput{
		Path:  "$MASS_KNOWLEDGE_DIR/KNOWLEDGE.md",
		Edits: []Edit{{Old: "beta=1", New: "beta=2"}},
	}); err != nil {
		t.Fatalf("ep edit section B: %v", err)
	}

	view, err := ks.Read(ctx, spaceID, parentSession, run.KnowledgeNotesFile)
	if err != nil || !strings.Contains(view.Content, "alpha=2") || !strings.Contains(view.Content, "beta=2") {
		t.Fatalf("expected both section edits preserved, got content=%q err=%v", view.Content, err)
	}

	// Parent now tries blind write_file with stale lastReadSHA -> MUST fail read-before-write CAS!
	if _, err := parentFS.Write(ctx, parentSnap, WriteFileInput{
		Path:    "$MASS_KNOWLEDGE_DIR/KNOWLEDGE.md",
		Content: "overwrite everything",
	}); err == nil || !strings.Contains(err.Error(), "knowledge_conflict") {
		t.Fatalf("expected knowledge_conflict on stale write_file, got %v", err)
	}

	// Glob & Grep across $MASS_KNOWLEDGE_DIR.
	globRes, err := parentFS.Glob(ctx, parentSnap, GlobInput{Path: "$MASS_KNOWLEDGE_DIR", Pattern: "*.md"})
	if err != nil {
		t.Fatalf("glob knowledge: %v", err)
	}
	var globOut struct {
		Matches []string `json:"matches"`
	}
	_ = json.Unmarshal(globRes.Data, &globOut)
	if len(globOut.Matches) != 1 || globOut.Matches[0] != "$MASS_KNOWLEDGE_DIR/KNOWLEDGE.md" {
		t.Fatalf("unexpected glob matches: %v", globOut.Matches)
	}

	grepRes, err := epFS.Grep(ctx, epSnap, GrepInput{Path: "$MASS_KNOWLEDGE_DIR", Pattern: "beta=2"})
	if err != nil {
		t.Fatalf("grep knowledge: %v", err)
	}
	if !strings.Contains(string(grepRes.Data), "$MASS_KNOWLEDGE_DIR/KNOWLEDGE.md") || !strings.Contains(string(grepRes.Data), "beta=2") {
		t.Fatalf("unexpected grep output: %s", grepRes.Data)
	}

	// Reading missing MEMORY.md returns file_not_found with a helpful creation hint.
	_, err = parentFS.Read(ctx, parentSnap, ReadFileInput{Path: "$MASS_KNOWLEDGE_DIR/MEMORY.md"})
	var te *run.ToolError
	if !errors.As(err, &te) || te.Code != "file_not_found" || !strings.Contains(te.Detail, "has not been created yet (empty); create it with write_file when needed.") {
		t.Fatalf("expected file_not_found ToolError with detail for missing MEMORY.md, got %v", err)
	}
}

func TestKnowledgeQuotaConfigurableTipsLegacyShrinkAndOutline(t *testing.T) {
	ctx := context.Background()
	spaceID := "sp22222222222222"
	sessionID := "ss22222222222222"
	blobs := newMemKnowledgeBlobs()
	ks := &KnowledgeStore{
		Blobs:             blobs,
		MemoryMaxBytes:    2048,
		KnowledgeMaxBytes: 8192,
	}
	snap := run.Snapshot{ID: "rn22222222222222", SpaceID: spaceID, SessionID: sessionID, SessionKind: run.SessionKindStandard}
	fs := &FileService{Knowledge: ks, ReadPreviewBytes: 16384, Check: func(context.Context, run.Snapshot) error { return nil }}

	// 1. MEMORY.md write exceeding configured 2048-byte limit fails with actionable tips.
	_, err := fs.Write(ctx, snap, WriteFileInput{
		Path:    "$MASS_KNOWLEDGE_DIR/MEMORY.md",
		Content: strings.Repeat("m", 2100),
	})
	var te *run.ToolError
	if !errors.As(err, &te) || te.Code != "knowledge_quota_exceeded" || !strings.Contains(te.Detail, "Tips:") || !strings.Contains(te.Detail, "KNOWLEDGE.md") {
		t.Fatalf("expected MEMORY.md knowledge_quota_exceeded with tips, got %v", err)
	}

	// 2. MEMORY.md edit pushing size over configured limit also returns tips.
	if _, err := fs.Write(ctx, snap, WriteFileInput{
		Path:    "$MASS_KNOWLEDGE_DIR/MEMORY.md",
		Content: "## Prefs\n" + strings.Repeat("x", 1600) + "\nEND\n",
	}); err != nil {
		t.Fatalf("initial MEMORY.md write: %v", err)
	}
	_, err = fs.Edit(ctx, snap, EditInput{
		Path:  "$MASS_KNOWLEDGE_DIR/MEMORY.md",
		Edits: []Edit{{Old: "END", New: strings.Repeat("y", 600)}},
	})
	if !errors.As(err, &te) || te.Code != "knowledge_quota_exceeded" || !strings.Contains(te.Detail, "Tips:") {
		t.Fatalf("expected MEMORY.md edit knowledge_quota_exceeded with tips, got %v", err)
	}

	// 3. Seed a legacy oversized KNOWLEDGE.md (12 KiB > 8 KiB configured limit) directly in TOS.
	var legacy strings.Builder
	legacy.WriteString("# Knowledge Index\n\n## Section One\n")
	legacy.WriteString(strings.Repeat("legacy detail line 0123456789\n", 260)) // ~7.8 KiB
	legacy.WriteString("\n## Old Bulk Log\nOLD_BLOCK_START\n")
	legacy.WriteString(strings.Repeat("stale log entry 0123456789\n", 180)) // ~4.8 KiB
	legacy.WriteString("OLD_BLOCK_END\n## Tail\nTAIL_MARKER\n")
	legacyKey := ks.Key(spaceID, sessionID, run.KnowledgeNotesFile)
	blobs.objects[legacyKey] = []byte(legacy.String())

	// 4. Legacy oversized KNOWLEDGE.md remains readable, capped at 6 KiB on unranged read, with Markdown outline.
	readRes, err := fs.Read(ctx, snap, ReadFileInput{Path: "$MASS_KNOWLEDGE_DIR/KNOWLEDGE.md"})
	if err != nil {
		t.Fatalf("read legacy oversized KNOWLEDGE.md failed: %v", err)
	}
	var readPayload struct {
		Content   string   `json:"content"`
		Truncated bool     `json:"truncated"`
		Outline   []string `json:"outline"`
	}
	if err := json.Unmarshal(readRes.Data, &readPayload); err != nil {
		t.Fatal(err)
	}
	if !readPayload.Truncated || len(readPayload.Content) > 6<<10 {
		t.Fatalf("expected unranged KNOWLEDGE.md read capped at 6 KiB, truncated=%v len=%d", readPayload.Truncated, len(readPayload.Content))
	}
	joinedOutline := strings.Join(readPayload.Outline, "\n")
	if !strings.Contains(joinedOutline, "## Section One") || !strings.Contains(joinedOutline, "## Old Bulk Log") || !strings.Contains(joinedOutline, "## Tail") {
		t.Fatalf("expected full markdown outline in truncated KNOWLEDGE.md read, got %v", readPayload.Outline)
	}

	// 5. Growing legacy oversized KNOWLEDGE.md fails with tips + shrink-allowed note.
	_, err = fs.Edit(ctx, snap, EditInput{
		Path:  "$MASS_KNOWLEDGE_DIR/KNOWLEDGE.md",
		Edits: []Edit{{Old: "TAIL_MARKER", New: "TAIL_MARKER\n" + strings.Repeat("extra", 200)}},
	})
	if !errors.As(err, &te) || te.Code != "knowledge_quota_exceeded" || !strings.Contains(te.Detail, "Tips:") || !strings.Contains(te.Detail, "strictly reduce") {
		t.Fatalf("expected KNOWLEDGE.md quota error with tips + shrink note, got %v", err)
	}

	// 6. Multi-edit batch whose net effect shrinks (even if bottom edit adds bytes and top edit deletes more) succeeds!
	oldBulk := "OLD_BLOCK_START\n" + strings.Repeat("stale log entry 0123456789\n", 180) + "OLD_BLOCK_END"
	editRes, err := fs.Edit(ctx, snap, EditInput{
		Path: "$MASS_KNOWLEDGE_DIR/KNOWLEDGE.md",
		Edits: []Edit{
			{Old: oldBulk, New: "archived to shared/log.md"},
			{Old: "TAIL_MARKER", New: "TAIL_MARKER_UPDATED\n" + strings.Repeat("z", 100)},
		},
	})
	if err != nil {
		t.Fatalf("net-shrinking multi-edit on oversized KNOWLEDGE.md failed: %v", err)
	}
	var editPayload struct {
		Size        int64  `json:"size"`
		LimitBytes  int64  `json:"limit_bytes"`
		SizeWarning string `json:"size_warning"`
	}
	_ = json.Unmarshal(editRes.Data, &editPayload)
	if editPayload.LimitBytes != 8192 || editPayload.Size > 8192 || editPayload.SizeWarning == "" {
		t.Fatalf("expected size <= 8192 with >=75%% size_warning, got %+v", editPayload)
	}
}
