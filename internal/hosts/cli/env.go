// Package cli provides the headless CLI and Harbor / Terminal-Bench 4.1 host
// adapter on top of pkg/harness.
package cli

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
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/imalimin/mass/pkg/harness"
)

const (
	defaultReadPreviewBytes = 14 << 10
	maxEditFileBytes        = 4 << 20
	defaultGlobLimit        = 200
	maxGlobLimit            = 500
	defaultGrepLimit        = 100
	maxGrepLimit            = 500
	maxGrepContext          = 5
	maxSearchWalkCount      = 50000
	maxGrepFileBytes        = 4 << 20
	maxGrepLineBytes        = 1024
)

func mapRegularFileError(err error, displayPath string, maxBytes int64) error {
	switch {
	case errors.Is(err, harness.ErrIsDirectory):
		return harness.ToolFailure("is_directory", "none")
	case errors.Is(err, harness.ErrNotRegularFile):
		return harness.ToolFailureDetail("not_regular_file", "none", fmt.Sprintf("Path %q is not a regular file.", displayPath))
	case errors.Is(err, harness.ErrFileTooLarge):
		return harness.ToolFailureDetail("file_too_large", "none", fmt.Sprintf("File %q exceeds the %d-byte limit.", displayPath, maxBytes))
	default:
		return err
	}
}

// EnvConfig configures the container-direct CLI Environment.
type EnvConfig struct {
	WorkDir       string
	SpillRoot     string
	SkillDirs     map[string]string
	StripEnvKeys  []string
	MaxSpillBytes int64
}

// Env implements harness.Environment directly against the container filesystem
// and OS process table without multi-tenant sandbox restrictions.
type Env struct {
	workDir       string
	spillRoot     string
	skillDirs     map[string]string
	stripEnv      map[string]bool
	maxSpillBytes int64
}

// NewEnv constructs a container-direct CLI Environment.
func NewEnv(cfg EnvConfig) (*Env, error) {
	wd := strings.TrimSpace(cfg.WorkDir)
	if wd == "" {
		var err error
		wd, err = os.Getwd()
		if err != nil {
			return nil, err
		}
	}
	absWD, err := filepath.Abs(wd)
	if err != nil {
		return nil, err
	}
	spillRoot := strings.TrimSpace(cfg.SpillRoot)
	if spillRoot == "" {
		spillRoot = filepath.Join(os.TempDir(), "mass-bench")
	}
	absSpill, err := filepath.Abs(spillRoot)
	if err != nil {
		return nil, err
	}
	strip := map[string]bool{
		"MASS_API_KEY":   true,
		"MASS_BASE_URL":  true,
		"OPENAI_API_KEY": true,
		"ARK_API_KEY":    true,
	}
	for _, k := range cfg.StripEnvKeys {
		if k != "" {
			strip[k] = true
		}
	}
	maxSpill := cfg.MaxSpillBytes
	if maxSpill <= 0 {
		maxSpill = harness.DefaultToolMaxSpillBytes
	}
	return &Env{
		workDir:       absWD,
		spillRoot:     absSpill,
		skillDirs:     cfg.SkillDirs,
		stripEnv:      strip,
		maxSpillBytes: maxSpill,
	}, nil
}

