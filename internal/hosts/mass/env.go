package mass

import (
	"context"
	"encoding/json"
	"sync"

	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/resource"
	"github.com/imalimin/mass/pkg/harness"
)

// Env bridges pkg/harness.Environment to MASS resource.FileService,
// resource.CommandService (including dynamic MASS_RUN_TOKEN issuance), and
// resource.ToolOutputStore (local cache + async TOS upload / on-demand hydration).
type Env struct {
	Snapshot          run.Snapshot
	Files             *resource.FileService
	Command           *resource.CommandService
	ToolOutputs       *resource.ToolOutputStore
	OnSpill           func(run.SpilledOutput)
	OnWorkspaceMutate func(context.Context) error

	dirtyMu     sync.Mutex
	dirtyMarked bool
}

func (e *Env) markWorkspaceDirty(ctx context.Context) error {
	e.dirtyMu.Lock()
	if e.dirtyMarked {
		e.dirtyMu.Unlock()
		return nil
	}
	e.dirtyMu.Unlock()
	if e.OnWorkspaceMutate != nil {
		if err := e.OnWorkspaceMutate(ctx); err != nil {
			return mapDomainError(err)
		}
	}
	e.dirtyMu.Lock()
	e.dirtyMarked = true
	e.dirtyMu.Unlock()
	return nil
}

func (e *Env) ReadFile(ctx context.Context, req harness.ReadFileReq) (harness.ReadFileResp, error) {
	if e.Files == nil {
		return harness.ReadFileResp{}, harness.ErrUnavailable
	}
	var span *run.Range
	if req.Range != nil {
		span = &run.Range{
			Offset:    req.Range.Offset,
			Length:    req.Range.Length,
			StartLine: req.Range.StartLine,
			EndLine:   req.Range.EndLine,
		}
	}
	res, err := e.Files.Read(ctx, e.Snapshot, resource.ReadFileInput{
		Path:             req.Path,
		Range:            span,
		MaxPreviewBytes:  req.MaxPreviewBytes,
		UnrangedMaxBytes: req.UnrangedMaxBytes,
	})
	if err != nil {
		return harness.ReadFileResp{}, mapDomainError(err)
	}
	var extra map[string]any
	_ = json.Unmarshal(res.Data, &extra)
	out := harness.ReadFileResp{
		Path:            req.Path,
		Complete:        res.Complete,
		Truncated:       res.Truncated,
		Extra:           extra,
		PreloadedImages: runImagesToHarness(res.Images),
	}
	if res.Status == "failed" {
		detail, _ := extra["error_detail"].(string)
		return harness.ReadFileResp{}, harness.ToolFailureDetail(res.Error, res.SideEffect, detail)
	}
	return out, nil
}

func (e *Env) WriteFile(ctx context.Context, req harness.WriteFileReq) (harness.WriteFileResp, error) {
	if e.Files == nil {
		return harness.WriteFileResp{}, harness.ErrUnavailable
	}
	if !resource.IsKnowledgePath(req.Path) {
		if err := e.markWorkspaceDirty(ctx); err != nil {
			return harness.WriteFileResp{}, err
		}
	}
	res, err := e.Files.Write(ctx, e.Snapshot, resource.WriteFileInput{
		Path:      req.Path,
		Content:   req.Content,
		MediaType: req.MediaType,
	})
	if err != nil {
		return harness.WriteFileResp{}, mapDomainError(err)
	}
	var d struct {
		Path        string `json:"path"`
		SHA256      string `json:"sha256"`
		Size        int64  `json:"size"`
		LimitBytes  int64  `json:"limit_bytes"`
		SizeWarning string `json:"size_warning"`
	}
	_ = json.Unmarshal(res.Data, &d)
	return harness.WriteFileResp{
		Path:        d.Path,
		SHA256:      d.SHA256,
		Size:        d.Size,
		LimitBytes:  d.LimitBytes,
		SizeWarning: d.SizeWarning,
	}, nil
}

func (e *Env) EditFile(ctx context.Context, req harness.EditFileReq) (harness.EditFileResp, error) {
	if e.Files == nil {
		return harness.EditFileResp{}, harness.ErrUnavailable
	}
	if !resource.IsKnowledgePath(req.Path) {
		if err := e.markWorkspaceDirty(ctx); err != nil {
			return harness.EditFileResp{}, err
		}
	}
	edits := make([]resource.Edit, len(req.Edits))
	for i, ed := range req.Edits {
		edits[i] = resource.Edit{Old: ed.OldText, New: ed.NewText}
	}
	res, err := e.Files.Edit(ctx, e.Snapshot, resource.EditInput{Path: req.Path, Edits: edits})
	if err != nil {
		return harness.EditFileResp{}, mapDomainError(err)
	}
	var d struct {
		Path         string `json:"path"`
		SHA256       string `json:"sha256"`
		Size         int64  `json:"size"`
		Replacements int    `json:"replacements"`
		LimitBytes   int64  `json:"limit_bytes"`
		SizeWarning  string `json:"size_warning"`
	}
	_ = json.Unmarshal(res.Data, &d)
	if d.Replacements == 0 && len(req.Edits) > 0 {
		d.Replacements = len(req.Edits)
	}
	return harness.EditFileResp{
		Path:         d.Path,
		SHA256:       d.SHA256,
		Size:         d.Size,
		Replacements: d.Replacements,
		LimitBytes:   d.LimitBytes,
		SizeWarning:  d.SizeWarning,
	}, nil
}

