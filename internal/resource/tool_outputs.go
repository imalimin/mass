package resource

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/domain/storage"
)

const toolOutputUploadTimeout = 15 * time.Second

type pendingToolUpload struct {
	localPath string
	remoteKey string
	mediaType string
}

type downloadCall struct {
	done chan struct{}
	path string
	err  error
}

// ToolOutputStore manages spilled tool outputs persisted in TOS under
// <prefix>/<space>/sessions/<session>/tool-outputs/<file>, mirrored locally
// under <Root>/<prefix>/<space>/sessions/<session>/tool-outputs/<file> as a
// write-through / read-through cache.
type ToolOutputStore struct {
	Root          string
	Prefix        string
	Blobs         storage.BlobStore
	MaxSpillBytes int64
	CacheTTL      time.Duration
	Logger        *slog.Logger

	mu       sync.Mutex
	pending  map[string]pendingToolUpload
	inflight map[string]*downloadCall
}

// ToolOutputKey builds the TOS object key for a relative tool output path
// (e.g. relPath = "tool-outputs/<name>").
func ToolOutputKey(prefix, space, session, relPath string) string {
	key := path.Join(space, "sessions", session, relPath)
	if prefix == "" {
		return key
	}
	return path.Join(strings.TrimSuffix(prefix, "/"), key)
}

func (s *ToolOutputStore) maxSpillBytes() int64 {
	if s != nil && s.MaxSpillBytes > 0 {
		return s.MaxSpillBytes
	}
	return run.DefaultToolMaxSpillBytes
}

func (s *ToolOutputStore) cacheTTL() time.Duration {
	if s != nil && s.CacheTTL > 0 {
		return s.CacheTTL
	}
	return run.DefaultToolCacheTTL
}

func (s *ToolOutputStore) logger() *slog.Logger {
	if s != nil && s.Logger != nil {
		return s.Logger
	}
	return slog.Default()
}

// Dir returns the local tool-outputs directory for the given session.
func (s *ToolOutputStore) Dir(space, session string) (string, error) {
	if s == nil || s.Root == "" || !storage.ValidShortID(space) || !storage.ValidShortID(session) {
		return "", storage.ErrInvalid
	}
	key := ToolOutputKey(s.Prefix, space, session, run.ToolOutputDirName)
	return filepath.Join(s.Root, filepath.FromSlash(key)), nil
}

// Paths returns the local cache path and TOS object key for relPath.
func (s *ToolOutputStore) Paths(space, session, relPath string) (local, remote string, err error) {
	if s == nil || s.Root == "" || !storage.ValidShortID(space) || !storage.ValidShortID(session) || !run.ValidRelativeToolOutputPath(relPath) {
		return "", "", storage.ErrInvalid
	}
	remote = ToolOutputKey(s.Prefix, space, session, relPath)
	local = filepath.Join(s.Root, filepath.FromSlash(remote))
	return local, remote, nil
}

// SniffToolOutputExtension selects a neutral extension and media type from bytes.
func SniffToolOutputExtension(data []byte) (ext, mediaType string) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) > 0 && (trimmed[0] == '{' || trimmed[0] == '[') && json.Valid(trimmed) {
		return ".json", "application/json"
	}
	if bytes.IndexByte(data, 0) < 0 && utf8.Valid(data) {
		return ".txt", "text/plain; charset=utf-8"
	}
	return ".bin", "application/octet-stream"
}

