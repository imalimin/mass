import type { Schema } from '../../lib/api'

export type CompanionSchedule = Schema['CompanionSchedule']
export type CompanionWatcher = Schema['CompanionWatcher']
export type CompanionWebhook = Schema['CompanionWebhook']

export type PlanItemVisualState = {
  key: 'enabled' | 'disabled' | 'tripped' | 'completed'
  label: string
}

export function isScheduleTripped(item: CompanionSchedule): boolean {
  return item.last_status === 'circuit_tripped' || item.consecutive_failures >= 3
}

export function isScheduleExpired(item: CompanionSchedule): boolean {
  if (item.enabled) return false
  if (item.kind === 'once') return true
  return isScheduleTripped(item) || item.last_status === 'permission_revoked'
}

export function getScheduleState(item: CompanionSchedule): PlanItemVisualState {
  if (isScheduleTripped(item)) return { key: 'tripped', label: '已熔断' }
  if (item.last_status === 'permission_revoked') return { key: 'tripped', label: '权限失效' }
  if (item.enabled) return { key: 'enabled', label: '启用中' }
  if (item.kind === 'once') {
    if (item.last_status === 'cancelled') return { key: 'disabled', label: '已取消' }
    return { key: 'completed', label: '已完成' }
  }
  return { key: 'disabled', label: '已暂停' }
}

export function isWatcherExpired(item: CompanionWatcher): boolean {
  return !item.enabled
}

export function getWatcherState(item: CompanionWatcher): PlanItemVisualState {
  if (item.enabled) return { key: 'enabled', label: '监控中' }
  if (item.consecutive_errors >= 3) return { key: 'tripped', label: '已熔断' }
  return { key: 'disabled', label: '已失效' }
}

export function isWebhookExpired(item: CompanionWebhook): boolean {
  return !item.enabled
}

export function getWebhookState(item: CompanionWebhook): PlanItemVisualState {
  if (item.enabled) return { key: 'enabled', label: '启用中' }
  return { key: 'disabled', label: '已失效' }
}

export function partitionCompanionPlans(
  schedules: CompanionSchedule[],
  watchers: CompanionWatcher[],
  webhooks: CompanionWebhook[],
) {
  const activeSchedules: CompanionSchedule[] = []
  const expiredSchedules: CompanionSchedule[] = []
  for (const item of schedules) {
    if (isScheduleExpired(item)) expiredSchedules.push(item)
    else activeSchedules.push(item)
  }

  const activeWatchers: CompanionWatcher[] = []
  const expiredWatchers: CompanionWatcher[] = []
  for (const item of watchers) {
    if (isWatcherExpired(item)) expiredWatchers.push(item)
    else activeWatchers.push(item)
  }

  const activeWebhooks: CompanionWebhook[] = []
  const expiredWebhooks: CompanionWebhook[] = []
  for (const item of webhooks) {
    if (isWebhookExpired(item)) expiredWebhooks.push(item)
    else activeWebhooks.push(item)
  }

  return {
    activeSchedules,
    expiredSchedules,
    activeWatchers,
    expiredWatchers,
    activeWebhooks,
    expiredWebhooks,
    expiredCount: expiredSchedules.length + expiredWatchers.length + expiredWebhooks.length,
  }
}
