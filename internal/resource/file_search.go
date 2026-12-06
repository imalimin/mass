package resource

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/domain/storage"
)

const (
	defaultGlobLimit         = 200
	maxGlobLimit             = 500
	defaultGrepLimit         = 100
	maxGrepLimit             = 500
	maxGrepContext           = 5
	maxSearchWalkCount       = 50000
	maxGrepFileBytes         = 2 << 20
	maxGrepLineBytes         = 1024
	maxGrepOutputBytes       = 128 << 10
	maxGrepSpillCollectBytes = 4 << 20
)

type GlobInput struct {
	CallID  string `json:"-"`
	Pattern string `json:"pattern"`
	Path    string `json:"path,omitempty"`
	Limit   int    `json:"limit,omitempty"`
}

type GrepInput struct {
	CallID        string `json:"-"`
	Pattern       string `json:"pattern"`
	Path          string `json:"path,omitempty"`
	Include       string `json:"include,omitempty"`
	CaseSensitive *bool  `json:"case_sensitive,omitempty"`
	Literal       bool   `json:"literal,omitempty"`
	ContextLines  int    `json:"context_lines,omitempty"`
	Limit         int    `json:"limit,omitempty"`
}

type GrepMatch struct {
	Path   string   `json:"path"`
	Line   int      `json:"line"`
	Text   string   `json:"text"`
	Before []string `json:"before,omitempty"`
	After  []string `json:"after,omitempty"`
}

func splitSkillTarget(raw string) (skillName, rel string, ok bool) {
	var trimmed string
	switch {
	case strings.HasPrefix(raw, "$"+SkillsDirEnv+"/"):
		trimmed = strings.TrimPrefix(raw, "$"+SkillsDirEnv+"/")
	case strings.HasPrefix(raw, "${"+SkillsDirEnv+"}/"):
		trimmed = strings.TrimPrefix(raw, "${"+SkillsDirEnv+"}/")
	default:
		return "", "", false
	}
	trimmed = strings.TrimSuffix(trimmed, "/")
	if trimmed == "" {
		return "", "", false
	}
	name, rest, found := strings.Cut(trimmed, "/")
	if name == "" {
		return "", "", false
	}
	if !found || rest == "" {
		return name, ".", true
	}
	return name, rest, true
}

func normalizeSearchDir(raw string) (string, bool) {
	if raw == "" || raw == "." || raw == "./" {
		return ".", true
	}
	trimmed := strings.TrimSuffix(raw, "/")
	if !filePath(trimmed) {
		return "", false
	}
	return trimmed, true
}

