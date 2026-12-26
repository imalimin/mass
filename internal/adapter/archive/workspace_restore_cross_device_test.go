package archive

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	"encoding/hex"
	"errors"
	"io"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/imalimin/mass/internal/adapter/mariadb"
	"github.com/imalimin/mass/internal/adapter/workspace"
	"github.com/imalimin/mass/internal/app/identity"
	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/domain/storage"
	"github.com/imalimin/mass/internal/journal"
	"github.com/imalimin/mass/internal/resource"
	"github.com/imalimin/mass/internal/resource/sessionlog"
	"github.com/imalimin/mass/tests/fakes"
)

type crossDeviceCountingBlobs struct {
	*fakes.Blobs
	targetSession string

	mu                   sync.Mutex
	catalogReads         int
	siblingSessionReads  int
	targetSessionReads   int
	targetWorkspaceReads int
}

func (b *crossDeviceCountingBlobs) Open(ctx context.Context, key, version string) (io.ReadCloser, error) {
	b.mu.Lock()
	switch {
	case strings.HasSuffix(key, "/catalog.json"):
		b.catalogReads++
	case strings.Contains(key, "/sessions/"+b.targetSession+"/workspace/"):
		b.targetWorkspaceReads++
	case strings.Contains(key, "/sessions/"+b.targetSession+"/"):
		b.targetSessionReads++
	case strings.Contains(key, "/sessions/"):
		b.siblingSessionReads++
	}
	b.mu.Unlock()
	return b.Blobs.Open(ctx, key, version)
}

func (b *crossDeviceCountingBlobs) reset() {
	b.mu.Lock()
	b.catalogReads = 0
	b.siblingSessionReads = 0
	b.targetSessionReads = 0
	b.targetWorkspaceReads = 0
	b.mu.Unlock()
}

func (b *crossDeviceCountingBlobs) counts() (catalog, sibling, targetSession, targetWorkspace int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.catalogReads, b.siblingSessionReads, b.targetSessionReads, b.targetWorkspaceReads
}

