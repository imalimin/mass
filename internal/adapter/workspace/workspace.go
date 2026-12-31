// Package workspace manages temporary session directories and bounded archives.
// It is an application boundary, not an OS sandbox against the host's owner.
package workspace

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/imalimin/mass/internal/diagnostic"
	"github.com/imalimin/mass/internal/domain/storage"
	"github.com/imalimin/mass/internal/resource"
)

type gate struct {
	mu      sync.Mutex
	readers int
	writer  bool
	waiters int
	changed chan struct{}
	refs    int
}

func newGate() *gate {
	return &gate{changed: make(chan struct{})}
}

func (g *gate) broadcastLocked() {
	close(g.changed)
	g.changed = make(chan struct{})
}

func (g *gate) acquireRead(ctx context.Context) error {
	for {
		g.mu.Lock()
		if !g.writer && g.waiters == 0 {
			g.readers++
			g.mu.Unlock()
			return nil
		}
		ch := g.changed
		g.mu.Unlock()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ch:
		}
	}
}

func (g *gate) releaseRead() {
	g.mu.Lock()
	g.readers--
	if g.readers == 0 {
		g.broadcastLocked()
	}
	g.mu.Unlock()
}

func (g *gate) acquireWrite(ctx context.Context) error {
	g.mu.Lock()
	g.waiters++
	for g.writer || g.readers > 0 {
		ch := g.changed
		g.mu.Unlock()
		select {
		case <-ctx.Done():
			g.mu.Lock()
			g.waiters--
			if !g.writer && g.waiters == 0 {
				g.broadcastLocked()
			}
			g.mu.Unlock()
			return ctx.Err()
		case <-ch:
		}
		g.mu.Lock()
	}
	g.waiters--
	g.writer = true
	g.mu.Unlock()
	return nil
}

func (g *gate) releaseWrite() {
	g.mu.Lock()
	g.writer = false
	g.broadcastLocked()
	g.mu.Unlock()
}

type Manager struct {
	root   *os.Root
	limits storage.Limits
	mu     sync.Mutex
	gates  map[string]*gate
}
type directory struct {
	manager *Manager
	name    string
	root    *os.Root
}
type archiveFile struct{ *os.File }

func (f *archiveFile) Close() error {
	name := f.Name()
	err := f.File.Close()
	return errors.Join(err, os.Remove(name))
}
func New(base string, limits storage.Limits) (*Manager, error) {
	if !filepath.IsAbs(base) || limits.MaxArchiveFileBytes < 1 || limits.MaxTotalBytes < limits.MaxArchiveFileBytes {
		return nil, storage.ErrInvalid
	}
	if err := os.MkdirAll(base, 0700); err != nil {
		return nil, err
	}
	info, err := os.Lstat(base)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return nil, storage.ErrWorkspace
	}
	root, err := os.OpenRoot(base)
	if err != nil {
		return nil, err
	}
	return &Manager{root: root, limits: limits, gates: map[string]*gate{}}, nil
}
func (m *Manager) LocalPath() string { return m.root.Name() }
func (m *Manager) Close() error      { return m.root.Close() }

type openMode int

const (
	openOrCreate openMode = iota
	openExisting
	openMissing
)

