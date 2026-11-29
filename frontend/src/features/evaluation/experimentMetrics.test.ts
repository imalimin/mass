import { describe, expect, it } from 'vitest'
import {
  buildCaseRows,
  buildExperimentCsv,
  completedTurnCount,
  failedTurnNumber,
  filterAndOrderCases,
  formatCompactCount,
  formatDurationMs,
  formatRate,
  summarizeExperiment,
  turnPreview,
  type EvaluationCase,
  type Experiment,
} from './experimentMetrics'

const baseExperiment: Experiment = {
  id: 'exp_9k4m2p8q',
  space_id: 'spc_1',
  actor_id: '00000000-0000-0000-0000-000000000001',
  created_at: '2026-11-28T07:42:00Z',
  dataset_id: 'ds_1',
  dataset_name: '客服售后多轮质检',
  dataset_version: 5,
  agent_id: 'agt_1',
  agent_version_id: '00000000-0000-0000-0000-000000000002',
  concurrency: 4,
  completed_at: '2026-11-28T07:45:00Z',
  status: 'completed',
  case_count: 3,
  succeeded: 2,
  failed: 1,
  result: {
    '1': {
      status: 'succeeded',
      session_id: 'ses_1',
      run_ids: ['run_1a', 'run_1b'],
      input_tokens: 4000,
      input_cached_tokens: 2000,
      output_tokens: 1000,
      reasoning_tokens: 200,
      duration_ms: 4000,
      step_count: 4,
    },
    '2': {
      status: 'failed',
      session_id: 'ses_2',
      run_ids: ['run_2a', 'run_2b'],
      failure_stage: 'run',
      failure_code: 'timeout',
      input_tokens: 6000,
      input_cached_tokens: 3000,
      output_tokens: 1500,
      reasoning_tokens: 400,
      duration_ms: 14000,
      step_count: 8,
    },
    '3': {
      status: 'succeeded',
      session_id: 'ses_3',
      run_ids: ['run_3a'],
      input_tokens: 2000,
      input_cached_tokens: 1000,
      output_tokens: 500,
      reasoning_tokens: 0,
      duration_ms: 6000,
      step_count: 3,
    },
  },
}

const sampleCases: EvaluationCase[] = [
  {
    turns: [
      { content: [{ type: 'text', text: '订单 #88321 物流一直没更新' }] },
      { content: [{ type: 'text', text: '请帮我催单' }] },
    ],
  },
  {
    turns: [
      { content: [{ type: 'text', text: '发票抬头开错了，需要重开' }] },
      { content: [{ type: 'text', text: '新抬头是星河智算' }] },
      { content: [{ type: 'text', text: '多久能收到邮件？' }] },
    ],
  },
  {
    turns: [
      { content: [{ type: 'text', text: '查看商品破损图' }, { type: 'image_url', image_url: { url: 'https://example.com/a.png' } }] },
    ],
  },
]