func TestCrossDeviceWorkspaceRestoreAndBrowseDirectSessionLookup(t *testing.T) {
	ctx := t.Context()
	now := time.Now().UTC()
	space := storage.NewShortID()
	actor := uuid.NewString()
	// Target session sorts AFTER broken sibling sessions lexicographically.
	missingSibling := "a222222222222222"
	corruptSibling := "b222222222222222"
	targetSession := "z222222222222222"
	run1ID := storage.NewShortID()
	run2ID := storage.NewShortID()
	snapID := uuid.NewString()

	blobs := &crossDeviceCountingBlobs{Blobs: fakes.NewBlobs(), targetSession: targetSession}

	// Seed broken sibling sessions in TOS (missing log for a222..., corrupted JSON for b222...).
	blobs.Data[sessionlog.Key("test", space, corruptSibling)] = []byte("{not-valid-json\n")

	// Prepare a real workspace tarball on Device A and upload it to TOS.
	wsA, err := workspace.New(t.TempDir(), storage.Limits{MaxArchiveFileBytes: 1 << 20, MaxTotalBytes: 4 << 20})
	if err != nil {
		t.Fatal(err)
	}
	defer wsA.Close()

	var archiveRaw []byte
	var manifest storage.Manifest
	if err := wsA.With(ctx, space, targetSession, func(dir resource.WorkspaceDir) error {
		if err := dir.Root().WriteFile("AGENTS.md", []byte("# Agent\n"), 0600); err != nil {
			return err
		}
		if err := dir.Root().WriteFile("hello.txt", []byte("from mac"), 0600); err != nil {
			return err
		}
		rc, m, err := dir.Pack(ctx, nil)
		if err != nil {
			return err
		}
		defer rc.Close()
		archiveRaw, err = io.ReadAll(rc)
		manifest = m
		return err
	}); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(archiveRaw)
	archiveSHA := hex.EncodeToString(sum[:])
	archiveKey := Key("test", space, "sessions", targetSession, "workspace", snapID+".tar.gz")
	blobs.Data[archiveKey] = archiveRaw

	// Persist target session.jsonl (created -> run1 accepted -> run1 finished with workspace snapshot -> run2 accepted).
	writer := &sessionlog.Store{Root: t.TempDir(), Prefix: "test", Blobs: blobs}
	started1 := now.Add(time.Second)
	if err := writer.Save(ctx, space, targetSession, nil,
		sessionlog.Created{
			Header:        sessionlog.Header{Seq: 1, Type: sessionlog.SessionCreated, Role: "system"},
			SchemaVersion: 1, SpaceID: space, SessionID: targetSession, ActorID: actor,
			EventID: uuid.NewString(), CreatedAt: now,
		},
		sessionlog.Accepted{
			Header:      sessionlog.Header{Seq: 2, Type: sessionlog.RunAccepted, Role: "user", RunID: run1ID},
			ActorID:     actor, EventID: uuid.NewString(), UserEventID: uuid.NewString(), MessageID: uuid.NewString(),
			AcceptedAt: started1,
		},
		sessionlog.Finished{
			Header:     sessionlog.Header{Seq: 3, Type: sessionlog.RunFinished, Role: "system", RunID: run1ID},
			EventID:    uuid.NewString(), Status: "succeeded", StartedAt: &started1, FinishedAt: now.Add(2 * time.Second),
			WorkspaceSnapshot: &sessionlog.WorkspaceSnapshot{
				ID: snapID, ArchiveSHA256: archiveSHA, ArchiveSize: int64(len(archiveRaw)), Manifest: manifest,
			},
		},
	); err != nil {
		t.Fatal(err)
	}
	if err := writer.Upload(ctx, space, targetSession); err != nil {
		t.Fatal(err)
	}

	// Stub DB forbids full-space "SELECT id FROM sessions" queries outright.
	var fullSpaceListQueries int
	var queryMu sync.Mutex
	sqlStub := &perfStubDB{queryHandler: func(query string, args []driver.NamedValue) (driver.Rows, error) {
		switch {
		case strings.Contains(query, "SELECT id FROM sessions"):
			queryMu.Lock()
			fullSpaceListQueries++
			queryMu.Unlock()
			return nil, errors.New("unexpected full-space sessions scan")
		case strings.Contains(query, "SELECT is_owner FROM space_members"):
			return &coordRows{cols: []string{"is_owner"}, data: [][]driver.Value{{true}}}, nil
		case strings.Contains(query, "SELECT id FROM spaces"):
			return &coordRows{cols: []string{"id"}, data: [][]driver.Value{{space}}}, nil
		case strings.Contains(query, "SELECT hide,log_seq,title,updated_at FROM sessions"):
			id := args[1].Value.(string)
			switch id {
			case missingSibling:
				return &coordRows{cols: []string{"hide", "log_seq", "title", "updated_at"}, data: [][]driver.Value{{false, int64(0), nil, nil}}}, nil
			case corruptSibling:
				return &coordRows{cols: []string{"hide", "log_seq", "title", "updated_at"}, data: [][]driver.Value{{false, int64(1), nil, nil}}}, nil
			case targetSession:
				return &coordRows{cols: []string{"hide", "log_seq", "title", "updated_at"}, data: [][]driver.Value{{false, int64(3), "cross-device", now}}}, nil
			default:
				return &coordRows{}, nil
			}
		case strings.Contains(query, "SELECT hide,title FROM sessions"):
			return &coordRows{cols: []string{"hide", "title"}, data: [][]driver.Value{{false, "cross-device"}}}, nil
		case strings.Contains(query, "SELECT log_seq,title,updated_at FROM sessions"):
			id := args[1].Value.(string)
			switch id {
			case missingSibling:
				return &coordRows{cols: []string{"log_seq", "title", "updated_at"}, data: [][]driver.Value{{int64(0), nil, nil}}}, nil
			case corruptSibling:
				return &coordRows{cols: []string{"log_seq", "title", "updated_at"}, data: [][]driver.Value{{int64(1), nil, nil}}}, nil
			case targetSession:
				return &coordRows{cols: []string{"log_seq", "title", "updated_at"}, data: [][]driver.Value{{int64(3), "cross-device", now}}}, nil
			default:
				return &coordRows{cols: []string{"log_seq", "title", "updated_at"}}, nil
			}
		default:
			return &coordRows{}, nil
		}
	}}
	db := sql.OpenDB(sqlStub)
	defer db.Close()
	store := &mariadb.Store{DB: db}

	newColdNode := func(t *testing.T) (*Runtime, *resource.ContentStore, *resource.SnapshotStore, *resource.RunWorkspaces, *workspace.Manager) {
		t.Helper()
		ws, err := workspace.New(t.TempDir(), storage.Limits{MaxArchiveFileBytes: 1 << 20, MaxTotalBytes: 4 << 20})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = ws.Close() })
		objects := &Objects{Authorize: func(context.Context, string, string, bool) error { return nil }}
		rt := &Runtime{
			DB:      store,
			Objects: objects,
			Log:     &sessionlog.Store{Root: filepath.Join(ws.LocalPath(), ".sessions"), Prefix: "test", Blobs: blobs},
		}
		catalogLookup := func(ctx context.Context, sp, id string) (Ref, error) {
			// Simulate catalogStore.Lookup reading catalog.json from TOS if erroneously invoked.
			_, _ = blobs.Open(ctx, Key("test", sp, "catalog.json"), "")
			return Ref{}, identity.ErrNotFound
		}
		objects.Lookups = []ObjectLookup{catalogLookup, rt.Lookup}
		objects.SessionLookup = rt.LookupInSession
		content := &resource.ContentStore{Repo: objects, Blobs: blobs, Prefix: "test", MaxBytes: storage.MaxContentObjectBytes, Inline: rt}
		j := &journal.Journal{Repo: rt}
		snaps := &resource.SnapshotStore{Repo: rt, Content: content, Journal: j, Workspaces: ws, Timeout: 5 * time.Second}
		runWS := &resource.RunWorkspaces{Workspaces: ws, Repo: rt, Content: content, Journal: j}
		return rt, content, snaps, runWS, ws
	}

	assertZeroNoise := func(t *testing.T, label string) {
		t.Helper()
		cat, sib, _, _ := blobs.counts()
		queryMu.Lock()
		scans := fullSpaceListQueries
		queryMu.Unlock()
		if cat != 0 || sib != 0 || scans != 0 {
			t.Fatalf("%s triggered non-O(1) lookup: catalogReads=%d siblingSessionReads=%d fullSpaceListQueries=%d", label, cat, sib, scans)
		}
	}

	// 1. Cross-device new Run restore (RunWorkspaces.Ensure).
	t.Run("ensure_restores_workspace_on_cold_node_o1", func(t *testing.T) {
		_, _, _, runWS, ws := newColdNode(t)
		blobs.reset()
		missing, err := runWS.Ensure(ctx, run.Snapshot{
			ID: run2ID, SpaceID: space, SessionID: targetSession, ActorID: actor, BaseSnapshotID: snapID,
		})
		if err != nil || len(missing) != 0 {
			t.Fatalf("Ensure failed: missing=%v err=%v", missing, err)
		}
		assertZeroNoise(t, "Ensure")
		_, _, _, wsReads := blobs.counts()
		if wsReads != 1 {
			t.Fatalf("expected exactly 1 target workspace archive read, got %d", wsReads)
		}
		if err := ws.WithExisting(ctx, space, targetSession, func(dir resource.WorkspaceDir) error {
			got, err := dir.Root().ReadFile("hello.txt")
			if err != nil {
				return err
			}
			if string(got) != "from mac" {
				t.Fatalf("restored content mismatch: %q", got)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	})

	// 2. Cross-device workspace browse & archive download (restoreMissing).
	t.Run("browse_and_archive_restore_on_cold_node_o1", func(t *testing.T) {
		_, _, snaps, runWS, _ := newColdNode(t)
		blobs.reset()
		sess := run.Session{ID: targetSession, SpaceID: space, LatestSnapshotID: snapID}
		view, err := runWS.Browse(ctx, actor, sess, ".", snaps)
		if err != nil || !view.Directory || len(view.Entries) < 2 {
			t.Fatalf("Browse dir failed: view=%+v err=%v", view, err)
		}
		fileView, err := runWS.Browse(ctx, actor, sess, "hello.txt", snaps)
		if err != nil || fileView.Text != "from mac" {
			t.Fatalf("Browse file failed: view=%+v err=%v", fileView, err)
		}
		arch, err := runWS.Archive(ctx, actor, sess, snaps)
		if err != nil {
			t.Fatalf("Archive failed: %v", err)
		}
		_ = arch.Close()
		assertZeroNoise(t, "Browse/Archive")
	})

	// 3. Cross-device explicit Restore and ReadProjectFiles.
	t.Run("explicit_restore_and_read_project_files_o1", func(t *testing.T) {
		rt, _, snaps, _, _ := newColdNode(t)
		blobs.reset()
		if err := snaps.Restore(ctx, actor, space, targetSession); err != nil {
			t.Fatalf("Restore failed: %v", err)
		}
		snap, err := rt.SessionSnapshot(ctx, actor, space, targetSession, snapID)
		if err != nil {
			t.Fatalf("SessionSnapshot failed: %v", err)
		}
		files, err := snaps.ReadProjectFiles(ctx, actor, space, snap)
		if err != nil || string(files.Files["AGENTS.md"]) != "# Agent\n" {
			t.Fatalf("ReadProjectFiles failed: files=%+v err=%v", files, err)
		}
		assertZeroNoise(t, "Restore/ReadProjectFiles")
	})

	// 4. Cold ReadInSession handles both external blob and inline object; unscoped Lookup/Snapshot/RuntimeArtifact never full-scan.
	t.Run("cold_read_in_session_and_no_unscoped_full_scan", func(t *testing.T) {
		rtWarm, _, _, _, _ := newColdNode(t)
		snap, err := rtWarm.SessionSnapshot(ctx, actor, space, targetSession, snapID)
		if err != nil {
			t.Fatal(err)
		}

		// Cold node reads external blob via ReadInSession.
		_, contentBlob, _, _, _ := newColdNode(t)
		blobs.reset()
		obj, f, err := contentBlob.ReadInSession(ctx, actor, space, targetSession, snap.ObjectID)
		if err != nil || obj.SHA256 != archiveSHA {
			t.Fatalf("cold blob ReadInSession failed: obj=%+v err=%v", obj, err)
		}
		_ = f.Close()
		assertZeroNoise(t, "ReadInSession(blob)")

		// Cold node reads inline manifest via ReadInSession.
		_, contentInline, _, _, _ := newColdNode(t)
		blobs.reset()
		obj, f, err = contentInline.ReadInSession(ctx, actor, space, targetSession, snap.ManifestRef)
		if err != nil {
			t.Fatalf("cold inline ReadInSession failed: err=%v", err)
		}
		raw, _ := io.ReadAll(f)
		_ = f.Close()
		if !bytes.Contains(raw, []byte("hello.txt")) || obj.ID != snap.ManifestRef {
			t.Fatalf("unexpected inline payload: obj=%+v raw=%q", obj, raw)
		}
		assertZeroNoise(t, "ReadInSession(inline)")

		// Unscoped Lookup / Snapshot / RuntimeArtifact on cold node must return ErrNotFound with 0 full-space scans.
		rtCold, _, _, _, _ := newColdNode(t)
		blobs.reset()
		if _, err := rtCold.Lookup(ctx, space, snap.ObjectID); !errors.Is(err, identity.ErrNotFound) {
			t.Fatalf("cold Lookup expected ErrNotFound, got %v", err)
		}
		if _, err := rtCold.Snapshot(ctx, actor, space, snap.ID); !errors.Is(err, identity.ErrNotFound) {
			t.Fatalf("cold Snapshot expected ErrNotFound, got %v", err)
		}
		if _, err := rtCold.RuntimeArtifact(ctx, actor, space, uuid.NewString()); !errors.Is(err, identity.ErrNotFound) {
			t.Fatalf("cold RuntimeArtifact expected ErrNotFound, got %v", err)
		}
		assertZeroNoise(t, "unscoped cold Lookup/Snapshot/RuntimeArtifact")
	})
}
