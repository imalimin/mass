package catalog

import (
	"bytes"
	"encoding/json"
	"testing"
	"time"
)

func TestBundleCacheLRUEvictionByEntriesAndBytes(t *testing.T) {
	if DefaultBundleCacheMaxBytes != 16<<20 {
		t.Fatalf("expected DefaultBundleCacheMaxBytes=16MiB, got %d", DefaultBundleCacheMaxBytes)
	}

	t.Run("evicts_least_recently_used_by_entry_limit", func(t *testing.T) {
		c := NewBundleCache(2, 1<<20)
		c.putAgent("space", "c1", "sha1", []byte(`{"id":"1"}`))
		c.putAgent("space", "c2", "sha2", []byte(`{"id":"2"}`))
		// Touch c1 so c2 becomes LRU.
		if _, ok := c.getAgent("space", "c1", "sha1"); !ok {
			t.Fatal("expected c1 cache hit")
		}
		c.putAgent("space", "c3", "sha3", []byte(`{"id":"3"}`))

		if _, ok := c.getAgent("space", "c2", "sha2"); ok {
			t.Fatal("expected c2 to be evicted")
		}
		if _, ok := c.getAgent("space", "c1", "sha1"); !ok {
			t.Fatal("expected c1 to remain cached")
		}
		if _, ok := c.getAgent("space", "c3", "sha3"); !ok {
			t.Fatal("expected c3 to remain cached")
		}
	})

	t.Run("evicts_by_byte_limit_and_skips_oversized", func(t *testing.T) {
		c := NewBundleCache(16, 20)
		c.putAgent("space", "c1", "sha1", bytes.Repeat([]byte("a"), 10))
		c.putAgent("space", "c2", "sha2", bytes.Repeat([]byte("b"), 10))
		if entries, total := c.stats(); entries != 2 || total != 20 {
			t.Fatalf("unexpected stats: entries=%d total=%d", entries, total)
		}
		// Oversized entry (> maxBytes) must be ignored without evicting existing entries.
		c.putAgent("space", "big", "sha-big", bytes.Repeat([]byte("z"), 21))
		if _, ok := c.getAgent("space", "big", "sha-big"); ok {
			t.Fatal("oversized entry must not be cached")
		}
		if entries, total := c.stats(); entries != 2 || total != 20 {
			t.Fatalf("oversized put altered cache: entries=%d total=%d", entries, total)
		}
		// Adding 12-byte entry must evict oldest entries until total <= 20.
		c.putAgent("space", "c3", "sha3", bytes.Repeat([]byte("c"), 12))
		if entries, total := c.stats(); entries != 1 || total != 12 {
			t.Fatalf("unexpected stats after byte eviction: entries=%d total=%d", entries, total)
		}
		if _, ok := c.getAgent("space", "c3", "sha3"); !ok {
			t.Fatal("expected c3 hit")
		}
	})

	t.Run("immutable_cloned_bytes_and_skill_entries", func(t *testing.T) {
		c := NewBundleCache(8, 1024)
		src := []byte(`{"format_version":1}`)
		c.putAgent("space", "c1", "sha1", src)
		src[0] = 'X'
		got, ok := c.getAgent("space", "c1", "sha1")
		if !ok || got[0] != '{' {
			t.Fatalf("cache was mutated by caller buffer: %q", got)
		}

		c.putSkill("space", "sk1", "sksha", []byte(`{"format_version":1,"kind":"skill"}`), []byte("# Skill"), "obj-1")
		manifest, md, objID, ok := c.getSkill("space", "sk1", "sksha")
		if !ok || string(md) != "# Skill" || objID != "obj-1" || len(manifest) == 0 {
			t.Fatalf("unexpected skill cache read: ok=%v md=%q objID=%q", ok, md, objID)
		}
	})
}

func TestVersionBundleJSONOmitZero(t *testing.T) {
	metaOnly := Version{
		ID:           "00000000-0000-4000-8000-000000000001",
		DefinitionID: "agent1",
		Label:        "v1",
		ContentID:    "00000000-0000-4000-8000-000000000002",
		SHA256:       "abc",
		CreatedAt:    time.Date(2026, time.December, 20, 0, 0, 0, 0, time.UTC),
	}
	raw, err := json.Marshal(metaOnly)
	if err != nil {
		t.Fatal(err)
	}
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil {
		t.Fatal(err)
	}
	if _, exists := obj["bundle"]; exists {
		t.Fatalf("expected bundle key to be omitted when zero, got %s", raw)
	}

	hydrated := metaOnly
	hydrated.Bundle = Bundle{FormatVersion: 1, DefinitionID: "agent1", Kind: "agent", Name: "demo", Revision: 1, Bindings: []Binding{}}
	raw, err = json.Marshal(hydrated)
	if err != nil {
		t.Fatal(err)
	}
	obj = nil
	if err := json.Unmarshal(raw, &obj); err != nil {
		t.Fatal(err)
	}
	if _, exists := obj["bundle"]; !exists {
		t.Fatalf("expected bundle key when populated, got %s", raw)
	}
}
