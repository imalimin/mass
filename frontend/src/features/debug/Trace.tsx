import { useMemo, useRef, useState } from 'react'
import { useMutation, useQueries, useQuery } from '@tanstack/react-query'
import { Icon } from '../../components/Icon'
import { request, payloadText, type Schema } from '../../lib/api'
import { JsonValue, StructuredDataView, type DataViewMode } from './JsonViewer'
import { formatExactRaw, resolveJsonData } from './jsonData'
import {
  buildSessionTraceTree,
  formatDurationMs,
  summarizeTraceTree,
  type DiagnosticRecord,
  type JournalEvent,
  type TraceModelInput,
  type TraceModelInputMessage,
  type TraceModelOutput,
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

function formatCompactTokens(value: number): string {
  if (!Number.isFinite(value)) return '—'
  if (value >= 1_000_000) return `${(value / 1_000_000).toFixed(1).replace(/\.0$/, '')}M`
  if (value >= 1_000) return `${(value / 1_000).toFixed(1).replace(/\.0$/, '')}k`
  return String(Math.round(value))
}

function formatExactTokens(value: number): string {
  return Number.isFinite(value) ? Math.round(value).toLocaleString('en-US') : '—'
}

function calcCacheHitRate(inputTokens?: number | null, cachedTokens?: number | null): number | null {
  if (inputTokens == null || !Number.isFinite(inputTokens) || inputTokens <= 0) return null
  if (cachedTokens == null || !Number.isFinite(cachedTokens)) return null
  return Math.min(1, Math.max(0, cachedTokens / inputTokens))
}

function formatPercent(ratio: number): string {
  return `${(ratio * 100).toFixed(1).replace(/\.0$/, '')}%`
}

function findNodeById(nodes: TraceNode[], id: string): TraceNode | null {
  for (const node of nodes) {
    if (node.id === id) return node
    if (node.children.length > 0) {
      const child = findNodeById(node.children, id)
      if (child) return child
    }
  }
  return null
}

function findDefaultNodeId(nodes: TraceNode[], focusedRunID?: string): string | null {
  const configNode = nodes.find(node => node.kind === 'config')
  if (configNode) return configNode.id
  if (focusedRunID) {
    const focusedRun = nodes.find(node => node.eventType === 'run.trace' && node.runID === focusedRunID)
    if (focusedRun) return focusedRun.id
  }
  return nodes[0]?.id ?? null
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
  onClose,
}: {
  space: string
  sessionID: string
  session?: Schema['RuntimeSession']
  runs: Schema['RuntimeRun'][]
  focusedRunID?: string
  onClose?: () => void
}) {
  const [treeExpandSignal, setTreeExpandSignal] = useState<{ version: number; expanded: boolean } | null>(null)
  const [userSelectedId, setUserSelectedId] = useState<string | null>(null)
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
    onSuccess: value => {
      setObjectID('')
      setInspection(value)
    },
  })

  const sessionQuery = sessionID ? `?session_id=${encodeURIComponent(sessionID)}` : ''
  const payload = useQuery({
    queryKey: ['private', space, sessionID, 'payload', objectID],
    queryFn: ({ signal }) => payloadText(`/spaces/${space}/payloads/${objectID}${sessionQuery}`, signal),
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
  const defaultNodeId = useMemo(() => findDefaultNodeId(fullTree, focusedRunID), [fullTree, focusedRunID])
  const selectedNode = useMemo(() => {
    if (userSelectedId) {
      const found = findNodeById(fullTree, userSelectedId)
      if (found) return found
    }
    return defaultNodeId ? findNodeById(fullTree, defaultNodeId) : fullTree[0] ?? null
  }, [fullTree, userSelectedId, defaultNodeId])

  const selectNode = (id: string) => {
    setUserSelectedId(id)
    setInspection(null)
    setObjectID('')
  }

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
    <section className="trace trace-studio" aria-label="Trace 与上下文">
      <header className="trace-studio-header">
        <div className="trace-studio-header-left">
          <h2 id="run-details-heading" className="trace-studio-title">
            <Icon name="activity" size={18} />
            <span>运行详情</span>
          </h2>
          <span className="trace-header-divider" aria-hidden="true" />
          <div className="trace-summary-inline" aria-label="运行统计">
            <span><strong>{summary.runCount}</strong> 轮</span>
            <span>模型 <strong>{summary.modelCalls}</strong></span>
            <span>工具 <strong>{summary.toolCalls}</strong></span>
            {summary.totalDurationMs !== null && (
              <span>总耗时 <strong>{formatDurationMs(summary.totalDurationMs)}</strong></span>
            )}
            {summary.failedNodes > 0 && (
              <span className="is-danger">异常 <strong>{summary.failedNodes}</strong></span>
            )}
          </div>
        </div>

        <div className="trace-studio-actions">
          <button type="button" className="trace-tool-btn is-ghost" onClick={() => toggleAllBranches(true)}>展开</button>
          <button type="button" className="trace-tool-btn is-ghost" onClick={() => toggleAllBranches(false)}>收起</button>
          <button type="button" className="trace-tool-btn" disabled={isFetchingAny} onClick={refresh}>
            <Icon name="refresh" size={13} className={isFetchingAny ? 'icon-spin' : undefined} />刷新
          </button>
          {onClose && (
            <button type="button" className="trace-tool-btn is-icon" aria-label="关闭运行详情" title="关闭" onClick={onClose}>
              <Icon name="close" size={15} />
            </button>
          )}
        </div>
      </header>

      {errors.length > 0 && (
        <div className="trace-top-errors" role="alert">
          {errors.map((err, i) => <span key={i}>{err.message}</span>)}
        </div>
      )}

      <div className="trace-split-body">
        <aside className="trace-tree-pane" aria-label="Trace 执行树">
          <div className="trace-tree-scroll">
            <div className="trace-tree-caption">Trace 执行树</div>
            {isLoading && <p className="trace-tree-empty" role="status">正在读取 Trace…</p>}
            {!isLoading && fullTree.length === 0 && (
              <p className="trace-tree-empty">当前会话暂无 Trace 记录。</p>
            )}
            {fullTree.length > 0 && (
              <ul className="trace-compact-tree" ref={treeRef} role="tree" aria-label="Trace 执行树">
                {fullTree.map(node => (
                  <TraceCompactBranch
                    key={node.id}
                    node={node}
                    depth={0}
                    selectedId={selectedNode?.id ?? null}
                    expandSignal={treeExpandSignal}
                    onSelect={selectNode}
                  />
                ))}
              </ul>
            )}
          </div>
        </aside>

        <div className="trace-detail-pane" aria-label="节点详情">
          {objectID ? (
            <PayloadDetailView
              space={space}
              sessionID={sessionID}
              objectID={objectID}
              pending={payload.isPending}
              data={payload.data}
              onBack={() => setObjectID('')}
            />
          ) : inspection ? (
            <ContextInspectionView
              value={inspection}
              load={id => setObjectID(id)}
              onClose={() => setInspection(null)}
            />
          ) : selectedNode ? (
            <TraceNodeDetail
              key={selectedNode.id}
              node={selectedNode}
              space={space}
              sessionID={sessionID}
              inspecting={inspect.isPending}
              onInspectContext={(runID, id) => inspect.mutate({ runID, id })}
              onLoadPayload={setObjectID}
            />
          ) : (
            <div className="trace-detail-empty">
              <Icon name="branch" size={22} />
              <p>{isLoading ? '正在载入运行记录…' : '从左侧选择一个节点查看详细信息'}</p>
            </div>
          )}
        </div>
      </div>
    </section>
  )
}

