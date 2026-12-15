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
				"type":        "string",
				"enum":        []string{core.CompactOlderTurns, core.CompactRecentSteps, core.CompactAllPrior},
				"description": "Prefix of conversation history before this step to replace with the summary.",
			},
			"keep_recent_turns": map[string]any{
				"type": "integer", "minimum": 1, "maximum": 50,
				"description": "Used when scope='older_turns'. Number of most recent user turns to keep verbatim (default 1).",
			},
			"keep_recent_steps": map[string]any{
				"type": "integer", "minimum": 0, "maximum": 100,
				"description": "Used when scope='up_to_recent_steps'. Number of most recent completed steps to keep verbatim (default 2; 0 equals 'all_prior').",
			},
			"summary": map[string]any{
				"type": "string", "minLength": 1, "maxLength": 65536,
				"description": "Concise Markdown summary covering ONLY the compacted range (preserve primary intent, files/code changes, errors/fixes, pending jobs, critical context, and visual context).",
			},
		},
		"required": []string{"scope", "summary"},
	})
	return core.ToolSpec{
		Name:         core.CompactContextTool,
		Version:      "1",
		Description:  "Replace a prefix of history before this step with your summary. Call compact_context alone in its own step (at most once per step, not batched with other tool calls). The summary takes effect on the next step.",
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
