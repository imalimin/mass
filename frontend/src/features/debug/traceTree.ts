import type { Schema } from '../../lib/api'
import { isPlainObject, tryParseJsonContainer } from './jsonData'

export type JournalEvent = Schema['JournalEvent']
export type DiagnosticRecord = Schema['SessionDiagnosticRecord']
export type RuntimeRun = Schema['RuntimeRun']
export type ContentRef = JournalEvent['content_refs'][number]

export type TraceNodeKind =
  | 'config'
  | 'prompt'
  | 'skill'
  | 'run'
  | 'context'
  | 'summary'
  | 'model'
  | 'tool'
  | 'subagent'
  | 'artifact'
  | 'plan'
  | 'workspace'
  | 'event'

export type TraceNodeStatus = 'running' | 'succeeded' | 'failed' | 'cancelled' | 'pending' | 'info'
export type BadgeTone = 'neutral' | 'accent' | 'success' | 'warning' | 'danger' | 'summary'

export type TraceBadge = {
  label: string
  tone?: BadgeTone
}

export type TraceDetailSection = {
  id: string
  label: string
  value: unknown
  kind?: 'json' | 'text' | 'error' | 'model_input' | 'model_output'
}

export type TraceModelInputMessage = {
  role: 'system' | 'user' | 'assistant' | 'tool' | 'summary'
  label?: string
  content?: string
  toolCalls?: unknown[]
  attachments?: unknown[]
}

export type TraceModelInput = {
  source: 'projection' | 'reconstructed'
  messages: TraceModelInputMessage[]
  context?: Record<string, unknown>
}

export type TraceModelOutput = {
  reasoning?: string
  text?: string
  finishReason?: string
  toolCallCount?: number
}

export type TraceMetrics = {
  inputTokens?: number | null
  maxInputTokens?: number | null
  outputTokens?: number | null
  cachedTokens?: number | null
  reasoningTokens?: number | null
  httpStatus?: number | null
}

export type TraceNode = {
  id: string
  kind: TraceNodeKind
  runID?: string
  title: string
  subtitle?: string
  status: TraceNodeStatus
  sequence?: string
  eventType?: string
  eventTypes: string[]
  timestamp?: string
  durationMs?: number | null
  firstTokenMs?: number | null
  badges: TraceBadge[]
  metrics?: TraceMetrics
  meta: Array<{ label: string; value: string }>
  sections: TraceDetailSection[]
  raw: unknown
  contextProjectionId?: string
  contentRefs: ContentRef[]
  children: TraceNode[]
  defaultExpanded?: boolean
  focused?: boolean
}

export type TraceSummary = {
  runCount: number
  totalNodes: number
  modelCalls: number
  toolCalls: number
  failedNodes: number
  totalDurationMs: number | null
}

export type SessionRunTraceInput = {
  run: RuntimeRun
  events: JournalEvent[]
  diagnostics?: DiagnosticRecord[]
}

export type SessionConfigInput = {
  session?: Schema['RuntimeSession']
  sessionCreated?: DiagnosticRecord
  definition?: Schema['RuntimeDefinition']
}

type DiagnosticModelToolCall = {
  id?: string
  type?: string
  function?: { name?: string; arguments?: string }
}

type DiagnosticTool = {
  role?: string
  tool_call_id?: string
  call_id?: string
  name?: string
  status?: string
  duration_ms?: number | null
  result?: unknown
  artifact?: Record<string, unknown>
  artifact_size?: number
}

type DiagnosticModel = {
  id?: string
  status?: string
  http_status?: number
  duration_ms?: number
  first_text_ms?: number | null
  finish_reason?: string
  text?: string
  reasoning?: string | null
  tool_calls?: DiagnosticModelToolCall[]
  usage?: {
    input_tokens?: number
    input_cached_tokens?: number
    output_tokens?: number
    reasoning_tokens?: number
  } | null
  error?: string
}

type DiagnosticModelStep = DiagnosticRecord & {
  subagent_id?: string
  parent_call_id?: string
  step?: number
  attempt_id?: string
  retry_of?: string
  purpose?: string
  started_at?: string
  start_event_id?: string
  event_id?: string
  message_id?: string
  projection_event_id?: string
  component?: string
  context?: unknown
  model?: DiagnosticModel
  tools?: DiagnosticTool[]
}

type DiagnosticSubagentRun = DiagnosticRecord & {
  subagent_id?: string
  parent_call_id?: string
  parent_subagent_id?: string
  depth?: number
  agent_alias?: string
  agent_id?: string
  version_id?: string
  resumed_from?: string
  subagent_role?: string
  mode?: string
  tools?: string[]
  task?: string
  instructions?: string
  started_at?: string
  finished_at?: string
  duration_ms?: number
  status?: string
  error?: string
  side_effect?: string
  steps_used?: number
  final_model_seq?: number | null
  touched_files?: string[]
  usage?: {
    input_tokens?: number
    input_cached_tokens?: number
    output_tokens?: number
    reasoning_tokens?: number
  } | null
}

function asRecord(value: unknown): Record<string, unknown> {
  return isPlainObject(value) ? value : {}
}

function asString(value: unknown): string {
  return typeof value === 'string' ? value : ''
}

function asNumber(value: unknown): number | null {
  return typeof value === 'number' && Number.isFinite(value) ? value : null
}

function shortID(id: string): string {
  return id.length > 10 ? id.slice(0, 8) : id
}

export function formatDurationMs(ms?: number | null): string {
  if (ms === null || ms === undefined || !Number.isFinite(ms)) return ''
  if (ms < 1000) return `${Math.round(ms)} ms`
  if (ms < 60000) return `${(ms / 1000).toFixed(ms < 10000 ? 2 : 1)} s`
  const minutes = Math.floor(ms / 60000)
  const seconds = ((ms % 60000) / 1000).toFixed(1)
  return `${minutes}m ${seconds}s`
}

function normalizeStatus(status?: string): TraceNodeStatus {
  switch (status) {
    case 'succeeded':
    case 'completed':
      return 'succeeded'
    case 'failed':
    case 'error':
      return 'failed'
    case 'cancelled':
      return 'cancelled'
    case 'running':
      return 'running'
    case 'queued':
    case 'not_started':
    case 'pending':
      return 'pending'
    default:
      return 'info'
  }
}

function dedupeRefs(refs: ContentRef[]): ContentRef[] {
  const seen = new Set<string>()
  const out: ContentRef[] = []
  for (const ref of refs) {
    const key = `${ref.role}:${ref.ordinal}:${ref.object_id}`
    if (seen.has(key)) continue
    seen.add(key)
    out.push(ref)
  }
  return out
}

function eventMeta(event: JournalEvent): Array<{ label: string; value: string }> {
  const meta: Array<{ label: string; value: string }> = [
    { label: '序号', value: event.sequence },
    { label: '事件 ID', value: event.event_id },
  ]
  if (event.causation_event_id) meta.push({ label: '来源事件', value: event.causation_event_id })
  if (event.operation_id) meta.push({ label: '操作 ID', value: event.operation_id })
  if (event.occurred_at) meta.push({ label: '时间', value: new Date(event.occurred_at).toLocaleTimeString() })
  return meta
}

function extractUsage(rawUsage: unknown): TraceMetrics | undefined {
  const u = asRecord(rawUsage)
  const input = asNumber(u.input_tokens)
  const output = asNumber(u.output_tokens)
  const cached = asNumber(u.cache_read_tokens) ?? asNumber(u.input_cached_tokens)
  const reasoning = asNumber(u.reasoning_tokens)
  if (input === null && output === null && cached === null && reasoning === null) return undefined
  return { inputTokens: input, outputTokens: output, cachedTokens: cached, reasoningTokens: reasoning }
}

function findMaxInputTokens(nodes: TraceNode[]): number | null {
  let max: number | null = null
  const walk = (list: TraceNode[]) => {
    for (const node of list) {
      const value = node.metrics?.inputTokens
      if (typeof value === 'number' && Number.isFinite(value)) {
        max = max === null ? value : Math.max(max, value)
      }
      if (node.children.length > 0) walk(node.children)
    }
  }
  walk(nodes)
  return max
}

function phaseLabel(reason: string): string {
  const map: Record<string, string> = {
    initial: '冷启动',
    append: '正常追加',
    history_compressed: '压缩切换',
    configuration_changed: '配置切换',
    reasoning_stripped: '思考裁剪',
    tool_images_evicted: '图片裁剪',
    legacy: '历史记录',
  }
  return map[reason] ?? reason
}

function createArtifactNode(event: JournalEvent): TraceNode {
  const data = asRecord(event.data)
  const name = asString(data.name) || asString(data.path) || '产物'
  const mediaType = asString(data.media_type)
  const badges: TraceBadge[] = []
  if (mediaType) badges.push({ label: mediaType, tone: 'neutral' })
  return {
    id: `event-${event.event_id}`,
    kind: 'artifact',
    title: `产物发布 · ${name}`,
    subtitle: asString(data.path) || undefined,
    status: 'succeeded',
    sequence: event.sequence,
    eventType: event.event_type,
    eventTypes: [event.event_type],
    timestamp: event.occurred_at,
    badges,
    meta: eventMeta(event),
    sections: [{ id: 'data', label: '产物详情', value: data, kind: 'json' }],
    raw: event,
    contentRefs: event.content_refs,
    children: [],
  }
}

