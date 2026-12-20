package sessionlog

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/imalimin/mass/internal/domain/storage"
)

type appendCall struct {
	key    string
	offset int64
	length int
}

type statusErr int

func (e statusErr) Error() string   { return "http error" }
func (e statusErr) HTTPStatus() int { return int(e) }

type trackingAppendBlobs struct {
	mu             sync.Mutex
	data           map[string][]byte
	appends        []appendCall
	overwriteCalls int
	sizeCalls      int
	openRangeCalls int
	loseNextAppend bool
	failNextAppend error
}

func newTrackingAppendBlobs() *trackingAppendBlobs {
	return &trackingAppendBlobs{data: map[string][]byte{}}
}

func (b *trackingAppendBlobs) URI(key string) string       { return "tos://test/" + key }
func (b *trackingAppendBlobs) Check(context.Context) error { return nil }
func (b *trackingAppendBlobs) PutNew(_ context.Context, key string, r io.Reader, _ int64, _ string) (storage.BlobInfo, error) {
	raw, err := io.ReadAll(r)
	if err != nil {
		return storage.BlobInfo{}, err
	}
	b.mu.Lock()
	b.data[key] = raw
	b.mu.Unlock()
	return storage.BlobInfo{ETag: "e"}, nil
}
func (b *trackingAppendBlobs) Overwrite(_ context.Context, key string, r io.Reader, _ int64, _ string) (storage.BlobInfo, error) {
	raw, err := io.ReadAll(r)
	if err != nil {
		return storage.BlobInfo{}, err
	}
	b.mu.Lock()
	b.overwriteCalls++
	b.data[key] = raw
	b.mu.Unlock()
	return storage.BlobInfo{ETag: "e"}, nil
}
func (b *trackingAppendBlobs) Open(_ context.Context, key, _ string) (io.ReadCloser, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	raw, ok := b.data[key]
	if !ok {
		return nil, storage.ErrBlobNotFound
	}
	return io.NopCloser(bytes.NewReader(append([]byte(nil), raw...))), nil
}
func (b *trackingAppendBlobs) Size(_ context.Context, key string) (int64, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.sizeCalls++
	raw, ok := b.data[key]
	if !ok {
		return 0, storage.ErrBlobNotFound
	}
	return int64(len(raw)), nil
}
func (b *trackingAppendBlobs) OpenRange(_ context.Context, key string, start, size int64) (io.ReadCloser, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.openRangeCalls++
	raw, ok := b.data[key]
	if !ok {
		return nil, storage.ErrBlobNotFound
	}
	if start < 0 || size < 0 || start+size > int64(len(raw)) {
		return nil, storage.ErrIntegrity
	}
	return io.NopCloser(bytes.NewReader(append([]byte(nil), raw[start:start+size]...))), nil
}
func (b *trackingAppendBlobs) Append(_ context.Context, key string, offset int64, data []byte, _ string) (int64, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.failNextAppend != nil {
		err := b.failNextAppend
		b.failNextAppend = nil
		return 0, err
	}
	existing := b.data[key]
	if int64(len(existing)) != offset {
		return 0, statusErr(409)
	}
	b.appends = append(b.appends, appendCall{key: key, offset: offset, length: len(data)})
	b.data[key] = append(existing, data...)
	if b.loseNextAppend {
		b.loseNextAppend = false
		return 0, io.ErrUnexpectedEOF
	}
	return int64(len(b.data[key])), nil
}