function TraceCompactBranch({
  node,
  depth,
  selectedId,
  expandSignal,
  onSelect,
}: {
  node: TraceNode
  depth: number
  selectedId: string | null
  expandSignal: { version: number; expanded: boolean } | null
  onSelect: (id: string) => void
}) {
  const hasChildren = node.children.length > 0
  const [branchExpanded, setBranchExpanded] = useState(node.defaultExpanded ?? true)
  const [lastSignalVersion, setLastSignalVersion] = useState(0)

  if (expandSignal && expandSignal.version !== lastSignalVersion) {
    setLastSignalVersion(expandSignal.version)
    setBranchExpanded(expandSignal.expanded)
  }

  const isSelected = selectedId === node.id
  const isRun = node.eventType === 'run.trace'
  const isFailed = node.status === 'failed'
  const isSummary = node.kind === 'summary'
  const inlineSubtitle = node.kind === 'config'
    ? (hasChildren ? `${node.children.length} 项` : node.subtitle)
    : node.subtitle

  return (
    <li
      className="trace-compact-item"
      role="treeitem"
      aria-selected={isSelected}
      aria-expanded={hasChildren ? branchExpanded : undefined}
      data-run-id={isRun ? node.runID : undefined}
    >
      <div
        className={[
          'trace-compact-row',
          `kind-${node.kind}`,
          isRun ? 'is-run' : '',
          isSummary ? 'is-summary' : '',
          isFailed ? 'is-failed' : '',
          node.focused ? 'is-focused' : '',
          isSelected ? 'is-selected' : '',
        ].filter(Boolean).join(' ')}
        onClick={() => onSelect(node.id)}
      >
        {depth > 0 && (
          <span className="trace-indent-guides" aria-hidden="true">
            {Array.from({ length: depth }, (_, i) => <span key={i} className="trace-indent-guide" />)}
          </span>
        )}

        {hasChildren ? (
          <button
            type="button"
            className="trace-compact-chevron"
            aria-label={branchExpanded ? `收起 ${node.title}` : `展开 ${node.title}`}
            aria-expanded={branchExpanded}
            onClick={event => {
              event.stopPropagation()
              setBranchExpanded(v => !v)
            }}
          >
            <Icon name="chevron" size={12} className={branchExpanded ? 'is-open' : undefined} />
          </button>
        ) : (
          <span className="trace-compact-chevron is-placeholder" aria-hidden="true" />
        )}

        <span className={`trace-compact-icon kind-${isFailed ? 'failed' : node.kind}`} aria-hidden="true">
          <Icon name={nodeIcon(node.kind)} size={14} />
        </span>

        <button
          type="button"
          className="trace-compact-select"
          title={inlineSubtitle ? `${node.title} — ${inlineSubtitle}` : node.title}
          onClick={event => {
            event.stopPropagation()
            onSelect(node.id)
          }}
        >
          <span className="trace-compact-title">{node.title}</span>
          {inlineSubtitle && <span className="trace-compact-sub">{inlineSubtitle}</span>}
        </button>

        <span className="trace-compact-right">
          {isRun && node.metrics?.maxInputTokens != null && (
            <span className="trace-mini-tag is-peak" title="本轮单次最大输入 Token">
              max ↑ {formatCompactTokens(node.metrics.maxInputTokens)}
            </span>
          )}
          {isSummary && <span className="trace-mini-tag is-teal">压缩</span>}
          {!isRun && node.kind === 'model' && node.metrics?.inputTokens != null && (
            <span className="trace-mini-metric" title="输入 Token">↑ {formatCompactTokens(node.metrics.inputTokens)}</span>
          )}
          {isFailed && <span className="trace-mini-tag is-err">失败</span>}
          {node.durationMs != null && (
            <span className="trace-mini-metric" title="耗时">{formatDurationMs(node.durationMs)}</span>
          )}
          {isRun && node.status !== 'info' && (
            <span className={`trace-status-dot is-${node.status}`} title={statusLabels[node.status]} />
          )}
        </span>
      </div>

      {hasChildren && branchExpanded && (
        <ul className="trace-compact-children" role="group">
          {node.children.map(child => (
            <TraceCompactBranch
              key={child.id}
              node={child}
              depth={depth + 1}
              selectedId={selectedId}
              expandSignal={expandSignal}
              onSelect={onSelect}
            />
          ))}
        </ul>
      )}
    </li>
  )
}