function createPlanNode(event: JournalEvent): TraceNode {
  const data = asRecord(event.data)
  const revision = asNumber(data.revision)
  const steps = Array.isArray(data.steps) ? data.steps : []
  const completed = steps.filter(step => isPlainObject(step) && (step.status === 'completed' || step.status === 'skipped')).length
  const badges: TraceBadge[] = []
  if (revision !== null) badges.push({ label: `修订 ${revision}`, tone: 'accent' })
  if (steps.length > 0) badges.push({ label: `${completed}/${steps.length}`, tone: completed === steps.length ? 'success' : 'neutral' })
  return {
    id: `event-${event.event_id}`,
    kind: 'plan',
    title: '任务计划更新',
    subtitle: steps.length > 0 ? `${steps.length} 个步骤` : undefined,
    status: 'succeeded',
    sequence: event.sequence,
    eventType: event.event_type,
    eventTypes: [event.event_type],
    timestamp: event.occurred_at,
    badges,
    meta: eventMeta(event),
    sections: [{ id: 'plan', label: '计划内容', value: data, kind: 'json' }],
    raw: event,
    contentRefs: event.content_refs,
    children: [],
  }
}

function createSummaryNode(record: DiagnosticRecord | undefined, messages: TraceModelInputMessage[], event?: JournalEvent): TraceNode {
  const summary = asRecord(record?.summary)
  const data = record ?? asRecord(event?.data)
  const text = asString(summary.text)
  const scope = asString(summary.scope) || asString(data.scope)
  const emergency = scope === 'emergency_overflow'
  const blocks = summary.ordered_source_blocks
  const end = Array.isArray(blocks) ? asNumber(asRecord(blocks.at(-1)).end) : null
  if (text && end !== null) {
    const start = messages[0]?.role === 'system' ? 1 : 0
    messages.splice(start, end - 1, { role: 'summary', label: '上下文摘要', content: text })
    const notice = messages.findIndex(m => m.role === 'user' && m.label === '上下文超限提示')
    if (notice >= 0) messages.splice(notice, 1)
    if (emergency) {
      const path = asString(summary.archive_path)
      messages.push({ role: 'user', label: '上下文超限提示', content: `请立即调用 compact_context 压缩历史。原文已归档至 $MASS_SESSION_DIR/${path}` })
    }
  }
  const sections: TraceDetailSection[] = []
  if (text) sections.push({ id: 'summary', label: '摘要正文', value: text, kind: 'text' })
  sections.push({ id: 'data', label: '摘要元数据', value: data, kind: 'json' })
  return {
    id: `summary-${event?.event_id ?? record?.event_id ?? record?.seq}`,
    kind: 'summary',
    title: emergency ? '上下文超限紧急压缩' : '上下文摘要生成',
    subtitle: scope || asString(data.policy),
    status: 'info',
    sequence: event?.sequence,
    timestamp: event?.occurred_at,
    eventType: 'context.summary.created',
    eventTypes: ['context.summary.created'],
    badges: [{ label: '上下文压缩', tone: 'summary' }],
    meta: event ? eventMeta(event) : [],
    sections,
    raw: data,
    contentRefs: event?.content_refs ?? [],
    children: [],
  }
}

function createContextNode(event: JournalEvent): TraceNode {
  const data = asRecord(event.data)
  const epoch = asNumber(data.epoch)
  const purpose = asString(data.purpose)
  const prefixReason = asString(data.prefix_change_reason)
  const badges: TraceBadge[] = []
  if (purpose) badges.push({ label: '任务', tone: 'accent' })
  if (epoch !== null) badges.push({ label: `Epoch ${epoch}`, tone: 'neutral' })
  if (prefixReason) badges.push({ label: phaseLabel(prefixReason), tone: prefixReason === 'history_compressed' ? 'summary' : 'neutral' })
  return {
    id: `event-${event.event_id}`,
    kind: 'context',
    title: '上下文投影',
    subtitle: asString(data.policy) || (asString(data.through_sequence) ? `水位 ${asString(data.through_sequence)}` : undefined),
    status: 'info',
    sequence: event.sequence,
    eventType: event.event_type,
    eventTypes: [event.event_type],
    timestamp: event.occurred_at,
    badges,
    meta: eventMeta(event),
    sections: [{ id: 'data', label: '投影元数据', value: data, kind: 'json' }],
    raw: event,
    contextProjectionId: event.event_type === 'context.projected' && typeof data.id === 'string' ? data.id : undefined,
    contentRefs: event.content_refs,
    children: [],
  }
}

function createWorkspaceNode(event: JournalEvent): TraceNode {
  const data = asRecord(event.data)
  const failed = event.event_type === 'workspace.snapshot.failed'
  const restored = event.event_type === 'workspace.restored'
  const title = failed ? '工作区快照失败' : restored ? '工作区快照恢复' : '工作区快照已创建'
  const reason = asString(data.reason)
  const badges: TraceBadge[] = []
  if (reason) badges.push({ label: reason, tone: failed ? 'danger' : 'neutral' })
  return {
    id: `event-${event.event_id}`,
    kind: 'workspace',
    title,
    subtitle: asString(data.id) ? shortID(asString(data.id)) : undefined,
    status: failed ? 'failed' : 'succeeded',
    sequence: event.sequence,
    eventType: event.event_type,
    eventTypes: [event.event_type],
    timestamp: event.occurred_at,
    badges,
    meta: eventMeta(event),
    sections: [{ id: 'data', label: '快照详情', value: data, kind: 'json' }],
    raw: event,
    contentRefs: event.content_refs,
    children: [],
  }
}

function createGenericEventNode(event: JournalEvent): TraceNode {
  const data = asRecord(event.data)
  let status: TraceNodeStatus = 'info'
  let title = event.event_type
  const badges: TraceBadge[] = []

  if (event.event_type === 'run.created') {
    title = '运行已创建'
  } else if (event.event_type === 'run.started') {
    title = '运行开始执行'
    status = 'info'
  } else if (event.event_type === 'run.cancel.requested') {
    title = '请求取消运行'
    status = 'cancelled'
    badges.push({ label: '取消请求', tone: 'warning' })
  } else if (event.event_type === 'run.finished') {
    const finishStatus = asString(data.status)
    status = normalizeStatus(finishStatus)
    title = finishStatus === 'succeeded' ? '运行完成' : finishStatus === 'failed' ? '运行失败' : finishStatus === 'cancelled' ? '运行已取消' : '运行结束'
    if (asString(data.error)) badges.push({ label: asString(data.error), tone: 'danger' })
    if (asString(data.snapshot_error)) badges.push({ label: `快照: ${asString(data.snapshot_error)}`, tone: 'warning' })
  } else if (event.event_type === 'operation.reconciled') {
    const outcome = asString(data.outcome)
    title = '操作状态对账'
    status = outcome === 'failed' ? 'failed' : outcome === 'completed' ? 'succeeded' : 'info'
    if (outcome) badges.push({ label: outcome, tone: outcome === 'failed' ? 'danger' : 'neutral' })
  }

  return {
    id: `event-${event.event_id}`,
    kind: event.event_type.startsWith('run.') ? 'run' : 'event',
    title,
    status,
    sequence: event.sequence,
    eventType: event.event_type,
    eventTypes: [event.event_type],
    timestamp: event.occurred_at,
    badges,
    meta: eventMeta(event),
    sections: [{ id: 'data', label: '事件数据', value: data, kind: 'json' }],
    raw: event,
    contentRefs: event.content_refs,
    children: [],
  }
}

function createToolChildEventNode(event: JournalEvent): TraceNode {
  const data = asRecord(event.data)
  if (event.event_type === 'artifact.published') return createArtifactNode(event)
  if (event.event_type === 'plan.updated') return createPlanNode(event)
  const phase = asString(data.phase)
  const name = asString(data.name)
  const label = event.event_type === 'tool.io.recorded'
    ? `工具 I/O · ${name || phase || event.sequence}`
    : event.event_type === 'tool.execution.input_resolved'
      ? `工具输入解析 · ${asString(data.engine) || event.sequence}`
      : event.event_type
  const badges: TraceBadge[] = []
  if (phase) badges.push({ label: phase, tone: phase === 'failed' ? 'danger' : 'neutral' })
  if (asString(data.side_effect) && asString(data.side_effect) !== 'none') {
    badges.push({ label: `副作用: ${asString(data.side_effect)}`, tone: asString(data.side_effect) === 'unknown' ? 'danger' : 'warning' })
  }
  return {
    id: `event-${event.event_id}`,
    kind: 'tool',
    title: label,
    status: phase === 'failed' ? 'failed' : 'info',
    sequence: event.sequence,
    eventType: event.event_type,
    eventTypes: [event.event_type],
    timestamp: event.occurred_at,
    badges,
    meta: eventMeta(event),
    sections: [{ id: 'data', label: '事件数据', value: data, kind: 'json' }],
    raw: event,
    contentRefs: event.content_refs,
    children: [],
  }
}

