package resource

import (
	"context"
	"encoding/json"
	"errors"
	"io"

	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/domain/storage"
	"github.com/imalimin/mass/pkg/harness/core"
)

const PreviewBytes = core.DefaultPreviewBytes

func toCoreRange(r *run.Range) *core.Range {
	if r == nil {
		return nil
	}
	return &core.Range{
		Offset:    r.Offset,
		Length:    r.Length,
		StartLine: r.StartLine,
		EndLine:   r.EndLine,
	}
}

func mapRangeError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, core.ErrInvalid):
		return storage.ErrInvalid
	case errors.Is(err, core.ErrConflict):
		return storage.ErrConflict
	default:
		return err
	}
}

// rangeDataFromReader streams src in bounded 32 KiB chunks to compute SHA-256,
// UTF-8 validity, line count, and the requested byte/line slice (at most
// PreviewBytes) without loading the entire file into the Go heap.
func rangeDataFromReader(ctx context.Context, src io.Reader, size int64, r *run.Range, defaultLimit int64) (map[string]any, error) {
	return rangeDataFromReaderOpts(ctx, src, size, r, defaultLimit, false)
}

func rangeDataFromReaderOpts(ctx context.Context, src io.Reader, size int64, r *run.Range, defaultLimit int64, includeMarkdownOutline bool) (map[string]any, error) {
	res, err := core.ReadRangeFromReader(ctx, src, size, toCoreRange(r), core.RangeOptions{
		DefaultLimit:           defaultLimit,
		MaxPreviewBytes:        PreviewBytes,
		MaxLineSpan:            core.DefaultMaxLineSpan,
		RequireExactSize:       true,
		IncludeMarkdownOutline: includeMarkdownOutline,
	})
	if err != nil {
		return nil, mapRangeError(err)
	}
	return res.ToMap(), nil
}

// Ranges describe complete source bytes; a bounded view never masquerades as the full source.
func rangeData(raw []byte, r *run.Range) (map[string]any, error) {
	return rangeDataWithLimit(raw, r, PreviewBytes)
}

func rangeDataWithLimit(raw []byte, r *run.Range, defaultLimit int64) (map[string]any, error) {
	res, err := core.ReadRangeBytes(raw, toCoreRange(r), core.RangeOptions{
		DefaultLimit:    defaultLimit,
		MaxPreviewBytes: PreviewBytes,
		MaxLineSpan:     core.DefaultMaxLineSpan,
	})
	if err != nil {
		return nil, mapRangeError(err)
	}
	return res.ToMap(), nil
}

func dataResult(data any, effect string, refs ...storage.Ref) run.ToolResult {
	raw, _ := json.Marshal(data)
	if refs == nil {
		refs = []storage.Ref{}
	}
	return run.ToolResult{Status: "completed", Data: raw, SideEffect: effect, Complete: true, SourceRefs: refs}
}