func normalizeGlobPattern(pattern string) ([]string, bool) {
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
		// Collapse consecutive ** segments.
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

func matchGlobPath(pattern []string, rel string) bool {
	return matchGlobSegments(pattern, strings.Split(rel, "/"))
}

func matchIncludeFilter(pattern []string, matchBasename bool, rel string) bool {
	if len(pattern) == 0 {
		return true
	}
	if matchBasename {
		matched, err := path.Match(pattern[0], path.Base(rel))
		return err == nil && matched
	}
	return matchGlobPath(pattern, rel)
}

func splitToolOutputSearchTarget(raw string) (relPath string, isDir bool, explicit bool, ok bool) {
	trimmed := strings.TrimSuffix(raw, "/")
	var rest string
	switch {
	case strings.HasPrefix(trimmed, "$"+run.SessionDirEnv+"/"):
		rest = strings.TrimPrefix(trimmed, "$"+run.SessionDirEnv+"/")
		explicit = true
	case strings.HasPrefix(trimmed, "${"+run.SessionDirEnv+"}/"):
		rest = strings.TrimPrefix(trimmed, "${"+run.SessionDirEnv+"}/")
		explicit = true
	default:
		return "", false, false, false
	}
	if rest == run.ToolOutputDirName {
		return "", true, true, true
	}
	if run.ValidRelativeToolOutputPath(rest) {
		return rest, false, true, true
	}
	return "", false, true, false
}

func (f *FileService) withToolOutputSearchRoot(ctx context.Context, s run.Snapshot, relPath string, isDir bool, fn func(root *os.Root, target, displayPrefix string, maxFileBytes int64) error) error {
	if err := f.Check(ctx, s); err != nil {
		return err
	}
	if f.ToolOutputs == nil {
		return run.ToolFailure("tool_output_not_found", "none")
	}
	maxFile := max(int64(maxGrepFileBytes), f.ToolOutputs.maxSpillBytes())
	if isDir {
		dir, err := f.ToolOutputs.Dir(s.SpaceID, s.SessionID)
		if err != nil {
			return err
		}
		if _, statErr := os.Stat(dir); errors.Is(statErr, os.ErrNotExist) {
			if err := os.MkdirAll(dir, 0700); err != nil {
				return err
			}
		}
		root, err := os.OpenRoot(dir)
		if err != nil {
			return err
		}
		defer root.Close()
		return fn(root, ".", "$"+run.SessionDirEnv+"/"+run.ToolOutputDirName, maxFile)
	}
	localPath, err := f.ToolOutputs.EnsureLocal(ctx, s.SpaceID, s.SessionID, relPath, "")
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(filepath.Dir(localPath))
	if err != nil {
		return err
	}
	defer root.Close()
	return fn(root, filepath.Base(localPath), "$"+run.SessionDirEnv+"/"+run.ToolOutputDirName, maxFile)
}

func (f *FileService) withSearchRoot(ctx context.Context, s run.Snapshot, rawPath string, fn func(root *os.Root, target, displayPrefix string) error) error {
	if skillName, rel, ok := splitSkillTarget(rawPath); ok {
		if err := f.Check(ctx, s); err != nil {
			return err
		}
		target, valid := normalizeSearchDir(rel)
		if !valid {
			return storage.ErrInvalid
		}
		if f.Skills == nil {
			return run.ToolFailure("skill_not_bound", "none")
		}
		mounts, err := f.Skills.Mounts(ctx, f.Content, s)
		if err != nil {
			return err
		}
		mountDir, ok := mounts[skillName]
		if !ok {
			return run.ToolFailure("skill_not_bound", "none")
		}
		root, err := os.OpenRoot(mountDir)
		if err != nil {
			return err
		}
		defer root.Close()
		return fn(root, target, "$"+SkillsDirEnv+"/"+skillName)
	}
	if relOut, isDir, explicit, ok := splitToolOutputSearchTarget(rawPath); explicit {
		if !ok {
			return storage.ErrInvalid
		}
		return f.withToolOutputSearchRoot(ctx, s, relOut, isDir, func(root *os.Root, target, displayPrefix string, _ int64) error {
			return fn(root, target, displayPrefix)
		})
	}
	target, valid := normalizeSearchDir(rawPath)
	if !valid {
		return storage.ErrInvalid
	}
	return f.withRead(ctx, s.SpaceID, s.SessionID, func(dir WorkspaceDir) error {
		if err := f.Check(ctx, s); err != nil {
			return err
		}
		return fn(dir.Root(), target, "")
	})
}

func formatSearchResultPath(displayPrefix, rootRel string) string {
	if displayPrefix == "" {
		return rootRel
	}
	return displayPrefix + "/" + rootRel
}

func (f *FileService) Glob(ctx context.Context, s run.Snapshot, in GlobInput) (run.ToolResult, error) {
	patternParts, ok := normalizeGlobPattern(in.Pattern)
	if !ok {
		return run.ToolResult{}, storage.ErrInvalid
	}
	limit := in.Limit
	if limit == 0 {
		limit = defaultGlobLimit
	}
	if limit < 1 || limit > maxGlobLimit {
		return run.ToolResult{}, storage.ErrInvalid
	}
	displayPath := in.Path
	if displayPath == "" {
		displayPath = "."
	}

	matches := []string{}
	truncated := false
	err := f.withSearchRoot(ctx, s, in.Path, func(root *os.Root, target, displayPrefix string) error {
		if target != "." {
			if err := checkParents(root, target); err != nil {
				return err
			}
		}
		info, err := root.Lstat(target)
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return storage.ErrInvalid
		}

		walked := 0
		err = fs.WalkDir(root.FS(), target, func(entryPath string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			if entryPath == target {
				return nil
			}
			walked++
			if walked > maxSearchWalkCount {
				truncated = true
				return fs.SkipAll
			}
			if d.Type()&os.ModeSymlink != 0 {
				if d.IsDir() {
					return fs.SkipDir
				}
				return nil
			}
			if !filePath(entryPath) {
				if d.IsDir() {
					return fs.SkipDir
				}
				return nil
			}
			fi, err := root.Lstat(entryPath)
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			if err != nil {
				return err
			}
			if fi.Mode()&os.ModeSymlink != 0 {
				if fi.IsDir() {
					return fs.SkipDir
				}
				return nil
			}
			if fi.IsDir() {
				return nil
			}
			if !fi.Mode().IsRegular() || hasMultipleLinks(fi) {
				return nil
			}

			rel := entryPath
			if target != "." {
				rel = strings.TrimPrefix(entryPath, target+"/")
			}
			if !matchGlobPath(patternParts, rel) {
				return nil
			}
			if len(matches) >= limit {
				truncated = true
				return fs.SkipAll
			}
			matches = append(matches, formatSearchResultPath(displayPrefix, entryPath))
			return nil
		})
		return err
	})
	if err != nil {
		return run.ToolResult{}, err
	}
	sort.Strings(matches)
	payload := map[string]any{
		"path":      displayPath,
		"pattern":   in.Pattern,
		"matches":   matches,
		"count":     len(matches),
		"truncated": truncated,
	}
	res := dataResult(payload, "none")
	if f.ToolOutputs != nil && len(res.Data) > f.inlineLimit() && len(matches) > 0 {
		fullBody := []byte(strings.Join(matches, "\n") + "\n")
		if sp, saveErr := f.ToolOutputs.SaveBytes(ctx, s.SpaceID, s.SessionID, in.CallID, "matches", fullBody, truncated); saveErr == nil {
			inlineMatches := trimGlobMatches(matches, f.inlineLimit()-512)
			truncated = true
			payload["matches"] = inlineMatches
			payload["count"] = len(inlineMatches)
			payload["total_count"] = len(matches)
			payload["truncated"] = true
			res = dataResult(payload, "none")
			res.SpilledOutputs = []run.SpilledOutput{sp}
		}
	}
	res.Complete = !truncated
	res.Truncated = truncated
	return res, nil
}

