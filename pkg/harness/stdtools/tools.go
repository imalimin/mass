// Package stdtools implements the standard workspace ToolHandlers backed purely
// by core.Environment and core.RunStore (no host-specific sandbox or path assumptions).
package stdtools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"strings"
	"sync"
	"time"

	"github.com/imalimin/mass/pkg/harness/core"
)

// Options tunes output thresholds and command timeouts for standard tools.
type Options struct {
	InlineBytes         int
	StderrReserveBytes  int
	ContextExcerptBytes int
	CommandTimeout      time.Duration
	MaxLogBytes         int
	SpilledRefs         func() []core.SpilledOutput
}

func (o Options) inlineLimit() int {
	if o.InlineBytes > 0 {
		return o.InlineBytes
	}
	return core.DefaultToolInlineBytes
}

func (o Options) readPreviewLimit() int {
	limit := o.ContextExcerptBytes
	if limit <= 0 {
		limit = core.DefaultToolContextExcerptBytes
	}
	if limit > 2048 {
		limit -= 2048
	}
	return limit
}

func (o Options) unrangedReadLimit() int {
	limit := o.readPreviewLimit()
	if limit > core.DefaultUnrangedReadBytes {
		return core.DefaultUnrangedReadBytes
	}
	return limit
}

func (o Options) cmdTimeout() time.Duration {
	if o.CommandTimeout > 0 {
		return o.CommandTimeout
	}
	return 5 * time.Second
}

// All returns the 6 standard workspace tools bound to env and store.
func All(env core.Environment, store core.RunStore, opts Options) []core.ToolHandler {
	return []core.ToolHandler{
		&readFileTool{env: env, store: store, opts: opts},
		&writeFileTool{env: env},
		&editFileTool{env: env},
		&globTool{env: env, opts: opts},
		&grepTool{env: env, opts: opts},
		&runCommandTool{env: env, store: store, opts: opts},
	}
}

func strProp() map[string]any { return map[string]any{"type": "string"} }
func intProp(minVal, maxVal int) map[string]any {
	return map[string]any{"type": "integer", "minimum": minVal, "maximum": maxVal}
}
func objSchema(props map[string]any, required ...string) json.RawMessage {
	if required == nil {
		required = []string{}
	}
	raw, _ := json.Marshal(map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties":           props,
		"required":             required,
	})
	return raw
}

func pathProp() map[string]any {
	return map[string]any{"type": "string", "minLength": 1, "maxLength": 1024}
}

func dataResult(v any, effect string) core.ToolResult {
	raw, _ := json.Marshal(v)
	return core.ToolResult{
		Status:     "completed",
		Data:       raw,
		SideEffect: effect,
		Complete:   true,
	}
}

// --- read_file ---

const minReadDedupBytes = 1024

type readDedupKey struct {
	runID          string
	subagentID     string
	summaryThrough int64
	path           string
	rangeKey       string
}

type readDedupEntry struct {
	sha256    string
	size      int64
	complete  bool
	truncated bool
}

type readFileTool struct {
	env    core.Environment
	store  core.RunStore
	opts   Options
	seenMu sync.Mutex
	seen   map[readDedupKey]readDedupEntry
}

func canonicalRangeKey(span *core.Range) string {
	if span == nil {
		return "unranged"
	}
	if span.StartLine != nil && span.EndLine != nil {
		return fmt.Sprintf("lines:%d-%d", *span.StartLine, *span.EndLine)
	}
	if span.Offset != nil && span.Length != nil {
		return fmt.Sprintf("bytes:%d+%d", *span.Offset, *span.Length)
	}
	return "custom"
}

func extractInt64Field(m map[string]any, key string) (int64, bool) {
	v, ok := m[key]
	if !ok || v == nil {
		return 0, false
	}
	switch n := v.(type) {
	case int:
		return int64(n), true
	case int64:
		return n, true
	case float64:
		return int64(n), true
	default:
		return 0, false
	}
}

