package catalog_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/imalimin/mass/internal/app/catalog"
	"github.com/imalimin/mass/internal/app/identity"
	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/domain/storage"
)

type memoryToolCreds struct {
	keys map[string]string
}

func newMemoryToolCreds() *memoryToolCreds {
	return &memoryToolCreds{keys: map[string]string{}}
}

func (m *memoryToolCreds) k(space, agent, tool string) string {
	return space + "|" + agent + "|" + tool
}

func (m *memoryToolCreds) HasAgentToolCredential(_ context.Context, _, space, agentID, toolName string) (bool, error) {
	_, ok := m.keys[m.k(space, agentID, toolName)]
	return ok, nil
}

func (m *memoryToolCreds) ListAgentToolCredentials(_ context.Context, _, space, agentID string) (map[string]identity.ToolCredentialStatus, error) {
	out := map[string]identity.ToolCredentialStatus{}
	if key, ok := m.keys[m.k(space, agentID, run.WebTool)]; ok {
		now := time.Now().UTC()
		out[run.WebTool] = identity.ToolCredentialStatus{
			Configured: true,
			KeyHint:    identity.MaskAPIKey(key),
			UpdatedAt:  &now,
		}
	}
	return out, nil
}

func (m *memoryToolCreds) SaveAgentToolCredential(_ context.Context, _, space, agentID, toolName, apiKey string) (identity.ToolCredentialStatus, error) {
	if strings.TrimSpace(apiKey) == "" || strings.ContainsAny(apiKey, " \t\r\n\x00") {
		return identity.ToolCredentialStatus{}, identity.ErrInvalid
	}
	m.keys[m.k(space, agentID, toolName)] = apiKey
	now := time.Now().UTC()
	return identity.ToolCredentialStatus{Configured: true, KeyHint: identity.MaskAPIKey(apiKey), UpdatedAt: &now}, nil
}

func (m *memoryToolCreds) DeleteAgentToolCredential(_ context.Context, _, space, agentID, toolName string) error {
	delete(m.keys, m.k(space, agentID, toolName))
	return nil
}

func (m *memoryToolCreds) DeleteAgentEncryptedRecords(_ context.Context, _, space, agentID string) error {
	prefix := space + "|" + agentID + "|"
	for key := range m.keys {
		if strings.HasPrefix(key, prefix) {
			delete(m.keys, key)
		}
	}
	return nil
}

type simpleCatalogRepo struct {
	drafts map[string]catalog.Draft
}

func newSimpleCatalogRepo() *simpleCatalogRepo {
	return &simpleCatalogRepo{drafts: map[string]catalog.Draft{}}
}

func (r *simpleCatalogRepo) CatalogCreate(_ context.Context, _, _ string, d catalog.Draft) error {
	r.drafts[d.ID] = d
	return nil
}
func (r *simpleCatalogRepo) CatalogList(context.Context, string, string, string, identity.Query) ([]catalog.Definition, error) {
	return nil, nil
}
func (r *simpleCatalogRepo) CatalogDraft(_ context.Context, _, _, _, id string) (catalog.Draft, error) {
	d, ok := r.drafts[id]
	if !ok {
		return catalog.Draft{}, identity.ErrNotFound
	}
	return d, nil
}
func (r *simpleCatalogRepo) CatalogSave(_ context.Context, _, _ string, d catalog.Draft) error {
	d.Revision++
	r.drafts[d.ID] = d
	return nil
}
func (r *simpleCatalogRepo) CatalogPrepare(_ context.Context, _, _, id string, rev int64) (catalog.Bundle, error) {
	d := r.drafts[id]
	if d.Revision != rev {
		return catalog.Bundle{}, catalog.ErrDraft
	}
	cfg, err := catalog.ValidateDocument("agent", d.Name, d.Document, true)
	if err != nil {
		return catalog.Bundle{}, err
	}
	return catalog.Bundle{FormatVersion: 1, Kind: "agent", DefinitionID: d.ID, Name: d.Name, Revision: d.Revision, Document: d.Document, Config: cfg}, nil
}
func (r *simpleCatalogRepo) CatalogPublish(context.Context, string, string, *catalog.Version) error {
	return nil
}
func (r *simpleCatalogRepo) CatalogVersions(context.Context, string, string, string, string, bool, identity.Query) ([]catalog.Version, error) {
	return nil, nil
}
func (r *simpleCatalogRepo) CatalogVersion(context.Context, string, string, string, string, string) (catalog.Version, error) {
	return catalog.Version{}, identity.ErrNotFound
}
func (r *simpleCatalogRepo) LatestFormalVersion(context.Context, string, string, string, string) (catalog.Version, bool, error) {
	return catalog.Version{}, false, nil
}
func (r *simpleCatalogRepo) CatalogReferences(context.Context, string, string, string, string, string, identity.Query) ([]catalog.Reference, error) {
	return nil, nil
}
func (r *simpleCatalogRepo) CatalogState(context.Context, string, string, string, string, string, string, bool) error {
	return nil
}
func (r *simpleCatalogRepo) CatalogDelete(_ context.Context, _, _, _, id string) error {
	delete(r.drafts, id)
	return nil
}

