import { lazy, Suspense, useEffect, useId, useRef, useState, type ReactNode } from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Icon } from '../../components/Icon'
import { APIError, request, type Schema } from '../../lib/api'
import {
  getScheduleState,
  getWatcherState,
  getWebhookState,
  partitionCompanionPlans,
  type CompanionSchedule,
  type CompanionWatcher,
  type CompanionWebhook,
} from './companionPlan'

type WorkspaceScope = { space: string; sessionID: string }
type Episode = Schema['EpisodeView']
type CompanionPolicy = Schema['CompanionPolicy']
type CompanionWatchersSnapshot = Schema['CompanionWatchersSnapshot']

const SafeMarkdown = lazy(() => import('../debug/SafeMarkdown'))
const Trace = lazy(() => import('../debug/Trace'))

const episodeStatusLabels: Record<string, string> = {
  queued: '排队中',
  running: '运行中',
  waiting_input: '等待回复',
  succeeded: '已完成',
  failed: '失败',
  cancelled: '已取消',
}
const dispositionLabels: Record<string, string> = {
  delivered: '已推送主会话',
  digest: '已攒入简报',
  silent: '静默巡检',
}
const scheduleKindLabels: Record<string, string> = {
  once: '一次性',
  cron: '定时',
  consolidation: '夜间整固',
}
const scheduleLastStatusLabels: Record<string, string> = {
  succeeded: '成功',
  failed: '失败',
  running: '执行中',
  circuit_tripped: '已熔断',
  skipped_overlap: '上次未结束跳过',
  skipped_paused: '暂停跳过',
  skipped_budget_runs: '次数预算达上限',
  skipped_budget_tokens: 'Token预算达上限',
  skipped_idle: '无新对话跳过',
  permission_revoked: '权限已撤销',
}
const isEpisodeActive = (status: string) => status === 'queued' || status === 'running' || status === 'waiting_input'

function formatCompactTokens(n: number): string {
  if (n >= 1_000_000) return `${(n / 1_000_000).toFixed(1)}M`
  if (n >= 1000) return `${(n / 1000).toFixed(1)}K`
  return String(n)
}

function formatScheduleTime(iso?: string): string {
  if (!iso) return '—'
  const date = new Date(iso)
  if (Number.isNaN(date.getTime())) return iso
  return date.toLocaleString('zh-CN', { month: '2-digit', day: '2-digit', hour: '2-digit', minute: '2-digit', hour12: false })
}

function formatEpisodeDuration(startedAt?: string, finishedAt?: string): string {
  if (!startedAt || !finishedAt) return ''
  const start = Date.parse(startedAt)
  const end = Date.parse(finishedAt)
  if (Number.isNaN(start) || Number.isNaN(end) || end < start) return ''
  const totalSec = Math.max(1, Math.round((end - start) / 1000))
  if (totalSec < 60) return `${totalSec}s`
  const min = Math.floor(totalSec / 60)
  const sec = totalSec % 60
  if (min < 60) return sec > 0 ? `${min}m${sec}s` : `${min}m`
  const hr = Math.floor(min / 60)
  const remMin = min % 60
  return remMin > 0 ? `${hr}h${remMin}m` : `${hr}h`
}

function getEpisodeDotState(status: string): 'enabled' | 'running' | 'waiting' | 'tripped' | 'completed' {
  switch (status) {
    case 'succeeded': return 'enabled'
    case 'running':
    case 'queued': return 'running'
    case 'waiting_input': return 'waiting'
    case 'failed': return 'tripped'
    default: return 'completed'
  }
}

const workspaceDownloadURL = ({ space, sessionID }: WorkspaceScope) =>
  `/api/v1/spaces/${encodeURIComponent(space)}/sessions/${encodeURIComponent(sessionID)}/workspace/download`

function useEntry({ space, sessionID }: WorkspaceScope, path: string, enabled: boolean) {
  return useQuery({
    queryKey: ['private', space, sessionID, 'workspace-files', path],
    queryFn: ({ signal }) => request<Schema['WorkspaceEntryView']>(
      `/spaces/${space}/sessions/${sessionID}/workspace/files?${new URLSearchParams({ path })}`, 'GET', undefined, signal),
    enabled,
    refetchOnWindowFocus: false,
    retry: false,
  })
}

function WorkspaceDirectory({ scope, path, visible, expanded, toggle, selected, select }: {
  scope: WorkspaceScope; path: string; visible: boolean; expanded: Set<string>; toggle: (path: string) => void
  selected: string; select: (path: string, trigger: HTMLButtonElement) => void
}) {
  const query = useEntry(scope, path, visible)
  if (query.isError) return <p role="alert">{query.error.message}</p>
  if (query.isPending) return <p role="status">正在读取…</p>
  if (!query.data.directory || !query.data.entries.length) return <p className="muted">暂无文件</p>
  return <ul className="workspace-dir-list">{query.data.entries.map(entry => {
    const childPath = path === '.' ? entry.name : `${path}/${entry.name}`
    const open = expanded.has(childPath)
    return <li key={childPath}>
      <button type="button" title={entry.name} aria-expanded={entry.directory ? open : undefined}
        aria-current={selected === childPath ? 'true' : undefined}
        onClick={event => entry.directory ? toggle(childPath) : select(childPath, event.currentTarget)}>
        {entry.directory
          ? <Icon name="chevron" size={12} className="directory-chevron" />
          : <span className="directory-chevron-spacer" aria-hidden="true" />}
        <Icon name={entry.directory ? 'folder' : 'file'} size={15} className={entry.directory ? 'workspace-node-icon is-folder' : 'workspace-node-icon is-file'} />
        <span className="workspace-node-name">{entry.name}</span>
      </button>
      {entry.directory && open && <WorkspaceDirectory scope={scope} path={childPath} visible={visible} expanded={expanded}
        toggle={toggle} selected={selected} select={select} />}
    </li>
  })}</ul>
}

