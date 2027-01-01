package resource

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path"
	"time"

	"github.com/google/uuid"
	"github.com/imalimin/mass/internal/diagnostic"
	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/domain/storage"
	"github.com/imalimin/mass/internal/journal"
)

type WorkspaceDir interface {
	Root() *os.Root
	Pack(context.Context, []string) (io.ReadCloser, storage.Manifest, error)
	Restore(context.Context, io.Reader, storage.Manifest) error
	Clear(context.Context, []string) error
}
type Workspaces interface {
	With(context.Context, string, string, func(WorkspaceDir) error) error
}
type SnapshotRepository interface {
	Snapshot(context.Context, string, string, string) (storage.Snapshot, error)
	SnapshotBase(context.Context, string, string, string, string) (string, error)
	SnapshotEvent(context.Context, string, string, string, string) (storage.Snapshot, bool, error)
}

type sessionSnapshotRepository interface {
	SessionSnapshot(context.Context, string, string, string, string) (storage.Snapshot, error)
}

func LoadSessionSnapshot(ctx context.Context, repo SnapshotRepository, actor, space, sessionID, snapshotID string) (storage.Snapshot, error) {
	if sessionID != "" {
		if scoped, ok := repo.(sessionSnapshotRepository); ok {
			return scoped.SessionSnapshot(ctx, actor, space, sessionID, snapshotID)
		}
	}
	return repo.Snapshot(ctx, actor, space, snapshotID)
}
type SnapshotStore struct {
	DiagnosticLog *diagnostic.Store
	Repo          SnapshotRepository
	Content       *ContentStore
	Journal       *journal.Journal
	Workspaces    Workspaces
	Timeout       time.Duration
	ActorKind     string
}

// SaveRequest IDs and timestamp must be retained across unknown-commit retries.
// The caller must already have stopped all I/O before invoking Save.
type SaveRequest struct {
	SpaceID, SessionID, RunID, SnapshotID, ArchiveID, ManifestID, EventID, AppendKey string
	OccurredAt                                                                       time.Time
	Finish                                                                           *journal.Proposed
	MissingLocalFiles                                                                []string
}

const maxWorkspaceManifestBytes = 4 << 20

