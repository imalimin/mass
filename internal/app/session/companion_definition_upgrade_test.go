package session

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/imalimin/mass/internal/adapter/secrets"
	"github.com/imalimin/mass/internal/app/catalog"
	"github.com/imalimin/mass/internal/app/identity"
	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/domain/storage"
	"github.com/imalimin/mass/internal/resource"
	"github.com/imalimin/mass/tests/fakes"
)

type stubUpgradeSessionRepo struct {
	Repository
	calls     int
	lastDef   run.Definition
	lastLabel string
	lastName  string
	updateErr error
}

func (r *stubUpgradeSessionRepo) UpdateSessionDefinition(_ context.Context, _, _, sessionID string, def run.Definition, versionLabel, agentName string) (run.Session, error) {
	r.calls++
	r.lastDef = def
	r.lastLabel = versionLabel
	r.lastName = agentName
	if r.updateErr != nil {
		return run.Session{}, r.updateErr
	}
	return run.Session{
		ID:           sessionID,
		Kind:         run.SessionKindCompanionPrimary,
		DefinitionID: def.AgentID,
		VersionID:    def.VersionID,
		VersionLabel: versionLabel,
		AgentName:    agentName,
	}, nil
}

type stubUpgradeCatalogRepo struct {
	catalog.Repository
	draft        catalog.Draft
	latestFormal catalog.Version
	versions     map[string]catalog.Version
}

func (r *stubUpgradeCatalogRepo) CatalogDraft(_ context.Context, _, _, _, _ string) (catalog.Draft, error) {
	return r.draft, nil
}

func (r *stubUpgradeCatalogRepo) LatestFormalVersion(_ context.Context, _, _, _, _ string) (catalog.Version, bool, error) {
	if r.latestFormal.ID == "" {
		return catalog.Version{}, false, nil
	}
	return r.latestFormal, true, nil
}

func (r *stubUpgradeCatalogRepo) CatalogVersion(_ context.Context, _, _, _, _, versionID string) (catalog.Version, error) {
	v, ok := r.versions[versionID]
	if !ok {
		return catalog.Version{}, identity.ErrNotFound
	}
	return v, nil
}

type stubModelIdentityRepo struct {
	identity.Repository
	model identity.Model
}

func (r *stubModelIdentityRepo) Model(_ context.Context, _, _, _ string) (identity.Model, error) {
	return r.model, nil
}

func (r *stubModelIdentityRepo) ResolveModelSecret(_ context.Context, _, _, _ string) (identity.Model, error) {
	return r.model, nil
}

