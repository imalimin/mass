package mass

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"

	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/pkg/harness"
)

const maxDeliverUpdateCallsPerRun = 2

// CompanionScheduleService manages companion_schedules on behalf of a
// companion_primary session.
type CompanionScheduleService interface {
	List(ctx context.Context, snap run.Snapshot) ([]run.CompanionSchedule, error)
	Create(ctx context.Context, snap run.Snapshot, in run.CompanionScheduleCreateInput) (run.CompanionSchedule, error)
	Update(ctx context.Context, snap run.Snapshot, scheduleID string, patch run.CompanionSchedulePatch) (run.CompanionSchedule, error)
	Delete(ctx context.Context, snap run.Snapshot, scheduleID string) error
}

// CompanionDeliveryService routes background_episode updates through the
// 4-level anti-noise delivery gate and per-topic cooldown table.
type CompanionDeliveryService interface {
	Deliver(ctx context.Context, snap run.Snapshot, in run.DeliverUpdateInput) (run.DeliverUpdateResult, error)
}

type scheduleTool struct {
	service  CompanionScheduleService
	snapshot run.Snapshot
}

func (t *scheduleTool) Spec() harness.ToolSpec {
	return harness.ToolSpec{
		Name:    run.ScheduleTool,
		Version: "1",
		Description: "Manage proactive schedules (one-shot reminders, recurring cron jobs, and nightly memory consolidation) for this companion conversation. " +
			"Use action='list' to inspect existing schedules, 'create' to add one (cron minimum interval is 5 minutes, max 20 enabled), " +
			"'update' to modify timing/prompt/enabled state, or 'delete' to remove a schedule permanently.",
		Schema: objSchema(map[string]any{
			"action": map[string]any{
				"type":        "string",
				"enum":        []string{"list", "create", "update", "delete"},
				"description": "Operation to perform on companion schedules.",
			},
			"schedule_id": map[string]any{
				"type":        "string",
				"pattern":     "^[a-z2-7]{16}$",
				"description": "Required when action='update' or action='delete'. Schedule ID returned by action='list'.",
			},
			"name": map[string]any{
				"type":        "string",
				"minLength":   1,
				"maxLength":   100,
				"description": "Short human-readable schedule name (required for 'create', optional for 'update').",
			},
			"kind": map[string]any{
				"type":        "string",
				"enum":        []string{run.ScheduleKindOnce, run.ScheduleKindCron, run.ScheduleKindConsolidation},
				"description": "Required for 'create': 'once' (RFC3339 timestamp), 'cron' (standard 5-field cron), or 'consolidation' (nightly memory consolidation cron).",
			},
			"spec": map[string]any{
				"type":        "string",
				"minLength":   1,
				"maxLength":   128,
				"description": "Schedule timing specification: RFC3339 timestamp for kind='once', or 5-field cron expression (min hour dom mon dow, >= 5m interval) in user's configured timezone.",
			},
			"task_prompt": map[string]any{
				"type":        "string",
				"minLength":   1,
				"maxLength":   16384,
				"description": "Instructions executed by the autonomous background run when this schedule fires.",
			},
			"consume_digest": map[string]any{
				"type":        "boolean",
				"description": "Optional (default false). If true, pending non-urgent digest findings are injected when this schedule wakes up (ideal for morning/evening briefings).",
			},
			"enabled": map[string]any{
				"type":        "boolean",
				"description": "Optional. Enable or pause the schedule.",
			},
		}, "action"),
		Capabilities: harness.ToolCapabilities{
			ReadOnly:        false,
			SubagentAllowed: false,
		},
	}
}

func (t *scheduleTool) Execute(ctx context.Context, call harness.ToolCall, args map[string]any) (harness.ToolResult, error) {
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
	action := strings.TrimSpace(strField(args, "action"))
	switch action {
	case "list":
		items, err := t.service.List(ctx, t.snapshot)
		if err != nil {
			return fail(err.Error(), err.Error()), nil
		}
		raw, _ := json.Marshal(map[string]any{"items": items})
		return harness.ToolResult{CallID: call.ID, Status: "completed", Data: raw, SideEffect: "none", Complete: true}, nil

	case "create":
		name := strings.TrimSpace(strField(args, "name"))
		kind := strings.TrimSpace(strField(args, "kind"))
		spec := strings.TrimSpace(strField(args, "spec"))
		prompt := strings.TrimSpace(strField(args, "task_prompt"))
		if name == "" || kind == "" || spec == "" || prompt == "" {
			return fail("invalid_tool_input", "action='create' requires name, kind, spec, and task_prompt."), nil
		}
		consumeDigest, _ := args["consume_digest"].(bool)
		var enabledPtr *bool
		if v, ok := args["enabled"].(bool); ok {
			enabledPtr = &v
		}
		created, err := t.service.Create(ctx, t.snapshot, run.CompanionScheduleCreateInput{
			Name:          name,
			Kind:          kind,
			Spec:          spec,
			TaskPrompt:    prompt,
			ConsumeDigest: consumeDigest,
			Enabled:       enabledPtr,
		})
		if err != nil {
			return fail(err.Error(), err.Error()), nil
		}
		raw, _ := json.Marshal(map[string]any{"schedule": created})
		return harness.ToolResult{CallID: call.ID, Status: "completed", Data: raw, SideEffect: "none", Complete: true}, nil

	case "update":
		id := strings.TrimSpace(strField(args, "schedule_id"))
		if id == "" {
			return fail("invalid_tool_input", "action='update' requires schedule_id."), nil
		}
		var patch run.CompanionSchedulePatch
		if v, ok := args["name"].(string); ok {
			patch.Name = &v
		}
		if v, ok := args["spec"].(string); ok {
			patch.Spec = &v
		}
		if v, ok := args["task_prompt"].(string); ok {
			patch.TaskPrompt = &v
		}
		if v, ok := args["consume_digest"].(bool); ok {
			patch.ConsumeDigest = &v
		}
		if v, ok := args["enabled"].(bool); ok {
			patch.Enabled = &v
		}
		updated, err := t.service.Update(ctx, t.snapshot, id, patch)
		if err != nil {
			return fail(err.Error(), err.Error()), nil
		}
		raw, _ := json.Marshal(map[string]any{"schedule": updated})
		return harness.ToolResult{CallID: call.ID, Status: "completed", Data: raw, SideEffect: "none", Complete: true}, nil

	case "delete":
		id := strings.TrimSpace(strField(args, "schedule_id"))
		if id == "" {
			return fail("invalid_tool_input", "action='delete' requires schedule_id."), nil
		}
		if err := t.service.Delete(ctx, t.snapshot, id); err != nil {
			return fail(err.Error(), err.Error()), nil
		}
		raw, _ := json.Marshal(map[string]any{"deleted": true, "schedule_id": id})
		return harness.ToolResult{CallID: call.ID, Status: "completed", Data: raw, SideEffect: "none", Complete: true}, nil

	default:
		return fail("invalid_tool_input", fmt.Sprintf("unsupported schedule action %q", action)), nil
	}
}