func (m *Manager) With(ctx context.Context, space, session string, fn func(resource.WorkspaceDir) error) error {
	return m.with(ctx, space, session, openOrCreate, false, fn)
}
func (m *Manager) WithRead(ctx context.Context, space, session string, fn func(resource.WorkspaceDir) error) error {
	return m.with(ctx, space, session, openOrCreate, true, fn)
}
func (m *Manager) WithExisting(ctx context.Context, space, session string, fn func(resource.WorkspaceDir) error) error {
	return m.with(ctx, space, session, openExisting, false, fn)
}
func (m *Manager) WithMissing(ctx context.Context, space, session string, fn func(resource.WorkspaceDir) error) error {
	return m.with(ctx, space, session, openMissing, false, fn)
}
func (m *Manager) with(ctx context.Context, space, session string, mode openMode, readOnly bool, fn func(resource.WorkspaceDir) error) (result error) {
	if !storage.ValidShortID(space) || !storage.ValidShortID(session) {
		return storage.ErrInvalid
	}
	name := space + "_" + session
	m.mu.Lock()
	g := m.gates[name]
	if g == nil {
		g = newGate()
		m.gates[name] = g
	}
	g.refs++
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		g.refs--
		if g.refs == 0 {
			delete(m.gates, name)
		}
		m.mu.Unlock()
	}()
	if readOnly {
		if err := g.acquireRead(ctx); err != nil {
			return err
		}
		defer g.releaseRead()
	} else {
		if err := g.acquireWrite(ctx); err != nil {
			return err
		}
		defer g.releaseWrite()
	}
	if mode != openExisting {
		err := m.root.Mkdir(name, 0700)
		if errors.Is(err, fs.ErrExist) {
			if mode == openMissing {
				return nil
			}
		} else if err != nil {
			return err
		}
		if mode == openMissing {
			defer func() {
				if result != nil {
					result = errors.Join(result, m.root.RemoveAll(name))
				}
			}()
		}
	}
	info, err := m.root.Lstat(name)
	if err != nil {
		if mode != openExisting {
			return storage.ErrWorkspace
		}
		return err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return storage.ErrWorkspace
	}
	root, err := m.root.OpenRoot(name)
	if err != nil {
		return err
	}
	dir := &directory{m, name, root}
	defer func() {
		if dir.root != nil {
			dir.root.Close()
		}
	}()
	return fn(dir)
}
func (d *directory) Root() *os.Root { return d.root }
func validPath(p string) bool {
	return p != "" && len(p) <= 1024 && utf8.ValidString(p) && fs.ValidPath(p) && p != "." && path.Clean(p) == p && !strings.ContainsAny(p, "\\:\x00") && !strings.HasPrefix(p, "/")
}
func (d *directory) Pack(ctx context.Context, missingLocalFiles []string) (io.ReadCloser, storage.Manifest, error) {
	manifest := storage.Manifest{FormatVersion: 1, Entries: []storage.Entry{}}
	file, err := os.CreateTemp("", "mass-archive-*")
	if err != nil {
		return nil, manifest, err
	}
	out := &archiveFile{file}
	ok := false
	defer func() {
		if !ok {
			out.Close()
		}
	}()
	gz := gzip.NewWriter(file)
	tw := tar.NewWriter(gz)
	var total int64
	directories := map[string]bool{}
	err = fs.WalkDir(d.root.FS(), ".", func(name string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if name == "." {
			return nil
		}
		folded := strings.ToLower(name)
		if _, exists := directories[folded]; exists || !validPath(name) {
			return storage.ErrWorkspace
		}
		info, err := d.root.Lstat(name)
		if err != nil {
			return err
		}
		directories[folded] = info.IsDir()
		if d.manager.limits.IsHostLocal(info) {
			manifest.LocalFiles = append(manifest.LocalFiles, name)
			if entry.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if !info.IsDir() && !info.Mode().IsRegular() {
			return storage.ErrWorkspace
		}
		record := storage.Entry{Path: name, Type: "directory"}
		header := &tar.Header{Name: name, Mode: 0700, Typeflag: tar.TypeDir, Format: tar.FormatPAX}
		if info.Mode().IsRegular() {
			if info.Size() > d.manager.limits.MaxTotalBytes-total {
				return diagnostic.Failure(ctx, "workspace.operation_failed", storage.ErrWorkspace, "stage=pack limit=workspace_bytes accumulated_bytes=%d entry_bytes=%d max_bytes=%d", total, info.Size(), d.manager.limits.MaxTotalBytes)
			}
			record.Type = "file"
			record.Size = info.Size()
			header.Typeflag = tar.TypeReg
			header.Mode = 0600
			header.Size = info.Size()
		}
		if err = tw.WriteHeader(header); err != nil {
			return err
		}
		if record.Type == "file" {
			f, err := d.root.Open(name)
			if err != nil {
				return err
			}
			defer f.Close()
			opened, err := f.Stat()
			if err != nil || !os.SameFile(info, opened) {
				return storage.ErrWorkspace
			}
			hash := sha256.New()
			n, err := io.Copy(io.MultiWriter(tw, hash), io.LimitReader(storage.ContextReader{Context: ctx, Reader: f}, info.Size()+1))
			if err != nil || n != info.Size() {
				return storage.ErrWorkspace
			}
			after, err := d.root.Lstat(name)
			if err != nil || !after.Mode().IsRegular() || !os.SameFile(info, after) || after.Size() != info.Size() || after.ModTime() != info.ModTime() {
				return storage.ErrWorkspace
			}
			record.SHA256 = hex.EncodeToString(hash.Sum(nil))
			total += n
		}
		manifest.Entries = append(manifest.Entries, record)
		return nil
	})
	if err == nil {
		err = tw.Close()
	}
	if err == nil {
		err = gz.Close()
	}
	if err != nil {
		return nil, manifest, err
	}
	for _, name := range missingLocalFiles {
		folded := strings.ToLower(name)
		if _, present := directories[folded]; !present && !hasFileParent(folded, directories) {
			manifest.LocalFiles = append(manifest.LocalFiles, name)
		}
	}
	sort.Strings(manifest.LocalFiles)
	if _, err = file.Seek(0, 0); err != nil {
		return nil, manifest, err
	}
	ok = true
	return out, manifest, nil
}

func hasFileParent(name string, directories map[string]bool) bool {
	for parent := path.Dir(name); parent != "."; parent = path.Dir(parent) {
		if directory, present := directories[parent]; present && !directory {
			return true
		}
	}
	return false
}

func (d *directory) Restore(ctx context.Context, source io.Reader, manifest storage.Manifest) error {
	return d.restore(ctx, source, manifest, "")
}

// RestoreSubdir validates the full snapshot archive against manifest, but only
// materializes entries under prefix (the prefix directory itself and its
// descendants) into the workspace without writing any other entries to disk.
func (d *directory) RestoreSubdir(ctx context.Context, source io.Reader, manifest storage.Manifest, prefix string) error {
	prefix = strings.Trim(strings.TrimSpace(prefix), "/")
	if !validPath(prefix) {
		return storage.ErrWorkspace
	}
	return d.restore(ctx, source, manifest, prefix)
}

func (d *directory) restore(ctx context.Context, source io.Reader, manifest storage.Manifest, prefix string) error {
	if manifest.FormatVersion != 1 {
		return storage.ErrWorkspace
	}
	inPrefix := func(name string) bool {
		return prefix == "" || name == prefix || strings.HasPrefix(name, prefix+"/")
	}
	expected := map[string]storage.Entry{}
	folded := map[string]storage.Entry{}
	directories := map[string]bool{}
	var total int64
	for _, entry := range manifest.Entries {
		lower := strings.ToLower(entry.Path)
		if _, exists := folded[lower]; !validPath(entry.Path) || exists || entry.Size < 0 || entry.Size > d.manager.limits.MaxTotalBytes-total {
			return storage.ErrWorkspace
		}
		if entry.Type != "file" && entry.Type != "directory" {
			return storage.ErrWorkspace
		}
		if entry.Type == "directory" && (entry.Size != 0 || entry.SHA256 != "") {
			return storage.ErrWorkspace
		}
		if entry.Type == "file" {
			hash, err := hex.DecodeString(entry.SHA256)
			if err != nil || len(hash) != 32 || hex.EncodeToString(hash) != entry.SHA256 {
				return storage.ErrWorkspace
			}
		}
		total += entry.Size
		folded[lower] = entry
		directories[lower] = entry.Type == "directory"
		expected[entry.Path] = entry
	}
	// Require explicit parent entries: no hidden extra directories in the copy.
	for name := range expected {
		parent := path.Dir(name)
		if parent != "." {
			e, ok := expected[parent]
			if !ok || e.Type != "directory" {
				return storage.ErrWorkspace
			}
		}
	}
	localFiles := map[string]bool{}
	if prefix == "" {
		for _, name := range manifest.LocalFiles {
			lower := strings.ToLower(name)
			if _, exists := directories[lower]; !validPath(name) || exists {
				return storage.ErrWorkspace
			}
			directories[lower] = false
			localFiles[name] = true
		}
		for name := range localFiles {
			if hasFileParent(strings.ToLower(name), directories) {
				return storage.ErrWorkspace
			}
		}
	}
	kept, err := d.retained(ctx, localFiles)
	if err != nil {
		return err
	}
	for name, directory := range kept {
		if !inPrefix(name) {
			continue
		}
		if entry, exists := folded[strings.ToLower(name)]; exists &&
			(entry.Path != name || !directory || entry.Type != "directory") {
			return storage.ErrConflict
		}
	}
	if source == nil {
		if len(expected) != 0 {
			return storage.ErrWorkspace
		}
		return d.prune(ctx, kept)
	}
	staging := "restore_" + uuid.NewString()
	if err = d.manager.root.Mkdir(staging, 0700); err != nil {
		return err
	}
	defer d.manager.root.RemoveAll(staging)
	target, err := d.manager.root.OpenRoot(staging)
	if err != nil {
		return err
	}
	defer target.Close()
	gz, err := gzip.NewReader(storage.ContextReader{Context: ctx, Reader: source})
	if err != nil {
		return storage.ErrWorkspace
	}
	defer gz.Close()
	// Limit decompression including archive padding and extended headers.
	maxExpanded := total + int64(len(expected))*4096 + 10240
	expanded := &io.LimitedReader{R: storage.ContextReader{Context: ctx, Reader: gz}, N: maxExpanded + 1}
	tr := tar.NewReader(expanded)
	seen := map[string]bool{}
	for {
		header, e := tr.Next()
		if e == io.EOF {
			break
		}
		if e != nil {
			return storage.ErrWorkspace
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		name := header.Name
		entry, ok := expected[name]
		if !ok || !validPath(name) || seen[name] || header.Linkname != "" || header.Size != entry.Size {
			return storage.ErrWorkspace
		}
		if header.Typeflag == tar.TypeDir && entry.Type == "directory" {
			if inPrefix(name) {
				if e = target.Mkdir(name, 0700); e != nil {
					return storage.ErrWorkspace
				}
			}
		} else if header.Typeflag == tar.TypeReg && entry.Type == "file" {
			if inPrefix(name) {
				f, e := target.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
				if e != nil {
					return storage.ErrWorkspace
				}
				hash := sha256.New()
				n, e := io.Copy(io.MultiWriter(f, hash), storage.ContextReader{Context: ctx, Reader: tr})
				closeErr := f.Close()
				if e != nil || closeErr != nil || n != entry.Size || hex.EncodeToString(hash.Sum(nil)) != entry.SHA256 {
					return storage.ErrIntegrity
				}
			}
		} else {
			return storage.ErrWorkspace
		}
		seen[name] = true
	}
	// Drain gzip to validate its checksum/trailer; reject non-padding extra data.
	buffer := make([]byte, 32<<10)
	for {
		n, e := expanded.Read(buffer)
		for _, b := range buffer[:n] {
			if b != 0 {
				return storage.ErrWorkspace
			}
		}
		if e == io.EOF {
			break
		}
		if e != nil {
			return storage.ErrWorkspace
		}
	}
	if expanded.N <= 0 {
		return storage.ErrWorkspace
	}
	if len(seen) != len(expected) {
		return storage.ErrIntegrity
	}
	if err = d.prune(ctx, kept); err != nil {
		return err
	}
	// Walk directories before their children so retained parent directories can
	// receive restored siblings without moving their local files.
	return fs.WalkDir(target.FS(), ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if name == "." || kept[name] {
			return nil
		}
		if entry.IsDir() {
			return d.root.Mkdir(name, 0700)
		}
		return d.manager.root.Rename(path.Join(staging, name), path.Join(d.name, name))
	})
}

// Clear discards the snapshot-managed portion of a workspace under its lease.
func (d *directory) Clear(ctx context.Context, localFiles []string) error {
	paths := make(map[string]bool, len(localFiles))
	for _, name := range localFiles {
		paths[name] = true
	}
	kept, err := d.retained(ctx, paths)
	if err != nil {
		return err
	}
	return d.prune(ctx, kept)
}

func (d *directory) retained(ctx context.Context, localFiles map[string]bool) (map[string]bool, error) {
	kept := map[string]bool{}
	err := fs.WalkDir(d.root.FS(), ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if !entry.Type().IsRegular() && entry.Type()&fs.ModeSymlink == 0 {
			return nil
		}
		info, err := d.root.Lstat(name)
		if err != nil {
			return err
		}
		if d.manager.limits.IsHostLocal(info) || info.Mode().IsRegular() && localFiles[name] {
			kept[name] = false
			for parent := path.Dir(name); parent != "." && !kept[parent]; parent = path.Dir(parent) {
				kept[parent] = true
			}
		}
		return nil
	})
	return kept, err
}

func (d *directory) prune(ctx context.Context, kept map[string]bool) error {
	return fs.WalkDir(d.root.FS(), ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if _, keep := kept[name]; name == "." || keep {
			return nil
		}
		if err := d.root.RemoveAll(name); err != nil {
			return err
		}
		if entry.IsDir() {
			return fs.SkipDir
		}
		return nil
	})
}

func (m *Manager) Exists(space, session string) bool {
	if !storage.ValidShortID(space) || !storage.ValidShortID(session) {
		return false
	}
	info, err := m.root.Lstat(space + "_" + session)
	return err == nil && info.IsDir() && info.Mode()&os.ModeSymlink == 0
}

func (m *Manager) Remove(space, session string) error {
	if !storage.ValidShortID(space) || !storage.ValidShortID(session) {
		return storage.ErrInvalid
	}
	name := space + "_" + session
	err := m.root.RemoveAll(name)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}
