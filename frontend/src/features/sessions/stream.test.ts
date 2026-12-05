import { describe, expect, it } from 'vitest'
import { parseCheckpoint } from './checkpoint'
import { reduceEvent, type UIState } from './stream'
const empty = (): UIState => ({ status: 'queued', cancel_requested: false, messages: [], tools: [], artifacts: [], error: '', usage: { input_tokens: null, output_tokens: null, cache_read_tokens: null, cache_write_tokens: null } })
describe('persisted AG-UI state application', () => {
  it('separates parameter completion from tool execution and handles cancellation', () => {
    let s = empty()
    for (const e of [{ type: 'RUN_STARTED', threadId: 's', runId: 'r' }, { type: 'TOOL_CALL_START', toolCallId: 'c', toolCallName: 'read_file' }, { type: 'TOOL_CALL_ARGS', toolCallId: 'c', delta: '{"path":"a"}' }, { type: 'TOOL_CALL_END', toolCallId: 'c' }]) s = reduceEvent(s, e, 's', 'r')
    expect(s.tools[0].status).toBe('parameters_complete'); expect(s.tools[0].result).toBe('')
    s = reduceEvent(s, { type: 'TOOL_CALL_RESULT', messageId: 'm', toolCallId: 'c', content: '{"status":"completed"}', role: 'tool' }, 's', 'r')
    expect(s.tools[0].status).toBe('completed')
    s = reduceEvent(s, { type: 'RUN_ERROR', message: 'cancelled', code: 'RUN_CANCELLED' }, 's', 'r')
    expect(s.status).toBe('cancelled'); expect(s.error).toBe('run_cancelled')
  })
  it('retains incomplete text without treating it as a successful response', () => {
    let s = empty(); s = reduceEvent(s, { type: 'TEXT_MESSAGE_START', messageId: 'm', role: 'assistant' }, 's', 'r')
    s = reduceEvent(s, { type: 'TEXT_MESSAGE_CONTENT', messageId: 'm', delta: 'partial' }, 's', 'r')
    s = reduceEvent(s, { type: 'CUSTOM', name: 'mass.message.status.v1', value: { schemaVersion: 1, threadId: 's', runId: 'r', sourceEventIds: ['e'], messageId: 'm', status: 'incomplete' } }, 's', 'r')
    s = reduceEvent(s, { type: 'TEXT_MESSAGE_END', messageId: 'm' }, 's', 'r'); expect(s.messages[0]).toMatchObject({ text: 'partial', incomplete: true, closed: true })
    expect(() => reduceEvent(s, { type: 'RUN_FINISHED', threadId: 'other', runId: 'r' }, 's', 'r')).toThrow()
    expect(() => reduceEvent(s, { type: 'TEXT_MESSAGE_CONTENT', messageId: 'm', delta: 'late' }, 's', 'r')).toThrow()
  })
  it('keeps tool parent messages in order even for steps without text', () => {
    let state = empty()
    const events = [
      { type: 'TEXT_MESSAGE_START', messageId: 'm1', role: 'assistant' },
      { type: 'TEXT_MESSAGE_CONTENT', messageId: 'm1', delta: 'Inspect workspace' },
      { type: 'TEXT_MESSAGE_END', messageId: 'm1' },
      { type: 'TOOL_CALL_START', toolCallId: 'normal', toolCallName: 'list_files', parentMessageId: 'm1' },
      { type: 'CUSTOM', name: 'mass.tool.status.v1', value: {
        schemaVersion: 1, threadId: 's', runId: 'r', sourceEventIds: ['e'],
        toolCallId: 'large', toolName: 'write_file', parentMessageId: 'm2', status: 'parameters_complete',
      } },
      { type: 'TEXT_MESSAGE_START', messageId: 'm3', role: 'assistant' },
    ]
    for (const event of events) state = reduceEvent(state, event, 's', 'r')
    expect(state.messages.map(m => m.id)).toEqual(['m1', 'm2', 'm3'])
    expect(state.messages[1]).toMatchObject({ text: '', closed: true })
    expect(state.tools.map(t => [t.id, t.parent_message_id])).toEqual([['normal', 'm1'], ['large', 'm2']])
  })
  it('restores plan progress independently from the run outcome', () => {
    const plan = { revision: 2, steps: [{ id: 'report', title: 'Create summary', status: 'completed' }] }
    const event = { type: 'CUSTOM', name: 'mass.plan.v1', value: { schemaVersion: 1, threadId: 's', runId: 'r', sourceEventIds: ['e'], plan } }
    const before = empty(), after = reduceEvent(before, event, 's', 'r')
    expect(after.plan).toEqual(plan); expect(after.status).toBe('queued'); expect(before.plan).toBeUndefined()
    expect(() => reduceEvent(before, { ...event, value: { ...event.value, runId: 'other' } }, 's', 'r')).toThrow('stream_scope_mismatch')
    expect(() => reduceEvent(before, { ...event, value: { ...event.value, plan: { ...plan, steps: [{ id: 'x', title: 'x', status: 'pretended' }] } } }, 's', 'r')).toThrow('invalid_plan')
  })
  it('applies waiting_input interaction events and parses waiting_input checkpoints', () => {
    const interaction = {
      call_id: 'ask-1',
      questions: [{
        id: 'q1', header: '环境', prompt: '目标环境？', type: 'single_select' as const,
        options: [{ label: '开发' }, { label: '生产' }], allow_custom: true, required: true,
      }],
      paused_at: '2026-11-28T10:00:00Z',
      expires_at: '2026-11-28T12:00:00Z',
    }
    let state = empty()
    state = reduceEvent(state, {
      type: 'CUSTOM', name: 'mass.interaction.v1',
      value: { schemaVersion: 1, threadId: 's', runId: 'r', sourceEventIds: ['e1'], status: 'waiting_input', interaction },
    }, 's', 'r')
    expect(state.status).toBe('waiting_input')
    expect(state.pending_interaction).toEqual(interaction)

    const cp = parseCheckpoint({
      session_id: 's', cursor: '5', source_sequence: '5',
      protocol_profile: 'mass-agui-v1', mapper_version: 1, parser_version: 1,
      closed: false, state,
    }, 'sp', 's', 'r')
    expect(cp.state.status).toBe('waiting_input')
    expect(cp.state.pending_interaction?.call_id).toBe('ask-1')

    state = reduceEvent(state, {
      type: 'CUSTOM', name: 'mass.interaction.v1',
      value: { schemaVersion: 1, threadId: 's', runId: 'r', sourceEventIds: ['e2'], status: 'answered', callId: 'ask-1' },
    }, 's', 'r')
    expect(state.pending_interaction).toBeUndefined()
  })
  it('applies mass.subagent.v1 progress events and preserves subagents in checkpoints', () => {
    let state = empty()
    state = reduceEvent(state, {
      type: 'CUSTOM',
      name: 'mass.subagent.v1',
      value: {
        schemaVersion: 1,
        threadId: 's',
        runId: 'r',
        sourceEventIds: ['sa-1'],
        subagentId: 'sa1234567890abcd',
        parentCallId: 'call-sub-1',
        role: 'Explorer',
        mode: 'read_only',
        status: 'running',
        stepsCompleted: 2,
        activeTool: 'grep',
        usage: { input_tokens: 1200, output_tokens: 150, cache_read_tokens: 300, cache_write_tokens: null },
        durationMs: 1400,
      },
    }, 's', 'r')
    expect(state.subagents).toHaveLength(1)
    expect(state.subagents?.[0]).toMatchObject({
      subagent_id: 'sa1234567890abcd',
      parent_call_id: 'call-sub-1',
      role: 'Explorer',
      mode: 'read_only',
      status: 'running',
      steps_completed: 2,
      active_tool: 'grep',
    })

    const cp = parseCheckpoint({
      session_id: 's', cursor: '3', source_sequence: '3',
      protocol_profile: 'mass-agui-v1', mapper_version: 1, parser_version: 1,
      closed: false, state,
    }, 'sp', 's', 'r')
    expect(cp.state.subagents).toHaveLength(1)
    expect(cp.state.subagents?.[0].active_tool).toBe('grep')
  })
  it('tracks named subagent aliases and same-run resumed turns separately by parent_call_id', () => {
    let state = empty()
    state = reduceEvent(state, {
      type: 'CUSTOM',
      name: 'mass.subagent.v1',
      value: {
        schemaVersion: 1,
        threadId: 's',
        runId: 'r',
        sourceEventIds: ['sa-1'],
        subagentId: 'sa1234567890abcd',
        parentCallId: 'call-turn-1',
        agentAlias: 'reviewer',
        role: 'reviewer',
        mode: 'read_only',
        status: 'succeeded',
        stepsCompleted: 1,
        usage: { input_tokens: 500, output_tokens: 80, cache_read_tokens: null, cache_write_tokens: null },
        durationMs: 600,
      },
    }, 's', 'r')
    state = reduceEvent(state, {
      type: 'CUSTOM',
      name: 'mass.subagent.v1',
      value: {
        schemaVersion: 1,
        threadId: 's',
        runId: 'r',
        sourceEventIds: ['sa-2'],
        subagentId: 'sa1234567890abcd',
        parentCallId: 'call-turn-2',
        agentAlias: 'reviewer',
        resumedFrom: 'sa1234567890abcd',
        role: 'reviewer',
        mode: 'read_only',
        status: 'succeeded',
        stepsCompleted: 1,
        usage: { input_tokens: 700, output_tokens: 90, cache_read_tokens: null, cache_write_tokens: null },
        durationMs: 450,
      },
    }, 's', 'r')

    expect(state.subagents).toHaveLength(2)
    expect(state.subagents?.[0]).toMatchObject({
      subagent_id: 'sa1234567890abcd',
      parent_call_id: 'call-turn-1',
      agent_alias: 'reviewer',
    })
    expect(state.subagents?.[1]).toMatchObject({
      subagent_id: 'sa1234567890abcd',
      parent_call_id: 'call-turn-2',
      agent_alias: 'reviewer',
      resumed_from: 'sa1234567890abcd',
    })

    const cp = parseCheckpoint({
      session_id: 's', cursor: '4', source_sequence: '4',
      protocol_profile: 'mass-agui-v1', mapper_version: 1, parser_version: 1,
      closed: false, state,
    }, 'sp', 's', 'r')
    expect(cp.state.subagents).toHaveLength(2)
    expect(cp.state.subagents?.[1].resumed_from).toBe('sa1234567890abcd')
  })
})