describe('experimentMetrics', () => {
  it('computes turn previews including multimodal tags', () => {
    expect(turnPreview(sampleCases[0].turns[0])).toBe('订单 #88321 物流一直没更新')
    expect(turnPreview(sampleCases[2].turns[0])).toBe('查看商品破损图 [图片]')
    expect(turnPreview({ content: [{ type: 'video_url', video_url: { url: 'https://example.com/v.mp4' } }] })).toBe('[视频]')
    expect(turnPreview(undefined)).toBe('（空输入）')
  })

  it('computes completed and failed turn counts accurately', () => {
    expect(completedTurnCount({ status: 'active', run_ids: ['r1', 'r2'], input_tokens: null, input_cached_tokens: null, output_tokens: null, reasoning_tokens: null, duration_ms: null, step_count: null }, false)).toBe(1)
    expect(completedTurnCount({ status: 'active', run_ids: ['r1', 'r2'], input_tokens: null, input_cached_tokens: null, output_tokens: null, reasoning_tokens: null, duration_ms: null, step_count: null }, true)).toBe(2)
    expect(failedTurnNumber({ status: 'failed', run_ids: ['r1'], failure_stage: 'submit_run', failure_code: 'rate_limited', input_tokens: null, input_cached_tokens: null, output_tokens: null, reasoning_tokens: null, duration_ms: null, step_count: null })).toBe(2)
    expect(failedTurnNumber({ status: 'failed', run_ids: ['r1', 'r2'], failure_stage: 'run', failure_code: 'timeout', input_tokens: null, input_cached_tokens: null, output_tokens: null, reasoning_tokens: null, duration_ms: null, step_count: null })).toBe(2)
    expect(failedTurnNumber({ status: 'failed', run_ids: [], failure_stage: 'create_session', failure_code: 'forbidden', input_tokens: null, input_cached_tokens: null, output_tokens: null, reasoning_tokens: null, duration_ms: null, step_count: null })).toBeNull()
  })

  it('builds case rows and summarizes experiment metrics', () => {
    const rows = buildCaseRows(baseExperiment, sampleCases, new Set())
    expect(rows).toHaveLength(3)
    expect(rows[1].failedTurn).toBe(2)
    expect(rows[1].completedTurns).toBe(1)
    expect(rows[0].cacheHitRate).toBeCloseTo(0.5)

    const summary = summarizeExperiment(baseExperiment, rows)
    expect(summary.total).toBe(3)
    expect(summary.finished).toBe(3)
    expect(summary.passRate).toBeCloseTo(2 / 3)
    expect(summary.avgDurationMs).toBeCloseTo(8000)
    expect(summary.maxDurationMs).toBe(14000)
    expect(summary.avgSteps).toBeCloseTo(5)
    expect(summary.totalSteps).toBe(15)
    expect(summary.totalInputTokens).toBe(12000)
    expect(summary.totalCachedTokens).toBe(6000)
    expect(summary.totalOutputTokens).toBe(3000)
    expect(summary.totalTokens).toBe(15000)
    expect(summary.cacheHitRate).toBeCloseTo(0.5)
  })

  it('orders active and failed cases first while running, preserves ordinal when completed', () => {
    const runningExp: Experiment = {
      ...baseExperiment,
      status: 'running',
      completed_at: null,
      result: null,
      succeeded: 1,
      failed: 1,
      case_progress: {
        '1': baseExperiment.result!['1'],
        '2': baseExperiment.result!['2'],
        '3': {
          status: 'active',
          session_id: 'ses_3',
          run_ids: ['run_3a'],
          input_tokens: null,
          input_cached_tokens: null,
          output_tokens: null,
          reasoning_tokens: null,
          duration_ms: null,
          step_count: null,
        },
      },
    }
    const rows = buildCaseRows(runningExp, sampleCases, new Set())
    const runningOrder = filterAndOrderCases(rows, { statusFilter: 'all', query: '', isRunning: true })
    expect(runningOrder.map(r => r.ordinal)).toEqual([3, 2, 1])

    const completedRows = buildCaseRows(baseExperiment, sampleCases, new Set())
    const completedOrder = filterAndOrderCases(completedRows, { statusFilter: 'all', query: '', isRunning: false })
    expect(completedOrder.map(r => r.ordinal)).toEqual([1, 2, 3])

    const searched = filterAndOrderCases(completedRows, { statusFilter: 'all', query: 'timeout', isRunning: false })
    expect(searched.map(r => r.ordinal)).toEqual([2])
  })

  it('formats metrics and exports escaped UTF-8 BOM CSV', () => {
    expect(formatDurationMs(450)).toBe('450ms')
    expect(formatDurationMs(6420)).toBe('6.4s')
    expect(formatDurationMs(125_000)).toBe('2m 5s')
    expect(formatCompactCount(840)).toBe('840')
    expect(formatCompactCount(42_600)).toBe('42.6k')
    expect(formatRate(0.875, 1)).toBe('87.5%')
    expect(formatRate(0.5, 0)).toBe('50%')

    const rows = buildCaseRows(baseExperiment, sampleCases, new Set())
    const csv = buildExperimentCsv(baseExperiment, rows)
    expect(csv.startsWith('\uFEFFexperiment_id,case_ordinal,status')).toBe(true)
    expect(csv).toContain('exp_9k4m2p8q,2,failed,run,timeout,发票抬头开错了，需要重开,1,3,6000,3000,50.0%,1500,400,14000,8,ses_2,run_2a;run_2b')
  })
})
