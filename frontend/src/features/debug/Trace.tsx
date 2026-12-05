import { useEffect, useMemo, useRef, useState } from 'react'
import { useMutation, useQueries, useQuery } from '@tanstack/react-query'
import { Icon } from '../../components/Icon'
import { request, payloadText, type Schema } from '../../lib/api'
import { StructuredDataView, type DataViewMode } from './JsonViewer'
import {
  buildSessionTraceTree,
  formatDurationMs,
  summarizeTraceTree,
  type DiagnosticRecord,
  type JournalEvent,
  type TraceNode,
  type TraceNodeKind,
  type TraceNodeStatus,
} from './traceTree'
import './trace.css'

const MAX_TRACE_PAGES_PER_RUN = 20

const statusLabels: Record<TraceNodeStatus, string> = {
  succeeded: '已完成',
  failed: '失败',
  running: '运行中',
  cancelled: '已取消',
  pending: '待执行',
  info: '记录',
}

function nodeIcon(kind: TraceNodeKind): Parameters<typeof Icon>[0]['name'] {
  switch (kind) {
    case 'config': return 'settings'
    case 'prompt': return 'bot'
    case 'skill': return 'layers'
    case 'run': return 'activity'
    case 'model': return 'sparkle'
    case 'tool': return 'wrench'
    case 'subagent': return 'bot'
    case 'context':
    case 'summary': return 'layers'
    case 'plan': return 'list'
    case 'artifact': return 'file'
    case 'workspace': return 'database'
    default: return 'terminal'
  }
}

async function fetchRunTrace(space: string, runID: string, signal?: AbortSignal): Promise<{
  events: JournalEvent[]
  throughSequence: string
}> {
  let after = '0'
  let through: string | null = null
  let throughSequence = '0'
  const merged = new Map<string, JournalEvent>()

  for (let page = 0; page < MAX_TRACE_PAGES_PER_RUN; page++) {
    const query: string = `after_sequence=${after}&limit=100${through === null ? '' : `&through_sequence=${through}`}`
    const res: Schema['JournalPage'] = await request<Schema['JournalPage']>(`/spaces/${space}/runs/${runID}/trace?${query}`, 'GET', undefined, signal)
    throughSequence = res.through_sequence
    for (const ev of res.events) merged.set(ev.event_id, ev)
    if (!res.has_more || res.next_after === after) break
    through = res.through_sequence
    after = res.next_after
  }

  return {
    events: Array.from(merged.values()).sort((a, b) => Number(a.sequence) - Number(b.sequence)),
    throughSequence,
  }
}