func (e *Env) resolvePath(raw string) (resolved string, readOnly bool, err error) {
	if raw == "" {
		return e.workDir, false, nil
	}
	if strings.ContainsRune(raw, 0) {
		return "", false, harness.ErrInvalid
	}
	// Resolve $MASS_SESSION_DIR/tool-outputs/...
	for _, prefix := range []string{"$" + harness.SessionDirEnv + "/", "${" + harness.SessionDirEnv + "}/"} {
		if strings.HasPrefix(raw, prefix) {
			rel := strings.TrimPrefix(raw, prefix)
			clean := path.Clean(strings.TrimSuffix(rel, "/"))
			if clean == harness.ToolOutputDirName {
				return filepath.Join(e.spillRoot, harness.ToolOutputDirName), true, nil
			}
			if !harness.ValidRelativeToolOutputPath(clean) {
				return "", true, harness.ErrInvalid
			}
			return filepath.Join(e.spillRoot, filepath.FromSlash(clean)), true, nil
		}
	}
	// Resolve $MASS_SKILLS_DIR/<skill>/...
	for _, prefix := range []string{"$" + harness.SkillsDirEnv + "/", "${" + harness.SkillsDirEnv + "}/"} {
		if strings.HasPrefix(raw, prefix) {
			trimmed := strings.TrimSuffix(strings.TrimPrefix(raw, prefix), "/")
			name, rest, _ := strings.Cut(trimmed, "/")
			mount, ok := e.skillDirs[name]
			if !ok {
				return "", true, harness.ToolFailure("skill_not_bound", "none")
			}
			if rest == "" || rest == "." {
				return mount, true, nil
			}
			clean := filepath.Clean(rest)
			if clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) || filepath.IsAbs(clean) {
				return "", true, harness.ErrInvalid
			}
			return filepath.Join(mount, clean), true, nil
		}
	}
	if filepath.IsAbs(raw) {
		return filepath.Clean(raw), false, nil
	}
	return filepath.Join(e.workDir, raw), false, nil
}

func (e *Env) ReadFile(ctx context.Context, req harness.ReadFileReq) (harness.ReadFileResp, error) {
	if err := ctx.Err(); err != nil {
		return harness.ReadFileResp{}, err
	}
	target, _, err := e.resolvePath(req.Path)
	if err != nil {
		return harness.ReadFileResp{}, err
	}
	f, info, err := harness.OpenRegularFile(target)
	if err != nil {
		return harness.ReadFileResp{}, mapRegularFileError(err, req.Path, harness.DefaultPreviewBytes)
	}
	defer f.Close()

	// Sniff leading 16 bytes for image when Range == nil.
	if req.Range == nil && info.Size() > 0 {
		var hdr [16]byte
		n, readErr := io.ReadFull(f, hdr[:])
		if readErr != nil && !errors.Is(readErr, io.EOF) && !errors.Is(readErr, io.ErrUnexpectedEOF) {
			return harness.ReadFileResp{}, readErr
		}
		if media, isImg := harness.SniffImageMediaType(hdr[:n]); isImg {
			if info.Size() > harness.MaxImageUploadBytes {
				return harness.ReadFileResp{
					Path:       req.Path,
					IsImage:    true,
					ImageMedia: media,
					// Let stdtools return clean image_too_large result.
					RawImageData: make([]byte, harness.MaxImageUploadBytes+1),
				}, nil
			}
			if _, err := f.Seek(0, io.SeekStart); err != nil {
				return harness.ReadFileResp{}, err
			}
			raw, err := io.ReadAll(io.LimitReader(f, info.Size()+1))
			if err != nil {
				return harness.ReadFileResp{}, err
			}
			return harness.ReadFileResp{
				Path:         req.Path,
				IsImage:      true,
				ImageMedia:   media,
				RawImageData: raw,
			}, nil
		}
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return harness.ReadFileResp{}, err
		}
	}

	previewLimit := req.MaxPreviewBytes
	if previewLimit <= 0 {
		previewLimit = defaultReadPreviewBytes
	}
	if previewLimit > harness.DefaultPreviewBytes {
		previewLimit = harness.DefaultPreviewBytes
	}

	if req.Range != nil && (req.Range.Offset != nil || req.Range.Length != nil) {
		if req.Range.StartLine != nil || req.Range.EndLine != nil || req.Range.Offset == nil || req.Range.Length == nil {
			return harness.ReadFileResp{}, harness.ErrInvalid
		}
		off := *req.Range.Offset
		length := *req.Range.Length
		if off < 0 || length < 1 || off > info.Size() {
			return harness.ReadFileResp{}, harness.ErrInvalid
		}
		readLen := min(length, int64(harness.DefaultPreviewBytes))
		if _, err := f.Seek(off, io.SeekStart); err != nil {
			return harness.ReadFileResp{}, err
		}
		raw, err := io.ReadAll(io.LimitReader(f, readLen))
		if err != nil {
			return harness.ReadFileResp{}, err
		}
		sum := sha256.Sum256(raw)
		complete := off+int64(len(raw)) >= info.Size() && readLen == length
		return harness.ReadFileResp{
			Path:      req.Path,
			Content:   string(raw),
			SHA256:    hex.EncodeToString(sum[:]),
			Size:      info.Size(),
			Offset:    off,
			Length:    int64(len(raw)),
			Complete:  complete,
			Truncated: !complete,
		}, nil
	}

	defaultLimit := previewLimit
	if req.Range == nil {
		unrangedCap := harness.DefaultUnrangedReadBytes
		if req.UnrangedMaxBytes > 0 && req.UnrangedMaxBytes < unrangedCap {
			unrangedCap = req.UnrangedMaxBytes
		}
		if defaultLimit > unrangedCap {
			defaultLimit = unrangedCap
		}
	}
	includeOutline := req.Range == nil && harness.IsMarkdownPath(req.Path) && info.Size() <= harness.DefaultOutlineMaxScanBytes
	stopEarly := !includeOutline

	rangeRes, err := harness.ReadRangeFromReader(ctx, f, info.Size(), req.Range, harness.RangeOptions{
		DefaultLimit:           int64(defaultLimit),
		MaxPreviewBytes:        int64(previewLimit),
		MaxLineSpan:            -1,
		StopEarly:              stopEarly,
		IncludeMarkdownOutline: includeOutline,
	})
	if err != nil {
		return harness.ReadFileResp{}, mapRegularFileError(err, req.Path, harness.DefaultPreviewBytes)
	}
	return harness.ReadFileResp{
		Path:             req.Path,
		Content:          rangeRes.Content,
		SHA256:           rangeRes.SHA256,
		Size:             rangeRes.Size,
		TotalLines:       rangeRes.TotalLines,
		StartLine:        rangeRes.StartLine,
		EndLine:          rangeRes.EndLine,
		Complete:         rangeRes.Complete,
		Truncated:        rangeRes.Truncated,
		Outline:          rangeRes.Outline,
		OutlineTruncated: rangeRes.OutlineTruncated,
	}, nil
}

