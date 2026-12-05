import { Fragment, useEffect, useMemo, useState, type ReactNode } from 'react'
import { useQueries, useQuery } from '@tanstack/react-query'
import { Link, useNavigate, useParams } from 'react-router-dom'
import { agentSessionsPath, spacePath } from '../../app/routes'
import { Icon } from '../../components/Icon'
import { useSnackbar } from '../../components/Snackbar'
import { request, type Schema } from '../../lib/api'
import {
  buildCaseRows,
  buildExperimentCsv,
  caseStatusLabels,
  experimentStatusLabels,
  failureStageLabels,
  filterAndOrderCases,
  formatCompactCount,
  formatDurationMs,
  formatInt,
  formatRate,
  summarizeExperiment,
  turnPartsSummary,
  type CaseRow,
  type CaseStatusFilter,
  type Dataset,
  type Experiment,
} from './experimentMetrics'
import './experimentDetail.css'

const experimentDateTime = new Intl.DateTimeFormat('sv-SE', {
  year: 'numeric',
  month: '2-digit',
  day: '2-digit',
  hour: '2-digit',
  minute: '2-digit',
  hourCycle: 'h23',
})

function formatTimestamp(iso: string): string {
  const date = new Date(iso)
  return Number.isNaN(date.getTime()) ? iso : experimentDateTime.format(date)
}

function getTurnVisualState(row: CaseRow, turnNumber: number): 'ok' | 'fail' | 'run' | 'pending' {
  if (row.failedTurn === turnNumber) return 'fail'
  if (turnNumber <= row.completedTurns) return 'ok'
  if (row.status === 'active' && turnNumber <= row.acceptedTurns) return 'run'
  return 'pending'
}

