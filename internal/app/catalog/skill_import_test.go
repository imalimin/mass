package catalog

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"io/fs"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/imalimin/mass/internal/domain/storage"
	"github.com/imalimin/mass/internal/resource"
)

func TestImportSkillIgnoresMacOSXEntries(t *testing.T) {
	ctx := context.Background()
	spaceID := storage.NewShortID()
	actorID := uuid.NewString()

	blobs := &publishAttemptBlobs{data: map[string][]byte{}}
	objRepo := &publishAttemptContentRepo{objects: map[string]storage.Object{}}
	repo := &publishAttemptRepo{drafts: map[string]Draft{}}
	svc := &Service{
		Repo: repo,
		Content: &resource.ContentStore{
			Repo:     objRepo,
			Blobs:    blobs,
			MaxBytes: 8 << 20,
		},
	}

	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	addDir := func(name string) {
		t.Helper()
		hdr := &zip.FileHeader{Name: name}
		hdr.SetMode(fs.ModeDir | 0o755)
		if _, err := zw.CreateHeader(hdr); err != nil {
			t.Fatal(err)
		}
	}
	addFile := func(name, content string, mode fs.FileMode) {
		t.Helper()
		hdr := &zip.FileHeader{Name: name}
		hdr.SetMode(mode)
		w, err := zw.CreateHeader(hdr)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}

	addFile("SKILL.md", "---\nname: demo-skill\ndescription: demo\n---\n# Demo\n", 0o644)
	addDir("scripts/")
	addFile("scripts/run.py", "print('ok')\n", 0o644)
	addFile("__MACOSX_notes/readme.txt", "keep me\n", 0o644)

	// macOS Finder / Windows Explorer OS metadata that must be filtered out.
	addDir("__MACOSX/")
	addFile("__MACOSX/._SKILL.md", "appledouble", 0o644)
	addDir("./__MACOSX/scripts/")
	addFile("./__MACOSX/scripts/._run.py", "appledouble", 0o644)
	addDir("scripts/__MACOSX/")
	addFile("scripts/__MACOSX/._nested", "appledouble", 0o644)
	addFile("__MACOSX/._link", "target", fs.ModeSymlink|0o777)
	addFile(".DS_Store", "finder", 0o644)
	addFile("scripts/.DS_Store", "finder", 0o644)
	addFile("scripts/._run.py", "appledouble", 0o644)
	addFile("Thumbs.db", "thumbs", 0o644)

	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}

	draft, err := svc.ImportSkill(ctx, actorID, spaceID, "demo-skill.zip", bytes.NewReader(buf.Bytes()))
	if err != nil {
		t.Fatalf("ImportSkill failed: %v", err)
	}

	gotAssets := make([]string, 0, len(draft.Document.Assets))
	for _, a := range draft.Document.Assets {
		gotAssets = append(gotAssets, a.Path)
	}
	slices.Sort(gotAssets)
	wantAssets := []string{"__MACOSX_notes/readme.txt", "scripts/run.py"}
	if !slices.Equal(gotAssets, wantAssets) {
		t.Fatalf("assets = %v, want %v", gotAssets, wantAssets)
	}

	if !slices.Equal(draft.Document.Directories, []string{"scripts"}) {
		t.Fatalf("directories = %v, want [scripts]", draft.Document.Directories)
	}

	obj, ok := objRepo.objects[draft.ContentID]
	if !ok {
		t.Fatalf("stored package object %q not found", draft.ContentID)
	}
	pkgBytes := blobs.data[obj.Key]
	zr, err := zip.NewReader(bytes.NewReader(pkgBytes), int64(len(pkgBytes)))
	if err != nil {
		t.Fatalf("open stored package: %v", err)
	}
	for _, entry := range zr.File {
		if strings.Contains(entry.Name, "__MACOSX/") || entry.Name == "__MACOSX" {
			t.Fatalf("stored package unexpectedly contains macOS metadata entry %q", entry.Name)
		}
	}
}

