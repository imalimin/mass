package archive

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"

	"github.com/imalimin/mass/internal/app/catalog"
	"github.com/imalimin/mass/internal/app/identity"
	"github.com/imalimin/mass/internal/domain/storage"
	"github.com/imalimin/mass/internal/resource"
	"github.com/imalimin/mass/tests/fakes"
)

type countingOpenBlobs struct {
	*fakes.Blobs
	mu          sync.Mutex
	catalogGets int
	bundleGets  int
	otherGets   int
}

func (b *countingOpenBlobs) Open(ctx context.Context, key, version string) (io.ReadCloser, error) {
	b.mu.Lock()
	switch {
	case strings.HasSuffix(key, "/catalog.json"):
		b.catalogGets++
	case strings.Contains(key, "/versions/"):
		b.bundleGets++
	default:
		b.otherGets++
	}
	b.mu.Unlock()
	return b.Blobs.Open(ctx, key, version)
}

func (b *countingOpenBlobs) reset() {
	b.mu.Lock()
	b.catalogGets = 0
	b.bundleGets = 0
	b.otherGets = 0
	b.mu.Unlock()
}

func (b *countingOpenBlobs) counts() (catalogGets, bundleGets, otherGets int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.catalogGets, b.bundleGets, b.otherGets
}

func newTestCatalogNode(blobs storage.BlobStore, model identity.Model) (*Catalog, *catalog.Service) {
	objects := &Objects{Authorize: func(context.Context, string, string, bool) error { return nil }}
	content := &resource.ContentStore{Repo: objects, Blobs: blobs, Prefix: "test", MaxBytes: 8 << 20}
	repo := &Catalog{
		Blobs:   blobs,
		Prefix:  "test",
		Objects: objects,
		Content: content,
		Model:   func(context.Context, string, string, string) (identity.Model, error) { return model, nil },
		Audit:   func(context.Context, string, string, string, string) error { return nil },
	}
	objects.Lookups = []ObjectLookup{repo.Lookup}
	svc := &catalog.Service{
		Repo:        repo,
		Content:     content,
		BundleCache: catalog.NewBundleCache(catalog.DefaultBundleCacheMaxEntries, catalog.DefaultBundleCacheMaxBytes),
	}
	return repo, svc
}