function WorkspacePreview({ scope, path, hidden, close }: { scope: WorkspaceScope; path: string; hidden: boolean; close: () => void }) {
  const query = useEntry(scope, path, !hidden)
  const [showSource, setShowSource] = useState(false)
  const closeButton = useRef<HTMLButtonElement>(null)
  useEffect(() => { closeButton.current?.focus({ preventScroll: true }) }, [])
  const downloadURL = workspaceDownloadURL(scope)
  let markdown = false
  let body: ReactNode
  if (query.isError) {
    body = <p role="alert">{query.error instanceof APIError && query.error.status === 404 ? '此文件已不存在。' : query.error.message}</p>
  } else if (query.isPending) {
    body = <p role="status">正在读取文件…</p>
  } else if (query.data.directory) {
    body = <p role="status">该路径已变为目录。</p>
  } else if (query.data.status) {
    body = <div className="workspace-unpreviewable">
      <p role="status">{query.data.status === 'too_large' ? '文件超过在线预览大小限制，可打包下载整个工作区查看。' : '此文件为二进制格式，暂不支持在线预览，可打包下载整个工作区查看。'}</p>
      <a className="workspace-download-link" href={downloadURL} download aria-label="下载工作区">
        <Icon name="download" size={14} />下载工作区 (.zip)
      </a>
    </div>
  } else {
    markdown = /\.md$/i.test(path)
    const text = query.data.text
    body = markdown && !showSource && text
      ? <Suspense fallback={<p role="status">正在渲染 Markdown…</p>}><SafeMarkdown text={text} showSource={false} /></Suspense>
      : <pre>{text || '（空文件）'}</pre>
  }
  return <section className="workspace-preview" aria-label="只读文件预览" hidden={hidden} onKeyDown={event => {
    if (event.key === 'Escape') { event.stopPropagation(); close() }
  }}>
    <header>
      <strong title={path}><Icon name="file" />{path}</strong>
      <div className="workspace-preview-actions">
        {markdown && <button type="button" className="secondary" onClick={() => setShowSource(value => !value)}>
          <Icon name={showSource ? 'file' : 'code'} />{showSource ? '渲染展示' : '查看原文'}
        </button>}
        <button ref={closeButton} type="button" className="icon-button" aria-label="关闭预览" title="关闭预览" onClick={close}>
          <Icon name="close" />
        </button>
      </div>
    </header>
    <div className="workspace-pane-body">{body}</div>
  </section>
}

const compactWorkspace = '(max-width: 760px)'

export function WorkspaceFiles({ space, sessionID, isCompanion = false, children }: WorkspaceScope & { isCompanion?: boolean; children: (workspaceToggle: ReactNode) => ReactNode }) {
  const treeID = useId()
  const [compact, setCompact] = useState(() => window.matchMedia(compactWorkspace).matches)
  const [visibility, setVisibility] = useState<boolean>()
  const open = visibility ?? !compact
  const label = open ? '收起侧栏' : '展开侧栏'
  useEffect(() => {
    const media = window.matchMedia(compactWorkspace)
    const changed = (event: MediaQueryListEvent) => setCompact(event.matches)
    media.addEventListener('change', changed)
    return () => media.removeEventListener('change', changed)
  }, [])
  return <div className="session-file-layout">
    {children(<button type="button" className="icon-button workspace-toggle" aria-label={label} title={label}
      aria-controls={treeID} aria-expanded={open} onClick={() => setVisibility(!open)}><Icon name="panel" size={20} /></button>)}
    <WorkspacePanes key={`${space}/${sessionID}`} scope={{ space, sessionID }} isCompanion={isCompanion} id={treeID} open={open} />
  </div>
}

function EpisodeTraceModal({ space, episode, onClose }: { space: string; episode: Episode; onClose: () => void }) {
  const dialog = useRef<HTMLDialogElement>(null)
  const epSession = useQuery({
    queryKey: ['private', space, episode.session_id, 'session'],
    queryFn: ({ signal }) => request<Schema['RuntimeSession']>(`/spaces/${space}/sessions/${episode.session_id}`, 'GET', undefined, signal),
  })
  const epRun = useQuery({
    queryKey: ['private', space, episode.session_id, 'run', episode.run_id],
    queryFn: ({ signal }) => request<Schema['RuntimeRun']>(`/spaces/${space}/runs/${episode.run_id}`, 'GET', undefined, signal),
  })
  useEffect(() => {
    const node = dialog.current
    node?.showModal()
    return () => node?.close()
  }, [])
  return <dialog className="run-details-dialog run-details-drawer" ref={dialog} aria-label="后台任务执行详情"
    onCancel={event => { event.preventDefault(); onClose() }}
    onClick={event => {
      if (event.target === event.currentTarget) {
        const rect = event.currentTarget.getBoundingClientRect()
        if (event.clientX < rect.left || event.clientX > rect.right || event.clientY < rect.top || event.clientY > rect.bottom) {
          onClose()
        }
      }
    }}>
    <div className="run-drawer-body">
      {epRun.isPending ? <p className="session-loading" role="status">正在载入 Trace…</p>
        : epRun.error ? <p className="session-loading" role="alert">{epRun.error.message}</p>
        : <Suspense fallback={<p className="session-loading" role="status">正在载入 Trace…</p>}>
          <Trace key={episode.run_id} space={space} sessionID={episode.session_id} session={epSession.data}
            runs={epRun.data ? [epRun.data] : []} focusedRunID={episode.run_id} onClose={onClose} />
        </Suspense>}
    </div>
  </dialog>
}

