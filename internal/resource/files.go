package resource

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/imalimin/mass/internal/diagnostic"
	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/domain/storage"
	"github.com/imalimin/mass/pkg/harness/core"
)

type FileService struct {
	ReadBudget       func(int64) error
	Workspaces       Workspaces
	Content          *ContentStore
	Skills           *SkillCache
	ToolOutputs      *ToolOutputStore
	Knowledge        *KnowledgeStore
	ReadPreviewBytes int
	InlineBytes      int
	MaxBytes         int64
	Limits           storage.Limits
	Check            func(context.Context, run.Snapshot) error

	knowledgeReadSHA sync.Map // "MEMORY.md" | "KNOWLEDGE.md" -> last read sha256 in this run
}

func (f *FileService) readPreviewLimit() int64 {
	if f != nil && f.ReadPreviewBytes > 0 {
		// Leave headroom for JSON metadata and escaping so the serialized
		// ToolResult stays below context_excerpt_bytes.
		limit := int64(f.ReadPreviewBytes)
		if limit > 2048 {
			limit -= 2048
		}
		if limit > PreviewBytes {
			return PreviewBytes
		}
		return limit
	}
	return PreviewBytes
}

func (f *FileService) unrangedPreviewLimit(in ReadFileInput) int64 {
	limit := f.readPreviewLimit()
	if in.MaxPreviewBytes > 0 && int64(in.MaxPreviewBytes) < limit {
		limit = int64(in.MaxPreviewBytes)
	}
	defaultCap := int64(core.DefaultUnrangedReadBytes)
	if in.UnrangedMaxBytes > 0 && int64(in.UnrangedMaxBytes) < defaultCap {
		defaultCap = int64(in.UnrangedMaxBytes)
	}
	if limit > defaultCap {
		limit = defaultCap
	}
	return limit
}

func (f *FileService) inlineLimit() int {
	if f != nil && f.InlineBytes > 0 {
		return f.InlineBytes
	}
	return run.DefaultToolInlineBytes
}

type ReadFileInput struct {
	Path             string     `json:"path"`
	Range            *run.Range `json:"range,omitempty"`
	MaxPreviewBytes  int        `json:"-"`
	UnrangedMaxBytes int        `json:"-"`
}
type WriteFileInput struct {
	Path      string `json:"path"`
	Content   string `json:"content"`
	MediaType string `json:"media_type,omitempty"`
}

var errWorkspaceSymlink = run.ToolFailure("workspace_symlink", "none")

func filePath(s string) bool {
	return fs.ValidPath(s) && s != "." && len(s) <= 1024 && !strings.ContainsAny(s, "\\:\x00\r\n")
}
func validMediaType(value string) bool {
	if len(value) == 0 || len(value) > 128 || strings.ContainsAny(value, "\r\n\x00") {
		return false
	}
	_, _, err := mime.ParseMediaType(value)
	return err == nil
}

// Called under the session directory lock, before any write effect.
func (f *FileService) checkWrite(ctx context.Context, root *os.Root, target string, size int64) error {
	entries := map[string]string{}
	var total int64
	err := fs.WalkDir(root.FS(), ".", func(name string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if name == "." {
			return nil
		}
		info, err := root.Lstat(name)
		if err != nil {
			return err
		}
		local := f.Limits.IsHostLocal(info)
		regular := info.Mode().IsRegular()
		if !filePath(name) || (!local && !info.IsDir() && !regular) || (regular && hasMultipleLinks(info)) {
			return storage.ErrWorkspace
		}
		folded := strings.ToLower(name)
		if entries[folded] != "" {
			return storage.ErrWorkspace
		}
		entries[folded] = name
		if regular && !local && name != target {
			if info.Size() > f.Limits.MaxTotalBytes-total {
				return diagnostic.Failure(ctx, "workspace.operation_failed", run.ErrOverflow, "stage=write limit=workspace_bytes accumulated_bytes=%d entry_bytes=%d max_bytes=%d", total, info.Size(), f.Limits.MaxTotalBytes)
			}
			total += info.Size()
		}
		return nil
	})
	if err != nil {
		return err
	}
	if size <= f.Limits.MaxArchiveFileBytes && size > f.Limits.MaxTotalBytes-total {
		return diagnostic.Failure(ctx, "workspace.operation_failed", run.ErrOverflow, "stage=write limit=workspace_bytes accumulated_bytes=%d entry_bytes=%d max_bytes=%d", total, size, f.Limits.MaxTotalBytes)
	}
	parts := strings.Split(target, "/")
	for i := 1; i <= len(parts); i++ {
		name := strings.Join(parts[:i], "/")
		key := strings.ToLower(name)
		if old := entries[key]; old != "" && old != name {
			return storage.ErrConflict
		}
	}
	return nil
}
func checkParents(root *os.Root, name string) error {
	parts := strings.Split(name, "/")
	for i := 1; i <= len(parts); i++ {
		p := strings.Join(parts[:i], "/")
		info, err := root.Lstat(p)
		if errors.Is(err, fs.ErrNotExist) {
			return err
		}
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return errWorkspaceSymlink
		}
		if hasMultipleLinks(info) || (!info.IsDir() && !info.Mode().IsRegular()) {
			return storage.ErrWorkspace
		}
		if i < len(parts) && !info.IsDir() {
			return storage.ErrWorkspace
		}
	}
	return nil
}
func hashBytes(b []byte) string { sum := sha256.Sum256(b); return hex.EncodeToString(sum[:]) }
func openWorkspaceFile(dir WorkspaceDir, p string) (*os.File, fs.FileInfo, error) {
	if err := checkParents(dir.Root(), p); err != nil {
		return nil, nil, err
	}
	file, err := dir.Root().Open(p)
	if err != nil {
		return nil, nil, err
	}
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		file.Close()
		return nil, nil, storage.ErrWorkspace
	}
	return file, info, nil
}

