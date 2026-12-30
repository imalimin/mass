package resource

import (
	"bytes"
	"container/list"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/domain/storage"
)

const (
	defaultKnowledgeCacheBytes = 16 << 20
	defaultKnowledgeIOTimeout  = 10 * time.Second
	knowledgeMediaType         = "text/markdown; charset=utf-8"
)

var fixedKnowledgeFiles = []string{run.KnowledgeMemoryFile, run.KnowledgeNotesFile}

// KnowledgeLocker provides an optional cross-node advisory lock isolated from
// the session.jsonl session lock to prevent re-entrant deadlocks.
type KnowledgeLocker interface {
	WithKnowledgeLock(ctx context.Context, rootSessionID, name string, fn func(context.Context) error) error
}

type knowledgeChecksumStore interface {
	ObjectChecksum(ctx context.Context, key string) (size int64, crc uint64, available bool, err error)
}

type knowledgeCacheEntry struct {
	key     string
	size    int64
	crc     uint64
	sha256  string
	content string
}

// KnowledgeStore manages the two fixed session-scoped Markdown files
// ($MASS_KNOWLEDGE_DIR/MEMORY.md and $MASS_KNOWLEDGE_DIR/KNOWLEDGE.md) directly
// in TOS with zero extra database tables, dual-layer per-file write locking,
// implicit sha256 CAS, and CRC64-validated in-memory read caching.
type KnowledgeStore struct {
	Prefix          string
	Blobs           storage.BlobStore
	DistributedLock KnowledgeLocker
	CacheMaxBytes   int64
	IOTimeout       time.Duration
	OnMemoryUpdated func(ctx context.Context, space, rootSessionID, sourceSessionID, sourceRunID, sha256, content string)

	locks sync.Map // "rootSessionID/name" -> *sync.Mutex

	cacheMu    sync.Mutex
	cacheOrder *list.List
	cacheItems map[string]*list.Element
	cacheBytes int64
}

// ValidKnowledgeFileName reports whether name is one of the two allowed fixed
// knowledge files (MEMORY.md or KNOWLEDGE.md).
func ValidKnowledgeFileName(name string) bool {
	return name == run.KnowledgeMemoryFile || name == run.KnowledgeNotesFile
}

// KnowledgeRootSessionID returns the canonical owning session ID shared by a
// parent session and all its spawned background_episode children.
func KnowledgeRootSessionID(s run.Snapshot) string {
	if s.SessionKind == run.SessionKindBackgroundEpisode && s.ParentSessionID != "" {
		return s.ParentSessionID
	}
	return s.SessionID
}

// IsKnowledgePath reports whether raw targets the $MASS_KNOWLEDGE_DIR virtual namespace.
func IsKnowledgePath(raw string) bool {
	_, _, explicit, _ := ParseKnowledgePath(raw)
	return explicit
}

// ParseKnowledgePath parses a virtual $MASS_KNOWLEDGE_DIR path.
// It returns:
//   - name: "MEMORY.md" or "KNOWLEDGE.md" when targeting a specific file
//   - isDir: true when targeting the $MASS_KNOWLEDGE_DIR root directory itself
//   - explicit: true when raw starts with $MASS_KNOWLEDGE_DIR or ${MASS_KNOWLEDGE_DIR}
//   - valid: true when the target is either the root directory or one of the two fixed files
func ParseKnowledgePath(raw string) (name string, isDir bool, explicit bool, valid bool) {
	trimmed := strings.TrimSpace(raw)
	var rest string
	switch {
	case trimmed == "$"+run.KnowledgeDirEnv || trimmed == "$"+run.KnowledgeDirEnv+"/":
		return "", true, true, true
	case trimmed == "${"+run.KnowledgeDirEnv+"}" || trimmed == "${"+run.KnowledgeDirEnv+"}/":
		return "", true, true, true
	case strings.HasPrefix(trimmed, "$"+run.KnowledgeDirEnv+"/"):
		rest = strings.TrimPrefix(trimmed, "$"+run.KnowledgeDirEnv+"/")
		explicit = true
	case strings.HasPrefix(trimmed, "${"+run.KnowledgeDirEnv+"}/"):
		rest = strings.TrimPrefix(trimmed, "${"+run.KnowledgeDirEnv+"}/")
		explicit = true
	default:
		return "", false, false, false
	}
	if ValidKnowledgeFileName(rest) {
		return rest, false, true, true
	}
	return "", false, true, false
}