func (t *readFileTool) Spec() core.ToolSpec {
	ranges := map[string]any{"oneOf": []any{
		map[string]any{
			"type": "object", "additionalProperties": false,
			"properties": map[string]any{"offset": intProp(0, 1<<30), "length": intProp(1, 65536)},
			"required":   []string{"offset", "length"},
		},
		map[string]any{
			"type": "object", "additionalProperties": false,
			"properties": map[string]any{"start_line": intProp(1, 10000000), "end_line": intProp(1, 10000000)},
			"required":   []string{"start_line", "end_line"},
		},
	}}
	return core.ToolSpec{
		Name:        core.ReadFileTool,
		Version:     "1",
		Description: "Read a file, read-only bound skill file ($MASS_SKILLS_DIR/<skill>/<path>), or spilled tool output ($MASS_SESSION_DIR/tool-outputs/<file>), returning content and SHA-256. Supported image files (JPEG, PNG, WebP, GIF) are returned for visual inspection when range is omitted. Optional byte or line range.",
		Schema: objSchema(map[string]any{
			"path":  pathProp(),
			"range": ranges,
		}, "path"),
		Capabilities: core.ToolCapabilities{ReadOnly: true, SubagentAllowed: true},
	}
}

func (t *readFileTool) Execute(ctx context.Context, _ core.ToolCall, args map[string]any) (core.ToolResult, error) {
	if t.env == nil {
		return core.ToolResult{}, core.ErrUnavailable
	}
	p, _ := args["path"].(string)
	var span *core.Range
	if m, ok := args["range"].(map[string]any); ok {
		span = &core.Range{}
		if n, ok := m["offset"].(float64); ok {
			v := int64(n)
			span.Offset = &v
		}
		if n, ok := m["length"].(float64); ok {
			v := int64(n)
			span.Length = &v
		}
		if n, ok := m["start_line"].(float64); ok {
			v := int(n)
			span.StartLine = &v
		}
		if n, ok := m["end_line"].(float64); ok {
			v := int(n)
			span.EndLine = &v
		}
	}
	resp, err := t.env.ReadFile(ctx, core.ReadFileReq{
		Path:             p,
		Range:            span,
		MaxPreviewBytes:  t.opts.readPreviewLimit(),
		UnrangedMaxBytes: t.opts.unrangedReadLimit(),
	})
	if err != nil {
		return core.ToolResult{}, err
	}
	if resp.IsImage {
		return t.handleImage(ctx, resp)
	}
	view := resp.Extra
	if view == nil {
		view = map[string]any{
			"path":      resp.Path,
			"content":   resp.Content,
			"sha256":    resp.SHA256,
			"size":      resp.Size,
			"complete":  resp.Complete,
			"truncated": resp.Truncated,
		}
		if resp.TotalLines > 0 {
			view["total_lines"] = resp.TotalLines
		}
		if resp.StartLine > 0 {
			view["start_line"] = resp.StartLine
			view["end_line"] = resp.EndLine
		}
		if resp.Length > 0 {
			view["offset"] = resp.Offset
			view["length"] = resp.Length
		}
		if len(resp.Outline) > 0 {
			view["outline"] = resp.Outline
			if resp.OutlineTruncated {
				view["outline_truncated"] = true
			}
		}
	}
	if len(resp.PreloadedImages) == 0 {
		sha, _ := view["sha256"].(string)
		contentStr, _ := view["content"].(string)
		sizeVal, _ := extractInt64Field(view, "size")
		if sha != "" && len(contentStr) >= minReadDedupBytes {
			scope, _ := core.ToolExecScopeFromContext(ctx)
			dedupPath, _ := view["path"].(string)
			if dedupPath == "" {
				dedupPath = p
			}
			key := readDedupKey{
				runID:          scope.RunID,
				subagentID:     scope.SubagentID,
				summaryThrough: scope.SummaryThrough,
				path:           dedupPath,
				rangeKey:       canonicalRangeKey(span),
			}
			cur := readDedupEntry{
				sha256:    sha,
				size:      sizeVal,
				complete:  resp.Complete,
				truncated: resp.Truncated,
			}
			t.seenMu.Lock()
			if t.seen == nil {
				t.seen = map[readDedupKey]readDedupEntry{}
			}
			prev, alreadySeen := t.seen[key]
			dup := alreadySeen && prev == cur
			if !dup {
				t.seen[key] = cur
			}
			t.seenMu.Unlock()
			if dup {
				compact := map[string]any{
					"path":         dedupPath,
					"sha256":       sha,
					"size":         sizeVal,
					"complete":     resp.Complete,
					"truncated":    resp.Truncated,
					"unchanged":    true,
					"deduplicated": true,
					"note":         "Identical content (matching sha256) was already returned earlier in this run and remains in your current context; reuse that earlier output or pass a different range.",
				}
				for _, field := range []string{"total_lines", "start_line", "end_line", "offset", "length", "next_offset"} {
					if v, ok := view[field]; ok {
						compact[field] = v
					}
				}
				res := dataResult(compact, "none")
				res.Complete = resp.Complete
				res.Truncated = resp.Truncated
				return res, nil
			}
		}
	}
	if span == nil && resp.Truncated {
		if _, hasTip := view["tip"]; !hasTip {
			if _, hasOutline := view["outline"]; hasOutline {
				view["tip"] = "File truncated to preview. Use outline line numbers with read_file(range={start_line, end_line}) or grep to read specific sections."
			} else {
				view["tip"] = "File truncated to preview. Use grep or read_file(range={start_line, end_line}) to inspect specific sections."
			}
		}
	}
	res := dataResult(view, "none")
	res.Complete = resp.Complete
	res.Truncated = resp.Truncated
	if len(resp.PreloadedImages) > 0 {
		res.Images = resp.PreloadedImages
	}
	return res, nil
}

