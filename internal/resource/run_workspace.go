package resource

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"sync"
	"syscall"

	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/domain/storage"
	"github.com/imalimin/mass/internal/journal"
)

// SharedWorkspaceDir is the parent workspace subdirectory automatically
// inherited (from the parent's latest committed TOS snapshot) by child
// background_episode sessions when full workspace copy is not requested.
const SharedWorkspaceDir = "shared"

type workspaceExistence interface{ Exists(string, string) bool }
type workspaceRemover interface{ Remove(string, string) error }
type runBaseSnapshotReader interface {
	RunBaseSnapshot(context.Context, run.Snapshot) (storage.Snapshot, error)
}
type latestSessionSnapshotReader interface {
	LatestSessionSnapshot(context.Context, string, string, string) (storage.Snapshot, error)
}
type RunWorkspaces struct {
	Workspaces     Workspaces
	Repo           runBaseSnapshotReader
	Content        *ContentStore
	Journal        *journal.Journal
	Iteration      func(context.Context, string, string, string, func(string, []byte) error) (bool, error)
	Limits         storage.Limits
	mu             sync.Mutex
	ready          map[string]bool
	syncedSnapshot map[string]string
	activeRuns     map[string]int
}

func (w *RunWorkspaces) key(space, session string) string { return space + ":" + session }
func (w *RunWorkspaces) Available(space, session string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.ready[w.key(space, session)] && w.LocalExists(space, session)
}
func (w *RunWorkspaces) AvailableForSnapshot(space, session, snapshotID string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	k := w.key(space, session)
	if !w.ready[k] || !w.LocalExists(space, session) {
		return false
	}
	if snapshotID == "" {
		return true
	}
	return w.syncedSnapshot[k] == snapshotID
}
func (w *RunWorkspaces) LocalExists(space, session string) bool {
	if e, ok := w.Workspaces.(workspaceExistence); ok {
		return e.Exists(space, session)
	}
	return false
}
func (w *RunWorkspaces) Forget(space, session string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	k := w.key(space, session)
	delete(w.ready, k)
	delete(w.syncedSnapshot, k)
}
func (w *RunWorkspaces) RemoveLocal(space, session string) error {
	if w == nil {
		return nil
	}
	w.Forget(space, session)
	if r, ok := w.Workspaces.(workspaceRemover); ok {
		return r.Remove(space, session)
	}
	return nil
}
func (w *RunWorkspaces) Mark(space, session string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.ready == nil {
		w.ready = map[string]bool{}
	}
	w.ready[w.key(space, session)] = true
}
func (w *RunWorkspaces) MarkSnapshot(space, session, snapshotID string) {
	if w == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.ready == nil {
		w.ready = map[string]bool{}
	}
	if w.syncedSnapshot == nil {
		w.syncedSnapshot = map[string]string{}
	}
	k := w.key(space, session)
	w.ready[k] = true
	if snapshotID != "" {
		w.syncedSnapshot[k] = snapshotID
	} else {
		delete(w.syncedSnapshot, k)
	}
}
func (w *RunWorkspaces) BeginRun(space, session string) {
	if w == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.activeRuns == nil {
		w.activeRuns = map[string]int{}
	}
	w.activeRuns[w.key(space, session)]++
}
func (w *RunWorkspaces) EndRun(space, session string) {
	if w == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	k := w.key(space, session)
	if n := w.activeRuns[k]; n <= 1 {
		delete(w.activeRuns, k)
	} else {
		w.activeRuns[k] = n - 1
	}
}
func (w *RunWorkspaces) HasActiveRun(space, session string) bool {
	if w == nil {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.activeRuns[w.key(space, session)] > 0
}
func workspaceDirEmpty(root *os.Root) (bool, error) {
	f, err := root.Open(".")
	if err != nil {
		return false, err
	}
	defer f.Close()
	entries, err := f.ReadDir(1)
	if errors.Is(err, io.EOF) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return len(entries) == 0, nil
}

func (w *RunWorkspaces) Ensure(ctx context.Context, s run.Snapshot) ([]string, error) {
	var snapshot storage.Snapshot
	if s.BaseSnapshotID != "" || s.StepsCompleted > 0 {
		var err error
		snapshot, err = w.Repo.RunBaseSnapshot(ctx, s)
		if err != nil {
			return nil, err
		}
	}
	var ready bool
	if s.WorkspaceCleanup {
		// The unsaved directory is the cleanup target. Restoring would replace its contents.
		if !w.LocalExists(s.SpaceID, s.SessionID) {
			return nil, storage.ErrWorkspace
		}
		ready = true
	} else {
		ready = w.AvailableForSnapshot(s.SpaceID, s.SessionID, snapshot.ID)
	}
	manifest, err := readWorkspaceManifest(ctx, w.Content, s.ActorID, s.SpaceID, snapshot)
	if err != nil {
		return nil, err
	}
	if ready && len(manifest.LocalFiles) == 0 {
		if s.WorkspaceCleanup {
			w.Mark(s.SpaceID, s.SessionID)
		}
		return nil, nil
	}
	var missing []string
	err = w.Workspaces.With(ctx, s.SpaceID, s.SessionID, func(dir WorkspaceDir) error {
		if !ready && snapshot.ID == "" {
			if w.Available(s.SpaceID, s.SessionID) {
				return nil
			}
			if seeded, err := w.seedIteration(ctx, s.ActorID, s.SpaceID, s.SessionID, dir); seeded || err != nil {
				return err
			}
			if seeded, err := w.seedParentShared(ctx, s, dir); seeded || err != nil {
				return err
			}
			if empty, emptyErr := workspaceDirEmpty(dir.Root()); emptyErr == nil && empty {
				return nil
			}
		}
		if !ready {
			if err := restoreWorkspace(ctx, w.Content, s.ActorID, s.SpaceID, dir, snapshot, manifest); err != nil {
				return err
			}
			e := journal.New(s.ActorID, "workspace.restored", s.ID, journal.RestoreData{SnapshotID: snapshot.ID, Reason: "service_start_or_directory_missing"})
			if _, err := AppendRun(ctx, w.Journal, s, e); err != nil {
				return errors.Join(err, dir.Clear(ctx, manifest.LocalFiles))
			}
		}
		for _, name := range manifest.LocalFiles {
			if err := ctx.Err(); err != nil {
				return err
			}
			if parent := path.Dir(name); parent != "." {
				if err := checkParents(dir.Root(), parent); errors.Is(err, fs.ErrNotExist) || errors.Is(err, storage.ErrWorkspace) || errors.Is(err, errWorkspaceSymlink) {
					missing = append(missing, name)
					continue
				} else if err != nil {
					return err
				}
			}
			info, err := dir.Root().Lstat(name)
			if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
				missing = append(missing, name)
			} else if err != nil {
				return err
			} else if !info.Mode().IsRegular() && info.Mode()&fs.ModeSymlink == 0 {
				missing = append(missing, name)
			}
		}
		return nil
	})
	if err == nil {
		if s.WorkspaceCleanup || snapshot.ID == "" {
			w.Mark(s.SpaceID, s.SessionID)
		} else {
			w.MarkSnapshot(s.SpaceID, s.SessionID, snapshot.ID)
		}
	}
	return missing, err
}
func manifestHasSubdir(manifest storage.Manifest, prefix string) bool {
	for _, entry := range manifest.Entries {
		if entry.Path == prefix && entry.Type == "directory" {
			return true
		}
	}
	return false
}

