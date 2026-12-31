package workspace

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/domain/storage"
	"github.com/imalimin/mass/internal/resource"
)

func sha(s string) string { h := sha256.Sum256([]byte(s)); return hex.EncodeToString(h[:]) }

func TestBrowseWorkspace(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	manager, err := New(base, storage.Limits{MaxArchiveFileBytes: 1 << 20, MaxTotalBytes: 2 << 20})
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	space, session := storage.NewShortID(), storage.NewShortID()
	scope := run.Session{SpaceID: space, ID: session}
	workspaces := &resource.RunWorkspaces{Workspaces: manager}
	view, err := workspaces.Browse(ctx, "", scope, ".", nil)
	if err != nil || !view.Directory || len(view.Entries) > 0 || manager.Exists(space, session) {
		t.Fatalf("browse missing workspace: %+v, %v", view, err)
	}
	if err := manager.With(ctx, space, session, func(dir resource.WorkspaceDir) error {
		if err := dir.Root().Mkdir("skills", 0700); err != nil {
			return err
		}
		files := map[string][]byte{
			"AGENTS.md":       []byte("# 指令\n"),
			"skills/empty.md": {},
			"skills/data.bin": {0xff, 0},
			"skills/large.md": bytes.Repeat([]byte("a"), (256<<10)+1),
		}
		for name, data := range files {
			if err := dir.Root().WriteFile(name, data, 0600); err != nil {
				return err
			}
		}
		return dir.Root().Symlink("AGENTS.md", "alias.md")
	}); err != nil {
		t.Fatal(err)
	}
	view, err = workspaces.Browse(ctx, "", scope, ".", nil)
	want := []resource.WorkspaceEntry{{Name: "AGENTS.md"}, {Name: "skills", Directory: true}}
	if err != nil || !view.Directory || !slices.Equal(view.Entries, want) {
		t.Fatalf("browse root: %+v, %v", view, err)
	}
	for _, item := range []struct {
		path, text, status string
		wantError          error
	}{
		{path: "AGENTS.md", text: "# 指令\n"},
		{path: "skills/empty.md"},
		{path: "skills/data.bin", status: "binary"},
		{path: "skills/large.md", status: "too_large"},
		{path: "skills/missing.md", wantError: storage.ErrBlobNotFound},
		{path: "alias.md", wantError: storage.ErrWorkspace},
		{path: "../outside", wantError: storage.ErrInvalid},
	} {
		t.Run(item.path, func(t *testing.T) {
			view, err := workspaces.Browse(ctx, "", scope, item.path, nil)
			if !errors.Is(err, item.wantError) || view.Directory || view.Text != item.text || view.Status != item.status {
				t.Fatalf("browse path: %+v, %v", view, err)
			}
		})
	}
	// Archive packs all regular workspace files (including binary and large files) into a ZIP
	// while excluding symlinks, and cleans up the temporary archive file on Close.
	archive, err := workspaces.Archive(ctx, "", scope, nil)
	if err != nil {
		t.Fatalf("Archive failed: %v", err)
	}
	tmpPath := archive.Name()
	zipBytes, err := io.ReadAll(archive)
	if closeErr := archive.Close(); err != nil || closeErr != nil {
		t.Fatalf("Archive read/close failed: %v, %v", err, closeErr)
	}
	if int64(len(zipBytes)) != archive.Size {
		t.Fatalf("Archive size mismatch: %d != %d", len(zipBytes), archive.Size)
	}
	if _, statErr := os.Stat(tmpPath); !errors.Is(statErr, fs.ErrNotExist) {
		t.Fatalf("temporary archive file was not cleaned up: %v", statErr)
	}
	zr, err := zip.NewReader(bytes.NewReader(zipBytes), int64(len(zipBytes)))
	if err != nil {
		t.Fatalf("invalid workspace zip: %v", err)
	}
	got := map[string][]byte{}
	for _, entry := range zr.File {
		if entry.FileInfo().IsDir() {
			continue
		}
		rc, err := entry.Open()
		if err != nil {
			t.Fatal(err)
		}
		raw, err := io.ReadAll(rc)
		rc.Close()
		if err != nil {
			t.Fatal(err)
		}
		got[entry.Name] = raw
	}
	for name, wantBytes := range map[string][]byte{
		"AGENTS.md":       []byte("# 指令\n"),
		"skills/empty.md": {},
		"skills/data.bin": {0xff, 0},
		"skills/large.md": bytes.Repeat([]byte("a"), (256<<10)+1),
	} {
		if !bytes.Equal(got[name], wantBytes) {
			t.Fatalf("zip entry %q mismatch: got %d bytes, want %d bytes", name, len(got[name]), len(wantBytes))
		}
	}
	if _, leaked := got["alias.md"]; leaked {
		t.Fatal("symlink alias.md was included in workspace zip")
	}
	// Missing/empty workspace still yields a valid empty ZIP archive.
	emptyArchive, err := workspaces.Archive(ctx, "", run.Session{SpaceID: space, ID: storage.NewShortID()}, nil)
	if err != nil {
		t.Fatalf("Archive on empty workspace failed: %v", err)
	}
	emptyBytes, err := io.ReadAll(emptyArchive)
	emptyArchive.Close()
	if err != nil {
		t.Fatal(err)
	}
	emptyZR, err := zip.NewReader(bytes.NewReader(emptyBytes), int64(len(emptyBytes)))
	if err != nil || len(emptyZR.File) != 0 {
		t.Fatalf("empty workspace zip invalid: len=%d err=%v", len(emptyZR.File), err)
	}
}