function EpisodesList({ scope, isCompanion }: { scope: WorkspaceScope; isCompanion: boolean }) {
  const client = useQueryClient()
  const [expandedID, setExpandedID] = useState('')
  const [inspecting, setInspecting] = useState<Episode | null>(null)
  const episodes = useQuery({
    queryKey: ['private', scope.space, scope.sessionID, 'episodes'],
    queryFn: ({ signal }) => request<Schema['EpisodeList']>(`/spaces/${scope.space}/sessions/${scope.sessionID}/episodes?limit=20`, 'GET', undefined, signal),
    enabled: !!scope.sessionID,
    refetchIntervalInBackground: false,
    refetchInterval: q => {
      if (q.state.error) return false
      const list = q.state.data?.items ?? []
      if (list.some(item => isEpisodeActive(item.status))) return 3000
      return isCompanion ? 3000 : false
    },
  })
  const cancelEpisode = useMutation({
    mutationFn: (runID: string) => request(`/spaces/${scope.space}/runs/${runID}/cancel`, 'POST'),
    onSuccess: () => {
      void client.invalidateQueries({ queryKey: ['private', scope.space, scope.sessionID, 'episodes'] })
    },
  })
  if (!scope.sessionID) return <p className="muted">会话开始后可查看后台任务。</p>
  if (episodes.isError) return <p role="alert">{episodes.error.message}</p>
  if (episodes.isPending) return <p role="status">正在读取后台任务…</p>
  const items = episodes.data?.items ?? []
  if (items.length === 0) return <p className="muted plan-empty-hint">暂无后台任务</p>
  const toggle = (runID: string) => setExpandedID(cur => (cur === runID ? '' : runID))
  return <>
    <ul className="plan-list">
      {items.map(item => {
        const expanded = expandedID === item.run_id
        const title = item.title || item.run_id
        const statusLabel = episodeStatusLabels[item.status] ?? item.status
        const dispositionLabel = item.delivery_disposition
          ? (dispositionLabels[item.delivery_disposition] ?? item.delivery_disposition)
          : ''
        const dotState = getEpisodeDotState(item.status)
        const rightMeta = item.status === 'succeeded'
          ? formatScheduleTime(item.finished_at || item.updated_at || item.created_at)
          : statusLabel
        const metaState = item.status === 'succeeded' ? undefined : dotState
        const duration = formatEpisodeDuration(item.started_at, item.finished_at)
        const tooltip = [title, statusLabel, dispositionLabel].filter(Boolean).join(' · ')
        return <li key={item.run_id} className="plan-item">
          <button
            type="button"
            className={`plan-row episode-row${expanded ? ' is-expanded' : ''}${item.status === 'cancelled' ? ' is-dim' : ''}`}
            aria-expanded={expanded}
            title={tooltip}
            onClick={() => toggle(item.run_id)}
          >
            <span className="plan-dot" data-state={dotState} aria-hidden="true" />
            <span className="plan-row-name">{title}</span>
            <span className="plan-row-meta" data-state={metaState}>{rightMeta}</span>
          </button>
          {expanded && (
            <div className="plan-detail">
              <div className="plan-detail-line">
                <span className={item.status === 'failed' ? 'plan-detail-err' : undefined}>{statusLabel}</span>
                {dispositionLabel && <>
                  <span>·</span>
                  <span className={
                    item.delivery_disposition === 'delivered' ? 'plan-detail-accent'
                      : item.delivery_disposition === 'digest' ? 'plan-detail-warn'
                        : undefined
                  }>{dispositionLabel}</span>
                </>}
                {item.schedule_name && <>
                  <span>·</span>
                  <span title={`定时计划：${item.schedule_name}`}>定时：{item.schedule_name}</span>
                </>}
              </div>
              <div className="plan-detail-line">
                <span>{formatScheduleTime(item.started_at || item.created_at)}</span>
                {duration && <>
                  <span>·</span>
                  <span>耗时 {duration}</span>
                </>}
              </div>
              {item.error && <div className="plan-detail-line plan-detail-err">{item.error}</div>}
              <div className="episode-detail-actions">
                <button type="button" className="text-link episode-action-btn" onClick={() => setInspecting(item)}>
                  <Icon name="activity" size={12} />查看过程
                </button>
                {isEpisodeActive(item.status) && <button type="button" className="text-link episode-action-btn episode-cancel"
                  disabled={cancelEpisode.isPending} onClick={() => cancelEpisode.mutate(item.run_id)}>
                  <Icon name="stop" size={11} />取消
                </button>}
              </div>
            </div>
          )}
        </li>
      })}
    </ul>
    {inspecting && <EpisodeTraceModal space={scope.space} episode={inspecting} onClose={() => setInspecting(null)} />}
  </>
}

type KnowledgeFileName = 'MEMORY.md' | 'KNOWLEDGE.md'
const knowledgeFiles: KnowledgeFileName[] = ['MEMORY.md', 'KNOWLEDGE.md']

function useKnowledgeFile({ space, sessionID }: WorkspaceScope, file: KnowledgeFileName, enabled: boolean) {
  return useQuery({
    queryKey: ['private', space, sessionID, 'knowledge', file],
    queryFn: ({ signal }) => request<Schema['KnowledgeFileView']>(
      `/spaces/${space}/sessions/${sessionID}/knowledge/${encodeURIComponent(file)}`, 'GET', undefined, signal),
    enabled: enabled && !!sessionID,
    refetchOnWindowFocus: false,
    retry: false,
  })
}

function formatKnowledgeBytes(size: number): string {
  if (size < 1024) return `${size} B`
  return `${(size / 1024).toFixed(1)} KB`
}