function TraceNodeDetail({
  node,
  space,
  sessionID,
  inspecting,
  onInspectContext,
  onLoadPayload,
}: {
  node: TraceNode
  space: string
  sessionID?: string
  inspecting: boolean
  onInspectContext: (runID: string, id: string) => void
  onLoadPayload: (objectID: string) => void
}) {
  const sessionQuery = sessionID ? `?session_id=${encodeURIComponent(sessionID)}` : ''
  const [viewMode, setViewMode] = useState<DataViewMode>('rendered')
  const isRun = node.eventType === 'run.trace'
  const isModel = node.kind === 'model'
  const isFailed = node.status === 'failed'
  const cacheHitRate = calcCacheHitRate(node.metrics?.inputTokens, node.metrics?.cachedTokens)

  const showModelKpis = isModel && (node.metrics || node.durationMs != null || node.firstTokenMs != null)
  const showRunKpis = isRun && (node.metrics || node.durationMs != null)

  return (
    <>
      <header className="trace-detail-header">
        <div className="trace-detail-header-top">
          <div className="trace-detail-title-group">
            <span className={`trace-detail-icon kind-${isFailed ? 'failed' : node.kind}`} aria-hidden="true">
              <Icon name={nodeIcon(node.kind)} size={15} />
            </span>
            <h3 className="trace-detail-title" title={node.title}>{node.title}</h3>
            {node.status !== 'info' && (
              <span className={`trace-status-pill is-${node.status}`}>{statusLabels[node.status]}</span>
            )}
            {(node.sequence || node.eventType) && (
              <span className="trace-detail-seq">
                {node.sequence ? `#${node.sequence}` : ''}
                {node.sequence && node.eventType ? ' · ' : ''}
                {node.eventType ?? ''}
              </span>
            )}
          </div>

          <div className="trace-detail-controls">
            {node.contextProjectionId && node.runID && (
              <button
                type="button"
                className="trace-tool-btn"
                disabled={inspecting}
                onClick={() => onInspectContext(node.runID!, node.contextProjectionId!)}
              >
                {inspecting ? '读取中…' : '检查上下文来源'}
              </button>
            )}
            {node.contentRefs.map(ref => (
              <span key={`${ref.role}-${ref.ordinal}-${ref.object_id}`} className="trace-detail-ref-group">
                <button type="button" className="trace-tool-btn" onClick={() => onLoadPayload(ref.object_id)}>
                  <Icon name="eye" size={13} />查看 {ref.role}
                </button>
                <a className="trace-tool-link" href={`/api/v1/spaces/${space}/payloads/${ref.object_id}${sessionQuery}`} download>
                  <Icon name="download" size={13} />下载
                </a>
              </span>
            ))}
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
          </div>
        </div>

        {(node.meta.length > 0 || node.badges.length > 0) && (
          <div className="trace-detail-meta-row">
            {node.badges.map((badge, idx) => (
              <span key={`${badge.label}-${idx}`} className={`trace-badge tone-${badge.tone ?? 'neutral'}`}>
                {badge.label}
              </span>
            ))}
            {node.meta.map((item, idx) => (
              <span key={`${item.label}-${idx}`} className="trace-meta-inline">
                <span>{item.label}</span>
                <code>{item.value}</code>
              </span>
            ))}
          </div>
        )}
      </header>

      <div className="trace-detail-scroll">
        {viewMode === 'raw' ? (
          <StructuredDataView value={node.raw} mode="raw" title="Raw 节点数据" />
        ) : (
          <>
            {isRun && node.subtitle && (
              <div className="trace-run-prompt-box">
                <span className="trace-run-prompt-label">本轮输入</span>
                <p>{node.subtitle}</p>
              </div>
            )}

            {showModelKpis && (
              <div className="trace-model-kpis" aria-label="模型调用指标">
                {node.metrics?.inputTokens != null && (
                  <div className="trace-kpi">
                    <span>输入 Token</span>
                    <strong>{formatExactTokens(node.metrics.inputTokens)}</strong>
                  </div>
                )}
                {node.metrics?.outputTokens != null && (
                  <div className="trace-kpi">
                    <span>输出 Token</span>
                    <strong>{formatExactTokens(node.metrics.outputTokens)}</strong>
                  </div>
                )}
                {node.metrics?.cachedTokens != null && (
                  <div className={`trace-kpi${node.metrics.cachedTokens > 0 ? ' is-cache' : ''}`}>
                    <span>缓存读取</span>
                    <strong>{formatExactTokens(node.metrics.cachedTokens)}</strong>
                  </div>
                )}
                {cacheHitRate !== null && (
                  <div className={`trace-kpi${cacheHitRate > 0 ? ' is-cache' : ''}`} data-testid="model-cache-hit-rate">
                    <span>输入缓存命中率</span>
                    <strong>{formatPercent(cacheHitRate)}</strong>
                  </div>
                )}
                {node.metrics?.reasoningTokens != null && node.metrics.reasoningTokens > 0 && (
                  <div className="trace-kpi">
                    <span>思考 Token</span>
                    <strong>{formatExactTokens(node.metrics.reasoningTokens)}</strong>
                  </div>
                )}
                {node.durationMs != null && (
                  <div className="trace-kpi">
                    <span>总耗时</span>
                    <strong>{formatDurationMs(node.durationMs)}</strong>
                  </div>
                )}
                {node.firstTokenMs != null && (
                  <div className="trace-kpi">
                    <span>首字延迟</span>
                    <strong>{formatDurationMs(node.firstTokenMs)}</strong>
                  </div>
                )}
                {node.metrics?.httpStatus != null && node.metrics.httpStatus > 0 && (
                  <div className="trace-kpi">
                    <span>HTTP 状态</span>
                    <strong>{node.metrics.httpStatus}</strong>
                  </div>
                )}
              </div>
            )}

            {showRunKpis && (
              <div className="trace-model-kpis" aria-label="本轮运行指标">
                {node.metrics?.inputTokens != null && (
                  <div className="trace-kpi">
                    <span>累计输入 Token</span>
                    <strong>{formatExactTokens(node.metrics.inputTokens)}</strong>
                  </div>
                )}
                {node.metrics?.maxInputTokens != null && (
                  <div className="trace-kpi is-peak">
                    <span>单步峰值输入</span>
                    <strong>{formatExactTokens(node.metrics.maxInputTokens)}</strong>
                  </div>
                )}
                {node.metrics?.outputTokens != null && (
                  <div className="trace-kpi">
                    <span>输出 Token</span>
                    <strong>{formatExactTokens(node.metrics.outputTokens)}</strong>
                  </div>
                )}
                {node.metrics?.cachedTokens != null && (
                  <div className={`trace-kpi${node.metrics.cachedTokens > 0 ? ' is-cache' : ''}`}>
                    <span>缓存读取</span>
                    <strong>{formatExactTokens(node.metrics.cachedTokens)}</strong>
                  </div>
                )}
                {cacheHitRate !== null && (
                  <div className={`trace-kpi${cacheHitRate > 0 ? ' is-cache' : ''}`}>
                    <span>输入缓存命中率</span>
                    <strong>{formatPercent(cacheHitRate)}</strong>
                  </div>
                )}
                {node.durationMs != null && (
                  <div className="trace-kpi">
                    <span>总耗时</span>
                    <strong>{formatDurationMs(node.durationMs)}</strong>
                  </div>
                )}
              </div>
            )}

            {node.sections.length === 0 ? (
              <StructuredDataView value={node.raw} title="节点数据" defaultMode="rendered" />
            ) : (
              node.sections.map(section => {
                if (section.kind === 'error') {
                  return (
                    <div key={section.id} className="trace-error-box" role="alert">
                      <Icon name="alert" size={16} />
                      <span>{String(section.value)}</span>
                    </div>
                  )
                }
                if (section.kind === 'model_input') {
                  return (
                    <ModelInputView
                      key={section.id}
                      title={section.label}
                      input={section.value as TraceModelInput}
                    />
                  )
                }
                if (section.kind === 'model_output') {
                  return (
                    <ModelOutputView
                      key={section.id}
                      title={section.label}
                      output={section.value as TraceModelOutput}
                    />
                  )
                }
                return (
                  <StructuredDataView
                    key={section.id}
                    title={section.label}
                    value={section.value}
                    defaultMode="rendered"
                  />
                )
              })
            )}
          </>
        )}
      </div>
    </>
  )
}