func (s *SnapshotStore) Save(ctx context.Context, actor string, r SaveRequest) (v storage.Snapshot, err error) {
	if !storage.ValidShortID(r.SpaceID) || !storage.ValidShortID(r.SessionID) {
		return v, storage.ErrInvalid
	}
	if !storage.ValidShortID(r.RunID) && !storage.ValidID(r.RunID) {
		return v, storage.ErrInvalid
	}
	for _, id := range []string{r.SnapshotID, r.ArchiveID, r.ManifestID, r.EventID} {
		if !storage.ValidID(id) {
			return v, storage.ErrInvalid
		}
	}
	if r.OccurredAt.IsZero() {
		return v, storage.ErrInvalid
	}
	ctx, cancel := context.WithTimeout(ctx, s.Timeout)
	defer cancel()
	ctx = diagnostic.WithRun(ctx, s.DiagnosticLog, run.Snapshot{ID: r.RunID, SpaceID: r.SpaceID, SessionID: r.SessionID})
	stage := "resolve_base"
	defer func() { err = diagnostic.Failure(ctx, "workspace.operation_failed", err, "stage=%s", stage) }()
	// Reconcile a possibly committed result before touching the mutable directory.
	old, found, err := s.Repo.SnapshotEvent(ctx, actor, r.SpaceID, r.SessionID, r.EventID)
	if err != nil {
		return v, err
	}
	if found {
		if old.ID != r.SnapshotID || old.SourceRunID != r.RunID || old.ObjectID != r.ArchiveID || old.ManifestRef != r.ManifestID {
			return v, storage.ErrConflict
		}
		stage = "commit"
		return s.commit(ctx, actor, r, old)
	}
	err = s.Workspaces.With(ctx, r.SpaceID, r.SessionID, func(dir WorkspaceDir) error {
		base, e := s.Repo.SnapshotBase(ctx, actor, r.SpaceID, r.SessionID, r.RunID)
		if e != nil {
			return e
		}
		stage = "pack"
		archive, manifest, e := dir.Pack(ctx, r.MissingLocalFiles)
		if e != nil {
			return e
		}
		defer archive.Close()
		if s.Journal != nil && s.Content.Inline == nil {
			history, err := RunHistory(ctx, s.Journal, actor, r.SpaceID, r.SessionID, r.RunID, "plan.updated", "artifact.published")
			if err != nil {
				return err
			}
			var plan *run.Plan
			artifacts := []run.Artifact{}
			through := int64(0)
			for _, event := range history {
				if event.RunID != r.RunID {
					continue
				}
				switch event.Type {
				case "plan.updated":
					var p run.Plan
					journal.Decode(event.Data, &p)
					plan = &p
					through = event.Sequence
				case "artifact.published":
					var a run.Artifact
					journal.Decode(event.Data, &a)
					artifacts = append(artifacts, a)
					through = event.Sequence
				}
			}
			if through > 0 {
				manifest.State, _ = json.Marshal(map[string]any{"run_id": r.RunID, "through_sequence": through, "plan": plan, "artifacts": artifacts})
			}
		}
		stage = "manifest_save"
		raw, e := json.Marshal(manifest)
		if e != nil {
			return e
		}
		if len(raw) > maxWorkspaceManifestBytes {
			return storage.ErrWorkspace
		}
		var a storage.Object
		stage = "archive_upload"
		if s.Content.Inline != nil {
			key := path.Join(s.Content.Prefix, r.SpaceID, "sessions", r.SessionID, "workspace", r.SnapshotID+".tar.gz")
			a, e = s.Content.PutAt(ctx, actor, r.SpaceID, r.ArchiveID, "workspace.archive", "application/gzip", key, archive)
		} else {
			a, e = s.Content.Put(ctx, actor, r.SpaceID, r.ArchiveID, "workspace.archive", "application/gzip", archive)
		}
		if e != nil {
			return e
		}
		stage = "manifest_save"
		m, e := s.Content.Put(ctx, actor, r.SpaceID, r.ManifestID, "workspace.manifest", "application/json", bytes.NewReader(raw))
		if e != nil {
			return e
		}
		v = storage.Snapshot{ID: r.SnapshotID, SpaceID: r.SpaceID, SessionID: r.SessionID, SourceRunID: r.RunID, BaseSnapshotID: base, ObjectID: a.ID, ManifestRef: m.ID, URI: a.URI, SHA256: a.SHA256, FormatVersion: 1}
		stage = "commit"
		v, e = s.commit(ctx, actor, r, v)
		return e
	})
	return
}
func (s *SnapshotStore) commit(ctx context.Context, actor string, r SaveRequest, v storage.Snapshot) (storage.Snapshot, error) {
	a, err := s.Content.Repo.Object(ctx, actor, r.SpaceID, v.ObjectID, false)
	if err != nil {
		return v, err
	}
	var m storage.Object
	if s.Content.Inline != nil {
		m, err = s.Content.Object(ctx, actor, r.SpaceID, v.ManifestRef)
	} else {
		m, err = s.Content.Repo.Object(ctx, actor, r.SpaceID, v.ManifestRef, false)
	}
	if err != nil {
		return v, err
	}
	raw, _ := json.Marshal(v)
	kind := s.ActorKind
	if kind == "" {
		kind = "user"
	}
	events := []journal.Proposed{{EventID: r.EventID, RunID: r.RunID, Type: "workspace.snapshot.created", SchemaVersion: 1, Actor: journal.Actor{Kind: kind, ID: actor}, OccurredAt: r.OccurredAt, Data: raw, Refs: []storage.Ref{{Role: "archive", ObjectID: a.ID, SHA256: a.SHA256}, {Role: "manifest", ObjectID: m.ID, SHA256: m.SHA256}}}}
	if r.Finish != nil {
		if (r.Finish.Type != "run.finished" && r.Finish.Type != "run.waiting") || r.Finish.RunID != r.RunID {
			return v, storage.ErrInvalid
		}
		events = append(events, *r.Finish)
	}
	_, err = s.Journal.Append(ctx, actor, journal.Request{SpaceID: r.SpaceID, SessionID: r.SessionID, AppendKey: r.AppendKey, Events: events})
	return v, err
}