func TestWithMissingWorkspace(t *testing.T) {
	ctx := context.Background()
	manager, err := New(t.TempDir(), storage.Limits{MaxArchiveFileBytes: 16, MaxTotalBytes: 32})
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	space, session := storage.NewShortID(), storage.NewShortID()
	failed := errors.New("snapshot unavailable")
	err = manager.WithMissing(ctx, space, session, func(dir resource.WorkspaceDir) error {
		if err := dir.Root().WriteFile("partial.txt", []byte("partial"), 0600); err != nil {
			return err
		}
		return failed
	})
	if !errors.Is(err, failed) || manager.Exists(space, session) {
		t.Fatalf("failed recovery left a workspace: %v", err)
	}
	if err := manager.WithMissing(ctx, space, session, func(dir resource.WorkspaceDir) error {
		return dir.Root().WriteFile("restored.txt", []byte("restored"), 0600)
	}); err != nil {
		t.Fatal(err)
	}
	if err := manager.WithMissing(ctx, space, session, func(resource.WorkspaceDir) error {
		return errors.New("must not restore over an existing directory")
	}); err != nil {
		t.Fatal(err)
	}
}

func archive(t *testing.T, headers []*tar.Header, contents []string) []byte {
	t.Helper()
	var b bytes.Buffer
	gz := gzip.NewWriter(&b)
	tw := tar.NewWriter(gz)
	for i, h := range headers {
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if i < len(contents) {
			if _, err := tw.Write([]byte(contents[i])); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	gz.Close()
	return b.Bytes()
}
func TestRestoreRejectsUnsafeOrIncompleteArchives(t *testing.T) {
	limits := storage.Limits{MaxArchiveFileBytes: 16, MaxTotalBytes: 32}
	m, err := New(t.TempDir(), limits)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	valid := storage.Manifest{FormatVersion: 1, Entries: []storage.Entry{{Path: "x", Type: "file", Size: 1, SHA256: sha("a")}}}
	reg := func(name string) *tar.Header {
		return &tar.Header{Name: name, Typeflag: tar.TypeReg, Size: 1, Mode: 0777}
	}
	good := archive(t, []*tar.Header{reg("x")}, []string{"a"})
	tests := []struct {
		name     string
		data     []byte
		manifest storage.Manifest
	}{
		{"traversal", archive(t, []*tar.Header{reg("../x")}, []string{"a"}), valid},
		{"absolute", archive(t, []*tar.Header{reg("/x")}, []string{"a"}), valid},
		{"duplicate", archive(t, []*tar.Header{reg("x"), reg("x")}, []string{"a", "a"}), valid},
		{"symlink", archive(t, []*tar.Header{{Name: "x", Typeflag: tar.TypeSymlink, Linkname: "/tmp"}}, nil), valid},
		{"hardlink", archive(t, []*tar.Header{{Name: "x", Typeflag: tar.TypeLink, Linkname: "../outside"}}, nil), valid},
		{"device", archive(t, []*tar.Header{{Name: "x", Typeflag: tar.TypeChar}}, nil), valid},
		{"digest", archive(t, []*tar.Header{reg("x")}, []string{"b"}), valid},
		{"missing", archive(t, nil, nil), valid},
		{"truncated_gzip", good[:len(good)-5], valid},
		{"wrong_version", good, storage.Manifest{FormatVersion: 2}},
		{"too_large", good, storage.Manifest{FormatVersion: 1, Entries: []storage.Entry{{Path: "x", Type: "file", Size: 100, SHA256: sha("a")}}}},
		{"invalid_manifest_path", good, storage.Manifest{FormatVersion: 1, Entries: []storage.Entry{{Path: "../x", Type: "file", Size: 1, SHA256: sha("a")}}}},
		{"case_collision", good, storage.Manifest{FormatVersion: 1, Entries: []storage.Entry{{Path: "x", Type: "file", Size: 1, SHA256: sha("a")}, {Path: "X", Type: "file", Size: 1, SHA256: sha("a")}}}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := m.With(context.Background(), storage.NewShortID(), storage.NewShortID(), func(dir resource.WorkspaceDir) error {
				if err := dir.Restore(context.Background(), bytes.NewReader(tc.data), tc.manifest); err == nil {
					t.Fatal("unsafe archive accepted")
				}
				entries, err := fs.ReadDir(dir.Root().FS(), ".")
				if err != nil {
					t.Fatal(err)
				}
				if len(entries) != 0 {
					t.Fatal("partial restore exposed")
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
		})
	}
	t.Run("valid_restricts_permissions", func(t *testing.T) {
		if err := m.With(context.Background(), storage.NewShortID(), storage.NewShortID(), func(dir resource.WorkspaceDir) error {
			if err := dir.Restore(context.Background(), bytes.NewReader(good), valid); err != nil {
				return err
			}
			info, err := dir.Root().Stat("x")
			if err != nil {
				return err
			}
			if info.Mode().Perm() != 0600 {
				t.Fatal("archive permissions retained")
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	})
}
func TestPackBoundariesAndLockCancellation(t *testing.T) {
	base := t.TempDir()
	m, err := New(base, storage.Limits{MaxArchiveFileBytes: 16, MaxTotalBytes: 32})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	space, session := storage.NewShortID(), storage.NewShortID()
	if err = m.With(context.Background(), space, session, func(dir resource.WorkspaceDir) error {
		for _, name := range []string{"first", "second", "third"} {
			if err := dir.Root().WriteFile(name, make([]byte, 16), 0600); err != nil {
				return err
			}
		}
		if f, _, err := dir.Pack(context.Background(), nil); err == nil {
			f.Close()
			t.Fatal("archive exceeded the workspace byte limit")
		}
		for _, name := range []string{"first", "second", "third"} {
			if err := dir.Root().Remove(name); err != nil {
				return err
			}
		}
		dir.Root().Mkdir("empty", 0700)
		packed, manifest, err := dir.Pack(context.Background(), nil)
		if err != nil {
			return err
		}
		defer packed.Close()
		if len(manifest.Entries) != 1 || manifest.Entries[0].Type != "directory" {
			t.Fatal("empty directory not packed")
		}
		if _, err = io.ReadAll(packed); err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
		defer cancel()
		if err = m.With(ctx, space, session, func(resource.WorkspaceDir) error { t.Fatal("lock acquired while held"); return nil }); err != context.DeadlineExceeded {
			t.Fatal("lock wait ignored cancellation", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	linked := storage.NewShortID()
	os.Symlink(filepath.Join(base, space+"_"+session), filepath.Join(base, space+"_"+linked))
	if err = m.With(context.Background(), space, linked, func(resource.WorkspaceDir) error { return nil }); err == nil {
		t.Fatal("session symlink accepted")
	}
}

func TestPackAndRestoreHostLocalFiles(t *testing.T) {
	ctx := context.Background()
	const threshold = 2 << 20
	limits := storage.Limits{MaxArchiveFileBytes: threshold, MaxTotalBytes: 2 * threshold}
	origin, err := New(t.TempDir(), limits)
	if err != nil {
		t.Fatal(err)
	}
	defer origin.Close()
	destination, err := New(t.TempDir(), limits)
	if err != nil {
		t.Fatal(err)
	}
	defer destination.Close()
	space, session := storage.NewShortID(), storage.NewShortID()
	linkTarget := t.TempDir()
	random := rand.NewChaCha8([32]byte{1})
	contents := make([]byte, threshold+1)
	random.Read(contents)
	var raw []byte
	var manifest storage.Manifest
	if err := origin.With(ctx, space, session, func(dir resource.WorkspaceDir) error {
		root := dir.Root()
		if err := root.Mkdir(".data", 0700); err != nil {
			return err
		}
		if err := root.Symlink(linkTarget, ".data/host-link"); err != nil {
			return err
		}
		for name, size := range map[string]int{".data/large": threshold + 1, ".data/equal": threshold, ".small": threshold - 1} {
			if err := root.WriteFile(name, contents[:size], 0600); err != nil {
				return err
			}
			random.Read(contents)
		}
		archive, packed, err := dir.Pack(ctx, nil)
		if err != nil {
			return err
		}
		defer archive.Close()
		manifest = packed
		raw, err = io.ReadAll(archive)
		if err != nil {
			return err
		}
		if !slices.Equal(manifest.LocalFiles, []string{".data/host-link", ".data/large"}) || len(manifest.Entries) != 3 || len(raw) <= threshold {
			t.Fatalf("unexpected packed files or archive size: %+v, %d", manifest, len(raw))
		}
		before, err := root.ReadFile(".data/large")
		if err != nil {
			return err
		}
		if err := root.WriteFile(".data/equal", []byte("unsaved"), 0600); err != nil {
			return err
		}
		if err := dir.Restore(ctx, bytes.NewReader(raw), manifest); err != nil {
			return err
		}
		if target, err := root.Readlink(".data/host-link"); err != nil || target != linkTarget {
			t.Fatalf("same-host restore changed the link: %q, %v", target, err)
		}
		after, err := root.ReadFile(".data/large")
		if err != nil || !bytes.Equal(before, after) {
			t.Fatalf("same-host restore changed local file: %v", err)
		}
		if info, err := root.Stat(".data/equal"); err != nil || info.Size() != threshold {
			t.Fatalf("same-host restore did not restore archived sibling: %v", err)
		}
		if err := root.WriteFile(".data/equal", before, 0600); err != nil {
			return err
		}
		if err := dir.Restore(ctx, bytes.NewReader(raw), manifest); !errors.Is(err, storage.ErrConflict) {
			t.Fatalf("restore overwrote a new large file: %v", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := destination.With(ctx, space, session, func(dir resource.WorkspaceDir) error {
		if err := dir.Restore(ctx, bytes.NewReader(raw), manifest); err != nil {
			return err
		}
		for _, name := range manifest.LocalFiles {
			if _, err := dir.Root().Lstat(name); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("new host received local-only entry %q: %v", name, err)
			}
		}
		if info, err := dir.Root().Stat(".small"); err != nil || info.Size() != threshold-1 {
			t.Fatalf("new host did not receive the small hidden file: %v", err)
		}
		archive, packed, err := dir.Pack(ctx, manifest.LocalFiles)
		if err != nil {
			return err
		}
		defer archive.Close()
		if !slices.Equal(packed.LocalFiles, manifest.LocalFiles) {
			t.Fatalf("missing path lost after another save: %v", packed.LocalFiles)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestRestoreSubdirOnlyMaterializesPrefix(t *testing.T) {
	ctx := context.Background()
	limits := storage.Limits{MaxArchiveFileBytes: 1 << 20, MaxTotalBytes: 4 << 20}
	srcMgr, err := New(t.TempDir(), limits)
	if err != nil {
		t.Fatal(err)
	}
	defer srcMgr.Close()
	dstMgr, err := New(t.TempDir(), limits)
	if err != nil {
		t.Fatal(err)
	}
	defer dstMgr.Close()

	space, parentID, childID := storage.NewShortID(), storage.NewShortID(), storage.NewShortID()
	var rawArchive []byte
	var manifest storage.Manifest
	if err := srcMgr.With(ctx, space, parentID, func(dir resource.WorkspaceDir) error {
		root := dir.Root()
		for _, d := range []string{"shared", "shared/creds", "shared/market", ".config", "shared_other"} {
			if err := root.Mkdir(d, 0700); err != nil {
				return err
			}
		}
		files := map[string]string{
			"shared/creds/read.json": `{"token":"read-only"}`,
			"shared/market/cal.json": `{"US":252}`,
			".config/trade.json":     `{"token":"secret-trade"}`,
			"private.txt":            "private-only",
			"shared_other/leak.txt":  "must-not-match-prefix",
		}
		for p, body := range files {
			if err := root.WriteFile(p, []byte(body), 0600); err != nil {
				return err
			}
		}
		f, m, err := dir.Pack(ctx, nil)
		if err != nil {
			return err
		}
		defer f.Close()
		rawArchive, err = io.ReadAll(f)
		manifest = m
		return err
	}); err != nil {
		t.Fatal(err)
	}

	type subdirRestorer interface {
		RestoreSubdir(context.Context, io.Reader, storage.Manifest, string) error
	}
	if err := dstMgr.With(ctx, space, childID, func(dir resource.WorkspaceDir) error {
		restorer, ok := dir.(subdirRestorer)
		if !ok {
			t.Fatal("directory does not implement RestoreSubdir")
		}
		// Invalid prefixes rejected.
		for _, bad := range []string{"", "../shared", "a/../b"} {
			if err := restorer.RestoreSubdir(ctx, bytes.NewReader(rawArchive), manifest, bad); err == nil {
				t.Fatalf("expected invalid prefix %q to fail", bad)
			}
		}
		// Valid prefix restores ONLY shared/... entries.
		if err := restorer.RestoreSubdir(ctx, bytes.NewReader(rawArchive), manifest, "shared"); err != nil {
			t.Fatalf("RestoreSubdir: %v", err)
		}
		gotRead, err := dir.Root().ReadFile("shared/creds/read.json")
		if err != nil || string(gotRead) != `{"token":"read-only"}` {
			t.Fatalf("unexpected shared/creds/read.json: %q err=%v", string(gotRead), err)
		}
		gotCal, err := dir.Root().ReadFile("shared/market/cal.json")
		if err != nil || string(gotCal) != `{"US":252}` {
			t.Fatalf("unexpected shared/market/cal.json: %q err=%v", string(gotCal), err)
		}
		for _, forbidden := range []string{".config", ".config/trade.json", "private.txt", "shared_other", "shared_other/leak.txt"} {
			if _, err := dir.Root().Lstat(forbidden); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("expected %q not to be materialized, lstat err=%v", forbidden, err)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Tampered manifest digest for a shared file fails with ErrIntegrity.
	badManifest := manifest
	badManifest.Entries = append([]storage.Entry(nil), manifest.Entries...)
	for i := range badManifest.Entries {
		if badManifest.Entries[i].Path == "shared/creds/read.json" {
			badManifest.Entries[i].SHA256 = sha("tampered")
		}
	}
	if err := dstMgr.With(ctx, space, storage.NewShortID(), func(dir resource.WorkspaceDir) error {
		restorer := dir.(subdirRestorer)
		if err := restorer.RestoreSubdir(ctx, bytes.NewReader(rawArchive), badManifest, "shared"); !errors.Is(err, storage.ErrIntegrity) {
			t.Fatalf("expected ErrIntegrity on tampered shared file, got %v", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