export default function Trace({
  space,
  sessionID,
  session,
  runs,
  focusedRunID,
}: {
  space: string
  sessionID: string
  session?: Schema['RuntimeSession']
  runs: Schema['RuntimeRun'][]
  focusedRunID?: string
}) {
  const [treeExpandSignal, setTreeExpandSignal] = useState<{ version: number; expanded: boolean } | null>(null)
  const [objectID, setObjectID] = useState('')
  const [inspection, setInspection] = useState<Schema['ContextInspection'] | null>(null)
  const treeRef = useRef<HTMLUListElement>(null)

  const orderedRuns = useMemo(
    () => [...runs].sort((a, b) => a.created_at.localeCompare(b.created_at) || a.id.localeCompare(b.id)),
    [runs],
  )

  const traceQueries = useQueries({
    queries: orderedRuns.map(run => ({
      queryKey: ['private', space, run.id, 'trace-all'],
      queryFn: ({ signal }: { signal: AbortSignal }) => fetchRunTrace(space, run.id, signal),
    })),
  })

  const diagnostics = useQuery({
    queryKey: ['private', space, sessionID, 'diagnostics'],
    queryFn: ({ signal }) => request<Schema['RunDiagnostics']>(`/diagnostics?session_id=${sessionID}`, 'GET', undefined, signal),
    enabled: !!sessionID,
  })

  const inspect = useMutation({
    mutationFn: ({ runID, id }: { runID: string; id: string }) =>
      request<Schema['ContextInspection']>(`/spaces/${space}/runs/${runID}/contexts/${id}`),
    onSuccess: setInspection,
  })

  const payload = useQuery({
    queryKey: ['private', space, sessionID, 'payload', objectID],
    queryFn: ({ signal }) => payloadText(`/spaces/${space}/payloads/${objectID}`, signal),
    enabled: !!objectID,
  })

  const { diagnosticsByRun, sessionCreated } = useMemo(() => {
    const map = new Map<string, DiagnosticRecord[]>()
    let created: DiagnosticRecord | undefined
    for (const item of diagnostics.data?.items ?? []) {
      if (item.type === 'session_created') {
        created = item
        continue
      }
      const id = item.run_id
      if (!id) continue
      const list = map.get(id) ?? []
      list.push(item)
      map.set(id, list)
    }
    return { diagnosticsByRun: map, sessionCreated: created }
  }, [diagnostics.data?.items])

  const traceDataList = traceQueries.map(q => q.data)
  const fullTree = buildSessionTraceTree(
    orderedRuns.map((run, idx) => ({
      run,
      events: traceDataList[idx]?.events ?? [],
      diagnostics: diagnosticsByRun.get(run.id) ?? [],
    })),
    focusedRunID,
    { session, sessionCreated },
  )

  const summary = summarizeTraceTree(fullTree)

  useEffect(() => {
    if (!focusedRunID) return
    const target = treeRef.current?.querySelector(`[data-run-id="${CSS.escape(focusedRunID)}"]`)
    target?.scrollIntoView({ block: 'nearest' })
  }, [focusedRunID, fullTree.length])

  const isLoading = orderedRuns.length > 0 && traceQueries.every(q => q.isPending)
  const isFetchingAny = traceQueries.some(q => q.isFetching) || diagnostics.isFetching

  const refresh = () => {
    for (const q of traceQueries) void q.refetch()
    void diagnostics.refetch()
  }

  const toggleAllBranches = (expanded: boolean) => {
    setTreeExpandSignal(prev => ({ version: (prev?.version ?? 0) + 1, expanded }))
  }

  const errors = [
    ...traceQueries.map(q => q.error),
    payload.error,
    inspect.error,
    diagnostics.error,
  ].filter((e): e is Error => Boolean(e))

  return (
    <section className="trace trace-panel" aria-label="Trace 与上下文">
      <div className="trace-header">
        <div className="trace-heading-group">
          <Icon name="branch" size={18} />
          <h3>Trace 与上下文</h3>
        </div>
        <div className="trace-header-actions">
          <button type="button" className="secondary" onClick={() => toggleAllBranches(true)}>展开</button>
          <button type="button" className="secondary" onClick={() => toggleAllBranches(false)}>收起</button>
          <button type="button" className="secondary" disabled={isFetchingAny} onClick={refresh}>
            <Icon name="refresh" size={14} className={isFetchingAny ? 'icon-spin' : undefined} />刷新
          </button>
        </div>
      </div>

      <div className="trace-summary-strip">
        <span className="trace-stat-chip">
          <Icon name="activity" size={14} />运行轮次 <strong>{summary.runCount}</strong>
        </span>
        <span className="trace-stat-chip is-model">
          <Icon name="sparkle" size={14} />大模型调用 <strong>{summary.modelCalls}</strong>
        </span>
        <span className="trace-stat-chip is-tool">
          <Icon name="wrench" size={14} />工具调用 <strong>{summary.toolCalls}</strong>
        </span>
        {summary.totalDurationMs !== null && (
          <span className="trace-stat-chip">
            <Icon name="clock" size={14} />总耗时 <strong>{formatDurationMs(summary.totalDurationMs)}</strong>
          </span>
        )}
        {summary.failedNodes > 0 && (
          <span className="trace-stat-chip is-danger">
            <Icon name="alert" size={14} />异常节点 <strong>{summary.failedNodes}</strong>
          </span>
        )}
      </div>

      {isLoading && <p className="muted" role="status">读取日志…</p>}
      {!isLoading && fullTree.length === 0 && (
        <p className="muted">当前会话暂无 Trace 记录。</p>
      )}

      {fullTree.length > 0 && (
        <ul className="trace-tree-root" ref={treeRef} role="tree" aria-label="Trace 执行树">
          {fullTree.map(node => (
            <TraceTreeBranch
              key={node.id}
              node={node}
              space={space}
              runDurationMs={node.durationMs ?? summary.totalDurationMs}
              expandSignal={treeExpandSignal}
              onInspectContext={(runID, id) => inspect.mutate({ runID, id })}
              onLoadPayload={setObjectID}
            />
          ))}
        </ul>
      )}

      {inspection && (
        <ContextInspectionView
          value={inspection}
          load={id => setObjectID(id)}
          onClose={() => setInspection(null)}
        />
      )}

      {objectID && (
        <section className="trace-subpanel" aria-label="原始载荷">
          <div className="trace-subpanel-head">
            <h3>载荷详情</h3>
            <div className="trace-inspector-actions">
              <a className="trace-action-link" href={`/api/v1/spaces/${space}/payloads/${objectID}`} download>
                <Icon name="download" size={14} />下载完整载荷
              </a>
              <button type="button" className="secondary" onClick={() => setObjectID('')}>关闭载荷</button>
            </div>
          </div>
          {payload.isPending && <p className="muted" role="status">读取载荷…</p>}
          {payload.data !== undefined && (
            <StructuredDataView
              key={objectID}
              value={payload.data}
              title={`载荷 ${objectID.slice(0, 8)}`}
              defaultMode="rendered"
              className="payload-view-card"
            />
          )}
        </section>
      )}

      {errors.map((err, i) => <p role="alert" key={i}>{err.message}</p>)}
    </section>
  )
}