func TestStoreAppendOnlyUploadAndReconciliation(t *testing.T) {
	ctx := context.Background()
	space := storage.NewShortID()
	session := storage.NewShortID()
	runID := storage.NewShortID()
	now := time.Now().UTC().Truncate(time.Microsecond)

	blobs := newTrackingAppendBlobs()
	store := &Store{Root: t.TempDir(), Prefix: "mass", Blobs: blobs}

	created := Created{
		Header:        Header{Seq: 1, Type: SessionCreated, Role: "system"},
		SchemaVersion: 1, SessionID: session, SpaceID: space, CreatedAt: now, ActorID: "actor-1", EventID: uuid.NewString(),
	}
	if err := store.Save(ctx, space, session, nil, created); err != nil {
		t.Fatalf("Save seq 1: %v", err)
	}
	if err := store.Upload(ctx, space, session); err != nil {
		t.Fatalf("Upload seq 1: %v", err)
	}
	if blobs.overwriteCalls != 0 || len(blobs.appends) != 1 || blobs.appends[0].offset != 0 {
		t.Fatalf("expected 1 append at offset 0 and 0 overwrites, got overwrites=%d appends=%+v", blobs.overwriteCalls, blobs.appends)
	}
	line1Len := int64(blobs.appends[0].length)

	// Second commit appends only delta locally and remotely without extra HeadObject.
	raw1, _ := json.Marshal(created)
	records := []json.RawMessage{raw1}
	accepted := Accepted{
		Header:     Header{Seq: 2, Type: RunAccepted, Role: "user", RunID: runID},
		AcceptedAt: now, ActorID: "actor-1", EventID: uuid.NewString(), Message: Message{Text: "hi"},
	}
	sizeCallsBefore := blobs.sizeCalls
	if err := store.Save(ctx, space, session, records, accepted); err != nil {
		t.Fatalf("Save seq 2: %v", err)
	}
	if err := store.Upload(ctx, space, session); err != nil {
		t.Fatalf("Upload seq 2: %v", err)
	}
	if blobs.sizeCalls != sizeCallsBefore {
		t.Fatalf("hot-path Upload should use cached offset without extra Size call, got %d -> %d", sizeCallsBefore, blobs.sizeCalls)
	}
	if len(blobs.appends) != 2 || blobs.appends[1].offset != line1Len {
		t.Fatalf("expected 2nd append at offset %d, got %+v", line1Len, blobs.appends)
	}

	// Third commit: simulate lost append response (server committed bytes, client got EOF).
	raw2, _ := json.Marshal(accepted)
	records = append(records, raw2)
	finished := Finished{
		Header: Header{Seq: 3, Type: RunFinished, Role: "system", RunID: runID},
		Status: "failed", SnapshotError: "workspace_snapshot_failed", FinishedAt: now, EventID: uuid.NewString(),
	}
	if err := store.Save(ctx, space, session, records, finished); err != nil {
		t.Fatalf("Save seq 3: %v", err)
	}
	blobs.loseNextAppend = true
	if err := store.Upload(ctx, space, session); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("expected io.ErrUnexpectedEOF on lost append, got %v", err)
	}
	// Retry reconciles via Size + OpenRange without duplicating bytes.
	if err := store.Upload(ctx, space, session); err != nil {
		t.Fatalf("Retry Upload after lost response failed: %v", err)
	}
	if len(blobs.appends) != 3 {
		t.Fatalf("expected no duplicate append after lost-response reconcile, got %d appends", len(blobs.appends))
	}
	if blobs.openRangeCalls == 0 {
		t.Fatalf("expected OpenRange verification during lost-response reconciliation")
	}

	// Fourth commit: WorkspaceSnapshotAttached appended cleanly, and Diagnostic sanitizes it.
	raw3, _ := json.Marshal(finished)
	records = append(records, raw3)
	attached := SnapshotAttached{
		Header:            Header{Seq: 4, Type: WorkspaceSnapshotAttached, Role: "system", RunID: runID},
		EventID:           uuid.NewString(),
		OccurredAt:        now,
		WorkspaceSnapshot: WorkspaceSnapshot{ID: uuid.NewString(), ArchiveSHA256: strings.Repeat("b", 64), ArchiveSize: 123, Manifest: storage.Manifest{FormatVersion: 1}},
	}
	if err := store.Save(ctx, space, session, records, attached); err != nil {
		t.Fatalf("Save seq 4: %v", err)
	}
	if err := store.Upload(ctx, space, session); err != nil {
		t.Fatalf("Upload seq 4: %v", err)
	}
	if blobs.overwriteCalls != 0 {
		t.Fatalf("expected 0 overwrites across full lifecycle, got %d", blobs.overwriteCalls)
	}

	remoteRecords, err := store.ReadRemote(ctx, space, session)
	if err != nil {
		t.Fatalf("ReadRemote: %v", err)
	}
	if len(remoteRecords) != 4 {
		t.Fatalf("remoteRecords len = %d, want 4", len(remoteRecords))
	}
	diag, err := Diagnostic(remoteRecords, runID)
	if err != nil {
		t.Fatalf("Diagnostic: %v", err)
	}
	if len(diag) != 3 {
		t.Fatalf("diag len = %d, want 3 (accepted, finished, snapshot_attached)", len(diag))
	}
	var diagAttached map[string]any
	if err := json.Unmarshal(diag[2], &diagAttached); err != nil {
		t.Fatalf("unmarshal diag attached: %v", err)
	}
	if diagAttached["type"] != WorkspaceSnapshotAttached || diagAttached["workspace_snapshot_committed"] != true {
		t.Fatalf("unexpected diag attached: %+v", diagAttached)
	}
	if _, hasRaw := diagAttached["workspace_snapshot"]; hasRaw {
		t.Fatalf("diagnostic record leaked raw workspace_snapshot: %+v", diagAttached)
	}
}

