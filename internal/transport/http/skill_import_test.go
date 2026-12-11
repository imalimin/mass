package httptransport

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http/httptest"
	"slices"
	"testing"
	"testing/fstest"

	"github.com/google/uuid"
	"github.com/imalimin/mass/internal/adapter/archive"
	"github.com/imalimin/mass/internal/adapter/secrets"
	"github.com/imalimin/mass/internal/app/catalog"
	"github.com/imalimin/mass/internal/app/identity"
	"github.com/imalimin/mass/internal/domain/storage"
	"github.com/imalimin/mass/internal/resource"
	"github.com/imalimin/mass/tests/fakes"
)

func buildRawSkillZip(t *testing.T, files map[string]string, dirs ...string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, dir := range dirs {
		if _, err := zw.Create(dir + "/"); err != nil {
			t.Fatal(err)
		}
	}
	for name, body := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(w, body); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestSkillImportAndOverwriteEndpoints(t *testing.T) {
	baseRepo := newOpenAPITestRepo()
	owner := identity.User{ID: uuid.NewString(), Username: "owner"}
	outsider := identity.User{ID: uuid.NewString(), Username: "outsider"}
	spaceID := storage.NewShortID()
	baseRepo.members[spaceID] = map[string]bool{owner.ID: true}
	baseRepo.owners[spaceID] = map[string]bool{owner.ID: true}
	ownerCookie := baseRepo.addCookieSession(owner)
	outsiderCookie := baseRepo.addCookieSession(outsider)

	cipher, err := secrets.New(bytes.Repeat([]byte{9}, 32))
	if err != nil {
		t.Fatal(err)
	}
	authSvc := &identity.Service{Repo: baseRepo, Cipher: cipher}

	blobs := fakes.NewBlobs()
	objects := &archive.Objects{
		Authorize: func(ctx context.Context, actor, space string, _ bool) error {
			return baseRepo.CheckAccess(ctx, actor, space, false)
		},
	}
	content := &resource.ContentStore{Repo: objects, Blobs: blobs, Prefix: "test", MaxBytes: 8 << 20}
	catRepo := &archive.Catalog{
		Blobs:   blobs,
		Prefix:  "test",
		Objects: objects,
		Content: content,
		Audit:   func(context.Context, string, string, string, string) error { return nil },
	}
	objects.Lookups = []archive.ObjectLookup{catRepo.Lookup}
	catSvc := &catalog.Service{Repo: catRepo, Content: content}

	handler := NewHandler(
		fstest.MapFS{"index.html": {Data: []byte("MASS")}},
		"test",
		slog.New(slog.NewTextHandler(io.Discard, nil)),
		IdentityOptions{
			Service: authSvc,
			Origin:  "http://mass.test",
			Catalog: catSvc,
			Storage: &StorageOptions{Content: content},
		},
	)

	postZip := func(route, cookie, contentType string, body []byte) *httptest.ResponseRecorder {
		r := httptest.NewRequest("POST", "http://mass.test/api/v1"+route, bytes.NewReader(body))
		r.Header.Set("Origin", "http://mass.test")
		r.Header.Set("Content-Type", contentType)
		r.Header.Set("Cookie", cookie)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w
	}

	// 1. Import uses SKILL.md frontmatter name over zip filename.
	zip1 := buildRawSkillZip(t, map[string]string{
		"SKILL.md":      "---\nname: frontmatter-skill\ndescription: v1\n---\n# v1\n",
		"old/notes.txt": "old",
	}, "old")
	w := postZip("/spaces/"+spaceID+"/skills/import?filename=archive-name.zip", ownerCookie, "application/zip", zip1)
	if w.Code != 201 {
		t.Fatalf("import frontmatter skill: want 201, got %d %s", w.Code, w.Body.String())
	}
	var created catalog.Draft
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if created.Name != "frontmatter-skill" || created.Revision != 1 {
		t.Fatalf("unexpected imported draft: %+v", created)
	}

	// 2. Import falls back to zip filename when SKILL.md has no parseable name.
	zipFallback := buildRawSkillZip(t, map[string]string{
		"SKILL.md": "# No frontmatter\n",
	})
	w = postZip("/spaces/"+spaceID+"/skills/import?filename=Fallback+Zip.zip", ownerCookie, "application/zip", zipFallback)
	if w.Code != 201 {
		t.Fatalf("import fallback skill: want 201, got %d %s", w.Code, w.Body.String())
	}
	var fallback catalog.Draft
	if err := json.Unmarshal(w.Body.Bytes(), &fallback); err != nil {
		t.Fatal(err)
	}
	if fallback.Name != "fallback-zip" {
		t.Fatalf("fallback name = %q, want fallback-zip", fallback.Name)
	}

	// 3. Overwrite existing skill draft via ZIP.
	zip2 := buildRawSkillZip(t, map[string]string{
		"SKILL.md":       "---\nname: ignored-new-name\n---\n# v2 replaced\n",
		"scripts/run.py": "print('v2')\n",
	}, "scripts")
	// Missing expected_revision -> 400
	w = postZip("/spaces/"+spaceID+"/skills/"+created.ID+"/import", ownerCookie, "application/zip", zip2)
	if w.Code != 400 {
		t.Fatalf("missing expected_revision: want 400, got %d %s", w.Code, w.Body.String())
	}
	// Wrong content type -> 415
	w = postZip("/spaces/"+spaceID+"/skills/"+created.ID+"/import?expected_revision=1", ownerCookie, "application/json", zip2)
	if w.Code != 415 {
		t.Fatalf("wrong content-type: want 415, got %d %s", w.Code, w.Body.String())
	}
	// Outsider -> 403
	w = postZip("/spaces/"+spaceID+"/skills/"+created.ID+"/import?expected_revision=1", outsiderCookie, "application/zip", zip2)
	if w.Code != 403 {
		t.Fatalf("outsider overwrite: want 403, got %d %s", w.Code, w.Body.String())
	}
	// Valid overwrite -> 200
	w = postZip("/spaces/"+spaceID+"/skills/"+created.ID+"/import?expected_revision=1", ownerCookie, "application/zip", zip2)
	if w.Code != 200 {
		t.Fatalf("overwrite skill: want 200, got %d %s", w.Code, w.Body.String())
	}
	var updated catalog.Draft
	if err := json.Unmarshal(w.Body.Bytes(), &updated); err != nil {
		t.Fatal(err)
	}
	if updated.ID != created.ID || updated.Name != "frontmatter-skill" || updated.Revision != 2 {
		t.Fatalf("unexpected overwritten draft metadata: %+v", updated)
	}
	if updated.Document.Markdown != "---\nname: ignored-new-name\n---\n# v2 replaced\n" ||
		!slices.Equal(updated.Document.Directories, []string{"scripts"}) ||
		len(updated.Document.Assets) != 1 || updated.Document.Assets[0].Path != "scripts/run.py" {
		t.Fatalf("unexpected overwritten draft document: %+v", updated.Document)
	}

	// 4. Stale revision -> 409 draft_conflict
	w = postZip("/spaces/"+spaceID+"/skills/"+created.ID+"/import?expected_revision=1", ownerCookie, "application/zip", zip2)
	if w.Code != 409 {
		t.Fatalf("stale revision overwrite: want 409, got %d %s", w.Code, w.Body.String())
	}
	var errBody ErrorBody
	if err := json.Unmarshal(w.Body.Bytes(), &errBody); err != nil {
		t.Fatal(err)
	}
	if errBody.Code != "draft_conflict" {
		t.Fatalf("stale revision code = %q, want draft_conflict", errBody.Code)
	}

	// 5. GET draft reflects overwritten package cleanly.
	getReq := httptest.NewRequest("GET", "http://mass.test/api/v1/spaces/"+spaceID+"/skills/"+created.ID+"/draft", nil)
	getReq.Header.Set("Cookie", ownerCookie)
	getW := httptest.NewRecorder()
	handler.ServeHTTP(getW, getReq)
	if getW.Code != 200 {
		t.Fatalf("get overwritten draft: want 200, got %d %s", getW.Code, getW.Body.String())
	}
	var reloaded catalog.Draft
	if err := json.Unmarshal(getW.Body.Bytes(), &reloaded); err != nil {
		t.Fatal(err)
	}
	if reloaded.Revision != 2 || reloaded.Document.Markdown != updated.Document.Markdown || len(reloaded.Document.Assets) != 1 {
		t.Fatalf("reloaded draft mismatch: %+v", reloaded)
	}
}