function TraceTreeBranch({
  node,
  space,
  runDurationMs,
  expandSignal,
  onInspectContext,
  onLoadPayload,
}: {
  node: TraceNode
  space: string
  runDurationMs: number | null
  expandSignal: { version: number; expanded: boolean } | null
  onInspectContext: (runID: string, id: string) => void
  onLoadPayload: (objectID: string) => void
}) {
  const hasChildren = node.children.length > 0
  const [branchExpanded, setBranchExpanded] = useState(node.defaultExpanded ?? true)
  const [lastSignalVersion, setLastSignalVersion] = useState(0)
  const [inspected, setInspected] = useState(false)
  const [viewMode, setViewMode] = useState<DataViewMode>('rendered')

  if (expandSignal && expandSignal.version !== lastSignalVersion) {
    setLastSignalVersion(expandSignal.version)
    setBranchExpanded(expandSignal.expanded)
  }

  const durationRatio = runDurationMs && runDurationMs > 0 && node.durationMs != null
    ? Math.max(4, Math.min(100, Math.round((node.durationMs / runDurationMs) * 100)))
    : null

  return (
    <li
      className="trace-branch"
      role="treeitem"
      aria-expanded={hasChildren ? branchExpanded : undefined}
      data-run-id={node.eventType === 'run.trace' ? node.runID : undefined}
    >
      <div className={`trace-node-card kind-${node.kind} status-${node.status}${inspected ? ' is-inspected' : ''}${node.focused ? ' is-focused' : ''}`}>
        <div className="trace-node-row">
          {hasChildren && (
            <button
              type="button"
              className="trace-branch-toggle"
              aria-label={branchExpanded ? `收起 ${node.title} 的子节点` : `展开 ${node.title} 的子节点`}
              aria-expanded={branchExpanded}
              onClick={() => setBranchExpanded(v => !v)}
            >
              <Icon name="chevron" size={14} />
            </button>
          )}
          <button
            type="button"
            className="trace-node-trigger"
            aria-expanded={inspected}
            onClick={() => setInspected(v => !v)}
          >
            <span className={`trace-node-icon kind-${node.kind}`} aria-hidden="true">
              <Icon name={nodeIcon(node.kind)} size={16} />
            </span>

            <div className="trace-node-body">
              <div className="trace-node-head">
                <div className="trace-node-head-left">
                  <span className="trace-node-title">{node.title}</span>
                  {node.subtitle && node.eventType !== 'run.trace' && (
                    <span className="trace-node-subtitle" title={node.subtitle}>{node.subtitle}</span>
                  )}
                </div>

                <div className="trace-node-right">
                  <div className="trace-telemetry-row">
                    {node.metrics?.inputTokens != null && (
                      <span className="trace-metric-pill" title={node.eventType === 'run.trace' ? '累计输入 Token' : '输入 Token'}>
                        ↑ {node.metrics.inputTokens}
                      </span>
                    )}
                    {node.metrics?.maxInputTokens != null && (
                      <span className="trace-metric-pill is-peak" title="本轮单次最大输入 Token">
                        max ↑ {node.metrics.maxInputTokens}
                      </span>
                    )}
                    {node.metrics?.outputTokens != null && (
                      <span className="trace-metric-pill" title="输出 Token">↓ {node.metrics.outputTokens}</span>
                    )}
                    {node.metrics?.cachedTokens != null && node.metrics.cachedTokens > 0 && (
                      <span className="trace-metric-pill is-cache" title="缓存读取 Token">⚡ {node.metrics.cachedTokens}</span>
                    )}
                    {node.durationMs != null && (
                      <span className="trace-metric-pill" title="耗时">{formatDurationMs(node.durationMs)}</span>
                    )}
                    <Icon
                      name="chevron"
                      size={14}
                      className={inspected ? 'trace-inspect-chevron is-open' : 'trace-inspect-chevron'}
                    />
                  </div>
                </div>
              </div>

              {node.subtitle && node.eventType === 'run.trace' && (
                <div className="trace-node-prompt" title={node.subtitle}>{node.subtitle}</div>
              )}

              {(node.status !== 'info' || node.badges.length > 0 || (hasChildren && !branchExpanded)) && (
                <div className="trace-node-badges">
                  {node.status !== 'info' && (
                    <span className={`trace-status-pill is-${node.status}`}>{statusLabels[node.status]}</span>
                  )}
                  {node.badges.map((badge, index) => (
                    <span key={`${badge.label}-${index}`} className={`trace-badge tone-${badge.tone ?? 'neutral'}`}>
                      {badge.label}
                    </span>
                  ))}
                  {hasChildren && !branchExpanded && (
                    <span className="trace-badge tone-neutral">{node.children.length} 个子节点</span>
                  )}
                </div>
              )}

              <div className="trace-node-subline">
                {node.sequence && <span className="trace-seq">#{node.sequence}</span>}
                {node.eventType && <span className="trace-event-type">{node.eventType}</span>}
                {durationRatio !== null && node.eventType !== 'run.trace' && (
                  <div className="trace-duration-bar" aria-hidden="true">
                    <div className="trace-duration-fill" style={{ width: `${durationRatio}%` }} />
                  </div>
                )}
              </div>
            </div>
          </button>
        </div>

        {inspected && (
          <div className="trace-node-inspector">
            <div className="trace-inspector-bar">
              <div className="trace-meta-chips">
                {node.meta.map((item, idx) => (
                  <span key={`${item.label}-${idx}`} className="trace-meta-chip">
                    <span>{item.label}</span>
                    <code>{item.value}</code>
                  </span>
                ))}
              </div>
              <div className="trace-inspector-actions">
                <div className="view-mode-toggle" role="group" aria-label={`${node.title} 视图切换`}>
                  <button
                    type="button"
                    className={viewMode === 'rendered' ? 'is-active' : undefined}
                    aria-pressed={viewMode === 'rendered'}
                    onClick={() => setViewMode('rendered')}
                  >
                    渲染
                  </button>
                  <button
                    type="button"
                    className={viewMode === 'raw' ? 'is-active' : undefined}
                    aria-pressed={viewMode === 'raw'}
                    onClick={() => setViewMode('raw')}
                  >
                    Raw
                  </button>
                </div>
                {node.contextProjectionId && node.runID && (
                  <button
                    type="button"
                    className="secondary"
                    onClick={() => onInspectContext(node.runID!, node.contextProjectionId!)}
                  >
                    检查上下文来源
                  </button>
                )}
                {node.contentRefs.map(ref => (
                  <span key={`${ref.role}-${ref.ordinal}-${ref.object_id}`} className="trace-inspector-actions">
                    <button type="button" className="secondary" onClick={() => onLoadPayload(ref.object_id)}>
                      <Icon name="eye" size={13} />查看 {ref.role} 载荷
                    </button>
                    <a className="trace-action-link" href={`/api/v1/spaces/${space}/payloads/${ref.object_id}`} download>
                      <Icon name="download" size={13} />下载 {ref.role} 载荷
                    </a>
                  </span>
                ))}
              </div>
            </div>

            {viewMode === 'raw' ? (
              <StructuredDataView value={node.raw} mode="raw" title="Raw 节点数据" />
            ) : (
              <>
                {node.kind === 'model' && (node.metrics || node.durationMs != null || node.firstTokenMs != null) && (
                  <div className="trace-model-kpis">
                    {node.metrics?.inputTokens != null && (
                      <div className="trace-kpi"><span>输入 Token</span><strong>{node.metrics.inputTokens}</strong></div>
                    )}
                    {node.metrics?.outputTokens != null && (
                      <div className="trace-kpi"><span>输出 Token</span><strong>{node.metrics.outputTokens}</strong></div>
                    )}
                    {node.metrics?.cachedTokens != null && (
                      <div className="trace-kpi"><span>缓存读取</span><strong>{node.metrics.cachedTokens}</strong></div>
                    )}
                    {node.metrics?.reasoningTokens != null && node.metrics.reasoningTokens > 0 && (
                      <div className="trace-kpi"><span>思考 Token</span><strong>{node.metrics.reasoningTokens}</strong></div>
                    )}
                    {node.durationMs != null && (
                      <div className="trace-kpi"><span>总耗时</span><strong>{formatDurationMs(node.durationMs)}</strong></div>
                    )}
                    {node.firstTokenMs != null && (
                      <div className="trace-kpi"><span>首字延迟</span><strong>{formatDurationMs(node.firstTokenMs)}</strong></div>
                    )}
                    {node.metrics?.httpStatus != null && node.metrics.httpStatus > 0 && (
                      <div className="trace-kpi"><span>HTTP 状态</span><strong>{node.metrics.httpStatus}</strong></div>
                    )}
                  </div>
                )}

                {node.sections.length === 0 ? (
                  <StructuredDataView value={node.raw} title="节点数据" defaultMode="rendered" />
                ) : (
                  node.sections.map(section => section.kind === 'error' ? (
                    <div key={section.id} className="trace-error-box" role="alert">
                      <Icon name="alert" size={16} />
                      <span>{String(section.value)}</span>
                    </div>
                  ) : (
                    <StructuredDataView
                      key={section.id}
                      title={section.label}
                      value={section.value}
                      defaultMode="rendered"
                    />
                  ))
                )}
              </>
            )}
          </div>
        )}
      </div>

      {hasChildren && branchExpanded && (
        <ul className="trace-tree-children" role="group">
          {node.children.map(child => (
            <TraceTreeBranch
              key={child.id}
              node={child}
              space={space}
              runDurationMs={runDurationMs}
              expandSignal={expandSignal}
              onInspectContext={onInspectContext}
              onLoadPayload={onLoadPayload}
            />
          ))}
        </ul>
      )}
    </li>
  )
}

function ContextInspectionView({
  value,
  load,
  onClose,
}: {
  value: Schema['ContextInspection']
  load: (id: string) => void
  onClose: () => void
}) {
  const spec = value.projection.spec as Record<string, unknown> | undefined
  return (
    <section className="trace-subpanel" aria-label="上下文来源检查">
      <div className="trace-subpanel-head">
        <h3>上下文来源检查</h3>
        <button type="button" className="secondary" onClick={onClose}>关闭</button>
      </div>
      <p className="muted" style={{ margin: 0 }}>
        用途 {String(spec?.purpose ?? 'task')} · Epoch {String(spec?.context_epoch ?? 1)} · 前缀变化 {String(spec?.prefix_change_reason ?? 'legacy')}
      </p>
      <p className="muted" style={{ margin: 0 }}>
        公共前缀稳定不代表供应商缓存命中；实际缓存用量见运行记录。
      </p>
      <details open>
        <summary>投影 Manifest 与保留的消息</summary>
        <StructuredDataView value={value.projection} title="投影 Manifest" defaultMode="rendered" />
      </details>
      {value.summary && (
        <details>
          <summary>已保存的摘要及递归来源</summary>
          <StructuredDataView value={value.summary} title="摘要来源" defaultMode="rendered" />
        </details>
      )}
      <details>
        <summary>来源事件 · {value.source_events.length}</summary>
        {value.source_events.map(e => (
          <details key={e.event_id}>
            <summary>{e.sequence} · {e.event_type}</summary>
            <StructuredDataView value={e} title={`${e.sequence} · ${e.event_type}`} defaultMode="rendered" />
            {e.content_refs.map(r => (
              <button key={r.object_id} type="button" className="secondary" onClick={() => load(r.object_id)}>
                查看来源 {r.role}
              </button>
            ))}
          </details>
        ))}
      </details>
      {value.requests.length > 0 && (
        <details>
          <summary>历史模型请求 · {value.requests.length}</summary>
          {value.requests.map(e => (
            <div key={e.event_id} className="actions">
              {e.content_refs.map(r => (
                <button type="button" className="secondary" key={r.object_id} onClick={() => load(r.object_id)}>
                  查看历史请求 {e.sequence}
                </button>
              ))}
            </div>
          ))}
        </details>
      )}
    </section>
  )
}
