package mass

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/domain/storage"
	"github.com/imalimin/mass/internal/journal"
	"github.com/imalimin/mass/internal/resource"
	"github.com/imalimin/mass/pkg/harness"
)

// --- ask_user (MASS host interactive suspension tool) ---

type askUserTool struct {
	interactive bool
}

func (t *askUserTool) Spec() harness.ToolSpec {
	return harness.ToolSpec{
		Name:        run.AskUserTool,
		Version:     "1",
		Description: "Ask the user 1 to 4 concise clarifying questions (single_select, multi_select, or text) when requirements, scope, or high-impact decisions are genuinely ambiguous. Pauses the run until the user responds or the wait timeout expires (after which you will receive a timed_out result and should continue with reasonable defaults). Never use this for routine confirmations or questions you can answer by inspecting the workspace.",
		Schema: objSchema(map[string]any{
			"questions": map[string]any{
				"type":     "array",
				"minItems": 1,
				"maxItems": 4,
				"items": map[string]any{
					"type":                 "object",
					"additionalProperties": false,
					"properties": map[string]any{
						"id":           map[string]any{"type": "string", "pattern": "^[A-Za-z0-9._:-]{1,64}$"},
						"header":       map[string]any{"type": "string", "minLength": 1, "maxLength": 48},
						"prompt":       map[string]any{"type": "string", "minLength": 1, "maxLength": 1000},
						"type":         map[string]any{"type": "string", "enum": []string{"single_select", "multi_select", "text"}},
						"allow_custom": map[string]any{"type": "boolean"},
						"required":     map[string]any{"type": "boolean"},
						"options": map[string]any{
							"type":     "array",
							"minItems": 2,
							"maxItems": 6,
							"items": map[string]any{
								"type":                 "object",
								"additionalProperties": false,
								"properties": map[string]any{
									"label":       map[string]any{"type": "string", "minLength": 1, "maxLength": 120},
									"description": map[string]any{"type": "string", "maxLength": 300},
								},
								"required": []string{"label"},
							},
						},
					},
					"required": []string{"prompt", "type"},
				},
			},
		}, "questions"),
		Capabilities: harness.ToolCapabilities{
			SuspendsRun:     true,
			SubagentAllowed: false,
		},
	}
}

func (t *askUserTool) Execute(ctx context.Context, call harness.ToolCall, args map[string]any) (harness.ToolResult, error) {
	if harness.RejectSuspend(ctx) {
		return invalidAskUser("Only one ask_user call is allowed per step; combine up to 4 questions into a single ask_user call."), nil
	}
	rawList, ok := args["questions"].([]any)
	if !ok || len(rawList) < 1 || len(rawList) > 4 {
		return invalidAskUser("ask_user requires 1 to 4 questions."), nil
	}
	usedIDs := map[string]bool{}
	for _, item := range rawList {
		m, ok := item.(map[string]any)
		if !ok {
			return invalidAskUser("Each question must be an object."), nil
		}
		id := strings.TrimSpace(strField(m, "id"))
		if id != "" {
			if usedIDs[id] {
				return invalidAskUser(fmt.Sprintf("Duplicate question id %q.", id)), nil
			}
			usedIDs[id] = true
		}
	}
	nextAuto := 1
	allocID := func() string {
		for {
			c := fmt.Sprintf("q%d", nextAuto)
			nextAuto++
			if !usedIDs[c] {
				usedIDs[c] = true
				return c
			}
		}
	}
	questions := make([]harness.Question, 0, len(rawList))
	for i, item := range rawList {
		m := item.(map[string]any)
		id := strings.TrimSpace(strField(m, "id"))
		if id == "" {
			id = allocID()
		}
		header := strings.TrimSpace(strField(m, "header"))
		prompt := strings.TrimSpace(strField(m, "prompt"))
		qType := strings.TrimSpace(strField(m, "type"))
		if prompt == "" {
			return invalidAskUser(fmt.Sprintf("Question %d prompt must not be empty.", i+1)), nil
		}
		required := true
		if v, exists := m["required"].(bool); exists {
			required = v
		}
		q := harness.Question{ID: id, Header: header, Prompt: prompt, Type: qType, Required: required}
		switch qType {
		case "single_select", "multi_select":
			rawOpts, ok := m["options"].([]any)
			if !ok || len(rawOpts) < 2 || len(rawOpts) > 6 {
				return invalidAskUser(fmt.Sprintf("Question %q (%s) must provide 2 to 6 options.", id, qType)), nil
			}
			seen := map[string]bool{}
			opts := make([]harness.QuestionOption, 0, len(rawOpts))
			for _, rawOpt := range rawOpts {
				om, ok := rawOpt.(map[string]any)
				if !ok {
					return invalidAskUser(fmt.Sprintf("Question %q has an invalid option.", id)), nil
				}
				label := strings.TrimSpace(strField(om, "label"))
				if label == "" {
					return invalidAskUser(fmt.Sprintf("Question %q option label must not be empty.", id)), nil
				}
				if seen[label] {
					return invalidAskUser(fmt.Sprintf("Question %q has duplicate option label %q.", id, label)), nil
				}
				seen[label] = true
				opts = append(opts, harness.QuestionOption{
					Label:       label,
					Description: strings.TrimSpace(strField(om, "description")),
				})
			}
			q.Options = opts
			q.AllowCustom = true
			if v, exists := m["allow_custom"].(bool); exists {
				q.AllowCustom = v
			}
		case "text":
			if rawOpts, exists := m["options"]; exists && rawOpts != nil {
				if list, ok := rawOpts.([]any); ok && len(list) > 0 {
					return invalidAskUser(fmt.Sprintf("Question %q (text) must not specify options.", id)), nil
				}
			}
			q.AllowCustom = false
		default:
			return invalidAskUser(fmt.Sprintf("Question %q has unsupported type %q.", id, qType)), nil
		}
		questions = append(questions, q)
	}

	if !t.interactive {
		data, _ := json.Marshal(map[string]any{
			"status":  "unavailable",
			"reason":  "non_interactive",
			"message": "This session is running in non-interactive mode; proceed with reasonable defaults and state any assumptions clearly.",
		})
		return harness.ToolResult{
			CallID:     call.ID,
			Status:     "completed",
			Data:       data,
			SideEffect: "none",
			Complete:   true,
		}, nil
	}
	nativeID := call.NativeID
	if nativeID == "" {
		nativeID = call.ID
	}
	return harness.ToolResult{}, &harness.WaitingInputError{
		Interaction: harness.PendingInteraction{
			CallID:          call.ID,
			ToolCallID:      nativeID,
			ResponseEventID: call.ResponseEventID,
			Questions:       questions,
		},
	}
}