func splitSkillPath(raw string) (skillName, rel string, ok bool) {
	var trimmed string
	switch {
	case strings.HasPrefix(raw, "$"+SkillsDirEnv+"/"):
		trimmed = strings.TrimPrefix(raw, "$"+SkillsDirEnv+"/")
	case strings.HasPrefix(raw, "${"+SkillsDirEnv+"}/"):
		trimmed = strings.TrimPrefix(raw, "${"+SkillsDirEnv+"}/")
	default:
		return "", "", false
	}
	name, rest, found := strings.Cut(trimmed, "/")
	if !found || name == "" || rest == "" {
		return "", "", false
	}
	return name, rest, true
}

func isSessionDirPath(raw string) bool {
	return strings.HasPrefix(raw, "$"+run.SessionDirEnv+"/") || strings.HasPrefix(raw, "${"+run.SessionDirEnv+"}/")
}

func splitToolOutputPath(raw string) (relPath string, explicit bool, ok bool) {
	switch {
	case strings.HasPrefix(raw, "$"+run.SessionDirEnv+"/"):
		trimmed := strings.TrimPrefix(raw, "$"+run.SessionDirEnv+"/")
		if run.ValidRelativeToolOutputPath(trimmed) {
			return trimmed, true, true
		}
		return "", true, false
	case strings.HasPrefix(raw, "${"+run.SessionDirEnv+"}/"):
		trimmed := strings.TrimPrefix(raw, "${"+run.SessionDirEnv+"}/")
		if run.ValidRelativeToolOutputPath(trimmed) {
			return trimmed, true, true
		}
		return "", true, false
	default:
		return "", false, false
	}
}

func (f *FileService) readToolOutputFile(ctx context.Context, s run.Snapshot, in ReadFileInput, relPath string) (run.ToolResult, error) {
	if err := f.Check(ctx, s); err != nil {
		return run.ToolResult{}, err
	}
	if f.ToolOutputs == nil {
		return run.ToolResult{}, run.ToolFailure("tool_output_not_found", "none")
	}
	localPath, err := f.ToolOutputs.EnsureLocal(ctx, s.SpaceID, s.SessionID, relPath, "")
	if err != nil {
		return run.ToolResult{}, err
	}
	root, err := os.OpenRoot(filepath.Dir(localPath))
	if err != nil {
		return run.ToolResult{}, err
	}
	defer root.Close()
	view, err := f.readRootRange(ctx, root, filepath.Base(localPath), in.Range, f.unrangedPreviewLimit(in), in.Range == nil && core.IsMarkdownPath(in.Path))
	if err != nil {
		return run.ToolResult{}, err
	}
	view["path"] = in.Path
	result := dataResult(view, "none")
	result.Complete = view["complete"].(bool)
	result.Truncated = !result.Complete
	return result, nil
}