function ExpandableText({ text, limit = 1800, className }: { text: string; limit?: number; className?: string }) {
  const [expanded, setExpanded] = useState(false)
  const isLong = text.length > limit
  const shown = isLong && !expanded ? `${text.slice(0, limit)}…` : text
  return (
    <div className={className ? `trace-expandable-text ${className}` : 'trace-expandable-text'}>
      <pre className="data-view-text-pre">{shown}</pre>
      {isLong && (
        <button type="button" className="json-more-btn" onClick={() => setExpanded(v => !v)}>
          {expanded ? '收起文本' : `展开全部 (${text.length} 字符)`}
        </button>
      )}
    </div>
  )
}

const inputRoleLabels: Record<TraceModelInputMessage['role'], string> = {
  system: 'System',
  summary: 'Summary',
  user: 'User',
  assistant: 'Assistant',
  tool: 'Tool',
}

function ModelInputMessageRow({ message, defaultCollapsed = false }: { message: TraceModelInputMessage; defaultCollapsed?: boolean }) {
  const [open, setOpen] = useState(!defaultCollapsed)
  const content = message.content ?? ''
  const resolved = content ? resolveJsonData(content) : null
  const preview = content.trim().replace(/\s+/g, ' ').slice(0, 90)
  const toolCount = message.toolCalls?.length ?? 0

  return (
    <div className={`model-io-msg role-${message.role}`}>
      <button
        type="button"
        className="model-io-msg-head"
        aria-expanded={open}
        onClick={() => setOpen(v => !v)}
      >
        <Icon name="chevron" size={12} className={open ? 'json-chevron is-open' : 'json-chevron'} />
        <span className={`model-io-role role-${message.role}`}>{inputRoleLabels[message.role]}</span>
        {message.label && <span className="model-io-label">{message.label}</span>}
        {toolCount > 0 && <span className="model-io-meta">{toolCount} 个工具调用</span>}
        {!open && preview && (
          <span className="model-io-preview">{preview}{content.length > 90 ? '…' : ''}</span>
        )}
        {content.length > 0 && <span className="model-io-chars">{content.length} 字符</span>}
      </button>

      {open && (
        <div className="model-io-msg-body">
          {content && (
            resolved?.isJson ? (
              <div className="json-tree"><JsonValue value={resolved.value} depth={0} /></div>
            ) : (
              <ExpandableText text={content} limit={1200} />
            )
          )}
          {toolCount > 0 && (
            <div className="model-io-subblock">
              <div className="model-io-sublabel">Tool Calls ({toolCount})</div>
              <div className="json-tree"><JsonValue value={message.toolCalls} depth={0} /></div>
            </div>
          )}
          {message.attachments && message.attachments.length > 0 && (
            <div className="model-io-subblock">
              <div className="model-io-sublabel">附件 ({message.attachments.length})</div>
              <div className="json-tree"><JsonValue value={message.attachments} depth={0} /></div>
            </div>
          )}
        </div>
      )}
    </div>
  )
}