function KnowledgeDirectory({ scope, visible, selected, select }: {
  scope: WorkspaceScope; visible: boolean; selected: KnowledgeFileName | ''; select: (name: KnowledgeFileName, trigger: HTMLButtonElement) => void
}) {
  const memory = useKnowledgeFile(scope, 'MEMORY.md', visible)
  const notes = useKnowledgeFile(scope, 'KNOWLEDGE.md', visible)
  const queries: Record<KnowledgeFileName, typeof memory> = {
    'MEMORY.md': memory,
    'KNOWLEDGE.md': notes,
  }
  return <ul className="workspace-dir-list">{knowledgeFiles.map(name => {
    const q = queries[name]
    const meta = q.isPending ? '…'
      : q.isError ? '错误'
      : q.data?.exists && q.data.content.trim() ? formatKnowledgeBytes(q.data.size)
      : '空'
    return <li key={name}>
      <button type="button" title={`$MASS_KNOWLEDGE_DIR/${name}`}
        aria-current={selected === name ? 'true' : undefined}
        onClick={event => select(name, event.currentTarget)}>
        <span className="directory-chevron-spacer" aria-hidden="true" />
        <Icon name="file" size={15} className="workspace-node-icon is-file" />
        <span className="workspace-node-name">{name}</span>
        <span className="knowledge-node-meta">{meta}</span>
      </button>
    </li>
  })}</ul>
}

function KnowledgePreview({ scope, file, hidden, close }: { scope: WorkspaceScope; file: KnowledgeFileName; hidden: boolean; close: () => void }) {
  const query = useKnowledgeFile(scope, file, !hidden)
  const [showSource, setShowSource] = useState(false)
  const closeButton = useRef<HTMLButtonElement>(null)
  useEffect(() => { closeButton.current?.focus({ preventScroll: true }) }, [])
  let body: ReactNode
  if (query.isError) {
    body = <p role="alert">{query.error.message}</p>
  } else if (query.isPending) {
    body = <p role="status">正在读取文件…</p>
  } else if (!query.data.exists || !query.data.content.trim()) {
    body = <p className="muted">
      {file === 'MEMORY.md'
        ? '暂未记录核心记忆。在对话中告知偏好或规则，Agent 会自动整理写入。'
        : '暂未沉淀共享知识。'}
    </p>
  } else {
    const text = query.data.content
    body = !showSource
      ? <Suspense fallback={<p role="status">正在渲染 Markdown…</p>}><SafeMarkdown text={text} showSource={false} /></Suspense>
      : <pre>{text}</pre>
  }
  const hasContent = Boolean(query.data?.exists && query.data.content.trim())
  return <section className="workspace-preview" aria-label="只读记忆与知识预览" hidden={hidden} onKeyDown={event => {
    if (event.key === 'Escape') { event.stopPropagation(); close() }
  }}>
    <header>
      <strong title={`$MASS_KNOWLEDGE_DIR/${file}`}><Icon name="file" />{file}</strong>
      <div className="workspace-preview-actions">
        {hasContent && <button type="button" className="secondary" onClick={() => setShowSource(value => !value)}>
          <Icon name={showSource ? 'file' : 'code'} />{showSource ? '渲染展示' : '查看原文'}
        </button>}
        <button type="button" className="icon-button" aria-label="刷新" title="刷新"
          disabled={query.isFetching} onClick={() => void query.refetch()}>
          <Icon name="refresh" size={14} />
        </button>
        <button ref={closeButton} type="button" className="icon-button" aria-label="关闭预览" title="关闭预览" onClick={close}>
          <Icon name="close" />
        </button>
      </div>
    </header>
    <div className="workspace-pane-body">{body}</div>
  </section>
}

function CompanionStatusBar({ scope }: { scope: WorkspaceScope }) {
  const client = useQueryClient()
  const policyQuery = useQuery({
    queryKey: ['private', scope.space, scope.sessionID, 'companion-policy'],
    queryFn: ({ signal }) => request<CompanionPolicy>(
      `/spaces/${scope.space}/sessions/${scope.sessionID}/companion/policy`, 'GET', undefined, signal),
    enabled: !!scope.sessionID,
    refetchOnWindowFocus: false,
    refetchIntervalInBackground: false,
    refetchInterval: 15000,
    retry: false,
  })
  const togglePause = useMutation({
    mutationFn: (paused: boolean) => request<CompanionPolicy>(
      `/spaces/${scope.space}/sessions/${scope.sessionID}/companion/policy`, 'PATCH', { paused }),
    onSuccess: updated => {
      client.setQueryData(['private', scope.space, scope.sessionID, 'companion-policy'], updated)
    },
  })
  if (policyQuery.isError || !policyQuery.data) return null
  const p = policyQuery.data
  const runRatio = p.max_daily_ambient_runs > 0 ? Math.min(100, Math.round((p.used_daily_runs / p.max_daily_ambient_runs) * 100)) : 0
  const tokenRatio = p.max_daily_ambient_tokens > 0 ? Math.min(100, Math.round((p.used_daily_tokens / p.max_daily_ambient_tokens) * 100)) : 0
  const barRatio = Math.max(runRatio, tokenRatio)
  return <div className="companion-status-bar" data-paused={p.paused ? 'true' : 'false'}>
    <div className="companion-status-row">
      <span className="companion-status-label">
        <span className="companion-status-dot" aria-hidden="true" />
        <span>主动注意力</span>
        <span className="companion-status-text">{p.paused ? '已暂停' : '运行中'}</span>
      </span>
      <button type="button" role="switch" className="companion-switch"
        aria-checked={!p.paused}
        aria-label={p.paused ? '开启主动注意力' : '暂停主动注意力'}
        title={p.paused ? '点击开启后台主动注意力' : '点击暂停后台主动注意力'}
        disabled={togglePause.isPending}
        onClick={() => togglePause.mutate(!p.paused)}>
        <span className="companion-switch-thumb" aria-hidden="true" />
      </button>
    </div>
    <div className="companion-budget-row" title={`统计自然日 ${p.budget_day} (${p.timezone})`}>
      <span>次数 {p.used_daily_runs}/{p.max_daily_ambient_runs}</span>
      <span>Token {formatCompactTokens(p.used_daily_tokens)}/{formatCompactTokens(p.max_daily_ambient_tokens)}</span>
    </div>
    <div className="companion-budget-track" aria-hidden="true">
      <span className="companion-budget-fill" style={{ width: `${barRatio}%` }} />
    </div>
  </div>
}

