package resource_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/imalimin/mass/internal/adapter/workspace"
	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/domain/storage"
	"github.com/imalimin/mass/internal/journal"
	"github.com/imalimin/mass/internal/resource"
)

type spyWorkspaceRepo struct {
	baseSnapshotCalls int
	appendCalls       int
}

func (s *spyWorkspaceRepo) RunBaseSnapshot(context.Context, run.Snapshot) (storage.Snapshot, error) {
	s.baseSnapshotCalls++
	return storage.Snapshot{}, nil
}

func (s *spyWorkspaceRepo) AppendEvents(_ context.Context, _ string, b journal.Batch) ([]journal.Event, error) {
	s.appendCalls++
	out := make([]journal.Event, len(b.Events))
	for i, e := range b.Events {
		out[i] = journal.Event{Proposed: e, SpaceID: b.SpaceID, SessionID: b.SessionID, Sequence: int64(i + 1)}
	}
	return out, nil
}

func (s *spyWorkspaceRepo) ReadEvents(context.Context, string, string, string, int64, *int64, int) (journal.Page, error) {
	return journal.Page{}, nil
}

func TestEnsureEmptyWorkspaceFastPathAndDirtyRecovery(t *testing.T) {
	ctx := context.Background()
	baseDir := t.TempDir()
	mgr, err := workspace.New(baseDir, storage.Limits{MaxArchiveFileBytes: 1 << 20, MaxTotalBytes: 4 << 20})
	if err != nil {
		t.Fatalf("workspace.New: %v", err)
	}
	defer mgr.Close()

	spy := &spyWorkspaceRepo{}
	rw := &resource.RunWorkspaces{
		Workspaces: mgr,
		Repo:       spy,
		Journal:    &journal.Journal{Repo: spy},
		Limits:     storage.Limits{MaxArchiveFileBytes: 1 << 20, MaxTotalBytes: 4 << 20},
	}

	spaceID := storage.NewShortID()
	sessionID := storage.NewShortID()
	snap := run.Snapshot{
		ID: storage.NewShortID(), SpaceID: spaceID, SessionID: sessionID, ActorID: uuid.NewString(),
	}

	// Case 1: Brand-new empty workspace skips RunBaseSnapshot and workspace.restored append.
	missing, err := rw.Ensure(ctx, snap)
	if err != nil || len(missing) != 0 {
		t.Fatalf("Ensure empty workspace: missing=%v err=%v", missing, err)
	}
	if spy.baseSnapshotCalls != 0 {
		t.Fatalf("expected 0 RunBaseSnapshot calls for fresh empty workspace, got %d", spy.baseSnapshotCalls)
	}
	if spy.appendCalls != 0 {
		t.Fatalf("expected 0 workspace.restored appends for fresh empty workspace, got %d", spy.appendCalls)
	}
	if !rw.Available(spaceID, sessionID) {
		t.Fatal("expected workspace to be marked Available after Ensure")
	}

	// Case 2: Pre-existing dirty directory after restart (!Available) must prune files and emit workspace.restored.
	rw.Forget(spaceID, sessionID)
	dirtyFile := filepath.Join(baseDir, spaceID+"_"+sessionID, "stale.txt")
	if err := os.WriteFile(dirtyFile, []byte("leftover"), 0o600); err != nil {
		t.Fatalf("write dirty file: %v", err)
	}
	if _, err := rw.Ensure(ctx, snap); err != nil {
		t.Fatalf("Ensure dirty workspace: %v", err)
	}
	if _, err := os.Stat(dirtyFile); !os.IsNotExist(err) {
		t.Fatalf("expected dirty file to be pruned, stat err=%v", err)
	}
	if spy.appendCalls != 1 {
		t.Fatalf("expected 1 workspace.restored append when pruning dirty dir, got %d", spy.appendCalls)
	}
}

