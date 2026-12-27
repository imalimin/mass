package resource_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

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