function formatWatcherCondition(w: CompanionWatcher): string {
  const op = w.config.operator
  const path = w.config.extract_path ? `${w.config.extract_path} ` : ''
  if (w.config.threshold !== undefined && w.config.threshold !== null) {
    return `${path}${op} ${w.config.threshold}`
  }
  if (w.config.target_value) {
    return `${path}${op} ${w.config.target_value}`
  }
  return `${path}${op}`
}

function PlanScheduleRow({
  item,
  expanded,
  onToggle,
  expired = false,
}: {
  item: CompanionSchedule
  expanded: boolean
  onToggle: () => void
  expired?: boolean
}) {
  const st = getScheduleState(item)
  const rightMeta = expired
    ? st.label
    : st.key === 'enabled'
      ? formatScheduleTime(item.next_fire_at)
      : st.label
  const lastStatusText = item.last_status ? (scheduleLastStatusLabels[item.last_status] ?? item.last_status) : ''
  const tooltip = `${item.name} · ${scheduleKindLabels[item.kind] ?? item.kind} (${item.spec})`
  return <li className="plan-item">
    <button
      type="button"
      className={`plan-row${expanded ? ' is-expanded' : ''}${st.key === 'disabled' ? ' is-dim' : ''}`}
      aria-expanded={expanded}
      title={tooltip}
      onClick={onToggle}
    >
      <span className="plan-dot" data-state={st.key} aria-hidden="true" />
      <span className="plan-row-name">{item.name}</span>
      <span className="plan-row-meta" data-state={expired || st.key === 'tripped' ? st.key : undefined}>{rightMeta}</span>
    </button>
    {expanded && (
      <div className="plan-detail">
        <div className="plan-detail-line">
          <span>{scheduleKindLabels[item.kind] ?? item.kind}</span>
          <span>·</span>
          <code className="plan-detail-code">{item.spec}</code>
          {item.consume_digest && <span className="plan-detail-accent">· 汇总简报</span>}
        </div>
        {(lastStatusText || item.last_fired_at || expired) && (
          <div className="plan-detail-line">
            {lastStatusText && <span className={st.key === 'tripped' ? 'plan-detail-err' : undefined}>最近：{lastStatusText}</span>}
            {item.last_fired_at && <span>{lastStatusText ? '· ' : ''}上次：{formatScheduleTime(item.last_fired_at)}</span>}
            {!lastStatusText && !item.last_fired_at && <span>状态：{st.label}</span>}
          </div>
        )}
      </div>
    )}
  </li>
}

function PlanWatcherRow({
  item,
  expanded,
  onToggle,
  expired = false,
}: {
  item: CompanionWatcher
  expanded: boolean
  onToggle: () => void
  expired?: boolean
}) {
  const st = getWatcherState(item)
  const condition = formatWatcherCondition(item)
  const rightMeta = expired ? st.label : `每 ${item.interval_seconds}s`
  return <li className="plan-item">
    <button
      type="button"
      className={`plan-row${expanded ? ' is-expanded' : ''}${st.key === 'disabled' ? ' is-dim' : ''}`}
      aria-expanded={expanded}
      title={`${item.name} · HTTP 探针 (${condition})`}
      onClick={onToggle}
    >
      <span className="plan-dot" data-state={st.key} aria-hidden="true" />
      <span className="plan-row-name">{item.name}</span>
      <span className="plan-row-meta" data-state={expired || st.key === 'tripped' ? st.key : undefined}>{rightMeta}</span>
    </button>
    {expanded && (
      <div className="plan-detail">
        <div className="plan-detail-line">
          <span>HTTP 探针</span>
          <span>·</span>
          <code className="plan-detail-code">每 {item.interval_seconds}s</code>
          <span>·</span>
          <code className="plan-detail-code" title={condition}>{condition}</code>
        </div>
        <div className="plan-detail-line">
          <span>检查：{formatScheduleTime(item.last_checked_at)}</span>
          <span>·</span>
          <span>触发：{formatScheduleTime(item.last_triggered_at)}</span>
        </div>
      </div>
    )}
  </li>
}

function PlanWebhookRow({
  item,
  expanded,
  onToggle,
  copied,
  onCopy,
  expired = false,
}: {
  item: CompanionWebhook
  expanded: boolean
  onToggle: () => void
  copied: boolean
  onCopy: () => void
  expired?: boolean
}) {
  const st = getWebhookState(item)
  const rightMeta = expired
    ? st.label
    : item.pending_count > 0
      ? `待合批 ${item.pending_count}`
      : 'Webhook'
  return <li className="plan-item">
    <button
      type="button"
      className={`plan-row${expanded ? ' is-expanded' : ''}${st.key === 'disabled' ? ' is-dim' : ''}`}
      aria-expanded={expanded}
      title={`${item.name} · Webhook (防抖 ${item.debounce_seconds}s)`}
      onClick={onToggle}
    >
      <span className="plan-dot" data-state={st.key} aria-hidden="true" />
      <span className="plan-row-name">{item.name}</span>
      <span className="plan-row-meta" data-state={expired ? st.key : undefined}>{rightMeta}</span>
    </button>
    {expanded && (
      <div className="plan-detail">
        <div className="plan-detail-line">
          <span className="plan-detail-accent">Webhook</span>
          <span>·</span>
          <code className="plan-detail-code">防抖 {item.debounce_seconds}s</code>
          {item.pending_count > 0 && <span>· 待合批 {item.pending_count}</span>}
        </div>
        {item.endpoint_template && (
          <div className="webhook-endpoint-row">
            <code className="webhook-endpoint-url" title={item.endpoint_template}>{item.endpoint_template}</code>
            <button
              type="button"
              className="icon-button webhook-copy-btn"
              aria-label={`复制 ${item.name} 地址模板`}
              title={copied ? '已复制模板' : '复制地址模板'}
              onClick={onCopy}
            >
              <Icon name={copied ? 'check' : 'copy'} size={12} />
            </button>
          </div>
        )}
      </div>
    )}
  </li>
}

