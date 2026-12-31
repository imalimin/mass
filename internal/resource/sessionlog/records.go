// Package sessionlog owns the durable records for a conversation.
package sessionlog

import (
	"encoding/json"
	"time"

	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/domain/storage"
	"github.com/imalimin/mass/internal/resource/trace"
)

const (
	SessionCreated            = "session_created"
	RunAccepted               = "run_accepted"
	ModelStep                 = "model_step"
	ContextSummary            = "context_summary"
	SubagentRun               = "subagent_run"
	RunWaiting                = "run_waiting"
	InteractionAnswered       = "interaction_answered"
	RunFinished               = "run_finished"
	WorkspaceSnapshotAttached = "workspace_snapshot_attached"
	AttachmentAdded           = "attachment_added"
	WorkspaceRestored         = "workspace_restored"
	SystemReminder            = "system_reminder"
	PublishPlanned            = "creativity_publish_planned"
	PublishCompleted          = "creativity_publish_completed"
	ProactiveDelivery         = "proactive_delivery"
	CoreMemorySync            = "core_memory_sync"
	DefinitionUpdated         = "definition_updated"
)

type Header struct {
	Seq   int64  `json:"seq"`
	Type  string `json:"type"`
	Role  string `json:"role"`
	RunID string `json:"run_id,omitempty"`
}

type Created struct {
	Header
	DraftRevision             int64                   `json:"draft_revision,omitempty"`
	DraftSkillPackages        []run.DraftSkillPackage `json:"draft_skill_packages,omitempty"`
	AgentSourceSpaceID        string                  `json:"agent_source_space_id,omitempty"`
	AgentName                 string                  `json:"agent_name,omitempty"`
	Creativity                *run.Creativity         `json:"creativity,omitempty"`
	SchemaVersion             int                     `json:"schema_version"`
	SessionID                 string                  `json:"session_id"`
	SpaceID                   string                  `json:"space_id"`
	AgentID                   string                  `json:"agent_id"`
	VersionID                 string                  `json:"version_id"`
	VersionLabel              string                  `json:"version_label,omitempty"`
	Kind                      string                  `json:"kind,omitempty"`
	ParentSessionID           string                  `json:"parent_session_id,omitempty"`
	ActorID                   string                  `json:"actor_id"`
	Title                     string                  `json:"title"`
	EventID                   string                  `json:"event_id"`
	Interactive               bool                    `json:"interactive,omitempty"`
	InteractionTimeoutSeconds int                     `json:"interaction_timeout_seconds,omitempty"`
	CreatedAt                 time.Time               `json:"created_at"`
	Definition                Definition              `json:"definition"`
}

type Definition struct {
	Instructions    string                   `json:"instructions"`
	ModelConfigID   string                   `json:"model_config_id"`
	EpisodeModel    *run.ModelConfig         `json:"episode_model,omitempty"`
	Skills          []run.Skill              `json:"skills"`
	Subagents       []run.SubagentDefinition `json:"subagents,omitempty"`
	Tools           []string                 `json:"tools"`
	Limits          Limits                   `json:"limits"`
	Compression     string                   `json:"compression"`
	MaxInputTokens  int                      `json:"max_input_tokens"`
	OutputTokens    int                      `json:"reserved_output_tokens"`
	Debug           bool                     `json:"debug"`
	Platform        string                   `json:"platform"`
	PlatformVersion string                   `json:"platform_version"`
}

type Limits struct {
	MaxSteps       int `json:"max_steps"`
	TimeoutSeconds int `json:"timeout_seconds"`
}

func FixedDefinition(d run.Definition) Definition {
	tools := make([]string, 0, len(d.Tools))
	for _, t := range d.Tools {
		tools = append(tools, t.Name)
	}
	return Definition{Instructions: d.Instructions, ModelConfigID: d.Model.ID, EpisodeModel: d.EpisodeModel, Skills: d.Skills, Subagents: d.Subagents,
		Tools: tools, Limits: Limits{MaxSteps: d.MaxSteps, TimeoutSeconds: d.TimeoutSeconds},
		Compression: d.Compression, MaxInputTokens: d.MaxInputTokens, OutputTokens: d.OutputTokens,
		Debug: d.Debug, Platform: d.Platform, PlatformVersion: d.PlatformVersion}
}