func TestStoreSaveMaterializesStaleLocalOnTakeoverAndWriteRemoteIsIdempotent(t *testing.T) {
	ctx := context.Background()
	space := storage.NewShortID()
	session := storage.NewShortID()
	runID := storage.NewShortID()
	now := time.Now().UTC().Truncate(time.Microsecond)

	blobs := newTrackingAppendBlobs()
	nodeA := &Store{Root: t.TempDir(), Prefix: "mass", Blobs: blobs}
	nodeB := &Store{Root: t.TempDir(), Prefix: "mass", Blobs: blobs}

	created := Created{
		Header:        Header{Seq: 1, Type: SessionCreated, Role: "system"},
		SchemaVersion: 1, SessionID: session, SpaceID: space, CreatedAt: now, ActorID: "actor-1", EventID: uuid.NewString(),
	}
	if err := nodeA.Save(ctx, space, session, nil, created); err != nil {
		t.Fatalf("nodeA save 1: %v", err)
	}
	if err := nodeA.Upload(ctx, space, session); err != nil {
		t.Fatalf("nodeA upload 1: %v", err)
	}

	// Node B takes over (no local file), reads from TOS, appends seq 2.
	recFromTOS, err := nodeB.ReadRemote(ctx, space, session)
	if err != nil {
		t.Fatalf("nodeB ReadRemote: %v", err)
	}
	accepted := Accepted{
		Header:     Header{Seq: 2, Type: RunAccepted, Role: "user", RunID: runID},
		AcceptedAt: now, ActorID: "actor-1", EventID: uuid.NewString(), Message: Message{Text: "from nodeB"},
	}
	if err := nodeB.Save(ctx, space, session, recFromTOS, accepted); err != nil {
		t.Fatalf("nodeB save 2: %v", err)
	}
	if err := nodeB.Upload(ctx, space, session); err != nil {
		t.Fatalf("nodeB upload 2: %v", err)
	}

	// Node A reloads from TOS (stale local file only has seq 1) and appends seq 3.
	latest, err := nodeA.ReadRemote(ctx, space, session)
	if err != nil {
		t.Fatalf("nodeA ReadRemote: %v", err)
	}
	finished := Finished{
		Header: Header{Seq: 3, Type: RunFinished, Role: "system", RunID: runID},
		Status: "succeeded", FinishedAt: now, EventID: uuid.NewString(),
	}
	if err := nodeA.Save(ctx, space, session, latest, finished); err != nil {
		t.Fatalf("nodeA save 3: %v", err)
	}
	// Node A's cached offset is stale (seq 1); Upload must recover from 409 via Size and append only seq 3!
	if err := nodeA.Upload(ctx, space, session); err != nil {
		t.Fatalf("nodeA upload 3 after stale cache: %v", err)
	}
	finalRecords, err := nodeA.ReadRemote(ctx, space, session)
	if err != nil || len(finalRecords) != 3 {
		t.Fatalf("finalRecords len=%d err=%v, want 3", len(finalRecords), err)
	}

	// Verify WriteRemote creates an appendable object and is idempotent on retry.
	targetBlobs := newTrackingAppendBlobs()
	localPath, remoteKey, err := nodeA.paths(space, session)
	if err != nil {
		t.Fatalf("paths: %v", err)
	}
	fullBytes, err := os.ReadFile(localPath)
	if err != nil {
		t.Fatalf("read local: %v", err)
	}
	if err := WriteRemote(ctx, targetBlobs, remoteKey, fullBytes); err != nil {
		t.Fatalf("WriteRemote 1: %v", err)
	}
	if err := WriteRemote(ctx, targetBlobs, remoteKey, fullBytes); err != nil {
		t.Fatalf("WriteRemote 2 (idempotent): %v", err)
	}
	if targetBlobs.overwriteCalls != 0 || len(targetBlobs.appends) != 1 {
		t.Fatalf("WriteRemote overwrites=%d appends=%d, want 0/1", targetBlobs.overwriteCalls, len(targetBlobs.appends))
	}
}