// Key builds the 1:1 semantic TOS object key:
// <prefix>/<space_id>/sessions/<root_session_id>/knowledge/<name>.
func (k *KnowledgeStore) Key(space, rootSessionID, name string) string {
	key := space + "/sessions/" + rootSessionID + "/knowledge/" + name
	prefix := strings.TrimSuffix(strings.TrimSpace(k.Prefix), "/")
	if prefix == "" {
		return key
	}
	return prefix + "/" + key
}

func knowledgeMaxBytes(name string) int64 {
	if name == run.KnowledgeMemoryFile {
		return run.MaxCoreMemoryBytes
	}
	return run.MaxKnowledgeFileBytes
}

func (k *KnowledgeStore) ioTimeout() time.Duration {
	if k != nil && k.IOTimeout > 0 {
		return k.IOTimeout
	}
	return defaultKnowledgeIOTimeout
}

func (k *KnowledgeStore) cacheLimit() int64 {
	if k != nil && k.CacheMaxBytes > 0 {
		return k.CacheMaxBytes
	}
	return defaultKnowledgeCacheBytes
}

func (k *KnowledgeStore) localLock(rootSessionID, name string) *sync.Mutex {
	key := rootSessionID + "/" + name
	v, ok := k.locks.Load(key)
	if ok {
		return v.(*sync.Mutex)
	}
	mu := &sync.Mutex{}
	actual, _ := k.locks.LoadOrStore(key, mu)
	return actual.(*sync.Mutex)
}

func (k *KnowledgeStore) withFileLock(ctx context.Context, rootSessionID, name string, fn func(context.Context) error) error {
	mu := k.localLock(rootSessionID, name)
	mu.Lock()
	defer mu.Unlock()
	if k.DistributedLock != nil {
		return k.DistributedLock.WithKnowledgeLock(ctx, rootSessionID, name, fn)
	}
	return fn(ctx)
}

func (k *KnowledgeStore) cacheGet(key string, size int64, crc uint64) (knowledgeCacheEntry, bool) {
	k.cacheMu.Lock()
	defer k.cacheMu.Unlock()
	if k.cacheItems == nil {
		return knowledgeCacheEntry{}, false
	}
	el, ok := k.cacheItems[key]
	if !ok {
		return knowledgeCacheEntry{}, false
	}
	ent := el.Value.(knowledgeCacheEntry)
	if ent.size != size || ent.crc != crc {
		return knowledgeCacheEntry{}, false
	}
	k.cacheOrder.MoveToFront(el)
	return ent, true
}

func (k *KnowledgeStore) cachePut(ent knowledgeCacheEntry) {
	limit := k.cacheLimit()
	if ent.size <= 0 || ent.size > limit {
		return
	}
	k.cacheMu.Lock()
	defer k.cacheMu.Unlock()
	if k.cacheItems == nil {
		k.cacheItems = map[string]*list.Element{}
		k.cacheOrder = list.New()
	}
	if old, ok := k.cacheItems[ent.key]; ok {
		prev := old.Value.(knowledgeCacheEntry)
		k.cacheBytes -= prev.size
		old.Value = ent
		k.cacheBytes += ent.size
		k.cacheOrder.MoveToFront(old)
	} else {
		el := k.cacheOrder.PushFront(ent)
		k.cacheItems[ent.key] = el
		k.cacheBytes += ent.size
	}
	for k.cacheBytes > limit && k.cacheOrder.Len() > 0 {
		back := k.cacheOrder.Back()
		ev := back.Value.(knowledgeCacheEntry)
		k.cacheOrder.Remove(back)
		delete(k.cacheItems, ev.key)
		k.cacheBytes -= ev.size
	}
}

