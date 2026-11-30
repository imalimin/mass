package httptransport

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net/http/httptest"
	"testing"
	"testing/fstest"
	"time"

	"github.com/google/uuid"
	"github.com/imalimin/mass/internal/adapter/secrets"
	"github.com/imalimin/mass/internal/app/catalog"
	"github.com/imalimin/mass/internal/app/identity"
	"github.com/imalimin/mass/internal/domain/storage"
	"github.com/imalimin/mass/internal/resource"
)

func buildTestSkillZip(t *testing.T, skillID, skillName, markdown string, dirs []string, files map[string]string) ([]byte, string) {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	assets := make([]catalog.Asset, 0, len(files))
	for p, body := range files {
		raw := []byte(body)
		sum := sha256.Sum256(raw)
		w, err := zw.Create(p)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(raw); err != nil {
			t.Fatal(err)
		}
		assets = append(assets, catalog.Asset{
			Path:      p,
			SHA256:    hex.EncodeToString(sum[:]),
			Size:      int64(len(raw)),
			MediaType: "text/plain",
		})
	}
	for _, d := range dirs {
		if _, err := zw.Create(d + "/"); err != nil {
			t.Fatal(err)
		}
	}
	bundle := catalog.Bundle{
		FormatVersion: 1,
		DefinitionID:  skillID,
		Kind:          "skill",
		Name:          skillName,
		Revision:      1,
		Document: catalog.Document{
			Assets:      assets,
			Directories: dirs,
		},
		Bindings: []catalog.Binding{},
	}
	rawBundle, err := json.Marshal(bundle)
	if err != nil {
		t.Fatal(err)
	}
	w, err := zw.Create(resource.SkillManifestPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(rawBundle); err != nil {
		t.Fatal(err)
	}
	w, err = zw.Create(resource.SkillDocumentPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte(markdown)); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	rawZip := buf.Bytes()
	sum := sha256.Sum256(rawZip)
	return rawZip, hex.EncodeToString(sum[:])
}

func TestDownloadAgentPackage(t *testing.T) {
	baseRepo := newOpenAPITestRepo()
	owner := identity.User{ID: uuid.NewString(), Username: "owner"}
	outsider := identity.User{ID: uuid.NewString(), Username: "outsider"}
	spaceID := storage.NewShortID()
	baseRepo.members[spaceID] = map[string]bool{owner.ID: true}
	baseRepo.owners[spaceID] = map[string]bool{owner.ID: true}
	ownerCookie := baseRepo.addCookieSession(owner)
	outsiderCookie := baseRepo.addCookieSession(outsider)

	skillAlphaID := uuid.NewString()
	skillBetaID := uuid.NewString()
	alphaObjID := uuid.NewString()
	betaOldObjID := uuid.NewString()
	betaLatestObjID := uuid.NewString()

	alphaZip, alphaSHA := buildTestSkillZip(
		t,
		skillAlphaID,
		"alpha-skill",
		"---\nname: alpha-skill\ndescription: alpha\n---\n# Alpha Skill\n",
		[]string{"templates"},
		map[string]string{"scripts/check.py": "print('alpha')\n"},
	)
	betaOldZip, betaOldSHA := buildTestSkillZip(
		t,
		skillBetaID,
		"beta-skill",
		"# Beta Old\n",
		nil,
		map[string]string{"references/guide.txt": "old guide"},
	)
	betaLatestZip, betaLatestSHA := buildTestSkillZip(
		t,
		skillBetaID,
		"beta-skill",
		"# Beta Latest\n",
		nil,
		map[string]string{"references/guide.txt": "latest guide"},
	)

	blobs := &stubBlobStore{data: map[string][]byte{
		"skills/alpha.zip":       alphaZip,
		"skills/beta-old.zip":    betaOldZip,
		"skills/beta-latest.zip": betaLatestZip,
	}}
	objRepo := &stubObjectRepo{objects: map[string]storage.Object{
		alphaObjID:      {ID: alphaObjID, SpaceID: spaceID, Kind: resource.SkillPackageKind, Key: "skills/alpha.zip", Size: int64(len(alphaZip)), SHA256: alphaSHA},
		betaOldObjID:    {ID: betaOldObjID, SpaceID: spaceID, Kind: resource.SkillPackageKind, Key: "skills/beta-old.zip", Size: int64(len(betaOldZip)), SHA256: betaOldSHA},
		betaLatestObjID: {ID: betaLatestObjID, SpaceID: spaceID, Kind: resource.SkillPackageKind, Key: "skills/beta-latest.zip", Size: int64(len(betaLatestZip)), SHA256: betaLatestSHA},
	}}

	agentID := storage.NewShortID()
	bareAgentID := storage.NewShortID()
	agentConfig, err := json.Marshal(map[string]any{
		"schema_version": 1,
		"name":           "ops-assistant",
		"model":          uuid.NewString(),
		"skills": []map[string]string{
			{"id": skillAlphaID, "version": "v1"},
			{"id": skillBetaID, "version": "latest"},
		},
		"tools":   []string{"read_file"},
		"context": map[string]any{"max_input_tokens": 24000, "max_tokens": 8000, "compression": "summary"},
		"limits":  map[string]any{"max_steps": 50, "timeout_seconds": 300},
	})
	if err != nil {
		t.Fatal(err)
	}

	catRepo := &stubCatalogRepo{
		drafts: map[string]catalog.Draft{
			agentID: {
				Definition: catalog.Definition{ID: agentID, Kind: "agent", Name: "ops-assistant"},
				Revision:   3,
				Document: catalog.Document{
					Markdown:   "# Ops Assistant\nFollow runbook carefully.\n",
					ConfigYAML: string(agentConfig),
				},
			},
			bareAgentID: {
				Definition: catalog.Definition{ID: bareAgentID, Kind: "agent", Name: "bare-agent"},
				Revision:   1,
				Document: catalog.Document{
					Markdown: "# Bare Agent\n",
				},
			},
		},
		versions: map[string][]catalog.Version{
			skillAlphaID: {
				{ID: uuid.NewString(), DefinitionID: skillAlphaID, Label: "v1", ContentID: alphaObjID, SHA256: alphaSHA, CreatedAt: time.Now().Add(-time.Hour)},
			},
			skillBetaID: {
				{ID: uuid.NewString(), DefinitionID: skillBetaID, Label: "v1", ContentID: betaOldObjID, SHA256: betaOldSHA, CreatedAt: time.Now().Add(-2 * time.Hour)},
				{ID: uuid.NewString(), DefinitionID: skillBetaID, Label: "v2", ContentID: betaLatestObjID, SHA256: betaLatestSHA, CreatedAt: time.Now().Add(-10 * time.Minute)},
			},
		},
	}

	content := &resource.ContentStore{Repo: objRepo, Blobs: blobs, MaxBytes: 8 << 20}
	catSvc := &catalog.Service{Repo: catRepo, Content: content}
	cipher, err := secrets.New([]byte("01234567890123456789012345678901"))
	if err != nil {
		t.Fatal(err)
	}
	idSvc := &identity.Service{Repo: baseRepo, Cipher: cipher}
	handler := NewHandler(
		fstest.MapFS{"index.html": {Data: []byte("MASS")}},
		"test",
		slog.New(slog.NewTextHandler(io.Discard, nil)),
		IdentityOptions{Service: idSvc, Catalog: catSvc},
	)

	// 1. Authorized download with AGENTS.md + pinned & latest skills.
	req := httptest.NewRequest("GET", "/api/v1/spaces/"+spaceID+"/agents/"+agentID+"/package", nil)
	req.Header.Set("Cookie", ownerCookie)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("status = %d, want 200, body=%s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Content-Type"); got != "application/zip" {
		t.Fatalf("Content-Type = %q, want application/zip", got)
	}
	if got := rec.Header().Get("Content-Disposition"); got != `attachment; filename=ops-assistant.zip` {
		t.Fatalf("Content-Disposition = %q", got)
	}
	if got := rec.Header().Get("X-Mass-Agent-Id"); got != agentID {
		t.Fatalf("X-Mass-Agent-Id = %q, want %q", got, agentID)
	}

	zr, err := zip.NewReader(bytes.NewReader(rec.Body.Bytes()), int64(rec.Body.Len()))
	if err != nil {
		t.Fatalf("open response zip: %v", err)
	}
	entries := map[string]string{}
	dirs := map[string]bool{}
	for _, f := range zr.File {
		if f.FileInfo().IsDir() {
			dirs[f.Name] = true
			continue
		}
		rc, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		raw, err := io.ReadAll(rc)
		_ = rc.Close()
		if err != nil {
			t.Fatal(err)
		}
		entries[f.Name] = string(raw)
	}

	wantFiles := map[string]string{
		"AGENTS.md":                              "# Ops Assistant\nFollow runbook carefully.\n",
		"skills/alpha-skill/SKILL.md":            "---\nname: alpha-skill\ndescription: alpha\n---\n# Alpha Skill\n",
		"skills/alpha-skill/scripts/check.py":    "print('alpha')\n",
		"skills/beta-skill/SKILL.md":             "# Beta Latest\n",
		"skills/beta-skill/references/guide.txt": "latest guide",
	}
	if len(entries) != len(wantFiles) {
		t.Fatalf("entries = %v, want %v", entries, wantFiles)
	}
	for k, want := range wantFiles {
		if got := entries[k]; got != want {
			t.Fatalf("entry %q = %q, want %q", k, got, want)
		}
	}
	if !dirs["skills/alpha-skill/templates/"] {
		t.Fatalf("expected skills/alpha-skill/templates/ directory in zip, got dirs=%v", dirs)
	}

	// 2. Bare agent with no config / no skills still downloads AGENTS.md.
	reqBare := httptest.NewRequest("GET", "/api/v1/spaces/"+spaceID+"/agents/"+bareAgentID+"/package", nil)
	reqBare.Header.Set("Cookie", ownerCookie)
	recBare := httptest.NewRecorder()
	handler.ServeHTTP(recBare, reqBare)
	if recBare.Code != 200 {
		t.Fatalf("bare status = %d, want 200", recBare.Code)
	}
	zrBare, err := zip.NewReader(bytes.NewReader(recBare.Body.Bytes()), int64(recBare.Body.Len()))
	if err != nil {
		t.Fatal(err)
	}
	if len(zrBare.File) != 1 || zrBare.File[0].Name != "AGENTS.md" {
		t.Fatalf("bare zip entries = %v, want only AGENTS.md", zrBare.File)
	}

	// 3. Outsider is forbidden.
	reqOut := httptest.NewRequest("GET", "/api/v1/spaces/"+spaceID+"/agents/"+agentID+"/package", nil)
	reqOut.Header.Set("Cookie", outsiderCookie)
	recOut := httptest.NewRecorder()
	handler.ServeHTTP(recOut, reqOut)
	if recOut.Code != 403 {
		t.Fatalf("outsider status = %d, want 403", recOut.Code)
	}

	// 4. Unauthenticated is rejected.
	reqAnon := httptest.NewRequest("GET", "/api/v1/spaces/"+spaceID+"/agents/"+agentID+"/package", nil)
	recAnon := httptest.NewRecorder()
	handler.ServeHTTP(recAnon, reqAnon)
	if recAnon.Code != 401 {
		t.Fatalf("anon status = %d, want 401", recAnon.Code)
	}
}
