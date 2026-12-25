package httptransport

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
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

type stubBuiltinStateStore struct {
	states map[string]map[string]catalog.BuiltinSkillState
}

func (s *stubBuiltinStateStore) ListBuiltinSkillStates(_ context.Context, _, space string) (map[string]catalog.BuiltinSkillState, error) {
	out := make(map[string]catalog.BuiltinSkillState)
	for k, v := range s.states[space] {
		out[k] = v
	}
	return out, nil
}

func (s *stubBuiltinStateStore) SetBuiltinSkillEnabled(_ context.Context, _, space, skillID string, enabled bool) (catalog.BuiltinSkillState, error) {
	if s.states == nil {
		s.states = make(map[string]map[string]catalog.BuiltinSkillState)
	}
	if s.states[space] == nil {
		s.states[space] = make(map[string]catalog.BuiltinSkillState)
	}
	st := catalog.BuiltinSkillState{SkillID: skillID, Enabled: enabled, UpdatedAt: time.Now().UTC()}
	s.states[space][skillID] = st
	return st, nil
}

func TestBuiltinSkillsHTTPAPI(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	var zipBuf bytes.Buffer
	zw := zip.NewWriter(&zipBuf)
	w1, _ := zw.Create("SKILL.md")
	_, _ = w1.Write([]byte("# Notify\nSend email.\n"))
	w2, _ := zw.Create("scripts/notify.sh")
	_, _ = w2.Write([]byte("#!/bin/sh\necho ok\n"))
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	blobs := &stubBlobStore{data: map[string][]byte{
		"mass/builtin-skills/mass-notify-1.0.0.zip": zipBuf.Bytes(),
	}}
	manifestPath := filepath.Join(dir, "builtin.json")
	if err := os.WriteFile(manifestPath, []byte(`{
		"schema_version": 1,
		"skills": [{
			"id": "mass-notify",
			"name": "mass-notify",
			"version": "1.0.0",
			"default_enabled": false,
			"source": {
				"type": "tos",
				"key": "mass/builtin-skills/mass-notify-1.0.0.zip",
				"format": "zip"
			}
		}]
	}`), 0o644); err != nil {
		t.Fatal(err)
	}
	reg, err := catalog.LoadBuiltinRegistry(ctx, manifestPath, catalog.DefaultBuiltinSourceDrivers(blobs))
	if err != nil {
		t.Fatalf("LoadBuiltinRegistry: %v", err)
	}

	_ = ctx
	idRepo := newOpenAPITestRepo()
	member := identity.User{ID: uuid.NewString(), Username: "alice"}
	outsider := identity.User{ID: uuid.NewString(), Username: "bob"}
	spaceID := storage.NewShortID()
	idRepo.members[spaceID] = map[string]bool{member.ID: true}
	sessionToken := idRepo.addCookieSession(member)
	outsiderCookie := idRepo.addCookieSession(outsider)

	key := make([]byte, 32)
	cipher, err := secrets.New(key)
	if err != nil {
		t.Fatal(err)
	}
	idSvc, err := identity.New(idRepo, cipher, time.Hour, key)
	if err != nil {
		t.Fatal(err)
	}
	runToken, revoke, err := idSvc.IssueRunToken(identity.RunTokenOptions{SpaceID: spaceID, ActorID: member.ID, RunID: uuid.NewString()})
	if err != nil {
		t.Fatal(err)
	}
	defer revoke()

	customSkillID := uuid.NewString()
	catRepo := &stubCatalogRepo{
		skills: []catalog.Definition{{ID: customSkillID, Kind: "skill", Name: "custom-skill"}},
	}
	catSvc := &catalog.Service{
		Repo:              catRepo,
		Content:           &resource.ContentStore{MaxBytes: 1 << 20},
		BuiltinRegistry:   reg,
		BuiltinStateStore: &stubBuiltinStateStore{},
	}
	handler := NewHandler(fstest.MapFS{"index.html": {Data: []byte("MASS")}}, "test", slog.New(slog.NewTextHandler(io.Discard, nil)), IdentityOptions{
		Service: idSvc,
		Catalog: catSvc,
		Origin:  "http://mass.test",
	})

	do := func(method, path string, headers map[string]string, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "http://mass.test"+path, strings.NewReader(body))
		for k, v := range headers {
			r.Header.Set(k, v)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w
	}
	cookieHeaders := map[string]string{
		"Cookie": sessionToken,
		"Origin": "http://mass.test",
	}

	// 1. Default GET /skills returns only custom skills
	res := do(http.MethodGet, "/api/v1/spaces/"+spaceID+"/skills", cookieHeaders, "")
	if res.Code != 200 {
		t.Fatalf("GET custom skills = %d %s", res.Code, res.Body.String())
	}
	var customPage identity.Page[catalog.Definition]
	if err := json.Unmarshal(res.Body.Bytes(), &customPage); err != nil {
		t.Fatal(err)
	}
	if len(customPage.Items) != 1 || customPage.Items[0].ID != customSkillID {
		t.Fatalf("unexpected custom skills page: %+v", customPage.Items)
	}

	// 2. GET /skills?source=builtin returns built-in skills with default enabled=false
	res = do(http.MethodGet, "/api/v1/spaces/"+spaceID+"/skills?source=builtin", cookieHeaders, "")
	if res.Code != 200 {
		t.Fatalf("GET builtin skills = %d %s", res.Code, res.Body.String())
	}
	var builtinPage identity.Page[catalog.Definition]
	if err := json.Unmarshal(res.Body.Bytes(), &builtinPage); err != nil {
		t.Fatal(err)
	}
	if len(builtinPage.Items) != 1 || !builtinPage.Items[0].Builtin || builtinPage.Items[0].Enabled == nil || *builtinPage.Items[0].Enabled {
		t.Fatalf("unexpected builtin skills page: %+v", builtinPage.Items)
	}

	// 3. GET /skills/mass-notify/draft returns read-only SKILL.md and assets
	res = do(http.MethodGet, "/api/v1/spaces/"+spaceID+"/skills/mass-notify/draft", cookieHeaders, "")
	if res.Code != 200 {
		t.Fatalf("GET builtin draft = %d %s", res.Code, res.Body.String())
	}
	var draft catalog.Draft
	if err := json.Unmarshal(res.Body.Bytes(), &draft); err != nil {
		t.Fatal(err)
	}
	if !draft.Builtin || !strings.Contains(draft.Document.Markdown, "# Notify") || len(draft.Document.Assets) != 1 {
		t.Fatalf("unexpected builtin draft: %+v", draft)
	}

	// 4. PUT /skills/mass-notify/enabled rejects Bearer run token
	res = do(http.MethodPut, "/api/v1/spaces/"+spaceID+"/skills/mass-notify/enabled", map[string]string{
		"Authorization": "Bearer " + runToken,
		"Content-Type":  "application/json",
	}, `{"enabled":true}`)
	if res.Code != 401 && res.Code != 403 {
		t.Fatalf("PUT enabled with run token = %d, want 401/403", res.Code)
	}

	// 5. PUT /skills/mass-notify/enabled with Cookie + Origin succeeds
	cookieJSON := map[string]string{
		"Cookie":       sessionToken,
		"Origin":       "http://mass.test",
		"Content-Type": "application/json",
	}
	res = do(http.MethodPut, "/api/v1/spaces/"+spaceID+"/skills/mass-notify/enabled", cookieJSON, `{"enabled":true}`)
	if res.Code != 200 {
		t.Fatalf("PUT enabled = %d %s", res.Code, res.Body.String())
	}
	var updated catalog.Definition
	if err := json.Unmarshal(res.Body.Bytes(), &updated); err != nil {
		t.Fatal(err)
	}
	if updated.Enabled == nil || !*updated.Enabled || updated.Archived {
		t.Fatalf("unexpected updated builtin definition: %+v", updated)
	}

	// 6. Non-member is rejected with 403
	outsiderHeaders := map[string]string{
		"Cookie":       outsiderCookie,
		"Origin":       "http://mass.test",
		"Content-Type": "application/json",
	}
	res = do(http.MethodPut, "/api/v1/spaces/"+spaceID+"/skills/mass-notify/enabled", outsiderHeaders, `{"enabled":false}`)
	if res.Code != 403 {
		t.Fatalf("outsider PUT enabled = %d %s, want 403", res.Code, res.Body.String())
	}

	// 7. DELETE, PUT /draft, PUT /archive, POST /versions on built-in skill all return 403
	for _, tc := range []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodDelete, "/api/v1/spaces/" + spaceID + "/skills/mass-notify", ""},
		{http.MethodPut, "/api/v1/spaces/" + spaceID + "/skills/mass-notify/draft", `{"expected_revision":1,"document":{"markdown":"hack","config_yaml":""}}`},
		{http.MethodPut, "/api/v1/spaces/" + spaceID + "/skills/mass-notify/archive", `{"archived":true}`},
		{http.MethodPost, "/api/v1/spaces/" + spaceID + "/skills/mass-notify/versions", `{"expected_revision":1,"label":"v2"}`},
	} {
		res = do(tc.method, tc.path, cookieJSON, tc.body)
		if res.Code != 403 {
			t.Fatalf("%s %s = %d %s, want 403", tc.method, tc.path, res.Code, res.Body.String())
		}
	}
}