function tagRunID(nodes: TraceNode[], runID: string): TraceNode[] {
  if (!runID) return nodes
  return nodes.map(node => ({
    ...node,
    runID: node.runID ?? runID,
    children: tagRunID(node.children, runID),
  }))
}

function stringifyPreviewValue(value: unknown): string {
  if (typeof value === 'string') return value
  if (value === undefined || value === null) return ''
  try {
    return JSON.stringify(value, null, 2)
  } catch {
    return String(value)
  }
}

function normalizeInputRole(rawRole: unknown): TraceModelInputMessage['role'] {
  const role = asString(rawRole).toLowerCase()
  if (role === 'system' || role === 'user' || role === 'assistant' || role === 'tool' || role === 'summary') {
    return role
  }
  return 'user'
}

function extractContextInputMessages(rawContext: unknown): TraceModelInputMessage[] {
  const ctx = asRecord(rawContext)
  if (!Array.isArray(ctx.messages) || ctx.messages.length === 0) return []
  const out: TraceModelInputMessage[] = []
  for (const item of ctx.messages) {
    const rec = asRecord(item)
    const role = normalizeInputRole(rec.role)
    const content = asString(rec.content) || asString(rec.text)
    const toolCalls = Array.isArray(rec.tool_calls) && rec.tool_calls.length > 0 ? rec.tool_calls : undefined
    const attachments = Array.isArray(rec.attachments) && rec.attachments.length > 0 ? rec.attachments : undefined
    const label = asString(rec.name) || (role === 'tool' ? asString(rec.tool_call_id) : '') || undefined
    out.push({
      role,
      ...(label ? { label } : {}),
      ...(content ? { content } : {}),
      ...(toolCalls ? { toolCalls } : {}),
      ...(attachments ? { attachments } : {}),
    })
  }
  return out
}

function extractContextMetadata(rawContext: unknown): Record<string, unknown> | undefined {
  const ctx = asRecord(rawContext)
  if (Object.keys(ctx).length === 0) return undefined
  const meta: Record<string, unknown> = {}
  for (const [k, v] of Object.entries(ctx)) {
    if (k === 'messages' || k === 'tools') continue
    if (v !== undefined && v !== null) meta[k] = v
  }
  return Object.keys(meta).length > 0 ? meta : undefined
}