func TestImportSkillIgnoresMacOSXSkillDocument(t *testing.T) {
	ctx := context.Background()
	svc := &Service{
		Repo: &publishAttemptRepo{drafts: map[string]Draft{}},
		Content: &resource.ContentStore{
			Repo:     &publishAttemptContentRepo{objects: map[string]storage.Object{}},
			Blobs:    &publishAttemptBlobs{data: map[string][]byte{}},
			MaxBytes: 8 << 20,
		},
	}

	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, err := zw.Create("__MACOSX/SKILL.md")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("# fake")); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}

	_, err = svc.ImportSkill(ctx, uuid.NewString(), storage.NewShortID(), "bad.zip", bytes.NewReader(buf.Bytes()))
	if !errors.Is(err, ErrSkillDocumentMissing) {
		t.Fatalf("err = %v, want ErrSkillDocumentMissing", err)
	}
}

func makeSkillTestZIP(t *testing.T, entries ...[2]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, entry := range entries {
		if strings.HasSuffix(entry[0], "/") {
			hdr := &zip.FileHeader{Name: entry[0]}
			hdr.SetMode(fs.ModeDir | 0o755)
			if _, err := zw.CreateHeader(hdr); err != nil {
				t.Fatal(err)
			}
			continue
		}
		hdr := &zip.FileHeader{Name: entry[0]}
		hdr.SetMode(0o644)
		w, err := zw.CreateHeader(hdr)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(entry[1])); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestImportSkillNameResolution(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		label    string
		filename string
		markdown string
		want     string
		wantAuto bool
	}{
		{
			label:    "frontmatter name overrides zip filename",
			filename: "uploaded-archive.zip",
			markdown: "---\nname: pdf-reader\ndescription: Read PDF\n---\n# PDF\n",
			want:     "pdf-reader",
		},
		{
			label:    "frontmatter name normalized",
			filename: "uploaded-archive.zip",
			markdown: "---\nname: My Cool Skill\n---\n# Body\n",
			want:     "my-cool-skill",
		},
		{
			label:    "frontmatter missing name falls back to zip filename",
			filename: "Fallback_Skill.zip",
			markdown: "---\ndescription: no name here\n---\n# Body\n",
			want:     "fallback_skill",
		},
		{
			label:    "no frontmatter falls back to zip filename",
			filename: "Example Skill.zip",
			markdown: "# Imported Skill\n",
			want:     "example-skill",
		},
		{
			label:    "non-ascii frontmatter name falls back to zip filename",
			filename: "report-helper.zip",
			markdown: "---\nname: 报告助手\n---\n# Body\n",
			want:     "report-helper",
		},
		{
			label:    "invalid frontmatter yaml falls back to zip filename",
			filename: "safe-fallback.zip",
			markdown: "---\nname: [broken\n---\n# Body\n",
			want:     "safe-fallback",
		},
		{
			label:    "unusable frontmatter and filename falls back to generated id name",
			filename: "中文技能.zip",
			markdown: "---\nname: 中文技能\n---\n# Body\n",
			wantAuto: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.label, func(t *testing.T) {
			svc := &Service{
				Repo: &publishAttemptRepo{drafts: map[string]Draft{}},
				Content: &resource.ContentStore{
					Repo:     &publishAttemptContentRepo{objects: map[string]storage.Object{}},
					Blobs:    &publishAttemptBlobs{data: map[string][]byte{}},
					MaxBytes: 8 << 20,
				},
			}
			zipData := makeSkillTestZIP(t, [2]string{"SKILL.md", tc.markdown})
			draft, err := svc.ImportSkill(ctx, uuid.NewString(), storage.NewShortID(), tc.filename, bytes.NewReader(zipData))
			if err != nil {
				t.Fatalf("ImportSkill failed: %v", err)
			}
			if tc.wantAuto {
				if draft.Name != "skill-"+draft.ID[:8] {
					t.Fatalf("draft.Name = %q, want %q", draft.Name, "skill-"+draft.ID[:8])
				}
				return
			}
			if draft.Name != tc.want {
				t.Fatalf("draft.Name = %q, want %q", draft.Name, tc.want)
			}
		})
	}
}

