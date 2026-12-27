package run

import (
	"context"
	"encoding/json"
	"time"

	"github.com/imalimin/mass/internal/domain/storage"
)

type Range struct {
	Offset    *int64 `json:"offset,omitempty"`
	Length    *int64 `json:"length,omitempty"`
	StartLine *int   `json:"start_line,omitempty"`
	EndLine   *int   `json:"end_line,omitempty"`
}
type SkillResource struct {
	Path      string `json:"path"`
	ObjectID  string `json:"object_id"`
	SHA256    string `json:"sha256"`
	Size      int64  `json:"size"`
	MediaType string `json:"media_type"`
	Package   bool   `json:"package,omitempty"`
}
type Attachment struct {
	ID        string      `json:"id"`
	SessionID string      `json:"session_id"`
	Name      string      `json:"name"`
	MediaType string      `json:"media_type"`
	Size      int64       `json:"size"`
	Path      string      `json:"path,omitempty"`
	Width     int         `json:"width,omitempty"`
	Height    int         `json:"height,omitempty"`
	Ref       storage.Ref `json:"ref"`
}
type PlanStep struct {
	ID     string `json:"id"`
	Title  string `json:"title"`
	Status string `json:"status"`
}
type Plan struct {
	Revision int64      `json:"revision"`
	Steps    []PlanStep `json:"steps"`
}
type ToolPolicy struct {
	Version             string `json:"version"`
	MaxCodeBytes        int    `json:"max_code_bytes,omitempty"`
	TimeoutMS           int64  `json:"timeout_ms"`
	MaxInputBytes       int64  `json:"max_input_bytes,omitempty"`
	MaxOutputBytes      int64  `json:"max_output_bytes,omitempty"`
	MaxFileOperations   int    `json:"max_file_operations,omitempty"`
	MaxNetworkRequests  int    `json:"max_network_requests,omitempty"`
	MaxNetworkBodyBytes int64  `json:"max_network_body_bytes,omitempty"`
	MaxLogBytes         int    `json:"max_log_bytes"`
}

const CommandTool = "run_command"
const AskUserTool = "ask_user"
const SubagentTool = "run_subagent"
const CompactContextTool = "compact_context"
const WebTool = "web"
const BackgroundTaskTool = "background_task"

const (
	SessionKindStandard          = "standard"
	SessionKindCompanionPrimary  = "companion_primary"
	SessionKindBackgroundEpisode = "background_episode"

	RunLaneInteractive = "interactive"
	RunLaneAmbient     = "ambient"
)

func NormalizeSessionKind(kind string) string {
	switch kind {
	case SessionKindCompanionPrimary, SessionKindBackgroundEpisode:
		return kind
	default:
		return SessionKindStandard
	}
}

func NormalizeRunLane(lane string) string {
	if lane == RunLaneAmbient {
		return RunLaneAmbient
	}
	return RunLaneInteractive
}

// ContextTools aligns the compact_context built-in tool with the compression policy.
func ContextTools(tools []ToolSpec, compression string) []ToolSpec {
	for i, t := range tools {
		if t.Name == CompactContextTool {
			if compression == "summary" {
				return tools
			}
			return append(tools[:i:i], tools[i+1:]...)
		}
	}
	if compression == "summary" {
		return append(tools[:len(tools):len(tools)], ToolSpec{Name: CompactContextTool, Version: "1"})
	}
	return tools
}

type rejectCompactKey struct{}

func WithRejectCompact(ctx context.Context) context.Context {
	return context.WithValue(ctx, rejectCompactKey{}, true)
}

func RejectCompact(ctx context.Context) bool {
	v, _ := ctx.Value(rejectCompactKey{}).(bool)
	return v
}

type ToolLimitRejection struct {
	Ordinal int
	Total   int
	Limit   int
}

type rejectToolLimitKey struct{}

// WithRejectToolLimit marks a tool call past MaxToolCallsPerStep so the
// dispatcher returns a recoverable tool_limit_exceeded result instead of
// executing it or failing the run with model_protocol_error.
func WithRejectToolLimit(ctx context.Context, ordinal, total, limit int) context.Context {
	return context.WithValue(ctx, rejectToolLimitKey{}, ToolLimitRejection{
		Ordinal: ordinal,
		Total:   total,
		Limit:   limit,
	})
}

func RejectToolLimit(ctx context.Context) (ToolLimitRejection, bool) {
	v, ok := ctx.Value(rejectToolLimitKey{}).(ToolLimitRejection)
	return v, ok
}

const (
	SubagentModeReadOnly  = "read_only"
	SubagentModeWorkspace = "workspace"
)

