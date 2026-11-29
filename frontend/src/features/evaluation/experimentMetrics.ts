import type { Schema } from '../../lib/api'

export type Experiment = Schema['EvaluationExperiment']
export type Dataset = Schema['EvaluationDataset']
export type EvaluationCase = Schema['EvaluationCase']
export type EvaluationTurn = Schema['EvaluationTurn']
export type EvaluationProgress = Schema['EvaluationProgress']
export type CaseStatus = EvaluationProgress['status']
export type CaseStatusFilter = 'all' | 'active' | 'failed' | 'succeeded'

export interface CaseRow {
  ordinal: number
  turns: EvaluationTurn[]
  preview: string
  searchText: string
  status: CaseStatus
  progress?: EvaluationProgress
  acceptedTurns: number
  completedTurns: number
  totalTurns: number
  failedTurn: number | null
  cacheHitRate: number | null
}

export interface ExperimentSummary {
  total: number
  succeeded: number
  failed: number
  active: number
  pending: number
  finished: number
  passRate: number | null
  avgDurationMs: number | null
  maxDurationMs: number | null
  avgSteps: number | null
  totalSteps: number | null
  totalInputTokens: number
  totalCachedTokens: number
  totalOutputTokens: number
  totalReasoningTokens: number
  totalTokens: number
  cacheHitRate: number | null
  hasTokenMetrics: boolean
}

export const experimentStatusLabels: Record<Experiment['status'], string> = {
  queued: '排队中',
  running: '执行中',
  completed: '已完成',
  interrupted: '已中断',
}

export const caseStatusLabels: Record<CaseStatus, string> = {
  pending: '排队中',
  active: '执行中',
  succeeded: '成功',
  failed: '失败',
  unavailable: '不可用',
}

export const failureStageLabels: Record<NonNullable<EvaluationProgress['failure_stage']>, string> = {
  create_session: 'create_session',
  submit_run: 'submit_run',
  run: 'run_execution',
}

export function completedTurnCount(progress: EvaluationProgress | undefined, latestRunSucceeded: boolean): number {
  if (!progress) return 0
  const n = progress.run_ids.length
  if (progress.status === 'succeeded' || progress.failure_stage === 'submit_run' || latestRunSucceeded) return n
  return Math.max(0, n - 1)
}

export function failedTurnNumber(progress: EvaluationProgress | undefined): number | null {
  if (!progress || progress.status !== 'failed') return null
  if (!progress.failure_stage || progress.failure_stage === 'create_session') return null
  if (progress.failure_stage === 'submit_run') return progress.run_ids.length + 1
  return progress.run_ids.length > 0 ? progress.run_ids.length : null
}

export function turnPartsSummary(turn: EvaluationTurn | undefined): { text: string; images: number; videos: number } {
  if (!turn) return { text: '', images: 0, videos: 0 }
  const texts: string[] = []
  let images = 0
  let videos = 0
  for (const part of turn.content) {
    if (part.type === 'text') {
      if (part.text.trim()) texts.push(part.text)
    } else if (part.type === 'image_url') {
      images += 1
    } else if (part.type === 'video_url') {
      videos += 1
    }
  }
  return { text: texts.join('\n'), images, videos }
}

export function turnPreview(turn: EvaluationTurn | undefined): string {
  const { text, images, videos } = turnPartsSummary(turn)
  const normalized = text.replace(/\s+/g, ' ').trim()
  const tags: string[] = []
  if (images > 0) tags.push(images > 1 ? `[图片×${images}]` : '[图片]')
  if (videos > 0) tags.push(videos > 1 ? `[视频×${videos}]` : '[视频]')
  if (normalized && tags.length > 0) return `${normalized} ${tags.join(' ')}`
  if (normalized) return normalized
  if (tags.length > 0) return tags.join(' ')
  return '（空输入）'
}