func (t *readFileTool) handleImage(ctx context.Context, resp core.ReadFileResp) (core.ToolResult, error) {
	if int64(len(resp.RawImageData)) > core.MaxImageUploadBytes {
		errData, _ := json.Marshal(map[string]any{
			"path":         resp.Path,
			"size":         len(resp.RawImageData),
			"max_bytes":    core.MaxImageUploadBytes,
			"error_detail": fmt.Sprintf("Image %q is %d bytes, exceeding the %d-byte limit.", resp.Path, len(resp.RawImageData), core.MaxImageUploadBytes),
		})
		return core.ToolResult{
			Status:     "failed",
			Error:      "image_too_large",
			SideEffect: "none",
			Complete:   true,
			Data:       errData,
		}, nil
	}
	expected := resp.ImageMedia
	if expected == "" {
		expected, _ = core.SniffImageMediaType(resp.RawImageData)
	}
	prepared, media, ext, w, h, err := core.PrepareImage(resp.RawImageData, expected)
	if err != nil {
		errData, _ := json.Marshal(map[string]any{
			"path":         resp.Path,
			"error_detail": fmt.Sprintf("Failed to decode image %q: %v", resp.Path, err),
		})
		return core.ToolResult{
			Status:     "failed",
			Error:      "invalid_image",
			SideEffect: "none",
			Complete:   true,
			Data:       errData,
		}, nil
	}
	if t.store == nil {
		return core.ToolResult{}, core.ErrUnavailable
	}
	ref, err := t.store.PutBlob(ctx, core.BlobMeta{
		Kind:      "image",
		Name:      resp.Path,
		MediaType: media,
		Ext:       ext,
	}, prepared)
	if err != nil {
		return core.ToolResult{}, err
	}
	img := core.ImagePart{
		Name:      resp.Path,
		MediaType: media,
		Path:      ref.Path,
		Size:      ref.Size,
		Width:     w,
		Height:    h,
		Ref:       ref,
	}
	view := map[string]any{
		"path":           resp.Path,
		"media_type":     media,
		"width":          w,
		"height":         h,
		"size":           ref.Size,
		"sha256":         ref.SHA256,
		"complete":       true,
		"image_attached": true,
	}
	res := dataResult(view, "none")
	res.Images = []core.ImagePart{img}
	return res, nil
}

// --- write_file ---

type writeFileTool struct{ env core.Environment }

func (t *writeFileTool) Spec() core.ToolSpec {
	return core.ToolSpec{
		Name:        core.WriteFileTool,
		Version:     "1",
		Description: "Create or overwrite a UTF-8 file, creating parent directories automatically. Keep each write_file call concise (roughly under ~250 lines / ~12 KB) to avoid hitting model output token limits; for larger files, split into smaller modules or write a clean skeleton with write_file and populate sections incrementally with edit_file.",
		Schema: objSchema(map[string]any{
			"path":    pathProp(),
			"content": map[string]any{"type": "string", "maxLength": 1048576},
		}, "path", "content"),
		Capabilities: core.ToolCapabilities{SubagentAllowed: true},
	}
}