func trimGlobMatches(matches []string, budget int) []string {
	if budget < 256 {
		budget = 256
	}
	out := make([]string, 0, len(matches))
	used := 0
	for _, m := range matches {
		cost := len(m) + 4
		if len(out) > 0 && used+cost > budget {
			break
		}
		out = append(out, m)
		used += cost
	}
	return out
}

func formatGrepSpillText(matches []GrepMatch) []byte {
	var b strings.Builder
	for _, m := range matches {
		for i, before := range m.Before {
			lineNo := m.Line - len(m.Before) + i
			fmt.Fprintf(&b, "%s-%d-%s\n", m.Path, lineNo, before)
		}
		fmt.Fprintf(&b, "%s:%d:%s\n", m.Path, m.Line, m.Text)
		for i, after := range m.After {
			lineNo := m.Line + 1 + i
			fmt.Fprintf(&b, "%s-%d-%s\n", m.Path, lineNo, after)
		}
	}
	return []byte(b.String())
}

func trimGrepMatches(matches []GrepMatch, budget int) []GrepMatch {
	if budget < 512 {
		budget = 512
	}
	out := make([]GrepMatch, 0, len(matches))
	used := 0
	for _, m := range matches {
		raw, _ := json.Marshal(m)
		cost := len(raw) + 2
		if len(out) > 0 && used+cost > budget {
			break
		}
		out = append(out, m)
		used += cost
	}
	return out
}