func TestUploadNewSkipsHeadAndRecoversFrom409(t *testing.T) {
	ctx := context.Background()
	space := storage.NewShortID()
	session := storage.NewShortID()
	runID := storage.NewShortID()
	now := time.Now().UTC().Truncate(time.Microsecond)

	blobs := newTrackingAppendBlobs()
	store := &Store{Root: t.TempDir(), Prefix: "mass", Blobs: blobs}

	created := Created{
		Header:        Header{Seq: 1, Type: SessionCreated, Role: "system"},
		SchemaVersion: 1, SessionID: session, SpaceID: space, CreatedAt: now, ActorID: "actor-1", EventID: uuid.NewString(),
	}
	accepted := Accepted{
		Header:     Header{Seq: 2, Type: RunAccepted, Role: "user", RunID: runID},
		AcceptedAt: now, ActorID: "actor-1", EventID: uuid.NewString(), Message: Message{Text: "hello"},
	}
	if err := store.Save(ctx, space, session, nil, created, accepted); err != nil {
		t.Fatalf("Save seq 1+2: %v", err)
	}
	if err := store.UploadNew(ctx, space, session); err != nil {
		t.Fatalf("UploadNew: %v", err)
	}
	if blobs.sizeCalls != 0 {
		t.Fatalf("UploadNew should skip speculative HeadObject, got sizeCalls=%d", blobs.sizeCalls)
	}
	if len(blobs.appends) != 1 || blobs.appends[0].offset != 0 {
		t.Fatalf("expected 1 append at offset 0, got %+v", blobs.appends)
	}

	// Simulate another node already uploaded seq 1 while this fresh store tries UploadNew with seq 1+2.
	session2 := storage.NewShortID()
	created2 := created
	created2.SessionID = session2
	raw1, _ := json.Marshal(created2)
	key2 := Key("mass", space, session2)
	blobs.data[key2] = append(append([]byte(nil), raw1...), '\n')

	store2 := &Store{Root: t.TempDir(), Prefix: "mass", Blobs: blobs}
	if err := store2.Save(ctx, space, session2, nil, created2, accepted); err != nil {
		t.Fatalf("Save session2: %v", err)
	}
	if err := store2.UploadNew(ctx, space, session2); err != nil {
		t.Fatalf("UploadNew 409 recovery failed: %v", err)
	}
	if blobs.sizeCalls != 1 {
		t.Fatalf("expected 1 Size call on 409 fallback, got %d", blobs.sizeCalls)
	}
	remoteRecs, err := store2.ReadRemote(ctx, space, session2)
	if err != nil || len(remoteRecs) != 2 {
		t.Fatalf("remote records len=%d err=%v, want 2", len(remoteRecs), err)
	}
}