func (w *RunWorkspaces) seedParentShared(ctx context.Context, s run.Snapshot, dir WorkspaceDir) (bool, error) {
	if s.SessionKind != run.SessionKindBackgroundEpisode || s.ParentSessionID == "" || s.BaseSnapshotID != "" {
		return false, nil
	}
	if w.Content == nil || w.Repo == nil {
		return false, nil
	}
	reader, ok := w.Repo.(latestSessionSnapshotReader)
	if !ok {
		return false, nil
	}
	parentSnap, err := reader.LatestSessionSnapshot(ctx, s.ActorID, s.SpaceID, s.ParentSessionID)
	if err != nil {
		return false, err
	}
	if parentSnap.ID == "" {
		return false, nil
	}
	manifest, err := readWorkspaceManifest(ctx, w.Content, s.ActorID, s.SpaceID, parentSnap)
	if err != nil {
		return false, err
	}
	if !manifestHasSubdir(manifest, SharedWorkspaceDir) {
		return false, nil
	}
	if err := restoreWorkspaceSubdir(ctx, w.Content, s.ActorID, s.SpaceID, dir, parentSnap, manifest, SharedWorkspaceDir); err != nil {
		return false, err
	}
	return true, nil
}

func (w *RunWorkspaces) RestoreIdle(ctx context.Context, actor, space, session string, snapshots *SnapshotStore) error {
	w.Forget(space, session)
	restoredID, err := snapshots.restore(ctx, actor, space, session, func(ctx context.Context, dir WorkspaceDir) (bool, error) {
		return w.seedIteration(ctx, actor, space, session, dir)
	})
	if err != nil {
		return err
	}
	w.MarkSnapshot(space, session, restoredID)
	return nil
}

// CloneLive copies the current live local workspace of srcSession into
// dstSession without waiting for srcSession's in-flight run to commit a
// snapshot. It returns (true, nil) when at least one archivable entry was
// cloned and dstSession was marked ready; otherwise (false, nil).
func (w *RunWorkspaces) CloneLive(ctx context.Context, space, srcSession, dstSession string) (bool, error) {
	if w == nil || w.Workspaces == nil || !w.LocalExists(space, srcSession) {
		return false, nil
	}
	var archive io.ReadCloser
	var manifest storage.Manifest
	if err := w.Workspaces.With(ctx, space, srcSession, func(src WorkspaceDir) error {
		var packErr error
		archive, manifest, packErr = src.Pack(ctx, nil)
		return packErr
	}); err != nil {
		return false, err
	}
	defer archive.Close()
	if len(manifest.Entries) == 0 {
		return false, nil
	}
	if err := w.Workspaces.With(ctx, space, dstSession, func(dst WorkspaceDir) error {
		return dst.Restore(ctx, archive, manifest)
	}); err != nil {
		return false, err
	}
	w.Mark(space, dstSession)
	return true, nil
}