func (k *KnowledgeStore) cacheDelete(key string) {
	k.cacheMu.Lock()
	defer k.cacheMu.Unlock()
	if k.cacheItems == nil {
		return
	}
	if el, ok := k.cacheItems[key]; ok {
		ev := el.Value.(knowledgeCacheEntry)
		k.cacheOrder.Remove(el)
		delete(k.cacheItems, key)
		k.cacheBytes -= ev.size
	}
}

// ForgetSession evicts cached knowledge files and local lock entries for a
// deleted session.
func (k *KnowledgeStore) ForgetSession(space, rootSessionID string) {
	if k == nil || space == "" || rootSessionID == "" {
		return
	}
	for _, name := range fixedKnowledgeFiles {
		k.cacheDelete(k.Key(space, rootSessionID, name))
		k.locks.Delete(rootSessionID + "/" + name)
	}
}

// Read returns the authoritative content of a fixed knowledge file.
// When the underlying BlobStore supports ObjectChecksum (HEAD size + CRC64),
// reads validate the small process-local LRU cache first to avoid re-downloading
// unchanged files while remaining strongly consistent across instances.
func (k *KnowledgeStore) Read(ctx context.Context, space, rootSessionID, name string) (run.KnowledgeFileView, error) {
	if k == nil || k.Blobs == nil {
		return run.KnowledgeFileView{}, run.ErrUnavailable
	}
	if !storage.ValidShortID(space) || !storage.ValidShortID(rootSessionID) || !ValidKnowledgeFileName(name) {
		return run.KnowledgeFileView{}, storage.ErrInvalid
	}
	key := k.Key(space, rootSessionID, name)
	ioCtx, cancel := context.WithTimeout(ctx, k.ioTimeout())
	defer cancel()

	var headSize int64
	var headCRC uint64
	var hasChecksum bool
	if cs, ok := k.Blobs.(knowledgeChecksumStore); ok {
		sz, crc, avail, err := cs.ObjectChecksum(ioCtx, key)
		if errors.Is(err, storage.ErrBlobNotFound) {
			k.cacheDelete(key)
			return run.KnowledgeFileView{Name: name, Exists: false}, nil
		}
		if err != nil {
			return run.KnowledgeFileView{}, err
		}
		if sz == 0 {
			k.cacheDelete(key)
			return run.KnowledgeFileView{Name: name, Exists: false}, nil
		}
		if avail {
			headSize, headCRC, hasChecksum = sz, crc, true
			if cached, hit := k.cacheGet(key, sz, crc); hit {
				return run.KnowledgeFileView{
					Name:    name,
					Exists:  true,
					SHA256:  cached.sha256,
					Size:    cached.size,
					Content: cached.content,
				}, nil
			}
		}
	}

	view, err := k.readAuthoritative(ioCtx, key, name)
	if err != nil {
		return run.KnowledgeFileView{}, err
	}
	if view.Exists && hasChecksum && view.Size == headSize {
		k.cachePut(knowledgeCacheEntry{
			key:     key,
			size:    headSize,
			crc:     headCRC,
			sha256:  view.SHA256,
			content: view.Content,
		})
	}
	return view, nil
}

