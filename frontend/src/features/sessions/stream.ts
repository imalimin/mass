import type { Schema } from '../../lib/api'
import { parseEvent } from '../../lib/agui'
export type UIState = Schema['UIState']
function toolParent(state: UIState, id: unknown) {
  if (typeof id !== 'string' || !id) return undefined
  if (!state.messages.some(message => message.id === id)) state.messages.push({ id, text: '', closed: true, incomplete: false })
  return id
}

export function reduceEvent(previous: UIState, input: unknown, session: string, run: string, space?: string): UIState {
  const event = parseEvent(input), state = structuredClone(previous)
  if (event.type === 'RUN_STARTED' || event.type === 'RUN_FINISHED') { if (event.threadId !== session || event.runId !== run) throw new Error('stream_scope_mismatch') }
  switch (event.type) {
    case 'RUN_STARTED': state.status = 'queued'; break
    case 'RUN_FINISHED': state.status = 'succeeded'; delete state.pending_interaction; break
    case 'RUN_ERROR': state.status = event.code === 'RUN_CANCELLED' ? 'cancelled' : 'failed'; state.error = event.code === 'RUN_CANCELLED' ? 'run_cancelled' : event.code ?? 'run_failed'; delete state.pending_interaction; break
    case 'TEXT_MESSAGE_START': if (state.messages.some(m => m.id === event.messageId)) throw new Error('duplicate_message'); state.messages.push({ id: event.messageId, text: '', closed: false, incomplete: false }); break
    case 'TEXT_MESSAGE_CONTENT': { const m = state.messages.find(m => m.id === event.messageId); if (!m || m.closed) throw new Error('message_not_open'); m.text += event.delta; break }
    case 'TEXT_MESSAGE_END': { const m = state.messages.find(m => m.id === event.messageId); if (!m || m.closed) throw new Error('message_not_open'); m.closed = true; break }
    case 'TOOL_CALL_START': {
      if (state.tools.some(t => t.id === event.toolCallId)) throw new Error('duplicate_tool')
      state.tools.push({ id: event.toolCallId, name: event.toolCallName, arguments: '', result: '', status: 'parameters', standard: true, parent_message_id: toolParent(state, event.parentMessageId) })
      break
    }
    case 'TOOL_CALL_ARGS': { const t = state.tools.find(t => t.id === event.toolCallId); if (!t) throw new Error('tool_not_open'); t.arguments += event.delta; break }
    case 'TOOL_CALL_END': { const t = state.tools.find(t => t.id === event.toolCallId); if (!t) throw new Error('tool_not_open'); t.status = 'parameters_complete'; break }
    case 'TOOL_CALL_RESULT': { const t = state.tools.find(t => t.id === event.toolCallId); if (!t) throw new Error('tool_not_open'); if (typeof event.content !== 'string') throw new Error('unsupported_tool_result'); t.result = event.content; t.status = 'completed'; break }
    case 'CUSTOM': {
      const v = event.value as Record<string, unknown>
      if (v.threadId !== session || v.runId !== run) throw new Error('stream_scope_mismatch')
      switch (event.name) {
        case 'mass.run.status.v1': if (typeof v.status === 'string') state.status = v.status; if (typeof v.cancelRequested === 'boolean') state.cancel_requested = v.cancelRequested; break
        case 'mass.message.status.v1': { const m = state.messages.find(m => m.id === v.messageId); if (m && v.status === 'incomplete') m.incomplete = true; break }
        case 'mass.tool.status.v1': {
          let t = state.tools.find(t => t.id === v.toolCallId)
          if (!t && typeof v.toolCallId === 'string') {
            t = { id: v.toolCallId, name: typeof v.toolName === 'string' ? v.toolName : '工具参数见 Trace', arguments: '', result: '', status: '', standard: false, parent_message_id: toolParent(state, v.parentMessageId) }
            state.tools.push(t)
          }
          if (t && typeof v.status === 'string') t.status = v.status
          break
        }
        case 'mass.plan.v1': { const plan = v.plan as Schema['RuntimePlan']; if (!plan || !Number.isSafeInteger(plan.revision) || plan.revision < 1 || !Array.isArray(plan.steps) || plan.steps.length > 100 || !plan.steps.every(s => typeof s.id === 'string' && typeof s.title === 'string' && ['pending', 'in_progress', 'completed', 'skipped'].includes(s.status))) throw new Error('invalid_plan'); if (state.plan && plan.revision < state.plan.revision) throw new Error('plan_revision_regressed'); state.plan = plan; break }
        case 'mass.interaction.v1': {
          if (v.status === 'waiting_input' && v.interaction && typeof v.interaction === 'object') {
            state.pending_interaction = v.interaction as Schema['PendingInteraction']
            state.status = 'waiting_input'
          } else {
            delete state.pending_interaction
          }
          break
        }
        case 'mass.artifact.v1': { const a = v.artifact as Schema['RuntimeArtifact']; if (!a || typeof a.id !== 'string' || a.run_id !== run || a.session_id !== session || (space !== undefined && a.space_id !== space) || a.download_url !== `/api/v1/spaces/${a.space_id}/artifacts/${a.id}/download`) throw new Error('invalid_artifact'); if (!state.artifacts.some(x => x.id === a.id)) state.artifacts.push(a); break }
        case 'mass.usage.v1': { const usage = v.usage as Schema['RuntimeUsage']; if (!usage || !['input_tokens', 'output_tokens', 'cache_read_tokens', 'cache_write_tokens'].every(k => usage[k as keyof typeof usage] === null || (Number.isSafeInteger(usage[k as keyof typeof usage]) && (usage[k as keyof typeof usage] as number) >= 0))) throw new Error('invalid_usage'); state.usage = usage; break }
        case 'mass.subagent.v1': {
          if (typeof v.subagentId !== 'string' || typeof v.parentCallId !== 'string' || typeof v.status !== 'string') break
          const usage = (v.usage && typeof v.usage === 'object' ? v.usage : { input_tokens: null, output_tokens: null, cache_read_tokens: null, cache_write_tokens: null }) as Schema['RuntimeUsage']
          const item: Schema['UISubagent'] = {
            subagent_id: v.subagentId,
            parent_call_id: v.parentCallId,
            ...(typeof v.agentAlias === 'string' && v.agentAlias ? { agent_alias: v.agentAlias } : {}),
            ...(typeof v.resumedFrom === 'string' && v.resumedFrom ? { resumed_from: v.resumedFrom } : {}),
            ...(typeof v.role === 'string' && v.role ? { role: v.role } : {}),
            mode: typeof v.mode === 'string' ? v.mode : 'read_only',
            status: v.status,
            steps_completed: typeof v.stepsCompleted === 'number' ? v.stepsCompleted : 0,
            ...(typeof v.activeTool === 'string' && v.activeTool ? { active_tool: v.activeTool } : {}),
            usage,
            duration_ms: typeof v.durationMs === 'number' ? v.durationMs : 0,
            ...(typeof v.error === 'string' && v.error ? { error: v.error } : {}),
          }
          state.subagents ??= []
          const idx = state.subagents.findIndex(x =>
            item.parent_call_id ? x.parent_call_id === item.parent_call_id : x.subagent_id === item.subagent_id,
          )
          if (idx >= 0) state.subagents[idx] = item
          else state.subagents.push(item)
          break
        }
      }
      break
    }
  }
  return state
}