func (d Definition) Runtime(agent, version string) run.Definition {
	tools := make([]run.ToolSpec, 0, len(d.Tools))
	for _, name := range d.Tools {
		tools = append(tools, run.ToolSpec{Name: name, Version: "1"})
	}
	return run.Definition{AgentID: agent, VersionID: version, Model: run.ModelConfig{ID: d.ModelConfigID}, EpisodeModel: d.EpisodeModel,
		Instructions: d.Instructions, Skills: d.Skills, Subagents: d.Subagents, Tools: tools, MaxSteps: d.Limits.MaxSteps,
		TimeoutSeconds: d.Limits.TimeoutSeconds, Compression: d.Compression, MaxInputTokens: d.MaxInputTokens,
		OutputTokens: d.OutputTokens, Debug: d.Debug, Platform: d.Platform, PlatformVersion: d.PlatformVersion}
}

type Message struct {
	Text        string           `json:"text"`
	Attachments []run.Attachment `json:"attachments"`
}

type Attachment struct {
	Header
	Value run.Attachment `json:"attachment"`
}

type Restored struct {
	Header
	EventID    string    `json:"event_id"`
	OccurredAt time.Time `json:"occurred_at"`
	SnapshotID string    `json:"snapshot_id"`
	Reason     string    `json:"reason"`
}

// Reminder persists a role="user" <system-reminder> record in session.jsonl so
// that replays preserve exact prefix-cache bytes and upgrades are only reminded
// once per version change.
type Reminder struct {
	Header
	EventID    string                    `json:"event_id"`
	OccurredAt time.Time                 `json:"occurred_at"`
	Kind       string                    `json:"kind"`
	Content    string                    `json:"content"`
	Skills     []run.BuiltinSkillUpgrade `json:"skills,omitempty"`
}

type Planned struct {
	Header
	Plan run.CreativityPublishPlan `json:"plan"`
}

type Published struct {
	Header
	Publication run.CreativityPublication `json:"publication"`
}

type Accepted struct {
	Header
	AcceptedAt                time.Time `json:"accepted_at"`
	RequestKey                string    `json:"request_key"`
	RequestDigest             string    `json:"request_digest"`
	ActorID                   string    `json:"actor_id"`
	MessageID                 string    `json:"message_id"`
	UserEventID               string    `json:"user_event_id"`
	EventID                   string    `json:"event_id"`
	Execution                 Execution `json:"execution"`
	Message                   Message   `json:"message"`
	BaseSnapshotID            *string   `json:"base_snapshot_id"`
	Interactive               bool      `json:"interactive,omitempty"`
	InteractionTimeoutSeconds int       `json:"interaction_timeout_seconds,omitempty"`

	WorkspaceCleanup bool   `json:"workspace_cleanup,omitempty"`
	Lane             string `json:"lane,omitempty"`
}

type Execution struct {
	Build         string          `json:"build"`
	Model         run.ModelConfig `json:"model"`
	Tools         []run.ToolSpec  `json:"tools"`
	ToolPolicy    run.ToolPolicy  `json:"tool_policy"`
	ModelAttempts int             `json:"model_attempts"`
}

