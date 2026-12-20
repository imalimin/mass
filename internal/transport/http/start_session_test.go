package httptransport

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/fstest"
	"time"

	"github.com/google/uuid"
	"github.com/imalimin/mass/internal/adapter/secrets"
	"github.com/imalimin/mass/internal/app/catalog"
	"github.com/imalimin/mass/internal/app/identity"
	sessionapp "github.com/imalimin/mass/internal/app/session"
	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/domain/storage"
	"github.com/imalimin/mass/internal/journal"
	"github.com/imalimin/mass/internal/resource"
)

type startSessionTestCatalogRepo struct {
	catalog.Repository
	draft   catalog.Draft
	version catalog.Version
}

func (r *startSessionTestCatalogRepo) CatalogDraft(context.Context, string, string, string, string) (catalog.Draft, error) {
	return r.draft, nil
}
func (r *startSessionTestCatalogRepo) LatestFormalVersion(context.Context, string, string, string, string) (catalog.Version, bool, error) {
	return r.version, true, nil
}
func (r *startSessionTestCatalogRepo) CatalogVersion(context.Context, string, string, string, string, string) (catalog.Version, error) {
	return r.version, nil
}

type startSessionTestRuntimeRepo struct {
	RuntimeRepository
	acceptCalls int
	lastBatch   journal.Batch
}

func (r *startSessionTestRuntimeRepo) FindRuntimeRequest(context.Context, string, string, string, string, string) (string, string, bool, error) {
	return "", "", false, nil
}

func (r *startSessionTestRuntimeRepo) AcceptSessionRun(_ context.Context, actor, space, _, _ string, batch journal.Batch) (run.Session, run.View, error) {
	r.acceptCalls++
	r.lastBatch = batch
	var rd journal.RunData
	_ = json.Unmarshal(batch.Events[2].Data, &rd)
	var sd journal.SessionData
	_ = json.Unmarshal(batch.Events[0].Data, &sd)
	sess := run.Session{
		ID:                        batch.SessionID,
		SpaceID:                   space,
		ActorID:                   actor,
		DefinitionID:              sd.DefinitionID,
		VersionID:                 sd.VersionID,
		Title:                     "hello",
		Interactive:               sd.Interactive,
		InteractionTimeoutSeconds: sd.InteractionTimeoutSeconds,
		CreatedAt:                 time.Now().UTC(),
		UpdatedAt:                 time.Now().UTC(),
	}
	view := run.View{
		Snapshot:     *rd.Snapshot,
		Status:       "queued",
		OwnedLocally: true,
	}
	return sess, view, nil
}

type startSessionIdentityRepo struct {
	*openapiTestRepo
	models map[string]identity.Model
}

func (r *startSessionIdentityRepo) SaveModel(_ context.Context, _, space string, m identity.Model, _ bool) error {
	if r.models == nil {
		r.models = map[string]identity.Model{}
	}
	r.models[space+"/"+m.ID] = m
	return nil
}

func (r *startSessionIdentityRepo) Model(_ context.Context, _, space, id string) (identity.Model, error) {
	m, ok := r.models[space+"/"+id]
	if !ok {
		return identity.Model{}, identity.ErrNotFound
	}
	return m, nil
}

func (r *startSessionIdentityRepo) ResolveModelSecret(ctx context.Context, actor, space, id string) (identity.Model, error) {
	return r.Model(ctx, actor, space, id)
}

func (r *startSessionIdentityRepo) ModelWithSecret(ctx context.Context, actor, space, id string) (identity.Model, error) {
	return r.Model(ctx, actor, space, id)
}

