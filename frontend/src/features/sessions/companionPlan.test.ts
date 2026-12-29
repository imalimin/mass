import { describe, expect, it } from 'vitest'
import {
  getScheduleState,
  getWatcherState,
  getWebhookState,
  partitionCompanionPlans,
  type CompanionSchedule,
  type CompanionWatcher,
  type CompanionWebhook,
} from './companionPlan'

function makeSchedule(overrides: Partial<CompanionSchedule>): CompanionSchedule {
  return {
    id: 'sch_1',
    space_id: 'spc_1',
    actor_id: 'usr_1',
    agent_id: 'agt_1',
    primary_session_id: 'ses_1',
    name: 'test-schedule',
    kind: 'cron',
    spec: '0 9 * * 1-5',
    task_prompt: 'run',
    consume_digest: false,
    enabled: true,
    consecutive_failures: 0,
    created_at: '2026-12-29T00:00:00Z',
    updated_at: '2026-12-29T00:00:00Z',
    ...overrides,
  }
}

function makeWatcher(overrides: Partial<CompanionWatcher>): CompanionWatcher {
  return {
    id: 'wat_1',
    space_id: 'spc_1',
    actor_id: 'usr_1',
    agent_id: 'agt_1',
    primary_session_id: 'ses_1',
    name: 'test-watcher',
    driver: 'http_json',
    interval_seconds: 60,
    config: { url: 'https://example.com/status', operator: 'changed' },
    topic_key: 'watcher:wat_1',
    cooldown_seconds: 60,
    wake_prompt_template: 'check',
    enabled: true,
    next_check_at: '2026-12-29T01:00:00Z',
    consecutive_errors: 0,
    created_at: '2026-12-29T00:00:00Z',
    updated_at: '2026-12-29T00:00:00Z',
    ...overrides,
  }
}

function makeWebhook(overrides: Partial<CompanionWebhook>): CompanionWebhook {
  return {
    id: 'whk_1',
    space_id: 'spc_1',
    actor_id: 'usr_1',
    agent_id: 'agt_1',
    primary_session_id: 'ses_1',
    name: 'test-webhook',
    debounce_seconds: 30,
    wake_prompt_template: 'handle',
    pending_count: 0,
    enabled: true,
    created_at: '2026-12-29T00:00:00Z',
    updated_at: '2026-12-29T00:00:00Z',
    ...overrides,
  }
}

describe('companionPlan partition and states', () => {
  it('separates active schedules from completed once-schedules and tripped schedules', () => {
    const activeCron = makeSchedule({ id: 's1', name: 'hk-premarket', kind: 'cron', enabled: true })
    const pausedCron = makeSchedule({ id: 's2', name: 'paused-cron', kind: 'cron', enabled: false })
    const completedOnce = makeSchedule({ id: 's3', name: 'remind-once', kind: 'once', enabled: false, last_status: 'succeeded' })
    const cancelledOnce = makeSchedule({ id: 's4', name: 'cancel-once', kind: 'once', enabled: false, last_status: 'cancelled' })
    const trippedCron = makeSchedule({ id: 's5', name: 'tripped-cron', kind: 'cron', enabled: false, last_status: 'circuit_tripped', consecutive_failures: 3 })
    const revokedCron = makeSchedule({ id: 's6', name: 'revoked-cron', kind: 'cron', enabled: false, last_status: 'permission_revoked' })

    const activeWatcher = makeWatcher({ id: 'w1', enabled: true })
    const trippedWatcher = makeWatcher({ id: 'w2', enabled: false, consecutive_errors: 10 })
    const disabledWatcher = makeWatcher({ id: 'w3', enabled: false, consecutive_errors: 0 })

    const activeWebhook = makeWebhook({ id: 'wh1', enabled: true })
    const disabledWebhook = makeWebhook({ id: 'wh2', enabled: false })

    const result = partitionCompanionPlans(
      [activeCron, pausedCron, completedOnce, cancelledOnce, trippedCron, revokedCron],
      [activeWatcher, trippedWatcher, disabledWatcher],
      [activeWebhook, disabledWebhook],
    )

    expect(result.activeSchedules.map(s => s.id)).toEqual(['s1', 's2'])
    expect(result.expiredSchedules.map(s => s.id)).toEqual(['s3', 's4', 's5', 's6'])
    expect(result.activeWatchers.map(w => w.id)).toEqual(['w1'])
    expect(result.expiredWatchers.map(w => w.id)).toEqual(['w2', 'w3'])
    expect(result.activeWebhooks.map(wh => wh.id)).toEqual(['wh1'])
    expect(result.expiredWebhooks.map(wh => wh.id)).toEqual(['wh2'])
    expect(result.expiredCount).toBe(7)

    expect(getScheduleState(completedOnce)).toEqual({ key: 'completed', label: '已完成' })
    expect(getScheduleState(cancelledOnce)).toEqual({ key: 'disabled', label: '已取消' })
    expect(getScheduleState(trippedCron)).toEqual({ key: 'tripped', label: '已熔断' })
    expect(getScheduleState(revokedCron)).toEqual({ key: 'tripped', label: '权限失效' })
    expect(getScheduleState(pausedCron)).toEqual({ key: 'disabled', label: '已暂停' })

    expect(getWatcherState(activeWatcher)).toEqual({ key: 'enabled', label: '监控中' })
    expect(getWatcherState(trippedWatcher)).toEqual({ key: 'tripped', label: '已熔断' })
    expect(getWatcherState(disabledWatcher)).toEqual({ key: 'disabled', label: '已失效' })

    expect(getWebhookState(activeWebhook)).toEqual({ key: 'enabled', label: '启用中' })
    expect(getWebhookState(disabledWebhook)).toEqual({ key: 'disabled', label: '已失效' })
  })
})
