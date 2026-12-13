package builtin

import (
	"context"
	"strings"

	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/domain/storage"
)

type Compactor interface {
	Compact(context.Context, run.Snapshot, run.Call, run.CompactRequest) (run.ToolResult, error)
}

func (h *Handler) compactContext(ctx context.Context, s run.Snapshot, call run.Call, args map[string]any) (run.ToolResult, error) {
	if run.RejectCompact(ctx) {
		return run.ToolResult{}, storage.ErrInvalid
	}
	if h.Compactor == nil {
		return run.ToolResult{}, run.ErrUnavailable
	}
	req := run.CompactRequest{Scope: args["scope"].(string), Summary: strings.TrimSpace(args["summary"].(string)), KeepRecentTurns: 1, KeepRecentSteps: 2}
	if req.Summary == "" {
		return run.ToolResult{}, storage.ErrInvalid
	}
	if n, ok := args["keep_recent_turns"].(float64); ok {
		req.KeepRecentTurns = int(n)
	}
	if n, ok := args["keep_recent_steps"].(float64); ok {
		req.KeepRecentSteps = int(n)
	}
	return h.Compactor.Compact(ctx, s, call, req)
}