export function buildTraceTree(input: {
  events: JournalEvent[]
  diagnostics?: DiagnosticRecord[]
  run?: RuntimeRun
  runID?: string
  runIndex?: number
  defaultExpanded?: boolean
  focused?: boolean
  priorMessages?: TraceModelInputMessage[]
  onCollectedMessages?: (messages: TraceModelInputMessage[]) => void
}): TraceNode[] {
  const events = input.events ?? []
  const diagnostics = input.diagnostics ?? []
  const run = input.run
  const runID = run?.id ?? input.runID ?? events[0]?.run_id ?? ''

  // Index diagnostic model_step records by attempt_id, start_event_id, and event_id.
  // Sub-Agent records are indexed separately so they nest cleanly under their parent tool call.
  const stepByAttempt = new Map<string, DiagnosticModelStep>()
  const stepByStartEvent = new Map<string, DiagnosticModelStep>()
  const stepByResponseEvent = new Map<string, DiagnosticModelStep>()
  const summariesByEvent = new Map<string, DiagnosticRecord>()
  const modelSteps: DiagnosticModelStep[] = []
  const subStepsByCall = new Map<string, DiagnosticModelStep[]>()
  const subStepsByLegacyID = new Map<string, DiagnosticModelStep[]>()
  const subRunsByParentCall = new Map<string, DiagnosticSubagentRun[]>()
  const consumedSubagents = new Set<string>()
  const subagentKey = (sub: DiagnosticSubagentRun) =>
    `${sub.subagent_id || `sub-${sub.seq ?? 0}`}:${sub.parent_call_id || ''}`
  let acceptedDiag: DiagnosticRecord | undefined
  let finishedDiag: DiagnosticRecord | undefined

  for (const record of diagnostics) {
    if (record.type === 'model_step' || record.type === 'context_summary') {
      const step = record as DiagnosticModelStep
      if (step.subagent_id) {
        if (step.parent_call_id) {
          const callKey = `${step.subagent_id}:${step.parent_call_id}`
          const list = subStepsByCall.get(callKey) ?? []
          list.push(step)
          subStepsByCall.set(callKey, list)
        } else {
          const list = subStepsByLegacyID.get(step.subagent_id) ?? []
          list.push(step)
          subStepsByLegacyID.set(step.subagent_id, list)
        }
      } else {
        modelSteps.push(step)
        if (record.type === 'context_summary') {
          if (step.event_id) summariesByEvent.set(step.event_id, record)
          continue
        }
        if (step.attempt_id) stepByAttempt.set(step.attempt_id, step)
        if (step.start_event_id) stepByStartEvent.set(step.start_event_id, step)
        if (step.event_id) stepByResponseEvent.set(step.event_id, step)
      }
    } else if (record.type === 'subagent_run') {
      const sub = record as DiagnosticSubagentRun
      const parentCall = sub.parent_call_id || ''
      const list = subRunsByParentCall.get(parentCall) ?? []
      list.push(sub)
      subRunsByParentCall.set(parentCall, list)
    } else if (record.type === 'run_accepted') {
      acceptedDiag = record
    } else if (record.type === 'run_finished') {
      finishedDiag = record
    }
  }

  // Index completion events for model attempts and context projections
  const completionByStartEvent = new Map<string, JournalEvent>()
  const completionByAttemptID = new Map<string, JournalEvent>()
  const projectionByEventID = new Map<string, { id: string; contentRefs: ContentRef[] }>()
  const toolEventsByCallID = new Map<string, JournalEvent[]>()
  const artifactsByCallID = new Map<string, JournalEvent[]>()
  const plansByCallID = new Map<string, JournalEvent[]>()

  for (const event of events) {
    const data = asRecord(event.data)
    if (event.event_type === 'context.projected') {
      const projID = asString(data.id)
      if (projID) {
        projectionByEventID.set(event.event_id, { id: projID, contentRefs: event.content_refs })
      }
    } else if (event.event_type === 'model.response.completed' || event.event_type === 'model.attempt.failed') {
      if (event.causation_event_id) completionByStartEvent.set(event.causation_event_id, event)
      const attemptID = asString(data.attempt_id)
      if (attemptID) completionByAttemptID.set(attemptID, event)
    } else if (event.event_type.startsWith('tool.')) {
      const callID = asString(data.call_id) || event.operation_id || ''
      if (callID) {
        const list = toolEventsByCallID.get(callID) ?? []
        list.push(event)
        toolEventsByCallID.set(callID, list)
      }
    } else if (event.event_type === 'artifact.published') {
      const callID = asString(data.call_id)
      if (callID) {
        const list = artifactsByCallID.get(callID) ?? []
        list.push(event)
        artifactsByCallID.set(callID, list)
      }
    } else if (event.event_type === 'plan.updated') {
      const callID = event.operation_id ?? ''
      if (callID) {
        const list = plansByCallID.get(callID) ?? []
        list.push(event)
        plansByCallID.set(callID, list)
      }
    }
  }

  const historyMessages: TraceModelInputMessage[] = [...(input.priorMessages ?? [])]
  if (acceptedDiag) {
    const acceptedRec = asRecord(acceptedDiag.message)
    const userText = asString(acceptedRec.text)
    const userAttachments = Array.isArray(acceptedRec.attachments) && acceptedRec.attachments.length > 0
      ? acceptedRec.attachments
      : undefined
    if (userText || userAttachments) {
      historyMessages.push({
        role: 'user',
        ...(userText ? { content: userText } : {}),
        ...(userAttachments ? { attachments: userAttachments } : {}),
      })
    }
  }

  const consumedEvents = new Set<string>()
  const consumedSteps = new Set<DiagnosticModelStep>()
  const rootChildren: TraceNode[] = []
  let modelIndex = 0

  function buildToolNodesForModel(
    responseEvent: JournalEvent | undefined,
    diagStep: DiagnosticModelStep | undefined,
  ): TraceNode[] {
    const responseData = responseEvent ? asRecord(responseEvent.data) : {}
    const responseCalls = Array.isArray(responseData.calls) ? responseData.calls.map(asRecord) : []
    const diagToolCalls = diagStep?.model?.tool_calls ?? []
    const diagTools = diagStep?.tools ?? []

    // Collect ordered call IDs across response.calls, diag.tools, and tool events caused by responseEvent
    type ToolBundle = {
      callID: string
      nativeCallID?: string
      name: string
      argumentsRaw?: unknown
      diagTool?: DiagnosticTool
      events: JournalEvent[]
    }
    const bundles = new Map<string, ToolBundle>()
    const order: string[] = []

    const ensureBundle = (key: string, name: string): ToolBundle => {
      let existing = bundles.get(key)
      if (!existing) {
        existing = { callID: key, name, events: [] }
        bundles.set(key, existing)
        order.push(key)
      }
      if (!existing.name && name) existing.name = name
      return existing
    }

    // 1. From model.response.completed calls[]
    for (const call of responseCalls) {
      const callID = asString(call.id) || asString(call.native_id)
      if (!callID) continue
      const b = ensureBundle(callID, asString(call.name) || 'tool')
      b.nativeCallID = asString(call.native_id) || b.nativeCallID
      if (call.arguments !== undefined && call.arguments !== '') {
        b.argumentsRaw = call.arguments
      }
    }

    // 2. From diagnostics model_step.tools[] and model_step.model.tool_calls[]
    const nativeArgByID = new Map<string, unknown>()
    for (const tc of diagToolCalls) {
      if (tc.id && tc.function?.arguments !== undefined) {
        nativeArgByID.set(tc.id, tc.function.arguments)
      }
    }
    for (let i = 0; i < diagTools.length; i++) {
      const dt = diagTools[i]
      const callID = dt.call_id || dt.tool_call_id || `tool-${i + 1}`
      const b = ensureBundle(callID, dt.name || 'tool')
      b.diagTool = dt
      if (dt.tool_call_id) b.nativeCallID = dt.tool_call_id
      if (b.argumentsRaw === undefined) {
        const argFromNative = (dt.tool_call_id && nativeArgByID.get(dt.tool_call_id))
          ?? diagToolCalls[i]?.function?.arguments
        if (argFromNative !== undefined) b.argumentsRaw = argFromNative
      }
    }

    // 3. Attach journal tool.* events matching each callID (or matching responseEvent.event_id)
    if (responseEvent) {
      for (const [callID, list] of toolEventsByCallID.entries()) {
        const belongsToResponse = list.some(ev => asString(asRecord(ev.data).response_event_id) === responseEvent.event_id)
        if (belongsToResponse) {
          const firstData = asRecord(list[0].data)
          const b = ensureBundle(callID, asString(firstData.name) || 'tool')
          for (const ev of list) {
            if (!consumedEvents.has(ev.event_id)) {
              b.events.push(ev)
              consumedEvents.add(ev.event_id)
            }
          }
        }
      }
    }

    for (const callID of order) {
      const b = bundles.get(callID)!
      const evList = toolEventsByCallID.get(callID) ?? []
      for (const ev of evList) {
        if (!consumedEvents.has(ev.event_id)) {
          b.events.push(ev)
          consumedEvents.add(ev.event_id)
        }
      }
    }

    return order.map((callID, idx): TraceNode => {
      const b = bundles.get(callID)!
      const completedEv = b.events.find(e => e.event_type === 'tool.execution.completed')
      const startedEv = b.events.find(e => e.event_type === 'tool.execution.started')
      const completedData = completedEv ? asRecord(completedEv.data) : {}

      const resultObj = b.diagTool?.result !== undefined
        ? (tryParseJsonContainer(b.diagTool.result) ?? b.diagTool.result)
        : undefined
      const resultRec = asRecord(resultObj)

      const rawStatus = b.diagTool?.status || asString(completedData.status) || (startedEv ? 'running' : 'completed')
      const status = normalizeStatus(rawStatus)
      const durationMs = b.diagTool?.duration_ms ?? null
      const sideEffect = asString(resultRec.side_effect) || asString(completedData.side_effect)
      const toolError = asString(resultRec.error)

      const badges: TraceBadge[] = []
      if (toolError) badges.push({ label: toolError, tone: 'danger' })
      if (sideEffect && sideEffect !== 'none') {
        badges.push({ label: `副作用: ${sideEffect}`, tone: sideEffect === 'unknown' ? 'danger' : 'warning' })
      }
      if (isPlainObject(resultRec.data) && typeof resultRec.data.exit_code === 'number') {
        badges.push({
          label: `exit ${resultRec.data.exit_code}`,
          tone: resultRec.data.exit_code === 0 ? 'success' : 'danger',
        })
      }

      const meta: Array<{ label: string; value: string }> = [
        { label: '工具名称', value: b.name },
        { label: 'Call ID', value: b.callID },
      ]
      if (b.nativeCallID && b.nativeCallID !== b.callID) meta.push({ label: 'Tool Call ID', value: b.nativeCallID })
      if (durationMs !== null) meta.push({ label: '耗时', value: formatDurationMs(durationMs) })
      if (sideEffect) meta.push({ label: '副作用', value: sideEffect })

      const sections: TraceDetailSection[] = []
      if (b.argumentsRaw !== undefined) {
        sections.push({
          id: 'arguments',
          label: '调用参数 (Arguments)',
          value: b.argumentsRaw,
          kind: 'json',
        })
      }
      if (b.diagTool?.result !== undefined) {
        sections.push({
          id: 'result',
          label: '执行结果 (Result)',
          value: b.diagTool.result,
          kind: 'json',
        })
      } else if (asString(completedData.preview)) {
        sections.push({
          id: 'preview',
          label: '结果预览',
          value: asString(completedData.preview),
          kind: 'json',
        })
      }
      if (b.diagTool?.artifact) {
        sections.push({
          id: 'artifact',
          label: '生成产物',
          value: b.diagTool.artifact,
          kind: 'json',
        })
      }

      const children: TraceNode[] = []
      // Nest sub-events: tool.io.recorded, tool.execution.input_resolved, artifact.published, plan.updated
      for (const ev of b.events) {
        if (ev.event_type === 'tool.io.recorded' || ev.event_type === 'tool.execution.input_resolved') {
          children.push(createToolChildEventNode(ev))
        }
      }
      for (const ev of artifactsByCallID.get(callID) ?? []) {
        if (!consumedEvents.has(ev.event_id)) {
          consumedEvents.add(ev.event_id)
          children.push(createArtifactNode(ev))
        }
      }
      for (const ev of plansByCallID.get(callID) ?? []) {
        if (!consumedEvents.has(ev.event_id)) {
          consumedEvents.add(ev.event_id)
          children.push(createPlanNode(ev))
        }
      }
      for (const sub of subRunsByParentCall.get(callID) ?? []) {
        if (consumedSubagents.has(subagentKey(sub))) continue
        children.push(buildSubagentNode(sub))
      }

      const eventTypes = b.events.length > 0
        ? Array.from(new Set(b.events.map(e => e.event_type)))
        : ['tool.call']

      const contentRefs = dedupeRefs(b.events.flatMap(e => e.content_refs))
      const rawPayload: Record<string, unknown> = {
        call_id: b.callID,
        tool_call_id: b.nativeCallID,
        name: b.name,
        status: rawStatus,
        duration_ms: durationMs,
      }
      if (b.argumentsRaw !== undefined) rawPayload.arguments = b.argumentsRaw
      if (b.diagTool) rawPayload.diagnostic = b.diagTool
      if (b.events.length > 0) rawPayload.events = b.events

      return {
        id: `tool-${responseEvent?.event_id ?? diagStep?.seq ?? 's'}-${callID}-${idx}`,
        kind: 'tool',
        title: b.name,
        status,
        sequence: completedEv?.sequence ?? startedEv?.sequence,
        eventType: b.events.map(e => e.event_type).join(' · ') || 'tool.call',
        eventTypes,
        timestamp: startedEv?.occurred_at ?? completedEv?.occurred_at ?? responseEvent?.occurred_at,
        durationMs,
        badges,
        meta,
        sections,
        raw: rawPayload,
        contentRefs,
        children,
        defaultExpanded: children.length > 0,
      }
    })
  }

  function buildSubagentNode(sub: DiagnosticSubagentRun): TraceNode {
    const subID = sub.subagent_id || `sub-${sub.seq ?? 0}`
    const key = subagentKey(sub)
    consumedSubagents.add(key)
    const subSteps = (sub.parent_call_id ? subStepsByCall.get(key) : undefined)
      ?? subStepsByLegacyID.get(subID)
      ?? []
    const subMessages: TraceModelInputMessage[] = []
    if (sub.task || sub.instructions) {
      const parts = [sub.task, sub.instructions].filter(Boolean)
      subMessages.push({ role: 'user', label: '委派任务', content: parts.join('\n\n') })
    }
    const stepChildren = subSteps.map(st => st.type === 'context_summary'
      ? createSummaryNode(st, subMessages)
      : buildModelNode(undefined, undefined, st, subMessages))
    const mode = sub.mode || 'read_only'
    const roleLabel = sub.subagent_role || (sub.agent_alias ? `@${sub.agent_alias}` : shortID(subID))
    const status = normalizeStatus(sub.status)
    const durationMs = typeof sub.duration_ms === 'number' ? sub.duration_ms : null
    const badges: TraceBadge[] = []
    if (sub.agent_alias) {
      badges.push({ label: `@${sub.agent_alias}`, tone: 'accent' })
    }
    if (sub.resumed_from) {
      badges.push({ label: '续聊', tone: 'summary' })
    }
    badges.push({ label: mode === 'workspace' ? '工作区' : '只读', tone: mode === 'workspace' ? 'warning' : 'accent' })
    if (typeof sub.depth === 'number' && sub.depth > 1) {
      badges.push({ label: `深度 ${sub.depth}`, tone: 'neutral' })
    }
    if (typeof sub.steps_used === 'number' && sub.steps_used > 0) {
      badges.push({ label: `${sub.steps_used} 步`, tone: 'neutral' })
    }
    if (sub.side_effect && sub.side_effect !== 'none') {
      badges.push({ label: `副作用: ${sub.side_effect}`, tone: sub.side_effect === 'unknown' ? 'danger' : 'warning' })
    }
    if (sub.error) {
      badges.push({ label: sub.error, tone: 'danger' })
    }
    const meta: Array<{ label: string; value: string }> = [
      { label: 'Sub-Agent ID', value: subID },
      { label: '模式', value: mode },
    ]
    if (sub.parent_call_id) meta.push({ label: 'Parent Call ID', value: sub.parent_call_id })
    if (sub.agent_alias) meta.push({ label: 'Sub-Agent 别名', value: sub.agent_alias })
    if (sub.agent_id) meta.push({ label: 'Agent ID', value: sub.agent_id })
    if (sub.version_id) meta.push({ label: 'Version ID', value: sub.version_id })
    if (sub.resumed_from) meta.push({ label: '续聊自', value: sub.resumed_from })
    if (sub.subagent_role) meta.push({ label: '角色', value: sub.subagent_role })
    if (typeof sub.depth === 'number') meta.push({ label: '嵌套深度', value: String(sub.depth) })
    if (Array.isArray(sub.tools) && sub.tools.length > 0) meta.push({ label: '允许工具', value: sub.tools.join(', ') })
    if (durationMs !== null) meta.push({ label: '耗时', value: formatDurationMs(durationMs) })
    if (Array.isArray(sub.touched_files) && sub.touched_files.length > 0) {
      meta.push({ label: '修改文件', value: sub.touched_files.join(', ') })
    }
    const sections: TraceDetailSection[] = []
    if (sub.task) sections.push({ id: 'subagent-task', label: '委派任务 (Task)', value: sub.task, kind: 'text' })
    if (sub.instructions) sections.push({ id: 'subagent-instructions', label: '追加指令 (Instructions)', value: sub.instructions, kind: 'text' })
    if (Array.isArray(sub.touched_files) && sub.touched_files.length > 0) {
      sections.push({ id: 'subagent-files', label: '修改文件列表', value: sub.touched_files, kind: 'json' })
    }
    if (sub.error) sections.push({ id: 'subagent-error', label: '错误码', value: sub.error, kind: 'error' })
    sections.push({ id: 'subagent-raw', label: 'Sub-Agent 诊断记录', value: sub, kind: 'json' })

    const usage = extractUsage(sub.usage)
    return {
      id: `subagent-${subID}-${sub.parent_call_id || sub.seq || 0}`,
      kind: 'subagent',
      title: `Sub-Agent · ${roleLabel}`,
      subtitle: sub.task ? (sub.task.length > 100 ? `${sub.task.slice(0, 100)}…` : sub.task) : undefined,
      status,
      sequence: sub.seq !== undefined ? String(sub.seq) : undefined,
      eventType: 'subagent_run',
      eventTypes: ['subagent_run'],
      timestamp: sub.started_at,
      durationMs,
      badges,
      metrics: usage,
      meta,
      sections,
      raw: sub,
      contentRefs: [],
      children: stepChildren,
      defaultExpanded: false,
    }
  }

  function buildModelNode(
    startEvent: JournalEvent | undefined,
    endEvent: JournalEvent | undefined,
    diagStep: DiagnosticModelStep | undefined,
    targetMessages?: TraceModelInputMessage[],
  ): TraceNode {
    modelIndex += 1
    if (startEvent) consumedEvents.add(startEvent.event_id)
    if (endEvent) consumedEvents.add(endEvent.event_id)
    if (diagStep) consumedSteps.add(diagStep)

    const startData = startEvent ? asRecord(startEvent.data) : {}
    const endData = endEvent ? asRecord(endEvent.data) : {}
    const obs = asRecord(endData.observation)
    const model = diagStep?.model

    const stepNum = diagStep?.step ?? modelIndex
    const retryOf = diagStep?.retry_of || asString(startData.retry_of)
    const attemptID = diagStep?.attempt_id || asString(startData.id) || asString(endData.attempt_id)
    const modelID = model?.id || run?.definition.model.model_id || ''
    const finishReason = model?.finish_reason || asString(endData.finish_reason)
    const modelError = model?.error || asString(endData.error)
    const httpStatus = model?.http_status ?? asNumber(obs.http_status)
    const durationMs = model?.duration_ms ?? asNumber(obs.duration_ms)
    const firstTokenMs = model?.first_text_ms ?? asNumber(obs.first_token_ms)

    const status: TraceNodeStatus = endEvent?.event_type === 'model.attempt.failed' || model?.status === 'failed'
      ? 'failed'
      : endEvent?.event_type === 'model.response.completed' || model?.status === 'succeeded'
        ? 'succeeded'
        : model?.status
          ? normalizeStatus(model.status)
          : 'running'

    const usage = extractUsage(model?.usage ?? endData.usage)
    const metrics: TraceMetrics | undefined = usage || httpStatus !== null
      ? { ...usage, httpStatus }
      : undefined

    const badges: TraceBadge[] = []
    if (retryOf) badges.push({ label: '重试', tone: 'warning' })
    if (finishReason) badges.push({ label: finishReason, tone: finishReason === 'tool_calls' ? 'accent' : 'neutral' })
    if (httpStatus && httpStatus >= 400) badges.push({ label: `HTTP ${httpStatus}`, tone: 'danger' })
    if (modelError) badges.push({ label: modelError, tone: 'danger' })

    const meta: Array<{ label: string; value: string }> = []
    if (startEvent) meta.push({ label: '起始序号', value: startEvent.sequence })
    if (endEvent) meta.push({ label: '完成序号', value: endEvent.sequence })
    if (modelID) meta.push({ label: '模型', value: modelID })
    if (attemptID) meta.push({ label: 'Attempt ID', value: attemptID })
    if (retryOf) meta.push({ label: '重试自', value: retryOf })
    if (httpStatus) meta.push({ label: 'HTTP 状态', value: String(httpStatus) })
    if (durationMs !== null) meta.push({ label: '耗时', value: formatDurationMs(durationMs) })
    if (firstTokenMs !== null) meta.push({ label: '首字延迟', value: formatDurationMs(firstTokenMs) })

    const activeMessageTimeline = targetMessages ?? historyMessages
    const directContextMessages = extractContextInputMessages(diagStep?.context)
    const contextMeta = extractContextMetadata(diagStep?.context)
    const inputMessages = directContextMessages.length > 0 ? directContextMessages : [...activeMessageTimeline]
    const modelInput: TraceModelInput | null =
      inputMessages.length > 0 || contextMeta
        ? {
            source: directContextMessages.length > 0 ? 'projection' : 'reconstructed',
            messages: inputMessages,
            ...(contextMeta ? { context: contextMeta } : {}),
          }
        : null

    const reasoningText = model?.reasoning && model.reasoning.trim() ? model.reasoning : ''
    const rawModelText = model?.text && model.text.trim() ? model.text : ''
    const rawPreviewText = asString(endData.preview).trim() ? asString(endData.preview) : ''
    const outputText = rawModelText || rawPreviewText
    const toolCalls: unknown[] = model?.tool_calls && model.tool_calls.length > 0
      ? model.tool_calls
      : (Array.isArray(endData.calls) && endData.calls.length > 0 ? endData.calls : [])

    const modelOutput: TraceModelOutput = {
      ...(reasoningText ? { reasoning: reasoningText } : {}),
      ...(outputText ? { text: outputText } : {}),
      ...(finishReason ? { finishReason } : {}),
      ...(toolCalls.length > 0 ? { toolCallCount: toolCalls.length } : {}),
    }

    const sections: TraceDetailSection[] = []
    if (modelError) {
      sections.push({ id: 'error', label: '调用错误', value: modelError, kind: 'error' })
    }
    if (modelInput) {
      sections.push({ id: 'input', label: '模型输入 (Input)', value: modelInput, kind: 'model_input' })
    }
    sections.push({ id: 'output', label: '模型输出 (Output)', value: modelOutput, kind: 'model_output' })
    if (toolCalls.length > 0) {
      sections.push({
        id: model?.tool_calls && model.tool_calls.length > 0 ? 'tool_calls' : 'calls',
        label: `工具调用请求 (${toolCalls.length})`,
        value: toolCalls,
        kind: 'json',
      })
    }
    if (endEvent) {
      sections.push({ id: 'response_event', label: '响应事件数据', value: endData, kind: 'json' })
    }
    if (startEvent) {
      sections.push({ id: 'start_event', label: '启动事件数据', value: startData, kind: 'json' })
    }

    const eventTypes: string[] = []
    if (startEvent) eventTypes.push(startEvent.event_type)
    if (endEvent) eventTypes.push(endEvent.event_type)
    if (eventTypes.length === 0) eventTypes.push('model.step')

    const projectionEventID = diagStep?.projection_event_id || asString(startData.projection_event_id)
    const matchedProjection = projectionEventID ? projectionByEventID.get(projectionEventID) : undefined
    const contextProjectionId = asString(asRecord(diagStep?.context).id) || matchedProjection?.id || undefined

    const contentRefs = dedupeRefs([
      ...(startEvent?.content_refs ?? []),
      ...(endEvent?.content_refs ?? []),
    ])

    const children = buildToolNodesForModel(endEvent, diagStep)

    // Advance conversation timeline for subsequent model steps
    if (status === 'succeeded') {
      if (outputText || toolCalls.length > 0) {
        activeMessageTimeline.push({
          role: 'assistant',
          ...(outputText ? { content: outputText } : {}),
          ...(toolCalls.length > 0 ? { toolCalls } : {}),
        })
      }
      for (const tool of diagStep?.tools ?? []) {
        const resultText = stringifyPreviewValue(tool.result)
        activeMessageTimeline.push({
          role: 'tool',
          label: tool.name || tool.call_id || 'tool',
          ...(resultText ? { content: resultText } : {}),
        })
      }
    }

    const rawPayload: Record<string, unknown> = {}
    if (startEvent) rawPayload.started = startEvent
    if (endEvent) rawPayload.completed = endEvent
    if (diagStep) rawPayload.diagnostic = diagStep

    return {
      id: `model-${startEvent?.event_id ?? endEvent?.event_id ?? diagStep?.seq ?? modelIndex}`,
      kind: 'model',
      title: `大模型调用 #${stepNum}`,
      subtitle: modelID || undefined,
      status,
      sequence: startEvent?.sequence ?? endEvent?.sequence,
      eventType: eventTypes.join(' → '),
      eventTypes,
      timestamp: startEvent?.occurred_at ?? diagStep?.started_at ?? endEvent?.occurred_at,
      durationMs,
      firstTokenMs,
      badges,
      metrics,
      meta,
      sections,
      raw: rawPayload,
      contextProjectionId,
      contentRefs,
      children,
      defaultExpanded: true,
    }
  }

  // Walk journal events in sequence order and construct tree nodes
  for (const event of events) {
    if (consumedEvents.has(event.event_id)) continue
    const data = asRecord(event.data)

    if (event.event_type === 'model.attempt.started') {
      const attemptID = asString(data.id)
      const endEvent = completionByStartEvent.get(event.event_id) ?? (attemptID ? completionByAttemptID.get(attemptID) : undefined)
      const diagStep = (attemptID ? stepByAttempt.get(attemptID) : undefined)
        ?? stepByStartEvent.get(event.event_id)
        ?? (endEvent ? stepByResponseEvent.get(endEvent.event_id) : undefined)
      rootChildren.push(buildModelNode(event, endEvent, diagStep))
      continue
    }

    if (event.event_type === 'model.response.completed' || event.event_type === 'model.attempt.failed') {
      const attemptID = asString(data.attempt_id)
      const diagStep = (attemptID ? stepByAttempt.get(attemptID) : undefined) ?? stepByResponseEvent.get(event.event_id)
      rootChildren.push(buildModelNode(undefined, event, diagStep))
      continue
    }

    if (event.event_type === 'context.projected' || event.event_type === 'context.summary.created') {
      consumedEvents.add(event.event_id)
      rootChildren.push(event.event_type === 'context.summary.created'
        ? createSummaryNode(summariesByEvent.get(event.event_id), historyMessages, event)
        : createContextNode(event))
      continue
    }

    if (event.event_type === 'artifact.published') {
      consumedEvents.add(event.event_id)
      rootChildren.push(createArtifactNode(event))
      continue
    }

    if (event.event_type === 'plan.updated') {
      consumedEvents.add(event.event_id)
      rootChildren.push(createPlanNode(event))
      continue
    }

    if (event.event_type.startsWith('workspace.')) {
      consumedEvents.add(event.event_id)
      rootChildren.push(createWorkspaceNode(event))
      continue
    }

    if (event.event_type.startsWith('tool.')) {
      consumedEvents.add(event.event_id)
      rootChildren.push(createToolChildEventNode(event))
      continue
    }

    consumedEvents.add(event.event_id)
    rootChildren.push(createGenericEventNode(event))
  }

  // Include any diagnostic model_steps not yet represented in the current journal page
  for (const step of modelSteps) {
    if (step.type === 'context_summary') {
      if (!step.event_id || !consumedEvents.has(step.event_id)) rootChildren.push(createSummaryNode(step, historyMessages))
      continue
    }
    if (consumedSteps.has(step)) continue
    rootChildren.push(buildModelNode(undefined, undefined, step))
  }
  for (const list of subRunsByParentCall.values()) {
    for (const sub of list) {
      if (consumedSubagents.has(subagentKey(sub))) continue
      rootChildren.push(buildSubagentNode(sub))
    }
  }

  if (rootChildren.length === 0 && !run) return []

  // Build Run root node wrapping the execution tree
  let totalDurationMs: number | null = null
  if (finishedDiag && typeof finishedDiag.duration_ms === 'number') {
    totalDurationMs = finishedDiag.duration_ms
  } else if (run?.started_at && run.finished_at) {
    const diff = Date.parse(run.finished_at) - Date.parse(run.started_at)
    if (Number.isFinite(diff) && diff >= 0) totalDurationMs = diff
  }

  const acceptedMsg = acceptedDiag ? asRecord(acceptedDiag.message) : {}
  const promptText = asString(acceptedMsg.text).trim().replace(/\s+/g, ' ')
  const promptPreview = promptText ? (promptText.length > 300 ? `${promptText.slice(0, 300)}…` : promptText) : ''

  const summaryCreatedCount = rootChildren.filter(node => node.kind === 'summary').length
  const hasHistoryCompressed = events.some(
    e => e.event_type === 'context.projected' && asString(asRecord(e.data).prefix_change_reason) === 'history_compressed',
  )
  const hasContextCompression = summaryCreatedCount > 0 || hasHistoryCompressed

  const rootBadges: TraceBadge[] = []
  if (input.focused) {
    rootBadges.push({ label: '当前定位', tone: 'accent' })
  }
  if (hasContextCompression) {
    rootBadges.push({
      label: summaryCreatedCount > 1 ? `上下文压缩 ×${summaryCreatedCount}` : '上下文压缩',
      tone: 'summary',
    })
  } else if (events.length > 0) {
    rootBadges.push({ label: '未压缩', tone: 'neutral' })
  }
  if (run?.definition.model.model_id) {
    rootBadges.push({ label: run.definition.model.model_id, tone: 'neutral' })
  }
  if (run?.created_at) {
    rootBadges.push({ label: new Date(run.created_at).toLocaleTimeString(), tone: 'neutral' })
  }
  if (run?.error) {
    rootBadges.push({ label: run.error, tone: 'danger' })
  }

  const baseMetrics = run ? extractUsage(run.usage) : undefined
  const maxInputTokens = findMaxInputTokens(rootChildren)
  const rootMetrics: TraceMetrics | undefined =
    baseMetrics || maxInputTokens !== null
      ? { ...baseMetrics, ...(maxInputTokens !== null ? { maxInputTokens } : {}) }
      : undefined

  const rootMeta: Array<{ label: string; value: string }> = []
  if (runID) rootMeta.push({ label: 'Run ID', value: runID })
  if (run?.status) rootMeta.push({ label: '状态', value: run.status })
  if (hasContextCompression) {
    rootMeta.push({ label: '上下文压缩', value: summaryCreatedCount > 0 ? `已压缩（${summaryCreatedCount} 次）` : '已压缩' })
  } else if (events.length > 0) {
    rootMeta.push({ label: '上下文压缩', value: '未压缩' })
  }
  if (totalDurationMs !== null) rootMeta.push({ label: '总耗时', value: formatDurationMs(totalDurationMs) })
  if (maxInputTokens !== null) rootMeta.push({ label: '最大输入 Token', value: String(maxInputTokens) })
  if (run?.started_at) rootMeta.push({ label: '开始时间', value: new Date(run.started_at).toLocaleString() })
  if (run?.finished_at) rootMeta.push({ label: '结束时间', value: new Date(run.finished_at).toLocaleString() })

  const rootSections: TraceDetailSection[] = []
  if (promptText) {
    rootSections.push({
      id: 'run-input',
      label: '本轮输入',
      value: asString(acceptedMsg.text),
      kind: 'text',
    })
  }
  if (run) {
    rootSections.push({
      id: 'run-summary',
      label: '运行概览',
      value: {
        id: run.id,
        status: run.status,
        error: run.error || undefined,
        snapshot_error: run.snapshot_error || undefined,
        workspace_snapshot_committed: run.workspace_snapshot_committed,
        usage: run.usage,
        model: run.definition.model.model_id,
      },
      kind: 'json',
    })
  }
  if (finishedDiag) {
    rootSections.push({
      id: 'run-finished-diag',
      label: '终态诊断记录',
      value: finishedDiag,
      kind: 'json',
    })
  }

  const runTitle = input.runIndex != null
    ? `第 ${input.runIndex} 轮 · ${runID ? shortID(runID) : 'Run'}`
    : runID ? `运行 · ${shortID(runID)}` : '运行 Trace'

  const rootNode: TraceNode = {
    id: `run-root-${runID || 'current'}`,
    kind: 'run',
    runID: runID || undefined,
    title: runTitle,
    subtitle: promptPreview || `${rootChildren.length} 个阶段`,
    status: normalizeStatus(run?.status ?? asString(finishedDiag?.status)),
    eventType: 'run.trace',
    eventTypes: ['run.trace'],
    timestamp: run?.created_at ?? events[0]?.occurred_at,
    durationMs: totalDurationMs,
    badges: rootBadges,
    metrics: rootMetrics,
    meta: rootMeta,
    sections: rootSections,
    raw: { run: run ?? null, diagnostics_count: diagnostics.length, events_count: events.length },
    contentRefs: [],
    children: tagRunID(rootChildren, runID),
    defaultExpanded: input.defaultExpanded ?? true,
    focused: input.focused,
  }

  input.onCollectedMessages?.(historyMessages)
  return [rootNode]
}

