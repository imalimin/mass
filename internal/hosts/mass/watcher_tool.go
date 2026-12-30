package mass

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/pkg/harness"
)

// CompanionWatcherService manages Stage 4 0-token http_json watchers and
// passive webhook endpoints for a companion_primary session.
type CompanionWatcherService interface {
	ListWatchers(ctx context.Context, snap run.Snapshot) ([]run.CompanionWatcher, error)
	UpsertWatcher(ctx context.Context, snap run.Snapshot, in run.CompanionWatcherUpsertInput) (run.CompanionWatcher, error)
	DeleteWatcher(ctx context.Context, snap run.Snapshot, watcherID string) error
	ListWebhooks(ctx context.Context, snap run.Snapshot) ([]run.CompanionWebhook, error)
	CreateWebhook(ctx context.Context, snap run.Snapshot, in run.CompanionWebhookCreateInput) (run.CompanionWebhook, error)
	DeleteWebhook(ctx context.Context, snap run.Snapshot, webhookID string) error
}

type watcherTool struct {
	service  CompanionWatcherService
	snapshot run.Snapshot
}

func (t *watcherTool) Spec() harness.ToolSpec {
	return harness.ToolSpec{
		Name:        run.WatcherTool,
		Version:     "1",
		Description: "Manage 0-token HTTP JSON poll watchers (list/upsert/delete; upsert runs live preflight) and passive webhooks (webhook_list/webhook_create/webhook_delete).",
		Schema: objSchema(map[string]any{
			"action": map[string]any{
				"type": "string",
				"enum": []string{"list", "upsert", "delete", "webhook_list", "webhook_create", "webhook_delete"},
			},
			"watcher_id": map[string]any{
				"type":        "string",
				"pattern":     "^[a-z2-7]{16}$",
				"description": "Update target (upsert) or required for delete.",
			},
			"webhook_id": map[string]any{
				"type":        "string",
				"pattern":     "^[a-z2-7]{16}$",
				"description": "Required for webhook_delete.",
			},
			"name": map[string]any{
				"type":      "string",
				"minLength": 1,
				"maxLength": 100,
			},
			"interval_seconds": map[string]any{
				"type":        "integer",
				"minimum":     10,
				"maximum":     86400,
				"description": "Poll interval (upsert).",
			},
			"method": map[string]any{
				"type":        "string",
				"enum":        []string{"GET", "POST"},
				"description": "Default GET.",
			},
			"url": map[string]any{
				"type":        "string",
				"minLength":   1,
				"maxLength":   4096,
				"description": "Public HTTP/HTTPS JSON URL (upsert; no private/loopback hosts).",
			},
			"body": map[string]any{
				"description": "JSON body for POST (<=16 KiB).",
			},
			"headers": map[string]any{
				"type":                 "object",
				"additionalProperties": map[string]any{"type": "string"},
				"description":          "Static HTTP headers.",
			},
			"header_refs": map[string]any{
				"type": "object",
				"additionalProperties": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"prefix":              map[string]any{"type": "string", "description": "e.g. 'Bearer '."},
						"workspace_json_file": map[string]any{"type": "string", "description": "Primary workspace relative JSON path."},
						"json_path":           map[string]any{"type": "string", "description": "e.g. 'token'."},
					},
					"required": []string{"workspace_json_file", "json_path"},
				},
				"description": "Host-resolved secret headers from primary workspace JSON files (avoids plaintext tokens).",
			},
			"extract_path": map[string]any{
				"type":        "string",
				"maxLength":   256,
				"description": "JSON path (e.g. 'data.items[0].price'); empty=whole body.",
			},
			"operator": map[string]any{
				"type": "string",
				"enum": []string{
					run.WatcherOpGT, run.WatcherOpGTE, run.WatcherOpLT, run.WatcherOpLTE,
					run.WatcherOpEQ, run.WatcherOpNEQ, run.WatcherOpChanged, run.WatcherOpContains,
					run.WatcherOpPctChangeGTE, run.WatcherOpPctChangeLTE, run.WatcherOpAbsPctChangeGE,
				},
			},
			"threshold": map[string]any{
				"type":        "number",
				"description": "Numeric threshold (% units for pct ops, e.g. -3).",
			},
			"target_value": map[string]any{
				"type":        "string",
				"description": "String target for eq/neq/contains.",
			},
			"active_window": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"timezone": map[string]any{"type": "string"},
					"days": map[string]any{
						"type":  "array",
						"items": map[string]any{"type": "integer", "minimum": 0, "maximum": 7},
					},
					"ranges": map[string]any{
						"type":  "array",
						"items": map[string]any{"type": "string"},
					},
				},
				"description": "Active window, e.g. {'days':[1..5],'ranges':['09:30-16:00']}.",
			},
			"topic_key": map[string]any{
				"type":        "string",
				"maxLength":   128,
				"description": "Alert dedup key.",
			},
			"cooldown_seconds": map[string]any{
				"type":        "integer",
				"minimum":     0,
				"maximum":     run.MaxCooldownSeconds,
				"description": "Default 1800.",
			},
			"debounce_seconds": map[string]any{
				"type":        "integer",
				"minimum":     0,
				"maximum":     run.MaxWebhookDebounceSeconds,
				"description": "Webhook batch window (default 15).",
			},
			"filter_expr": map[string]any{
				"type":        "object",
				"description": "Webhook JSON key/path equality filter.",
			},
			"wake_prompt_template": map[string]any{
				"type":        "string",
				"minLength":   1,
				"maxLength":   run.MaxWatcherPromptBytes,
				"description": "Background wake instructions (upsert/webhook_create).",
			},
			"subagent": map[string]any{
				"type":        "string",
				"pattern":     "^[a-z][a-z0-9_-]{0,63}$",
				"description": "Alias from <available_subagents>.",
			},
			"enabled": map[string]any{
				"type":        "boolean",
				"description": "Default true.",
			},
		}, "action"),
		Capabilities: harness.ToolCapabilities{
			ReadOnly:        false,
			SubagentAllowed: false,
		},
	}
}