func strField(m map[string]any, key string) string {
	v, _ := m[key].(string)
	return v
}

func invalidAskUser(detail string) harness.ToolResult {
	raw, _ := json.Marshal(map[string]string{"error_detail": detail})
	return harness.ToolResult{
		Status:     "failed",
		Error:      "invalid_tool_input",
		SideEffect: "none",
		Complete:   true,
		Data:       raw,
	}
}

// --- update_plan (MASS host UI progress plan tool) ---

type updatePlanTool struct {
	journal  *journal.Journal
	snapshot run.Snapshot
}

func (t *updatePlanTool) Spec() harness.ToolSpec {
	return harness.ToolSpec{
		Name:        "update_plan",
		Version:     "1",
		Description: "Replace the current Run's progress plan shown in the UI. Pass the full ordered steps list (at most one step with status 'in_progress').",
		Schema: objSchema(map[string]any{
			"steps": map[string]any{
				"type":     "array",
				"maxItems": 100,
				"items": map[string]any{
					"type":                 "object",
					"additionalProperties": false,
					"properties": map[string]any{
						"id":     map[string]any{"type": "string", "pattern": "^[A-Za-z0-9._:-]{1,64}$"},
						"title":  map[string]any{"type": "string", "minLength": 1, "maxLength": 256},
						"status": map[string]any{"type": "string", "enum": []string{"pending", "in_progress", "completed", "skipped"}},
					},
					"required": []string{"title", "status"},
				},
			},
		}, "steps"),
		Capabilities: harness.ToolCapabilities{
			SubagentAllowed: false,
		},
	}
}

func (t *updatePlanTool) Execute(ctx context.Context, call harness.ToolCall, args map[string]any) (harness.ToolResult, error) {
	if t.journal == nil {
		return harness.ToolResult{}, harness.ErrUnavailable
	}
	rawSteps, _ := args["steps"].([]any)
	steps := make([]run.PlanStep, 0, len(rawSteps))
	for _, raw := range rawSteps {
		step, _ := raw.(map[string]any)
		steps = append(steps, run.PlanStep{
			ID:     strField(step, "id"),
			Title:  strField(step, "title"),
			Status: strField(step, "status"),
		})
	}
	res, err := resource.PreparePlan(ctx, t.journal, t.snapshot, steps)
	if err != nil {
		return harness.ToolResult{}, mapDomainError(err)
	}
	if res.Plan != nil {
		ev := journal.New(t.snapshot.ActorID, "plan.updated", t.snapshot.ID, *res.Plan)
		ev.OperationID = call.ID
		ev.CausationID = call.ResponseEventID
		if _, err := resource.AppendRun(ctx, t.journal, t.snapshot, ev); err != nil {
			return harness.ToolResult{}, mapDomainError(err)
		}
	}
	return runToolResultToHarness(res), nil
}