function skillMountNames(skills: Record<string, unknown>[]): string[] {
  const used = new Map<string, number>()
  return skills.map(skill => {
    const base = asString(skill.name) || asString(skill.id) || asString(skill.version_id) || 'skill'
    const count = (used.get(base) ?? 0) + 1
    used.set(base, count)
    return count === 1 ? base : `${base}-${count}`
  })
}

function formatAvailableSkillsBlock(skills: Record<string, unknown>[]): string {
  if (skills.length === 0) return ''
  const names = skillMountNames(skills)
  const lines = [
    '<available_skills>',
    "Use read_file to read a skill's SKILL.md or resources on demand, and run_command to execute skill scripts. Bound skill directories are read-only.",
  ]
  for (let i = 0; i < skills.length; i++) {
    const skill = skills[i]
    const mount = names[i]
    const version = asString(skill.version)
    lines.push(`- name=${JSON.stringify(mount)} version=${JSON.stringify(version)} entry="$MASS_SKILLS_DIR/${mount}/SKILL.md"`)
    const desc = asString(skill.description)
    if (desc) lines.push(`  description: ${desc}`)
    const resources = Array.isArray(skill.resources) ? skill.resources.map(asRecord) : []
    if (resources.length > 0) {
      lines.push('  resources:')
      for (const res of resources) {
        const size = asNumber(res.size) ?? 0
        lines.push(`  - $MASS_SKILLS_DIR/${mount}/${asString(res.path)} (${size} bytes)`)
      }
    }
  }
  lines.push('</available_skills>')
  return lines.join('\n')
}

