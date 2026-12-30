package archive

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/imalimin/mass/internal/app/identity"
	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/domain/storage"
	"github.com/imalimin/mass/internal/journal"
	"github.com/imalimin/mass/internal/notify"
	"github.com/imalimin/mass/internal/resource/sessionlog"
)

const (
	maxScheduleNameBytes   = 100
	maxSchedulePromptBytes = 16384
	maxTopicKeyBytes       = 128
	maxDigestItemBytes     = 16384
)

type defaultScheduleSpec struct {
	name          string
	kind          string
	spec          string
	consumeDigest bool
	prompt        string
}

var defaultCompanionSchedules = []defaultScheduleSpec{
	{
		name:          "早间简报",
		kind:          run.ScheduleKindCron,
		spec:          "30 8 * * *",
		consumeDigest: true,
		prompt:        "请整理一份简洁清晰的早间简报：先读取 $MASS_KNOWLEDGE_DIR/MEMORY.md（含 ## Active Reminders、## Focus Topics）与 $MASS_KNOWLEDGE_DIR/KNOWLEDGE.md 的相关进展，并汇总下方待消费的闲时发现条目（如有）。仅当有实质内容时调用 deliver_update(level=\"normal\") 向主会话投递；若完全无待办与新进展可调用 deliver_update(level=\"silent\") 静默退出。",
	},
	{
		name:          "闲时心跳",
		kind:          run.ScheduleKindCron,
		spec:          "0 */2 * * *",
		consumeDigest: false,
		prompt:        "执行例行闲时巡检：读取 $MASS_KNOWLEDGE_DIR/KNOWLEDGE.md 的 ## Agenda 检查是否有待推进的调研或跟进项。若无新任务或近期已处理过，直接调用 deliver_update(level=\"silent\") 1 步静默退出；若推进了调研并将结论写入 KNOWLEDGE.md，优先调用 deliver_update(level=\"digest\") 攒入早间简报，仅对确需立即告知用户的事项使用 normal/urgent。",
	},
	{
		name:          "夜间记忆整固",
		kind:          run.ScheduleKindConsolidation,
		spec:          "30 1 * * *",
		consumeDigest: false,
		prompt:        "回顾下方提供的最近主会话对话记录，将其中新增的长期用户偏好、关注主题与硬截止提醒用 edit_file 提炼更新到 $MASS_KNOWLEDGE_DIR/MEMORY.md，将长笔记与待跟进事项整理进 $MASS_KNOWLEDGE_DIR/KNOWLEDGE.md，并清理已过期的完成提醒。整固完成后调用 deliver_update(level=\"silent\") 静默结束，除非发现紧急遗漏。",
	},
}

// SettledSchedule describes a scheduled run that reached a terminal state and
// was settled by SettleActiveSchedules.
type SettledSchedule struct {
	Schedule       run.CompanionSchedule
	RunID          string
	RunStatus      string
	RunError       string
	TotalTokens    uint64
	CircuitTripped bool
}

func (r *Runtime) lookupCompanionPrimaryMeta(ctx context.Context, actor, space, sessionID string) (agentID, sessionActor string, err error) {
	if err := r.access(ctx, actor, space); err != nil {
		return "", "", err
	}
	if !storage.ValidShortID(sessionID) {
		return "", "", identity.ErrInvalid
	}
	var kind string
	err = r.DB.DB.QueryRowContext(ctx,
		"SELECT agent_id, actor_id, COALESCE(kind,'standard') FROM sessions WHERE space_id=? AND id=?",
		space, sessionID,
	).Scan(&agentID, &sessionActor, &kind)
	if err != nil {
		return "", "", notFound(err)
	}
	if sessionActor != actor {
		return "", "", identity.ErrForbidden
	}
	if kind != run.SessionKindCompanionPrimary {
		return "", "", run.ErrNotCompanionSession
	}
	return agentID, sessionActor, nil
}

// EnsureCompanionInitialized idempotently creates the companion_policies row
// for (space, actor, agentID) and seeds the 3 default companion_schedules ONLY
// when the policy row is inserted for the very first time (so deleting all
// schedules later will never re-seed them).
func (r *Runtime) EnsureCompanionInitialized(ctx context.Context, space, actor, agentID, primarySessionID string) (run.CompanionPolicy, error) {
	return r.ensureCompanionInitialized(ctx, space, actor, agentID, primarySessionID, nil)
}

// EnsureCompanionInitializedWithLimit creates the companion_policies row if
// missing, seeding max_daily_ambient_tokens from defaultMaxTokens when set.
func (r *Runtime) EnsureCompanionInitializedWithLimit(ctx context.Context, space, actor, agentID, primarySessionID string, defaultMaxTokens *uint64) (run.CompanionPolicy, error) {
	return r.ensureCompanionInitialized(ctx, space, actor, agentID, primarySessionID, defaultMaxTokens)
}

// SyncAgentMaxDailyAmbientTokens updates max_daily_ambient_tokens on existing
// companion_policies rows for (space, agentID) when an Agent version with an
// explicit companion.max_daily_ambient_tokens threshold is published.
func (r *Runtime) SyncAgentMaxDailyAmbientTokens(ctx context.Context, space, agentID string, maxTokens uint64) error {
	if r == nil || r.DB == nil || r.DB.DB == nil || maxTokens > 1000000000 {
		return nil
	}
	_, err := r.DB.DB.ExecContext(ctx,
		"UPDATE companion_policies SET max_daily_ambient_tokens=?, updated_at=? WHERE space_id=? AND agent_id=?",
		maxTokens, time.Now().UTC().Truncate(time.Microsecond), space, agentID,
	)
	return err
}

