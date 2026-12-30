package run

import (
	"errors"
	"time"
)

var (
	ErrScheduleLimitExceeded = errors.New("schedule_limit_exceeded")
	ErrNotCompanionSession   = errors.New("not_companion_primary_session")
)

const (
	ScheduleTool      = "schedule"
	DeliverUpdateTool = "deliver_update"

	ScheduleKindOnce          = "once"
	ScheduleKindCron          = "cron"
	ScheduleKindConsolidation = "consolidation"

	DeliveryLevelUrgent = "urgent"
	DeliveryLevelNormal = "normal"
	DeliveryLevelDigest = "digest"
	DeliveryLevelSilent = "silent"

	DeliveryDispositionDelivered = "delivered"
	DeliveryDispositionDigest    = "digest"
	DeliveryDispositionSilent    = "silent"

	DefaultCompanionTimezone            = "Asia/Shanghai"
	DefaultMaxDailyAmbientRuns   uint32 = 48
	DefaultMaxDailyAmbientTokens uint64 = 500000
	MaxSchedulesPerCompanion            = 20
	MaxPendingDigestItems               = 50
	MaxCooldownSeconds                  = 7 * 24 * 3600
	DefaultCooldownSeconds              = 3600
	MaxScheduleConsecutiveFails         = 3
)

// CompanionPolicy holds governance and daily ambient budget state for a
// (space_id, actor_id, agent_id) companion_primary session.
type CompanionPolicy struct {
	SpaceID               string    `json:"space_id"`
	ActorID               string    `json:"actor_id"`
	AgentID               string    `json:"agent_id"`
	Paused                bool      `json:"paused"`
	Timezone              string    `json:"timezone"`
	QuietHoursStart       string    `json:"quiet_hours_start,omitempty"`
	QuietHoursEnd         string    `json:"quiet_hours_end,omitempty"`
	MaxDailyAmbientRuns   uint32    `json:"max_daily_ambient_runs"`
	MaxDailyAmbientTokens uint64    `json:"max_daily_ambient_tokens"`
	BudgetDay             string    `json:"budget_day"`
	UsedDailyRuns         uint32    `json:"used_daily_runs"`
	UsedDailyTokens       uint64    `json:"used_daily_tokens"`
	UpdatedAt             time.Time `json:"updated_at"`
}

// CompanionPolicyPatch specifies mutable companion policy fields.
type CompanionPolicyPatch struct {
	Paused                *bool   `json:"paused,omitempty"`
	Timezone              *string `json:"timezone,omitempty"`
	QuietHoursStart       *string `json:"quiet_hours_start,omitempty"`
	QuietHoursEnd         *string `json:"quiet_hours_end,omitempty"`
	MaxDailyAmbientRuns   *uint32 `json:"max_daily_ambient_runs,omitempty"`
	MaxDailyAmbientTokens *uint64 `json:"max_daily_ambient_tokens,omitempty"`
}

// CompanionSchedule describes a recurring cron/consolidation or one-shot timer
// attached to a companion_primary session.
type CompanionSchedule struct {
	ID                  string     `json:"id"`
	SpaceID             string     `json:"space_id"`
	ActorID             string     `json:"actor_id"`
	AgentID             string     `json:"agent_id"`
	PrimarySessionID    string     `json:"primary_session_id"`
	Name                string     `json:"name"`
	Kind                string     `json:"kind"`
	Spec                string     `json:"spec"`
	TaskPrompt          string     `json:"task_prompt"`
	ConsumeDigest       bool       `json:"consume_digest"`
	Subagent            string     `json:"subagent,omitempty"`
	Enabled             bool       `json:"enabled"`
	NextFireAt          *time.Time `json:"next_fire_at,omitempty"`
	ActiveRunID         string     `json:"active_run_id,omitempty"`
	ConsecutiveFailures uint16     `json:"consecutive_failures"`
	LastFiredAt         *time.Time `json:"last_fired_at,omitempty"`
	LastStatus          string     `json:"last_status,omitempty"`
	CreatedAt           time.Time  `json:"created_at"`
	UpdatedAt           time.Time  `json:"updated_at"`
}

// CompanionScheduleCreateInput defines parameters for creating a schedule.
type CompanionScheduleCreateInput struct {
	Name          string `json:"name"`
	Kind          string `json:"kind"`
	Spec          string `json:"spec"`
	TaskPrompt    string `json:"task_prompt"`
	ConsumeDigest bool   `json:"consume_digest,omitempty"`
	Subagent      string `json:"subagent,omitempty"`
	Enabled       *bool  `json:"enabled,omitempty"`
}

// CompanionSchedulePatch defines mutable fields when updating a schedule.
type CompanionSchedulePatch struct {
	Name          *string `json:"name,omitempty"`
	Spec          *string `json:"spec,omitempty"`
	TaskPrompt    *string `json:"task_prompt,omitempty"`
	ConsumeDigest *bool   `json:"consume_digest,omitempty"`
	Subagent      *string `json:"subagent,omitempty"`
	Enabled       *bool   `json:"enabled,omitempty"`
}

// ValidSubagentAlias checks whether alias matches ^[a-z][a-z0-9_-]{0,63}$.
func ValidSubagentAlias(alias string) bool {
	if len(alias) == 0 || len(alias) > 64 {
		return false
	}
	if alias[0] < 'a' || alias[0] > 'z' {
		return false
	}
	for i := 1; i < len(alias); i++ {
		c := alias[i]
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_' || c == '-' {
			continue
		}
		return false
	}
	return true
}

// CompanionDigestItem represents a buffered non-urgent finding waiting to be
// summarized into a briefing run with consume_digest = true.
type CompanionDigestItem struct {
	ID              string    `json:"id"`
	SpaceID         string    `json:"space_id"`
	ActorID         string    `json:"actor_id"`
	AgentID         string    `json:"agent_id"`
	SourceRunID     string    `json:"source_run_id"`
	TopicKey        string    `json:"topic_key"`
	MarkdownItem    string    `json:"markdown_item"`
	ReferenceURI    string    `json:"reference_uri,omitempty"`
	ConsumedByRunID string    `json:"consumed_by_run_id,omitempty"`
	CreatedAt       time.Time `json:"created_at"`
}

// DeliverUpdateInput is passed by background_episode runs invoking deliver_update.
type DeliverUpdateInput struct {
	Level           string         `json:"level"`
	Text            string         `json:"text,omitempty"`
	Capsule         HandoffCapsule `json:"capsule,omitempty"`
	TopicKey        string         `json:"topic_key,omitempty"`
	CooldownSeconds *int           `json:"cooldown_seconds,omitempty"`
	ReferenceURI    string         `json:"reference_uri,omitempty"`
	NotifyEmail     *bool          `json:"notify_email,omitempty"`
}

// DeliverUpdateResult reports the outcome of deliver_update back to the episode.
type DeliverUpdateResult struct {
	Delivered     bool       `json:"delivered"`
	Level         string     `json:"level"`
	Disposition   string     `json:"disposition,omitempty"`
	Reason        string     `json:"reason,omitempty"`
	CooldownUntil *time.Time `json:"cooldown_until,omitempty"`
	DigestItemID  string     `json:"digest_item_id,omitempty"`
	EmailSent     bool       `json:"email_sent,omitempty"`
	Buffered      bool       `json:"buffered,omitempty"`
}