func (e *Env) WriteFile(ctx context.Context, req harness.WriteFileReq) (harness.WriteFileResp, error) {
	if err := ctx.Err(); err != nil {
		return harness.WriteFileResp{}, err
	}
	target, readOnly, err := e.resolvePath(req.Path)
	if err != nil {
		return harness.WriteFileResp{}, err
	}
	if readOnly {
		return harness.WriteFileResp{}, harness.ToolFailure("read_only_path", "none")
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return harness.WriteFileResp{}, err
	}
	tmp, err := os.CreateTemp(filepath.Dir(target), ".mass-write-*.tmp")
	if err != nil {
		return harness.WriteFileResp{}, err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.WriteString(req.Content); err != nil {
		_ = tmp.Close()
		return harness.WriteFileResp{}, err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return harness.WriteFileResp{}, err
	}
	if err := tmp.Close(); err != nil {
		return harness.WriteFileResp{}, err
	}
	if err := os.Rename(tmpName, target); err != nil {
		return harness.WriteFileResp{}, err
	}
	cleanup = false
	sum := sha256.Sum256([]byte(req.Content))
	return harness.WriteFileResp{
		Path:   req.Path,
		SHA256: hex.EncodeToString(sum[:]),
		Size:   int64(len(req.Content)),
	}, nil
}

func (e *Env) EditFile(ctx context.Context, req harness.EditFileReq) (harness.EditFileResp, error) {
	if err := ctx.Err(); err != nil {
		return harness.EditFileResp{}, err
	}
	target, readOnly, err := e.resolvePath(req.Path)
	if err != nil {
		return harness.EditFileResp{}, err
	}
	if readOnly {
		return harness.EditFileResp{}, harness.ToolFailure("read_only_path", "none")
	}
	raw, _, err := harness.ReadRegularFileBounded(ctx, target, maxEditFileBytes)
	if err != nil {
		return harness.EditFileResp{}, mapRegularFileError(err, req.Path, maxEditFileBytes)
	}
	if bytes.IndexByte(raw, 0) >= 0 || !utf8.Valid(raw) {
		return harness.EditFileResp{}, harness.ToolFailure("binary_file", "none")
	}
	content := string(raw)

	type span struct {
		start, end int
		newText    string
	}
	spans := make([]span, 0, len(req.Edits))
	for _, ed := range req.Edits {
		if ed.OldText == "" {
			return harness.EditFileResp{}, harness.ErrInvalid
		}
		first := strings.Index(content, ed.OldText)
		if first < 0 {
			return harness.EditFileResp{}, harness.ToolFailure("edit_not_found", "none")
		}
		if strings.Index(content[first+len(ed.OldText):], ed.OldText) >= 0 {
			return harness.EditFileResp{}, harness.ToolFailure("edit_not_unique", "none")
		}
		spans = append(spans, span{start: first, end: first + len(ed.OldText), newText: ed.NewText})
	}
	sort.Slice(spans, func(i, j int) bool { return spans[i].start < spans[j].start })
	for i := 1; i < len(spans); i++ {
		if spans[i].start < spans[i-1].end {
			return harness.EditFileResp{}, harness.ToolFailure("edit_overlap", "none")
		}
	}
	var b strings.Builder
	pos := 0
	for _, sp := range spans {
		b.WriteString(content[pos:sp.start])
		b.WriteString(sp.newText)
		pos = sp.end
	}
	b.WriteString(content[pos:])
	updated := b.String()

	wResp, err := e.WriteFile(ctx, harness.WriteFileReq{Path: req.Path, Content: updated})
	if err != nil {
		return harness.EditFileResp{}, err
	}
	return harness.EditFileResp{
		Path:         req.Path,
		SHA256:       wResp.SHA256,
		Size:         wResp.Size,
		Replacements: len(spans),
	}, nil
}

func (e *Env) Glob(ctx context.Context, req harness.GlobReq) (harness.GlobResp, error) {
	if err := ctx.Err(); err != nil {
		return harness.GlobResp{}, err
	}
	patternParts, ok := parseGlobPattern(req.Pattern)
	if !ok {
		return harness.GlobResp{}, harness.ErrInvalid
	}
	limit := req.Limit
	if limit == 0 {
		limit = defaultGlobLimit
	}
	if limit < 1 || limit > maxGlobLimit {
		return harness.GlobResp{}, harness.ErrInvalid
	}
	rootDir, _, err := e.resolvePath(req.Path)
	if err != nil {
		return harness.GlobResp{}, err
	}
	displayBase := req.Path
	if displayBase == "" {
		displayBase = "."
	}
	matches := []string{}
	truncated := false
	walked := 0
	err = filepath.WalkDir(rootDir, func(entry string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if entry == rootDir {
			return nil
		}
		walked++
		if walked > maxSearchWalkCount {
			truncated = true
			return fs.SkipAll
		}
		if d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(rootDir, entry)
		if err != nil {
			return nil
		}
		slashRel := filepath.ToSlash(rel)
		if !matchGlobSegments(patternParts, strings.Split(slashRel, "/")) {
			return nil
		}
		if len(matches) >= limit {
			truncated = true
			return fs.SkipAll
		}
		if displayBase == "." {
			matches = append(matches, slashRel)
		} else {
			matches = append(matches, strings.TrimSuffix(displayBase, "/")+"/"+slashRel)
		}
		return nil
	})
	if err != nil && !errors.Is(err, fs.SkipAll) {
		return harness.GlobResp{}, err
	}
	sort.Strings(matches)
	return harness.GlobResp{
		Path:      displayBase,
		Pattern:   req.Pattern,
		Matches:   matches,
		Truncated: truncated,
	}, nil
}

func (e *Env) Grep(ctx context.Context, req harness.GrepReq) (harness.GrepResp, error) {
	if err := ctx.Err(); err != nil {
		return harness.GrepResp{}, err
	}
	if req.Pattern == "" || len(req.Pattern) > 512 || !utf8.ValidString(req.Pattern) {
		return harness.GrepResp{}, harness.ErrInvalid
	}
	limit := req.Limit
	if limit == 0 {
		limit = defaultGrepLimit
	}
	if limit < 1 || limit > maxGrepLimit || req.ContextLines < 0 || req.ContextLines > maxGrepContext {
		return harness.GrepResp{}, harness.ErrInvalid
	}
	expr := req.Pattern
	if req.Literal {
		expr = regexp.QuoteMeta(expr)
	}
	caseSensitive := true
	if req.CaseSensitive != nil {
		caseSensitive = *req.CaseSensitive
	}
	if !caseSensitive {
		expr = "(?i)" + expr
	}
	re, err := regexp.Compile(expr)
	if err != nil {
		return harness.GrepResp{}, harness.ErrInvalid
	}
	var incParts []string
	incBase := false
	if req.Include != "" {
		parts, ok := parseGlobPattern(req.Include)
		if !ok {
			return harness.GrepResp{}, harness.ErrInvalid
		}
		incParts = parts
		incBase = len(parts) == 1 && parts[0] != "**"
	}

	rootPath, _, err := e.resolvePath(req.Path)
	if err != nil {
		return harness.GrepResp{}, err
	}
	displayBase := req.Path
	if displayBase == "" {
		displayBase = "."
	}
	info, err := os.Stat(rootPath)
	if err != nil {
		return harness.GrepResp{}, err
	}

	resp := harness.GrepResp{Path: displayBase, Pattern: req.Pattern, Matches: []harness.GrepMatch{}}
	scanFile := func(filePath, display string) error {
		f, fi, err := harness.OpenRegularFile(filePath)
		if err != nil {
			if errors.Is(err, harness.ErrNotRegularFile) {
				resp.SkippedFiles++
			}
			return nil
		}
		defer f.Close()
		if fi.Size() > maxGrepFileBytes {
			resp.SkippedFiles++
			return nil
		}
		grepRes, err := harness.StreamGrepReader(ctx, f, re, harness.StreamGrepOptions{
			DisplayPath:  display,
			MaxFileBytes: maxGrepFileBytes,
			ContextLines: req.ContextLines,
			MaxMatches:   limit - len(resp.Matches),
			MaxLineBytes: maxGrepLineBytes,
		})
		if err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return err
			}
			return nil
		}
		if grepRes.Skipped {
			resp.SkippedFiles++
			return nil
		}
		resp.FilesSearched++
		if len(grepRes.Matches) > 0 {
			resp.FilesMatched++
			resp.Matches = append(resp.Matches, grepRes.Matches...)
		}
		if grepRes.HitLimit {
			resp.Truncated = true
			return fs.SkipAll
		}
		return nil
	}

	if !info.IsDir() {
		if !info.Mode().IsRegular() {
			return harness.GrepResp{}, mapRegularFileError(harness.ErrNotRegularFile, displayBase, maxGrepFileBytes)
		}
		if err := scanFile(rootPath, displayBase); err != nil && !errors.Is(err, fs.SkipAll) {
			return harness.GrepResp{}, err
		}
		return resp, nil
	}

	walked := 0
	err = filepath.WalkDir(rootPath, func(entry string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if entry == rootPath || d.IsDir() {
			return nil
		}
		walked++
		if walked > maxSearchWalkCount {
			resp.Truncated = true
			return fs.SkipAll
		}
		rel, err := filepath.Rel(rootPath, entry)
		if err != nil {
			return nil
		}
		slashRel := filepath.ToSlash(rel)
		if len(incParts) > 0 {
			if incBase {
				if ok, _ := path.Match(incParts[0], path.Base(slashRel)); !ok {
					return nil
				}
			} else if !matchGlobSegments(incParts, strings.Split(slashRel, "/")) {
				return nil
			}
		}
		display := slashRel
		if displayBase != "." {
			display = strings.TrimSuffix(displayBase, "/") + "/" + slashRel
		}
		return scanFile(entry, display)
	})
	if err != nil && !errors.Is(err, fs.SkipAll) {
		return harness.GrepResp{}, err
	}
	return resp, nil
}

