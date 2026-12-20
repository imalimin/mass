package httptransport

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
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
	"github.com/santhosh-tekuri/jsonschema/v6"
	"go.yaml.in/yaml/v4"
)

type httpCountingBlobs struct {
	*fakes.Blobs
	mu          sync.Mutex
	catalogGets int
	bundleGets  int
}

func (b *httpCountingBlobs) Open(ctx context.Context, key, version string) (io.ReadCloser, error) {
	b.mu.Lock()
	switch {
	case strings.HasSuffix(key, "/catalog.json"):
		b.catalogGets++
	case strings.Contains(key, "/versions/"):
		b.bundleGets++
	}
	b.mu.Unlock()
	return b.Blobs.Open(ctx, key, version)
}

func (b *httpCountingBlobs) reset() {
	b.mu.Lock()
	b.catalogGets = 0
	b.bundleGets = 0
	b.mu.Unlock()
}

func (b *httpCountingBlobs) counts() (int, int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.catalogGets, b.bundleGets
}

func compileVersionPageSchema(t *testing.T) *jsonschema.Schema {
	t.Helper()
	data, err := os.ReadFile("../../../api/openapi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := yaml.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	compiler := jsonschema.NewCompiler()
	compiler.AssertFormat()
	if err := compiler.AddResource("https://mass.test/openapi", doc); err != nil {
		t.Fatal(err)
	}
	schema, err := compiler.Compile("https://mass.test/openapi#/components/schemas/DefinitionVersionPage")
	if err != nil {
		t.Fatal(err)
	}
	return schema
}

func TestCatalogVersionsHTTPQueryParamsAndOpenAPIContract(t *testing.T) {
	ctx := context.Background()
	idRepo := newOpenAPITestRepo()
	spaceID := storage.NewShortID()
	owner := identity.User{ID: uuid.NewString(), Username: "owner"}
	idRepo.owners[spaceID] = map[string]bool{owner.ID: true}
	idRepo.members[spaceID] = map[string]bool{owner.ID: true}
	cookie := idRepo.addCookieSession(owner)

	key := bytes.Repeat([]byte{7}, 32)
	cipher, err := secrets.New(key)
	if err != nil {
		t.Fatal(err)
	}
	idSvc, err := identity.New(idRepo, cipher, 0, key)
	if err != nil {
		t.Fatal(err)
	}

	blobs := &httpCountingBlobs{Blobs: fakes.NewBlobs()}
	objects := &archive.Objects{Authorize: idRepo.CheckAccess}
	content := &resource.ContentStore{Repo: objects, Blobs: blobs, Prefix: "test", MaxBytes: 8 << 20}
	model := identity.Model{
		ID: "00000000-0000-4000-8000-000000000001", Name: "fixture", Provider: "ark", Revision: 1,
		ModelID: "fixture", BaseURL: identity.ArkEndpoint, ContextWindow: 32768, MaxOutputTokens: 4096, Enabled: true,
	}
	catRepo := &archive.Catalog{
		Blobs:   blobs,
		Prefix:  "test",
		Objects: objects,
		Content: content,
		Model:   func(context.Context, string, string, string) (identity.Model, error) { return model, nil },
		Audit:   func(context.Context, string, string, string, string) error { return nil },
	}
	objects.Lookups = []archive.ObjectLookup{catRepo.Lookup}
	catSvc := &catalog.Service{
		Repo:        catRepo,
		Content:     content,
		BundleCache: catalog.NewBundleCache(catalog.DefaultBundleCacheMaxEntries, catalog.DefaultBundleCacheMaxBytes),
	}

	draft, err := catSvc.Create(ctx, owner.ID, spaceID, "agent", "demo")
	if err != nil {
		t.Fatal(err)
	}
	cfg := catalog.Config{
		SchemaVersion: 1, Name: "demo", Model: model.ID, Skills: []catalog.SkillRef{}, Tools: []string{"read_file"},
		Context: catalog.ContextConfig{MaxInputTokens: 20000, MaxTokens: 1024, Compression: "summary"},
	}
	cfg.Limits.MaxSteps, cfg.Limits.TimeoutSeconds = 5, 30
	rawCfg, _ := json.Marshal(cfg)
	draft, err = catSvc.Save(ctx, owner.ID, spaceID, "agent", draft.ID, draft.Revision, catalog.Document{
		Markdown:   "hello",
		ConfigYAML: string(rawCfg),
	})
	if err != nil {
		t.Fatal(err)
	}
	v1, err := catSvc.Publish(ctx, owner.ID, spaceID, "agent", draft.ID, "v1", draft.Revision, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := catSvc.Publish(ctx, owner.ID, spaceID, "agent", draft.ID, "v2", draft.Revision, false); err != nil {
		t.Fatal(err)
	}
	if _, err := catSvc.Publish(ctx, owner.ID, spaceID, "agent", draft.ID, "v3", draft.Revision, false); err != nil {
		t.Fatal(err)
	}
	if err := catRepo.CatalogState(ctx, owner.ID, spaceID, "agent", draft.ID, v1.ID, "version.archive", true); err != nil {
		t.Fatal(err)
	}
	if _, err := catSvc.Publish(ctx, owner.ID, spaceID, "agent", draft.ID, "", draft.Revision, true); err != nil {
		t.Fatal(err)
	}

	handler := NewHandler(fstest.MapFS{"index.html": {Data: []byte("ok")}}, "test", slog.New(slog.NewJSONHandler(io.Discard, nil)), IdentityOptions{
		Service: idSvc,
		Catalog: catSvc,
	})
	schema := compileVersionPageSchema(t)

	doGet := func(url string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, url, nil)
		req.Header.Set("Cookie", cookie)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		return w
	}

	base := "/api/v1/spaces/" + spaceID + "/agents/" + draft.ID

	// 1. include_bundle=false&archived=false omits bundle, filters archived, validates against OpenAPI, and triggers 1 TOS GET.
	blobs.reset()
	w := doGet(base + "/versions?include_bundle=false&archived=false")
	if w.Code != 200 {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	catGets, bunGets := blobs.counts()
	if catGets != 1 || bunGets != 0 {
		t.Fatalf("expected 1 catalog GET + 0 bundle GETs, got catalog=%d bundle=%d", catGets, bunGets)
	}
	var payload map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if err := schema.Validate(payload); err != nil {
		t.Fatalf("metadata response violates OpenAPI DefinitionVersionPage: %v", err)
	}
	items := payload["items"].([]any)
	if len(items) != 2 {
		t.Fatalf("expected 2 active versions, got %d", len(items))
	}
	for _, rawItem := range items {
		item := rawItem.(map[string]any)
		if _, hasBundle := item["bundle"]; hasBundle {
			t.Fatalf("expected bundle omitted when include_bundle=false: %v", item)
		}
		if item["archived"].(bool) {
			t.Fatalf("expected archived=false item: %v", item)
		}
	}

	// 2. debug-snapshots with include_bundle=false&archived=false also triggers 1 TOS GET.
	blobs.reset()
	w = doGet(base + "/debug-snapshots?include_bundle=false&archived=false")
	if w.Code != 200 {
		t.Fatalf("debug snapshots expected 200, got %d: %s", w.Code, w.Body.String())
	}
	catGets, bunGets = blobs.counts()
	if catGets != 1 || bunGets != 0 {
		t.Fatalf("expected 1 catalog GET + 0 bundle GETs for debug snapshots, got catalog=%d bundle=%d", catGets, bunGets)
	}
	var debugPayload map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &debugPayload); err != nil {
		t.Fatal(err)
	}
	if err := schema.Validate(debugPayload); err != nil {
		t.Fatalf("debug metadata response violates OpenAPI DefinitionVersionPage: %v", err)
	}

	// 3. Default (omitted include_bundle) preserves backward compatibility and includes bundle.
	w = doGet(base + "/versions")
	if w.Code != 200 {
		t.Fatalf("default versions expected 200, got %d: %s", w.Code, w.Body.String())
	}
	var fullPayload map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &fullPayload); err != nil {
		t.Fatal(err)
	}
	if err := schema.Validate(fullPayload); err != nil {
		t.Fatalf("full response violates OpenAPI DefinitionVersionPage: %v", err)
	}
	fullItems := fullPayload["items"].([]any)
	if len(fullItems) != 3 {
		t.Fatalf("expected 3 total versions by default, got %d", len(fullItems))
	}
	if _, hasBundle := fullItems[0].(map[string]any)["bundle"]; !hasBundle {
		t.Fatalf("expected bundle present by default: %v", fullItems[0])
	}

	// 4. Invalid query params return 400.
	if w := doGet(base + "/versions?include_bundle=yes"); w.Code != 400 {
		t.Fatalf("invalid include_bundle expected 400, got %d", w.Code)
	}
	if w := doGet(base + "/versions?archived=1"); w.Code != 400 {
		t.Fatalf("invalid archived expected 400, got %d", w.Code)
	}

	// 5. Cursor scope isolates include_bundle and archived parameters.
	w = doGet(base + "/versions?include_bundle=false&archived=false&limit=1")
	if w.Code != 200 {
		t.Fatalf("paged versions expected 200, got %d", w.Code)
	}
	var page1 struct {
		NextCursor string `json:"next_cursor"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &page1); err != nil || page1.NextCursor == "" {
		t.Fatalf("expected non-empty next_cursor, got %q (%v)", page1.NextCursor, err)
	}
	if w := doGet(base + "/versions?include_bundle=true&archived=false&limit=1&cursor=" + page1.NextCursor); w.Code != 400 {
		t.Fatalf("expected 400 when reusing cursor across include_bundle values, got %d", w.Code)
	}
	if w := doGet(base + "/versions?include_bundle=false&archived=true&limit=1&cursor=" + page1.NextCursor); w.Code != 400 {
		t.Fatalf("expected 400 when reusing cursor across archived values, got %d", w.Code)
	}
	if w := doGet(base + "/versions?include_bundle=false&archived=false&limit=1&cursor=" + page1.NextCursor); w.Code != 200 {
		t.Fatalf("expected 200 on matching cursor scope, got %d: %s", w.Code, w.Body.String())
	}
}