func TestOverwriteSkillReplacesDraftAndChecksRevision(t *testing.T) {
	ctx := context.Background()
	spaceID := storage.NewShortID()
	actorID := uuid.NewString()
	blobs := &publishAttemptBlobs{data: map[string][]byte{}}
	objRepo := &publishAttemptContentRepo{objects: map[string]storage.Object{}}
	repo := &publishAttemptRepo{drafts: map[string]Draft{}}
	svc := &Service{
		Repo: repo,
		Content: &resource.ContentStore{
			Repo:     objRepo,
			Blobs:    blobs,
			MaxBytes: 8 << 20,
		},
	}

	initialZip := makeSkillTestZIP(t,
		[2]string{"SKILL.md", "---\nname: original-skill\n---\n# v1\n"},
		[2]string{"old/", ""},
		[2]string{"old/legacy.txt", "old data"},
	)
	created, err := svc.ImportSkill(ctx, actorID, spaceID, "ignored.zip", bytes.NewReader(initialZip))
	if err != nil {
		t.Fatalf("ImportSkill failed: %v", err)
	}
	if created.Name != "original-skill" || created.Revision != 1 {
		t.Fatalf("unexpected created draft: %+v", created)
	}

	replacementZip := makeSkillTestZIP(t,
		[2]string{"SKILL.md", "---\nname: different-name-in-zip\n---\n# v2\n"},
		[2]string{"scripts/", ""},
		[2]string{"scripts/run.sh", "echo ok\n"},
	)
	// Stale revision must be rejected without modifying the draft.
	if _, err := svc.OverwriteSkill(ctx, actorID, spaceID, created.ID, 99, bytes.NewReader(replacementZip)); !errors.Is(err, ErrDraft) {
		t.Fatalf("stale revision err = %v, want ErrDraft", err)
	}

	// Missing SKILL.md must fail with ErrSkillDocumentMissing and keep old draft intact.
	missingDocZip := makeSkillTestZIP(t, [2]string{"nested/SKILL.md", "# nested"})
	if _, err := svc.OverwriteSkill(ctx, actorID, spaceID, created.ID, created.Revision, bytes.NewReader(missingDocZip)); !errors.Is(err, ErrSkillDocumentMissing) {
		t.Fatalf("missing SKILL.md err = %v, want ErrSkillDocumentMissing", err)
	}

	updated, err := svc.OverwriteSkill(ctx, actorID, spaceID, created.ID, created.Revision, bytes.NewReader(replacementZip))
	if err != nil {
		t.Fatalf("OverwriteSkill failed: %v", err)
	}
	// Keeps original skill ID & Name, increments revision, replaces document completely.
	if updated.ID != created.ID || updated.Name != "original-skill" || updated.Revision != 2 {
		t.Fatalf("unexpected updated metadata: %+v", updated)
	}
	if updated.Document.Markdown != "---\nname: different-name-in-zip\n---\n# v2\n" {
		t.Fatalf("unexpected markdown: %q", updated.Document.Markdown)
	}
	if !slices.Equal(updated.Document.Directories, []string{"scripts"}) {
		t.Fatalf("directories = %v, want [scripts]", updated.Document.Directories)
	}
	if len(updated.Document.Assets) != 1 || updated.Document.Assets[0].Path != "scripts/run.sh" {
		t.Fatalf("assets = %+v, want only scripts/run.sh", updated.Document.Assets)
	}

	// Verify stored package can be decoded cleanly via svc.Draft (revision & definition ID match).
	loaded, err := svc.Draft(ctx, actorID, spaceID, "skill", created.ID)
	if err != nil {
		t.Fatalf("Draft after OverwriteSkill failed: %v", err)
	}
	if loaded.Revision != 2 || loaded.Document.Markdown != updated.Document.Markdown || len(loaded.Document.Assets) != 1 {
		t.Fatalf("loaded draft mismatch: %+v", loaded)
	}

	// Archived skill cannot be overwritten.
	archived := repo.drafts[created.ID]
	archived.Archived = true
	repo.drafts[created.ID] = archived
	if _, err := svc.OverwriteSkill(ctx, actorID, spaceID, created.ID, updated.Revision, bytes.NewReader(replacementZip)); !errors.Is(err, ErrConfig) {
		t.Fatalf("archived overwrite err = %v, want ErrConfig", err)
	}
}