export function buildCaseRows(
  experiment: Experiment,
  cases: EvaluationCase[] | undefined,
  succeededRunIds: ReadonlySet<string>,
): CaseRow[] {
  const progressMap = experiment.result ?? experiment.case_progress ?? {}
  const fallbackStatus: CaseStatus = experiment.status === 'interrupted' ? 'unavailable' : 'pending'
  const count = cases ? cases.length : experiment.case_count
  const rows: CaseRow[] = []

  for (let i = 0; i < count; i += 1) {
    const ordinal = i + 1
    const c = cases?.[i]
    const turns = c?.turns ?? []
    const progress = progressMap[String(ordinal)]
    const status: CaseStatus = progress?.status ?? fallbackStatus
    const lastRunId = progress?.run_ids[progress.run_ids.length - 1] ?? ''
    const acceptedTurns = progress?.run_ids.length ?? 0
    const completedTurns = completedTurnCount(progress, succeededRunIds.has(lastRunId))
    const totalTurns = turns.length
    const failedTurn = failedTurnNumber(progress)

    const inputTokens = progress?.input_tokens ?? null
    const cachedTokens = progress?.input_cached_tokens ?? null
    const cacheHitRate =
      inputTokens !== null && inputTokens > 0 && cachedTokens !== null
        ? Math.min(1, Math.max(0, cachedTokens / inputTokens))
        : null

    const preview = turns.length > 0 ? turnPreview(turns[0]) : `用例 #${ordinal}`
    const searchPieces = [
      `#${ordinal}`,
      String(ordinal),
      progress?.failure_code ?? '',
      progress?.failure_stage ?? '',
      progress?.session_id ?? '',
      ...(progress?.run_ids ?? []),
      ...turns.map(t => turnPartsSummary(t).text),
    ]

    rows.push({
      ordinal,
      turns,
      preview,
      searchText: searchPieces.join(' ').toLowerCase(),
      status,
      progress,
      acceptedTurns,
      completedTurns,
      totalTurns,
      failedTurn,
      cacheHitRate,
    })
  }

  return rows
}

export function summarizeExperiment(experiment: Experiment, rows: readonly CaseRow[]): ExperimentSummary {
  const total = experiment.case_count || rows.length
  const succeeded = experiment.succeeded
  const failed = experiment.failed
  const active = rows.filter(r => r.status === 'active').length
  const finished = succeeded + failed
  const pending = Math.max(0, total - finished - active)
  const passRate = finished > 0 ? succeeded / finished : null

  let durationSum = 0
  let durationCount = 0
  let maxDurationMs: number | null = null

  let stepsSum = 0
  let stepsCount = 0

  let totalInputTokens = 0
  let totalCachedTokens = 0
  let totalOutputTokens = 0
  let totalReasoningTokens = 0
  let hasTokenMetrics = false
  let hasCachedMetrics = false

  for (const row of rows) {
    const p = row.progress
    if (!p) continue
    if (p.duration_ms !== null) {
      durationSum += p.duration_ms
      durationCount += 1
      maxDurationMs = maxDurationMs === null ? p.duration_ms : Math.max(maxDurationMs, p.duration_ms)
    }
    if (p.step_count !== null) {
      stepsSum += p.step_count
      stepsCount += 1
    }
    if (p.input_tokens !== null || p.output_tokens !== null) {
      hasTokenMetrics = true
      totalInputTokens += p.input_tokens ?? 0
      totalOutputTokens += p.output_tokens ?? 0
      totalReasoningTokens += p.reasoning_tokens ?? 0
    }
    if (p.input_cached_tokens !== null) {
      hasCachedMetrics = true
      totalCachedTokens += p.input_cached_tokens
    }
  }

  const totalTokens = totalInputTokens + totalOutputTokens
  const cacheHitRate =
    hasCachedMetrics && totalInputTokens > 0
      ? Math.min(1, Math.max(0, totalCachedTokens / totalInputTokens))
      : null

  return {
    total,
    succeeded,
    failed,
    active,
    pending,
    finished,
    passRate,
    avgDurationMs: durationCount > 0 ? durationSum / durationCount : null,
    maxDurationMs,
    avgSteps: stepsCount > 0 ? stepsSum / stepsCount : null,
    totalSteps: stepsCount > 0 ? stepsSum : null,
    totalInputTokens,
    totalCachedTokens,
    totalOutputTokens,
    totalReasoningTokens,
    totalTokens,
    cacheHitRate,
    hasTokenMetrics,
  }
}