function ExpiredPlansDialog({
  schedules,
  watchers,
  webhooks,
  copiedWebhookID,
  onCopyWebhook,
  onClose,
}: {
  schedules: CompanionSchedule[]
  watchers: CompanionWatcher[]
  webhooks: CompanionWebhook[]
  copiedWebhookID: string
  onCopyWebhook: (wh: CompanionWebhook) => void
  onClose: () => void
}) {
  const dialog = useRef<HTMLDialogElement>(null)
  const [expandedID, setExpandedID] = useState('')
  useEffect(() => {
    const node = dialog.current
    node?.showModal()
    return () => node?.close()
  }, [])
  const toggle = (key: string) => setExpandedID(cur => (cur === key ? '' : key))
  const total = schedules.length + watchers.length + webhooks.length
  return <dialog
    className="workspace-form-dialog plan-expired-dialog"
    ref={dialog}
    aria-label="已过期的计划与探针"
    onCancel={event => { event.preventDefault(); onClose() }}
    onClick={event => {
      if (event.target === event.currentTarget) {
        const rect = event.currentTarget.getBoundingClientRect()
        if (event.clientX < rect.left || event.clientX > rect.right || event.clientY < rect.top || event.clientY > rect.bottom) {
          onClose()
        }
      }
    }}
  >
    <header className="plan-expired-dialog-head">
      <div className="plan-expired-dialog-title">
        <h2>已过期</h2>
        <span className="plan-expired-dialog-sub">共 {total} 项 · 点击条目查看详情</span>
      </div>
      <button type="button" className="icon-button" aria-label="关闭" title="关闭" onClick={onClose}>
        <Icon name="close" size={16} />
      </button>
    </header>
    <div className="plan-expired-dialog-body">
      {schedules.length > 0 && (
        <section className="companion-plan-section" aria-label="已完成或失效的计划">
          <div className="companion-plan-section-head">
            <span>已完成 / 失效计划</span>
            <span className="companion-plan-section-count">{schedules.length}</span>
          </div>
          <ul className="plan-list">
            {schedules.map(item => (
              <PlanScheduleRow
                key={item.id}
                item={item}
                expired
                expanded={expandedID === `s:${item.id}`}
                onToggle={() => toggle(`s:${item.id}`)}
              />
            ))}
          </ul>
        </section>
      )}
      {(watchers.length > 0 || webhooks.length > 0) && (
        <section className="companion-plan-section" aria-label="失效探针与 Webhook">
          <div className="companion-plan-section-head">
            <span>失效探针与 Webhook</span>
            <span className="companion-plan-section-count">{watchers.length + webhooks.length}</span>
          </div>
          <ul className="plan-list">
            {watchers.map(w => (
              <PlanWatcherRow
                key={`w-${w.id}`}
                item={w}
                expired
                expanded={expandedID === `w:${w.id}`}
                onToggle={() => toggle(`w:${w.id}`)}
              />
            ))}
            {webhooks.map(wh => (
              <PlanWebhookRow
                key={`wh-${wh.id}`}
                item={wh}
                expired
                expanded={expandedID === `wh:${wh.id}`}
                onToggle={() => toggle(`wh:${wh.id}`)}
                copied={copiedWebhookID === wh.id}
                onCopy={() => onCopyWebhook(wh)}
              />
            ))}
          </ul>
        </section>
      )}
    </div>
  </dialog>
}

