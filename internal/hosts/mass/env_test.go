package mass

import (
	"context"
	"errors"
	"testing"

	"github.com/imalimin/mass/internal/adapter/workspace"
	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/domain/storage"
	"github.com/imalimin/mass/internal/resource"
	"github.com/imalimin/mass/pkg/harness"
)

func TestEnvMarksWorkspaceDirtyOnlyOnMutations(t *testing.T) {
	limits := storage.Limits{MaxArchiveFileBytes: 1 << 20, MaxTotalBytes: 1 << 20}
	ws, err := workspace.New(t.TempDir(), limits)
	if err != nil {
		t.Fatal(err)
	}
	defer ws.Close()

	files := &resource.FileService{
		Workspaces: ws,
		MaxBytes:   1 << 20,
		Limits:     limits,
		Check:      func(context.Context, run.Snapshot) error { return nil },
	}
	snap := run.Snapshot{SpaceID: storage.NewShortID(), SessionID: storage.NewShortID(), ID: storage.NewShortID()}

	// Seed a file directly so ReadFile can inspect it without triggering WriteFile.
	if err := ws.With(context.Background(), snap.SpaceID, snap.SessionID, func(dir resource.WorkspaceDir) error {
		return dir.Root().WriteFile("hello.txt", []byte("hello"), 0o600)
	}); err != nil {
		t.Fatal(err)
	}

	calls := 0
	env := &Env{
		Snapshot: snap,
		Files:    files,
		OnWorkspaceMutate: func(context.Context) error {
			calls++
			return nil
		},
	}

	if _, err := env.ReadFile(context.Background(), harness.ReadFileReq{Path: "hello.txt"}); err != nil {
		t.Fatalf("ReadFile failed: %v", err)
	}
	if calls != 0 {
		t.Fatalf("ReadFile must not mark workspace dirty, got calls=%d", calls)
	}

	if _, err := env.WriteFile(context.Background(), harness.WriteFileReq{Path: "out.txt", Content: "v1"}); err != nil {
		t.Fatalf("WriteFile failed: %v", err)
	}
	if calls != 1 {
		t.Fatalf("WriteFile must mark workspace dirty once, got calls=%d", calls)
	}

	if _, err := env.EditFile(context.Background(), harness.EditFileReq{
		Path:  "out.txt",
		Edits: []harness.EditSpec{{OldText: "v1", NewText: "v2"}},
	}); err != nil {
		t.Fatalf("EditFile failed: %v", err)
	}
	if calls != 1 {
		t.Fatalf("subsequent mutation must reuse cached dirty flag, got calls=%d", calls)
	}

	// Fail-closed: if OnWorkspaceMutate returns an error, WriteFile aborts before writing disk.
	blockedEnv := &Env{
		Snapshot: snap,
		Files:    files,
		OnWorkspaceMutate: func(context.Context) error {
			return errors.New("db unavailable")
		},
	}
	if _, err := blockedEnv.WriteFile(context.Background(), harness.WriteFileReq{Path: "blocked.txt", Content: "nope"}); err == nil {
		t.Fatal("expected WriteFile to fail when OnWorkspaceMutate fails")
	}
	var exists bool
	_ = ws.With(context.Background(), snap.SpaceID, snap.SessionID, func(dir resource.WorkspaceDir) error {
		_, err := dir.Root().Stat("blocked.txt")
		exists = err == nil
		return nil
	})
	if exists {
		t.Fatal("blocked.txt must not be created when OnWorkspaceMutate fails")
	}
}
