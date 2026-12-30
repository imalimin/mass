// Package attention implements Stage 3 multi-node periodic scheduling,
// budget/overlap guards, consolidation transcript injection, and circuit breaking.
package attention

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/imalimin/mass/internal/adapter/archive"
	"github.com/imalimin/mass/internal/app/identity"
	sessionapp "github.com/imalimin/mass/internal/app/session"
	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/resource/sessionlog"
)

const (
	defaultTickInterval         = 2 * time.Second
	defaultDueBatchSize         = 20
	maxConsolidationTranscript  = 32 << 10
	consolidationLookbackWindow = 24 * time.Hour
)

// Store captures the persistence and delivery operations used by ScheduleDispatcher.
type Store interface {
	DueCompanionSchedules(ctx context.Context, now time.Time, limit int) ([]run.CompanionSchedule, error)
	ClaimCompanionSchedule(ctx context.Context, sched run.CompanionSchedule, nextFire *time.Time, now time.Time) (bool, error)
	MarkScheduleSkipped(ctx context.Context, scheduleID, status string, now time.Time) error
	MarkScheduleActiveRun(ctx context.Context, scheduleID, runID string, now time.Time) error
	IsRunActive(ctx context.Context, runID string) (bool, error)
	CheckAndReserveAmbientBudget(ctx context.Context, space, actor, agentID string, now time.Time) (bool, string, run.CompanionPolicy, error)
	SettleActiveSchedules(ctx context.Context, now time.Time) ([]archive.SettledSchedule, error)
	DisableUserSpaceSchedules(ctx context.Context, space, actor string) error
	PendingDigestItems(ctx context.Context, space, actor, agentID string, limit int) ([]run.CompanionDigestItem, error)
	RecentPrimaryTranscript(ctx context.Context, space, primarySessionID string, since time.Time, maxBytes int) (string, bool, error)
	DeliverToParent(ctx context.Context, space, parentSessionID string, d sessionlog.Delivery, idempotencyKey string) (bool, error)
	GetCompanionPolicy(ctx context.Context, actor, space, sessionID string) (run.CompanionPolicy, error)
}

// AccessChecker verifies that actor still holds active membership in space.
type AccessChecker interface {
	CheckAccess(ctx context.Context, actor, space string) error
}

// EpisodeSpawner enqueues a scheduled background_episode run.
type EpisodeSpawner interface {
	SpawnBackgroundEpisode(ctx context.Context, actor, space, parentSessionID string, in sessionapp.SpawnEpisodeInput) (run.EpisodeView, error)
}

// ScheduleDispatcher polls MariaDB for due companion_schedules and settles
// finished active_run_id rows across multiple stateless nodes.
type ScheduleDispatcher struct {
	Store        Store
	Access       AccessChecker
	Spawner      EpisodeSpawner
	Logger       *slog.Logger
	TickInterval time.Duration
	Now          func() time.Time
}

func (d *ScheduleDispatcher) now() time.Time {
	if d.Now != nil {
		return d.Now().UTC()
	}
	return time.Now().UTC()
}

func (d *ScheduleDispatcher) logger() *slog.Logger {
	if d.Logger != nil {
		return d.Logger
	}
	return slog.Default()
}