// Restore loads the target session's committed pointer, including a snapshot
// selected in session.created. It never inherits source conversation events.
func (s *SnapshotStore) Restore(ctx context.Context, actor, space, session string) (err error) {
	_, err = s.restore(ctx, actor, space, session, nil)
	return err
}

func (s *SnapshotStore) restore(ctx context.Context, actor, space, session string, seed func(context.Context, WorkspaceDir) (bool, error)) (restoredID string, err error) {
	ctx, cancel := context.WithTimeout(ctx, s.Timeout)
	defer cancel()
	ctx = diagnostic.WithRun(ctx, s.DiagnosticLog, run.Snapshot{SpaceID: space, SessionID: session})
	defer func() { err = diagnostic.Failure(ctx, "workspace.operation_failed", err, "stage=restore") }()
	err = s.Workspaces.With(ctx, space, session, func(dir WorkspaceDir) error {
		id, err := s.Repo.SnapshotBase(ctx, actor, space, session, "")
		if err != nil {
			return err
		}
		var snapshot storage.Snapshot
		if id != "" {
			snapshot, err = LoadSessionSnapshot(ctx, s.Repo, actor, space, session, id)
			if err != nil {
				return err
			}
		}
		manifest, err := readWorkspaceManifest(ctx, s.Content, actor, space, snapshot)
		if err != nil {
			return err
		}
		var seeded bool
		if id == "" && seed != nil {
			seeded, err = seed(ctx, dir)
			if err != nil {
				return err
			}
		}
		if !seeded {
			if err = restoreWorkspace(ctx, s.Content, actor, space, dir, snapshot, manifest); err != nil {
				return err
			}
		}
		raw, _ := json.Marshal(journal.RestoreData{SnapshotID: id, Reason: "explicit_restore"})
		eventID := uuid.NewString()
		_, err = s.Journal.Append(ctx, actor, journal.Request{SpaceID: space, SessionID: session, AppendKey: eventID, Events: []journal.Proposed{{EventID: eventID, Type: "workspace.restored", SchemaVersion: 1, Actor: journal.Actor{Kind: "user", ID: actor}, OccurredAt: time.Now(), Data: raw}}})
		if err != nil {
			return errors.Join(err, dir.Clear(ctx, manifest.LocalFiles))
		}
		restoredID = id
		return nil
	})
	return restoredID, err
}

func readWorkspaceManifest(ctx context.Context, content *ContentStore, actor, space string, snapshot storage.Snapshot) (storage.Manifest, error) {
	if snapshot.ID == "" {
		return storage.Manifest{FormatVersion: 1}, nil
	}
	raw, err := ReadBytes(ctx, content, actor, space, snapshot.ManifestRef, maxWorkspaceManifestBytes)
	if err != nil {
		return storage.Manifest{}, err
	}
	var manifest storage.Manifest
	err = journal.Decode(raw, &manifest)
	return manifest, err
}

func restoreWorkspace(ctx context.Context, content *ContentStore, actor, space string, dir WorkspaceDir, snapshot storage.Snapshot, manifest storage.Manifest) error {
	if snapshot.ID == "" {
		return dir.Restore(ctx, nil, manifest)
	}
	object, archive, err := content.ReadInSession(ctx, actor, space, snapshot.SessionID, snapshot.ObjectID)
	if err != nil {
		return err
	}
	defer archive.Close()
	if object.SHA256 != snapshot.SHA256 {
		return storage.ErrIntegrity
	}
	return dir.Restore(ctx, archive, manifest)
}

type subdirWorkspaceRestorer interface {
	RestoreSubdir(context.Context, io.Reader, storage.Manifest, string) error
}

func restoreWorkspaceSubdir(ctx context.Context, content *ContentStore, actor, space string, dir WorkspaceDir, snapshot storage.Snapshot, manifest storage.Manifest, prefix string) error {
	if snapshot.ID == "" {
		return nil
	}
	restorer, ok := dir.(subdirWorkspaceRestorer)
	if !ok {
		return storage.ErrWorkspace
	}
	object, archive, err := content.ReadInSession(ctx, actor, space, snapshot.SessionID, snapshot.ObjectID)
	if err != nil {
		return err
	}
	defer archive.Close()
	if object.SHA256 != snapshot.SHA256 {
		return storage.ErrIntegrity
	}
	return restorer.RestoreSubdir(ctx, archive, manifest, prefix)
}