func (e *Env) Glob(ctx context.Context, req harness.GlobReq) (harness.GlobResp, error) {
	if e.Files == nil {
		return harness.GlobResp{}, harness.ErrUnavailable
	}
	res, err := e.Files.Glob(ctx, e.Snapshot, resource.GlobInput{
		CallID:  req.CallID,
		Pattern: req.Pattern,
		Path:    req.Path,
		Limit:   req.Limit,
	})
	if err != nil {
		return harness.GlobResp{}, mapDomainError(err)
	}
	var d struct {
		Path       string   `json:"path"`
		Pattern    string   `json:"pattern"`
		Matches    []string `json:"matches"`
		TotalCount int      `json:"total_count"`
		Truncated  bool     `json:"truncated"`
	}
	_ = json.Unmarshal(res.Data, &d)
	return harness.GlobResp{
		Path:           d.Path,
		Pattern:        d.Pattern,
		Matches:        d.Matches,
		TotalCount:     d.TotalCount,
		Truncated:      d.Truncated,
		SpilledOutputs: runSpillsToHarness(res.SpilledOutputs),
	}, nil
}

func (e *Env) Grep(ctx context.Context, req harness.GrepReq) (harness.GrepResp, error) {
	if e.Files == nil {
		return harness.GrepResp{}, harness.ErrUnavailable
	}
	res, err := e.Files.Grep(ctx, e.Snapshot, resource.GrepInput{
		CallID:        req.CallID,
		Pattern:       req.Pattern,
		Path:          req.Path,
		Include:       req.Include,
		CaseSensitive: req.CaseSensitive,
		Literal:       req.Literal,
		ContextLines:  req.ContextLines,
		Limit:         req.Limit,
	})
	if err != nil {
		return harness.GrepResp{}, mapDomainError(err)
	}
	var d struct {
		Path          string               `json:"path"`
		Pattern       string               `json:"pattern"`
		Matches       []resource.GrepMatch `json:"matches"`
		TotalMatches  int                  `json:"total_matches"`
		FilesSearched int                  `json:"files_searched"`
		FilesMatched  int                  `json:"files_matched"`
		SkippedFiles  int                  `json:"skipped_files"`
		Truncated     bool                 `json:"truncated"`
	}
	_ = json.Unmarshal(res.Data, &d)
	matches := make([]harness.GrepMatch, len(d.Matches))
	for i, m := range d.Matches {
		matches[i] = harness.GrepMatch{
			Path:   m.Path,
			Line:   m.Line,
			Text:   m.Text,
			Before: m.Before,
			After:  m.After,
		}
	}
	return harness.GrepResp{
		Path:           d.Path,
		Pattern:        d.Pattern,
		Matches:        matches,
		TotalMatches:   d.TotalMatches,
		FilesSearched:  d.FilesSearched,
		FilesMatched:   d.FilesMatched,
		SkippedFiles:   d.SkippedFiles,
		Truncated:      d.Truncated,
		SpilledOutputs: runSpillsToHarness(res.SpilledOutputs),
	}, nil
}

func (e *Env) Exec(ctx context.Context, req harness.ExecReq) (harness.ExecResp, error) {
	if e.Command == nil {
		return harness.ExecResp{}, harness.ErrUnavailable
	}
	if err := e.markWorkspaceDirty(ctx); err != nil {
		return harness.ExecResp{}, err
	}
	var res run.ToolResult
	var err error
	if req.UseShell {
		res, err = e.Command.RunCall(ctx, e.Snapshot, req.CallID, "sh", []string{"-c", req.Command})
	} else {
		res, err = e.Command.RunCall(ctx, e.Snapshot, req.CallID, req.Command, req.Args)
	}
	var d resource.CommandOutput
	_ = json.Unmarshal(res.Data, &d)
	resp := harness.ExecResp{
		ExitCode:       d.ExitCode,
		Stdout:         d.Stdout,
		Stderr:         d.Stderr,
		DurationMS:     d.Duration,
		Detail:         d.Detail,
		Started:        res.SideEffect == "committed",
		Truncated:      res.Truncated,
		SpilledOutputs: runSpillsToHarness(res.SpilledOutputs),
		ErrorCode:      res.Error,
	}
	if err != nil {
		return resp, mapDomainError(err)
	}
	return resp, nil
}

func (e *Env) SaveSpill(ctx context.Context, req harness.SpillReq) (harness.SpilledOutput, error) {
	if e.ToolOutputs == nil {
		return harness.SpilledOutput{}, harness.ErrSpillUnsupported
	}
	var sp run.SpilledOutput
	var err error
	if req.TempFilePath != "" {
		sp, err = e.ToolOutputs.CommitTempFile(ctx, e.Snapshot.SpaceID, e.Snapshot.SessionID, req.CallID, req.Field, req.TempFilePath, req.WrittenBytes, req.Lines, req.SHA256, req.CaptureTruncated)
	} else {
		sp, err = e.ToolOutputs.SaveBytes(ctx, e.Snapshot.SpaceID, e.Snapshot.SessionID, req.CallID, req.Field, req.Data, req.CaptureTruncated)
	}
	if err != nil {
		return harness.SpilledOutput{}, mapDomainError(err)
	}
	if e.OnSpill != nil {
		e.OnSpill(sp)
	}
	return runSpillToHarness(sp), nil
}

var _ harness.Environment = (*Env)(nil)