func TestCloneLiveInheritsInFlightParentFiles(t *testing.T) {
	ctx := context.Background()
	baseDir := t.TempDir()
	mgr, err := workspace.New(baseDir, storage.Limits{MaxArchiveFileBytes: 1 << 20, MaxTotalBytes: 4 << 20})
	if err != nil {
		t.Fatalf("workspace.New: %v", err)
	}
	defer mgr.Close()

	spy := &spyWorkspaceRepo{}
	rw := &resource.RunWorkspaces{
		Workspaces: mgr,
		Repo:       spy,
		Journal:    &journal.Journal{Repo: spy},
		Limits:     storage.Limits{MaxArchiveFileBytes: 1 << 20, MaxTotalBytes: 4 << 20},
	}

	spaceID := storage.NewShortID()
	parentSession := storage.NewShortID()
	childSession := storage.NewShortID()

	// Empty / nonexistent parent returns cloned=false without error.
	if cloned, err := rw.CloneLive(ctx, spaceID, parentSession, childSession); err != nil || cloned {
		t.Fatalf("expected (false, nil) for missing parent workspace, got (%t, %v)", cloned, err)
	}

	// Simulate an in-flight parent run writing data/sales_q4.csv before finishing.
	parentSnap := run.Snapshot{ID: storage.NewShortID(), SpaceID: spaceID, SessionID: parentSession, ActorID: uuid.NewString()}
	if _, err := rw.Ensure(ctx, parentSnap); err != nil {
		t.Fatalf("Ensure parent: %v", err)
	}
	wantCSV := "month,region,revenue\n2026-10,North,12000\n"
	parentCSV := filepath.Join(baseDir, spaceID+"_"+parentSession, "data", "sales_q4.csv")
	if err := os.MkdirAll(filepath.Dir(parentCSV), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(parentCSV, []byte(wantCSV), 0o600); err != nil {
		t.Fatal(err)
	}

	cloned, err := rw.CloneLive(ctx, spaceID, parentSession, childSession)
	if err != nil || !cloned {
		t.Fatalf("CloneLive failed: cloned=%t err=%v", cloned, err)
	}
	if !rw.Available(spaceID, childSession) {
		t.Fatal("expected child workspace to be marked Available after CloneLive")
	}

	// Child run starts with BaseSnapshotID="" and must keep the cloned live file intact.
	childSnap := run.Snapshot{ID: storage.NewShortID(), SpaceID: spaceID, SessionID: childSession, ActorID: parentSnap.ActorID}
	if _, err := rw.Ensure(ctx, childSnap); err != nil {
		t.Fatalf("Ensure child: %v", err)
	}
	if spy.baseSnapshotCalls != 0 {
		t.Fatalf("expected 0 RunBaseSnapshot calls for cloned live child, got %d", spy.baseSnapshotCalls)
	}
	gotCSV, err := os.ReadFile(filepath.Join(baseDir, spaceID+"_"+childSession, "data", "sales_q4.csv"))
	if err != nil {
		t.Fatalf("child missing cloned file: %v", err)
	}
	if string(gotCSV) != wantCSV {
		t.Fatalf("cloned CSV mismatch: got %q want %q", string(gotCSV), wantCSV)
	}
}

type memBlobStore struct {
	data  map[string][]byte
	opens map[string]int
}

func (m *memBlobStore) PutNew(_ context.Context, key string, r io.Reader, _ int64, _ string) (storage.BlobInfo, error) {
	b, err := io.ReadAll(r)
	if err != nil {
		return storage.BlobInfo{}, err
	}
	if m.data == nil {
		m.data = map[string][]byte{}
	}
	m.data[key] = b
	return storage.BlobInfo{ETag: "etag"}, nil
}

func (m *memBlobStore) Overwrite(ctx context.Context, key string, r io.Reader, size int64, media string) (storage.BlobInfo, error) {
	return m.PutNew(ctx, key, r, size, media)
}

func (m *memBlobStore) Open(_ context.Context, key, _ string) (io.ReadCloser, error) {
	if m.opens == nil {
		m.opens = map[string]int{}
	}
	m.opens[key]++
	b, ok := m.data[key]
	if !ok {
		return nil, storage.ErrBlobNotFound
	}
	return io.NopCloser(bytes.NewReader(b)), nil
}

func (m *memBlobStore) URI(key string) string  { return "tos://test/" + key }
func (m *memBlobStore) Check(context.Context) error { return nil }

type sharedTestContentRepo struct {
	objects map[string]storage.Object
}

func (r *sharedTestContentRepo) Object(_ context.Context, _, _, id string, _ bool) (storage.Object, error) {
	o, ok := r.objects[id]
	if !ok {
		return storage.Object{}, storage.ErrBlobNotFound
	}
	return o, nil
}

func (r *sharedTestContentRepo) SessionObject(_ context.Context, _, _, _, id string) (storage.Object, error) {
	o, ok := r.objects[id]
	if !ok {
		return storage.Object{}, storage.ErrBlobNotFound
	}
	return o, nil
}

func (r *sharedTestContentRepo) BeginObject(_ context.Context, _ string, o storage.Object) (storage.Object, error) {
	if r.objects == nil {
		r.objects = map[string]storage.Object{}
	}
	r.objects[o.ID] = o
	return o, nil
}

func (r *sharedTestContentRepo) ReadyObject(_ context.Context, _ string, o storage.Object) error {
	r.objects[o.ID] = o
	return nil
}

type sharedSnapshotWorkspaceRepo struct {
	spyWorkspaceRepo
	latestBySession map[string]storage.Snapshot
	baseByID        map[string]storage.Snapshot
	latestCalls     int
}

func (r *sharedSnapshotWorkspaceRepo) RunBaseSnapshot(_ context.Context, s run.Snapshot) (storage.Snapshot, error) {
	r.baseSnapshotCalls++
	if snap, ok := r.baseByID[s.BaseSnapshotID]; ok {
		return snap, nil
	}
	return storage.Snapshot{}, nil
}

func (r *sharedSnapshotWorkspaceRepo) LatestSessionSnapshot(_ context.Context, _, _, sessionID string) (storage.Snapshot, error) {
	r.latestCalls++
	if snap, ok := r.latestBySession[sessionID]; ok {
		return snap, nil
	}
	return storage.Snapshot{}, nil
}

func TestEnsureBackgroundEpisodeInheritsParentSharedFromTOS(t *testing.T) {
	ctx := context.Background()
	limits := storage.Limits{MaxArchiveFileBytes: 1 << 20, MaxTotalBytes: 4 << 20}
	baseDir := t.TempDir()
	mgr, err := workspace.New(baseDir, limits)
	if err != nil {
		t.Fatalf("workspace.New: %v", err)
	}
	defer mgr.Close()

	blobs := &memBlobStore{data: map[string][]byte{}, opens: map[string]int{}}
	contentRepo := &sharedTestContentRepo{objects: map[string]storage.Object{}}
	content := &resource.ContentStore{Repo: contentRepo, Blobs: blobs, MaxBytes: 4 << 20}

	putParentSnapshot := func(spaceID, parentSessionID string, files map[string]string) (storage.Snapshot, string) {
		tmpMgr, err := workspace.New(t.TempDir(), limits)
		if err != nil {
			t.Fatal(err)
		}
		defer tmpMgr.Close()
		var archiveBytes []byte
		var manifest storage.Manifest
		if err := tmpMgr.With(ctx, spaceID, parentSessionID, func(dir resource.WorkspaceDir) error {
			for p, body := range files {
				parentDir := filepath.Dir(p)
				if parentDir != "." {
					cur := ""
					for _, seg := range filepath.SplitList(parentDir) {
						_ = seg
					}
					parts := bytes.Split([]byte(filepath.ToSlash(parentDir)), []byte("/"))
					for _, part := range parts {
						if cur == "" {
							cur = string(part)
						} else {
							cur += "/" + string(part)
						}
						_ = dir.Root().Mkdir(cur, 0700)
					}
				}
				if err := dir.Root().WriteFile(p, []byte(body), 0600); err != nil {
					return err
				}
			}
			f, m, err := dir.Pack(ctx, nil)
			if err != nil {
				return err
			}
			defer f.Close()
			archiveBytes, err = io.ReadAll(f)
			manifest = m
			return err
		}); err != nil {
			t.Fatal(err)
		}

		manifestBytes, _ := json.Marshal(manifest)
		manifestSum := sha256.Sum256(manifestBytes)
		manifestID := uuid.NewString()
		manifestKey := "snapshots/" + manifestID + ".manifest.json"
		blobs.data[manifestKey] = manifestBytes
		contentRepo.objects[manifestID] = storage.Object{
			ID: manifestID, SpaceID: spaceID, Kind: "workspace.manifest", MediaType: "application/json",
			Size: int64(len(manifestBytes)), SHA256: hex.EncodeToString(manifestSum[:]), Key: manifestKey, State: "ready",
		}

		archiveSum := sha256.Sum256(archiveBytes)
		archiveID := uuid.NewString()
		archiveKey := "snapshots/" + archiveID + ".tar.gz"
		blobs.data[archiveKey] = archiveBytes
		contentRepo.objects[archiveID] = storage.Object{
			ID: archiveID, SpaceID: spaceID, Kind: "workspace.archive", MediaType: "application/gzip",
			Size: int64(len(archiveBytes)), SHA256: hex.EncodeToString(archiveSum[:]), Key: archiveKey, State: "ready",
		}

		snap := storage.Snapshot{
			ID:          uuid.NewString(),
			SpaceID:     spaceID,
			SessionID:   parentSessionID,
			ObjectID:    archiveID,
			ManifestRef: manifestID,
			SHA256:      hex.EncodeToString(archiveSum[:]),
		}
		return snap, archiveKey
	}

	spaceID := storage.NewShortID()
	actorID := uuid.NewString()
	parentWithShared := storage.NewShortID()
	parentSnap1, archiveKey1 := putParentSnapshot(spaceID, parentWithShared, map[string]string{
		"shared/creds/read.json": `{"token":"read-tok"}`,
		"shared/market/cal.json": `{"HK":250}`,
		".config/trade.json":     `{"token":"trade-secret"}`,
		"private.txt":            "do-not-inherit",
	})

	parentNoShared := storage.NewShortID()
	parentSnap2, archiveKey2 := putParentSnapshot(spaceID, parentNoShared, map[string]string{
		"private.txt": "only-private",
	})

	repo := &sharedSnapshotWorkspaceRepo{
		latestBySession: map[string]storage.Snapshot{
			parentWithShared: parentSnap1,
			parentNoShared:   parentSnap2,
		},
		baseByID: map[string]storage.Snapshot{
			parentSnap1.ID: parentSnap1,
		},
	}
	rw := &resource.RunWorkspaces{
		Workspaces: mgr,
		Repo:       repo,
		Content:    content,
		Journal:    &journal.Journal{Repo: repo},
		Limits:     limits,
	}

	// Case 1: background_episode with BaseSnapshotID="" inherits ONLY ./shared from parent's TOS snapshot.
	child1 := storage.NewShortID()
	ep1 := run.Snapshot{
		ID:              storage.NewShortID(),
		SpaceID:         spaceID,
		SessionID:       child1,
		ActorID:         actorID,
		SessionKind:     run.SessionKindBackgroundEpisode,
		ParentSessionID: parentWithShared,
	}
	if _, err := rw.Ensure(ctx, ep1); err != nil {
		t.Fatalf("Ensure ep1: %v", err)
	}
	if blobs.opens[archiveKey1] != 1 {
		t.Fatalf("expected 1 TOS archive open for shared inheritance, got %d", blobs.opens[archiveKey1])
	}
	gotCred, err := os.ReadFile(filepath.Join(baseDir, spaceID+"_"+child1, "shared", "creds", "read.json"))
	if err != nil || string(gotCred) != `{"token":"read-tok"}` {
		t.Fatalf("child1 missing shared/creds/read.json: %q err=%v", string(gotCred), err)
	}
	gotCal, err := os.ReadFile(filepath.Join(baseDir, spaceID+"_"+child1, "shared", "market", "cal.json"))
	if err != nil || string(gotCal) != `{"HK":250}` {
		t.Fatalf("child1 missing shared/market/cal.json: %q err=%v", string(gotCal), err)
	}
	for _, forbidden := range []string{".config/trade.json", "private.txt"} {
		if _, err := os.Stat(filepath.Join(baseDir, spaceID+"_"+child1, forbidden)); !os.IsNotExist(err) {
			t.Fatalf("child1 must not inherit non-shared file %q, stat err=%v", forbidden, err)
		}
	}

	// Case 2: Parent snapshot without ./shared skips archive download completely.
	child2 := storage.NewShortID()
	ep2 := run.Snapshot{
		ID:              storage.NewShortID(),
		SpaceID:         spaceID,
		SessionID:       child2,
		ActorID:         actorID,
		SessionKind:     run.SessionKindBackgroundEpisode,
		ParentSessionID: parentNoShared,
	}
	if _, err := rw.Ensure(ctx, ep2); err != nil {
		t.Fatalf("Ensure ep2: %v", err)
	}
	if blobs.opens[archiveKey2] != 0 {
		t.Fatalf("expected 0 TOS archive downloads when parent has no ./shared, got %d", blobs.opens[archiveKey2])
	}

	// Case 3: CopyWorkspace=true (BaseSnapshotID != "") still restores full parent workspace.
	latestBefore := repo.latestCalls
	child3 := storage.NewShortID()
	ep3 := run.Snapshot{
		ID:              storage.NewShortID(),
		SpaceID:         spaceID,
		SessionID:       child3,
		ActorID:         actorID,
		SessionKind:     run.SessionKindBackgroundEpisode,
		ParentSessionID: parentWithShared,
		BaseSnapshotID:  parentSnap1.ID,
	}
	if _, err := rw.Ensure(ctx, ep3); err != nil {
		t.Fatalf("Ensure ep3: %v", err)
	}
	if repo.latestCalls != latestBefore {
		t.Fatalf("expected LatestSessionSnapshot not called when BaseSnapshotID is set, got %d -> %d", latestBefore, repo.latestCalls)
	}
	if gotPriv, err := os.ReadFile(filepath.Join(baseDir, spaceID+"_"+child3, "private.txt")); err != nil || string(gotPriv) != "do-not-inherit" {
		t.Fatalf("expected full CopyWorkspace restore to include private.txt, got %q err=%v", string(gotPriv), err)
	}
}

type staleSyncSnapshotRepo struct {
	sharedSnapshotWorkspaceRepo
	byID map[string]storage.Snapshot
}

func (r *staleSyncSnapshotRepo) Snapshot(_ context.Context, _, _, id string) (storage.Snapshot, error) {
	if snap, ok := r.byID[id]; ok {
		return snap, nil
	}
	return storage.Snapshot{}, storage.ErrBlobNotFound
}

func (r *staleSyncSnapshotRepo) SnapshotBase(_ context.Context, _, _, sessionID, _ string) (string, error) {
	if snap, ok := r.latestBySession[sessionID]; ok {
		return snap.ID, nil
	}
	return "", nil
}

func (r *staleSyncSnapshotRepo) SnapshotEvent(_ context.Context, _, _, _, _ string) (storage.Snapshot, bool, error) {
	return storage.Snapshot{}, false, nil
}

func TestCrossDeviceStaleWorkspaceSyncOnBrowseAndEnsure(t *testing.T) {
	ctx := context.Background()
	limits := storage.Limits{MaxArchiveFileBytes: 1 << 20, MaxTotalBytes: 4 << 20}
	baseDir := t.TempDir()
	mgr, err := workspace.New(baseDir, limits)
	if err != nil {
		t.Fatalf("workspace.New: %v", err)
	}
	defer mgr.Close()

	blobs := &memBlobStore{data: map[string][]byte{}, opens: map[string]int{}}
	contentRepo := &sharedTestContentRepo{objects: map[string]storage.Object{}}
	content := &resource.ContentStore{Repo: contentRepo, Blobs: blobs, MaxBytes: 4 << 20}

	makeSnap := func(spaceID, sessionID string, files map[string]string) (storage.Snapshot, string) {
		tmpMgr, err := workspace.New(t.TempDir(), limits)
		if err != nil {
			t.Fatal(err)
		}
		defer tmpMgr.Close()
		var archiveBytes []byte
		var manifest storage.Manifest
		if err := tmpMgr.With(ctx, spaceID, sessionID, func(dir resource.WorkspaceDir) error {
			for p, body := range files {
				parentDir := filepath.Dir(p)
				if parentDir != "." {
					cur := ""
					for _, part := range bytes.Split([]byte(filepath.ToSlash(parentDir)), []byte("/")) {
						if cur == "" {
							cur = string(part)
						} else {
							cur += "/" + string(part)
						}
						_ = dir.Root().Mkdir(cur, 0700)
					}
				}
				if err := dir.Root().WriteFile(p, []byte(body), 0600); err != nil {
					return err
				}
			}
			f, m, err := dir.Pack(ctx, nil)
			if err != nil {
				return err
			}
			defer f.Close()
			archiveBytes, err = io.ReadAll(f)
			manifest = m
			return err
		}); err != nil {
			t.Fatal(err)
		}

		manifestBytes, _ := json.Marshal(manifest)
		manifestSum := sha256.Sum256(manifestBytes)
		manifestID := uuid.NewString()
		manifestKey := "snapshots/" + manifestID + ".manifest.json"
		blobs.data[manifestKey] = manifestBytes
		contentRepo.objects[manifestID] = storage.Object{
			ID: manifestID, SpaceID: spaceID, Kind: "workspace.manifest", MediaType: "application/json",
			Size: int64(len(manifestBytes)), SHA256: hex.EncodeToString(manifestSum[:]), Key: manifestKey, State: "ready",
		}

		archiveSum := sha256.Sum256(archiveBytes)
		archiveID := uuid.NewString()
		archiveKey := "snapshots/" + archiveID + ".tar.gz"
		blobs.data[archiveKey] = archiveBytes
		contentRepo.objects[archiveID] = storage.Object{
			ID: archiveID, SpaceID: spaceID, Kind: "workspace.archive", MediaType: "application/gzip",
			Size: int64(len(archiveBytes)), SHA256: hex.EncodeToString(archiveSum[:]), Key: archiveKey, State: "ready",
		}

		return storage.Snapshot{
			ID:          uuid.NewString(),
			SpaceID:     spaceID,
			SessionID:   sessionID,
			ObjectID:    archiveID,
			ManifestRef: manifestID,
			SHA256:      hex.EncodeToString(archiveSum[:]),
		}, archiveKey
	}

	spaceID := storage.NewShortID()
	sessionID := storage.NewShortID()
	actorID := uuid.NewString()

	snapOld, archiveOld := makeSnap(spaceID, sessionID, map[string]string{
		"data/old.txt":   "old-data",
		"market/cal.txt": "old-market",
		"proposal.json":  "{}",
	})
	snapNew, archiveNew := makeSnap(spaceID, sessionID, map[string]string{
		"shared/creds.json": `{"ok":true}`,
		"proposal.json":     `{"v":2}`,
	})

	repo := &staleSyncSnapshotRepo{
		sharedSnapshotWorkspaceRepo: sharedSnapshotWorkspaceRepo{
			latestBySession: map[string]storage.Snapshot{sessionID: snapOld},
			baseByID: map[string]storage.Snapshot{
				snapOld.ID: snapOld,
				snapNew.ID: snapNew,
			},
		},
		byID: map[string]storage.Snapshot{
			snapOld.ID: snapOld,
			snapNew.ID: snapNew,
		},
	}
	j := &journal.Journal{Repo: repo}
	snaps := &resource.SnapshotStore{Repo: repo, Content: content, Journal: j, Workspaces: mgr, Timeout: 5 * time.Second}
	rw := &resource.RunWorkspaces{Workspaces: mgr, Repo: repo, Content: content, Journal: j, Limits: limits}

	// 1. Node B initially browses old snapshot -> materializes data/, market/, proposal.json.
	view1, err := rw.Browse(ctx, actorID, run.Session{ID: sessionID, SpaceID: spaceID, LatestSnapshotID: snapOld.ID}, ".", snaps)
	if err != nil {
		t.Fatalf("Browse snapOld: %v", err)
	}
	if blobs.opens[archiveOld] != 1 {
		t.Fatalf("expected 1 read of snapOld, got %d", blobs.opens[archiveOld])
	}
	if len(view1.Entries) != 3 {
		t.Fatalf("expected 3 root entries for snapOld, got %+v", view1.Entries)
	}

	// 2. Another node commits snapNew (deletes data/ & market/, adds shared/).
	// Node B's local directory ALREADY EXISTS with snapOld, yet Browse must sync to snapNew.
	repo.latestBySession[sessionID] = snapNew
	view2, err := rw.Browse(ctx, actorID, run.Session{ID: sessionID, SpaceID: spaceID, LatestSnapshotID: snapNew.ID}, ".", snaps)
	if err != nil {
		t.Fatalf("Browse snapNew: %v", err)
	}
	if blobs.opens[archiveNew] != 1 {
		t.Fatalf("expected 1 read of snapNew on stale local dir, got %d", blobs.opens[archiveNew])
	}
	names2 := make([]string, 0, len(view2.Entries))
	for _, e := range view2.Entries {
		names2 = append(names2, e.Name)
	}
	if len(names2) != 2 || names2[0] != "shared" || names2[1] != "proposal.json" {
		t.Fatalf("expected [shared proposal.json], got %v", names2)
	}

	// 3. Repeated Browse for the same snapNew hits memory fast-path with zero extra archive reads.
	if _, err := rw.Browse(ctx, actorID, run.Session{ID: sessionID, SpaceID: spaceID, LatestSnapshotID: snapNew.ID}, ".", snaps); err != nil {
		t.Fatalf("second Browse snapNew: %v", err)
	}
	if blobs.opens[archiveNew] != 1 {
		t.Fatalf("expected cached Browse not to re-download snapNew, got %d", blobs.opens[archiveNew])
	}

	// 4. Active local run protects live edits from being overwritten by Browse.
	rw.BeginRun(spaceID, sessionID)
	if err := os.WriteFile(filepath.Join(baseDir, spaceID+"_"+sessionID, "live_draft.txt"), []byte("wip"), 0600); err != nil {
		t.Fatal(err)
	}
	rw.Forget(spaceID, sessionID) // simulate unconfirmed snapshot while active
	viewLive, err := rw.Browse(ctx, actorID, run.Session{ID: sessionID, SpaceID: spaceID, LatestSnapshotID: snapNew.ID}, ".", snaps)
	rw.EndRun(spaceID, sessionID)
	if err != nil {
		t.Fatalf("Browse during active run: %v", err)
	}
	foundLive := false
	for _, e := range viewLive.Entries {
		if e.Name == "live_draft.txt" {
			foundLive = true
		}
	}
	if !foundLive {
		t.Fatalf("expected Browse during active run to preserve live_draft.txt, got %+v", viewLive.Entries)
	}

	// 5. WorkspaceError preserves dirty local directory on Browse instead of overwriting.
	viewDirty, err := rw.Browse(ctx, actorID, run.Session{ID: sessionID, SpaceID: spaceID, LatestSnapshotID: snapNew.ID, WorkspaceError: "workspace_snapshot_failed"}, ".", snaps)
	if err != nil {
		t.Fatalf("Browse with WorkspaceError: %v", err)
	}
	foundDirty := false
	for _, e := range viewDirty.Entries {
		if e.Name == "live_draft.txt" {
			foundDirty = true
		}
	}
	if !foundDirty {
		t.Fatalf("expected Browse with WorkspaceError to preserve live_draft.txt, got %+v", viewDirty.Entries)
	}

	// 6. Ensure on an online node whose ready state points to snapOld must restore snapNew when BaseSnapshotID advances.
	rw.MarkSnapshot(spaceID, sessionID, snapOld.ID)
	opensBeforeEnsure := blobs.opens[archiveNew]
	if _, err := rw.Ensure(ctx, run.Snapshot{
		ID: storage.NewShortID(), SpaceID: spaceID, SessionID: sessionID, ActorID: actorID, BaseSnapshotID: snapNew.ID,
	}); err != nil {
		t.Fatalf("Ensure snapNew after stale snapOld: %v", err)
	}
	if blobs.opens[archiveNew] != opensBeforeEnsure+1 {
		t.Fatalf("expected Ensure to re-restore snapNew when local synced snapshot was snapOld, opens=%d->%d", opensBeforeEnsure, blobs.opens[archiveNew])
	}
	if _, err := os.Stat(filepath.Join(baseDir, spaceID+"_"+sessionID, "live_draft.txt")); !os.IsNotExist(err) {
		t.Fatalf("expected stale live_draft.txt to be pruned after Ensure restored snapNew")
	}
}