func TestSyncCompanionDefinitionIfNeeded(t *testing.T) {
	ctx := context.Background()
	spaceID := storage.NewShortID()
	agentID := storage.NewShortID()
	sessionID := storage.NewShortID()
	actorID := uuid.NewString()
	ver1ID := uuid.NewString()
	ver2ID := uuid.NewString()
	modelID := storage.NewShortID()

	cfg := &catalog.Config{
		SchemaVersion: 1,
		Name:          "quant-advisor",
		Model:         modelID,
		Tools:         []string{"read_file"},
		Context:       catalog.ContextConfig{MaxInputTokens: 32000, MaxTokens: 4096, Compression: "off"},
	}
	cfg.Limits.MaxSteps = 12
	cfg.Limits.TimeoutSeconds = 120

	modelVal := identity.Model{
		ID:              modelID,
		Provider:        "ark",
		ModelID:         "deepseek-v3",
		BaseURL:         "https://example.invalid/v1",
		ContextWindow:   64000,
		MaxOutputTokens: 8192,
		Enabled:         true,
	}
	bundle := catalog.Bundle{
		DefinitionID: agentID,
		Name:         "quant-advisor",
		Document: catalog.Document{
			Markdown: "Updated v2 instructions",
		},
		Config: cfg,
		Model:  &modelVal,
	}
	bundleRaw, err := json.Marshal(bundle)
	if err != nil {
		t.Fatal(err)
	}
	bundleSum := sha256.Sum256(bundleRaw)
	bundleSHA := hex.EncodeToString(bundleSum[:])
	bundleObjID := uuid.NewString()
	bundleKey := spaceID + "/catalog/agent/" + agentID + "/" + ver2ID + ".json"

	blobs := fakes.NewBlobs()
	if _, err := blobs.PutNew(ctx, bundleKey, bytes.NewReader(bundleRaw), int64(len(bundleRaw)), "application/json"); err != nil {
		t.Fatal(err)
	}
	bundleObj := storage.Object{
		ID:        bundleObjID,
		SpaceID:   spaceID,
		Kind:      "agent.version",
		MediaType: "application/json",
		Size:      int64(len(bundleRaw)),
		SHA256:    bundleSHA,
		Key:       bundleKey,
		State:     "ready",
	}

	v2 := catalog.Version{
		ID:           ver2ID,
		DefinitionID: agentID,
		Label:        "v2.0.0",
		Debug:        false,
		ContentID:    bundleObjID,
		SHA256:       bundleSHA,
		Object:       &bundleObj,
	}

	catRepo := &stubUpgradeCatalogRepo{
		draft:        catalog.Draft{Definition: catalog.Definition{ID: agentID, Name: "quant-advisor", Archived: false}},
		latestFormal: v2,
		versions:     map[string]catalog.Version{ver2ID: v2},
	}
	cipher, err := secrets.New(bytes.Repeat([]byte{0x33}, 32))
	if err != nil {
		t.Fatal(err)
	}
	keyID, ct, err := cipher.Seal(spaceID, modelID, []byte("sk-test"))
	if err != nil {
		t.Fatal(err)
	}
	modelWithCred := modelVal
	modelWithCred.SecretBindingID = modelID
	modelWithCred.KeyID = keyID
	modelWithCred.Ciphertext = ct
	idRepo := &stubModelIdentityRepo{
		model: modelWithCred,
	}
	sessRepo := &stubUpgradeSessionRepo{}
	svc := &Service{
		Repo: sessRepo,
		Catalog: &catalog.Service{
			Repo:    catRepo,
			Content: &resource.ContentStore{Blobs: blobs, MaxBytes: 1 << 20},
		},
		Identity: &identity.Service{Repo: idRepo, Cipher: cipher},
		ResolveTools: func(in []run.ToolSpec) ([]run.ToolSpec, error) {
			return in, nil
		},
	}

	// 1. Standard session never auto-upgrades.
	stdSess := run.Session{ID: sessionID, SpaceID: spaceID, Kind: run.SessionKindStandard, DefinitionID: agentID, VersionID: ver1ID}
	if got := svc.syncCompanionDefinitionIfNeeded(ctx, actorID, spaceID, stdSess); got.VersionID != ver1ID || sessRepo.calls != 0 {
		t.Fatalf("standard session must not upgrade: got=%+v calls=%d", got, sessRepo.calls)
	}

	// 2. Debug / Draft / Hidden companion sessions never auto-upgrade.
	for _, skip := range []run.Session{
		{ID: sessionID, SpaceID: spaceID, Kind: run.SessionKindCompanionPrimary, DefinitionID: agentID, VersionID: ver1ID, VersionDebug: true},
		{ID: sessionID, SpaceID: spaceID, Kind: run.SessionKindCompanionPrimary, DefinitionID: agentID, VersionID: ver1ID, DraftRevision: 3},
		{ID: sessionID, SpaceID: spaceID, Kind: run.SessionKindCompanionPrimary, DefinitionID: agentID, VersionID: ver1ID, Hide: true},
	} {
		if got := svc.syncCompanionDefinitionIfNeeded(ctx, actorID, spaceID, skip); got.VersionID != ver1ID || sessRepo.calls != 0 {
			t.Fatalf("debug/draft/hidden companion must not upgrade: got=%+v calls=%d", got, sessRepo.calls)
		}
	}

	// 3. Already at latest formal version -> fast-path noop.
	curV2 := run.Session{ID: sessionID, SpaceID: spaceID, Kind: run.SessionKindCompanionPrimary, DefinitionID: agentID, VersionID: ver2ID}
	if got := svc.syncCompanionDefinitionIfNeeded(ctx, actorID, spaceID, curV2); got.VersionID != ver2ID || sessRepo.calls != 0 {
		t.Fatalf("already-latest companion must not call UpdateSessionDefinition: got=%+v calls=%d", got, sessRepo.calls)
	}

	// 4. Companion primary behind latest formal version -> upgrades cleanly to v2.
	compV1 := run.Session{ID: sessionID, SpaceID: spaceID, Kind: run.SessionKindCompanionPrimary, DefinitionID: agentID, VersionID: ver1ID}
	upgraded := svc.syncCompanionDefinitionIfNeeded(ctx, actorID, spaceID, compV1)
	if sessRepo.calls != 1 || upgraded.VersionID != ver2ID || upgraded.VersionLabel != "v2.0.0" || sessRepo.lastDef.Instructions != "Updated v2 instructions" {
		t.Fatalf("expected upgrade to v2, got session=%+v calls=%d def=%+v", upgraded, sessRepo.calls, sessRepo.lastDef)
	}

	// 5. Archived agent fails open gracefully without erroring or upgrading.
	catRepo.draft.Archived = true
	gotArchived := svc.syncCompanionDefinitionIfNeeded(ctx, actorID, spaceID, compV1)
	if gotArchived.VersionID != ver1ID || sessRepo.calls != 1 {
		t.Fatalf("archived agent should fail open keeping v1, got=%+v calls=%d", gotArchived, sessRepo.calls)
	}
}