export function buildSessionConfigNode(config: SessionConfigInput): TraceNode | null {
  const def = config.definition
  const created = config.sessionCreated
  const createdDef = created ? asRecord(created.definition) : {}

  const platform = def?.platform ?? asString(createdDef.platform)
  const platformVersion = def?.platform_version ?? asString(createdDef.platform_version)
  const instructions = def?.instructions ?? asString(createdDef.instructions)

  const rawSkills: Record<string, unknown>[] = def?.skills
    ? def.skills.map(s => asRecord(s))
    : Array.isArray(createdDef.skills)
      ? createdDef.skills.map(s => asRecord(s))
      : []

  const rawTools: Record<string, unknown>[] = def?.tools
    ? def.tools.map(t => asRecord(t))
    : Array.isArray(createdDef.tools)
      ? createdDef.tools.map(t => (typeof t === 'string' ? { name: t } : asRecord(t)))
      : []

  if (!platform && !instructions && rawSkills.length === 0 && rawTools.length === 0 && !def && !created) {
    return null
  }

  const mountNames = skillMountNames(rawSkills)
  const skillsBlock = formatAvailableSkillsBlock(rawSkills)
  const assembledParts = [platform, instructions, skillsBlock].filter(Boolean)
  const assembledPrompt = assembledParts.join('\n\n')

  // Child 1: System Prompt
  const promptBadges: TraceBadge[] = []
  if (platform) promptBadges.push({ label: platformVersion ? `Platform v${platformVersion}` : 'Platform', tone: 'neutral' })
  if (instructions) promptBadges.push({ label: 'Agent Instructions', tone: 'accent' })
  if (skillsBlock) promptBadges.push({ label: `+ ${rawSkills.length} Skills 注入`, tone: 'success' })

  const promptSections: TraceDetailSection[] = []
  if (assembledPrompt) {
    promptSections.push({
      id: 'assembled-system-prompt',
      label: '完整 System Prompt（实际发送）',
      value: assembledPrompt,
      kind: 'text',
    })
  }
  if (platform) {
    promptSections.push({
      id: 'platform-prompt',
      label: platformVersion ? `Platform Prompt (v${platformVersion})` : 'Platform Prompt',
      value: platform,
      kind: 'text',
    })
  }
  if (instructions) {
    promptSections.push({
      id: 'agent-instructions',
      label: 'Agent Instructions (AGENTS.md)',
      value: instructions,
      kind: 'text',
    })
  }
  if (skillsBlock) {
    promptSections.push({
      id: 'available-skills-block',
      label: 'Available Skills 注入块',
      value: skillsBlock,
      kind: 'text',
    })
  }

  const promptNode: TraceNode = {
    id: 'session-config-system-prompt',
    kind: 'prompt',
    title: 'System Prompt',
    subtitle: assembledPrompt ? `${assembledPrompt.length} 字符` : '空',
    status: 'info',
    eventType: 'session.system_prompt',
    eventTypes: ['session.system_prompt'],
    badges: promptBadges,
    meta: [
      { label: '总长度', value: `${assembledPrompt.length} 字符` },
      ...(platformVersion ? [{ label: 'Platform 版本', value: platformVersion }] : []),
    ],
    sections: promptSections,
    raw: {
      platform_version: platformVersion || undefined,
      platform,
      instructions,
      available_skills_block: skillsBlock || undefined,
      assembled_system_prompt: assembledPrompt,
    },
    contentRefs: [],
    children: [],
  }

  // Child 2: Catalog Skills
  const skillChildren: TraceNode[] = rawSkills.map((skill, idx) => {
    const mount = mountNames[idx]
    const skillName = asString(skill.name) || mount
    const version = asString(skill.version)
    const description = asString(skill.description)
    const markdown = asString(skill.markdown)
    const resources = Array.isArray(skill.resources) ? skill.resources.map(asRecord) : []

    const badges: TraceBadge[] = []
    if (version) badges.push({ label: version, tone: 'accent' })
    if (resources.length > 0) badges.push({ label: `${resources.length} 个资源`, tone: 'neutral' })

    const sections: TraceDetailSection[] = []
    if (description) {
      sections.push({ id: 'description', label: '描述', value: description, kind: 'text' })
    }
    if (markdown) {
      sections.push({ id: 'markdown', label: 'SKILL.md', value: markdown, kind: 'text' })
    }
    if (resources.length > 0) {
      sections.push({ id: 'resources', label: `附带资源 (${resources.length})`, value: resources, kind: 'json' })
    }
    sections.push({
      id: 'meta',
      label: 'Skill 元数据',
      value: {
        id: asString(skill.id) || undefined,
        name: skillName,
        mount_path: `$MASS_SKILLS_DIR/${mount}/SKILL.md`,
        version: version || undefined,
        version_id: asString(skill.version_id) || undefined,
        sha256: asString(skill.sha256) || undefined,
      },
      kind: 'json',
    })

    return {
      id: `session-config-skill-${asString(skill.id) || asString(skill.version_id) || idx}`,
      kind: 'skill',
      title: skillName,
      subtitle: description ? (description.length > 48 ? `${description.slice(0, 48)}…` : description) : `$MASS_SKILLS_DIR/${mount}`,
      status: 'info',
      eventType: 'session.skill',
      eventTypes: ['session.skill'],
      badges,
      meta: [
        { label: '挂载路径', value: `$MASS_SKILLS_DIR/${mount}/SKILL.md` },
        ...(asString(skill.id) ? [{ label: 'Skill ID', value: asString(skill.id) }] : []),
        ...(version ? [{ label: '版本', value: version }] : []),
      ],
      sections,
      raw: skill,
      contentRefs: [],
      children: [],
    }
  })

  const skillsNode: TraceNode = {
    id: 'session-config-skills',
    kind: 'skill',
    title: 'Catalog Skills',
    subtitle: rawSkills.length > 0 ? `${rawSkills.length} 个已绑定` : '未绑定 Skill',
    status: 'info',
    eventType: 'session.skills',
    eventTypes: ['session.skills'],
    badges: rawSkills.length > 0 ? [{ label: `${rawSkills.length} Skills`, tone: 'accent' }] : [],
    meta: [{ label: '绑定数量', value: String(rawSkills.length) }],
    sections: rawSkills.length > 0
      ? [{ id: 'skills-list', label: '已绑定 Skills 摘要', value: rawSkills.map((s, i) => ({ name: asString(s.name) || mountNames[i], version: asString(s.version), id: asString(s.id), resources: Array.isArray(s.resources) ? s.resources.length : 0 })), kind: 'json' }]
      : [{ id: 'skills-empty', label: 'Catalog Skills', value: '当前会话未绑定任何 Catalog Skill。', kind: 'text' }],
    raw: rawSkills,
    contentRefs: [],
    children: skillChildren,
    defaultExpanded: false,
  }

  // Child 3: Tools
  const toolChildren: TraceNode[] = rawTools.map((tool, idx) => {
    const name = asString(tool.name) || `tool-${idx + 1}`
    const version = asString(tool.version)
    const description = asString(tool.description)
    const schema = tool.schema
    const resultSchema = tool.result_schema

    const badges: TraceBadge[] = []
    if (version) badges.push({ label: `v${version}`, tone: 'neutral' })

    const sections: TraceDetailSection[] = []
    if (description) {
      sections.push({ id: 'description', label: '工具说明', value: description, kind: 'text' })
    }
    if (schema !== undefined && schema !== null) {
      sections.push({ id: 'schema', label: '参数 Schema', value: schema, kind: 'json' })
    }
    if (resultSchema !== undefined && resultSchema !== null) {
      sections.push({ id: 'result_schema', label: '返回值 Schema', value: resultSchema, kind: 'json' })
    }

    return {
      id: `session-config-tool-${name}-${idx}`,
      kind: 'tool',
      title: name,
      subtitle: description ? (description.length > 48 ? `${description.slice(0, 48)}…` : description) : undefined,
      status: 'info',
      eventType: 'session.tool',
      eventTypes: ['session.tool'],
      badges,
      meta: [
        { label: '工具名称', value: name },
        ...(version ? [{ label: '版本', value: version }] : []),
      ],
      sections,
      raw: tool,
      contentRefs: [],
      children: [],
    }
  })

  const toolsSections: TraceDetailSection[] = [
    {
      id: 'tools-list',
      label: `启用工具列表 (${rawTools.length})`,
      value: rawTools.map(t => ({ name: asString(t.name), version: asString(t.version) || undefined, description: asString(t.description) || undefined })),
      kind: 'json',
    },
  ]
  if (def?.tool_policy) {
    toolsSections.push({
      id: 'tool-policy',
      label: '工具策略 (Tool Policy)',
      value: def.tool_policy,
      kind: 'json',
    })
  }

  const toolsNode: TraceNode = {
    id: 'session-config-tools',
    kind: 'tool',
    title: 'Tools',
    subtitle: rawTools.length > 0 ? `${rawTools.length} 个可用工具` : '未启用工具',
    status: 'info',
    eventType: 'session.tools',
    eventTypes: ['session.tools'],
    badges: rawTools.length > 0 ? [{ label: `${rawTools.length} Tools`, tone: 'warning' }] : [],
    meta: [{ label: '工具数量', value: String(rawTools.length) }],
    sections: toolsSections,
    raw: { tools: rawTools, tool_policy: def?.tool_policy },
    contentRefs: [],
    children: toolChildren,
    defaultExpanded: false,
  }

  // Root Session Config node
  const agentName = config.session?.agent_name || asString(created?.agent_name)
  const versionLabel = config.session?.draft_revision
    ? `草稿 r${config.session.draft_revision}`
    : config.session?.version_label || asString(created?.version_label) || (def?.version_id ? shortID(def.version_id) : '')
  const modelID = def?.model.model_id || asString(createdDef.model_config_id)

  const configBadges: TraceBadge[] = []
  if (versionLabel) configBadges.push({ label: versionLabel, tone: 'accent' })
  if (modelID) configBadges.push({ label: modelID, tone: 'neutral' })
  configBadges.push({ label: `${rawSkills.length} Skills`, tone: 'neutral' })
  configBadges.push({ label: `${rawTools.length} Tools`, tone: 'warning' })

  const configMeta: Array<{ label: string; value: string }> = []
  if (agentName) configMeta.push({ label: 'Agent', value: agentName })
  if (versionLabel) configMeta.push({ label: '版本', value: versionLabel })
  if (modelID) configMeta.push({ label: '模型', value: modelID })
  if (def?.max_input_tokens) configMeta.push({ label: '输入上限', value: `${def.max_input_tokens} tok` })
  if (def?.max_steps) configMeta.push({ label: '最大步数', value: String(def.max_steps) })

  const configSections: TraceDetailSection[] = []
  if (def) {
    configSections.push({
      id: 'runtime-definition',
      label: '运行配置摘要',
      value: {
        agent_id: def.agent_id,
        version_id: def.version_id,
        model: def.model,
        compression: def.compression,
        max_input_tokens: def.max_input_tokens,
        output_tokens: def.output_tokens,
        max_steps: def.max_steps,
        timeout_seconds: def.timeout_seconds,
        tool_policy: def.tool_policy,
      },
      kind: 'json',
    })
  } else if (created) {
    configSections.push({
      id: 'session-created-record',
      label: '会话创建记录',
      value: created,
      kind: 'json',
    })
  }

  return {
    id: 'session-config-root',
    kind: 'config',
    title: '会话配置',
    subtitle: agentName || undefined,
    status: 'info',
    eventType: 'session.config',
    eventTypes: ['session.config', 'session_created'],
    timestamp: config.session?.created_at ?? asString(created?.created_at),
    badges: configBadges,
    meta: configMeta,
    sections: configSections,
    raw: { session_created: created ?? null, definition: def ?? null },
    contentRefs: [],
    children: [promptNode, skillsNode, toolsNode],
    defaultExpanded: false,
  }
}