// SniffToolOutputFileExtension inspects a file on disk without loading large
// files wholly into memory, returning .json, .txt, or .bin.
func SniffToolOutputFileExtension(filePath string) (ext, mediaType string) {
	f, err := os.Open(filePath)
	if err != nil {
		return ".txt", "text/plain; charset=utf-8"
	}
	defer f.Close()

	// First pass: check UTF-8 validity, NUL bytes, and first non-whitespace byte.
	var firstNonSpace byte
	validText := true
	var buf [32 << 10]byte
	var carry []byte
	for {
		n, readErr := f.Read(buf[:])
		if n > 0 {
			chunk := buf[:n]
			if bytes.IndexByte(chunk, 0) >= 0 {
				return ".bin", "application/octet-stream"
			}
			if firstNonSpace == 0 {
				for _, b := range chunk {
					if b != ' ' && b != '\t' && b != '\r' && b != '\n' {
						firstNonSpace = b
						break
					}
				}
			}
			if validText {
				combined := chunk
				if len(carry) > 0 {
					combined = append(carry, chunk...)
					carry = carry[:0]
				}
				// Hold back up to 3 trailing bytes if they might be an incomplete UTF-8 rune.
				tail := 0
				for i := 1; i <= 3 && i <= len(combined); i++ {
					if utf8.RuneStart(combined[len(combined)-i]) {
						r, size := utf8.DecodeRune(combined[len(combined)-i:])
						if r == utf8.RuneError && size == 1 && i < 4 {
							tail = i
						}
						break
					}
				}
				if !utf8.Valid(combined[:len(combined)-tail]) {
					validText = false
				} else if tail > 0 {
					carry = append(carry[:0], combined[len(combined)-tail:]...)
				}
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return ".txt", "text/plain; charset=utf-8"
		}
	}
	if len(carry) > 0 && !utf8.Valid(carry) {
		validText = false
	}
	if !validText {
		return ".bin", "application/octet-stream"
	}
	if firstNonSpace == '{' || firstNonSpace == '[' {
		if _, err := f.Seek(0, io.SeekStart); err == nil {
			if validateJSONStream(f) {
				return ".json", "application/json"
			}
		}
	}
	return ".txt", "text/plain; charset=utf-8"
}

// validateJSONStream validates a single top-level JSON object or array using
// streaming tokenization without materializing an in-memory Go value tree.
func validateJSONStream(r io.Reader) bool {
	dec := json.NewDecoder(bufio.NewReaderSize(r, 32<<10))
	dec.UseNumber()
	depth := 0
	topValues := 0
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			return topValues == 1 && depth == 0
		}
		if err != nil {
			return false
		}
		if depth == 0 {
			topValues++
			if topValues > 1 {
				return false
			}
		}
		if delim, ok := tok.(json.Delim); ok {
			switch delim {
			case '{', '[':
				depth++
			case '}', ']':
				depth--
				if depth < 0 {
					return false
				}
			}
		}
	}
}

func sanitizeOutputToken(raw, fallback string) string {
	var b strings.Builder
	for i := 0; i < len(raw) && b.Len() < 64; i++ {
		c := raw[i]
		isAlphaNum := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
		if isAlphaNum || c == '_' || c == '-' {
			b.WriteByte(c)
		}
	}
	s := strings.TrimLeft(b.String(), "_-")
	if s == "" {
		return fallback
	}
	return s
}

// BuildToolOutputRelPath builds a validated relative path under tool-outputs/.
func BuildToolOutputRelPath(callID, field, ext string) string {
	base := sanitizeOutputToken(callID, "output")
	if field != "" {
		base += "." + sanitizeOutputToken(field, "data")
	}
	if ext == "" || ext[0] != '.' {
		ext = ".txt"
	}
	return run.ToolOutputDirName + "/" + base + ext
}

func countLines(data []byte) int {
	if len(data) == 0 || bytes.IndexByte(data, 0) >= 0 || !utf8.Valid(data) {
		return 0
	}
	n := bytes.Count(data, []byte{'\n'})
	if data[len(data)-1] != '\n' {
		n++
	}
	return n
}

// SaveBytes writes data atomically to the local tool-outputs cache and uploads
// it to TOS (falling back to async retry queue on transient upload errors).
func (s *ToolOutputStore) SaveBytes(ctx context.Context, space, session, callID, field string, data []byte, captureTruncated bool) (run.SpilledOutput, error) {
	maxBytes := s.maxSpillBytes()
	if int64(len(data)) > maxBytes {
		data = data[:maxBytes]
		captureTruncated = true
	}
	ext, mediaType := SniffToolOutputExtension(data)
	relPath := BuildToolOutputRelPath(callID, field, ext)
	local, remote, err := s.Paths(space, session, relPath)
	if err != nil {
		return run.SpilledOutput{}, err
	}
	if err := os.MkdirAll(filepath.Dir(local), 0700); err != nil {
		return run.SpilledOutput{}, err
	}
	tmp, err := os.CreateTemp(filepath.Dir(local), ".spill-*.tmp")
	if err != nil {
		return run.SpilledOutput{}, err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return run.SpilledOutput{}, err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return run.SpilledOutput{}, err
	}
	if err := tmp.Close(); err != nil {
		return run.SpilledOutput{}, err
	}
	if err := os.Rename(tmpName, local); err != nil {
		return run.SpilledOutput{}, err
	}
	cleanup = false

	sum := hashBytes(data)
	lines := countLines(data)
	s.uploadOrQueue(ctx, local, remote, mediaType)

	return run.SpilledOutput{
		Field:            field,
		Path:             relPath,
		Bytes:            int64(len(data)),
		Lines:            lines,
		SHA256:           sum,
		CaptureTruncated: captureTruncated,
	}, nil
}