func (k *KnowledgeStore) readAuthoritative(ctx context.Context, key, name string) (run.KnowledgeFileView, error) {
	rc, err := k.Blobs.Open(ctx, key, "")
	if errors.Is(err, storage.ErrBlobNotFound) {
		k.cacheDelete(key)
		return run.KnowledgeFileView{Name: name, Exists: false}, nil
	}
	if err != nil {
		return run.KnowledgeFileView{}, err
	}
	defer rc.Close()

	limit := knowledgeMaxBytes(name)
	raw, err := io.ReadAll(io.LimitReader(storage.ContextReader{Context: ctx, Reader: rc}, limit+1))
	if err != nil {
		return run.KnowledgeFileView{}, err
	}
	if int64(len(raw)) > limit {
		return run.KnowledgeFileView{}, run.ErrOverflow
	}
	if len(raw) == 0 {
		k.cacheDelete(key)
		return run.KnowledgeFileView{Name: name, Exists: false}, nil
	}
	return run.KnowledgeFileView{
		Name:    name,
		Exists:  true,
		SHA256:  hashBytes(raw),
		Size:    int64(len(raw)),
		Content: string(raw),
	}, nil
}

// Write replaces or creates a fixed knowledge file inside the dual-layer
// per-file lock with an implicit read-before-write sha256 guard.
func (k *KnowledgeStore) Write(ctx context.Context, space, rootSessionID, sourceSessionID, sourceRunID, name, content string, hasReadBaseline bool, readSHA string) (run.KnowledgeFileView, error) {
	if k == nil || k.Blobs == nil {
		return run.KnowledgeFileView{}, run.ErrUnavailable
	}
	if !storage.ValidShortID(space) || !storage.ValidShortID(rootSessionID) || !ValidKnowledgeFileName(name) {
		return run.KnowledgeFileView{}, storage.ErrInvalid
	}
	if !utf8.ValidString(content) {
		return run.KnowledgeFileView{}, storage.ErrInvalid
	}
	limit := knowledgeMaxBytes(name)
	if int64(len(content)) > limit {
		return run.KnowledgeFileView{}, run.ToolFailureDetail(
			"knowledge_quota_exceeded",
			"none",
			fmt.Sprintf("$%s/%s exceeds the %d-byte limit (%d bytes).", run.KnowledgeDirEnv, name, limit, len(content)),
		)
	}

	key := k.Key(space, rootSessionID, name)
	var out run.KnowledgeFileView
	err := k.withFileLock(ctx, rootSessionID, name, func(lctx context.Context) error {
		ioCtx, cancel := context.WithTimeout(lctx, k.ioTimeout())
		defer cancel()

		cur, err := k.readAuthoritative(ioCtx, key, name)
		if err != nil {
			return err
		}
		if cur.Exists && (!hasReadBaseline || readSHA != cur.SHA256) {
			return run.ToolFailureDetail(
				"knowledge_conflict",
				"none",
				fmt.Sprintf("$%s/%s was modified or has not been read in this run; call read_file on $%s/%s before write_file.", run.KnowledgeDirEnv, name, run.KnowledgeDirEnv, name),
			)
		}
		if _, err := k.Blobs.Overwrite(ioCtx, key, strings.NewReader(content), int64(len(content)), knowledgeMediaType); err != nil {
			return err
		}
		k.cacheDelete(key)
		if len(content) == 0 {
			out = run.KnowledgeFileView{Name: name, Exists: false}
		} else {
			out = run.KnowledgeFileView{
				Name:    name,
				Exists:  true,
				SHA256:  hashBytes([]byte(content)),
				Size:    int64(len(content)),
				Content: content,
			}
		}
		return nil
	})
	if err != nil {
		return run.KnowledgeFileView{}, err
	}

	// Strictly outside the knowledge lock to guarantee acyclic lock ordering.
	if name == run.KnowledgeMemoryFile && k.OnMemoryUpdated != nil {
		k.OnMemoryUpdated(ctx, space, rootSessionID, sourceSessionID, sourceRunID, out.SHA256, out.Content)
	}
	return out, nil
}