type Step struct {
	Header
	SubagentID        string          `json:"subagent_id,omitempty"`
	ParentCallID      string          `json:"parent_call_id,omitempty"`
	Step              int             `json:"step"`
	AttemptID         string          `json:"attempt_id"`
	RetryOf           string          `json:"retry_of,omitempty"`
	Purpose           string          `json:"purpose"`
	StartedAt         time.Time       `json:"started_at"`
	StartID           string          `json:"start_event_id"`
	EventID           string          `json:"event_id"`
	MessageID         string          `json:"message_id"`
	ProjectionEventID string          `json:"projection_event_id"`
	Component         string          `json:"component,omitempty"`
	Context           *run.Prepared   `json:"context,omitempty"`
	NativeMessage     json.RawMessage `json:"native_message,omitempty"`
	Model             trace.Model     `json:"model"`
	Tools             []Tool          `json:"tools"`
}

type Tool struct {
	Role         string          `json:"role"`
	ToolCallID   string          `json:"tool_call_id"`
	CallID       string          `json:"call_id"`
	Name         string          `json:"name"`
	Status       string          `json:"status"`
	DurationMS   *int64          `json:"duration_ms"`
	Result       json.RawMessage `json:"result,omitempty"`
	Artifact     *run.Artifact   `json:"artifact,omitempty"`
	ArtifactSize int64           `json:"artifact_size,omitempty"`
}

type Summary struct {
	Header
	SubagentID   string             `json:"subagent_id,omitempty"`
	ParentCallID string             `json:"parent_call_id,omitempty"`
	EventID      string             `json:"event_id"`
	ContentID    string             `json:"content_id"`
	Summary      run.ContextSummary `json:"summary"`
}

type Subagent struct {
	Header
	UserEventID      string       `json:"user_event_id"`
	SubagentID       string       `json:"subagent_id"`
	ParentCallID     string       `json:"parent_call_id"`
	ParentSubagentID string       `json:"parent_subagent_id,omitempty"`
	Depth            int          `json:"depth"`
	SubagentRole     string       `json:"subagent_role,omitempty"`
	Mode             string       `json:"mode"`
	Tools            []string     `json:"tools"`
	Task             string       `json:"task"`
	Instructions     string       `json:"instructions,omitempty"`
	AgentAlias       string       `json:"agent_alias,omitempty"`
	AgentID          string       `json:"agent_id,omitempty"`
	VersionID        string       `json:"version_id,omitempty"`
	ResumedFrom      string       `json:"resumed_from,omitempty"`
	StartedAt        time.Time    `json:"started_at"`
	FinishedAt       time.Time    `json:"finished_at"`
	DurationMS       int64        `json:"duration_ms"`
	Status           string       `json:"status"`
	Error            string       `json:"error,omitempty"`
	SideEffect       string       `json:"side_effect"`
	StepsUsed        int          `json:"steps_used"`
	FinalModelSeq    *int64       `json:"final_model_seq"`
	TouchedFiles     []string     `json:"touched_files,omitempty"`
	Usage            *trace.Usage `json:"usage,omitempty"`
}

type WorkspaceSnapshot struct {
	ID            string           `json:"id"`
	ArchiveSHA256 string           `json:"archive_sha256"`
	ArchiveSize   int64            `json:"archive_size"`
	Manifest      storage.Manifest `json:"manifest"`
}

type Waiting struct {
	Header
	EventID           string                 `json:"event_id"`
	CallID            string                 `json:"call_id"`
	StepsCompleted    int                    `json:"steps_completed"`
	Interaction       run.PendingInteraction `json:"interaction"`
	SnapshotError     string                 `json:"snapshot_error,omitempty"`
	WorkspaceSnapshot *WorkspaceSnapshot     `json:"workspace_snapshot"`
}

type Answered struct {
	Header
	EventID       string                      `json:"event_id"`
	AnsweredAt    time.Time                   `json:"answered_at"`
	RequestKey    string                      `json:"request_key,omitempty"`
	RequestDigest string                      `json:"request_digest,omitempty"`
	ActorID       string                      `json:"actor_id,omitempty"`
	CallID        string                      `json:"call_id"`
	ToolCallID    string                      `json:"tool_call_id,omitempty"`
	Status        string                      `json:"status"`
	Answers       []run.InteractionAnswerItem `json:"answers,omitempty"`
	Note          string                      `json:"note,omitempty"`
	Result        json.RawMessage             `json:"result"`
}