// Run loops until ctx is cancelled.
func (d *ScheduleDispatcher) Run(ctx context.Context) {
	interval := d.TickInterval
	if interval <= 0 {
		interval = defaultTickInterval
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		tickCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		d.Tick(tickCtx)
		cancel()
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// Tick performs one settlement + due-schedule dispatch pass.
func (d *ScheduleDispatcher) Tick(ctx context.Context) {
	if d == nil || d.Store == nil || d.Spawner == nil {
		return
	}
	now := d.now()

	settled, err := d.Store.SettleActiveSchedules(ctx, now)
	if err != nil && ctx.Err() == nil {
		d.logger().Warn("companion schedule settlement pending", "error", err)
	}
	for _, item := range settled {
		if !item.CircuitTripped {
			continue
		}
		d.deliverCircuitTripped(ctx, item, now)
	}

	due, err := d.Store.DueCompanionSchedules(ctx, now, defaultDueBatchSize)
	if err != nil {
		if ctx.Err() == nil {
			d.logger().Warn("companion due schedules query pending", "error", err)
		}
		return
	}
	for _, sched := range due {
		if ctx.Err() != nil {
			return
		}
		d.processDueSchedule(ctx, sched, now)
	}
}

func (d *ScheduleDispatcher) processDueSchedule(ctx context.Context, sched run.CompanionSchedule, now time.Time) {
	tz := run.DefaultCompanionTimezone
	if pol, err := d.Store.GetCompanionPolicy(ctx, sched.ActorID, sched.SpaceID, sched.PrimarySessionID); err == nil && pol.Timezone != "" {
		tz = pol.Timezone
	}
	var nextFirePtr *time.Time
	if next, ok, err := run.NextScheduleFire(sched.Kind, sched.Spec, tz, now); err == nil && ok {
		nextFirePtr = &next
	}
	claimed, err := d.Store.ClaimCompanionSchedule(ctx, sched, nextFirePtr, now)
	if err != nil || !claimed {
		return
	}

	// 1. Live membership / permission re-check.
	if d.Access != nil {
		if err := d.Access.CheckAccess(ctx, sched.ActorID, sched.SpaceID); err != nil {
			if errors.Is(err, identity.ErrForbidden) || errors.Is(err, identity.ErrNotFound) {
				_ = d.Store.DisableUserSpaceSchedules(ctx, sched.SpaceID, sched.ActorID)
			}
			return
		}
	}

	// 2. Skip-on-Overrun if prior scheduled run is still active.
	if sched.ActiveRunID != "" {
		active, err := d.Store.IsRunActive(ctx, sched.ActiveRunID)
		if err != nil {
			return
		}
		if active {
			_ = d.Store.MarkScheduleSkipped(ctx, sched.ID, "skipped_overlap", now)
			return
		}
	}

	// 3. Consolidation 0-Token skip if primary session had no new user conversation.
	var transcript string
	if sched.Kind == run.ScheduleKindConsolidation {
		since := now.Add(-consolidationLookbackWindow)
		if sched.LastFiredAt != nil && sched.LastFiredAt.After(since) {
			since = *sched.LastFiredAt
		}
		var hasNew bool
		transcript, hasNew, err = d.Store.RecentPrimaryTranscript(ctx, sched.SpaceID, sched.PrimarySessionID, since, maxConsolidationTranscript)
		if err != nil {
			d.logger().Warn("consolidation transcript read failed", "schedule_id", sched.ID, "error", err)
			return
		}
		if !hasNew {
			_ = d.Store.MarkScheduleSkipped(ctx, sched.ID, "skipped_idle", now)
			return
		}
	}

	// 4. Governance pause & daily ambient budget reservation.
	allowed, skipReason, _, err := d.Store.CheckAndReserveAmbientBudget(ctx, sched.SpaceID, sched.ActorID, sched.AgentID, now)
	if err != nil {
		d.logger().Warn("companion budget check failed", "schedule_id", sched.ID, "error", err)
		return
	}
	if !allowed {
		_ = d.Store.MarkScheduleSkipped(ctx, sched.ID, skipReason, now)
		return
	}

	// 5. Build task prompt with consolidation transcript and/or pending digest items.
	var sb strings.Builder
	sb.WriteString(strings.TrimSpace(sched.TaskPrompt))
	if transcript != "" {
		sb.WriteString("\n\n<recent_primary_transcript>\n")
		sb.WriteString(transcript)
		sb.WriteString("\n</recent_primary_transcript>")
	}
	if sched.ConsumeDigest {
		items, err := d.Store.PendingDigestItems(ctx, sched.SpaceID, sched.ActorID, sched.AgentID, run.MaxPendingDigestItems)
		if err != nil {
			d.logger().Warn("pending digest query failed", "schedule_id", sched.ID, "error", err)
		} else if len(items) > 0 {
			sb.WriteString(fmt.Sprintf("\n\n<pending_digest_items count=\"%d\" note=\"When calling deliver_update(level='normal') to deliver this consolidated briefing, omit topic_key rather than copying an individual item's topic.\">\n", len(items)))
			for i, it := range items {
				sb.WriteString(fmt.Sprintf("%d. [%s]", i+1, it.CreatedAt.Format("2006-01-02 15:04 UTC")))
				if it.TopicKey != "" {
					sb.WriteString(" (topic: " + it.TopicKey + ")")
				}
				sb.WriteString("\n")
				sb.WriteString(strings.TrimSpace(it.MarkdownItem))
				if it.ReferenceURI != "" {
					sb.WriteString("\nRef: " + it.ReferenceURI)
				}
				sb.WriteString("\n\n")
			}
			sb.WriteString("</pending_digest_items>")
		} else {
			sb.WriteString("\n\n<pending_digest_items count=\"0\">(暂无待汇总的闲时发现条目)</pending_digest_items>")
		}
	}

	ep, err := d.Spawner.SpawnBackgroundEpisode(ctx, sched.ActorID, sched.SpaceID, sched.PrimarySessionID, sessionapp.SpawnEpisodeInput{
		Title:         sched.Name,
		Task:          sb.String(),
		Subagent:      sched.Subagent,
		ScheduleID:    sched.ID,
		ConsumeDigest: sched.ConsumeDigest,
	})
	if err != nil {
		if errors.Is(err, identity.ErrForbidden) || errors.Is(err, identity.ErrNotFound) {
			_ = d.Store.DisableUserSpaceSchedules(ctx, sched.SpaceID, sched.ActorID)
			return
		}
		_ = d.Store.MarkScheduleSkipped(ctx, sched.ID, "spawn_failed", now)
		d.logger().Warn("scheduled episode spawn failed", "schedule_id", sched.ID, "error", err)
		return
	}
	if err := d.Store.MarkScheduleActiveRun(ctx, sched.ID, ep.RunID, now); err != nil {
		d.logger().Warn("mark schedule active run failed", "schedule_id", sched.ID, "run_id", ep.RunID, "error", err)
	}
}

func (d *ScheduleDispatcher) deliverCircuitTripped(ctx context.Context, item archive.SettledSchedule, now time.Time) {
	reason := item.RunError
	if reason == "" {
		reason = item.RunStatus
	}
	text := fmt.Sprintf(
		"定时计划「%s」已连续失败 %d 次（最近错误：`%s`，Run ID：`%s`），系统已自动暂停该计划以防止持续空转。你可以查看后台执行记录排查问题，修复后在对话中让我重新启用。",
		item.Schedule.Name,
		item.Schedule.ConsecutiveFailures,
		reason,
		item.RunID,
	)
	delivery := sessionlog.Delivery{
		EventID:         uuid.NewString(),
		MessageID:       uuid.NewString(),
		DeliveredAt:     now,
		SourceSessionID: item.Schedule.PrimarySessionID,
		SourceRunID:     item.RunID,
		Priority:        run.DeliveryLevelNormal,
		Text:            text,
		Capsule: run.HandoffCapsule{
			TriggerKind: "schedule",
			TaskSummary: fmt.Sprintf("Schedule circuit breaker tripped: %s", item.Schedule.Name),
			KeyFacts:    []string{fmt.Sprintf("schedule_id=%s consecutive_failures=%d error=%s", item.Schedule.ID, item.Schedule.ConsecutiveFailures, reason)},
		},
	}
	deliverCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	_, _ = d.Store.DeliverToParent(deliverCtx, item.Schedule.SpaceID, item.Schedule.PrimarySessionID, delivery, "circuit:"+item.Schedule.ID+":"+item.RunID)
}
