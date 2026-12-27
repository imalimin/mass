import { lazy, Suspense, useEffect, useId, useRef, useState, type ReactNode } from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Icon } from '../../components/Icon'
import { APIError, request, type Schema } from '../../lib/api'

type WorkspaceScope = { space: string; sessionID: string }
type Episode = Schema['EpisodeView']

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
const isEpisodeActive = (status: string) => status === 'queued' || status === 'running' || status === 'waiting_input'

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
  if (items.length === 0) return <p className="muted">暂无后台任务</p>
  return <>
    <ul className="episode-list">
      {items.map(item => <li key={item.run_id} className="episode-card" data-status={item.status}>
        <div className="episode-card-head">
          <strong title={item.title || item.run_id}>{item.title || item.run_id}</strong>
          <span className="episode-status" data-status={item.status}>
            <span className="episode-status-dot" aria-hidden="true" />
            {episodeStatusLabels[item.status] ?? item.status}
          </span>
        </div>
        {item.error && <p className="episode-error">{item.error}</p>}
        <div className="episode-actions">
          <button type="button" className="text-link episode-action-btn" onClick={() => setInspecting(item)}>
            <Icon name="activity" size={13} />查看过程
          </button>
          {isEpisodeActive(item.status) && <button type="button" className="text-link episode-action-btn episode-cancel"
            disabled={cancelEpisode.isPending} onClick={() => cancelEpisode.mutate(item.run_id)}>
            <Icon name="stop" size={12} />取消
          </button>}
        </div>
      </li>)}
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

function WorkspacePanes({ scope, isCompanion, id, open }: { scope: WorkspaceScope; isCompanion: boolean; id: string; open: boolean }) {
  const client = useQueryClient()
  const [tab, setTab] = useState<'files' | 'episodes' | 'knowledge'>('files')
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
  const subbarMeta = tab === 'files'
    ? (!scope.sessionID ? '工作区'
      : rootItemCount === null ? '工作区根目录'
      : rootItemCount === 0 ? '根目录 · 空'
      : `根目录 · ${rootItemCount} 项`)
    : tab === 'episodes'
      ? (!scope.sessionID ? '后台任务'
        : activeCount > 0 ? `${activeCount} 运行中 · 共 ${totalEpisodes} 项`
        : totalEpisodes > 0 ? `共 ${totalEpisodes} 项记录`
        : '暂无记录')
      : 'Agent 维护 · 只读'
  const toggle = (path: string) => setExpanded(previous => {
    const next = new Set(previous)
    if (!next.delete(path)) next.add(path)
    return next
  })
  return <>
    {selected && tab === 'files' && <WorkspacePreview key={selected} scope={scope} path={selected} hidden={!open} close={() => {
      select('')
      requestAnimationFrame(() => selectedTrigger.current?.focus({ preventScroll: true }))
    }} />}
    {selectedKnowledge && tab === 'knowledge' && <KnowledgePreview key={selectedKnowledge} scope={scope} file={selectedKnowledge} hidden={!open} close={() => {
      selectKnowledge('')
      requestAnimationFrame(() => knowledgeTrigger.current?.focus({ preventScroll: true }))
    }} />}
    <aside className="workspace-tree" id={id} aria-label="工作区、记忆与后台任务" hidden={!open}>
      <header className="workspace-tabs-header">
        <div className="workspace-tabs" role="tablist" aria-label="工作区视图">
          <button type="button" role="tab" aria-selected={tab === 'files'} className={tab === 'files' ? 'is-active' : ''}
            onClick={() => setTab('files')}>
            <Icon name="folder" size={14} /><span>文件</span>
          </button>
          <button type="button" role="tab" aria-selected={tab === 'knowledge'} className={tab === 'knowledge' ? 'is-active' : ''}
            onClick={() => setTab('knowledge')}>
            <Icon name="database" size={14} /><span>记忆</span>
          </button>
          <button type="button" role="tab" aria-selected={tab === 'episodes'} className={tab === 'episodes' ? 'is-active' : ''}
            onClick={() => setTab('episodes')}>
            <Icon name="layers" size={14} /><span>后台</span>
            {activeCount > 0 && <span className="workspace-tab-dot" aria-label={`${activeCount} 个运行中`} />}
          </button>
        </div>
      </header>
      <div className="workspace-subbar">
        <span className="workspace-subbar-meta">{subbarMeta}</span>
        {tab === 'files' && scope.sessionID && <a className="workspace-download-link" href={workspaceDownloadURL(scope)} download
          aria-label="下载工作区" title="打包下载整个工作区 (.zip)">
          <Icon name="download" size={13} />下载 ZIP
        </a>}
        {tab === 'knowledge' && scope.sessionID && <button type="button" className="workspace-download-link"
          aria-label="刷新记忆文件" title="刷新记忆与共享知识"
          onClick={() => void client.invalidateQueries({ queryKey: ['private', scope.space, scope.sessionID, 'knowledge'] })}>
          <Icon name="refresh" size={13} />刷新
        </button>}
      </div>
      <div className="workspace-pane-body">
        {tab === 'files'
          ? (scope.sessionID ? <WorkspaceDirectory scope={scope} path="." visible={open} expanded={expanded} toggle={toggle}
            selected={selected} select={(path, trigger) => { selectedTrigger.current = trigger; select(path) }} /> : <p className="muted">会话开始后可查看文件。</p>)
          : tab === 'knowledge'
            ? (scope.sessionID ? <KnowledgeDirectory scope={scope} visible={open && tab === 'knowledge'} selected={selectedKnowledge}
              select={(name, trigger) => { knowledgeTrigger.current = trigger; selectKnowledge(name) }} /> : <p className="muted">会话开始后可查看记忆文件。</p>)
            : <EpisodesList scope={scope} isCompanion={isCompanion} />}
      </div>
    </aside>
  </>
}