func (f *FileService) readRootRange(ctx context.Context, root *os.Root, p string, r *run.Range, defaultLimit int64, includeMarkdownOutline bool) (map[string]any, error) {
	if !filePath(p) {
		return nil, storage.ErrInvalid
	}
	if err := checkParents(root, p); err != nil {
		return nil, err
	}
	file, err := root.Open(p)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil, storage.ErrWorkspace
	}
	if info.Size() > storage.MaxContentObjectBytes {
		return nil, run.ErrOverflow
	}
	if f.ReadBudget != nil {
		if err = f.ReadBudget(info.Size()); err != nil {
			return nil, err
		}
	}
	view, err := rangeDataFromReaderOpts(ctx, file, info.Size(), r, defaultLimit, includeMarkdownOutline)
	if err != nil {
		return nil, err
	}
	after, err := file.Stat()
	if err != nil || info.Size() != after.Size() || !info.ModTime().Equal(after.ModTime()) {
		return nil, storage.ErrConflict
	}
	return view, nil
}

func (f *FileService) readRoot(ctx context.Context, root *os.Root, p string) ([]byte, error) {
	if !filePath(p) {
		return nil, storage.ErrInvalid
	}
	if err := checkParents(root, p); err != nil {
		return nil, err
	}
	file, err := root.Open(p)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil, storage.ErrWorkspace
	}
	if info.Size() > storage.MaxContentObjectBytes {
		return nil, run.ErrOverflow
	}
	if f.ReadBudget != nil {
		if err = f.ReadBudget(info.Size()); err != nil {
			return nil, err
		}
	}
	raw, err := io.ReadAll(io.LimitReader(storage.ContextReader{Context: ctx, Reader: file}, info.Size()+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) != info.Size() {
		return nil, storage.ErrConflict
	}
	after, err := file.Stat()
	if err != nil || info.Size() != after.Size() || !info.ModTime().Equal(after.ModTime()) {
		return nil, storage.ErrConflict
	}
	return raw, nil
}

func (f *FileService) read(ctx context.Context, dir WorkspaceDir, p string) ([]byte, error) {
	return f.readRoot(ctx, dir.Root(), p)
}

func (f *FileService) readSkillFile(ctx context.Context, s run.Snapshot, in ReadFileInput, skillName, rel string) (run.ToolResult, error) {
	if err := f.Check(ctx, s); err != nil {
		return run.ToolResult{}, err
	}
	if !filePath(rel) {
		return run.ToolResult{}, storage.ErrInvalid
	}
	if f.Skills == nil {
		return run.ToolResult{}, run.ToolFailure("skill_not_bound", "none")
	}
	mountDir, ok, err := f.Skills.MountOne(ctx, f.Content, s, skillName)
	if err != nil {
		return run.ToolResult{}, err
	}
	if !ok {
		return run.ToolResult{}, run.ToolFailure("skill_not_bound", "none")
	}
	root, err := os.OpenRoot(mountDir)
	if err != nil {
		return run.ToolResult{}, err
	}
	defer root.Close()
	if in.Range == nil {
		if imgResult, handled, imgErr := f.tryReadRootImage(ctx, s, root, in.Path, rel); handled || imgErr != nil {
			return imgResult, imgErr
		}
	}
	view, err := f.readRootRange(ctx, root, rel, in.Range, f.unrangedPreviewLimit(in), in.Range == nil && core.IsMarkdownPath(in.Path))
	if err != nil {
		return run.ToolResult{}, err
	}
	view["path"] = in.Path
	result := dataResult(view, "none")
	result.Complete = view["complete"].(bool)
	result.Truncated = !result.Complete
	return result, nil
}

