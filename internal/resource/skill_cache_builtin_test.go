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