const runningStatusPriority: Record<CaseStatus, number> = {
  active: 0,
  failed: 1,
  succeeded: 2,
  pending: 3,
  unavailable: 4,
}

export function filterAndOrderCases(
  rows: readonly CaseRow[],
  options: { statusFilter: CaseStatusFilter; query: string; isRunning: boolean },
): CaseRow[] {
  const normalizedQuery = options.query.trim().toLowerCase()
  const filtered = rows.filter(row => {
    if (options.statusFilter !== 'all' && row.status !== options.statusFilter) return false
    if (normalizedQuery && !row.searchText.includes(normalizedQuery)) return false
    return true
  })

  if (!options.isRunning || options.statusFilter !== 'all') {
    return filtered
  }

  return [...filtered].sort((a, b) => {
    const diff = runningStatusPriority[a.status] - runningStatusPriority[b.status]
    return diff !== 0 ? diff : a.ordinal - b.ordinal
  })
}

export function formatDurationMs(ms: number | null): string {
  if (ms === null || !Number.isFinite(ms)) return '—'
  if (ms < 1000) return `${Math.round(ms)}ms`
  if (ms < 60_000) return `${(ms / 1000).toFixed(1)}s`
  const totalSeconds = Math.round(ms / 1000)
  const minutes = Math.floor(totalSeconds / 60)
  const seconds = totalSeconds % 60
  return seconds > 0 ? `${minutes}m ${seconds}s` : `${minutes}m`
}

export function formatCompactCount(n: number): string {
  if (!Number.isFinite(n)) return '—'
  if (n >= 1_000_000) return `${(n / 1_000_000).toFixed(1).replace(/\.0$/, '')}M`
  if (n >= 10_000) return `${(n / 1_000).toFixed(1).replace(/\.0$/, '')}k`
  if (n >= 1_000) return `${(n / 1_000).toFixed(1)}k`
  return String(Math.round(n))
}

export function formatInt(n: number | null | undefined): string {
  if (n === null || n === undefined || !Number.isFinite(n)) return '—'
  return Math.round(n).toLocaleString('en-US')
}

export function formatRate(ratio: number | null, digits = 1): string {
  if (ratio === null || !Number.isFinite(ratio)) return '—'
  const pct = (ratio * 100).toFixed(digits)
  return `${digits > 0 ? pct.replace(/\.0+$/, '') : pct}%`
}

function escapeCsvCell(value: string | number | null | undefined): string {
  if (value === null || value === undefined) return ''
  const str = String(value)
  if (/[",\r\n]/.test(str)) {
    return `"${str.replace(/"/g, '""')}"`
  }
  return str
}

export function buildExperimentCsv(experiment: Experiment, rows: readonly CaseRow[]): string {
  const header = [
    'experiment_id',
    'case_ordinal',
    'status',
    'failure_stage',
    'failure_code',
    'first_turn_input',
    'completed_turns',
    'total_turns',
    'input_tokens',
    'input_cached_tokens',
    'cache_hit_rate',
    'output_tokens',
    'reasoning_tokens',
    'duration_ms',
    'step_count',
    'session_id',
    'run_ids',
  ]

  const lines = [header.join(',')]
  for (const row of rows) {
    const p = row.progress
    lines.push(
      [
        experiment.id,
        row.ordinal,
        row.status,
        p?.failure_stage ?? '',
        p?.failure_code ?? '',
        row.preview,
        row.completedTurns,
        row.totalTurns,
        p?.input_tokens ?? '',
        p?.input_cached_tokens ?? '',
        row.cacheHitRate !== null ? `${(row.cacheHitRate * 100).toFixed(1)}%` : '',
        p?.output_tokens ?? '',
        p?.reasoning_tokens ?? '',
        p?.duration_ms ?? '',
        p?.step_count ?? '',
        p?.session_id ?? '',
        (p?.run_ids ?? []).join(';'),
      ]
        .map(escapeCsvCell)
        .join(','),
    )
  }

  return `\uFEFF${lines.join('\r\n')}\r\n`
}
