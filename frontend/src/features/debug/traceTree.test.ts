import { describe, expect, it } from 'vitest'
import { formatExactRaw, formatRawValue, resolveJsonData, tryParseJsonContainer } from './jsonData'
import { buildSessionTraceTree, buildTraceTree, filterTraceTree, summarizeTraceTree, type DiagnosticRecord, type JournalEvent, type RuntimeRun } from './traceTree'

function makeEvent(partial: Omit<Partial<JournalEvent>, 'data'> & { event_id: string; sequence: string; event_type: string; data?: Record<string, unknown> }): JournalEvent {
  return {
    space_id: 'sp_1',
    session_id: 'se_1',
    run_id: 'rn_1',
    schema_version: 1,
    actor: { kind: 'user', id: 'u-1' },
    occurred_at: '2026-11-27T10:00:00Z',
    recorded_at: '2026-11-27T10:00:00Z',
    content_refs: [],
    ...partial,
    data: (partial.data ?? {}) as JournalEvent['data'],
  }
}

describe('jsonData helpers', () => {
  it('parses JSON object and array strings while leaving plain strings untouched', () => {
    expect(tryParseJsonContainer('{"path":"notes.txt","count":2}')).toEqual({ path: 'notes.txt', count: 2 })
    expect(tryParseJsonContainer('[1, 2, {"a": true}]')).toEqual([1, 2, { a: true }])
    expect(tryParseJsonContainer('plain text')).toBeNull()
    expect(tryParseJsonContainer('"just a quoted string"')).toBeNull()
    expect(tryParseJsonContainer('{invalid json')).toBeNull()
  })

  it('resolves JSON strings into structured containers while keeping exact raw text', () => {
    const raw = '{"a":1,"b":"x"}'
    const resolved = resolveJsonData(raw)
    expect(resolved.isJson).toBe(true)
    if (resolved.isJson) {
      expect(resolved.value).toEqual({ a: 1, b: 'x' })
      expect(resolved.rawText).toBe(raw)
    }
    expect(formatRawValue(raw)).toBe('{\n  "a": 1,\n  "b": "x"\n}')
    expect(formatExactRaw(raw)).toBe(raw)
  })
})