func (f *FileService) tryReadRootImage(ctx context.Context, s run.Snapshot, root *os.Root, displayPath, relPath string) (run.ToolResult, bool, error) {
	if f.Content == nil || f.Content.Repo == nil || f.Content.Blobs == nil {
		return run.ToolResult{}, false, nil
	}
	if !filePath(relPath) {
		return run.ToolResult{}, false, storage.ErrInvalid
	}
	if err := checkParents(root, relPath); err != nil {
		return run.ToolResult{}, false, err
	}
	file, err := root.Open(relPath)
	if err != nil {
		return run.ToolResult{}, false, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return run.ToolResult{}, false, storage.ErrWorkspace
	}
	if info.Size() == 0 {
		return run.ToolResult{}, false, nil
	}
	var hdr [16]byte
	n, err := io.ReadFull(file, hdr[:])
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return run.ToolResult{}, false, err
	}
	detectedMedia, isImg := run.SniffImageMediaType(hdr[:n])
	if !isImg {
		return run.ToolResult{}, false, nil
	}
	if info.Size() > run.MaxImageUploadBytes {
		errData, _ := json.Marshal(map[string]any{
			"path":         displayPath,
			"size":         info.Size(),
			"max_bytes":    run.MaxImageUploadBytes,
			"error_detail": fmt.Sprintf("Image %q is %d bytes, exceeding the %d-byte limit.", displayPath, info.Size(), run.MaxImageUploadBytes),
		})
		return run.ToolResult{
			Status:     "failed",
			Error:      "image_too_large",
			SideEffect: "none",
			Complete:   true,
			SourceRefs: []storage.Ref{},
			Data:       errData,
		}, true, nil
	}
	if f.ReadBudget != nil {
		if err := f.ReadBudget(info.Size()); err != nil {
			return run.ToolResult{}, true, err
		}
	}
	rest, err := io.ReadAll(io.LimitReader(storage.ContextReader{Context: ctx, Reader: file}, info.Size()-int64(n)+1))
	if err != nil {
		return run.ToolResult{}, true, err
	}
	rawBytes := make([]byte, n+len(rest))
	copy(rawBytes, hdr[:n])
	copy(rawBytes[n:], rest)
	if int64(len(rawBytes)) != info.Size() {
		return run.ToolResult{}, true, storage.ErrConflict
	}
	after, err := file.Stat()
	if err != nil || info.Size() != after.Size() || !info.ModTime().Equal(after.ModTime()) {
		return run.ToolResult{}, true, storage.ErrConflict
	}
	prepared, media, ext, width, height, prepErr := run.PrepareImage(rawBytes, detectedMedia)
	if prepErr != nil {
		errData, _ := json.Marshal(map[string]any{
			"path":         displayPath,
			"error_detail": fmt.Sprintf("Failed to decode image %q: %v", displayPath, prepErr),
		})
		return run.ToolResult{
			Status:     "failed",
			Error:      "invalid_image",
			SideEffect: "none",
			Complete:   true,
			SourceRefs: []storage.Ref{},
			Data:       errData,
		}, true, nil
	}
	objectID := uuid.NewString()
	var relImagePath string
	var obj storage.Object
	if f.Content.Inline != nil && s.SessionID != "" {
		relImagePath = path.Join(run.ImageDirName, objectID+ext)
		key := path.Join(f.Content.Prefix, s.SpaceID, "sessions", s.SessionID, relImagePath)
		obj, err = f.Content.PutAt(ctx, s.ActorID, s.SpaceID, objectID, "attachment", media, key, bytes.NewReader(prepared))
	} else {
		obj, err = f.Content.Put(ctx, s.ActorID, s.SpaceID, objectID, "attachment", media, bytes.NewReader(prepared))
	}
	if err != nil {
		return run.ToolResult{}, true, err
	}
	ref := storage.Ref{Role: "attachment", ObjectID: obj.ID, SHA256: obj.SHA256}
	img := run.ImagePart{
		Name:      displayPath,
		MediaType: media,
		Path:      relImagePath,
		Size:      obj.Size,
		Width:     width,
		Height:    height,
		Ref:       ref,
	}
	view := map[string]any{
		"path":           displayPath,
		"media_type":     media,
		"width":          width,
		"height":         height,
		"size":           obj.Size,
		"sha256":         obj.SHA256,
		"complete":       true,
		"image_attached": true,
	}
	result := dataResult(view, "none")
	result.Complete = true
	result.Images = []run.ImagePart{img}
	result.SourceRefs = []storage.Ref{ref}
	return result, true, nil
}

type readWorkspaces interface {
	WithRead(context.Context, string, string, func(WorkspaceDir) error) error
}

func (f *FileService) withRead(ctx context.Context, space, session string, fn func(WorkspaceDir) error) error {
	if rw, ok := f.Workspaces.(readWorkspaces); ok {
		return rw.WithRead(ctx, space, session, fn)
	}
	return f.Workspaces.With(ctx, space, session, fn)
}