func (t *writeFileTool) Execute(ctx context.Context, _ core.ToolCall, args map[string]any) (core.ToolResult, error) {
	if t.env == nil {
		return core.ToolResult{}, core.ErrUnavailable
	}
	p, _ := args["path"].(string)
	content, _ := args["content"].(string)
	resp, err := t.env.WriteFile(ctx, core.WriteFileReq{Path: p, Content: content})
	if err != nil {
		return core.ToolResult{}, err
	}
	view := map[string]any{
		"path":   resp.Path,
		"sha256": resp.SHA256,
		"size":   resp.Size,
	}
	if resp.LimitBytes > 0 {
		view["limit_bytes"] = resp.LimitBytes
	}
	if resp.SizeWarning != "" {
		view["size_warning"] = resp.SizeWarning
	}
	return dataResult(view, "committed"), nil
}

// --- edit_file ---

type editFileTool struct{ env core.Environment }

func (t *editFileTool) Spec() core.ToolSpec {
	return core.ToolSpec{
		Name:        core.EditFileTool,
		Version:     "1",
		Description: "Apply exact, unique, non-overlapping UTF-8 text replacements to an existing file.",
		Schema: objSchema(map[string]any{
			"path": pathProp(),
			"edits": map[string]any{
				"type": "array", "minItems": 1, "maxItems": 100,
				"items": map[string]any{
					"type": "object", "additionalProperties": false,
					"properties": map[string]any{
						"old_text": map[string]any{"type": "string", "minLength": 1, "maxLength": 1048576},
						"new_text": map[string]any{"type": "string", "maxLength": 1048576},
					},
					"required": []string{"old_text", "new_text"},
				},
			},
		}, "path", "edits"),
		Capabilities: core.ToolCapabilities{SubagentAllowed: true},
	}
}

func (t *editFileTool) Execute(ctx context.Context, _ core.ToolCall, args map[string]any) (core.ToolResult, error) {
	if t.env == nil {
		return core.ToolResult{}, core.ErrUnavailable
	}
	p, _ := args["path"].(string)
	rawEdits, _ := args["edits"].([]any)
	edits := make([]core.EditSpec, 0, len(rawEdits))
	for _, raw := range rawEdits {
		m, _ := raw.(map[string]any)
		oldText, _ := m["old_text"].(string)
		newText, _ := m["new_text"].(string)
		edits = append(edits, core.EditSpec{OldText: oldText, NewText: newText})
	}
	resp, err := t.env.EditFile(ctx, core.EditFileReq{Path: p, Edits: edits})
	if err != nil {
		return core.ToolResult{}, err
	}
	view := map[string]any{
		"path":         resp.Path,
		"sha256":       resp.SHA256,
		"size":         resp.Size,
		"replacements": resp.Replacements,
	}
	if resp.LimitBytes > 0 {
		view["limit_bytes"] = resp.LimitBytes
	}
	if resp.SizeWarning != "" {
		view["size_warning"] = resp.SizeWarning
	}
	return dataResult(view, "committed"), nil
}

// --- glob ---

type globTool struct {
	env  core.Environment
	opts Options
}

func (t *globTool) Spec() core.ToolSpec {
	return core.ToolSpec{
		Name:        core.GlobTool,
		Version:     "1",
		Description: "Find files matching a glob pattern (supports *, ?, [...], and recursive **) in the workspace or a read-only bound skill directory ($MASS_SKILLS_DIR/<skill>).",
		Schema: objSchema(map[string]any{
			"pattern": map[string]any{"type": "string", "minLength": 1, "maxLength": 512},
			"path":    pathProp(),
			"limit":   intProp(1, 500),
		}, "pattern"),
		Capabilities: core.ToolCapabilities{ReadOnly: true, SubagentAllowed: true},
	}
}

func (t *globTool) Execute(ctx context.Context, call core.ToolCall, args map[string]any) (core.ToolResult, error) {
	if t.env == nil {
		return core.ToolResult{}, core.ErrUnavailable
	}
	pattern, _ := args["pattern"].(string)
	p, _ := args["path"].(string)
	limit := 0
	if n, ok := args["limit"].(float64); ok {
		limit = int(n)
	}
	resp, err := t.env.Glob(ctx, core.GlobReq{CallID: call.ID, Pattern: pattern, Path: p, Limit: limit})
	if err != nil {
		return core.ToolResult{}, err
	}
	matches := resp.Matches
	if matches == nil {
		matches = []string{}
	}
	payload := map[string]any{
		"path":      resp.Path,
		"pattern":   resp.Pattern,
		"matches":   matches,
		"count":     len(matches),
		"truncated": resp.Truncated,
	}
	if resp.TotalCount > len(matches) {
		payload["total_count"] = resp.TotalCount
	}
	res := dataResult(payload, "none")
	spilled := resp.SpilledOutputs
	if len(spilled) == 0 && len(res.Data) > t.opts.inlineLimit() && len(matches) > 0 {
		fullBody := []byte(strings.Join(matches, "\n") + "\n")
		if sp, saveErr := t.env.SaveSpill(ctx, core.SpillReq{
			CallID:           call.ID,
			Field:            "matches",
			Data:             fullBody,
			CaptureTruncated: resp.Truncated,
		}); saveErr == nil {
			spilled = []core.SpilledOutput{sp}
		}
		trimmed := trimStrings(matches, max(256, t.opts.inlineLimit()-512))
		resp.Truncated = true
		payload["matches"] = trimmed
		payload["count"] = len(trimmed)
		payload["total_count"] = len(matches)
		payload["truncated"] = true
		res = dataResult(payload, "none")
	}
	res.SpilledOutputs = spilled
	res.Complete = !resp.Truncated
	res.Truncated = resp.Truncated
	return res, nil
}