describe('buildTraceTree', () => {
  it('nests tool calls, plans, and artifacts under their parent model call and enriches from diagnostics', () => {
    const events: JournalEvent[] = [
      makeEvent({ event_id: 'ev-run-start', sequence: '1', event_type: 'run.started' }),
      makeEvent({
        event_id: 'ev-ctx-1',
        sequence: '2',
        event_type: 'context.projected',
        data: { id: 'proj-1', epoch: 2, purpose: 'task', prefix_change_reason: 'append' },
      }),
      makeEvent({
        event_id: 'ev-model-start',
        sequence: '3',
        event_type: 'model.attempt.started',
        data: { id: 'att-1', purpose: 'task', projection_event_id: 'ev-ctx-1', message_id: 'msg-1', source: 'ark' },
      }),
      makeEvent({
        event_id: 'ev-model-done',
        sequence: '4',
        event_type: 'model.response.completed',
        causation_event_id: 'ev-model-start',
        data: {
          attempt_id: 'att-1',
          finish_reason: 'tool_calls',
          usage: { input_tokens: 500, output_tokens: 120, cache_read_tokens: 100 },
          observation: { duration_ms: 420, first_token_ms: 95, http_status: 200, component: 'ark' },
          calls: [
            { id: 'call-1', native_id: 'tc-1', name: 'write_file', arguments: '{"path":"notes.txt","content":"hi"}' },
            { id: 'call-2', native_id: 'tc-2', name: 'update_plan', arguments: '{"steps":[{"id":"s1","title":"Done","status":"completed"}]}' },
          ],
          preview: 'Working on notes.txt',
        },
      }),
      makeEvent({
        event_id: 'ev-art-1',
        sequence: '5',
        event_type: 'artifact.published',
        data: { id: 'art-1', name: 'notes.txt', path: 'notes.txt', media_type: 'text/plain', call_id: 'call-1' },
      }),
      makeEvent({
        event_id: 'ev-plan-1',
        sequence: '6',
        event_type: 'plan.updated',
        operation_id: 'call-2',
        causation_event_id: 'ev-model-done',
        data: { revision: 2, steps: [{ id: 's1', title: 'Done', status: 'completed' }] },
      }),
      makeEvent({
        event_id: 'ev-finish',
        sequence: '7',
        event_type: 'run.finished',
        data: { status: 'succeeded' },
      }),
    ]

    const diagnostics: DiagnosticRecord[] = [
      {
        seq: 10,
        type: 'model_step',
        role: 'assistant',
        run_id: 'rn_1',
        step: 1,
        attempt_id: 'att-1',
        start_event_id: 'ev-model-start',
        event_id: 'ev-model-done',
        purpose: 'task',
        model: {
          id: 'doubao-pro',
          status: 'succeeded',
          http_status: 200,
          duration_ms: 420,
          first_text_ms: 95,
          finish_reason: 'tool_calls',
          text: 'Working on notes.txt',
          reasoning: 'Need to write notes first.',
          usage: { input_tokens: 500, input_cached_tokens: 100, output_tokens: 120, reasoning_tokens: 0 },
          tool_calls: [
            { id: 'tc-1', type: 'function', function: { name: 'write_file', arguments: '{"path":"notes.txt","content":"hi"}' } },
            { id: 'tc-2', type: 'function', function: { name: 'update_plan', arguments: '{"steps":[]}' } },
          ],
        },
        tools: [
          { call_id: 'call-1', tool_call_id: 'tc-1', name: 'write_file', status: 'completed', duration_ms: 18, result: { ok: true, data: { bytes: 2 } } },
          { call_id: 'call-2', tool_call_id: 'tc-2', name: 'update_plan', status: 'completed', duration_ms: 5, result: { ok: true } },
        ],
      },
      {
        seq: 11,
        type: 'run_finished',
        role: 'system',
        run_id: 'rn_1',
        status: 'succeeded',
        duration_ms: 680,
      },
    ]

    const tree = buildTraceTree({ events, diagnostics, runID: 'rn_1' })
    expect(tree).toHaveLength(1)
    const root = tree[0]
    expect(root.kind).toBe('run')
    expect(root.durationMs).toBe(680)
    expect(root.children.map(c => c.kind)).toEqual(['run', 'context', 'model', 'run'])

    const ctxNode = root.children[1]
    expect(ctxNode.contextProjectionId).toBe('proj-1')
    expect(ctxNode.eventType).toBe('context.projected')

    const modelNode = root.children[2]
    expect(modelNode.title).toBe('大模型调用 #1')
    expect(modelNode.subtitle).toBe('doubao-pro')
    expect(modelNode.eventTypes).toEqual(['model.attempt.started', 'model.response.completed'])
    expect(modelNode.metrics?.inputTokens).toBe(500)
    expect(modelNode.metrics?.cachedTokens).toBe(100)
    const outputSection = modelNode.sections.find(s => s.id === 'output')
    expect(outputSection?.kind).toBe('model_output')
    expect(outputSection?.value).toEqual({
      reasoning: 'Need to write notes first.',
      text: 'Working on notes.txt',
      finishReason: 'tool_calls',
      toolCallCount: 2,
    })
    expect(modelNode.sections.some(s => s.id === 'reasoning')).toBe(false)

    // Tool calls nested under model call
    expect(modelNode.children).toHaveLength(2)
    expect(modelNode.children[0].kind).toBe('tool')
    expect(modelNode.children[0].title).toBe('write_file')
    expect(modelNode.children[0].durationMs).toBe(18)
    expect(modelNode.children[0].children.map(c => c.kind)).toEqual(['artifact'])

    expect(modelNode.children[1].title).toBe('update_plan')
    expect(modelNode.children[1].children.map(c => c.kind)).toEqual(['plan'])

    const summary = summarizeTraceTree(tree)
    expect(summary.modelCalls).toBe(1)
    expect(summary.toolCalls).toBe(2)
    expect(summary.failedNodes).toBe(0)
  })

  it('merges reasoning into Output, ignores whitespace-only text, and builds step-by-step Input messages', () => {
    const diagnostics: DiagnosticRecord[] = [
      {
        seq: 1,
        type: 'run_accepted',
        role: 'user',
        run_id: 'rn_io',
        message: { text: '检查日志并输出结论' },
      },
      {
        seq: 2,
        type: 'model_step',
        role: 'assistant',
        run_id: 'rn_io',
        step: 1,
        attempt_id: 'att-io-1',
        purpose: 'task',
        model: {
          id: 'deepseek-pro',
          status: 'succeeded',
          http_status: 200,
          duration_ms: 500,
          finish_reason: 'tool_calls',
          text: '\n\n   ',
          reasoning: '先读取日志文件。',
          tool_calls: [{ id: 'tc-1', type: 'function', function: { name: 'read_file', arguments: '{"path":"app.log"}' } }],
          usage: { input_tokens: 1000, input_cached_tokens: 400, output_tokens: 80, reasoning_tokens: 30 },
        },
        tools: [
          { call_id: 'call-1', tool_call_id: 'tc-1', name: 'read_file', status: 'completed', duration_ms: 15, result: { content: 'ERROR 500' } },
        ],
      },
      {
        seq: 3,
        type: 'model_step',
        role: 'assistant',
        run_id: 'rn_io',
        step: 2,
        attempt_id: 'att-io-2',
        purpose: 'task',
        model: {
          id: 'deepseek-pro',
          status: 'succeeded',
          http_status: 200,
          duration_ms: 400,
          finish_reason: 'stop',
          text: '发现 500 错误。',
          reasoning: '日志显示 HTTP 500。',
          usage: { input_tokens: 1400, input_cached_tokens: 900, output_tokens: 50, reasoning_tokens: 20 },
        },
        tools: [],
      },
    ]

    const tree = buildTraceTree({ events: [], diagnostics, runID: 'rn_io' })
    const runRoot = tree[0]
    expect(runRoot.children).toHaveLength(2)

    const step1 = runRoot.children[0]
    const step1Input = step1.sections.find(s => s.id === 'input')
    expect(step1Input?.kind).toBe('model_input')
    expect((step1Input?.value as { messages: Array<{ role: string; content?: string }> }).messages).toEqual([
      { role: 'user', content: '检查日志并输出结论' },
    ])
    const step1Output = step1.sections.find(s => s.id === 'output')
    expect(step1Output?.kind).toBe('model_output')
    expect(step1Output?.value).toEqual({
      reasoning: '先读取日志文件。',
      finishReason: 'tool_calls',
      toolCallCount: 1,
    })

    const step2 = runRoot.children[1]
    const step2Input = step2.sections.find(s => s.id === 'input')
    expect(step2Input?.kind).toBe('model_input')
    const step2Msgs = (step2Input?.value as { messages: Array<{ role: string; label?: string }> }).messages
    expect(step2Msgs.map(m => m.role)).toEqual(['user', 'assistant', 'tool'])
    expect(step2Msgs[2].label).toBe('read_file')

    const step2Output = step2.sections.find(s => s.id === 'output')
    expect(step2Output?.value).toEqual({
      reasoning: '日志显示 HTTP 500。',
      text: '发现 500 错误。',
      finishReason: 'stop',
    })
  })

  it('filters tree by category while preserving ancestor paths and returning empty when unmatched', () => {
    const events: JournalEvent[] = [
      makeEvent({
        event_id: 'ev-ctx-1',
        sequence: '1',
        event_type: 'context.projected',
        data: { id: 'proj-1', epoch: 1 },
      }),
      makeEvent({
        event_id: 'ev-model-start',
        sequence: '2',
        event_type: 'model.attempt.started',
        data: { id: 'att-1', purpose: 'task' },
      }),
      makeEvent({
        event_id: 'ev-model-done',
        sequence: '3',
        event_type: 'model.response.completed',
        causation_event_id: 'ev-model-start',
        data: {
          attempt_id: 'att-1',
          finish_reason: 'tool_calls',
          calls: [{ id: 'call-1', name: 'read_file', arguments: '{"path":"a.txt"}' }],
        },
      }),
    ]

    const tree = buildTraceTree({ events, runID: 'rn_1' })
    const contextOnly = filterTraceTree(tree, 'context.')
    expect(contextOnly).toHaveLength(1)
    expect(contextOnly[0].children).toHaveLength(1)
    expect(contextOnly[0].children[0].kind).toBe('context')

    const toolsOnly = filterTraceTree(tree, 'tool.')
    expect(toolsOnly).toHaveLength(1)
    expect(toolsOnly[0].children[0].kind).toBe('model')
    expect(toolsOnly[0].children[0].children[0].kind).toBe('tool')

    const artifactsOnly = filterTraceTree(tree, 'artifact.')
    expect(artifactsOnly).toHaveLength(0)
  })

  it('aggregates multiple runs chronologically with runID tagging and focused run highlight', () => {
    const makeRun = (id: string, createdAt: string, startedAt: string, finishedAt: string): RuntimeRun => ({
      owned_locally: true,
      owner_stale: false,
      id,
      space_id: 'sp_1',
      session_id: 'se_1',
      actor_id: 'u-1',
      user_event_id: `ue-${id}`,
      definition_ref: { role: 'definition', ordinal: 0, object_id: 'obj-1', sha256: 'a'.repeat(64) },
      definition: {
        version_id: 'v-1', agent_id: 'ag-1', debug: false, platform_version: '1', platform: 'Platform instructions',
        instructions: '# Agent instructions',
        skills: [
          {
            id: 'sk-1', version_id: 'sv-1', version: 'v1.0.0', sha256: 'b'.repeat(64),
            markdown: '# Report Skill\nUse weekly template.',
            resources: [{ path: 'templates/weekly.md', size: 120, sha256: 'c'.repeat(64), media_type: 'text/markdown' }],
            name: 'report-writer', description: 'Generate weekly reports',
          } as unknown as RuntimeRun['definition']['skills'][number],
        ],
        tools: [
          {
            name: 'write_file', version: '1', description: 'Write workspace file',
            schema: { type: 'object', properties: { path: { type: 'string' } } } as unknown as RuntimeRun['definition']['tools'][number]['schema'],
          },
        ],
        max_input_tokens: 1000, output_tokens: 100, max_steps: 5, timeout_seconds: 60,
        model: { id: 'm1', provider: 'ark', model_id: 'doubao-pro', endpoint: '', revision: 1, context_window: 8192, max_output_tokens: 1024, temperature: 0 },
      },
      build: 'dev',
      protocol_profile: 'mass-agui-v1',
      mapper_version: 1,
      parser_version: 1,
      created_at: createdAt,
      started_at: startedAt,
      finished_at: finishedAt,
      heartbeat_at: null,
      status: 'succeeded',
      cancel_requested: false,
      final_response_event_id: '',
      error: '',
      snapshot_error: '',
      workspace_snapshot_committed: true,
      usage: { input_tokens: 100, output_tokens: 50, cache_read_tokens: 0, cache_write_tokens: 0 },
    })

    const r1 = makeRun('rn_first', '2026-11-27T10:00:00Z', '2026-11-27T10:00:00.000Z', '2026-11-27T10:00:00.500Z')
    const r2 = makeRun('rn_second', '2026-11-27T10:01:00Z', '2026-11-27T10:01:00.000Z', '2026-11-27T10:01:00.800Z')

    const tree = buildSessionTraceTree([
      {
        run: r2,
        events: [makeEvent({ event_id: 'ev-2', run_id: r2.id, sequence: '2', event_type: 'context.projected', data: { id: 'proj-2', epoch: 1 } })],
        diagnostics: [{ seq: 2, type: 'run_accepted', role: 'user', run_id: r2.id, message: { text: '第二轮问题' } }],
      },
      {
        run: r1,
        events: [makeEvent({ event_id: 'ev-1', run_id: r1.id, sequence: '1', event_type: 'context.projected', data: { id: 'proj-1', epoch: 1 } })],
        diagnostics: [{ seq: 1, type: 'run_accepted', role: 'user', run_id: r1.id, message: { text: '第一轮问题' } }],
      },
    ], r1.id)

    expect(tree).toHaveLength(3)

    // Session config node at top, collapsed by default
    const configNode = tree[0]
    expect(configNode.kind).toBe('config')
    expect(configNode.title).toBe('会话配置')
    expect(configNode.defaultExpanded).toBe(false)
    expect(configNode.children.map(c => c.title)).toEqual(['System Prompt', 'Catalog Skills', 'Tools'])

    const promptNode = configNode.children[0]
    expect(promptNode.kind).toBe('prompt')
    const assembled = String(promptNode.sections.find(s => s.id === 'assembled-system-prompt')?.value ?? '')
    expect(assembled).toContain('Platform instructions')
    expect(assembled).toContain('# Agent instructions')
    expect(assembled).toContain('<available_skills>')
    expect(assembled).toContain('report-writer')

    const skillsNode = configNode.children[1]
    expect(skillsNode.children).toHaveLength(1)
    expect(skillsNode.children[0].title).toBe('report-writer')

    const toolsNode = configNode.children[2]
    expect(toolsNode.children).toHaveLength(1)
    expect(toolsNode.children[0].title).toBe('write_file')
    expect(toolsNode.children[0].sections.some(s => s.id === 'schema')).toBe(true)

    expect(tree[1].runID).toBe('rn_first')
    expect(tree[1].title).toContain('第 1 轮')
    expect(tree[1].subtitle).toBe('第一轮问题')
    expect(tree[1].focused).toBe(true)
    expect(tree[1].children[0].runID).toBe('rn_first')

    expect(tree[2].runID).toBe('rn_second')
    expect(tree[2].title).toContain('第 2 轮')
    expect(tree[2].subtitle).toBe('第二轮问题')
    expect(tree[2].children[0].runID).toBe('rn_second')

    const summary = summarizeTraceTree(tree)
    expect(summary.runCount).toBe(2)
    expect(summary.toolCalls).toBe(0)
    expect(summary.totalDurationMs).toBe(1300)
  })

  it('exposes the maximum per-step input tokens on each run node', () => {
    const events: JournalEvent[] = [
      makeEvent({ event_id: 'ev-m1-start', sequence: '1', event_type: 'model.attempt.started', data: { id: 'att-1', purpose: 'task' } }),
      makeEvent({
        event_id: 'ev-m1-done',
        sequence: '2',
        event_type: 'model.response.completed',
        causation_event_id: 'ev-m1-start',
        data: { attempt_id: 'att-1', usage: { input_tokens: 90000, output_tokens: 400 } },
      }),
      makeEvent({ event_id: 'ev-m2-start', sequence: '3', event_type: 'model.attempt.started', data: { id: 'att-2', purpose: 'task' } }),
      makeEvent({
        event_id: 'ev-m2-done',
        sequence: '4',
        event_type: 'model.response.completed',
        causation_event_id: 'ev-m2-start',
        data: { attempt_id: 'att-2', usage: { input_tokens: 142500, output_tokens: 520 } },
      }),
      makeEvent({ event_id: 'ev-m3-start', sequence: '5', event_type: 'model.attempt.started', data: { id: 'att-3', purpose: 'task' } }),
      makeEvent({
        event_id: 'ev-m3-done',
        sequence: '6',
        event_type: 'model.response.completed',
        causation_event_id: 'ev-m3-start',
        data: { attempt_id: 'att-3', usage: { input_tokens: 75102, output_tokens: 357 } },
      }),
    ]

    const run = {
      id: 'rn_peak',
      status: 'succeeded',
      created_at: '2026-11-27T10:00:00Z',
      started_at: '2026-11-27T10:00:00Z',
      finished_at: '2026-11-27T10:00:06.980Z',
      definition: { model: { model_id: 'deepseek-flash' } },
      usage: { input_tokens: 307602, output_tokens: 1277, cache_read_tokens: 206976, cache_write_tokens: 0 },
    } as unknown as RuntimeRun

    const tree = buildTraceTree({ run, events, runID: 'rn_peak' })
    expect(tree).toHaveLength(1)
    const root = tree[0]
    expect(root.metrics?.inputTokens).toBe(307602)
    expect(root.metrics?.maxInputTokens).toBe(142500)
    expect(root.meta).toContainEqual({ label: '最大输入 Token', value: '142500' })
    expect(root.children.every(child => child.metrics?.maxInputTokens === undefined)).toBe(true)
  })

  it('surfaces context compression status on run nodes and tags context.summary.created nodes with summary tone', () => {
    const plainTree = buildTraceTree({
      runID: 'rn_plain',
      events: [
        makeEvent({ event_id: 'ev-1', run_id: 'rn_plain', sequence: '1', event_type: 'context.projected', data: { id: 'p1', epoch: 1, purpose: 'task', prefix_change_reason: 'append' } }),
      ],
    })
    expect(plainTree[0].badges).toContainEqual({ label: '未压缩', tone: 'neutral' })
    expect(plainTree[0].meta).toContainEqual({ label: '上下文压缩', value: '未压缩' })

    const compressedTree = buildTraceTree({
      runID: 'rn_comp',
      events: [
        makeEvent({ event_id: 'ev-s1', run_id: 'rn_comp', sequence: '1', event_type: 'context.summary.created', data: { policy: 'rolling', through_sequence: '20' } }),
        makeEvent({ event_id: 'ev-p1', run_id: 'rn_comp', sequence: '2', event_type: 'context.projected', data: { id: 'p2', epoch: 2, purpose: 'task', prefix_change_reason: 'history_compressed' } }),
        makeEvent({ event_id: 'ev-s2', run_id: 'rn_comp', sequence: '3', event_type: 'context.summary.created', data: { policy: 'rolling', through_sequence: '40' } }),
      ],
    })
    expect(compressedTree[0].badges).toContainEqual({ label: '上下文压缩 ×2', tone: 'summary' })
    expect(compressedTree[0].meta).toContainEqual({ label: '上下文压缩', value: '已压缩（2 次）' })

    const summaryNode = compressedTree[0].children[0]
    expect(summaryNode.kind).toBe('summary')
    expect(summaryNode.eventType).toBe('context.summary.created')
    expect(summaryNode.badges).toContainEqual({ label: '上下文压缩', tone: 'summary' })

    const projectedAfterCompression = compressedTree[0].children[1]
    expect(projectedAfterCompression.kind).toBe('context')
    expect(projectedAfterCompression.badges).toContainEqual({ label: '压缩切换', tone: 'summary' })
  })

  it('joins summary records to journal events and replaces the covered message prefix', () => {
    const tree = buildTraceTree({
      runID: 'compressed',
      priorMessages: [{ role: 'user', content: 'old text' }, { role: 'assistant', content: 'old reply' }],
      events: [
        makeEvent({ event_id: 'sum', run_id: 'compressed', sequence: '12', event_type: 'context.summary.created' }),
      ],
      diagnostics: [
        { seq: 4, type: 'run_accepted', role: 'user', message: { text: 'continue' } },
        { seq: 5, type: 'context_summary', role: 'assistant', event_id: 'sum', call_id: 'c1',
          summary: { scope: 'older_turns', text: 'saved', ordered_source_blocks: [{ start: 1, end: 3 }] } },
        { seq: 6, type: 'model_step', role: 'assistant', model: { status: 'succeeded', text: 'done' } },
      ],
    })
    const [summary, model] = tree[0].children
    expect(summary.subtitle).toBe('older_turns')
    expect(summary.sections[0].value).toBe('saved')
    expect(model.kind).toBe('model')
    expect(model.sections.find(s => s.kind === 'model_input')?.value).toMatchObject({
      messages: [{ role: 'summary', content: 'saved' }, { role: 'user', content: 'continue' }],
    })
    expect(tree[0].children).toHaveLength(2)
  })

  it('replaces the overflow notice while retaining the compaction step', () => {
    const tree = buildTraceTree({
      runID: 'overflow',
      events: [],
      diagnostics: [
        { seq: 1, type: 'run_accepted', role: 'user', message: { text: 'old' } },
        { seq: 2, type: 'context_summary', role: 'assistant',
          summary: { scope: 'emergency_overflow', archive_path: 'tool-outputs/overflow-id.txt', text: 'partial', ordered_source_blocks: [{ start: 1, end: 2 }] } },
        { seq: 3, type: 'model_step', role: 'assistant', model: { status: 'succeeded', text: 'compacting' } },
        { seq: 4, type: 'context_summary', role: 'assistant',
          summary: { scope: 'all_prior', text: 'goal', ordered_source_blocks: [{ start: 2, end: 3 }] } },
        { seq: 5, type: 'model_step', role: 'assistant', model: { status: 'succeeded', text: 'done' } },
      ],
    })
    const [emergency, retry, , next] = tree[0].children
    expect(emergency.title).toBe('上下文超限紧急压缩')
    expect(retry.sections.find(s => s.kind === 'model_input')?.value).toMatchObject({
      messages: [{ role: 'summary', content: 'partial' }, { role: 'user', content: expect.stringContaining('overflow-id.txt') }],
    })
    expect(next.sections.find(s => s.kind === 'model_input')?.value).toMatchObject({
      messages: [{ role: 'summary', content: 'goal' }, { role: 'assistant', content: 'compacting' }],
    })
  })

  it('nests subagent_run and child model_step records under parent run_subagent tool node', () => {
    const tree = buildTraceTree({
      runID: 'rn_sub',
      events: [],
      diagnostics: [
        { seq: 2, type: 'run_accepted', role: 'user', run_id: 'rn_sub', message: { text: '委派调研' } },
        {
          seq: 3,
          type: 'model_step',
          role: 'assistant',
          run_id: 'rn_sub',
          step: 1,
          attempt_id: 'att-parent-1',
          purpose: 'task',
          model: {
            id: 'test-model',
            status: 'succeeded',
            finish_reason: 'tool_calls',
            tool_calls: [{ id: 'tc-1', type: 'function', function: { name: 'run_subagent', arguments: '{"task":"检查目录","role":"Explorer"}' } }],
          },
          tools: [{ call_id: 'call-parent-1', tool_call_id: 'tc-1', name: 'run_subagent', status: 'completed', duration_ms: 900 }],
        },
        {
          seq: 4,
          type: 'model_step',
          role: 'assistant',
          run_id: 'rn_sub',
          subagent_id: 'sa1234567890abcd',
          parent_call_id: 'call-parent-1',
          step: 1,
          attempt_id: 'att-child-1',
          purpose: 'task',
          model: {
            id: 'test-model',
            status: 'succeeded',
            finish_reason: 'stop',
            text: '子任务结果',
            usage: { input_tokens: 400, output_tokens: 40, input_cached_tokens: 100, reasoning_tokens: 0 },
          },
          tools: [],
        },
        {
          seq: 5,
          type: 'subagent_run',
          role: 'system',
          run_id: 'rn_sub',
          subagent_id: 'sa1234567890abcd',
          parent_call_id: 'call-parent-1',
          depth: 1,
          subagent_role: 'Explorer',
          mode: 'read_only',
          tools: ['read_file', 'glob', 'grep'],
          task: '检查目录',
          status: 'succeeded',
          side_effect: 'none',
          steps_used: 1,
          duration_ms: 900,
          usage: { input_tokens: 400, output_tokens: 40, input_cached_tokens: 100, reasoning_tokens: 0 },
        },
      ],
    })

    // Only the parent model_step sits directly under the run root; child step does not leak.
    expect(tree[0].children).toHaveLength(1)
    const parentModel = tree[0].children[0]
    expect(parentModel.kind).toBe('model')
    expect(parentModel.children).toHaveLength(1)

    const toolNode = parentModel.children[0]
    expect(toolNode.kind).toBe('tool')
    expect(toolNode.title).toBe('run_subagent')
    expect(toolNode.children).toHaveLength(1)

    const subNode = toolNode.children[0]
    expect(subNode.kind).toBe('subagent')
    expect(subNode.title).toBe('Sub-Agent · Explorer')
    expect(subNode.children).toHaveLength(1)
    expect(subNode.children[0].kind).toBe('model')
  })

  it('nests multi-turn resumed named subagent steps under each parent call without duplication', () => {
    const tree = buildTraceTree({
      runID: 'rn_resume',
      events: [],
      diagnostics: [
        { seq: 2, type: 'run_accepted', role: 'user', run_id: 'rn_resume', message: { text: '两轮代码审查' } },
        {
          seq: 3,
          type: 'model_step',
          role: 'assistant',
          run_id: 'rn_resume',
          step: 1,
          attempt_id: 'att-parent-1',
          purpose: 'task',
          model: {
            id: 'test-model',
            status: 'succeeded',
            finish_reason: 'tool_calls',
            tool_calls: [{ id: 'tc-1', type: 'function', function: { name: 'run_subagent', arguments: '{"subagent":"reviewer","task":"检查 PR"}' } }],
          },
          tools: [{ call_id: 'call-turn-1', tool_call_id: 'tc-1', name: 'run_subagent', status: 'completed', duration_ms: 500 }],
        },
        {
          seq: 4,
          type: 'model_step',
          role: 'assistant',
          run_id: 'rn_resume',
          subagent_id: 'sa22222222222222',
          parent_call_id: 'call-turn-1',
          step: 1,
          attempt_id: 'att-child-turn1',
          purpose: 'task',
          model: { id: 'test-model', status: 'succeeded', finish_reason: 'stop', text: '第一轮结论' },
          tools: [],
        },
        {
          seq: 5,
          type: 'subagent_run',
          role: 'system',
          run_id: 'rn_resume',
          subagent_id: 'sa22222222222222',
          parent_call_id: 'call-turn-1',
          depth: 1,
          agent_alias: 'reviewer',
          agent_id: 'agreviewer123456',
          version_id: '00000000-0000-0000-0000-000000000099',
          subagent_role: 'reviewer',
          mode: 'read_only',
          task: '检查 PR',
          status: 'succeeded',
          steps_used: 1,
          duration_ms: 500,
        },
        {
          seq: 6,
          type: 'model_step',
          role: 'assistant',
          run_id: 'rn_resume',
          step: 2,
          attempt_id: 'att-parent-2',
          purpose: 'task',
          model: {
            id: 'test-model',
            status: 'succeeded',
            finish_reason: 'tool_calls',
            tool_calls: [{ id: 'tc-2', type: 'function', function: { name: 'run_subagent', arguments: '{"resume_id":"sa22222222222222","task":"继续检查边界条件"}' } }],
          },
          tools: [{ call_id: 'call-turn-2', tool_call_id: 'tc-2', name: 'run_subagent', status: 'completed', duration_ms: 400 }],
        },
        {
          seq: 7,
          type: 'model_step',
          role: 'assistant',
          run_id: 'rn_resume',
          subagent_id: 'sa22222222222222',
          parent_call_id: 'call-turn-2',
          step: 2,
          attempt_id: 'att-child-turn2',
          purpose: 'task',
          model: { id: 'test-model', status: 'succeeded', finish_reason: 'stop', text: '第二轮补充结论' },
          tools: [],
        },
        {
          seq: 8,
          type: 'subagent_run',
          role: 'system',
          run_id: 'rn_resume',
          subagent_id: 'sa22222222222222',
          parent_call_id: 'call-turn-2',
          depth: 1,
          agent_alias: 'reviewer',
          agent_id: 'agreviewer123456',
          version_id: '00000000-0000-0000-0000-000000000099',
          resumed_from: 'sa22222222222222',
          subagent_role: 'reviewer',
          mode: 'read_only',
          task: '继续检查边界条件',
          status: 'succeeded',
          steps_used: 1,
          duration_ms: 400,
        },
      ],
    })

    // Only the 2 parent model_steps sit directly under the run root
    expect(tree[0].children).toHaveLength(2)

    const turn1Sub = tree[0].children[0].children[0].children[0]
    expect(turn1Sub.kind).toBe('subagent')
    expect(turn1Sub.badges.some(b => b.label === '@reviewer')).toBe(true)
    expect(turn1Sub.badges.some(b => b.label === '续聊')).toBe(false)
    expect(turn1Sub.children).toHaveLength(1)
    expect((turn1Sub.children[0].sections.find(s => s.id === 'output')?.value as { text?: string } | undefined)?.text).toBe('第一轮结论')

    const turn2Sub = tree[0].children[1].children[0].children[0]
    expect(turn2Sub.kind).toBe('subagent')
    expect(turn2Sub.id).not.toBe(turn1Sub.id)
    expect(turn2Sub.badges.some(b => b.label === '@reviewer')).toBe(true)
    expect(turn2Sub.badges.some(b => b.label === '续聊')).toBe(true)
    expect(turn2Sub.meta.some(m => m.label === '续聊自' && m.value === 'sa22222222222222')).toBe(true)
    expect(turn2Sub.children).toHaveLength(1)
    expect((turn2Sub.children[0].sections.find(s => s.id === 'output')?.value as { text?: string } | undefined)?.text).toBe('第二轮补充结论')
  })
})