export function buildSessionTraceTree(
  runs: SessionRunTraceInput[],
  focusedRunID?: string,
  config?: SessionConfigInput,
): TraceNode[] {
  const ordered = [...runs].sort(
    (a, b) => a.run.created_at.localeCompare(b.run.created_at) || a.run.id.localeCompare(b.run.id),
  )
  const total = ordered.length
  const out: TraceNode[] = []

  const definition = config?.definition ?? ordered[0]?.run.definition
  const configNode = buildSessionConfigNode({
    session: config?.session,
    sessionCreated: config?.sessionCreated,
    definition,
  })
  let sessionMessages: TraceModelInputMessage[] = []
  if (configNode) {
    out.push(configNode)
    const promptChild = configNode.children.find(child => child.id === 'session-config-system-prompt')
    const assembledPrompt = asString(asRecord(promptChild?.raw).assembled_system_prompt)
    if (assembledPrompt) {
      sessionMessages.push({ role: 'system', label: 'System Prompt', content: assembledPrompt })
    }
  }

  for (let i = 0; i < total; i++) {
    const item = ordered[i]
    const isFocused = !!focusedRunID && item.run.id === focusedRunID
    const isLatest = i === total - 1
    const defaultExpanded = focusedRunID
      ? (isFocused || total <= 3)
      : (total <= 3 || isLatest)
    const nodes = buildTraceTree({
      events: item.events,
      diagnostics: item.diagnostics,
      run: item.run,
      runID: item.run.id,
      runIndex: total > 1 ? i + 1 : undefined,
      defaultExpanded,
      focused: isFocused,
      priorMessages: sessionMessages,
      onCollectedMessages: next => {
        sessionMessages = next
      },
    })
    out.push(...nodes)
  }
  return out
}