function ModelInputView({ title, input }: { title: string; input: TraceModelInput }) {
  const [mode, setMode] = useState<DataViewMode>('rendered')
  const [showAllHistory, setShowAllHistory] = useState(false)
  const [copied, setCopied] = useState(false)

  const rawString = useMemo(() => formatExactRaw(input), [input])
  const copyRaw = async () => {
    try {
      await navigator.clipboard.writeText(rawString)
      setCopied(true)
      window.setTimeout(() => setCopied(false), 1600)
    } catch {
      setCopied(false)
    }
  }

  const messages = input.messages ?? []
  const systemMessages = messages.filter(m => m.role === 'system')
  const nonSystemMessages = messages.filter(m => m.role !== 'system')
  const recentLimit = 4
  const hiddenCount = !showAllHistory && nonSystemMessages.length > recentLimit
    ? nonSystemMessages.length - recentLimit
    : 0
  const visibleNonSystem = hiddenCount > 0 ? nonSystemMessages.slice(-recentLimit) : nonSystemMessages

  return (
    <div className="data-view model-io-card" data-testid="model-input-card">
      <div className="data-view-bar">
        <div className="model-io-title-group">
          <span className="data-view-title">{title}</span>
          {messages.length > 0 && <span className="model-io-count">{messages.length} 条消息</span>}
        </div>
        <div className="data-view-controls">
          <div className="view-mode-toggle" role="group" aria-label={`${title} 显示模式`}>
            <button
              type="button"
              className={mode === 'rendered' ? 'is-active' : undefined}
              aria-pressed={mode === 'rendered'}
              onClick={() => setMode('rendered')}
            >
              渲染
            </button>
            <button
              type="button"
              className={mode === 'raw' ? 'is-active' : undefined}
              aria-pressed={mode === 'raw'}
              onClick={() => setMode('raw')}
            >
              Raw
            </button>
          </div>
          <button type="button" className="data-view-copy" onClick={() => { void copyRaw() }}>
            <Icon name={copied ? 'check' : 'copy'} size={13} />
            <span>{copied ? '已复制' : '复制'}</span>
          </button>
        </div>
      </div>

      {mode === 'raw' ? (
        <pre className="data-view-raw">{rawString}</pre>
      ) : (
        <div className="model-io-body">
          {messages.length > 0 ? (
            <div className="model-io-list">
              {systemMessages.map((msg, i) => (
                <ModelInputMessageRow key={`sys-${i}`} message={msg} defaultCollapsed />
              ))}
              {hiddenCount > 0 && (
                <button
                  type="button"
                  className="model-io-history-toggle"
                  onClick={() => setShowAllHistory(true)}
                >
                  展开更早的历史消息（{hiddenCount} 条）
                </button>
              )}
              {visibleNonSystem.map((msg, i) => (
                <ModelInputMessageRow key={`msg-${hiddenCount + i}`} message={msg} />
              ))}
            </div>
          ) : (
            <p className="model-io-empty">暂无可展示的输入消息记录。</p>
          )}

          {input.context && (
            <details className="model-io-context-meta">
              <summary>上下文投影元数据</summary>
              <div className="json-tree"><JsonValue value={input.context} depth={0} /></div>
            </details>
          )}
        </div>
      )}
    </div>
  )
}