func TestCatalogVersionsLightweightIOAndMultiNodeCacheConsistency(t *testing.T) {
	ctx := t.Context()
	space := storage.NewShortID()
	blobs := &countingOpenBlobs{Blobs: fakes.NewBlobs()}
	model := identity.Model{
		ID: "00000000-0000-4000-8000-000000000001", Name: "fixture", Provider: "ark",
		ModelID: "fixture", BaseURL: identity.ArkEndpoint, ContextWindow: 32768, MaxOutputTokens: 4096, Enabled: true,
	}

	repoA, svcA := newTestCatalogNode(blobs, model)
	_, svcB := newTestCatalogNode(blobs, model)

	makeConfig := func(name string) string {
		cfg := catalog.Config{
			SchemaVersion: 1,
			Name:          name,
			Model:         model.ID,
			Skills:        []catalog.SkillRef{},
			Tools:         []string{"read_file"},
			Context: catalog.ContextConfig{
				MaxInputTokens: 20000,
				MaxTokens:      1024,
				Compression:    "summary",
			},
		}
		cfg.Limits.MaxSteps, cfg.Limits.TimeoutSeconds = 5, 30
		raw, _ := json.Marshal(cfg)
		return string(raw)
	}

	draft, err := svcA.Create(ctx, "actor", space, "agent", "assistant")
	if err != nil {
		t.Fatal(err)
	}
	draft, err = svcA.Save(ctx, "actor", space, "agent", draft.ID, draft.Revision, catalog.Document{
		Markdown:   "You are helpful.",
		ConfigYAML: makeConfig("assistant"),
	})
	if err != nil {
		t.Fatal(err)
	}

	// Publish 30 formal versions (archive first 5) + 25 debug snapshots (archive first 5) = 55 versions.
	var formalIDs, debugIDs []string
	for i := 1; i <= 30; i++ {
		v, err := svcA.Publish(ctx, "actor", space, "agent", draft.ID, fmt.Sprintf("v%d", i), draft.Revision, false)
		if err != nil {
			t.Fatalf("publish v%d: %v", i, err)
		}
		formalIDs = append(formalIDs, v.ID)
		if i <= 5 {
			if err := repoA.CatalogState(ctx, "actor", space, "agent", draft.ID, v.ID, "version.archive", true); err != nil {
				t.Fatalf("archive v%d: %v", i, err)
			}
		}
	}
	for i := 1; i <= 25; i++ {
		v, err := svcA.Publish(ctx, "actor", space, "agent", draft.ID, "", draft.Revision, true)
		if err != nil {
			t.Fatalf("publish debug %d: %v", i, err)
		}
		debugIDs = append(debugIDs, v.ID)
		if i <= 5 {
			if err := repoA.CatalogState(ctx, "actor", space, "agent", draft.ID, v.ID, "version.archive", true); err != nil {
				t.Fatalf("archive debug %d: %v", i, err)
			}
		}
	}

	// 1. Lightweight listing with archived=false: each endpoint must trigger only 1 TOS GET (catalog.json).
	activeOnly := false
	archivedOnly := true
	blobs.reset()
	activeFormal, err := svcA.VersionsWithOptions(ctx, "actor", space, "agent", draft.ID, false, identity.Query{Limit: 100}, catalog.VersionListOptions{
		IncludeBundle: false,
		Archived:      &activeOnly,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(activeFormal) != 25 {
		t.Fatalf("expected 25 active formal versions, got %d", len(activeFormal))
	}
	for _, v := range activeFormal {
		if v.Archived || !v.Bundle.IsZero() {
			t.Fatalf("expected active metadata-only version, got archived=%v format=%d", v.Archived, v.Bundle.FormatVersion)
		}
	}
	catGets, bunGets, otherGets := blobs.counts()
	if catGets != 1 || bunGets != 0 || otherGets != 0 {
		t.Fatalf("expected 1 catalog GET and 0 bundle GETs for formal list, got catalog=%d bundle=%d other=%d", catGets, bunGets, otherGets)
	}

	blobs.reset()
	activeDebug, err := svcA.VersionsWithOptions(ctx, "actor", space, "agent", draft.ID, true, identity.Query{Limit: 100}, catalog.VersionListOptions{
		IncludeBundle: false,
		Archived:      &activeOnly,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(activeDebug) != 20 {
		t.Fatalf("expected 20 active debug snapshots, got %d", len(activeDebug))
	}
	catGets, bunGets, otherGets = blobs.counts()
	if catGets != 1 || bunGets != 0 || otherGets != 0 {
		t.Fatalf("expected 1 catalog GET and 0 bundle GETs for debug list, got catalog=%d bundle=%d other=%d", catGets, bunGets, otherGets)
	}

	archivedFormal, err := svcA.VersionsWithOptions(ctx, "actor", space, "agent", draft.ID, false, identity.Query{Limit: 100}, catalog.VersionListOptions{
		IncludeBundle: false,
		Archived:      &archivedOnly,
	})
	if err != nil || len(archivedFormal) != 5 {
		t.Fatalf("expected 5 archived formal versions, got %d (%v)", len(archivedFormal), err)
	}

	// 2. Full hydration (include_bundle=true) on cold Node B must avoid Catalog.Lookup (1 catalog GET + N bundle GETs, not 2N+1).
	blobs.reset()
	fullFormal, err := svcB.Versions(ctx, "actor", space, "agent", draft.ID, false, identity.Query{Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	if len(fullFormal) != 30 {
		t.Fatalf("expected 30 formal versions, got %d", len(fullFormal))
	}
	for _, v := range fullFormal {
		if v.Bundle.FormatVersion != 1 || v.Bundle.DefinitionID != draft.ID {
			t.Fatalf("expected hydrated bundle, got %+v", v.Bundle)
		}
	}
	catGets, bunGets, _ = blobs.counts()
	if catGets != 1 || bunGets != 30 {
		t.Fatalf("expected 1 catalog GET + 30 bundle GETs on cold hydration, got catalog=%d bundle=%d", catGets, bunGets)
	}

	// Second full hydration on Node B hits immutable local LRU cache: 1 catalog GET + 0 bundle GETs.
	blobs.reset()
	fullFormalAgain, err := svcB.Versions(ctx, "actor", space, "agent", draft.ID, false, identity.Query{Limit: 100})
	if err != nil || len(fullFormalAgain) != 30 {
		t.Fatalf("cached full hydration failed: len=%d err=%v", len(fullFormalAgain), err)
	}
	catGets, bunGets, _ = blobs.counts()
	if catGets != 1 || bunGets != 0 {
		t.Fatalf("expected 1 catalog GET + 0 bundle GETs on warm LRU cache, got catalog=%d bundle=%d", catGets, bunGets)
	}

	// 3. Single version read on warm Node B hits LRU cache: 1 catalog GET + 0 bundle GETs.
	blobs.reset()
	v10, err := svcB.Version(ctx, "actor", space, "agent", draft.ID, formalIDs[9])
	if err != nil || v10.Bundle.FormatVersion != 1 || v10.Archived {
		t.Fatalf("warm single version read failed: %+v (%v)", v10, err)
	}
	catGets, bunGets, _ = blobs.counts()
	if catGets != 1 || bunGets != 0 {
		t.Fatalf("expected 1 catalog GET + 0 bundle GETs on cached Version(), got catalog=%d bundle=%d", catGets, bunGets)
	}

	// 4. Multi-node consistency: Node B publishes v31, creates a new debug snapshot, and archives v10.
	// Node A must immediately observe all mutations with zero stale catalog state.
	v31, err := svcB.Publish(ctx, "actor", space, "agent", draft.ID, "v31", draft.Revision, false)
	if err != nil {
		t.Fatalf("node B publish v31: %v", err)
	}
	newDebug, err := svcB.Publish(ctx, "actor", space, "agent", draft.ID, "", draft.Revision, true)
	if err != nil {
		t.Fatalf("node B publish debug: %v", err)
	}
	if err := svcB.Repo.CatalogState(ctx, "actor", space, "agent", draft.ID, formalIDs[9], "version.archive", true); err != nil {
		t.Fatalf("node B archive v10: %v", err)
	}

	nodeAFormal, err := svcA.VersionsWithOptions(ctx, "actor", space, "agent", draft.ID, false, identity.Query{Limit: 100}, catalog.VersionListOptions{
		IncludeBundle: false,
		Archived:      &activeOnly,
	})
	if err != nil {
		t.Fatal(err)
	}
	var sawV31, sawV10 bool
	for _, v := range nodeAFormal {
		if v.ID == v31.ID {
			sawV31 = true
		}
		if v.ID == formalIDs[9] {
			sawV10 = true
		}
	}
	if !sawV31 || sawV10 {
		t.Fatalf("node A observed stale formal versions: sawV31=%v sawArchivedV10=%v", sawV31, sawV10)
	}

	nodeADebug, err := svcA.VersionsWithOptions(ctx, "actor", space, "agent", draft.ID, true, identity.Query{Limit: 100}, catalog.VersionListOptions{
		IncludeBundle: false,
		Archived:      &activeOnly,
	})
	if err != nil {
		t.Fatal(err)
	}
	var sawNewDebug bool
	for _, v := range nodeADebug {
		if v.ID == newDebug.ID {
			sawNewDebug = true
		}
	}
	if !sawNewDebug {
		t.Fatal("node A did not immediately see new debug snapshot published on node B")
	}

	// Single Version() on Node A must reflect archived=true immediately even though bundle is cached locally!
	reloadedV10, err := svcA.Version(ctx, "actor", space, "agent", draft.ID, formalIDs[9])
	if err != nil {
		t.Fatal(err)
	}
	if !reloadedV10.Archived || reloadedV10.Bundle.FormatVersion != 1 {
		t.Fatalf("expected archived=true and valid bundle on node A, got archived=%v format=%d", reloadedV10.Archived, reloadedV10.Bundle.FormatVersion)
	}

	// 5. Tampered remote bundle must fail integrity verification and never enter cache.
	_, svcC := newTestCatalogNode(blobs, model)
	tamperKey := Key("test", space, "agents", draft.ID, "versions", v31.ContentID+".json")
	blobs.Data[tamperKey] = []byte(`{"tampered":true}`)
	if _, err := svcC.Version(ctx, "actor", space, "agent", draft.ID, v31.ID); !errors.Is(err, storage.ErrIntegrity) {
		t.Fatalf("expected ErrIntegrity on tampered bundle, got %v", err)
	}
}