// Exec runs commands directly in the container environment, preserving container
// environment variables and real $HOME while stripping harness API keys.
// Background daemons survive normal command exit; process groups are SIGKILLed
// only when the command times out or the parent context is cancelled.
func (e *Env) Exec(ctx context.Context, req harness.ExecReq) (harness.ExecResp, error) {
	cmdCtx := ctx
	var cancel context.CancelFunc
	if req.Timeout > 0 {
		cmdCtx, cancel = context.WithTimeout(ctx, req.Timeout)
		defer cancel()
	}

	var cmd *exec.Cmd
	if req.UseShell {
		cmd = exec.CommandContext(cmdCtx, "sh", "-c", req.Command)
	} else {
		cmd = exec.CommandContext(cmdCtx, req.Command, req.Args...)
	}
	cmd.Dir = e.workDir
	cmd.Env = e.childEnv()
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
			return err
		}
		return os.ErrProcessDone
	}
	// Prevent a detached background daemon that kept stdout/stderr open from blocking Wait indefinitely.
	cmd.WaitDelay = time.Second

	maxOut := req.MaxLogBytes
	if maxOut <= 0 {
		maxOut = int(e.maxSpillBytes)
	}
	var stdoutBuf, stderrBuf limitedBuffer
	stdoutBuf.limit = maxOut
	stderrBuf.limit = maxOut
	cmd.Stdout = &stdoutBuf
	cmd.Stderr = &stderrBuf

	started := time.Now()
	var resp harness.ExecResp
	if err := cmd.Start(); err != nil {
		resp.DurationMS = time.Since(started).Milliseconds()
		resp.Detail = err.Error()
		return resp, err
	}
	resp.Started = true
	err := cmd.Wait()
	resp.DurationMS = time.Since(started).Milliseconds()
	resp.Stdout = stdoutBuf.buf.String()
	resp.Stderr = stderrBuf.buf.String()
	resp.Truncated = stdoutBuf.truncated || stderrBuf.truncated || errors.Is(err, exec.ErrWaitDelay)

	// Kill process group ONLY when timed out or cancelled; preserve background services on normal exit.
	if cmdCtx.Err() != nil {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		return resp, cmdCtx.Err()
	}
	if cmd.ProcessState != nil {
		code := cmd.ProcessState.ExitCode()
		if code >= 0 {
			resp.ExitCode = &code
		}
	}
	if errors.Is(err, exec.ErrWaitDelay) {
		// Process exited cleanly; background child merely held stdio descriptors open.
		return resp, nil
	}
	return resp, err
}