type deliverUpdateTool struct {
	service  CompanionDeliveryService
	snapshot run.Snapshot
	calls    atomic.Int32
}

func (t *deliverUpdateTool) Spec() harness.ToolSpec {
	return harness.ToolSpec{
		Name:    run.DeliverUpdateTool,
		Version: "1",
		Description: "Deliver or suppress an update from this background task to the parent conversation using the 4-level anti-noise gate (max 2 calls per run): " +
			"'urgent' pushes immediately to the parent chat and triggers external notification even during quiet hours; " +
			"'normal' pushes to the parent chat (optional external notification outside quiet hours); " +
			"'digest' buffers non-urgent findings into the next briefing without interrupting the chat; " +
			"'silent' records completion/cooldown with zero user interruption.",
		Schema: objSchema(map[string]any{
			"level": map[string]any{
				"type":        "string",
				"enum":        []string{run.DeliveryLevelUrgent, run.DeliveryLevelNormal, run.DeliveryLevelDigest, run.DeliveryLevelSilent},
				"description": "Delivery urgency level.",
			},
			"text": map[string]any{
				"type":        "string",
				"maxLength":   32768,
				"description": "Markdown message body (required for urgent/normal/digest).",
			},
			"topic_key": map[string]any{
				"type":        "string",
				"maxLength":   128,
				"description": "Optional stable ASCII topic key for anti-spam cooldown deduplication.",
			},
			"cooldown_seconds": map[string]any{
				"type":        "integer",
				"minimum":     0,
				"maximum":     run.MaxCooldownSeconds,
				"description": "Optional per-topic cooldown window in seconds (default 3600 for normal/digest when topic_key is set).",
			},
			"reference_uri": map[string]any{
				"type":        "string",
				"maxLength":   512,
				"description": "Optional reference path or URI (e.g. $MASS_KNOWLEDGE_DIR/KNOWLEDGE.md).",
			},
			"notify_email": map[string]any{
				"type":        "boolean",
				"description": "Optional. Whether to attempt email notification (defaults to true for urgent, false for normal).",
			},
			"capsule": map[string]any{
				"type":        "object",
				"description": "Optional structured handoff summary kept visible to the parent conversation.",
				"properties": map[string]any{
					"trigger_kind": map[string]any{"type": "string"},
					"task_summary": map[string]any{"type": "string"},
					"key_facts": map[string]any{
						"type":  "array",
						"items": map[string]any{"type": "string"},
					},
					"reference_uris": map[string]any{
						"type":  "array",
						"items": map[string]any{"type": "string"},
					},
				},
			},
		}, "level"),
		Capabilities: harness.ToolCapabilities{
			ReadOnly:        false,
			SubagentAllowed: false,
		},
	}
}

func (t *deliverUpdateTool) Execute(ctx context.Context, call harness.ToolCall, args map[string]any) (harness.ToolResult, error) {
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
	if t.calls.Add(1) > maxDeliverUpdateCallsPerRun {
		return fail("deliver_update_limit_exceeded", "deliver_update can be called at most 2 times per background run."), nil
	}

	var in run.DeliverUpdateInput
	in.Level = strings.TrimSpace(strField(args, "level"))
	in.Text = strField(args, "text")
	in.TopicKey = strings.TrimSpace(strField(args, "topic_key"))
	in.ReferenceURI = strings.TrimSpace(strField(args, "reference_uri"))
	if v, ok := args["cooldown_seconds"]; ok && v != nil {
		if f, ok := v.(float64); ok {
			sec := int(f)
			in.CooldownSeconds = &sec
		}
	}
	if v, ok := args["notify_email"].(bool); ok {
		in.NotifyEmail = &v
	}
	if rawCap, ok := args["capsule"]; ok && rawCap != nil {
		if b, err := json.Marshal(rawCap); err == nil {
			_ = json.Unmarshal(b, &in.Capsule)
		}
	}

	res, err := t.service.Deliver(ctx, t.snapshot, in)
	if err != nil {
		return fail(err.Error(), err.Error()), nil
	}
	raw, _ := json.Marshal(res)
	return harness.ToolResult{
		CallID:     call.ID,
		Status:     "completed",
		Data:       raw,
		SideEffect: "none",
		Complete:   true,
	}, nil
}