func TestStartSessionEndpointCookieAndBearer(t *testing.T) {
	idRepo := &startSessionIdentityRepo{openapiTestRepo: newOpenAPITestRepo()}
	spaceID := storage.NewShortID()
	agentID := storage.NewShortID()
	versionID := uuid.NewString()
	modelID := uuid.NewString()
	user := identity.User{ID: uuid.NewString(), Username: "starter"}
	cookie := idRepo.addCookieSession(user)
	idRepo.owners[spaceID] = map[string]bool{user.ID: true}
	idRepo.members[spaceID] = map[string]bool{user.ID: true}

	key := make([]byte, 32)
	cipher, err := secrets.New(key)
	if err != nil {
		t.Fatal(err)
	}
	authSvc, err := identity.New(idRepo, cipher, 3600, key)
	if err != nil {
		t.Fatal(err)
	}
	savedModel, err := authSvc.SaveModel(context.Background(), user.ID, spaceID, "", identity.Model{
		Name: "m1", Provider: "ark", ModelID: "ep-1", BaseURL: "https://ark.example/v3",
		APIKey: "secret-key", ContextWindow: 32000, MaxOutputTokens: 4096, Temperature: 0.2, Enabled: true,
	})
	if err != nil {
		t.Fatalf("SaveModel: %v", err)
	}
	_ = modelID
	tokenResp, err := authSvc.CreateOpenAPIToken(context.Background(), user.ID, spaceID, "android", nil)
	if err != nil {
		t.Fatalf("CreateOpenAPIToken: %v", err)
	}

	cfg := &catalog.Config{
		SchemaVersion: 1,
		Name:          "Agent1",
		Model:         savedModel.ID,
		Context:       catalog.ContextConfig{MaxInputTokens: 4096, MaxTokens: 1024, Compression: "none"},
	}
	cfg.Limits.MaxSteps = 8
	cfg.Limits.TimeoutSeconds = 60
	bundle := catalog.Bundle{
		FormatVersion: 1,
		DefinitionID:  agentID,
		Kind:          "agent",
		Name:          "Agent1",
		Revision:      1,
		Document:      catalog.Document{Markdown: "sys"},
		Config:        cfg,
		Model:         &savedModel,
	}
	bundleRaw, _ := json.Marshal(bundle)
	bundleSum := sha256.Sum256(bundleRaw)
	bundleSHA := hex.EncodeToString(bundleSum[:])
	bundleObjID := uuid.NewString()
	inline := &stubInlinePayloadStore{
		obj: storage.Object{
			SpaceID: spaceID, ID: bundleObjID, Kind: "catalog.version", MediaType: "application/json",
			Size: int64(len(bundleRaw)), SHA256: bundleSHA, State: "ready",
		},
		data: bundleRaw,
	}
	content := &resource.ContentStore{MaxBytes: 1 << 20, Inline: inline}
	ver := catalog.Version{
		ID: versionID, DefinitionID: agentID, Label: "v1",
		ContentID: bundleObjID, SHA256: bundleSHA,
	}
	catRepo := &startSessionTestCatalogRepo{
		draft:   catalog.Draft{Definition: catalog.Definition{ID: agentID, Name: "Agent1"}},
		version: ver,
	}
	rtRepo := &startSessionTestRuntimeRepo{}
	notified := 0
	svc := &sessionapp.Service{
		ModelAttempts: 1,
		Repo:          rtRepo,
		Catalog:       &catalog.Service{Repo: catRepo, Content: content},
		Identity:      authSvc,
		Content:       content,
		Notify:        func() { notified++ },
	}
	handler := NewHandler(fstest.MapFS{"index.html": {Data: []byte("ok")}}, "test", slog.New(slog.NewTextHandler(io.Discard, nil)), IdentityOptions{
		Service: authSvc,
		Origin:  "http://mass.test",
		Runtime: &RuntimeOptions{Service: svc, Repo: rtRepo},
	})

	// 1. Cookie auth defaults interactive=true and returns 202 {session, run}.
	body, _ := json.Marshal(map[string]any{
		"idempotency_key": "web-start-1",
		"agent_id":        agentID,
		"text":            "hello from web",
	})
	req := httptest.NewRequest("POST", "http://mass.test/api/v1/spaces/"+spaceID+"/sessions/start", bytes.NewReader(body))
	req.Header.Set("Cookie", cookie)
	req.Header.Set("Origin", "http://mass.test")
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != http.StatusAccepted {
		t.Fatalf("cookie start status=%d body=%s", w.Code, w.Body.String())
	}
	var resp struct {
		Session run.Session `json:"session"`
		Run     run.View    `json:"run"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if !resp.Session.Interactive || !resp.Run.Interactive || resp.Run.SessionID != resp.Session.ID || notified != 1 {
		t.Fatalf("unexpected cookie start response: %+v notified=%d", resp, notified)
	}

	// 2. Bearer auth defaults interactive=false (unless explicitly set) and returns 202.
	body2, _ := json.Marshal(map[string]any{
		"idempotency_key": "android-start-1",
		"agent_id":        agentID,
		"text":            "hello from android",
	})
	req2 := httptest.NewRequest("POST", "http://mass.test/api/v1/spaces/"+spaceID+"/sessions/start", bytes.NewReader(body2))
	req2.Header.Set("Authorization", "Bearer "+tokenResp.Token)
	req2.Header.Set("Content-Type", "application/json")
	w2 := httptest.NewRecorder()
	handler.ServeHTTP(w2, req2)
	if w2.Code != http.StatusAccepted {
		t.Fatalf("bearer start status=%d body=%s", w2.Code, w2.Body.String())
	}
	var resp2 struct {
		Session run.Session `json:"session"`
		Run     run.View    `json:"run"`
	}
	if err := json.Unmarshal(w2.Body.Bytes(), &resp2); err != nil {
		t.Fatalf("decode response2: %v", err)
	}
	if resp2.Session.Interactive || resp2.Run.Interactive {
		t.Fatalf("expected bearer start default interactive=false, got session=%v run=%v", resp2.Session.Interactive, resp2.Run.Interactive)
	}

	// 3. Empty text is rejected with 400.
	body3, _ := json.Marshal(map[string]any{
		"idempotency_key": "bad-start-1",
		"agent_id":        agentID,
		"text":            "   ",
	})
	req3 := httptest.NewRequest("POST", "http://mass.test/api/v1/spaces/"+spaceID+"/sessions/start", bytes.NewReader(body3))
	req3.Header.Set("Cookie", cookie)
	req3.Header.Set("Origin", "http://mass.test")
	req3.Header.Set("Content-Type", "application/json")
	w3 := httptest.NewRecorder()
	handler.ServeHTTP(w3, req3)
	if w3.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for blank text, got %d body=%s", w3.Code, w3.Body.String())
	}
}