func (e *Env) childEnv() []string {
	raw := os.Environ()
	out := make([]string, 0, len(raw)+2)
	for _, entry := range raw {
		k, _, _ := strings.Cut(entry, "=")
		if e.stripEnv[k] || k == harness.SessionDirEnv {
			continue
		}
		out = append(out, entry)
	}
	out = append(out, harness.SessionDirEnv+"="+e.spillRoot)
	return out
}

func (e *Env) SaveSpill(ctx context.Context, req harness.SpillReq) (harness.SpilledOutput, error) {
	if err := ctx.Err(); err != nil {
		return harness.SpilledOutput{}, err
	}
	data := req.Data
	capturedTrunc := req.CaptureTruncated
	if int64(len(data)) > e.maxSpillBytes {
		data = data[:e.maxSpillBytes]
		capturedTrunc = true
	}
	ext := sniffExt(data)
	base := sanitizeToken(req.CallID, "output")
	if req.Field != "" {
		base += "." + sanitizeToken(req.Field, "data")
	}
	relPath := harness.ToolOutputDirName + "/" + base + ext
	fullPath := filepath.Join(e.spillRoot, filepath.FromSlash(relPath))
	if err := os.MkdirAll(filepath.Dir(fullPath), 0o700); err != nil {
		return harness.SpilledOutput{}, err
	}
	tmp, err := os.CreateTemp(filepath.Dir(fullPath), ".spill-*.tmp")
	if err != nil {
		return harness.SpilledOutput{}, err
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
		return harness.SpilledOutput{}, err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return harness.SpilledOutput{}, err
	}
	if err := tmp.Close(); err != nil {
		return harness.SpilledOutput{}, err
	}
	if err := os.Rename(tmpName, fullPath); err != nil {
		return harness.SpilledOutput{}, err
	}
	cleanup = false

	sum := sha256.Sum256(data)
	lines := 0
	if len(data) > 0 && bytes.IndexByte(data, 0) < 0 && utf8.Valid(data) {
		lines = bytes.Count(data, []byte{'\n'})
		if data[len(data)-1] != '\n' {
			lines++
		}
	}
	return harness.SpilledOutput{
		Field:            req.Field,
		Path:             relPath,
		Bytes:            int64(len(data)),
		Lines:            lines,
		SHA256:           hex.EncodeToString(sum[:]),
		CaptureTruncated: capturedTrunc,
	}, nil
}