// Edit applies non-overlapping exact old_text -> new_text replacements against
// the authoritative latest TOS content inside the dual-layer per-file lock.
func (k *KnowledgeStore) Edit(ctx context.Context, space, rootSessionID, sourceSessionID, sourceRunID, name string, edits []Edit) (run.KnowledgeFileView, error) {
	if k == nil || k.Blobs == nil {
		return run.KnowledgeFileView{}, run.ErrUnavailable
	}
	if !storage.ValidShortID(space) || !storage.ValidShortID(rootSessionID) || !ValidKnowledgeFileName(name) {
		return run.KnowledgeFileView{}, storage.ErrInvalid
	}
	if len(edits) < 1 || len(edits) > 100 {
		return run.KnowledgeFileView{}, storage.ErrInvalid
	}

	key := k.Key(space, rootSessionID, name)
	limit := knowledgeMaxBytes(name)
	var out run.KnowledgeFileView
	err := k.withFileLock(ctx, rootSessionID, name, func(lctx context.Context) error {
		ioCtx, cancel := context.WithTimeout(lctx, k.ioTimeout())
		defer cancel()

		cur, err := k.readAuthoritative(ioCtx, key, name)
		if err != nil {
			return err
		}
		if !cur.Exists {
			return knowledgeFileNotFoundError(name)
		}
		updated, err := applyEdits(cur.Content, edits, limit, name)
		if err != nil {
			return err
		}
		if _, err := k.Blobs.Overwrite(ioCtx, key, strings.NewReader(updated), int64(len(updated)), knowledgeMediaType); err != nil {
			return err
		}
		k.cacheDelete(key)
		if len(updated) == 0 {
			out = run.KnowledgeFileView{Name: name, Exists: false}
		} else {
			out = run.KnowledgeFileView{
				Name:    name,
				Exists:  true,
				SHA256:  hashBytes([]byte(updated)),
				Size:    int64(len(updated)),
				Content: updated,
			}
		}
		return nil
	})
	if err != nil {
		return run.KnowledgeFileView{}, err
	}

	if name == run.KnowledgeMemoryFile && k.OnMemoryUpdated != nil {
		k.OnMemoryUpdated(ctx, space, rootSessionID, sourceSessionID, sourceRunID, out.SHA256, out.Content)
	}
	return out, nil
}

func applyEdits(source string, inEdits []Edit, limit int64, name string) (string, error) {
	type interval struct {
		start, end  int
		replacement string
	}
	intervals := make([]interval, 0, len(inEdits))
	for _, e := range inEdits {
		if e.Old == "" || !utf8.ValidString(e.Old) || !utf8.ValidString(e.New) {
			return "", storage.ErrConflict
		}
		start := strings.Index(source, e.Old)
		if start < 0 || strings.Index(source[start+1:], e.Old) >= 0 {
			return "", run.ToolFailureDetail(
				"knowledge_conflict",
				"none",
				fmt.Sprintf("Target old_text was not uniquely found in $%s/%s; call read_file to inspect the latest content before retrying edit_file.", run.KnowledgeDirEnv, name),
			)
		}
		intervals = append(intervals, interval{start, start + len(e.Old), e.New})
	}
	sort.Slice(intervals, func(i, j int) bool { return intervals[i].start < intervals[j].start })
	for i := 1; i < len(intervals); i++ {
		if intervals[i].start < intervals[i-1].end {
			return "", storage.ErrConflict
		}
	}
	for i := len(intervals) - 1; i >= 0; i-- {
		iv := intervals[i]
		source = source[:iv.start] + iv.replacement + source[iv.end:]
		if int64(len(source)) > limit {
			return "", run.ToolFailureDetail(
				"knowledge_quota_exceeded",
				"none",
				fmt.Sprintf("$%s/%s would exceed the %d-byte limit after edit (%d bytes).", run.KnowledgeDirEnv, name, limit, len(source)),
			)
		}
	}
	return source, nil
}

// FileService virtual-path handlers for $MASS_KNOWLEDGE_DIR.

func invalidKnowledgePathError() error {
	return run.ToolFailureDetail(
		"invalid_knowledge_path",
		"none",
		fmt.Sprintf("Only $%s/%s and $%s/%s are supported under $%s.", run.KnowledgeDirEnv, run.KnowledgeMemoryFile, run.KnowledgeDirEnv, run.KnowledgeNotesFile, run.KnowledgeDirEnv),
	)
}