function SchedulesList({ scope, visible }: { scope: WorkspaceScope; visible: boolean }) {
  const [copiedWebhookID, setCopiedWebhookID] = useState('')
  const [expandedID, setExpandedID] = useState('')
  const [expiredOpen, setExpiredOpen] = useState(false)
  const query = useQuery({
    queryKey: ['private', scope.space, scope.sessionID, 'companion-schedules'],
    queryFn: ({ signal }) => request<Schema['CompanionScheduleList']>(
      `/spaces/${scope.space}/sessions/${scope.sessionID}/companion/schedules`, 'GET', undefined, signal),
    enabled: visible && !!scope.sessionID,
    refetchOnWindowFocus: false,
    refetchIntervalInBackground: false,
    refetchInterval: 15000,
    retry: false,
  })
  const watchersQuery = useQuery({
    queryKey: ['private', scope.space, scope.sessionID, 'companion-watchers'],
    queryFn: ({ signal }) => request<CompanionWatchersSnapshot>(
      `/spaces/${scope.space}/sessions/${scope.sessionID}/companion/watchers`, 'GET', undefined, signal),
    enabled: visible && !!scope.sessionID,
    refetchOnWindowFocus: false,
    refetchIntervalInBackground: false,
    refetchInterval: 15000,
    retry: false,
  })
  if (!scope.sessionID) return <p className="muted">会话开始后可查看计划与探针。</p>
  if (query.isError) return <p role="alert">{query.error.message}</p>
  if (query.isPending) return <p role="status">正在读取计划与探针…</p>
  const items: CompanionSchedule[] = query.data?.items ?? []
  const watchers: CompanionWatcher[] = watchersQuery.data?.watchers ?? []
  const webhooks: CompanionWebhook[] = watchersQuery.data?.webhooks ?? []

  const {
    activeSchedules,
    expiredSchedules,
    activeWatchers,
    expiredWatchers,
    activeWebhooks,
    expiredWebhooks,
    expiredCount,
  } = partitionCompanionPlans(items, watchers, webhooks)

  const toggle = (key: string) => setExpandedID(cur => (cur === key ? '' : key))

  const copyWebhookEndpoint = (wh: CompanionWebhook) => {
    if (!wh.endpoint_template || !navigator.clipboard?.writeText) return
    void navigator.clipboard.writeText(wh.endpoint_template).then(() => {
      setCopiedWebhookID(wh.id)
      window.setTimeout(() => setCopiedWebhookID(cur => (cur === wh.id ? '' : cur)), 2000)
    }).catch(() => undefined)
  }

  return <>
    <div className="companion-plan-sections">
      <section className="companion-plan-section" aria-label="定时计划">
        <div className="companion-plan-section-head">
          <span>定时计划</span>
          <span className="companion-plan-section-count">{activeSchedules.length}</span>
        </div>
        {activeSchedules.length === 0
          ? <p className="muted plan-empty-hint">{expiredSchedules.length > 0
            ? '暂无进行中的定时计划。'
            : '暂无定时计划。可直接在对话中让 Agent 创建提醒或周期任务。'}</p>
          : <ul className="plan-list">
            {activeSchedules.map(item => (
              <PlanScheduleRow
                key={item.id}
                item={item}
                expanded={expandedID === `s:${item.id}`}
                onToggle={() => toggle(`s:${item.id}`)}
              />
            ))}
          </ul>}
      </section>

      <section className="companion-plan-section" aria-label="主动探针与 Webhook">
        <div className="companion-plan-section-head">
          <span>主动探针与 Webhook</span>
          <span className="companion-plan-section-count">{activeWatchers.length + activeWebhooks.length}</span>
        </div>
        {watchersQuery.isError && <p role="alert">{watchersQuery.error.message}</p>}
        {!watchersQuery.isError && activeWatchers.length === 0 && activeWebhooks.length === 0 && (
          <p className="muted plan-empty-hint">{expiredWatchers.length + expiredWebhooks.length > 0
            ? '暂无生效中的探针或 Webhook。'
            : '暂无探针或 Webhook。可在对话中让 Agent 监控外部接口或生成 Webhook 接收地址。'}</p>
        )}
        {(activeWatchers.length > 0 || activeWebhooks.length > 0) && (
          <ul className="plan-list">
            {activeWatchers.map(w => (
              <PlanWatcherRow
                key={`w-${w.id}`}
                item={w}
                expanded={expandedID === `w:${w.id}`}
                onToggle={() => toggle(`w:${w.id}`)}
              />
            ))}
            {activeWebhooks.map(wh => (
              <PlanWebhookRow
                key={`wh-${wh.id}`}
                item={wh}
                expanded={expandedID === `wh:${wh.id}`}
                onToggle={() => toggle(`wh:${wh.id}`)}
                copied={copiedWebhookID === wh.id}
                onCopy={() => copyWebhookEndpoint(wh)}
              />
            ))}
          </ul>
        )}
      </section>

      {expiredCount > 0 && (
        <div className="plan-expired-footer">
          <button type="button" className="plan-expired-trigger" onClick={() => setExpiredOpen(true)}>
            <Icon name="clock" size={13} />
            <span>已过期</span>
            <span className="plan-expired-count">{expiredCount}</span>
            <Icon name="chevron" size={12} className="plan-expired-chevron" />
          </button>
        </div>
      )}
    </div>

    {expiredOpen && expiredCount > 0 && (
      <ExpiredPlansDialog
        schedules={expiredSchedules}
        watchers={expiredWatchers}
        webhooks={expiredWebhooks}
        copiedWebhookID={copiedWebhookID}
        onCopyWebhook={copyWebhookEndpoint}
        onClose={() => setExpiredOpen(false)}
      />
    )}
  </>
}