// --- web (MASS host DeepSeek Search & Fetch tool) ---

type webTool struct {
	service  *resource.WebService
	snapshot run.Snapshot
}

func (t *webTool) Spec() harness.ToolSpec {
	return harness.ToolSpec{
		Name:        run.WebTool,
		Version:     "1",
		Description: "Search the web or fetch a web page as clean Markdown via DeepSeek Search & Fetch APIs. Set action='search' with query (and optional count 1-50, ori_question, need_content) to retrieve ranked web results; set action='fetch' with url (http/https, no embedded credentials) to retrieve a page's title and Markdown body. Large outputs are spilled to $MASS_SESSION_DIR/tool-outputs/ and can be inspected with read_file or grep.",
		Schema: objSchema(map[string]any{
			"action":       map[string]any{"type": "string", "enum": []string{"search", "fetch"}},
			"query":        map[string]any{"type": "string", "minLength": 1, "maxLength": 128},
			"count":        map[string]any{"type": "integer", "minimum": 1, "maximum": 50},
			"ori_question": map[string]any{"type": "string", "minLength": 1, "maxLength": 128},
			"need_content": map[string]any{"type": "boolean"},
			"url":          map[string]any{"type": "string", "minLength": 1, "maxLength": 8192},
		}, "action"),
		Capabilities: harness.ToolCapabilities{
			ReadOnly:        true,
			SubagentAllowed: true,
		},
	}
}

func (t *webTool) Execute(ctx context.Context, call harness.ToolCall, args map[string]any) (harness.ToolResult, error) {
	if t.service == nil {
		return harness.ToolResult{}, harness.ErrTool
	}
	input := resource.WebInput{
		CallID:      call.ID,
		Action:      strField(args, "action"),
		Query:       strField(args, "query"),
		OriQuestion: strField(args, "ori_question"),
		URL:         strField(args, "url"),
	}
	if n, ok := args["count"].(float64); ok {
		input.Count = int(n)
		input.HasCount = true
	}
	if b, ok := args["need_content"].(bool); ok {
		input.NeedContent = b
		input.HasNeedContent = true
	}
	res, err := t.service.Execute(ctx, t.snapshot, input)
	if err != nil {
		return harness.ToolResult{}, mapDomainError(err)
	}
	return runToolResultToHarness(res), nil
}

// --- background_task (MASS host asynchronous background episode tool) ---

type BackgroundSpawnRequest struct {
	Title         string
	Task          string
	Subagent      string
	CopyWorkspace bool
}

type BackgroundTaskService interface {
	Spawn(ctx context.Context, parent run.Snapshot, req BackgroundSpawnRequest) (run.EpisodeView, error)
	List(ctx context.Context, parent run.Snapshot, status string) ([]run.EpisodeView, error)
	Cancel(ctx context.Context, parent run.Snapshot, episodeRunID string) (run.View, error)
}

type backgroundTaskTool struct {
	service  BackgroundTaskService
	snapshot run.Snapshot
}

func (t *backgroundTaskTool) Spec() harness.ToolSpec {
	return harness.ToolSpec{
		Name:        run.BackgroundTaskTool,
		Version:     "1",
		Description: "Spawn, list, or cancel asynchronous background tasks that run in isolated hidden sessions without blocking the current conversation. Use action='spawn' for long-running research, analysis, or multi-step jobs where you want to reply to the user immediately and have the final result delivered back to this conversation automatically upon completion. Use action='list' to check status of background tasks for this conversation, or action='cancel' to cancel an active background task.",
		Schema: objSchema(map[string]any{
			"action": map[string]any{
				"type":        "string",
				"enum":        []string{"spawn", "list", "cancel"},
				"description": "Operation to perform: 'spawn' starts a new async background task, 'list' inspects background tasks for this session, 'cancel' stops a queued or running background task.",
			},
			"title": map[string]any{
				"type":        "string",
				"minLength":   1,
				"maxLength":   120,
				"description": "Required when action='spawn'. Short human-readable title shown in the background task list.",
			},
			"task": map[string]any{
				"type":        "string",
				"minLength":   1,
				"maxLength":   32768,
				"description": "Required when action='spawn'. Self-contained instructions, goals, constraints, and expected deliverable for the background task.",
			},
			"subagent": map[string]any{
				"type":        "string",
				"pattern":     "^[a-z][a-z0-9_-]{0,63}$",
				"description": "Optional when action='spawn'. Alias of a pre-configured Sub-Agent from <available_subagents> to run the background task.",
			},
			"copy_workspace": map[string]any{
				"type":        "boolean",
				"description": "Optional when action='spawn' (default false). If true, initializes the isolated background workspace from this session's latest committed snapshot.",
			},
			"status": map[string]any{
				"type":        "string",
				"enum":        []string{"active", "recent"},
				"description": "Optional when action='list' (default 'active'). 'active' returns queued/running tasks; 'recent' returns the latest 20 tasks in any state.",
			},
			"episode_run_id": map[string]any{
				"type":        "string",
				"pattern":     "^[a-z2-7]{16}$",
				"description": "Required when action='cancel'. Run ID of the background task to cancel.",
			},
		}, "action"),
		Capabilities: harness.ToolCapabilities{
			ReadOnly:        false,
			SubagentAllowed: false,
		},
	}
}