// CommitTempFile moves a streamed temporary file into the local cache under
// its content-sniffed extension and uploads it to TOS.
func (s *ToolOutputStore) CommitTempFile(ctx context.Context, space, session, callID, field, tempPath string, writtenBytes int64, lines int, sha256Hex string, captureTruncated bool) (run.SpilledOutput, error) {
	ext, mediaType := SniffToolOutputFileExtension(tempPath)
	relPath := BuildToolOutputRelPath(callID, field, ext)
	local, remote, err := s.Paths(space, session, relPath)
	if err != nil {
		_ = os.Remove(tempPath)
		return run.SpilledOutput{}, err
	}
	if err := os.MkdirAll(filepath.Dir(local), 0700); err != nil {
		_ = os.Remove(tempPath)
		return run.SpilledOutput{}, err
	}
	if err := os.Rename(tempPath, local); err != nil {
		// Cross-device fallback if tempPath was created in another mount.
		if copyErr := copyFileAtomic(tempPath, local); copyErr != nil {
			_ = os.Remove(tempPath)
			return run.SpilledOutput{}, copyErr
		}
		_ = os.Remove(tempPath)
	}
	if ext == ".bin" {
		lines = 0
	}
	s.uploadOrQueue(ctx, local, remote, mediaType)

	return run.SpilledOutput{
		Field:            field,
		Path:             relPath,
		Bytes:            writtenBytes,
		Lines:            lines,
		SHA256:           sha256Hex,
		CaptureTruncated: captureTruncated,
	}, nil
}

func copyFileAtomic(srcPath, dstPath string) error {
	src, err := os.Open(srcPath)
	if err != nil {
		return err
	}
	defer src.Close()
	tmp, err := os.CreateTemp(filepath.Dir(dstPath), ".spill-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := io.Copy(tmp, src); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, dstPath); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func (s *ToolOutputStore) uploadOrQueue(ctx context.Context, local, remote, mediaType string) {
	if s.Blobs == nil {
		return
	}
	upCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), toolOutputUploadTimeout)
	defer cancel()
	if err := s.uploadFile(upCtx, local, remote, mediaType); err != nil {
		s.mu.Lock()
		if s.pending == nil {
			s.pending = make(map[string]pendingToolUpload)
		}
		s.pending[remote] = pendingToolUpload{localPath: local, remoteKey: remote, mediaType: mediaType}
		s.mu.Unlock()
		s.logger().Warn("tool output upload pending", "key", remote, "error", err)
	}
}

func (s *ToolOutputStore) uploadFile(ctx context.Context, local, remote, mediaType string) error {
	f, err := os.Open(local)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	_, err = s.Blobs.Overwrite(ctx, remote, f, info.Size(), mediaType)
	return err
}