func knowledgeFileNotFoundError(name string) error {
	return run.ToolFailureDetail(
		"file_not_found",
		"none",
		fmt.Sprintf("$%s/%s has not been created yet (empty); create it with write_file when needed.", run.KnowledgeDirEnv, name),
	)
}

func (f *FileService) readKnowledgeFile(ctx context.Context, s run.Snapshot, in ReadFileInput, name string) (run.ToolResult, error) {
	if err := f.Check(ctx, s); err != nil {
		return run.ToolResult{}, err
	}
	if f.Knowledge == nil {
		return run.ToolResult{}, run.ErrUnavailable
	}
	rootSessionID := KnowledgeRootSessionID(s)
	view, err := f.Knowledge.Read(ctx, s.SpaceID, rootSessionID, name)
	if err != nil {
		return run.ToolResult{}, err
	}
	if !view.Exists {
		f.knowledgeReadSHA.Store(name, "")
		return run.ToolResult{}, knowledgeFileNotFoundError(name)
	}
	f.knowledgeReadSHA.Store(name, view.SHA256)
	data, err := rangeDataFromReader(ctx, bytes.NewReader([]byte(view.Content)), view.Size, in.Range, f.readPreviewLimit())
	if err != nil {
		return run.ToolResult{}, err
	}
	data["path"] = in.Path
	result := dataResult(data, "none")
	result.Complete = data["complete"].(bool)
	result.Truncated = !result.Complete
	return result, nil
}

func (f *FileService) writeKnowledgeFile(ctx context.Context, s run.Snapshot, in WriteFileInput, name string) (run.ToolResult, error) {
	if err := f.Check(ctx, s); err != nil {
		return run.ToolResult{}, err
	}
	if f.Knowledge == nil {
		return run.ToolResult{}, run.ErrUnavailable
	}
	var readSHA string
	var hasBaseline bool
	if v, ok := f.knowledgeReadSHA.Load(name); ok {
		readSHA, hasBaseline = v.(string), true
	}
	rootSessionID := KnowledgeRootSessionID(s)
	view, err := f.Knowledge.Write(ctx, s.SpaceID, rootSessionID, s.SessionID, s.ID, name, in.Content, hasBaseline, readSHA)
	if err != nil {
		return run.ToolResult{}, err
	}
	f.knowledgeReadSHA.Store(name, view.SHA256)
	raw, _ := json.Marshal(map[string]any{"path": in.Path, "sha256": view.SHA256, "size": view.Size})
	return run.ToolResult{Status: "completed", Data: raw, SideEffect: "committed", Complete: true, SourceRefs: []storage.Ref{}}, nil
}

func (f *FileService) editKnowledgeFile(ctx context.Context, s run.Snapshot, in EditInput, name string) (run.ToolResult, error) {
	if err := f.Check(ctx, s); err != nil {
		return run.ToolResult{}, err
	}
	if f.Knowledge == nil {
		return run.ToolResult{}, run.ErrUnavailable
	}
	rootSessionID := KnowledgeRootSessionID(s)
	view, err := f.Knowledge.Edit(ctx, s.SpaceID, rootSessionID, s.SessionID, s.ID, name, in.Edits)
	if err != nil {
		return run.ToolResult{}, err
	}
	f.knowledgeReadSHA.Store(name, view.SHA256)
	raw, _ := json.Marshal(map[string]any{"path": in.Path, "sha256": view.SHA256, "size": view.Size, "replacements": len(in.Edits)})
	return run.ToolResult{Status: "completed", Data: raw, SideEffect: "committed", Complete: true, SourceRefs: []storage.Ref{}}, nil
}