func (f *FileService) Read(ctx context.Context, s run.Snapshot, in ReadFileInput) (run.ToolResult, error) {
	if kName, isDir, explicit, valid := ParseKnowledgePath(in.Path); explicit {
		if !valid || isDir {
			return run.ToolResult{}, invalidKnowledgePathError()
		}
		return f.readKnowledgeFile(ctx, s, in, kName)
	}
	if skillName, rel, ok := splitSkillPath(in.Path); ok {
		return f.readSkillFile(ctx, s, in, skillName, rel)
	}
	relOutput, explicitOutput, validOutput := splitToolOutputPath(in.Path)
	if explicitOutput {
		if !validOutput {
			return run.ToolResult{}, storage.ErrInvalid
		}
		return f.readToolOutputFile(ctx, s, in, relOutput)
	}
	var result run.ToolResult
	err := f.withRead(ctx, s.SpaceID, s.SessionID, func(dir WorkspaceDir) error {
		if err := f.Check(ctx, s); err != nil {
			return err
		}
		if in.Range == nil {
			if imgResult, handled, imgErr := f.tryReadRootImage(ctx, s, dir.Root(), in.Path, in.Path); handled || imgErr != nil {
				result = imgResult
				return imgErr
			}
		}
		view, err := f.readRootRange(ctx, dir.Root(), in.Path, in.Range, f.unrangedPreviewLimit(in), in.Range == nil && core.IsMarkdownPath(in.Path))
		if err != nil {
			return err
		}
		view["path"] = in.Path
		result = dataResult(view, "none")
		result.Complete = view["complete"].(bool)
		result.Truncated = !result.Complete
		return nil
	})
	return result, err
}
func (f *FileService) Write(ctx context.Context, s run.Snapshot, in WriteFileInput) (result run.ToolResult, err error) {
	if kName, isDir, explicit, valid := ParseKnowledgePath(in.Path); explicit {
		if !valid || isDir {
			return result, invalidKnowledgePathError()
		}
		return f.writeKnowledgeFile(ctx, s, in, kName)
	}
	if _, _, isSkill := splitSkillPath(in.Path); isSkill {
		return result, run.ToolFailure("skill_read_only", "none")
	}
	if isSessionDirPath(in.Path) {
		return result, run.ToolFailure("tool_output_read_only", "none")
	}
	if !filePath(in.Path) || !utf8.ValidString(in.Content) || int64(len(in.Content)) > f.MaxBytes || (in.MediaType != "" && !validMediaType(in.MediaType)) {
		return result, storage.ErrInvalid
	}
	err = f.Workspaces.With(ctx, s.SpaceID, s.SessionID, func(dir WorkspaceDir) error { return f.write(ctx, s, dir, in, &result) })
	return
}
func (f *FileService) write(ctx context.Context, s run.Snapshot, dir WorkspaceDir, in WriteFileInput, result *run.ToolResult) error {
	if err := f.Check(ctx, s); err != nil {
		return err
	}
	if err := checkParents(dir.Root(), in.Path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if info, err := dir.Root().Lstat(in.Path); err == nil && info.IsDir() {
		return storage.ErrWorkspace
	}
	if err := f.checkWrite(ctx, dir.Root(), in.Path, int64(len(in.Content))); err != nil {
		return err
	}
	parent := path.Dir(in.Path)
	// New parent directories are created one segment at a time; no links are followed.
	if parent != "." {
		parts := strings.Split(parent, "/")
		for i := 1; i <= len(parts); i++ {
			p := strings.Join(parts[:i], "/")
			if err := dir.Root().Mkdir(p, 0700); err != nil && !errors.Is(err, fs.ErrExist) {
				return err
			}
			if err := checkParents(dir.Root(), p); err != nil {
				return err
			}
		}
	}
	temp := path.Join(parent, ".mass-write-"+uuid.NewString())
	file, err := dir.Root().OpenFile(temp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer dir.Root().Remove(temp)
	_, err = io.Copy(file, storage.ContextReader{Context: ctx, Reader: strings.NewReader(in.Content)})
	if err == nil {
		err = file.Sync()
	}
	closeErr := file.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if err = f.Check(ctx, s); err != nil {
		return err
	}
	if err = dir.Root().Rename(temp, in.Path); err != nil {
		return err
	}
	raw, _ := json.Marshal(map[string]any{"path": in.Path, "sha256": hashBytes([]byte(in.Content)), "size": len(in.Content)})
	*result = run.ToolResult{Status: "completed", Data: raw, SideEffect: "committed", Complete: true, SourceRefs: []storage.Ref{}}
	return nil
}

func hasMultipleLinks(info fs.FileInfo) bool {
	v := reflect.ValueOf(info.Sys())
	if v.Kind() == reflect.Pointer && !v.IsNil() {
		v = v.Elem()
	}
	if v.Kind() != reflect.Struct {
		return false
	}
	n := v.FieldByName("Nlink")
	return n.IsValid() && n.CanUint() && n.Uint() > 1 && !info.IsDir()
}