type Finished struct {
	Header
	Status            string             `json:"status"`
	EventID           string             `json:"event_id"`
	StartedAt         *time.Time         `json:"started_at"`
	FinishedAt        time.Time          `json:"finished_at"`
	DurationMS        *int64             `json:"duration_ms"`
	Error             *string            `json:"error"`
	Failure           *run.FailureDetail `json:"failure_detail,omitempty"`
	SnapshotError     string             `json:"snapshot_error,omitempty"`
	FinalModelSeq     *int64             `json:"final_model_seq"`
	WorkspaceSnapshot *WorkspaceSnapshot `json:"workspace_snapshot"`
}

// SnapshotAttached records a workspace snapshot committed via explicit retry
// after a run finished with snapshot_error, keeping session.jsonl strictly
// append-only without mutating the earlier run_finished line in place.
type SnapshotAttached struct {
	Header
	EventID           string            `json:"event_id"`
	OccurredAt        time.Time         `json:"occurred_at"`
	WorkspaceSnapshot WorkspaceSnapshot `json:"workspace_snapshot"`
}

// Delivery appends a finalized background episode result to its parent
// session log with an inline handoff capsule for seamless follow-up Q&A.
type Delivery struct {
	Header
	EventID         string             `json:"event_id"`
	MessageID       string             `json:"message_id"`
	DeliveredAt     time.Time          `json:"delivered_at"`
	SourceSessionID string             `json:"source_session_id"`
	SourceRunID     string             `json:"source_run_id"`
	Priority        string             `json:"priority"`
	Text            string             `json:"text"`
	Capsule         run.HandoffCapsule `json:"capsule"`
}

// MemorySync appends a system-pushed snapshot or delta of MEMORY.md to
// session.jsonl so long sessions retain core memory across compaction and
// multi-node updates without mutating Blocks[0] (preserving Prefix Cache).
type MemorySync struct {
	Header
	EventID  string    `json:"event_id"`
	SyncedAt time.Time `json:"synced_at"`
	Mode     string    `json:"mode"`
	Path     string    `json:"path"`
	SHA256   string    `json:"sha256"`
	Content  string    `json:"content"`
}

// DefinitionUpdate records an append-only Agent/Skill definition upgrade on a
// long-lived companion session without mutating earlier session.jsonl lines.
type DefinitionUpdate struct {
	Header
	EventID      string     `json:"event_id"`
	OccurredAt   time.Time  `json:"occurred_at"`
	AgentID      string     `json:"agent_id"`
	VersionID    string     `json:"version_id"`
	VersionLabel string     `json:"version_label,omitempty"`
	AgentName    string     `json:"agent_name,omitempty"`
	Definition   Definition `json:"definition"`
}

func (r Header) valid() bool {
	if r.Type == InteractionAnswered {
		return (r.Role == "user" || r.Role == "system") && storage.ValidShortID(r.RunID)
	}
	var role string
	switch r.Type {
	case SessionCreated, SubagentRun, RunWaiting, RunFinished, WorkspaceSnapshotAttached, AttachmentAdded, WorkspaceRestored, PublishPlanned, PublishCompleted, CoreMemorySync, DefinitionUpdated:
		role = "system"
	case RunAccepted, SystemReminder:
		role = "user"
	case ModelStep, ContextSummary, ProactiveDelivery:
		role = "assistant"
	default:
		return false
	}
	switch r.Type {
	case SessionCreated, AttachmentAdded, PublishPlanned, PublishCompleted, ProactiveDelivery, DefinitionUpdated:
		return r.Role == role && r.RunID == ""
	case WorkspaceRestored, SystemReminder, CoreMemorySync:
		return r.Role == role && (r.RunID == "" || storage.ValidShortID(r.RunID))
	default:
		return r.Role == role && storage.ValidShortID(r.RunID)
	}
}