function ModelOutputView({ title, output }: { title: string; output: TraceModelOutput }) {
  const [mode, setMode] = useState<DataViewMode>('rendered')
  const [copied, setCopied] = useState(false)

  const reasoning = output.reasoning?.trim() ? output.reasoning : ''
  const text = output.text?.trim() ? output.text : ''
  const toolCallCount = output.toolCallCount ?? 0
  const resolvedText = text ? resolveJsonData(text) : null

  const rawString = useMemo(() => {
    if (reasoning && text) return formatExactRaw({ reasoning, text, ...(output.finishReason ? { finish_reason: output.finishReason } : {}) })
    if (text) return text
    if (reasoning) return formatExactRaw({ reasoning, ...(output.finishReason ? { finish_reason: output.finishReason } : {}) })
    return formatExactRaw(output)
  }, [reasoning, text, output])

  const copyRaw = async () => {
    try {
      await navigator.clipboard.writeText(rawString)
      setCopied(true)
      window.setTimeout(() => setCopied(false), 1600)
    } catch {
      setCopied(false)
    }
  }

  return (
    <div className="data-view model-io-card" data-testid="model-output-card">
      <div className="data-view-bar">
        <div className="model-io-title-group">
          <span className="data-view-title">{title}</span>
          {reasoning && <span className="model-io-count is-reasoning">含思考过程</span>}
        </div>
        <div className="data-view-controls">
          <div className="view-mode-toggle" role="group" aria-label={`${title} 显示模式`}>
            <button
              type="button"
              className={mode === 'rendered' ? 'is-active' : undefined}
              aria-pressed={mode === 'rendered'}
              onClick={() => setMode('rendered')}
            >
              渲染
            </button>
            <button
              type="button"
              className={mode === 'raw' ? 'is-active' : undefined}
              aria-pressed={mode === 'raw'}
              onClick={() => setMode('raw')}
            >
              Raw
            </button>
          </div>
          <button type="button" className="data-view-copy" onClick={() => { void copyRaw() }}>
            <Icon name={copied ? 'check' : 'copy'} size={13} />
            <span>{copied ? '已复制' : '复制'}</span>
          </button>
        </div>
      </div>

      {mode === 'raw' ? (
        <pre className="data-view-raw">{rawString}</pre>
      ) : (
        <div className="model-io-body">
          {reasoning && (
            <details className="model-reasoning-block" open>
              <summary className="model-reasoning-summary">
                <Icon name="chevron" size={12} className="model-reasoning-chevron" />
                <span>思考过程 (Reasoning)</span>
                <span className="model-io-chars">{reasoning.length} 字符</span>
              </summary>
              <ExpandableText text={reasoning} limit={1800} className="model-reasoning-text" />
            </details>
          )}

          {text ? (
            <div className={reasoning ? 'model-output-answer has-reasoning' : 'model-output-answer'}>
              {reasoning && <div className="model-io-sublabel">回复正文</div>}
              {resolvedText?.isJson ? (
                <div className="json-tree"><JsonValue value={resolvedText.value} depth={0} /></div>
              ) : (
                <ExpandableText text={text} limit={2400} />
              )}
            </div>
          ) : toolCallCount > 0 ? (
            <p className="model-io-note">
              本步未输出正文文本，直接发起了 {toolCallCount} 个工具调用（见下方工具调用请求）。
            </p>
          ) : !reasoning ? (
            <p className="model-io-empty">本步模型未返回文本内容。</p>
          ) : null}
        </div>
      )}
    </div>
  )
}