func (f *FileService) globKnowledge(ctx context.Context, s run.Snapshot, in GlobInput, patternParts []string, name string, isDir bool, limit int) (run.ToolResult, error) {
	if err := f.Check(ctx, s); err != nil {
		return run.ToolResult{}, err
	}
	if f.Knowledge == nil {
		return run.ToolResult{}, run.ErrUnavailable
	}
	if !isDir {
		return run.ToolResult{}, storage.ErrInvalid
	}
	rootSessionID := KnowledgeRootSessionID(s)
	matches := []string{}
	for _, candidate := range fixedKnowledgeFiles {
		if !matchGlobPath(patternParts, candidate) {
			continue
		}
		view, err := f.Knowledge.Read(ctx, s.SpaceID, rootSessionID, candidate)
		if err != nil {
			return run.ToolResult{}, err
		}
		if view.Exists {
			matches = append(matches, "$"+run.KnowledgeDirEnv+"/"+candidate)
			if len(matches) >= limit {
				break
			}
		}
	}
	payload := map[string]any{
		"path":      in.Path,
		"pattern":   in.Pattern,
		"matches":   matches,
		"count":     len(matches),
		"truncated": false,
	}
	res := dataResult(payload, "none")
	res.Complete = true
	return res, nil
}

func (f *FileService) grepKnowledge(ctx context.Context, s run.Snapshot, in GrepInput, re *regexp.Regexp, includeParts []string, includeBasename bool, name string, isDir bool, limit int) (run.ToolResult, error) {
	if err := f.Check(ctx, s); err != nil {
		return run.ToolResult{}, err
	}
	if f.Knowledge == nil {
		return run.ToolResult{}, run.ErrUnavailable
	}
	rootSessionID := KnowledgeRootSessionID(s)
	targets := fixedKnowledgeFiles
	if !isDir {
		targets = []string{name}
	}
	matches := []GrepMatch{}
	truncated := false
	for _, candidate := range targets {
		if isDir && !matchIncludeFilter(includeParts, includeBasename, candidate) {
			continue
		}
		view, err := f.Knowledge.Read(ctx, s.SpaceID, rootSessionID, candidate)
		if err != nil {
			return run.ToolResult{}, err
		}
		if !view.Exists {
			if !isDir {
				return run.ToolResult{}, knowledgeFileNotFoundError(candidate)
			}
			continue
		}
		lines := strings.Split(view.Content, "\n")
		if len(lines) > 0 && lines[len(lines)-1] == "" {
			lines = lines[:len(lines)-1]
		}
		displayPath := "$" + run.KnowledgeDirEnv + "/" + candidate
		for idx, line := range lines {
			line = strings.TrimSuffix(line, "\r")
			if !re.MatchString(line) {
				continue
			}
			if len(matches) >= limit {
				truncated = true
				break
			}
			m := GrepMatch{
				Path: displayPath,
				Line: idx + 1,
				Text: truncateUTF8Line(line, maxGrepLineBytes),
			}
			if in.ContextLines > 0 {
				start := max(0, idx-in.ContextLines)
				for b := start; b < idx; b++ {
					m.Before = append(m.Before, truncateUTF8Line(strings.TrimSuffix(lines[b], "\r"), maxGrepLineBytes))
				}
				end := min(len(lines)-1, idx+in.ContextLines)
				for a := idx + 1; a <= end; a++ {
					m.After = append(m.After, truncateUTF8Line(strings.TrimSuffix(lines[a], "\r"), maxGrepLineBytes))
				}
			}
			matches = append(matches, m)
		}
		if truncated {
			break
		}
	}
	payload := map[string]any{
		"path":      in.Path,
		"pattern":   in.Pattern,
		"matches":   matches,
		"count":     len(matches),
		"truncated": truncated,
	}
	res := dataResult(payload, "none")
	res.Complete = !truncated
	res.Truncated = truncated
	return res, nil
}

func truncateUTF8Line(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	out := s[:maxBytes]
	for len(out) > 0 && !utf8.ValidString(out) {
		out = out[:len(out)-1]
	}
	return out
}
