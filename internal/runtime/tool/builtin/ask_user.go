package builtin

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/domain/storage"
)

func askUser(ctx context.Context, s run.Snapshot, call run.Call, args map[string]any) (run.ToolResult, error) {
	if run.RejectAskUser(ctx) {
		return invalidAskUser("Only one ask_user call is allowed per step; combine up to 4 questions into a single ask_user call."), nil
	}
	rawList, ok := args["questions"].([]any)
	if !ok || len(rawList) < 1 || len(rawList) > 4 {
		return invalidAskUser("ask_user requires 1 to 4 questions."), nil
	}
	questions := make([]run.Question, 0, len(rawList))
	usedIDs := map[string]bool{}
	for _, item := range rawList {
		m, ok := item.(map[string]any)
		if !ok {
			return invalidAskUser("Each question must be an object."), nil
		}
		id, _ := m["id"].(string)
		id = strings.TrimSpace(id)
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
			candidate := fmt.Sprintf("q%d", nextAuto)
			nextAuto++
			if !usedIDs[candidate] {
				usedIDs[candidate] = true
				return candidate
			}
		}
	}
	for i, item := range rawList {
		m := item.(map[string]any)
		id := strings.TrimSpace(stringField(m, "id"))
		if id == "" {
			id = allocID()
		}
		header := strings.TrimSpace(stringField(m, "header"))
		prompt := strings.TrimSpace(stringField(m, "prompt"))
		qType := strings.TrimSpace(stringField(m, "type"))
		if prompt == "" {
			return invalidAskUser(fmt.Sprintf("Question %d prompt must not be empty.", i+1)), nil
		}
		required := true
		if v, exists := m["required"].(bool); exists {
			required = v
		}
		q := run.Question{
			ID:       id,
			Header:   header,
			Prompt:   prompt,
			Type:     qType,
			Required: required,
		}
		switch qType {
		case "single_select", "multi_select":
			rawOpts, ok := m["options"].([]any)
			if !ok || len(rawOpts) < 2 || len(rawOpts) > 6 {
				return invalidAskUser(fmt.Sprintf("Question %q (%s) must provide 2 to 6 options.", id, qType)), nil
			}
			seenLabels := map[string]bool{}
			opts := make([]run.QuestionOption, 0, len(rawOpts))
			for _, rawOpt := range rawOpts {
				om, ok := rawOpt.(map[string]any)
				if !ok {
					return invalidAskUser(fmt.Sprintf("Question %q has an invalid option.", id)), nil
				}
				label := strings.TrimSpace(stringField(om, "label"))
				if label == "" {
					return invalidAskUser(fmt.Sprintf("Question %q option label must not be empty.", id)), nil
				}
				if seenLabels[label] {
					return invalidAskUser(fmt.Sprintf("Question %q has duplicate option label %q.", id, label)), nil
				}
				seenLabels[label] = true
				opts = append(opts, run.QuestionOption{
					Label:       label,
					Description: strings.TrimSpace(stringField(om, "description")),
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
	if !s.Interactive {
		data, _ := json.Marshal(map[string]any{
			"status":  "unavailable",
			"reason":  "non_interactive",
			"message": "This session is running in non-interactive mode; proceed with reasonable defaults and state any assumptions clearly.",
		})
		return run.ToolResult{
			CallID:     call.ID,
			Status:     "completed",
			Data:       data,
			SideEffect: "none",
			Complete:   true,
			SourceRefs: []storage.Ref{},
		}, nil
	}
	nativeID := call.NativeID
	if nativeID == "" {
		nativeID = call.ID
	}
	return run.ToolResult{
		CallID:     call.ID,
		Status:     "waiting_input",
		SideEffect: "none",
		Complete:   false,
		SourceRefs: []storage.Ref{},
		Interaction: &run.PendingInteraction{
			CallID:          call.ID,
			ToolCallID:      nativeID,
			ResponseEventID: call.ResponseEventID,
			Questions:       questions,
		},
	}, nil
}

func stringField(m map[string]any, key string) string {
	v, _ := m[key].(string)
	return v
}

func invalidAskUser(detail string) run.ToolResult {
	raw, _ := json.Marshal(map[string]string{"error_detail": detail})
	return run.ToolResult{
		Status:     "failed",
		Error:      "invalid_tool_input",
		SideEffect: "none",
		Complete:   true,
		SourceRefs: []storage.Ref{},
		Data:       raw,
	}
}
