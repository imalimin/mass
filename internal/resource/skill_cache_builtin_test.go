package resource

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/imalimin/mass/internal/domain/run"
)

func TestSkillCacheMountsBuiltinSkill(t *testing.T) {
	cacheRoot := t.TempDir()
	digest := strings.Repeat("a", 64)
	cache := &SkillCache{
		Root: cacheRoot,
		BuiltinSkillFiles: func(skillID, sha string) (map[string][]byte, bool) {
			if skillID != "mass-notify" || sha != digest {
				return nil, false
			}
			return map[string][]byte{
				"SKILL.md":          []byte("# Mass Notify\n"),
				"scripts/notify.sh": []byte("#!/bin/sh\necho sent\n"),
			}, true
		},
	}

	snap := run.Snapshot{
		SpaceID:            "space1",
		AgentSourceSpaceID: "other_space", // must still unpack builtin skill without SharedSkillPackage
		Definition: run.Definition{
			Skills: []run.Skill{{
				ID:     "mass-notify",
				Name:   "mass-notify",
				SHA256: digest,
			}},
		},
	}

	mounts, err := cache.Mounts(context.Background(), nil, snap)
	if err != nil {
		t.Fatalf("Mounts: %v", err)
	}
	dir := mounts["mass-notify"]
	if dir == "" {
		t.Fatalf("expected mass-notify mount, got %+v", mounts)
	}
	resolvedRoot, _ := resolveDir(cacheRoot)
	rel, err := filepath.Rel(resolvedRoot, dir)
	if err != nil || strings.HasPrefix(rel, "..") || filepath.Dir(rel) != "." {
		t.Fatalf("expected mount directly inside skill cache root, got rel=%q err=%v", rel, err)
	}
	doc, err := os.ReadFile(filepath.Join(dir, "SKILL.md"))
	if err != nil || string(doc) != "# Mass Notify\n" {
		t.Fatalf("SKILL.md = %q err=%v", string(doc), err)
	}
	info, err := os.Stat(filepath.Join(dir, "scripts", "notify.sh"))
	if err != nil {
		t.Fatalf("stat notify.sh: %v", err)
	}
	if info.Mode().Perm()&0o100 == 0 {
		t.Fatalf("expected scripts/notify.sh to be executable, got mode %v", info.Mode())
	}
}

func TestSkillCacheMountsLatestBuiltinSkillOnUpgrade(t *testing.T) {
	cacheRoot := t.TempDir()
	oldDigest := strings.Repeat("a", 64)
	newDigest := strings.Repeat("b", 64)

	// Pre-populate old cached directory to ensure upgraded runs switch to builtin-<newDigest>.
	oldDir := filepath.Join(cacheRoot, "builtin-"+oldDigest)
	if err := os.MkdirAll(oldDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(oldDir, "SKILL.md"), []byte("# Old 1.0.0\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	cache := &SkillCache{
		Root: cacheRoot,
		LatestBuiltinSkillFiles: func(skillID string) (string, map[string][]byte, bool) {
			if skillID != "mass-notify" {
				return "", nil, false
			}
			return newDigest, map[string][]byte{
				"SKILL.md":          []byte("# New 1.0.1\n"),
				"scripts/notify.sh": []byte("#!/bin/sh\necho v2\n"),
			}, true
		},
	}

	snap := run.Snapshot{
		SpaceID: "space1",
		Definition: run.Definition{
			Skills: []run.Skill{{
				ID:      "mass-notify",
				Name:    "mass-notify",
				Version: "1.0.0",
				SHA256:  oldDigest,
			}},
		},
	}

	mounts, err := cache.Mounts(context.Background(), nil, snap)
	if err != nil {
		t.Fatalf("Mounts: %v", err)
	}
	dir := mounts["mass-notify"]
	if !strings.HasSuffix(dir, "builtin-"+newDigest) {
		t.Fatalf("expected cache dir builtin-%s, got %q", newDigest, dir)
	}
	doc, err := os.ReadFile(filepath.Join(dir, "SKILL.md"))
	if err != nil || string(doc) != "# New 1.0.1\n" {
		t.Fatalf("SKILL.md = %q err=%v", string(doc), err)
	}
}

func TestSkillCacheSkipsUnavailableBuiltinAndMountOneIsolates(t *testing.T) {
	cacheRoot := t.TempDir()
	spaceDigest := strings.Repeat("c", 64)
	missingDigest := strings.Repeat("d", 64)

	// Pre-populate a cached space skill so MountOne/Mounts can resolve it without TOS.
	spaceDir := filepath.Join(cacheRoot, spaceDigest)
	if err := os.MkdirAll(spaceDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(spaceDir, "SKILL.md"), []byte("# Space Skill\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	cache := &SkillCache{
		Root: cacheRoot,
		LatestBuiltinSkillFiles: func(string) (string, map[string][]byte, bool) {
			return "", nil, false
		},
	}
	snap := run.Snapshot{
		SpaceID: "space1",
		Definition: run.Definition{
			Skills: []run.Skill{
				{ID: "space-skill", Name: "afinn-fosun", ObjectID: "obj-1", SHA256: spaceDigest},
				{ID: "mass-notify", Name: "mass-notify", SHA256: missingDigest},
			},
		},
	}

	mounts, err := cache.Mounts(context.Background(), nil, snap)
	if err != nil {
		t.Fatalf("Mounts should skip unavailable builtin skill, got err=%v", err)
	}
	if mounts["afinn-fosun"] == "" {
		t.Fatalf("expected afinn-fosun mount, got %+v", mounts)
	}
	if _, exists := mounts["mass-notify"]; exists {
		t.Fatalf("expected unavailable mass-notify to be skipped, got %+v", mounts)
	}

	dir, ok, err := cache.MountOne(context.Background(), nil, snap, "afinn-fosun")
	if err != nil || !ok || dir == "" {
		t.Fatalf("MountOne(afinn-fosun) = (%q, %v, %v)", dir, ok, err)
	}
	_, ok, err = cache.MountOne(context.Background(), nil, snap, "mass-notify")
	if !ok || err == nil {
		t.Fatalf("expected MountOne(mass-notify) error, got ok=%v err=%v", ok, err)
	}
}
