package catalog

import (
	"bytes"
	"container/list"
	"sync"
)

const (
	DefaultBundleCacheMaxEntries = 256
	DefaultBundleCacheMaxBytes   = 16 << 20 // 16 MiB
)

type bundleCacheKey struct {
	kind      string
	space     string
	contentID string
	sha256    string
}

type cachedBundle struct {
	agentRaw      []byte
	skillManifest []byte
	skillMarkdown []byte
	skillObjectID string
}

func (v cachedBundle) size() int64 {
	return int64(len(v.agentRaw) + len(v.skillManifest) + len(v.skillMarkdown) + len(v.skillObjectID))
}

type bundleCacheEntry struct {
	key   bundleCacheKey
	value cachedBundle
	size  int64
}

// BundleCache is a process-local, bounded in-memory LRU cache for immutable
// version bundles keyed by (kind, space, contentID, sha256). Mutable catalog
// state (version lists, archive flags, membership) is never cached here.
type BundleCache struct {
	mu         sync.Mutex
	maxEntries int
	maxBytes   int64
	totalBytes int64
	order      *list.List
	items      map[bundleCacheKey]*list.Element
}

func NewBundleCache(maxEntries int, maxBytes int64) *BundleCache {
	return &BundleCache{
		maxEntries: maxEntries,
		maxBytes:   maxBytes,
		order:      list.New(),
		items:      make(map[bundleCacheKey]*list.Element),
	}
}

func (c *BundleCache) get(key bundleCacheKey) (cachedBundle, bool) {
	if c == nil || key.contentID == "" || key.sha256 == "" {
		return cachedBundle{}, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.items == nil {
		return cachedBundle{}, false
	}
	elem, ok := c.items[key]
	if !ok {
		return cachedBundle{}, false
	}
	c.order.MoveToFront(elem)
	return elem.Value.(*bundleCacheEntry).value, true
}

func (c *BundleCache) put(key bundleCacheKey, value cachedBundle) {
	if c == nil || c.maxEntries <= 0 || c.maxBytes <= 0 || key.contentID == "" || key.sha256 == "" {
		return
	}
	size := value.size()
	if size <= 0 || size > c.maxBytes {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.items == nil {
		c.order = list.New()
		c.items = make(map[bundleCacheKey]*list.Element)
	}
	if elem, ok := c.items[key]; ok {
		entry := elem.Value.(*bundleCacheEntry)
		c.totalBytes -= entry.size
		entry.value = value
		entry.size = size
		c.totalBytes += size
		c.order.MoveToFront(elem)
	} else {
		entry := &bundleCacheEntry{key: key, value: value, size: size}
		c.items[key] = c.order.PushFront(entry)
		c.totalBytes += size
	}
	for c.order.Len() > c.maxEntries || c.totalBytes > c.maxBytes {
		oldest := c.order.Back()
		if oldest == nil {
			break
		}
		entry := c.order.Remove(oldest).(*bundleCacheEntry)
		delete(c.items, entry.key)
		c.totalBytes -= entry.size
	}
}

func (c *BundleCache) getAgent(space, contentID, sha string) ([]byte, bool) {
	v, ok := c.get(bundleCacheKey{kind: "agent", space: space, contentID: contentID, sha256: sha})
	if !ok || len(v.agentRaw) == 0 {
		return nil, false
	}
	return v.agentRaw, true
}

func (c *BundleCache) putAgent(space, contentID, sha string, raw []byte) {
	if len(raw) == 0 {
		return
	}
	c.put(bundleCacheKey{kind: "agent", space: space, contentID: contentID, sha256: sha}, cachedBundle{
		agentRaw: bytes.Clone(raw),
	})
}

func (c *BundleCache) getSkill(space, contentID, sha string) (manifest, markdown []byte, objectID string, ok bool) {
	v, hit := c.get(bundleCacheKey{kind: "skill", space: space, contentID: contentID, sha256: sha})
	if !hit || len(v.skillManifest) == 0 {
		return nil, nil, "", false
	}
	return v.skillManifest, v.skillMarkdown, v.skillObjectID, true
}

func (c *BundleCache) putSkill(space, contentID, sha string, manifest, markdown []byte, objectID string) {
	if len(manifest) == 0 {
		return
	}
	c.put(bundleCacheKey{kind: "skill", space: space, contentID: contentID, sha256: sha}, cachedBundle{
		skillManifest: bytes.Clone(manifest),
		skillMarkdown: bytes.Clone(markdown),
		skillObjectID: objectID,
	})
}

func (c *BundleCache) stats() (entries int, totalBytes int64) {
	if c == nil {
		return 0, 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.items), c.totalBytes
}