type SubagentOutput struct {
	SubagentID   string   `json:"subagent_id"`
	Role         string   `json:"role,omitempty"`
	AgentAlias   string   `json:"agent_alias,omitempty"`
	AgentID      string   `json:"agent_id,omitempty"`
	VersionID    string   `json:"version_id,omitempty"`
	ResumedFrom  string   `json:"resumed_from,omitempty"`
	Mode         string   `json:"mode"`
	Status       string   `json:"status"`
	Summary      string   `json:"summary,omitempty"`
	Truncated    bool     `json:"truncated,omitempty"`
	StepsUsed    int      `json:"steps_used"`
	DurationMS   int64    `json:"duration_ms"`
	Usage        Usage    `json:"usage"`
	TouchedFiles []string `json:"touched_files,omitempty"`
	Error        string   `json:"error,omitempty"`
	ErrorDetail  string   `json:"error_detail,omitempty"`
}

type SubagentProgress struct {
	SubagentID     string `json:"subagent_id"`
	ParentCallID   string `json:"parent_call_id"`
	Role           string `json:"role,omitempty"`
	AgentAlias     string `json:"agent_alias,omitempty"`
	ResumedFrom    string `json:"resumed_from,omitempty"`
	Mode           string `json:"mode"`
	Status         string `json:"status"`
	StepsCompleted int    `json:"steps_completed"`
	ActiveTool     string `json:"active_tool,omitempty"`
	Usage          Usage  `json:"usage"`
	DurationMS     int64  `json:"duration_ms"`
	Error          string `json:"error,omitempty"`
}

const (
	DefaultInteractionTimeoutSeconds = 7200
	MaxInteractionTimeoutSeconds     = 604800
)

type QuestionOption struct {
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
}

type Question struct {
	ID          string           `json:"id"`
	Header      string           `json:"header,omitempty"`
	Prompt      string           `json:"prompt"`
	Type        string           `json:"type"`
	Options     []QuestionOption `json:"options,omitempty"`
	AllowCustom bool             `json:"allow_custom"`
	Required    bool             `json:"required"`
}

type PendingInteraction struct {
	CallID          string     `json:"call_id"`
	ToolCallID      string     `json:"tool_call_id,omitempty"`
	ResponseEventID string     `json:"response_event_id,omitempty"`
	Questions       []Question `json:"questions"`
	PausedAt        time.Time  `json:"paused_at"`
	ExpiresAt       time.Time  `json:"expires_at"`
}

type InteractionAnswerItem struct {
	QuestionID string   `json:"question_id"`
	Selected   []string `json:"selected,omitempty"`
	CustomText string   `json:"custom_text,omitempty"`
	Text       string   `json:"text,omitempty"`
}

type AnswerInput struct {
	Key     string                  `json:"idempotency_key"`
	CallID  string                  `json:"call_id,omitempty"`
	Skipped bool                    `json:"skipped,omitempty"`
	Answers []InteractionAnswerItem `json:"answers,omitempty"`
	Note    string                  `json:"note,omitempty"`
}

type WaitingInputError struct {
	Interaction PendingInteraction
}

func (e *WaitingInputError) Error() string { return "waiting_input" }

type rejectAskUserKey struct{}

// WithRejectAskUser marks a step containing multiple ask_user calls so builtin
// returns a recoverable invalid_tool_input result instead of pausing.
func WithRejectAskUser(ctx context.Context) context.Context {
	return context.WithValue(ctx, rejectAskUserKey{}, true)
}

func RejectAskUser(ctx context.Context) bool {
	v, _ := ctx.Value(rejectAskUserKey{}).(bool)
	return v
}

// BuildInteractionToolResult constructs the deterministic ToolResult backfilled
// when a waiting_input interaction is answered, skipped, or times out.
func BuildInteractionToolResult(callID, status string, answers []InteractionAnswerItem, note string) ToolResult {
	payload := map[string]any{
		"status": status,
	}
	switch status {
	case "answered":
		if answers == nil {
			answers = []InteractionAnswerItem{}
		}
		payload["answers"] = answers
		if note != "" {
			payload["note"] = note
		}
	case "skipped":
		if note != "" {
			payload["note"] = note
		}
		payload["message"] = "User skipped the questions; proceed with reasonable defaults and clearly state any assumptions."
	case "timed_out":
		payload["message"] = "User did not respond before the wait timeout; proceed with reasonable defaults and clearly state any assumptions."
	}
	raw, _ := json.Marshal(payload)
	return ToolResult{
		CallID:     callID,
		Status:     "completed",
		Data:       raw,
		SideEffect: "none",
		Complete:   true,
		SourceRefs: []storage.Ref{},
	}
}

// NetworkFailure retains historical code-tool network failure fields when replaying archived tool results.
type NetworkFailure struct {
	RequestNo  int    `json:"request_no"`
	Method     string `json:"method"`
	Host       string `json:"host"`
	Phase      string `json:"phase"`
	Code       string `json:"code"`
	Cause      string `json:"cause"`
	SideEffect string `json:"side_effect"`
	HTTPStatus int    `json:"http_status,omitempty"`
}

type ToolError struct {
	Code   string
	Effect string
	Detail string
}

func (e *ToolError) Error() string          { return e.Code }
func ToolFailure(code, effect string) error { return &ToolError{Code: code, Effect: effect} }
func ToolFailureDetail(code, effect, detail string) error {
	return &ToolError{Code: code, Effect: effect, Detail: detail}
}