// RetryUploads retries any spilled tool outputs whose initial TOS upload failed.
func (s *ToolOutputStore) RetryUploads(ctx context.Context) error {
	if s == nil || s.Blobs == nil {
		return nil
	}
	s.mu.Lock()
	if len(s.pending) == 0 {
		s.mu.Unlock()
		return nil
	}
	items := make([]pendingToolUpload, 0, len(s.pending))
	for _, item := range s.pending {
		items = append(items, item)
	}
	s.mu.Unlock()

	var firstErr error
	for _, item := range items {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		err := s.uploadFile(ctx, item.localPath, item.remoteKey, item.mediaType)
		if err == nil || errors.Is(err, os.ErrNotExist) {
			s.mu.Lock()
			delete(s.pending, item.remoteKey)
			s.mu.Unlock()
			continue
		}
		if firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// EnsureLocal guarantees relPath is present in the local cache, checking the
// local file first and downloading from TOS (deduplicated via singleflight)
// only on a local cache miss.
func (s *ToolOutputStore) EnsureLocal(ctx context.Context, space, session, relPath, expectedSHA256 string) (string, error) {
	local, remote, err := s.Paths(space, session, relPath)
	if err != nil {
		return "", err
	}
	// Fast path: local cache hit -> zero TOS calls.
	if info, statErr := os.Lstat(local); statErr == nil {
		if !info.Mode().IsRegular() {
			return "", storage.ErrIntegrity
		}
		return local, nil
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return "", statErr
	}

	if s.Blobs == nil {
		return "", run.ToolFailure("tool_output_not_found", "none")
	}

	// Singleflight deduplication on cache miss.
	s.mu.Lock()
	if s.inflight == nil {
		s.inflight = make(map[string]*downloadCall)
	}
	if call, ok := s.inflight[remote]; ok {
		s.mu.Unlock()
		select {
		case <-call.done:
			return call.path, call.err
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	call := &downloadCall{done: make(chan struct{})}
	s.inflight[remote] = call
	s.mu.Unlock()

	defer func() {
		s.mu.Lock()
		delete(s.inflight, remote)
		s.mu.Unlock()
		close(call.done)
	}()

	// Re-check local cache in case a sibling finished before we registered.
	if info, statErr := os.Lstat(local); statErr == nil && info.Mode().IsRegular() {
		call.path = local
		return local, nil
	}

	r, err := s.Blobs.Open(ctx, remote, "")
	if err != nil {
		if errors.Is(err, storage.ErrBlobNotFound) {
			call.err = run.ToolFailure("tool_output_not_found", "none")
			return "", call.err
		}
		call.err = err
		return "", err
	}
	defer r.Close()

	if err := os.MkdirAll(filepath.Dir(local), 0700); err != nil {
		call.err = err
		return "", err
	}
	tmp, err := os.CreateTemp(filepath.Dir(local), ".download-*.tmp")
	if err != nil {
		call.err = err
		return "", err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	maxBytes := s.maxSpillBytes()
	h := sha256.New()
	written, err := io.Copy(io.MultiWriter(tmp, h), io.LimitReader(storage.ContextReader{Context: ctx, Reader: r}, maxBytes+1))
	if err != nil {
		_ = tmp.Close()
		call.err = err
		return "", err
	}
	if written > maxBytes {
		_ = tmp.Close()
		call.err = run.ErrOverflow
		return "", call.err
	}
	if expectedSHA256 != "" && hex.EncodeToString(h.Sum(nil)) != expectedSHA256 {
		_ = tmp.Close()
		call.err = storage.ErrIntegrity
		return "", call.err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		call.err = err
		return "", err
	}
	if err := tmp.Close(); err != nil {
		call.err = err
		return "", err
	}
	if err := os.Rename(tmpName, local); err != nil {
		call.err = err
		return "", err
	}
	cleanup = false
	call.path = local
	return local, nil
}

// PrepareSessionDir ensures the session's tool-outputs directory exists and
// hydrates any missing referenced spilled outputs from TOS before run_command.
func (s *ToolOutputStore) PrepareSessionDir(ctx context.Context, space, session string, refs []run.SpilledOutput) (string, error) {
	dir, err := s.Dir(space, session)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", err
	}
	for _, ref := range refs {
		if !run.ValidRelativeToolOutputPath(ref.Path) {
			continue
		}
		if _, err := s.EnsureLocal(ctx, space, session, ref.Path, ref.SHA256); err != nil && ctx.Err() == nil {
			s.logger().Warn("tool output cache hydrate skipped", "space_id", space, "session_id", session, "path", ref.Path, "error", err)
		}
	}
	return resolveDir(dir)
}

// SweepCache removes cold local cache files older than CacheTTL that are not
// pending upload to TOS. It never deletes objects from TOS.
func (s *ToolOutputStore) SweepCache(now time.Time) {
	if s == nil || s.Root == "" || s.Blobs == nil {
		return
	}
	ttl := s.cacheTTL()
	cutoff := now.Add(-ttl)

	s.mu.Lock()
	pendingLocal := make(map[string]bool, len(s.pending))
	for _, p := range s.pending {
		pendingLocal[p.localPath] = true
	}
	s.mu.Unlock()

	_ = filepath.WalkDir(s.Root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			return nil
		}
		if filepath.Base(filepath.Dir(p)) != run.ToolOutputDirName {
			return nil
		}
		if pendingLocal[p] {
			return nil
		}
		info, statErr := d.Info()
		if statErr != nil || !info.Mode().IsRegular() {
			return nil
		}
		if strings.HasPrefix(d.Name(), ".") {
			// Stale temp files from crashed runs older than 1h.
			if info.ModTime().Before(now.Add(-time.Hour)) {
				_ = os.Remove(p)
			}
			return nil
		}
		if info.ModTime().Before(cutoff) {
			_ = os.Remove(p)
		}
		return nil
	})
}