func truncateUTF8Line(line string, maxBytes int) string {
	if len(line) <= maxBytes {
		return line
	}
	n := maxBytes
	for n > 0 && !utf8.RuneStart(line[n]) {
		n--
	}
	return line[:n] + "…"
}

func (f *FileService) Grep(ctx context.Context, s run.Snapshot, in GrepInput) (run.ToolResult, error) {
	if in.Pattern == "" || len(in.Pattern) > 512 || !utf8.ValidString(in.Pattern) {
		return run.ToolResult{}, storage.ErrInvalid
	}
	limit := in.Limit
	if limit == 0 {
		limit = defaultGrepLimit
	}
	if limit < 1 || limit > maxGrepLimit {
		return run.ToolResult{}, storage.ErrInvalid
	}
	if in.ContextLines < 0 || in.ContextLines > maxGrepContext {
		return run.ToolResult{}, storage.ErrInvalid
	}
	var includeParts []string
	includeBasename := false
	if in.Include != "" {
		parts, ok := normalizeGlobPattern(in.Include)
		if !ok {
			return run.ToolResult{}, storage.ErrInvalid
		}
		includeParts = parts
		includeBasename = len(parts) == 1 && parts[0] != "**"
	}

	expr := in.Pattern
	if in.Literal {
		expr = regexp.QuoteMeta(expr)
	}
	caseSensitive := true
	if in.CaseSensitive != nil {
		caseSensitive = *in.CaseSensitive
	}
	if !caseSensitive {
		expr = "(?i)" + expr
	}
	re, err := regexp.Compile(expr)
	if err != nil {
		return run.ToolResult{}, storage.ErrInvalid
	}

	displayPath := in.Path
	if displayPath == "" {
		displayPath = "."
	}

	matches := []GrepMatch{}
	filesSearched := 0
	filesMatched := 0
	skippedFiles := 0
	outputBytes := 0
	truncated := false
	maxOutputCollect := maxGrepOutputBytes
	if f.ToolOutputs != nil {
		maxOutputCollect = maxGrepSpillCollectBytes
	}

	scanFile := func(root *os.Root, entryPath, displayPrefix string, maxFileBytes int64) error {
		fi, err := root.Lstat(entryPath)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() || hasMultipleLinks(fi) {
			return nil
		}
		if fi.Size() > maxFileBytes {
			skippedFiles++
			return nil
		}
		if f.ReadBudget != nil {
			if err := f.ReadBudget(fi.Size()); err != nil {
				return err
			}
		}
		file, err := root.Open(entryPath)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		raw, readErr := io.ReadAll(io.LimitReader(storage.ContextReader{Context: ctx, Reader: file}, maxFileBytes+1))
		file.Close()
		if readErr != nil {
			return readErr
		}
		if int64(len(raw)) > maxFileBytes {
			skippedFiles++
			return nil
		}
		if bytes.IndexByte(raw, 0) >= 0 || !utf8.Valid(raw) {
			skippedFiles++
			return nil
		}
		filesSearched++
		if len(raw) == 0 {
			return nil
		}

		content := string(raw)
		lines := strings.Split(content, "\n")
		if len(lines) > 0 && lines[len(lines)-1] == "" {
			lines = lines[:len(lines)-1]
		}
		matchedInFile := false
		formattedPath := formatSearchResultPath(displayPrefix, entryPath)
		for idx, rawLine := range lines {
			line := strings.TrimSuffix(rawLine, "\r")
			if !re.MatchString(line) {
				continue
			}
			if len(matches) >= limit {
				truncated = true
				return fs.SkipAll
			}
			m := GrepMatch{
				Path: formattedPath,
				Line: idx + 1,
				Text: truncateUTF8Line(line, maxGrepLineBytes),
			}
			entryCost := len(m.Path) + len(m.Text) + 48
			if in.ContextLines > 0 {
				startBefore := max(0, idx-in.ContextLines)
				for b := startBefore; b < idx; b++ {
					sLine := truncateUTF8Line(strings.TrimSuffix(lines[b], "\r"), maxGrepLineBytes)
					m.Before = append(m.Before, sLine)
					entryCost += len(sLine) + 4
				}
				endAfter := min(len(lines), idx+1+in.ContextLines)
				for a := idx + 1; a < endAfter; a++ {
					sLine := truncateUTF8Line(strings.TrimSuffix(lines[a], "\r"), maxGrepLineBytes)
					m.After = append(m.After, sLine)
					entryCost += len(sLine) + 4
				}
			}
			if len(matches) > 0 && outputBytes+entryCost > maxOutputCollect {
				truncated = true
				return fs.SkipAll
			}
			outputBytes += entryCost
			matches = append(matches, m)
			if !matchedInFile {
				matchedInFile = true
				filesMatched++
			}
		}
		return nil
	}

	runSearch := func(root *os.Root, target, displayPrefix string, maxFileBytes int64) error {
		if target != "." {
			if err := checkParents(root, target); err != nil {
				return err
			}
		}
		info, err := root.Lstat(target)
		if err != nil {
			return err
		}
		if !info.IsDir() {
			if !info.Mode().IsRegular() {
				return storage.ErrWorkspace
			}
			if !matchIncludeFilter(includeParts, includeBasename, target) {
				return nil
			}
			scanErr := scanFile(root, target, displayPrefix, maxFileBytes)
			if errors.Is(scanErr, fs.SkipAll) {
				return nil
			}
			return scanErr
		}

		walked := 0
		return fs.WalkDir(root.FS(), target, func(entryPath string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			if entryPath == target {
				return nil
			}
			walked++
			if walked > maxSearchWalkCount {
				truncated = true
				return fs.SkipAll
			}
			if d.Type()&os.ModeSymlink != 0 {
				if d.IsDir() {
					return fs.SkipDir
				}
				return nil
			}
			if !filePath(entryPath) {
				if d.IsDir() {
					return fs.SkipDir
				}
				return nil
			}
			if d.IsDir() {
				return nil
			}
			rel := entryPath
			if target != "." {
				rel = strings.TrimPrefix(entryPath, target+"/")
			}
			if !matchIncludeFilter(includeParts, includeBasename, rel) {
				return nil
			}
			return scanFile(root, entryPath, displayPrefix, maxFileBytes)
		})
	}

	relOut, isOutDir, explicitOut, validOut := splitToolOutputSearchTarget(in.Path)
	if explicitOut {
		if !validOut {
			return run.ToolResult{}, storage.ErrInvalid
		}
		err = f.withToolOutputSearchRoot(ctx, s, relOut, isOutDir, runSearch)
	} else {
		err = f.withSearchRoot(ctx, s, in.Path, func(root *os.Root, target, displayPrefix string) error {
			return runSearch(root, target, displayPrefix, maxGrepFileBytes)
		})
	}
	if err != nil {
		return run.ToolResult{}, err
	}
	payload := map[string]any{
		"path":           displayPath,
		"pattern":        in.Pattern,
		"matches":        matches,
		"count":          len(matches),
		"files_searched": filesSearched,
		"files_matched":  filesMatched,
		"skipped_files":  skippedFiles,
		"truncated":      truncated,
	}
	res := dataResult(payload, "none")
	if f.ToolOutputs != nil && len(res.Data) > f.inlineLimit() && len(matches) > 0 {
		fullBody := formatGrepSpillText(matches)
		if sp, saveErr := f.ToolOutputs.SaveBytes(ctx, s.SpaceID, s.SessionID, in.CallID, "matches", fullBody, truncated); saveErr == nil {
			inlineMatches := trimGrepMatches(matches, f.inlineLimit()-512)
			truncated = true
			payload["matches"] = inlineMatches
			payload["count"] = len(inlineMatches)
			payload["total_matches"] = len(matches)
			payload["truncated"] = true
			res = dataResult(payload, "none")
			res.SpilledOutputs = []run.SpilledOutput{sp}
		}
	}
	res.Complete = !truncated
	res.Truncated = truncated
	return res, nil
}
