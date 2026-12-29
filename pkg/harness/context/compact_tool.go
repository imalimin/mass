package context

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/imalimin/mass/pkg/harness/core"
)

// NewCompactTool creates the built-in compact_context ToolHandler backed by planner.
func NewCompactTool(planner *Planner) core.ToolHandler {
	return &compactTool{planner: planner}
}

type compactTool struct {
	planner *Planner
}

func (t *compactTool) Spec() core.ToolSpec {
	schema, _ := json.Marshal(map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties": map[string]any{
			"scope": map[string]any{
				"type": "string",
				"enum": []string{core.CompactOlderTurns, core.CompactRecentSteps, core.CompactAllPrior},
			},
			"keep_recent_turns": map[string]any{
				"type": "integer", "minimum": 1, "maximum": 50,
				"description": "For older_turns (default 1).",
			},
			"keep_recent_steps": map[string]any{
				"type": "integer", "minimum": 0, "maximum": 100,
				"description": "For up_to_recent_steps (default 2; 0=all_prior).",
			},
			"summary": map[string]any{
				"type": "string", "minLength": 1, "maxLength": 65536,
				"description": "Concise Markdown summary of ONLY the compacted range (intent, changes, errors, pending work).",
			},
		},
		"required": []string{"scope", "summary"},
	})
	return core.ToolSpec{
		Name:         core.CompactContextTool,
		Version:      "1",
		Description:  "Replace prior history prefix with a summary (call alone in its own step; takes effect next step).",
		Schema:       schema,
		Capabilities: core.ToolCapabilities{ReadOnly: true, SubagentAllowed: true},
	}
}

func (t *compactTool) Execute(ctx context.Context, call core.ToolCall, args map[string]any) (core.ToolResult, error) {
	if core.RejectCompact(ctx) {
		return core.ToolResult{}, core.ErrInvalid
	}
	if t.planner == nil {
		return core.ToolResult{}, core.ErrUnavailable
	}
	scope, _ := args["scope"].(string)
	summary, _ := args["summary"].(string)
	req := core.CompactRequest{
		Scope:           scope,
		Summary:         strings.TrimSpace(summary),
		KeepRecentTurns: 1,
		KeepRecentSteps: 2,
	}
	if req.Summary == "" {
		return core.ToolResult{}, core.ErrInvalid
	}
	if n, ok := args["keep_recent_turns"].(float64); ok {
		req.KeepRecentTurns = int(n)
	}
	if n, ok := args["keep_recent_steps"].(float64); ok {
		req.KeepRecentSteps = int(n)
	}
	return t.planner.Compact(ctx, call, req)
}