function PayloadDetailView({
  space,
  sessionID,
  objectID,
  pending,
  data,
  onBack,
}: {
  space: string
  sessionID?: string
  objectID: string
  pending: boolean
  data?: string
  onBack: () => void
}) {
  const sessionQuery = sessionID ? `?session_id=${encodeURIComponent(sessionID)}` : ''
  return (
    <>
      <header className="trace-detail-header">
        <div className="trace-detail-header-top">
          <div className="trace-detail-title-group">
            <button type="button" className="trace-tool-btn is-ghost" onClick={onBack}>
              <Icon name="arrowLeft" size={14} />返回节点
            </button>
            <h3 className="trace-detail-title">载荷详情</h3>
            <span className="trace-detail-seq">{objectID.slice(0, 12)}</span>
          </div>
          <div className="trace-detail-controls">
            <a className="trace-tool-link" href={`/api/v1/spaces/${space}/payloads/${objectID}${sessionQuery}`} download>
              <Icon name="download" size={13} />下载完整载荷
            </a>
          </div>
        </div>
      </header>
      <div className="trace-detail-scroll">
        {pending && <p className="muted" role="status">读取载荷…</p>}
        {data !== undefined && (
          <StructuredDataView
            key={objectID}
            value={data}
            title={`载荷 ${objectID.slice(0, 8)}`}
            defaultMode="rendered"
            className="payload-view-card"
          />
        )}
      </div>
    </>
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
    <>
      <header className="trace-detail-header">
        <div className="trace-detail-header-top">
          <div className="trace-detail-title-group">
            <button type="button" className="trace-tool-btn is-ghost" onClick={onClose}>
              <Icon name="arrowLeft" size={14} />返回节点
            </button>
            <h3 className="trace-detail-title">上下文来源检查</h3>
          </div>
        </div>
        <div className="trace-detail-meta-row">
          <span className="trace-meta-inline"><span>用途</span><code>{String(spec?.purpose ?? 'task')}</code></span>
          <span className="trace-meta-inline"><span>Epoch</span><code>{String(spec?.context_epoch ?? 1)}</code></span>
          <span className="trace-meta-inline"><span>前缀变化</span><code>{String(spec?.prefix_change_reason ?? 'legacy')}</code></span>
        </div>
      </header>
      <div className="trace-detail-scroll">
        <p className="muted" style={{ margin: 0 }}>
          公共前缀稳定不代表供应商缓存命中；实际缓存用量见运行记录。
        </p>
        <div className="trace-subpanel">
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
        </div>
      </div>
    </>
  )
}