export function ExperimentDetail({ workspace }: { workspace: Schema['Space'] }) {
  const space = workspace.id
  const { experimentId = '' } = useParams()
  const navigate = useNavigate()
  const { showSnackbar } = useSnackbar()
  const base = `/spaces/${space}/evaluation/experiments/${experimentId}`
  const experimentsPath = spacePath(space, 'evaluation/experiments')
  const [lightbox, setLightbox] = useState<{ src: string; name: string } | null>(null)

  useEffect(() => {
    if (!lightbox) return
    const onKeyDown = (event: KeyboardEvent) => {
      if (event.key === 'Escape') setLightbox(null)
    }
    window.addEventListener('keydown', onKeyDown)
    return () => window.removeEventListener('keydown', onKeyDown)
  }, [lightbox])

  const experiment = useQuery({
    queryKey: ['private', space, 'evaluation', 'experiment', experimentId],
    queryFn: ({ signal }) => request<Experiment>(base, 'GET', undefined, signal),
    refetchInterval: q =>
      q.state.error || ['completed', 'interrupted'].includes(q.state.data?.status ?? '') ? false : 1500,
  })

  const v = experiment.data
  const isRunning = v?.status === 'queued' || v?.status === 'running'
  const progress = v?.result ?? v?.case_progress

  const activeRuns = useMemo(
    () =>
      Object.values(progress ?? {})
        .filter(p => p.status === 'active' && p.run_ids.length > 0)
        .map(p => p.run_ids[p.run_ids.length - 1]),
    [progress],
  )

  const runs = useQueries({
    queries: activeRuns.map(id => ({
      queryKey: ['private', space, 'evaluation', 'run', id],
      queryFn: ({ signal }: { signal: AbortSignal }) =>
        request<Schema['RuntimeRun']>(`/spaces/${space}/runs/${id}`, 'GET', undefined, signal),
      refetchInterval: 1500,
    })),
  })

  const succeededRunIds = useMemo(
    () => new Set(runs.flatMap(q => (q.data?.status === 'succeeded' ? [q.data.id] : []))),
    [runs],
  )

  const dataset = useQuery({
    queryKey: ['private', space, 'evaluation', 'frozen', v?.dataset_id, v?.dataset_version],
    queryFn: ({ signal }) =>
      request<Dataset>(`/spaces/${space}/evaluation/datasets/${v!.dataset_id}/versions/${v!.dataset_version}`, 'GET', undefined, signal),
    enabled: !!v,
  })

  const agent = useQuery({
    queryKey: ['private', space, 'evaluation', 'agent-meta', v?.agent_id],
    queryFn: ({ signal }) => request<Schema['Definition']>(`/spaces/${space}/agents/${v!.agent_id}`, 'GET', undefined, signal),
    enabled: !!v?.agent_id,
    retry: false,
  })

  const agentVersion = useQuery({
    queryKey: ['private', space, 'evaluation', 'agent-version-meta', v?.agent_id, v?.agent_version_id],
    queryFn: ({ signal }) =>
      request<Schema['DefinitionVersion']>(`/spaces/${space}/agents/${v!.agent_id}/versions/${v!.agent_version_id}`, 'GET', undefined, signal),
    enabled: !!v?.agent_id && !!v?.agent_version_id,
    retry: false,
  })

  const [statusFilter, setStatusFilter] = useState<CaseStatusFilter>('all')
  const [query, setQuery] = useState('')
  const [expandedOrdinal, setExpandedOrdinal] = useState<number | null>(null)

  const rows = useMemo(
    () => (v ? buildCaseRows(v, dataset.data?.cases, succeededRunIds) : []),
    [v, dataset.data?.cases, succeededRunIds],
  )

  const summary = useMemo(() => (v ? summarizeExperiment(v, rows) : null), [v, rows])

  const effectiveFilter: CaseStatusFilter =
    statusFilter === 'active' && !isRunning && (summary?.active ?? 0) === 0 ? 'all' : statusFilter

  const visibleRows = useMemo(
    () => filterAndOrderCases(rows, { statusFilter: effectiveFilter, query, isRunning }),
    [rows, effectiveFilter, query, isRunning],
  )

  const renderToolbar = (actions?: ReactNode, copyAction?: () => void) => (
    <header className="workspace-list-toolbar exp-detail-toolbar-bar">
      <nav className="breadcrumbs" aria-label="面包屑">
        <Link to={spacePath(space)} title={workspace.name}>{workspace.name}</Link>
        <span aria-hidden="true">/</span>
        <Link to={experimentsPath}>实验</Link>
        <span aria-hidden="true">/</span>
        <span aria-current="page" className="exp-detail-crumb-id">{experimentId}</span>
        {copyAction && (
          <button
            type="button"
            className="exp-detail-crumb-copy"
            onClick={copyAction}
            aria-label="复制实验 ID"
            title="复制实验 ID"
          >
            <Icon name="copy" size={13} />
          </button>
        )}
      </nav>
      <div className="workspace-list-actions">{actions}</div>
    </header>
  )

  if (experiment.isPending) {
    return (
      <section className="exp-detail" aria-label="实验详情">
        {renderToolbar()}
        <p className="muted" role="status">正在读取实验…</p>
      </section>
    )
  }

  if (experiment.error) {
    return (
      <section className="exp-detail" aria-label="实验详情">
        {renderToolbar(
          <Link className="secondary-link" to={experimentsPath}>
            <Icon name="arrowLeft" size={16} />返回实验
          </Link>,
        )}
        <div className="exp-detail-error-state">
          <p role="alert">{experiment.error.message}</p>
        </div>
      </section>
    )
  }

  if (!v || !summary) return null

  const datasetTitle = dataset.data?.name || v.dataset_name || v.dataset_id
  const agentName = agent.data?.name || v.agent_id
  const versionLabel = agentVersion.data?.label || v.agent_version_id.slice(0, 8)
  const datasetPath = `${spacePath(space, `evaluation/datasets/${v.dataset_id}`)}?version=${v.dataset_version}`
  const agentPath = spacePath(space, `agents/${v.agent_id}`)

  const totalForBar = Math.max(summary.total, 1)
  const okWidth = (summary.succeeded / totalForBar) * 100
  const failWidth = (summary.failed / totalForBar) * 100
  const activeWidth = (summary.active / totalForBar) * 100

  const copyExperimentId = async () => {
    try {
      await navigator.clipboard.writeText(v.id)
      showSnackbar({ title: '已复制实验 ID', detail: v.id, icon: 'check' })
    } catch {
      showSnackbar({ title: '复制失败', detail: v.id, icon: 'alert', role: 'alert' })
    }
  }

  const exportCsv = () => {
    const csv = buildExperimentCsv(v, rows)
    const blob = new Blob([csv], { type: 'text/csv;charset=utf-8' })
    const url = URL.createObjectURL(blob)
    const link = document.createElement('a')
    link.href = url
    link.download = `experiment-${v.id}.csv`
    document.body.appendChild(link)
    link.click()
    link.remove()
    URL.revokeObjectURL(url)
    showSnackbar({ title: '已导出实验结果 CSV', detail: `${rows.length} 条用例`, icon: 'download' })
  }

  const launchAgain = () => {
    const params = new URLSearchParams({
      dataset: v.dataset_id,
      agent: v.agent_id,
      version: v.agent_version_id,
      concurrency: String(v.concurrency),
    })
    navigate(`${experimentsPath}?${params.toString()}`)
  }

  const statusTone =
    v.status === 'completed'
      ? 'success'
      : v.status === 'interrupted'
        ? 'danger'
        : 'running'

  const statusText = isRunning
    ? `${experimentStatusLabels[v.status]} · ${summary.finished} / ${summary.total}`
    : experimentStatusLabels[v.status]

  return (
    <section className="exp-detail" aria-label="实验详情">
      {renderToolbar(
        <>
          <button type="button" className="secondary" onClick={exportCsv} disabled={rows.length === 0}>
            <Icon name="download" />导出 CSV
          </button>
          <button type="button" onClick={launchAgain}>
            <Icon name="play" />再次发起
          </button>
        </>,
        () => void copyExperimentId(),
      )}

      <div className="exp-detail-heading">
        <div className="exp-detail-title-row">
          <h1 className="exp-detail-title">
            <span>{datasetTitle}</span>
            <span className="exp-detail-version">v{v.dataset_version}</span>
          </h1>
          <span className={`exp-detail-pill is-${statusTone}`}>
            <span className="exp-detail-dot" aria-hidden="true" />
            {statusText}
          </span>
        </div>

        <div className="exp-detail-meta">
          <span>
            Agent <Link to={agentPath}>{agentName}</Link>
            <span className="exp-detail-meta-sub"> ({versionLabel})</span>
          </span>
          <span className="exp-detail-meta-sep" aria-hidden="true">·</span>
          <span>并发 {v.concurrency}</span>
          <span className="exp-detail-meta-sep" aria-hidden="true">·</span>
          <time dateTime={v.created_at}>{formatTimestamp(v.created_at)}</time>
          <span className="exp-detail-meta-sep" aria-hidden="true">·</span>
          <Link className="exp-detail-meta-accent" to={datasetPath}>查看评测集 ↗</Link>
        </div>
      </div>

      {v.status === 'interrupted' && (
        <div className="exp-detail-alert" role="alert">
          <Icon name="alert" size={16} />
          <span>实验已中断，未保存的过程数据不可用。可点击右上角「再次发起」重新运行。</span>
        </div>
      )}
      {dataset.error && (
        <div className="exp-detail-alert" role="alert">
          <Icon name="alert" size={16} />
          <span>评测集冻结快照读取失败：{dataset.error.message}</span>
        </div>
      )}

      <section className="exp-detail-summary" aria-label="实验汇总指标">
        <div className="exp-detail-summary-grid">
          <div className="exp-detail-stat">
            <span className="exp-detail-stat-label">{isRunning ? '执行进度' : '通过率'}</span>
            <div className="exp-detail-stat-row">
              <span className="exp-detail-stat-value">
                {isRunning ? `${summary.finished} / ${summary.total}` : formatRate(summary.passRate, 1)}
              </span>
              <span className="exp-detail-stat-sub">
                <span className="is-ok">{summary.succeeded} 成功</span>
                {' · '}
                <span className={summary.failed > 0 ? 'is-err' : undefined}>{summary.failed} 失败</span>
                {isRunning
                  ? summary.active > 0
                    ? ` · ${summary.active} 运行中`
                    : summary.pending > 0
                      ? ` · ${summary.pending} 排队中`
                      : ''
                  : ` / ${summary.total}`}
              </span>
            </div>
          </div>

          <div className="exp-detail-stat">
            <span className="exp-detail-stat-label">平均耗时</span>
            <div className="exp-detail-stat-row">
              <span className="exp-detail-stat-value">{formatDurationMs(summary.avgDurationMs)}</span>
              <span className="exp-detail-stat-sub">
                {summary.maxDurationMs !== null ? `最大 ${formatDurationMs(summary.maxDurationMs)}` : '暂无数据'}
              </span>
            </div>
          </div>

          <div className="exp-detail-stat">
            <span className="exp-detail-stat-label">平均步骤</span>
            <div className="exp-detail-stat-row">
              <span className="exp-detail-stat-value">
                {summary.avgSteps !== null ? summary.avgSteps.toFixed(1).replace(/\.0$/, '') : '—'}
              </span>
              <span className="exp-detail-stat-sub">
                {summary.totalSteps !== null ? `共 ${formatInt(summary.totalSteps)} 步` : '暂无数据'}
              </span>
            </div>
          </div>

          <div className="exp-detail-stat">
            <span className="exp-detail-stat-label">Token 消耗</span>
            <div className="exp-detail-stat-row">
              <span className="exp-detail-stat-value">
                {summary.hasTokenMetrics ? formatCompactCount(summary.totalTokens) : '—'}
              </span>
              <span className="exp-detail-stat-sub">
                {summary.hasTokenMetrics
                  ? `输入 ${formatCompactCount(summary.totalInputTokens)}${summary.cacheHitRate !== null ? ` (缓存 ${formatRate(summary.cacheHitRate, 0)})` : ''} · 输出 ${formatCompactCount(summary.totalOutputTokens)}`
                  : '暂无数据'}
              </span>
            </div>
          </div>
        </div>

        <div className="exp-detail-progress" aria-hidden="true">
          {okWidth > 0 && <div className="exp-detail-progress-seg is-ok" style={{ width: `${okWidth}%` }} />}
          {failWidth > 0 && <div className="exp-detail-progress-seg is-fail" style={{ width: `${failWidth}%` }} />}
          {activeWidth > 0 && <div className="exp-detail-progress-seg is-run" style={{ width: `${activeWidth}%` }} />}
        </div>
      </section>

      <div className="exp-detail-toolbar">
        <div className="exp-detail-tabs" role="tablist" aria-label="按用例状态筛选">
          <button
            type="button"
            role="tab"
            aria-selected={effectiveFilter === 'all'}
            className={effectiveFilter === 'all' ? 'exp-detail-tab is-active' : 'exp-detail-tab'}
            onClick={() => setStatusFilter('all')}
          >
            全部 <span className="exp-detail-tab-count">{rows.length}</span>
          </button>
          {(isRunning || summary.active > 0) && (
            <button
              type="button"
              role="tab"
              aria-selected={effectiveFilter === 'active'}
              className={effectiveFilter === 'active' ? 'exp-detail-tab is-active' : 'exp-detail-tab'}
              onClick={() => setStatusFilter('active')}
            >
              执行中 <span className="exp-detail-tab-count">{summary.active}</span>
            </button>
          )}
          <button
            type="button"
            role="tab"
            aria-selected={effectiveFilter === 'failed'}
            className={`${effectiveFilter === 'failed' ? 'exp-detail-tab is-active' : 'exp-detail-tab'}${summary.failed > 0 ? ' has-fail' : ''}`}
            onClick={() => setStatusFilter('failed')}
          >
            失败 <span className="exp-detail-tab-count">{summary.failed}</span>
          </button>
          <button
            type="button"
            role="tab"
            aria-selected={effectiveFilter === 'succeeded'}
            className={effectiveFilter === 'succeeded' ? 'exp-detail-tab is-active' : 'exp-detail-tab'}
            onClick={() => setStatusFilter('succeeded')}
          >
            成功 <span className="exp-detail-tab-count">{summary.succeeded}</span>
          </button>
        </div>

        <div className="exp-detail-toolbar-right">
          {isRunning && (
            <span className="exp-detail-live" role="status">
              <span className="exp-detail-live-dot" aria-hidden="true" />
              自动刷新中
            </span>
          )}
          <div className="exp-detail-search">
            <Icon name="search" size={14} />
            <input
              type="search"
              value={query}
              onChange={e => setQuery(e.target.value)}
              placeholder="搜索用例内容或错误码…"
              aria-label="搜索用例内容或错误码"
            />
          </div>
        </div>
      </div>

      <section className="exp-detail-table-card">
        <div className="exp-detail-table-scroll">
          <table className="exp-detail-table">
            <thead>
              <tr>
                <th className="col-case">用例</th>
                <th className="col-prompt">首轮输入</th>
                <th className="col-status">状态</th>
                <th className="num col-turns">轮次</th>
                <th className="num col-input">输入 / 缓存</th>
                <th className="num col-output">输出 / 推理</th>
                <th className="num col-duration">耗时</th>
                <th className="num col-steps">步骤</th>
                <th className="num col-replay">回放</th>
              </tr>
            </thead>
            <tbody>
              {visibleRows.length === 0 ? (
                <tr>
                  <td colSpan={9} className="exp-detail-empty">
                    {dataset.isPending ? '正在加载评测用例…' : '没有匹配的用例。'}
                  </td>
                </tr>
              ) : (
                visibleRows.map(row => {
                  const p = row.progress
                  const isExpanded = expandedOrdinal === row.ordinal
                  const sessionUrl = p?.session_id ? agentSessionsPath(space, v.agent_id, p.session_id) : null
                  const failedRunId =
                    row.status === 'failed' && p?.failure_stage === 'run' && p.run_ids.length > 0
                      ? p.run_ids[p.run_ids.length - 1]
                      : null

                  return (
                    <Fragment key={row.ordinal}>
                      <tr
                        className={`exp-detail-row${isExpanded ? ' is-expanded' : ''}${row.status === 'active' ? ' is-running' : ''}`}
                        onClick={() => setExpandedOrdinal(isExpanded ? null : row.ordinal)}
                      >
                        <td className="col-case">
                          <button
                            type="button"
                            className="exp-detail-row-toggle"
                            aria-expanded={isExpanded}
                            aria-label={`${isExpanded ? '收起' : '展开'}用例 #${row.ordinal}`}
                            onClick={e => {
                              e.stopPropagation()
                              setExpandedOrdinal(isExpanded ? null : row.ordinal)
                            }}
                          >
                            <Icon name="chevron" size={13} className={isExpanded ? 'exp-detail-chevron is-open' : 'exp-detail-chevron'} />
                            <span>#{row.ordinal}</span>
                          </button>
                        </td>

                        <td className="col-prompt" title={row.preview}>
                          <div className="exp-detail-prompt">{row.preview}</div>
                        </td>

                        <td className="col-status">
                          <span className={`exp-detail-status is-${row.status}`}>
                            <span className="exp-detail-status-dot" aria-hidden="true" />
                            <span>{caseStatusLabels[row.status]}</span>
                            {p?.failure_code && <span className="exp-detail-err-tag" title={p.failure_code}>{p.failure_code}</span>}
                          </span>
                        </td>

                        <td className="num col-turns">
                          <span className={row.totalTurns === 0 ? 'exp-detail-muted' : undefined}>
                            {row.completedTurns} / {row.totalTurns || '—'}
                          </span>
                        </td>

                        <td className="num col-input">
                          {p?.input_tokens != null ? (
                            <>
                              {formatInt(p.input_tokens)}
                              {row.cacheHitRate !== null && (
                                <span className="exp-detail-sub">· {formatRate(row.cacheHitRate, 0)}</span>
                              )}
                            </>
                          ) : (
                            <span className="exp-detail-muted">—</span>
                          )}
                        </td>

                        <td className="num col-output">
                          {p?.output_tokens != null ? (
                            <>
                              {formatInt(p.output_tokens)}
                              {p.reasoning_tokens != null && p.reasoning_tokens > 0 && (
                                <span className="exp-detail-sub">/ {formatInt(p.reasoning_tokens)}</span>
                              )}
                            </>
                          ) : (
                            <span className="exp-detail-muted">—</span>
                          )}
                        </td>

                        <td className={`num col-duration${row.status === 'failed' ? ' is-err' : ''}`}>
                          {formatDurationMs(p?.duration_ms ?? null)}
                        </td>

                        <td className="num col-steps">
                          {p?.step_count != null ? formatInt(p.step_count) : <span className="exp-detail-muted">—</span>}
                        </td>

                        <td className="num col-replay" onClick={e => e.stopPropagation()}>
                          {sessionUrl ? (
                            <Link className="exp-detail-link" to={sessionUrl}>会话 ↗</Link>
                          ) : (
                            <span className="exp-detail-muted">—</span>
                          )}
                        </td>
                      </tr>

                      {isExpanded && (
                        <tr className="exp-detail-expand-row">
                          <td colSpan={9}>
                            <div className="exp-detail-expand-body">
                              {row.status === 'failed' && (
                                <div className="exp-detail-fail-banner">
                                  <span>
                                    {row.failedTurn ? `失败于第 ${row.failedTurn} 轮 · ` : ''}
                                    {p?.failure_stage && (
                                      <>
                                        阶段 <code>{failureStageLabels[p.failure_stage]}</code>
                                      </>
                                    )}
                                    {p?.failure_code && (
                                      <>
                                        {p.failure_stage ? ' · ' : ''}错误码 <code>{p.failure_code}</code>
                                      </>
                                    )}
                                  </span>
                                  {sessionUrl && failedRunId && (
                                    <Link className="exp-detail-fail-link" to={`${sessionUrl}?run=${failedRunId}`}>
                                      查看失败 Run Trace ↗
                                    </Link>
                                  )}
                                </div>
                              )}

                              {row.turns.length > 0 ? (
                                <div className="exp-detail-turns">
                                  {row.turns.map((turn, idx) => {
                                    const turnNumber = idx + 1
                                    const runId = p?.run_ids[idx]
                                    const turnState = getTurnVisualState(row, turnNumber)
                                    const { text } = turnPartsSummary(turn)
                                    const mediaParts = turn.content.filter(part => part.type !== 'text')

                                    return (
                                      <div
                                        key={idx}
                                        className={`exp-detail-turn${turnState === 'fail' ? ' is-failed' : ''}`}
                                      >
                                        <span className={`exp-detail-turn-label is-${turnState}`}>
                                          <span className="exp-detail-status-dot" aria-hidden="true" />
                                          第 {turnNumber} 轮
                                        </span>

                                        <div className="exp-detail-turn-content">
                                          {text && <div className="exp-detail-turn-text">{text}</div>}
                                          {mediaParts.length > 0 && (
                                            <div className="exp-detail-turn-media">
                                              {mediaParts.map((part, mi) => {
                                                if (part.type === 'image_url') {
                                                  const imgUrl = part.image_url.url
                                                  const label = `第 ${turnNumber} 轮图片 ${mi + 1}`
                                                  return (
                                                    <button
                                                      key={mi}
                                                      type="button"
                                                      className="exp-detail-image-thumb"
                                                      title={`点击放大查看：${imgUrl}`}
                                                      onClick={() => setLightbox({ src: imgUrl, name: label })}
                                                    >
                                                      <img src={imgUrl} alt={label} loading="lazy" />
                                                    </button>
                                                  )
                                                }
                                                return (
                                                  <a
                                                    key={mi}
                                                    className="exp-detail-media-chip"
                                                    href={part.video_url.url}
                                                    target="_blank"
                                                    rel="noreferrer"
                                                  >
                                                    视频附件 ↗
                                                  </a>
                                                )
                                              })}
                                            </div>
                                          )}
                                          {!text && mediaParts.length === 0 && (
                                            <div className="exp-detail-turn-text exp-detail-muted">（空输入）</div>
                                          )}
                                        </div>

                                        {runId && sessionUrl ? (
                                          <Link
                                            className={`exp-detail-turn-action${turnState === 'fail' ? ' is-failed' : ''}`}
                                            to={`${sessionUrl}?run=${runId}`}
                                          >
                                            Run Trace ↗
                                          </Link>
                                        ) : (
                                          <span className="exp-detail-turn-action is-pending">
                                            {turnState === 'run' ? '执行中' : '未执行'}
                                          </span>
                                        )}
                                      </div>
                                    )
                                  })}
                                </div>
                              ) : (
                                <p className="muted" style={{ margin: 0 }}>
                                  {dataset.isPending ? '正在加载用例输入…' : '暂无用例输入内容。'}
                                </p>
                              )}
                            </div>
                          </td>
                        </tr>
                      )}
                    </Fragment>
                  )
                })
              )}
            </tbody>
          </table>
        </div>
      </section>

      <div className="exp-detail-footnote">
        <span>点击任意行可展开查看完整多轮输入与每轮 Run Trace；耗时为首轮受理到最后一轮收尾的跨度。</span>
        <span>
          显示 {visibleRows.length} / {rows.length} 条用例
        </span>
      </div>

      {lightbox && (
        <div
          className="exp-detail-lightbox"
          role="dialog"
          aria-modal="true"
          aria-label={lightbox.name}
          onClick={() => setLightbox(null)}
        >
          <div className="exp-detail-lightbox-body" onClick={event => event.stopPropagation()}>
            <div className="exp-detail-lightbox-bar">
              <span title={lightbox.src}>{lightbox.name}</span>
              <div className="exp-detail-lightbox-actions">
                <a className="icon-link" href={lightbox.src} target="_blank" rel="noreferrer">在新标签页打开 ↗</a>
                <button type="button" className="ghost icon-only" aria-label="关闭预览" onClick={() => setLightbox(null)}>
                  <Icon name="close" size={16} />
                </button>
              </div>
            </div>
            <img src={lightbox.src} alt={lightbox.name} />
          </div>
        </div>
      )}
    </section>
  )
}