func trimStrings(items []string, budget int) []string {
	out := make([]string, 0, len(items))
	used := 0
	for _, s := range items {
		cost := len(s) + 4
		if len(out) > 0 && used+cost > budget {
			break
		}
		out = append(out, s)
		used += cost
	}
	return out
}

// --- grep ---

type grepTool struct {
	env  core.Environment
	opts Options
}

func (t *grepTool) Spec() core.ToolSpec {
	return core.ToolSpec{
		Name:        core.GrepTool,
		Version:     "1",
		Description: "Search UTF-8 file contents by regular expression (RE2) or literal text in the workspace, a read-only bound skill ($MASS_SKILLS_DIR/<skill>), or spilled tool outputs ($MASS_SESSION_DIR/tool-outputs/<file>), returning matching file paths, line numbers, and lines.",
		Schema: objSchema(map[string]any{
			"pattern":        map[string]any{"type": "string", "minLength": 1, "maxLength": 512},
			"path":           pathProp(),
			"include":        map[string]any{"type": "string", "minLength": 1, "maxLength": 256},
			"case_sensitive": map[string]any{"type": "boolean"},
			"literal":        map[string]any{"type": "boolean"},
			"context_lines":  intProp(0, 5),
			"limit":          intProp(1, 500),
		}, "pattern"),
		Capabilities: core.ToolCapabilities{ReadOnly: true, SubagentAllowed: true},
	}
}

func (t *grepTool) Execute(ctx context.Context, call core.ToolCall, args map[string]any) (core.ToolResult, error) {
	if t.env == nil {
		return core.ToolResult{}, core.ErrUnavailable
	}
	pattern, _ := args["pattern"].(string)
	p, _ := args["path"].(string)
	inc, _ := args["include"].(string)
	var cs *bool
	if b, ok := args["case_sensitive"].(bool); ok {
		cs = &b
	}
	literal, _ := args["literal"].(bool)
	ctxLines := 0
	if n, ok := args["context_lines"].(float64); ok {
		ctxLines = int(n)
	}
	limit := 0
	if n, ok := args["limit"].(float64); ok {
		limit = int(n)
	}
	resp, err := t.env.Grep(ctx, core.GrepReq{
		CallID:        call.ID,
		Pattern:       pattern,
		Path:          p,
		Include:       inc,
		CaseSensitive: cs,
		Literal:       literal,
		ContextLines:  ctxLines,
		Limit:         limit,
	})
	if err != nil {
		return core.ToolResult{}, err
	}
	matches := resp.Matches
	if matches == nil {
		matches = []core.GrepMatch{}
	}
	payload := map[string]any{
		"path":           resp.Path,
		"pattern":        resp.Pattern,
		"matches":        matches,
		"count":          len(matches),
		"files_searched": resp.FilesSearched,
		"files_matched":  resp.FilesMatched,
		"skipped_files":  resp.SkippedFiles,
		"truncated":      resp.Truncated,
	}
	if resp.TotalMatches > len(matches) {
		payload["total_matches"] = resp.TotalMatches
	}
	res := dataResult(payload, "none")
	spilled := resp.SpilledOutputs
	if len(spilled) == 0 && len(res.Data) > t.opts.inlineLimit() && len(matches) > 0 {
		fullBody := formatGrepSpillText(matches)
		if sp, saveErr := t.env.SaveSpill(ctx, core.SpillReq{
			CallID:           call.ID,
			Field:            "matches",
			Data:             fullBody,
			CaptureTruncated: resp.Truncated,
		}); saveErr == nil {
			spilled = []core.SpilledOutput{sp}
		}
		trimmed := trimGrepMatches(matches, max(512, t.opts.inlineLimit()-512))
		resp.Truncated = true
		payload["matches"] = trimmed
		payload["count"] = len(trimmed)
		payload["total_matches"] = len(matches)
		payload["truncated"] = true
		res = dataResult(payload, "none")
	}
	res.SpilledOutputs = spilled
	res.Complete = !resp.Truncated
	res.Truncated = resp.Truncated
	return res, nil
}