func sniffExt(data []byte) string {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) > 0 && (trimmed[0] == '{' || trimmed[0] == '[') && json.Valid(trimmed) {
		return ".json"
	}
	if bytes.IndexByte(data, 0) < 0 && utf8.Valid(data) {
		return ".txt"
	}
	return ".bin"
}

func sanitizeToken(raw, fallback string) string {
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

func parseGlobPattern(pattern string) ([]string, bool) {
	p := strings.TrimPrefix(pattern, "./")
	if p == "" || len(p) > 512 || strings.HasPrefix(p, "/") || strings.ContainsAny(p, "\\:\x00\r\n") {
		return nil, false
	}
	parts := strings.Split(p, "/")
	for _, seg := range parts {
		if seg == "" || seg == "." || seg == ".." {
			return nil, false
		}
		if seg != "**" {
			if _, err := path.Match(seg, "a"); err != nil {
				return nil, false
			}
		}
	}
	return parts, true
}

func matchGlobSegments(pattern, name []string) bool {
	if len(pattern) == 0 {
		return len(name) == 0
	}
	if pattern[0] == "**" {
		for len(pattern) > 1 && pattern[1] == "**" {
			pattern = pattern[1:]
		}
		if matchGlobSegments(pattern[1:], name) {
			return true
		}
		for i := range name {
			if matchGlobSegments(pattern[1:], name[i+1:]) {
				return true
			}
		}
		return false
	}
	if len(name) == 0 {
		return false
	}
	matched, err := path.Match(pattern[0], name[0])
	if err != nil || !matched {
		return false
	}
	return matchGlobSegments(pattern[1:], name[1:])
}

type limitedBuffer struct {
	buf       bytes.Buffer
	limit     int
	truncated bool
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	origLen := len(p)
	if b.limit > 0 {
		rem := b.limit - b.buf.Len()
		if rem <= 0 {
			b.truncated = true
			return origLen, nil
		}
		if len(p) > rem {
			p = p[:rem]
			b.truncated = true
		}
	}
	_, _ = b.buf.Write(p)
	return origLen, nil
}

var _ harness.Environment = (*Env)(nil)