func (r *Runtime) ensureCompanionInitialized(ctx context.Context, space, actor, agentID, primarySessionID string, defaultMaxTokens *uint64) (run.CompanionPolicy, error) {
	if r == nil || r.DB == nil || r.DB.DB == nil {
		return run.CompanionPolicy{}, run.ErrUnavailable
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	today := run.CompanionBudgetDay(now, run.DefaultCompanionTimezone)
	maxTokens := run.DefaultMaxDailyAmbientTokens
	if defaultMaxTokens != nil && *defaultMaxTokens <= 1000000000 {
		maxTokens = *defaultMaxTokens
	}
	res, err := r.DB.DB.ExecContext(ctx,
		`INSERT IGNORE INTO companion_policies
		 (space_id, actor_id, agent_id, paused, timezone, quiet_hours_start, quiet_hours_end,
		  max_daily_ambient_runs, max_daily_ambient_tokens, budget_day, used_daily_runs, used_daily_tokens, updated_at)
		 VALUES (?, ?, ?, FALSE, ?, NULL, NULL, ?, ?, ?, 0, 0, ?)`,
		space, actor, agentID,
		run.DefaultCompanionTimezone,
		run.DefaultMaxDailyAmbientRuns,
		maxTokens,
		today,
		now,
	)
	if err != nil {
		return run.CompanionPolicy{}, err
	}
	if inserted, _ := res.RowsAffected(); inserted == 1 && storage.ValidShortID(primarySessionID) {
		for _, def := range defaultCompanionSchedules {
			nextFire, err := run.ValidateScheduleSpec(def.kind, def.spec, run.DefaultCompanionTimezone, now)
			if err != nil {
				continue
			}
			_, _ = r.DB.DB.ExecContext(ctx,
				`INSERT INTO companion_schedules
				 (id, space_id, actor_id, agent_id, primary_session_id, name, kind, spec, task_prompt,
				  consume_digest, enabled, next_fire_at, active_run_id, consecutive_failures, last_fired_at, last_status, created_at, updated_at)
				 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, TRUE, ?, NULL, 0, NULL, '', ?, ?)`,
				storage.NewShortID(), space, actor, agentID, primarySessionID,
				def.name, def.kind, def.spec, def.prompt,
				def.consumeDigest, nextFire, now, now,
			)
		}
	}
	return r.loadCompanionPolicy(ctx, space, actor, agentID, now)
}

func (r *Runtime) loadCompanionPolicy(ctx context.Context, space, actor, agentID string, now time.Time) (run.CompanionPolicy, error) {
	var p run.CompanionPolicy
	var qStart, qEnd sql.NullString
	var budgetDay time.Time
	err := r.DB.DB.QueryRowContext(ctx,
		`SELECT space_id, actor_id, agent_id, paused, timezone, quiet_hours_start, quiet_hours_end,
		        max_daily_ambient_runs, max_daily_ambient_tokens, budget_day, used_daily_runs, used_daily_tokens, updated_at
		 FROM companion_policies
		 WHERE space_id=? AND actor_id=? AND agent_id=?`,
		space, actor, agentID,
	).Scan(
		&p.SpaceID, &p.ActorID, &p.AgentID, &p.Paused, &p.Timezone, &qStart, &qEnd,
		&p.MaxDailyAmbientRuns, &p.MaxDailyAmbientTokens, &budgetDay,
		&p.UsedDailyRuns, &p.UsedDailyTokens, &p.UpdatedAt,
	)
	if err != nil {
		return run.CompanionPolicy{}, notFound(err)
	}
	if qStart.Valid {
		p.QuietHoursStart = qStart.String
	}
	if qEnd.Valid {
		p.QuietHoursEnd = qEnd.String
	}
	p.BudgetDay = budgetDay.Format("2006-01-02")
	p.UpdatedAt = p.UpdatedAt.UTC()

	today := run.CompanionBudgetDay(now, p.Timezone)
	if p.BudgetDay != today {
		_, _ = r.DB.DB.ExecContext(ctx,
			`UPDATE companion_policies
			 SET budget_day=?, used_daily_runs=0, used_daily_tokens=0, updated_at=?
			 WHERE space_id=? AND actor_id=? AND agent_id=? AND budget_day<>?`,
			today, now.UTC().Truncate(time.Microsecond), space, actor, agentID, today,
		)
		p.BudgetDay = today
		p.UsedDailyRuns = 0
		p.UsedDailyTokens = 0
		p.UpdatedAt = now.UTC().Truncate(time.Microsecond)
	}
	return p, nil
}

// GetCompanionPolicy returns governance and budget state for a companion_primary session.
func (r *Runtime) GetCompanionPolicy(ctx context.Context, actor, space, sessionID string) (run.CompanionPolicy, error) {
	agentID, sessionActor, err := r.lookupCompanionPrimaryMeta(ctx, actor, space, sessionID)
	if err != nil {
		return run.CompanionPolicy{}, err
	}
	return r.EnsureCompanionInitialized(ctx, space, sessionActor, agentID, sessionID)
}

// PatchCompanionPolicy updates paused/timezone/quiet_hours/daily budget limits.
func (r *Runtime) PatchCompanionPolicy(ctx context.Context, actor, space, sessionID string, patch run.CompanionPolicyPatch) (run.CompanionPolicy, error) {
	agentID, sessionActor, err := r.lookupCompanionPrimaryMeta(ctx, actor, space, sessionID)
	if err != nil {
		return run.CompanionPolicy{}, err
	}
	cur, err := r.EnsureCompanionInitialized(ctx, space, sessionActor, agentID, sessionID)
	if err != nil {
		return run.CompanionPolicy{}, err
	}
	oldTZ := cur.Timezone
	if patch.Paused != nil {
		cur.Paused = *patch.Paused
	}
	if patch.Timezone != nil {
		tz := strings.TrimSpace(*patch.Timezone)
		if tz == "" {
			tz = run.DefaultCompanionTimezone
		}
		if len(tz) > 64 {
			return run.CompanionPolicy{}, identity.ErrInvalid
		}
		if _, err := run.LoadCompanionLocation(tz); err != nil {
			return run.CompanionPolicy{}, identity.ErrInvalid
		}
		cur.Timezone = tz
	}
	if patch.QuietHoursStart != nil {
		cur.QuietHoursStart = strings.TrimSpace(*patch.QuietHoursStart)
	}
	if patch.QuietHoursEnd != nil {
		cur.QuietHoursEnd = strings.TrimSpace(*patch.QuietHoursEnd)
	}
	if (cur.QuietHoursStart == "") != (cur.QuietHoursEnd == "") {
		return run.CompanionPolicy{}, identity.ErrInvalid
	}
	if cur.QuietHoursStart != "" && (!run.ValidHHMM(cur.QuietHoursStart) || !run.ValidHHMM(cur.QuietHoursEnd)) {
		return run.CompanionPolicy{}, identity.ErrInvalid
	}
	if patch.MaxDailyAmbientRuns != nil {
		if *patch.MaxDailyAmbientRuns > 10000 {
			return run.CompanionPolicy{}, identity.ErrInvalid
		}
		cur.MaxDailyAmbientRuns = *patch.MaxDailyAmbientRuns
	}
	if patch.MaxDailyAmbientTokens != nil {
		if *patch.MaxDailyAmbientTokens > 1000000000 {
			return run.CompanionPolicy{}, identity.ErrInvalid
		}
		cur.MaxDailyAmbientTokens = *patch.MaxDailyAmbientTokens
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	_, err = r.DB.DB.ExecContext(ctx,
		`UPDATE companion_policies
		 SET paused=?, timezone=?, quiet_hours_start=?, quiet_hours_end=?,
		     max_daily_ambient_runs=?, max_daily_ambient_tokens=?, updated_at=?
		 WHERE space_id=? AND actor_id=? AND agent_id=?`,
		cur.Paused, cur.Timezone, nullableString(cur.QuietHoursStart), nullableString(cur.QuietHoursEnd),
		cur.MaxDailyAmbientRuns, cur.MaxDailyAmbientTokens, now,
		space, sessionActor, agentID,
	)
	if err != nil {
		return run.CompanionPolicy{}, err
	}
	if cur.Timezone != oldTZ {
		_ = r.recomputeScheduleNextFires(ctx, space, sessionID, cur.Timezone, now)
	}
	return r.loadCompanionPolicy(ctx, space, sessionActor, agentID, now)
}

func (r *Runtime) recomputeScheduleNextFires(ctx context.Context, space, primarySessionID, timezone string, now time.Time) error {
	rows, err := r.DB.DB.QueryContext(ctx,
		`SELECT id, kind, spec FROM companion_schedules
		 WHERE space_id=? AND primary_session_id=? AND enabled=TRUE AND kind IN ('cron','consolidation')`,
		space, primarySessionID,
	)
	if err != nil {
		return err
	}
	type item struct{ id, kind, spec string }
	var list []item
	for rows.Next() {
		var it item
		if err := rows.Scan(&it.id, &it.kind, &it.spec); err != nil {
			rows.Close()
			return err
		}
		list = append(list, it)
	}
	rows.Close()
	for _, it := range list {
		next, ok, err := run.NextScheduleFire(it.kind, it.spec, timezone, now)
		if err != nil || !ok {
			continue
		}
		_, _ = r.DB.DB.ExecContext(ctx,
			"UPDATE companion_schedules SET next_fire_at=?, updated_at=? WHERE id=?",
			next, now, it.id,
		)
	}
	return nil
}

// ListCompanionSchedules returns all schedules attached to a companion_primary session.
func (r *Runtime) ListCompanionSchedules(ctx context.Context, actor, space, primarySessionID string) ([]run.CompanionSchedule, error) {
	agentID, sessionActor, err := r.lookupCompanionPrimaryMeta(ctx, actor, space, primarySessionID)
	if err != nil {
		return nil, err
	}
	if _, err := r.EnsureCompanionInitialized(ctx, space, sessionActor, agentID, primarySessionID); err != nil {
		return nil, err
	}
	rows, err := r.DB.DB.QueryContext(ctx,
		`SELECT id, space_id, actor_id, agent_id, primary_session_id, name, kind, spec, task_prompt,
		        consume_digest, subagent, enabled, next_fire_at, active_run_id, consecutive_failures,
		        last_fired_at, last_status, created_at, updated_at
		 FROM companion_schedules
		 WHERE space_id=? AND primary_session_id=?
		 ORDER BY created_at ASC, id ASC`,
		space, primarySessionID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanCompanionSchedules(rows)
}

func scanCompanionSchedules(rows *sql.Rows) ([]run.CompanionSchedule, error) {
	items := []run.CompanionSchedule{}
	for rows.Next() {
		var s run.CompanionSchedule
		var nextFire, lastFired sql.NullTime
		var subagent, activeRun sql.NullString
		if err := rows.Scan(
			&s.ID, &s.SpaceID, &s.ActorID, &s.AgentID, &s.PrimarySessionID,
			&s.Name, &s.Kind, &s.Spec, &s.TaskPrompt,
			&s.ConsumeDigest, &subagent, &s.Enabled, &nextFire, &activeRun, &s.ConsecutiveFailures,
			&lastFired, &s.LastStatus, &s.CreatedAt, &s.UpdatedAt,
		); err != nil {
			return nil, err
		}
		s.Subagent = subagent.String
		if nextFire.Valid {
			t := nextFire.Time.UTC()
			s.NextFireAt = &t
		}
		if lastFired.Valid {
			t := lastFired.Time.UTC()
			s.LastFiredAt = &t
		}
		if activeRun.Valid {
			s.ActiveRunID = activeRun.String
		}
		s.CreatedAt = s.CreatedAt.UTC()
		s.UpdatedAt = s.UpdatedAt.UTC()
		items = append(items, s)
	}
	return items, rows.Err()
}

// CreateCompanionSchedule creates a new schedule for a companion_primary session.
func (r *Runtime) CreateCompanionSchedule(ctx context.Context, actor, space, primarySessionID string, in run.CompanionScheduleCreateInput) (run.CompanionSchedule, error) {
	agentID, sessionActor, err := r.lookupCompanionPrimaryMeta(ctx, actor, space, primarySessionID)
	if err != nil {
		return run.CompanionSchedule{}, err
	}
	policy, err := r.EnsureCompanionInitialized(ctx, space, sessionActor, agentID, primarySessionID)
	if err != nil {
		return run.CompanionSchedule{}, err
	}
	name := strings.TrimSpace(in.Name)
	prompt := strings.TrimSpace(in.TaskPrompt)
	spec := strings.TrimSpace(in.Spec)
	kind := strings.TrimSpace(in.Kind)
	if name == "" || len(name) > maxScheduleNameBytes || !utf8.ValidString(name) {
		return run.CompanionSchedule{}, identity.ErrInvalid
	}
	if prompt == "" || len(prompt) > maxSchedulePromptBytes || !utf8.ValidString(prompt) {
		return run.CompanionSchedule{}, identity.ErrInvalid
	}
	subagent := strings.TrimSpace(in.Subagent)
	if subagent != "" && !run.ValidSubagentAlias(subagent) {
		return run.CompanionSchedule{}, identity.ErrInvalid
	}
	enabled := true
	if in.Enabled != nil {
		enabled = *in.Enabled
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	nextFire, err := run.ValidateScheduleSpec(kind, spec, policy.Timezone, now)
	if err != nil {
		return run.CompanionSchedule{}, err
	}
	if enabled {
		var enabledCount int
		if err := r.DB.DB.QueryRowContext(ctx,
			"SELECT COUNT(*) FROM companion_schedules WHERE space_id=? AND actor_id=? AND agent_id=? AND enabled=TRUE",
			space, sessionActor, agentID,
		).Scan(&enabledCount); err != nil {
			return run.CompanionSchedule{}, err
		}
		if enabledCount >= run.MaxSchedulesPerCompanion {
			return run.CompanionSchedule{}, run.ErrScheduleLimitExceeded
		}
	}
	id := storage.NewShortID()
	var nextFireArg any
	if enabled {
		nextFireArg = nextFire
	}
	_, err = r.DB.DB.ExecContext(ctx,
		`INSERT INTO companion_schedules
		 (id, space_id, actor_id, agent_id, primary_session_id, name, kind, spec, task_prompt,
		  consume_digest, subagent, enabled, next_fire_at, active_run_id, consecutive_failures, last_fired_at, last_status, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, NULL, 0, NULL, '', ?, ?)`,
		id, space, sessionActor, agentID, primarySessionID,
		name, kind, spec, prompt,
		in.ConsumeDigest, nullableString(subagent), enabled, nextFireArg, now, now,
	)
	if err != nil {
		return run.CompanionSchedule{}, err
	}
	out := run.CompanionSchedule{
		ID:               id,
		SpaceID:          space,
		ActorID:          sessionActor,
		AgentID:          agentID,
		PrimarySessionID: primarySessionID,
		Name:             name,
		Kind:             kind,
		Spec:             spec,
		TaskPrompt:       prompt,
		ConsumeDigest:    in.ConsumeDigest,
		Subagent:         subagent,
		Enabled:          enabled,
		CreatedAt:        now,
		UpdatedAt:        now,
	}
	if enabled {
		out.NextFireAt = &nextFire
	}
	return out, nil
}

// UpdateCompanionSchedule updates an existing schedule owned by primarySessionID.
func (r *Runtime) UpdateCompanionSchedule(ctx context.Context, actor, space, primarySessionID, scheduleID string, patch run.CompanionSchedulePatch) (run.CompanionSchedule, error) {
	if !storage.ValidShortID(scheduleID) {
		return run.CompanionSchedule{}, identity.ErrInvalid
	}
	agentID, sessionActor, err := r.lookupCompanionPrimaryMeta(ctx, actor, space, primarySessionID)
	if err != nil {
		return run.CompanionSchedule{}, err
	}
	policy, err := r.EnsureCompanionInitialized(ctx, space, sessionActor, agentID, primarySessionID)
	if err != nil {
		return run.CompanionSchedule{}, err
	}
	rows, err := r.DB.DB.QueryContext(ctx,
		`SELECT id, space_id, actor_id, agent_id, primary_session_id, name, kind, spec, task_prompt,
		        consume_digest, subagent, enabled, next_fire_at, active_run_id, consecutive_failures,
		        last_fired_at, last_status, created_at, updated_at
		 FROM companion_schedules
		 WHERE id=? AND space_id=? AND primary_session_id=?`,
		scheduleID, space, primarySessionID,
	)
	if err != nil {
		return run.CompanionSchedule{}, err
	}
	defer rows.Close()
	found, err := scanCompanionSchedules(rows)
	if err != nil {
		return run.CompanionSchedule{}, err
	}
	if len(found) == 0 {
		return run.CompanionSchedule{}, identity.ErrNotFound
	}
	cur := found[0]
	wasEnabled := cur.Enabled
	recomputeNext := false

	if patch.Name != nil {
		n := strings.TrimSpace(*patch.Name)
		if n == "" || len(n) > maxScheduleNameBytes || !utf8.ValidString(n) {
			return run.CompanionSchedule{}, identity.ErrInvalid
		}
		cur.Name = n
	}
	if patch.TaskPrompt != nil {
		p := strings.TrimSpace(*patch.TaskPrompt)
		if p == "" || len(p) > maxSchedulePromptBytes || !utf8.ValidString(p) {
			return run.CompanionSchedule{}, identity.ErrInvalid
		}
		cur.TaskPrompt = p
	}
	if patch.ConsumeDigest != nil {
		cur.ConsumeDigest = *patch.ConsumeDigest
	}
	if patch.Subagent != nil {
		sub := strings.TrimSpace(*patch.Subagent)
		if sub != "" && !run.ValidSubagentAlias(sub) {
			return run.CompanionSchedule{}, identity.ErrInvalid
		}
		cur.Subagent = sub
	}
	if patch.Spec != nil {
		cur.Spec = strings.TrimSpace(*patch.Spec)
		recomputeNext = true
	}
	if patch.Enabled != nil {
		cur.Enabled = *patch.Enabled
		if cur.Enabled && !wasEnabled {
			cur.ConsecutiveFailures = 0
			recomputeNext = true
		}
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	if cur.Enabled && !wasEnabled {
		var enabledCount int
		if err := r.DB.DB.QueryRowContext(ctx,
			"SELECT COUNT(*) FROM companion_schedules WHERE space_id=? AND actor_id=? AND agent_id=? AND enabled=TRUE AND id<>?",
			space, sessionActor, agentID, scheduleID,
		).Scan(&enabledCount); err != nil {
			return run.CompanionSchedule{}, err
		}
		if enabledCount >= run.MaxSchedulesPerCompanion {
			return run.CompanionSchedule{}, run.ErrScheduleLimitExceeded
		}
	}
	if !cur.Enabled {
		cur.NextFireAt = nil
	} else if recomputeNext || cur.NextFireAt == nil {
		nextFire, err := run.ValidateScheduleSpec(cur.Kind, cur.Spec, policy.Timezone, now)
		if err != nil {
			return run.CompanionSchedule{}, err
		}
		cur.NextFireAt = &nextFire
	}
	cur.UpdatedAt = now
	var nextFireArg any
	if cur.NextFireAt != nil {
		nextFireArg = *cur.NextFireAt
	}
	_, err = r.DB.DB.ExecContext(ctx,
		`UPDATE companion_schedules
		 SET name=?, spec=?, task_prompt=?, consume_digest=?, subagent=?, enabled=?, next_fire_at=?, consecutive_failures=?, updated_at=?
		 WHERE id=? AND space_id=? AND primary_session_id=?`,
		cur.Name, cur.Spec, cur.TaskPrompt, cur.ConsumeDigest, nullableString(cur.Subagent), cur.Enabled, nextFireArg, cur.ConsecutiveFailures, now,
		scheduleID, space, primarySessionID,
	)
	if err != nil {
		return run.CompanionSchedule{}, err
	}
	return cur, nil
}

// DeleteCompanionSchedule deletes a schedule owned by primarySessionID.
func (r *Runtime) DeleteCompanionSchedule(ctx context.Context, actor, space, primarySessionID, scheduleID string) error {
	if !storage.ValidShortID(scheduleID) {
		return identity.ErrInvalid
	}
	if _, _, err := r.lookupCompanionPrimaryMeta(ctx, actor, space, primarySessionID); err != nil {
		return err
	}
	res, err := r.DB.DB.ExecContext(ctx,
		"DELETE FROM companion_schedules WHERE id=? AND space_id=? AND primary_session_id=?",
		scheduleID, space, primarySessionID,
	)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return identity.ErrNotFound
	}
	return nil
}

// DeliverUpdate executes the 4-level anti-noise delivery gate (urgent, normal,
// digest, silent) with atomic per-topic cooldowns and optional SMTP notification.
func (r *Runtime) DeliverUpdate(ctx context.Context, snap run.Snapshot, in run.DeliverUpdateInput, emailSender notify.EmailSender, lookupEmail func(context.Context, string) (string, error)) (run.DeliverUpdateResult, error) {
	if snap.SessionKind != run.SessionKindBackgroundEpisode || snap.ParentSessionID == "" {
		return run.DeliverUpdateResult{}, identity.ErrForbidden
	}
	level := strings.ToLower(strings.TrimSpace(in.Level))
	switch level {
	case run.DeliveryLevelUrgent, run.DeliveryLevelNormal, run.DeliveryLevelDigest, run.DeliveryLevelSilent:
	default:
		return run.DeliverUpdateResult{}, identity.ErrInvalid
	}
	text := strings.TrimSpace(in.Text)
	if (level == run.DeliveryLevelUrgent || level == run.DeliveryLevelNormal || level == run.DeliveryLevelDigest) && text == "" {
		return run.DeliverUpdateResult{}, identity.ErrInvalid
	}
	if !utf8.ValidString(text) {
		return run.DeliverUpdateResult{}, identity.ErrInvalid
	}
	topicKey, err := normalizeTopicKey(in.TopicKey)
	if err != nil {
		return run.DeliverUpdateResult{}, err
	}
	now := time.Now().UTC().Truncate(time.Microsecond)

	// Load companion policy if available (delegated episodes from standard sessions
	// fall back to sensible defaults).
	policy := run.CompanionPolicy{
		SpaceID:  snap.SpaceID,
		ActorID:  snap.ActorID,
		AgentID:  snap.Definition.AgentID,
		Timezone: run.DefaultCompanionTimezone,
	}
	if p, pErr := r.loadCompanionPolicy(ctx, snap.SpaceID, snap.ActorID, snap.Definition.AgentID, now); pErr == nil {
		policy = p
	}

	// Atomic cooldown check & reservation.
	// Scheduled digest briefings (ConsumeDigest == true) delivering normal/urgent
	// summaries are exempt from per-topic cooldown blocking so buffered findings
	// are never suppressed by their own digest cooldown.
	skipCooldown := snap.ConsumeDigest && (level == run.DeliveryLevelNormal || level == run.DeliveryLevelUrgent)
	if topicKey != "" && !skipCooldown {
		cooldownSec := 0
		if in.CooldownSeconds != nil {
			cooldownSec = *in.CooldownSeconds
			if cooldownSec < 0 {
				cooldownSec = 0
			}
			if cooldownSec > run.MaxCooldownSeconds {
				cooldownSec = run.MaxCooldownSeconds
			}
		} else if level == run.DeliveryLevelNormal || level == run.DeliveryLevelDigest {
			cooldownSec = run.DefaultCooldownSeconds
		}
		textSHA := hashTextSHA256(text)
		allowed, reason, until, err := r.checkAndUpdateTopicCooldown(ctx, snap.SpaceID, snap.ActorID, snap.Definition.AgentID, topicKey, level, textSHA, cooldownSec, now)
		if err != nil {
			return run.DeliverUpdateResult{}, err
		}
		if !allowed {
			_ = r.setRunDeliveryDisposition(ctx, snap.ID, run.DeliveryDispositionSilent, false)
			return run.DeliverUpdateResult{
				Delivered:     false,
				Level:         level,
				Disposition:   run.DeliveryDispositionSilent,
				Reason:        reason,
				CooldownUntil: until,
			}, nil
		}
	}

	switch level {
	case run.DeliveryLevelSilent:
		_ = r.setRunDeliveryDisposition(ctx, snap.ID, run.DeliveryDispositionSilent, false)
		return run.DeliverUpdateResult{
			Delivered:   true,
			Level:       level,
			Disposition: run.DeliveryDispositionSilent,
		}, nil

	case run.DeliveryLevelDigest:
		itemID, err := r.insertDigestItem(ctx, snap, topicKey, text, strings.TrimSpace(in.ReferenceURI), now)
		if err != nil {
			return run.DeliverUpdateResult{}, err
		}
		_ = r.setRunDeliveryDisposition(ctx, snap.ID, run.DeliveryDispositionDigest, false)
		return run.DeliverUpdateResult{
			Delivered:    true,
			Level:        level,
			Disposition:  run.DeliveryDispositionDigest,
			DigestItemID: itemID,
		}, nil

	case run.DeliveryLevelUrgent, run.DeliveryLevelNormal:
		capsule := in.Capsule
		if capsule.TriggerKind == "" {
			if snap.ScheduleID != "" {
				capsule.TriggerKind = "schedule"
			} else if kind := r.autonomousWatcherOrWebhookKind(ctx, snap.ID); kind != "" {
				capsule.TriggerKind = kind
			} else {
				capsule.TriggerKind = "delegated_task"
			}
		}
		if capsule.TaskSummary == "" {
			capsule.TaskSummary = truncateUTF8Bytes(strings.ReplaceAll(text, "\n", " "), maxCapsuleTaskSummaryBytes, "...")
		}
		if len(capsule.KeyFacts) > 8 {
			capsule.KeyFacts = capsule.KeyFacts[:8]
		}
		if len(capsule.ReferenceURIs) > 6 {
			capsule.ReferenceURIs = capsule.ReferenceURIs[:6]
		}
		if in.ReferenceURI != "" && len(capsule.ReferenceURIs) < 6 {
			capsule.ReferenceURIs = append(capsule.ReferenceURIs, strings.TrimSpace(in.ReferenceURI))
		}
		delivery := sessionlog.Delivery{
			EventID:         uuid.NewString(),
			MessageID:       uuid.NewString(),
			DeliveredAt:     now,
			SourceSessionID: snap.SessionID,
			SourceRunID:     snap.ID,
			Priority:        level,
			Text:            truncateUTF8Bytes(text, maxProactiveDeliveryTextBytes, "\n\n...(内容较长已截断，请查看后台执行记录获取完整输出)"),
			Capsule:         capsule,
		}
		flushed, err := r.DeliverToParent(ctx, snap.SpaceID, snap.ParentSessionID, delivery, "deliver:"+snap.ID+":"+delivery.EventID)
		if err != nil {
			return run.DeliverUpdateResult{}, err
		}
		_ = r.setRunDeliveryDisposition(ctx, snap.ID, run.DeliveryDispositionDelivered, true)
		if snap.ConsumeDigest {
			_ = r.markPendingDigestConsumed(ctx, snap.SpaceID, snap.ActorID, snap.Definition.AgentID, snap.ID)
		}

		emailSent := false
		wantEmail := level == run.DeliveryLevelUrgent
		if in.NotifyEmail != nil {
			wantEmail = *in.NotifyEmail
		}
		if wantEmail && level == run.DeliveryLevelNormal && run.IsQuietHours(policy.QuietHoursStart, policy.QuietHoursEnd, policy.Timezone, now) {
			wantEmail = false
		}
		if wantEmail && emailSender != nil && lookupEmail != nil && !r.isParentHiddenEval(ctx, snap.SpaceID, snap.ParentSessionID) {
			if addr, emailErr := lookupEmail(ctx, snap.ActorID); emailErr == nil && strings.TrimSpace(addr) != "" {
				subject := "[MASS] " + truncateUTF8Bytes(strings.ReplaceAll(capsule.TaskSummary, "\r\n", " "), 120, "...")
				subject = strings.NewReplacer("\r", " ", "\n", " ", "\x00", "").Replace(subject)
				mailCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
				_, sendErr := emailSender.Send(mailCtx, notify.EmailMessage{
					To:      strings.TrimSpace(addr),
					Subject: subject,
					Body:    truncateUTF8Bytes(text, notify.MaxBodyBytes, "\n\n..."),
					Format:  notify.FormatMarkdown,
				})
				cancel()
				if sendErr == nil {
					emailSent = true
				}
			}
		}

		return run.DeliverUpdateResult{
			Delivered:   true,
			Level:       level,
			Disposition: run.DeliveryDispositionDelivered,
			EmailSent:   emailSent,
			Buffered:    !flushed,
		}, nil
	}
	return run.DeliverUpdateResult{}, identity.ErrInvalid
}

func (r *Runtime) isParentHiddenEval(ctx context.Context, space, parentSessionID string) bool {
	if r == nil || r.DB == nil || r.DB.DB == nil {
		return false
	}
	var hide bool
	var kind string
	if err := r.DB.DB.QueryRowContext(ctx,
		"SELECT hide, COALESCE(kind,'standard') FROM sessions WHERE space_id=? AND id=?",
		space, parentSessionID,
	).Scan(&hide, &kind); err != nil {
		return false
	}
	return hide && kind == run.SessionKindStandard
}

func normalizeTopicKey(raw string) (string, error) {
	k := strings.ToLower(strings.TrimSpace(raw))
	if k == "" {
		return "", nil
	}
	if len(k) > maxTopicKeyBytes {
		return "", identity.ErrInvalid
	}
	for i := 0; i < len(k); i++ {
		if k[i] < 0x21 || k[i] > 0x7e {
			return "", identity.ErrInvalid
		}
	}
	return k, nil
}

func hashTextSHA256(text string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(text)))
	return hex.EncodeToString(sum[:])
}

func (r *Runtime) checkAndUpdateTopicCooldown(ctx context.Context, space, actor, agentID, topicKey, level, textSHA string, cooldownSec int, now time.Time) (bool, string, *time.Time, error) {
	tx, err := r.DB.DB.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return false, "", nil, err
	}
	defer func() {
		if tx != nil {
			_ = tx.Rollback()
		}
	}()

	var existingUntil time.Time
	var existingSHA string
	err = tx.QueryRowContext(ctx,
		`SELECT cooldown_until, last_summary_sha256
		 FROM companion_topic_cooldowns
		 WHERE space_id=? AND actor_id=? AND agent_id=? AND topic_key=?
		 FOR UPDATE`,
		space, actor, agentID, topicKey,
	).Scan(&existingUntil, &existingSHA)
	hasExisting := err == nil
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, "", nil, err
	}
	if hasExisting {
		existingUntil = existingUntil.UTC()
		if existingUntil.After(now) {
			switch level {
			case run.DeliveryLevelNormal, run.DeliveryLevelDigest:
				_ = tx.Commit()
				tx = nil
				return false, "topic_in_cooldown", &existingUntil, nil
			case run.DeliveryLevelUrgent:
				if existingSHA != "" && existingSHA == textSHA {
					_ = tx.Commit()
					tx = nil
					return false, "duplicate_in_cooldown", &existingUntil, nil
				}
			}
		}
	}

	if cooldownSec > 0 || level != run.DeliveryLevelSilent {
		nextUntil := now.Add(time.Duration(cooldownSec) * time.Second)
		if hasExisting && level == run.DeliveryLevelSilent && existingUntil.After(nextUntil) {
			nextUntil = existingUntil
		}
		_, err = tx.ExecContext(ctx,
			`INSERT INTO companion_topic_cooldowns
			 (space_id, actor_id, agent_id, topic_key, cooldown_until, last_summary_sha256, updated_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?)
			 ON DUPLICATE KEY UPDATE
			   cooldown_until = VALUES(cooldown_until),
			   last_summary_sha256 = IF(VALUES(last_summary_sha256) <> '', VALUES(last_summary_sha256), last_summary_sha256),
			   updated_at = VALUES(updated_at)`,
			space, actor, agentID, topicKey, nextUntil, textSHA, now,
		)
		if err != nil {
			return false, "", nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return false, "", nil, err
	}
	tx = nil
	return true, "", nil, nil
}

func (r *Runtime) insertDigestItem(ctx context.Context, snap run.Snapshot, topicKey, markdownItem, refURI string, now time.Time) (string, error) {
	itemID := storage.NewShortID()
	body := truncateUTF8Bytes(markdownItem, maxDigestItemBytes, "\n...")
	if len(refURI) > 512 {
		refURI = refURI[:512]
	}
	_, err := r.DB.DB.ExecContext(ctx,
		`INSERT INTO companion_digest_items
		 (id, space_id, actor_id, agent_id, source_run_id, topic_key, markdown_item, reference_uri, consumed_by_run_id, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, NULL, ?)`,
		itemID, snap.SpaceID, snap.ActorID, snap.Definition.AgentID,
		snap.ID, topicKey, body, nullableString(refURI), now,
	)
	if err != nil {
		return "", err
	}
	// Trim oldest unconsumed items if pending queue exceeds MaxPendingDigestItems (50).
	rows, err := r.DB.DB.QueryContext(ctx,
		`SELECT id FROM companion_digest_items
		 WHERE space_id=? AND actor_id=? AND agent_id=? AND consumed_by_run_id IS NULL
		 ORDER BY created_at DESC, id DESC
		 LIMIT 100 OFFSET ?`,
		snap.SpaceID, snap.ActorID, snap.Definition.AgentID, run.MaxPendingDigestItems,
	)
	if err == nil {
		var overflowIDs []string
		for rows.Next() {
			var oid string
			if rows.Scan(&oid) == nil {
				overflowIDs = append(overflowIDs, oid)
			}
		}
		rows.Close()
		for _, oid := range overflowIDs {
			_, _ = r.DB.DB.ExecContext(ctx, "DELETE FROM companion_digest_items WHERE id=?", oid)
		}
	}
	return itemID, nil
}

// PendingDigestItems returns unconsumed digest entries for (space, actor, agentID).
func (r *Runtime) PendingDigestItems(ctx context.Context, space, actor, agentID string, limit int) ([]run.CompanionDigestItem, error) {
	if limit <= 0 || limit > run.MaxPendingDigestItems {
		limit = run.MaxPendingDigestItems
	}
	rows, err := r.DB.DB.QueryContext(ctx,
		`SELECT id, space_id, actor_id, agent_id, source_run_id, topic_key, markdown_item, reference_uri, created_at
		 FROM companion_digest_items
		 WHERE space_id=? AND actor_id=? AND agent_id=? AND consumed_by_run_id IS NULL
		 ORDER BY created_at ASC, id ASC
		 LIMIT ?`,
		space, actor, agentID, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []run.CompanionDigestItem{}
	for rows.Next() {
		var it run.CompanionDigestItem
		var ref sql.NullString
		if err := rows.Scan(&it.ID, &it.SpaceID, &it.ActorID, &it.AgentID, &it.SourceRunID, &it.TopicKey, &it.MarkdownItem, &ref, &it.CreatedAt); err != nil {
			return nil, err
		}
		if ref.Valid {
			it.ReferenceURI = ref.String
		}
		it.CreatedAt = it.CreatedAt.UTC()
		items = append(items, it)
	}
	return items, rows.Err()
}

func (r *Runtime) markPendingDigestConsumed(ctx context.Context, space, actor, agentID, runID string) error {
	_, err := r.DB.DB.ExecContext(ctx,
		`UPDATE companion_digest_items
		 SET consumed_by_run_id=?
		 WHERE space_id=? AND actor_id=? AND agent_id=? AND consumed_by_run_id IS NULL`,
		runID, space, actor, agentID,
	)
	return err
}

func (r *Runtime) setRunDeliveryDisposition(ctx context.Context, runID, disposition string, override bool) error {
	if r == nil || r.DB == nil || r.DB.DB == nil || runID == "" {
		return nil
	}
	if override {
		_, err := r.DB.DB.ExecContext(ctx,
			"UPDATE runs SET delivery_disposition=? WHERE id=?",
			disposition, runID,
		)
		return err
	}
	_, err := r.DB.DB.ExecContext(ctx,
		"UPDATE runs SET delivery_disposition=? WHERE id=? AND delivery_disposition IS NULL",
		disposition, runID,
	)
	return err
}

func (r *Runtime) runCompanionMeta(ctx context.Context, runID string) (disposition, scheduleID string, err error) {
	if r == nil || r.DB == nil || r.DB.DB == nil || runID == "" {
		return "", "", nil
	}
	var disp, sched sql.NullString
	err = r.DB.DB.QueryRowContext(ctx,
		"SELECT delivery_disposition, schedule_id FROM runs WHERE id=?",
		runID,
	).Scan(&disp, &sched)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", nil
	}
	if err != nil {
		return "", "", err
	}
	return disp.String, sched.String, nil
}

func (r *Runtime) hydrateCompanionRunMeta(ctx context.Context, snap *run.Snapshot) {
	if r == nil || r.DB == nil || r.DB.DB == nil || snap == nil {
		return
	}
	if snap.SessionKind != run.SessionKindBackgroundEpisode {
		return
	}
	var parentKind, schedID sql.NullString
	var consumeDigest sql.NullBool
	err := r.DB.DB.QueryRowContext(ctx,
		`SELECT COALESCE(ps.kind,'standard'), r.schedule_id, cs.consume_digest
		 FROM runs r
		 JOIN sessions s ON s.id = r.session_id
		 LEFT JOIN sessions ps ON ps.id = s.parent_session_id
		 LEFT JOIN companion_schedules cs ON cs.id = r.schedule_id
		 WHERE r.id=?`,
		snap.ID,
	).Scan(&parentKind, &schedID, &consumeDigest)
	if err != nil {
		return
	}
	if parentKind.Valid {
		snap.ParentSessionKind = run.NormalizeSessionKind(parentKind.String)
	}
	if schedID.Valid {
		snap.ScheduleID = schedID.String
	}
	if consumeDigest.Valid {
		snap.ConsumeDigest = consumeDigest.Bool
	}
}

// DueCompanionSchedules returns enabled schedules whose next_fire_at <= now.
func (r *Runtime) DueCompanionSchedules(ctx context.Context, now time.Time, limit int) ([]run.CompanionSchedule, error) {
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	rows, err := r.DB.DB.QueryContext(ctx,
		`SELECT id, space_id, actor_id, agent_id, primary_session_id, name, kind, spec, task_prompt,
		        consume_digest, subagent, enabled, next_fire_at, active_run_id, consecutive_failures,
		        last_fired_at, last_status, created_at, updated_at
		 FROM companion_schedules
		 WHERE enabled=TRUE AND next_fire_at IS NOT NULL AND next_fire_at <= ?
		 ORDER BY next_fire_at ASC, id ASC
		 LIMIT ?`,
		now.UTC().Truncate(time.Microsecond), limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanCompanionSchedules(rows)
}

// ClaimCompanionSchedule optimistically claims a due schedule row across nodes
// and advances next_fire_at in a single CAS UPDATE.
func (r *Runtime) ClaimCompanionSchedule(ctx context.Context, sched run.CompanionSchedule, nextFire *time.Time, now time.Time) (bool, error) {
	if sched.NextFireAt == nil {
		return false, nil
	}
	var nextArg any
	if nextFire != nil {
		nextArg = nextFire.UTC().Truncate(time.Microsecond)
	}
	res, err := r.DB.DB.ExecContext(ctx,
		`UPDATE companion_schedules
		 SET next_fire_at=?, last_fired_at=?, updated_at=?
		 WHERE id=? AND enabled=TRUE AND next_fire_at=?`,
		nextArg, now.UTC().Truncate(time.Microsecond), now.UTC().Truncate(time.Microsecond),
		sched.ID, sched.NextFireAt.UTC().Truncate(time.Microsecond),
	)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// MarkScheduleSkipped updates last_status for a schedule tick that was skipped
// (overlap, paused/budget, or consolidation idle skip).
func (r *Runtime) MarkScheduleSkipped(ctx context.Context, scheduleID, status string, now time.Time) error {
	_, err := r.DB.DB.ExecContext(ctx,
		"UPDATE companion_schedules SET last_status=?, updated_at=? WHERE id=?",
		status, now.UTC().Truncate(time.Microsecond), scheduleID,
	)
	return err
}

// MarkScheduleActiveRun binds the spawned episode run ID to the schedule.
func (r *Runtime) MarkScheduleActiveRun(ctx context.Context, scheduleID, runID string, now time.Time) error {
	_, err := r.DB.DB.ExecContext(ctx,
		"UPDATE companion_schedules SET active_run_id=?, last_status='running', updated_at=? WHERE id=?",
		runID, now.UTC().Truncate(time.Microsecond), scheduleID,
	)
	return err
}

// IsRunActive reports whether runID is still queued/running/waiting_input.
func (r *Runtime) IsRunActive(ctx context.Context, runID string) (bool, error) {
	if runID == "" {
		return false, nil
	}
	var status string
	err := r.DB.DB.QueryRowContext(ctx, "SELECT status FROM runs WHERE id=?", runID).Scan(&status)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return !run.Terminal(status), nil
}

// CheckAndReserveAmbientBudget checks paused & daily limits (auto-resetting on
// timezone day boundary) and atomically reserves 1 daily ambient run slot.
func (r *Runtime) CheckAndReserveAmbientBudget(ctx context.Context, space, actor, agentID string, now time.Time) (bool, string, run.CompanionPolicy, error) {
	tx, err := r.DB.DB.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return false, "", run.CompanionPolicy{}, err
	}
	defer func() {
		if tx != nil {
			_ = tx.Rollback()
		}
	}()

	var p run.CompanionPolicy
	var qStart, qEnd sql.NullString
	var budgetDay time.Time
	err = tx.QueryRowContext(ctx,
		`SELECT space_id, actor_id, agent_id, paused, timezone, quiet_hours_start, quiet_hours_end,
		        max_daily_ambient_runs, max_daily_ambient_tokens, budget_day, used_daily_runs, used_daily_tokens, updated_at
		 FROM companion_policies
		 WHERE space_id=? AND actor_id=? AND agent_id=?
		 FOR UPDATE`,
		space, actor, agentID,
	).Scan(
		&p.SpaceID, &p.ActorID, &p.AgentID, &p.Paused, &p.Timezone, &qStart, &qEnd,
		&p.MaxDailyAmbientRuns, &p.MaxDailyAmbientTokens, &budgetDay,
		&p.UsedDailyRuns, &p.UsedDailyTokens, &p.UpdatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		_ = tx.Rollback()
		tx = nil
		if _, initErr := r.EnsureCompanionInitialized(ctx, space, actor, agentID, ""); initErr != nil {
			return false, "", run.CompanionPolicy{}, initErr
		}
		return r.CheckAndReserveAmbientBudget(ctx, space, actor, agentID, now)
	}
	if err != nil {
		return false, "", run.CompanionPolicy{}, err
	}
	p.QuietHoursStart, p.QuietHoursEnd = qStart.String, qEnd.String
	p.BudgetDay = budgetDay.Format("2006-01-02")

	today := run.CompanionBudgetDay(now, p.Timezone)
	if p.BudgetDay != today {
		p.BudgetDay = today
		p.UsedDailyRuns = 0
		p.UsedDailyTokens = 0
	}
	if p.Paused {
		_, _ = tx.ExecContext(ctx,
			"UPDATE companion_policies SET budget_day=?, used_daily_runs=?, used_daily_tokens=?, updated_at=? WHERE space_id=? AND actor_id=? AND agent_id=?",
			p.BudgetDay, p.UsedDailyRuns, p.UsedDailyTokens, now.UTC().Truncate(time.Microsecond), space, actor, agentID,
		)
		_ = tx.Commit()
		tx = nil
		return false, "skipped_paused", p, nil
	}
	if p.MaxDailyAmbientRuns > 0 && p.UsedDailyRuns >= p.MaxDailyAmbientRuns {
		_ = tx.Commit()
		tx = nil
		return false, "skipped_budget_runs", p, nil
	}
	if p.MaxDailyAmbientTokens > 0 && p.UsedDailyTokens >= p.MaxDailyAmbientTokens {
		_ = tx.Commit()
		tx = nil
		return false, "skipped_budget_tokens", p, nil
	}
	p.UsedDailyRuns++
	p.UpdatedAt = now.UTC().Truncate(time.Microsecond)
	if _, err := tx.ExecContext(ctx,
		`UPDATE companion_policies
		 SET budget_day=?, used_daily_runs=?, used_daily_tokens=?, updated_at=?
		 WHERE space_id=? AND actor_id=? AND agent_id=?`,
		p.BudgetDay, p.UsedDailyRuns, p.UsedDailyTokens, p.UpdatedAt, space, actor, agentID,
	); err != nil {
		return false, "", run.CompanionPolicy{}, err
	}
	if err := tx.Commit(); err != nil {
		return false, "", run.CompanionPolicy{}, err
	}
	tx = nil
	return true, "", p, nil
}

// SettleActiveSchedules scans companion_schedules with non-null active_run_id,
// settles any whose run has reached a terminal status, updates daily token usage
// and consecutive_failures, and trips the 3-strike circuit breaker when needed.
func (r *Runtime) SettleActiveSchedules(ctx context.Context, now time.Time) ([]SettledSchedule, error) {
	rows, err := r.DB.DB.QueryContext(ctx,
		`SELECT cs.id, cs.space_id, cs.actor_id, cs.agent_id, cs.primary_session_id,
		        cs.name, cs.kind, cs.spec, cs.task_prompt, cs.consume_digest, cs.subagent, cs.enabled,
		        cs.next_fire_at, cs.active_run_id, cs.consecutive_failures, cs.last_fired_at,
		        cs.last_status, cs.created_at, cs.updated_at,
		        r.status, r.error_code, r.total_tokens
		 FROM companion_schedules cs
		 JOIN runs r ON r.id = cs.active_run_id
		 WHERE cs.active_run_id IS NOT NULL
		   AND r.status IN ('succeeded','failed','cancelled')
		 LIMIT 50`,
	)
	if err != nil {
		return nil, err
	}
	type candidate struct {
		sched       run.CompanionSchedule
		runStatus   string
		runError    string
		totalTokens uint64
	}
	var cands []candidate
	for rows.Next() {
		var c candidate
		var nextFire, lastFired sql.NullTime
		var subagent, activeRun sql.NullString
		if err := rows.Scan(
			&c.sched.ID, &c.sched.SpaceID, &c.sched.ActorID, &c.sched.AgentID, &c.sched.PrimarySessionID,
			&c.sched.Name, &c.sched.Kind, &c.sched.Spec, &c.sched.TaskPrompt, &c.sched.ConsumeDigest, &subagent, &c.sched.Enabled,
			&nextFire, &activeRun, &c.sched.ConsecutiveFailures, &lastFired,
			&c.sched.LastStatus, &c.sched.CreatedAt, &c.sched.UpdatedAt,
			&c.runStatus, &c.runError, &c.totalTokens,
		); err != nil {
			rows.Close()
			return nil, err
		}
		c.sched.Subagent = subagent.String
		if nextFire.Valid {
			t := nextFire.Time.UTC()
			c.sched.NextFireAt = &t
		}
		if lastFired.Valid {
			t := lastFired.Time.UTC()
			c.sched.LastFiredAt = &t
		}
		if activeRun.Valid {
			c.sched.ActiveRunID = activeRun.String
		}
		cands = append(cands, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	settled := make([]SettledSchedule, 0, len(cands))
	ts := now.UTC().Truncate(time.Microsecond)
	for _, c := range cands {
		newFails := c.sched.ConsecutiveFailures
		newEnabled := c.sched.Enabled
		newNextFire := c.sched.NextFireAt
		newStatus := c.runStatus
		tripped := false

		switch c.runStatus {
		case "succeeded":
			newFails = 0
			if c.sched.Kind == run.ScheduleKindOnce {
				newEnabled = false
				newNextFire = nil
			}
		case "failed":
			newFails++
			if int(newFails) >= run.MaxScheduleConsecutiveFails {
				newEnabled = false
				newNextFire = nil
				newStatus = "circuit_tripped"
				tripped = true
			}
		case "cancelled":
			if c.sched.Kind == run.ScheduleKindOnce {
				newEnabled = false
				newNextFire = nil
			}
		}

		var nextArg any
		if newNextFire != nil {
			nextArg = *newNextFire
		}
		res, err := r.DB.DB.ExecContext(ctx,
			`UPDATE companion_schedules
			 SET active_run_id=NULL, consecutive_failures=?, enabled=?, next_fire_at=?, last_status=?, updated_at=?
			 WHERE id=? AND active_run_id=?`,
			newFails, newEnabled, nextArg, newStatus, ts, c.sched.ID, c.sched.ActiveRunID,
		)
		if err != nil {
			continue
		}
		if n, _ := res.RowsAffected(); n != 1 {
			continue
		}
		if c.totalTokens > 0 {
			_, _ = r.DB.DB.ExecContext(ctx,
				`UPDATE companion_policies
				 SET used_daily_tokens = used_daily_tokens + ?, updated_at=?
				 WHERE space_id=? AND actor_id=? AND agent_id=?`,
				c.totalTokens, ts, c.sched.SpaceID, c.sched.ActorID, c.sched.AgentID,
			)
		}
		origRunID := c.sched.ActiveRunID
		c.sched.ActiveRunID = ""
		c.sched.ConsecutiveFailures = newFails
		c.sched.Enabled = newEnabled
		c.sched.NextFireAt = newNextFire
		c.sched.LastStatus = newStatus
		settled = append(settled, SettledSchedule{
			Schedule:       c.sched,
			RunID:          origRunID,
			RunStatus:      c.runStatus,
			RunError:       c.runError,
			TotalTokens:    c.totalTokens,
			CircuitTripped: tripped,
		})
	}
	return settled, nil
}

// DisableUserSpaceSchedules disables all companion_schedules for a user in a
// space (used when membership or agent access is revoked).
func (r *Runtime) DisableUserSpaceSchedules(ctx context.Context, space, actor string) error {
	_, err := r.DB.DB.ExecContext(ctx,
		"UPDATE companion_schedules SET enabled=FALSE, next_fire_at=NULL, last_status='permission_revoked', updated_at=? WHERE space_id=? AND actor_id=? AND enabled=TRUE",
		time.Now().UTC().Truncate(time.Microsecond), space, actor,
	)
	return err
}

// RecentPrimaryTranscript extracts recent user & assistant messages from
// primarySessionID since `since` (bounded to maxBytes from the latest tail),
// returning (transcript, hasNewUserMessage, error).
func (r *Runtime) RecentPrimaryTranscript(ctx context.Context, space, primarySessionID string, since time.Time, maxBytes int) (string, bool, error) {
	if maxBytes <= 0 {
		maxBytes = 32 << 10
	}
	s, err := r.lock(ctx, space, primarySessionID)
	if err != nil {
		return "", false, err
	}
	defer s.Unlock()

	type line struct {
		ts   time.Time
		role string
		text string
	}
	var lines []line
	hasUser := false
	for _, e := range s.events {
		if !since.IsZero() && e.OccurredAt.Before(since) {
			continue
		}
		switch e.Type {
		case "user.message.accepted":
			d := fromJSON[journal.UserMessageData](e.Data)
			if raw, ok := r.ReadInlineRaw(space, d.ContentID); ok {
				txt := strings.TrimSpace(string(raw))
				if txt != "" {
					hasUser = true
					lines = append(lines, line{ts: e.OccurredAt.UTC(), role: "User", text: txt})
				}
			}
		case "model.response.completed":
			d := fromJSON[journal.ResponseData](e.Data)
			if raw, ok := r.ReadInlineRaw(space, d.ContentID); ok {
				reply := fromJSON[run.Reply](raw)
				txt := strings.TrimSpace(reply.Message.Content)
				if txt != "" {
					lines = append(lines, line{ts: e.OccurredAt.UTC(), role: "Assistant", text: txt})
				}
			}
		case "proactive.delivery.recorded":
			d := fromJSON[journal.ProactiveDeliveryData](e.Data)
			if raw, ok := r.ReadInlineRaw(space, d.ContentID); ok {
				reply := fromJSON[run.Reply](raw)
				txt := strings.TrimSpace(reply.Message.Content)
				if txt != "" {
					lines = append(lines, line{ts: e.OccurredAt.UTC(), role: "BackgroundDelivery", text: txt})
				}
			}
		}
	}
	if !hasUser || len(lines) == 0 {
		return "", false, nil
	}
	// Keep the most recent turns that fit within maxBytes.
	var kept []string
	total := 0
	for i := len(lines) - 1; i >= 0; i-- {
		entry := fmt.Sprintf("[%s] %s: %s\n", lines[i].ts.Format(time.RFC3339), lines[i].role, truncateUTF8Bytes(lines[i].text, 4096, "..."))
		if total+len(entry) > maxBytes && len(kept) > 0 {
			break
		}
		kept = append(kept, entry)
		total += len(entry)
	}
	for i, j := 0, len(kept)-1; i < j; i, j = i+1, j-1 {
		kept[i], kept[j] = kept[j], kept[i]
	}
	return strings.Join(kept, "\n"), true, nil
}

func nullableString(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func sumRunTotalTokens(s *conversation, state *runState, runID string) uint64 {
	if s == nil || state == nil {
		return 0
	}
	var total int64
	add := func(u run.Usage) {
		if u.Input != nil && *u.Input > 0 {
			total += *u.Input
		}
		if u.Output != nil && *u.Output > 0 {
			total += *u.Output
		}
	}
	for _, e := range s.events {
		if e.RunID != runID {
			continue
		}
		switch e.Type {
		case "model.response.completed":
			add(fromJSON[journal.ResponseData](e.Data).Usage)
		case "model.attempt.failed":
			add(fromJSON[journal.AttemptFailedData](e.Data).Usage)
		}
	}
	for _, u := range state.subagentUsage {
		add(u)
	}
	if total < 0 {
		return 0
	}
	return uint64(total)
}