func (t *backgroundTaskTool) Execute(ctx context.Context, call harness.ToolCall, args map[string]any) (harness.ToolResult, error) {
	if t.service == nil {
		return harness.ToolResult{}, harness.ErrUnavailable
	}
	action := strings.TrimSpace(strField(args, "action"))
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
	switch action {
	case "spawn":
		title := strings.TrimSpace(strField(args, "title"))
		task := strings.TrimSpace(strField(args, "task"))
		if title == "" || task == "" {
			return fail("invalid_tool_input", "action='spawn' requires non-empty title and task."), nil
		}
		copyWS, _ := args["copy_workspace"].(bool)
		ep, err := t.service.Spawn(ctx, t.snapshot, BackgroundSpawnRequest{
			Title:         title,
			Task:          task,
			Subagent:      strings.TrimSpace(strField(args, "subagent")),
			CopyWorkspace: copyWS,
		})
		if err != nil {
			return fail(err.Error(), err.Error()), nil
		}
		raw, _ := json.Marshal(map[string]any{
			"status":             ep.Status,
			"episode_session_id": ep.SessionID,
			"episode_run_id":     ep.RunID,
			"title":              ep.Title,
			"message":            "Background task queued. Reply concisely to the user now; the result will be delivered automatically to this conversation when finished.",
		})
		return harness.ToolResult{
			CallID:     call.ID,
			Status:     "completed",
			Data:       raw,
			SideEffect: "none",
			Complete:   true,
		}, nil
	case "list":
		status := strings.TrimSpace(strField(args, "status"))
		if status == "" {
			status = "active"
		}
		items, err := t.service.List(ctx, t.snapshot, status)
		if err != nil {
			return fail(err.Error(), err.Error()), nil
		}
		raw, _ := json.Marshal(map[string]any{
			"status": status,
			"items":  items,
		})
		return harness.ToolResult{
			CallID:     call.ID,
			Status:     "completed",
			Data:       raw,
			SideEffect: "none",
			Complete:   true,
		}, nil
	case "cancel":
		runID := strings.TrimSpace(strField(args, "episode_run_id"))
		if runID == "" {
			return fail("invalid_tool_input", "action='cancel' requires episode_run_id."), nil
		}
		view, err := t.service.Cancel(ctx, t.snapshot, runID)
		if err != nil {
			return fail(err.Error(), err.Error()), nil
		}
		raw, _ := json.Marshal(map[string]any{
			"episode_run_id":   view.ID,
			"status":           view.Status,
			"cancel_requested": view.CancelRequested,
		})
		return harness.ToolResult{
			CallID:     call.ID,
			Status:     "completed",
			Data:       raw,
			SideEffect: "none",
			Complete:   true,
		}, nil
	default:
		return fail("invalid_tool_input", fmt.Sprintf("unsupported background_task action %q", action)), nil
	}
}

func mapDomainError(err error) error {
	if err == nil {
		return nil
	}
	var te *run.ToolError
	if errors.As(err, &te) {
		if te.Detail != "" {
			return harness.ToolFailureDetail(te.Code, te.Effect, te.Detail)
		}
		return harness.ToolFailure(te.Code, te.Effect)
	}
	switch {
	case errors.Is(err, storage.ErrInvalid):
		return harness.ErrInvalid
	case errors.Is(err, storage.ErrConflict):
		return harness.ErrConflict
	case errors.Is(err, storage.ErrWorkspace):
		return harness.ErrWorkspace
	case errors.Is(err, storage.ErrIntegrity):
		return harness.ErrIntegrity
	case errors.Is(err, run.ErrOverflow):
		return harness.ErrOverflow
	case errors.Is(err, run.ErrBudget):
		return harness.ErrBudget
	case errors.Is(err, run.ErrUnavailable):
		return harness.ErrUnavailable
	case errors.Is(err, run.ErrTool):
		return harness.ErrTool
	default:
		return err
	}
}