function nodeMatchesCategory(node: TraceNode, category: string): boolean {
  if (category === 'all') return true
  if (node.eventType === 'run.trace') return false
  if (node.eventTypes.some(t => t.startsWith(category))) return true
  switch (category) {
    case 'model.':
      return node.kind === 'model'
    case 'tool.':
      return node.kind === 'tool'
    case 'context.':
      return node.kind === 'context' || node.kind === 'summary'
    case 'run.':
      return node.kind === 'run'
    case 'artifact.':
      return node.kind === 'artifact'
    case 'plan.':
      return node.kind === 'plan'
    default:
      return false
  }
}

export function filterTraceTree(nodes: TraceNode[], category: string): TraceNode[] {
  if (category === 'all') return nodes
  const out: TraceNode[] = []
  for (const node of nodes) {
    const filteredChildren = filterTraceTree(node.children, category)
    if (nodeMatchesCategory(node, category) || filteredChildren.length > 0) {
      out.push({
        ...node,
        children: filteredChildren,
        defaultExpanded: true,
      })
    }
  }
  return out
}

export function summarizeTraceTree(nodes: TraceNode[]): TraceSummary {
  let runCount = 0
  let totalNodes = 0
  let modelCalls = 0
  let toolCalls = 0
  let failedNodes = 0
  let durationSum = 0
  let hasDuration = false

  const walk = (list: TraceNode[]) => {
    for (const node of list) {
      if (node.eventType === 'session.config') {
        continue
      }
      if (node.eventType === 'run.trace') {
        runCount += 1
        if (node.durationMs != null) {
          durationSum += node.durationMs
          hasDuration = true
        }
      } else {
        totalNodes += 1
        if (node.kind === 'model') modelCalls += 1
        if (node.kind === 'tool' && (node.eventType === 'tool.call' || node.eventTypes.some(t => t.startsWith('tool.execution')))) {
          toolCalls += 1
        }
        if (node.status === 'failed') failedNodes += 1
      }
      walk(node.children)
    }
  }
  walk(nodes)
  return {
    runCount,
    totalNodes,
    modelCalls,
    toolCalls,
    failedNodes,
    totalDurationMs: hasDuration ? durationSum : null,
  }
}