func (t *watcherTool) Execute(ctx context.Context, call harness.ToolCall, args map[string]any) (harness.ToolResult, error) {
	if t.service == nil {
		return harness.ToolResult{}, harness.ErrUnavailable
	}
	fail := func(code, msg string) harness.ToolResult {
		raw, _ := json.Marshal(map[string]any{"error_detail": msg})
		return harness.ToolResult{
			CallID:     call.ID,
			Status:     "failed",
			Error:      code,
			Data:       raw,
			SideEffect: "none",
			Complete:   true,
		}
	}
	errCode := func(err error) string {
		switch {
		case errors.Is(err, run.ErrForbiddenTargetHost):
			return "forbidden_target_host"
		case errors.Is(err, run.ErrWatcherLimitExceeded):
			return "watcher_limit_exceeded"
		case errors.Is(err, run.ErrWebhookLimitExceeded):
			return "webhook_limit_exceeded"
		case errors.Is(err, run.ErrInvalidWatcherConfig):
			return "invalid_watcher_config"
		default:
			return "watcher_operation_failed"
		}
	}

	action := strings.TrimSpace(strField(args, "action"))
	switch action {
	case "list":
		items, err := t.service.ListWatchers(ctx, t.snapshot)
		if err != nil {
			return fail(errCode(err), err.Error()), nil
		}
		raw, _ := json.Marshal(map[string]any{"items": items})
		return harness.ToolResult{CallID: call.ID, Status: "completed", Data: raw, SideEffect: "none", Complete: true}, nil

	case "upsert":
		name := strings.TrimSpace(strField(args, "name"))
		urlStr := strings.TrimSpace(strField(args, "url"))
		operator := strings.TrimSpace(strField(args, "operator"))
		prompt := strings.TrimSpace(strField(args, "wake_prompt_template"))
		interval, hasInterval := intField(args, "interval_seconds")
		if name == "" || urlStr == "" || operator == "" || prompt == "" || !hasInterval || interval < int(run.MinWatcherIntervalSeconds) {
			return fail("invalid_tool_input", "upsert requires name, url, operator, wake_prompt_template, and interval_seconds >= 10"), nil
		}
		in := run.CompanionWatcherUpsertInput{
			WatcherID:          strings.TrimSpace(strField(args, "watcher_id")),
			Name:               name,
			IntervalSeconds:    uint32(interval),
			TopicKey:           strings.TrimSpace(strField(args, "topic_key")),
			WakePromptTemplate: prompt,
			Config: run.HTTPJSONWatcherConfig{
				Method:      strings.ToUpper(strings.TrimSpace(strField(args, "method"))),
				URL:         urlStr,
				ExtractPath: strings.TrimSpace(strField(args, "extract_path")),
				Operator:    operator,
				TargetValue: strField(args, "target_value"),
			},
		}
		if rawBody, exists := args["body"]; exists && rawBody != nil {
			b, err := json.Marshal(rawBody)
			if err != nil {
				return fail("invalid_tool_input", "body must be valid JSON"), nil
			}
			in.Config.Body = b
		}
		if rawHeaders, ok := args["headers"].(map[string]any); ok && len(rawHeaders) > 0 {
			headers := make(map[string]string, len(rawHeaders))
			for k, v := range rawHeaders {
				if sv, ok := v.(string); ok {
					headers[k] = sv
				}
			}
			in.Config.Headers = headers
		}
		if rawRefs, ok := args["header_refs"].(map[string]any); ok && len(rawRefs) > 0 {
			refs := make(map[string]run.WatcherHeaderRef, len(rawRefs))
			for k, v := range rawRefs {
				rawBytes, _ := json.Marshal(v)
				var ref run.WatcherHeaderRef
				if err := json.Unmarshal(rawBytes, &ref); err != nil {
					return fail("invalid_tool_input", "invalid header_refs entry for "+k), nil
				}
				refs[k] = ref
			}
			in.Config.HeaderRefs = refs
		}
		if th, ok := floatField(args, "threshold"); ok {
			in.Config.Threshold = &th
		}
		if cd, ok := intField(args, "cooldown_seconds"); ok && cd >= 0 {
			u := uint32(cd)
			in.CooldownSeconds = &u
		}
		if en, ok := boolField(args, "enabled"); ok {
			in.Enabled = &en
		}
		in.Subagent = strings.TrimSpace(strField(args, "subagent"))
		if rawWin, ok := args["active_window"].(map[string]any); ok && len(rawWin) > 0 {
			winBytes, _ := json.Marshal(rawWin)
			var win run.WatcherActiveWindow
			if err := json.Unmarshal(winBytes, &win); err != nil {
				return fail("invalid_tool_input", "invalid active_window object"), nil
			}
			in.ActiveWindow = &win
		}
		saved, err := t.service.UpsertWatcher(ctx, t.snapshot, in)
		if err != nil {
			return fail(errCode(err), err.Error()), nil
		}
		raw, _ := json.Marshal(saved)
		return harness.ToolResult{CallID: call.ID, Status: "completed", Data: raw, SideEffect: "mutated", Complete: true}, nil

	case "delete":
		id := strings.TrimSpace(strField(args, "watcher_id"))
		if id == "" {
			return fail("invalid_tool_input", "delete requires watcher_id"), nil
		}
		if err := t.service.DeleteWatcher(ctx, t.snapshot, id); err != nil {
			return fail(errCode(err), err.Error()), nil
		}
		raw, _ := json.Marshal(map[string]any{"deleted": true, "watcher_id": id})
		return harness.ToolResult{CallID: call.ID, Status: "completed", Data: raw, SideEffect: "mutated", Complete: true}, nil

	case "webhook_list":
		items, err := t.service.ListWebhooks(ctx, t.snapshot)
		if err != nil {
			return fail(errCode(err), err.Error()), nil
		}
		raw, _ := json.Marshal(map[string]any{"items": items})
		return harness.ToolResult{CallID: call.ID, Status: "completed", Data: raw, SideEffect: "none", Complete: true}, nil

	case "webhook_create":
		name := strings.TrimSpace(strField(args, "name"))
		prompt := strings.TrimSpace(strField(args, "wake_prompt_template"))
		if name == "" || prompt == "" {
			return fail("invalid_tool_input", "webhook_create requires name and wake_prompt_template"), nil
		}
		in := run.CompanionWebhookCreateInput{
			Name:               name,
			WakePromptTemplate: prompt,
			Subagent:           strings.TrimSpace(strField(args, "subagent")),
		}
		if db, ok := intField(args, "debounce_seconds"); ok && db >= 0 {
			u := uint32(db)
			in.DebounceSeconds = &u
		}
		if fe, ok := args["filter_expr"].(map[string]any); ok && len(fe) > 0 {
			in.FilterExpr = fe
		}
		if en, ok := boolField(args, "enabled"); ok {
			in.Enabled = &en
		}
		created, err := t.service.CreateWebhook(ctx, t.snapshot, in)
		if err != nil {
			return fail(errCode(err), err.Error()), nil
		}
		raw, _ := json.Marshal(map[string]any{
			"webhook":    created,
			"setup_note": "Replace <YOUR_OPENAPI_TOKEN> in endpoint_template with a Space OpenAPI Token that has the 'companion_webhooks' permission (from Space Settings -> OpenAPI) before pasting the URL into your external platform.",
		})
		return harness.ToolResult{CallID: call.ID, Status: "completed", Data: raw, SideEffect: "mutated", Complete: true}, nil

	case "webhook_delete":
		id := strings.TrimSpace(strField(args, "webhook_id"))
		if id == "" {
			return fail("invalid_tool_input", "webhook_delete requires webhook_id"), nil
		}
		if err := t.service.DeleteWebhook(ctx, t.snapshot, id); err != nil {
			return fail(errCode(err), err.Error()), nil
		}
		raw, _ := json.Marshal(map[string]any{"deleted": true, "webhook_id": id})
		return harness.ToolResult{CallID: call.ID, Status: "completed", Data: raw, SideEffect: "mutated", Complete: true}, nil

	default:
		return fail("invalid_tool_input", "action must be one of list, upsert, delete, webhook_list, webhook_create, webhook_delete"), nil
	}
}

func intField(args map[string]any, key string) (int, bool) {
	f, ok := floatField(args, key)
	if !ok {
		return 0, false
	}
	return int(f), true
}

func boolField(args map[string]any, key string) (bool, bool) {
	v, ok := args[key]
	if !ok || v == nil {
		return false, false
	}
	b, ok := v.(bool)
	return b, ok
}

func floatField(args map[string]any, key string) (float64, bool) {
	v, ok := args[key]
	if !ok || v == nil {
		return 0, false
	}
	switch n := v.(type) {
	case float64:
		return n, true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	default:
		return 0, false
	}
}