function WorkspacePanes({ scope, isCompanion, id, open }: { scope: WorkspaceScope; isCompanion: boolean; id: string; open: boolean }) {
  const client = useQueryClient()
  const [tab, setTab] = useState<'files' | 'episodes' | 'knowledge' | 'schedules'>('files')
  const [selected, select] = useState('')
  const [selectedKnowledge, selectKnowledge] = useState<KnowledgeFileName | ''>('')
  const [expanded, setExpanded] = useState(() => new Set<string>())
  const selectedTrigger = useRef<HTMLButtonElement>(null)
  const knowledgeTrigger = useRef<HTMLButtonElement>(null)
  const rootEntry = useEntry(scope, '.', open && tab === 'files' && !!scope.sessionID)
  const episodesSummary = useQuery({
    queryKey: ['private', scope.space, scope.sessionID, 'episodes'],
    queryFn: ({ signal }) => request<Schema['EpisodeList']>(`/spaces/${scope.space}/sessions/${scope.sessionID}/episodes?limit=20`, 'GET', undefined, signal),
    enabled: !!scope.sessionID,
    refetchIntervalInBackground: false,
    refetchInterval: q => {
      if (q.state.error) return false
      const list = q.state.data?.items ?? []
      if (list.some(item => isEpisodeActive(item.status))) return 3000
      return isCompanion ? 3000 : false
    },
  })
  const activeCount = (episodesSummary.data?.items ?? []).filter(item => isEpisodeActive(item.status)).length
  const totalEpisodes = episodesSummary.data?.items?.length ?? 0
  const rootItemCount = rootEntry.isSuccess && rootEntry.data.directory ? rootEntry.data.entries.length : null
  const activeTab = !isCompanion && tab === 'schedules' ? 'files' : tab
  const subbarMeta = activeTab === 'files'
    ? (!scope.sessionID ? '工作区'
      : rootItemCount === null ? '工作区根目录'
      : rootItemCount === 0 ? '根目录 · 空'
      : `根目录 · ${rootItemCount} 项`)
    : activeTab === 'episodes'
      ? (!scope.sessionID ? '后台任务'
        : activeCount > 0 ? `${activeCount} 运行中 · 共 ${totalEpisodes} 项`
        : totalEpisodes > 0 ? `共 ${totalEpisodes} 项记录`
        : '暂无记录')
      : activeTab === 'schedules'
        ? '对话中调整 · 只读'
        : 'Agent 维护 · 只读'
  const toggle = (path: string) => setExpanded(previous => {
    const next = new Set(previous)
    if (!next.delete(path)) next.add(path)
    return next
  })
  return <>
    {selected && activeTab === 'files' && <WorkspacePreview key={selected} scope={scope} path={selected} hidden={!open} close={() => {
      select('')
      requestAnimationFrame(() => selectedTrigger.current?.focus({ preventScroll: true }))
    }} />}
    {selectedKnowledge && activeTab === 'knowledge' && <KnowledgePreview key={selectedKnowledge} scope={scope} file={selectedKnowledge} hidden={!open} close={() => {
      selectKnowledge('')
      requestAnimationFrame(() => knowledgeTrigger.current?.focus({ preventScroll: true }))
    }} />}
    <aside className="workspace-tree" id={id} aria-label={isCompanion ? '伴随控制台' : '工作区、记忆与后台任务'} hidden={!open}>
      {isCompanion && scope.sessionID && <CompanionStatusBar scope={scope} />}
      <header className="workspace-tabs-header">
        <div className={isCompanion ? 'workspace-tabs has-four' : 'workspace-tabs'} role="tablist" aria-label="工作区视图">
          <button type="button" role="tab" aria-selected={activeTab === 'files'} className={activeTab === 'files' ? 'is-active' : ''}
            onClick={() => setTab('files')}>
            <Icon name="folder" size={14} /><span>文件</span>
          </button>
          <button type="button" role="tab" aria-selected={activeTab === 'knowledge'} className={activeTab === 'knowledge' ? 'is-active' : ''}
            onClick={() => setTab('knowledge')}>
            <Icon name="database" size={14} /><span>记忆</span>
          </button>
          {isCompanion && <button type="button" role="tab" aria-selected={activeTab === 'schedules'} className={activeTab === 'schedules' ? 'is-active' : ''}
            onClick={() => setTab('schedules')}>
            <Icon name="clock" size={14} /><span>计划</span>
          </button>}
          <button type="button" role="tab" aria-selected={activeTab === 'episodes'} className={activeTab === 'episodes' ? 'is-active' : ''}
            onClick={() => setTab('episodes')}>
            <Icon name="layers" size={14} /><span>后台</span>
            {activeCount > 0 && <span className="workspace-tab-dot" aria-label={`${activeCount} 个运行中`} />}
          </button>
        </div>
      </header>
      <div className="workspace-subbar">
        <span className="workspace-subbar-meta">{subbarMeta}</span>
        {activeTab === 'files' && scope.sessionID && <a className="workspace-download-link" href={workspaceDownloadURL(scope)} download
          aria-label="下载工作区" title="打包下载整个工作区 (.zip)">
          <Icon name="download" size={13} />下载 ZIP
        </a>}
        {activeTab === 'knowledge' && scope.sessionID && <button type="button" className="workspace-download-link"
          aria-label="刷新记忆文件" title="刷新记忆与共享知识"
          onClick={() => void client.invalidateQueries({ queryKey: ['private', scope.space, scope.sessionID, 'knowledge'] })}>
          <Icon name="refresh" size={13} />刷新
        </button>}
        {activeTab === 'schedules' && scope.sessionID && <button type="button" className="workspace-download-link"
          aria-label="刷新计划与探针" title="刷新定时计划、探针与 Webhook"
          onClick={() => {
            void client.invalidateQueries({ queryKey: ['private', scope.space, scope.sessionID, 'companion-schedules'] })
            void client.invalidateQueries({ queryKey: ['private', scope.space, scope.sessionID, 'companion-watchers'] })
          }}>
          <Icon name="refresh" size={13} />刷新
        </button>}
        {activeTab === 'episodes' && scope.sessionID && <button type="button" className="workspace-download-link"
          aria-label="刷新后台任务" title="刷新后台任务记录"
          onClick={() => void client.invalidateQueries({ queryKey: ['private', scope.space, scope.sessionID, 'episodes'] })}>
          <Icon name="refresh" size={13} />刷新
        </button>}
      </div>
      <div className="workspace-pane-body">
        {activeTab === 'files'
          ? (scope.sessionID ? <WorkspaceDirectory scope={scope} path="." visible={open} expanded={expanded} toggle={toggle}
            selected={selected} select={(path, trigger) => { selectedTrigger.current = trigger; select(path) }} /> : <p className="muted">会话开始后可查看文件。</p>)
          : activeTab === 'knowledge'
            ? (scope.sessionID ? <KnowledgeDirectory scope={scope} visible={open && activeTab === 'knowledge'} selected={selectedKnowledge}
              select={(name, trigger) => { knowledgeTrigger.current = trigger; selectKnowledge(name) }} /> : <p className="muted">会话开始后可查看记忆文件。</p>)
            : activeTab === 'schedules'
              ? <SchedulesList scope={scope} visible={open && activeTab === 'schedules'} />
              : <EpisodesList scope={scope} isCompanion={isCompanion} />}
      </div>
    </aside>
  </>
}