func formatGrepSpillText(matches []core.GrepMatch) []byte {
	var b strings.Builder
	for _, m := range matches {
		for i, before := range m.Before {
			fmt.Fprintf(&b, "%s-%d-%s\n", m.Path, m.Line-len(m.Before)+i, before)
		}
		fmt.Fprintf(&b, "%s:%d:%s\n", m.Path, m.Line, m.Text)
		for i, after := range m.After {
			fmt.Fprintf(&b, "%s-%d-%s\n", m.Path, m.Line+1+i, after)
		}
	}
	return []byte(b.String())
}

func trimGrepMatches(matches []core.GrepMatch, budget int) []core.GrepMatch {
	out := make([]core.GrepMatch, 0, len(matches))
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

// --- run_command ---

type runCommandTool struct {
	env   core.Environment
	store core.RunStore
	opts  Options
}

func (t *runCommandTool) Spec() core.ToolSpec {
	return core.ToolSpec{
		Name:        core.CommandTool,
		Version:     "1",
		Description: "Run a command in the execution environment. By default command is executed as a shell script via sh -c (supporting pipes, redirects, &&, globs, CLI tools, read-only bound skills under $MASS_SKILLS_DIR, and read-only spilled tool outputs under $MASS_SESSION_DIR/tool-outputs). Optionally pass args to execute an installed binary from PATH directly without a shell. Use image_output for a new workspace image written by the command to include it in the tool result.",
		Schema: objSchema(map[string]any{
			"command":      map[string]any{"type": "string", "minLength": 1, "maxLength": 65536},
			"args":         map[string]any{"type": "array", "items": strProp()},
			"image_output": pathProp(),
		}, "command"),
		Capabilities: core.ToolCapabilities{SubagentAllowed: true},
	}
}

func (t *runCommandTool) Execute(ctx context.Context, call core.ToolCall, args map[string]any) (core.ToolResult, error) {
	if t.env == nil {
		return core.ToolResult{}, core.ErrUnavailable
	}
	cmd, _ := args["command"].(string)
	req := core.ExecReq{
		CallID:      call.ID,
		Command:     cmd,
		UseShell:    true,
		Timeout:     t.opts.cmdTimeout(),
		InlineBytes: t.opts.inlineLimit(),
		MaxLogBytes: t.opts.MaxLogBytes,
	}
	if t.opts.SpilledRefs != nil {
		req.SpilledRefs = t.opts.SpilledRefs()
	}
	if rawArgs, hasArgs := args["args"]; hasArgs && rawArgs != nil {
		if strings.Contains(cmd, "/") {
			return core.ToolResult{}, core.ErrInvalid
		}
		values, ok := rawArgs.([]any)
		if !ok {
			return core.ToolResult{}, core.ErrInvalid
		}
		argv := make([]string, len(values))
		for i, v := range values {
			s, ok := v.(string)
			if !ok {
				return core.ToolResult{}, core.ErrInvalid
			}
			argv[i] = s
		}
		req.UseShell = false
		req.Args = argv
	}

	imageOutput, _ := args["image_output"].(string)
	if imageOutput != "" {
		if !fs.ValidPath(imageOutput) || imageOutput == "." ||
			strings.HasPrefix(imageOutput, "$") || strings.ContainsAny(imageOutput, "\\\r\n\x00") {
			return core.ToolResult{}, core.ErrInvalid
		}
		offset, length := int64(0), int64(1)
		_, err := t.env.ReadFile(ctx, core.ReadFileReq{
			Path: imageOutput, Range: &core.Range{Offset: &offset, Length: &length},
		})
		if err == nil {
			return core.ToolResult{}, core.ToolFailureDetail("image_output_exists", "none", "Choose a new image output path before running the command.")
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return core.ToolResult{}, err
		}
	}
	resp, err := t.env.Exec(ctx, req)
	if err != nil && ctx.Err() != nil {
		if cause := context.Cause(ctx); cause != nil {
			return core.ToolResult{}, cause
		}
		return core.ToolResult{}, ctx.Err()
	}

	effect := "none"
	if resp.Started {
		effect = "committed"
	}
	code := resp.ErrorCode
	if code == "" {
		switch {
		case errors.Is(err, context.DeadlineExceeded):
			code = "command_timeout"
		case errors.Is(err, context.Canceled):
			code = "command_cancelled"
		case resp.ExitCode != nil && *resp.ExitCode != 0:
			code = "command_exit"
		case err != nil:
			code = "command_failed"
		}
	}
	if err != nil && resp.Detail == "" {
		resp.Detail = err.Error()
	}

	spilled := resp.SpilledOutputs
	inline := t.opts.inlineLimit()
	if len(spilled) == 0 && len(resp.Stdout)+len(resp.Stderr) > inline {
		reserve := t.opts.StderrReserveBytes
		if reserve <= 0 {
			reserve = core.DefaultToolStderrReserveBytes
		}
		outBudget, errBudget := splitBudgets(len(resp.Stdout), len(resp.Stderr), inline, reserve)
		if len(resp.Stdout) > outBudget {
			if sp, saveErr := t.env.SaveSpill(ctx, core.SpillReq{CallID: call.ID, Field: "stdout", Data: []byte(resp.Stdout)}); saveErr == nil {
				spilled = append(spilled, sp)
				marker := fmt.Sprintf("\n... [truncated stdout: %d bytes omitted; full output saved to $%s/%s] ...\n", len(resp.Stdout)-outBudget, core.SessionDirEnv, sp.Path)
				resp.Stdout = core.FormatHeadTailPreview(resp.Stdout, outBudget, 30, marker)
			} else {
				resp.Stdout = core.FormatHeadTailPreview(resp.Stdout, outBudget, 30, "")
			}
			resp.Truncated = true
		}
		if len(resp.Stderr) > errBudget {
			if sp, saveErr := t.env.SaveSpill(ctx, core.SpillReq{CallID: call.ID, Field: "stderr", Data: []byte(resp.Stderr)}); saveErr == nil {
				spilled = append(spilled, sp)
				marker := fmt.Sprintf("\n... [truncated stderr: %d bytes omitted; full output saved to $%s/%s] ...\n", len(resp.Stderr)-errBudget, core.SessionDirEnv, sp.Path)
				resp.Stderr = core.FormatHeadTailPreview(resp.Stderr, errBudget, 30, marker)
			} else {
				resp.Stderr = core.FormatHeadTailPreview(resp.Stderr, errBudget, 30, "")
			}
			resp.Truncated = true
		}
	}

	payload := map[string]any{
		"exit_code":   resp.ExitCode,
		"stdout":      resp.Stdout,
		"stderr":      resp.Stderr,
		"duration_ms": resp.DurationMS,
	}
	if resp.Detail != "" {
		payload["error_detail"] = resp.Detail
	}
	var images []core.ImagePart
	if imageOutput != "" && code == "" && resp.ExitCode != nil && *resp.ExitCode == 0 {
		reader := readFileTool{env: t.env, store: t.store, opts: t.opts}
		imageResult, imageErr := reader.Execute(ctx, call, map[string]any{"path": imageOutput})
		if imageErr != nil || len(imageResult.Images) == 0 {
			payload["image_output_error"] = "Command completed but no image could be attached from " + imageOutput + "."
		} else {
			images = imageResult.Images
		}
	}
	res := dataResult(payload, effect)
	res.Complete = !resp.Truncated
	res.Truncated = resp.Truncated
	res.SpilledOutputs = spilled
	res.Images = images
	if code != "" {
		res.Status = "failed"
		res.Error = code
	}
	return res, nil
}

func splitBudgets(stdoutLen, stderrLen, total, reserve int) (int, int) {
	if total <= 0 {
		return 0, 0
	}
	if stderrLen == 0 {
		return total, 0
	}
	if stdoutLen == 0 {
		return 0, total
	}
	if reserve > total {
		reserve = total
	}
	if stderrLen <= reserve {
		return total - stderrLen, stderrLen
	}
	outTarget := total - reserve
	if stdoutLen <= outTarget {
		return stdoutLen, total - stdoutLen
	}
	return outTarget, reserve
}