func makeAgentConfigJSON(name string, tools []string) string {
	raw, _ := json.Marshal(map[string]any{
		"schema_version": 1,
		"name":           name,
		"model":          "11111111-1111-4111-8111-111111111111",
		"skills":         []any{},
		"tools":          tools,
		"context":        map[string]any{"max_input_tokens": 16000, "max_tokens": 4000, "compression": "summary"},
		"limits":         map[string]any{"max_steps": 20, "timeout_seconds": 300},
	})
	return string(raw)
}

func TestWebToolCredentialEnforcementInCatalog(t *testing.T) {
	ctx := context.Background()
	space := storage.NewShortID()
	creds := newMemoryToolCreds()
	repo := newSimpleCatalogRepo()
	svc := &catalog.Service{Repo: repo, ToolCredentials: creds}

	created, err := svc.Create(ctx, "u1", space, "agent", "researcher")
	if err != nil {
		t.Fatalf("create agent: %v", err)
	}

	docWithWeb := catalog.Document{
		Markdown:   "You research topics on the web.",
		ConfigYAML: makeAgentConfigJSON("researcher", []string{"read_file", run.WebTool}),
	}

	// 1. Enabling web without specifying DeepSeek API Key must fail closed.
	if _, err := svc.Save(ctx, "u1", space, "agent", created.ID, created.Revision, docWithWeb); !errors.Is(err, catalog.ErrToolCredentialRequired) {
		t.Fatalf("expected ErrToolCredentialRequired without key, got %v", err)
	}

	// 2. Enabling web WITH DeepSeek API Key succeeds and returns masked status only.
	const secretKey = "sk-deepseek-prod-abcd1234"
	saved, err := svc.SaveWithCredentials(ctx, "u1", space, "agent", created.ID, created.Revision, docWithWeb, map[string]catalog.ToolCredentialInput{
		run.WebTool: {APIKey: secretKey},
	})
	if err != nil {
		t.Fatalf("save with key: %v", err)
	}
	if !saved.ToolCredentials[run.WebTool].Configured || saved.ToolCredentials[run.WebTool].KeyHint != "sk-...1234" {
		t.Fatalf("unexpected draft tool_credentials: %+v", saved.ToolCredentials)
	}
	if strings.Contains(saved.Document.ConfigYAML, secretKey) {
		t.Fatal("API key must never be stored in config_yaml")
	}

	// 3. Subsequent save keeping web enabled reuses stored key cleanly.
	saved2, err := svc.Save(ctx, "u1", space, "agent", created.ID, saved.Revision, docWithWeb)
	if err != nil {
		t.Fatalf("resave with existing key: %v", err)
	}

	// 4. Clearing key while web is still enabled is rejected.
	if _, err := svc.SaveWithCredentials(ctx, "u1", space, "agent", created.ID, saved2.Revision, docWithWeb, map[string]catalog.ToolCredentialInput{
		run.WebTool: {Clear: true},
	}); !errors.Is(err, catalog.ErrToolCredentialRequired) {
		t.Fatalf("expected ErrToolCredentialRequired when clearing key with web enabled, got %v", err)
	}

	// 5. Copying agent strips web tool and does NOT copy credentials.
	copied, err := svc.Copy(ctx, "u1", space, "agent", created.ID, "researcher_copy")
	if err != nil {
		t.Fatalf("copy agent: %v", err)
	}
	if strings.Contains(copied.Document.ConfigYAML, `"web"`) {
		t.Fatalf("expected copied agent config to strip web tool: %s", copied.Document.ConfigYAML)
	}
	if has, _ := creds.HasAgentToolCredential(ctx, "u1", space, copied.ID, run.WebTool); has {
		t.Fatal("expected copied agent to not inherit source credentials")
	}

	// 6. Publishing fails if credential was removed behind the scenes.
	_ = creds.DeleteAgentToolCredential(ctx, "u1", space, created.ID, run.WebTool)
	if _, err := svc.Publish(ctx, "u1", space, "agent", created.ID, "v1", saved2.Revision, false); !errors.Is(err, catalog.ErrToolCredentialRequired) {
		t.Fatalf("expected Publish to reject missing web credential, got %v", err)
	}

	// 7. Deleting agent cleans up encrypted records.
	_, _ = creds.SaveAgentToolCredential(ctx, "u1", space, created.ID, run.WebTool, secretKey)
	if err := svc.Delete(ctx, "u1", space, "agent", created.ID); err != nil {
		t.Fatalf("delete agent: %v", err)
	}
	if has, _ := creds.HasAgentToolCredential(ctx, "u1", space, created.ID, run.WebTool); has {
		t.Fatal("expected deleting agent to remove its encrypted records")
	}
}
