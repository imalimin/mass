import { lazy, Suspense, useEffect, useLayoutEffect, useMemo, useRef, useState, type ReactNode } from 'react'
import { useNavigate, useSearchParams } from 'react-router-dom'
import { useInfiniteQuery, useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { agentSessionsPath } from '../../app/routes'
import { extractClipboardMarkdown, insertTextareaText } from '../../lib/pasteMarkdown'
import { Icon } from '../../components/Icon'
import { useSnackbar } from '../../components/Snackbar'
import { list, newRequestKey, payloadText, request, type Schema } from '../../lib/api'
import { compareVersionsDesc } from '../../lib/versions'
import { AskUserCard } from './AskUserCard'
import { buildAssistantTurn, processSummaryLabel, type AssistantStep } from './assistantTurn'
import { parseCheckpoint } from './checkpoint'
import { useRunStream } from './useRunStream'

const Trace = lazy(() => import('../debug/Trace'))
const SafeMarkdown = lazy(() => import('../debug/SafeMarkdown'))
type Run = Schema['RuntimeRun']
type Attachment = Schema['RuntimeAttachment']
type Message = Schema['RuntimeMessage']
type Tool = Schema['UITool']
type Turn = { key: string; runID?: string; user?: Message; assistant: Message[] }
type DraftMessage = { text: string; files: File[]; key: string; workspaceCleanup?: boolean; companion?: boolean }
type SubmittedMessage = { run: Run; text: string; attachments: Attachment[] }
const cleanupText = '帮我清理当前工作区的非产物中间文件'
const MAX_IMAGE_UPLOAD_BYTES = 20 * 1024 * 1024
const MAX_IMAGES_PER_TURN = 8
const COMPOSER_MIN_HEIGHT = 38
const COMPOSER_MAX_HEIGHT = 104
const IMAGE_ACCEPT = 'image/jpeg,image/png,image/webp,image/gif'
const IMAGE_MEDIA_TYPES = new Set(['image/jpeg', 'image/png', 'image/webp', 'image/gif'])
const IMAGE_EXT_MEDIA_TYPES: Record<string, string> = {
  jpg: 'image/jpeg',
  jpeg: 'image/jpeg',
  png: 'image/png',
  webp: 'image/webp',
  gif: 'image/gif',
}
function resolveImageMediaType(file: File): string {
  const raw = file.type.split(';')[0]?.trim().toLowerCase() ?? ''
  if (raw === 'image/jpg') return 'image/jpeg'
  if (IMAGE_MEDIA_TYPES.has(raw)) return raw
  const ext = file.name.split('.').at(-1)?.toLowerCase() ?? ''
  return IMAGE_EXT_MEDIA_TYPES[ext] ?? ''
}
function isImageAttachment(attachment: Attachment): boolean {
  const base = attachment.media_type.split(';')[0]?.trim().toLowerCase() ?? ''
  return base === 'image/jpg' || IMAGE_MEDIA_TYPES.has(base)
}
const statuses: Record<string, string> = { queued: '排队中', running: '运行中', waiting_input: '等待回复', succeeded: '已完成', failed: '失败', cancelled: '已取消' }
const messageDateTime = new Intl.DateTimeFormat('sv-SE', {
  year: 'numeric', month: '2-digit', day: '2-digit',
  hour: '2-digit', minute: '2-digit', second: '2-digit', hourCycle: 'h23',
})
function formatMessageTime(value?: string): string {
  if (!value) return ''
  const date = new Date(value)
  if (Number.isNaN(date.getTime())) return ''
  return messageDateTime.format(date)
}
async function copyText(value: string): Promise<boolean> {
  if (navigator.clipboard?.writeText) {
    try {
      await navigator.clipboard.writeText(value)
      return true
    } catch {
      // fall through to textarea fallback
    }
  }
  const textarea = document.createElement('textarea')
  textarea.value = value
  textarea.style.position = 'fixed'
  textarea.style.opacity = '0'
  document.body.appendChild(textarea)
  textarea.select()
  try {
    return document.execCommand('copy')
  } finally {
    document.body.removeChild(textarea)
  }
}
const toolStatuses: Record<string, string> = {
  parameters: '准备中', parameters_complete: '准备中', not_started: '待执行', running: '运行中',
  waiting_input: '等待回复', completed: '已完成', failed: '失败', cancelled: '已取消',
}
const isActive = (status?: string) => status === 'queued' || status === 'running'
const isNonTerminal = (status?: string) => isActive(status) || status === 'waiting_input'
const atBottom = (viewport: HTMLElement) => viewport.scrollHeight - viewport.scrollTop - viewport.clientHeight < 56
const AUTO_LOAD_TOP_PX = 80
const PREPEND_SETTLE_MS = 1500
const captureTurnAnchor = (node: HTMLElement, body: HTMLElement): { key: string; offsetInContent: number } | null => {
  const viewTop = node.getBoundingClientRect().top
  const bodyTop = body.getBoundingClientRect().top
  const nodes = body.querySelectorAll<HTMLElement>('[data-turn-key]')
  for (const el of nodes) {
    const rect = el.getBoundingClientRect()
    if (rect.bottom > viewTop + 1) {
      const key = el.dataset.turnKey
      if (key) return { key, offsetInContent: rect.top - bodyTop }
    }
  }
  const first = nodes[0]
  if (first?.dataset.turnKey) {
    return { key: first.dataset.turnKey, offsetInContent: first.getBoundingClientRect().top - bodyTop }
  }
  return null
}
const findTurnElement = (body: HTMLElement, key: string): HTMLElement | null => {
  for (const el of body.querySelectorAll<HTMLElement>('[data-turn-key]')) {
    if (el.dataset.turnKey === key) return el
  }
  return null
}

export type ConversationWorkspaceState = { sessionID: string; busy: boolean; committedSnapshotID: string }

export function Conversation({ space, agent, sessionID, onCreated, initialPrompt, onInitialAccepted, submitBlocked, onWorkspaceStateChange,
  allowCompanion, existingCompanion, back, context, toolbarActions, workspaceToggle }: {
  space: string; agent: Pick<Schema['DefinitionDraft'], 'id' | 'name' | 'archived'>; sessionID: string
  back?: ReactNode; context?: ReactNode; toolbarActions?: ReactNode; workspaceToggle: ReactNode
  allowCompanion?: boolean
  existingCompanion?: Schema['RuntimeSession']
  onCreated?: (sessionID: string) => void
  initialPrompt?: { text: string; key: string }
  onInitialAccepted?: () => void
  submitBlocked?: boolean
  onWorkspaceStateChange?: (state: ConversationWorkspaceState) => void
}) {
  const [params, setParams] = useSearchParams(), chosenRun = params.get('run') ?? ''
  const [text, setText] = useState(initialPrompt?.text ?? ''), [files, setFiles] = useState<File[]>([])
  const [accepted, setAccepted] = useState<SubmittedMessage>()
  const [selectedVersion, setSelectedVersion] = useState<string>()
  const [createdSession, setCreatedSession] = useState<Schema['RuntimeSession']>()
  const [companionMode, setCompanionMode] = useState(false)
  const navigate = useNavigate()
  const [showDetails, setShowDetails] = useState(!!chosenRun)
  const [inspectEpisode, setInspectEpisode] = useState<{ sessionID: string; runID: string } | null>(null)
  const prevEpisodeSnapshot = useRef<string>('')
  const [generation, setGeneration] = useState(0)
  const client = useQueryClient(), base = `/spaces/${space}`, sessionURL = `${base}/sessions/${sessionID}`
  const sessionKey = ['private', space, sessionID], runsKey = [...sessionKey, 'runs'], messagesKey = [...sessionKey, 'messages']
  const viewport = useRef<HTMLDivElement>(null), content = useRef<HTMLDivElement>(null), follow = useRef(true)
  const [showJump, setShowJump] = useState(false)
  const olderAnchor = useRef<{ key: string; offsetInContent: number; pageCount: number; phase: 'fetching' | 'settling'; settleUntil: number } | null>(null)
  const programmaticScrollTop = useRef<number | null>(null)
  const initialBottomSettled = useRef(false)
  const loadingOlderRef = useRef(false)
  const olderErrorBlocked = useRef(false)
  const lastScrollTop = useRef(0)
  const prevRunState = useRef<{ id?: string; ended: boolean } | null>(null)
  const composer = useRef<HTMLTextAreaElement>(null), fileInput = useRef<HTMLInputElement>(null)
  const requestKey = useRef<{ text: string; files: File[]; version?: string; companion?: boolean; key: string } | null>(null)
  const initialAttempted = useRef(false)
  const cleanupKey = useRef<string | null>(null)
  const createKey = useRef<{ version: string; key: string } | null>(null)
  const uploaded = useRef(new WeakMap<File, Attachment>())

  const session = useQuery({
    queryKey: [...sessionKey, 'session'],
    queryFn: ({ signal }) => request<Schema['RuntimeSession']>(sessionURL, 'GET', undefined, signal),
    enabled: !!sessionID,
  })
  const readOnly = !!session.data?.hide
  const ownsSession = session.data?.definition_id === agent.id
  const versionQueryEnabled = !sessionID && !agent.archived
  const publishedVersions = useQuery({
    queryKey: ['private', space, 'run-agent-versions', agent.id, 'published'],
    queryFn: async ({ signal }) => {
      const items = await list<Schema['DefinitionVersion']>(
        `${base}/agents/${agent.id}/versions?include_bundle=false&archived=false`,
        signal,
      )
      return items.filter(version => !version.archived).sort(compareVersionsDesc)
    },
    enabled: versionQueryEnabled,
    staleTime: 30_000,
  })
  const debugSnapshots = useQuery({
    queryKey: ['private', space, 'run-agent-versions', agent.id, 'debug'],
    queryFn: async ({ signal }) => {
      const items = await list<Schema['DefinitionVersion']>(
        `${base}/agents/${agent.id}/debug-snapshots?include_bundle=false&archived=false`,
        signal,
      )
      return items.filter(version => !version.archived).sort(compareVersionsDesc)
    },
    enabled: versionQueryEnabled,
    staleTime: 30_000,
  })
  const availableVersions = useMemo(
    () => [...(publishedVersions.data ?? []), ...(debugSnapshots.data ?? [])],
    [publishedVersions.data, debugSnapshots.data],
  )
  const versionsLoaded = publishedVersions.isSuccess && debugSnapshots.isSuccess
  const latestPublished = publishedVersions.data?.[0]
  const versionID = createdSession?.version_id ?? selectedVersion ?? params.get('version') ?? latestPublished?.id ?? ''
  const runs = useQuery({
    queryKey: runsKey,
    queryFn: ({ signal }) => list<Run>(`${sessionURL}/runs`, signal),
    enabled: ownsSession,
    refetchInterval: q => q.state.error ? false : 5000,
  })
  const sorted = [...(runs.data ?? [])].sort((a, b) => b.created_at.localeCompare(a.created_at) || b.id.localeCompare(a.id))
  const latest = sorted[0]
  const current = useQuery({
    queryKey: [...sessionKey, 'run', latest?.id],
    queryFn: ({ signal }) => request<Run>(`${base}/runs/${latest.id}`, 'GET', undefined, signal),
    enabled: ownsSession && !!latest,
    refetchInterval: q => q.state.error || q.state.data && !isNonTerminal(q.state.data.status) ? false : 1500,
  })
  const currentRun = current.data ?? latest
  const remoteActive = !!currentRun && isActive(currentRun.status) && currentRun.owned_locally === false
  const remoteStale = remoteActive && !!currentRun?.owner_stale
  const stream = useRunStream(space, sessionID, ownsSession && !remoteActive ? latest?.id ?? '' : '', generation)
  const remoteSnapshot = useQuery({
    queryKey: [...sessionKey, 'run', latest?.id, 'remote-snapshot'],
    queryFn: async ({ signal }) => parseCheckpoint(
      await request(`${base}/runs/${latest.id}/ui-snapshot`, 'GET', undefined, signal),
      space, sessionID, latest.id,
    ),
    enabled: ownsSession && remoteActive && !!latest,
    refetchInterval: q => q.state.error || q.state.data?.closed ? false : 2000,
  })
  const liveState = remoteActive ? (remoteSnapshot.data?.state ?? null) : stream.state
  const streamStatus = liveState?.status
  const status = (currentRun && !isNonTerminal(currentRun.status)) || (streamStatus === 'queued' && currentRun?.status === 'running')
    ? currentRun?.status : streamStatus || currentRun?.status
  const stopRequested = !!(liveState?.cancel_requested || currentRun?.cancel_requested)
  const busy = isActive(status)
  const waiting = status === 'waiting_input'
  const pendingInteraction = waiting ? (liveState?.pending_interaction ?? currentRun?.pending_interaction) : undefined
  const messages = useInfiniteQuery({
    queryKey: messagesKey,
    initialPageParam: '0',
    queryFn: ({ signal, pageParam }) => request<Schema['RuntimeMessages']>(`${sessionURL}/messages?before_sequence=${pageParam}&turn_limit=5`, 'GET', undefined, signal),
    getNextPageParam: page => page.has_more ? page.items[0]?.sequence : undefined,
    enabled: ownsSession,
  })
  const isCompanionSession = (session.data ?? createdSession)?.kind === 'companion_primary'
  const showCompanionToggle = !sessionID && !createdSession && !!allowCompanion && !waiting
  const reusingCompanion = showCompanionToggle && companionMode && !!existingCompanion
  const episodes = useQuery({
    queryKey: [...sessionKey, 'episodes'],
    queryFn: ({ signal }) => request<Schema['EpisodeList']>(`${sessionURL}/episodes?limit=20`, 'GET', undefined, signal),
    enabled: ownsSession && !!sessionID,
    refetchIntervalInBackground: false,
    refetchInterval: q => {
      if (q.state.error) return false
      const list = q.state.data?.items ?? []
      if (list.some(item => isNonTerminal(item.status))) return 3000
      return isCompanionSession ? 3000 : false
    },
  })
  useEffect(() => {
    const items = episodes.data?.items
    if (!items) return
    const nextSignature = items.map(item => `${item.run_id}:${item.status}`).join('|')
    const prev = prevEpisodeSnapshot.current
    prevEpisodeSnapshot.current = nextSignature
    if (!prev || prev === nextSignature) return
    const prevMap = new Map(prev.split('|').filter(Boolean).map(entry => entry.split(':') as [string, string]))
    const newlySettled = items.some(item => {
      const oldStatus = prevMap.get(item.run_id)
      return (item.status === 'succeeded' || item.status === 'failed') && oldStatus !== item.status
    })
    if (newlySettled) {
      void client.invalidateQueries({ queryKey: messagesKey })
      void client.invalidateQueries({ queryKey: [...sessionKey, 'session'] })
    }
  }, [episodes.data, client, messagesKey, sessionKey])

  // Persisted history catches up when a turn starts and when its stream closes.
  const runID = latest?.id
  const ended = !!status && !isNonTerminal(status)
  const settledRun = current.data && !isNonTerminal(current.data.status) ? current.data : undefined
  useEffect(() => {
    if (!settledRun) return
    client.setQueryData<Run[]>(['private', space, sessionID, 'runs'], previous =>
      previous?.map(run => run.id === settledRun.id ? settledRun : run))
    void client.invalidateQueries({ queryKey: ['private', space, sessionID, 'session'] })
    void client.invalidateQueries({ queryKey: ['private', space, 'sessions', agent.id] })
  }, [client, space, sessionID, agent.id, settledRun])
  useEffect(() => {
    if (!runID || !ended || !liveState?.plan) return
    client.setQueryData(['private', space, 'run', runID, 'plan'], liveState.plan)
  }, [client, space, runID, ended, liveState?.plan])
  useEffect(() => {
    if (!runs.isSuccess) return
    const prev = prevRunState.current
    prevRunState.current = { id: runID, ended }
    // Skip the first hydration when opening a session so we do not trigger a
    // redundant second /messages fetch immediately after initial load.
    if (!prev || !runID) return
    if (prev.id === runID && prev.ended === ended) return
    void client.invalidateQueries({ queryKey: ['private', space, sessionID, 'messages'] })
    if (ended) {
      void client.invalidateQueries({ queryKey: ['private', space, sessionID, 'session'] })
      void client.invalidateQueries({ queryKey: ['private', space, 'sessions', agent.id] })
      void client.invalidateQueries({ queryKey: ['private', space, sessionID, 'workspace-files'] })
    }
  }, [client, space, sessionID, agent.id, runs.isSuccess, runID, ended])

  const [fileError, setFileError] = useState('')
  const [draggingImages, setDraggingImages] = useState(false)
  const previewURLs = useMemo(() => files.map(file => URL.createObjectURL(file)), [files])
  useEffect(() => () => { previewURLs.forEach(url => URL.revokeObjectURL(url)) }, [previewURLs])
  const addImages = (incoming: Iterable<File>) => {
    const selected = Array.from(incoming)
    if (!selected.length) return
    const next: File[] = []
    let error = ''
    let remaining = MAX_IMAGES_PER_TURN - files.length
    for (const file of selected) {
      if (!resolveImageMediaType(file)) {
        error = '仅支持 JPG、PNG、WebP、GIF 图片'
        continue
      }
      if (file.size === 0 || file.size > MAX_IMAGE_UPLOAD_BYTES) {
        error = '单张图片不能超过 20 MB'
        continue
      }
      if (remaining <= 0) {
        error = `单轮最多上传 ${MAX_IMAGES_PER_TURN} 张图片`
        break
      }
      remaining--
      next.push(file)
    }
    setFileError(error)
    if (next.length) setFiles(items => [...items, ...next])
  }
  const submit = useMutation({
    mutationFn: async (draft: DraftMessage) => {
      if (draft.workspaceCleanup) {
        const run = await request<Run>(`${sessionURL}/workspace/cleanup`, 'POST', { idempotency_key: draft.key })
        return { run, attachments: [], reusedExisting: false }
      }
      let target = session.data ?? createdSession
      let reusedExisting = false
      if (!target && draft.companion) {
        reusedExisting = !!existingCompanion
        target = await request<Schema['RuntimeSession']>(`${base}/agents/${agent.id}/companion/session`, 'POST', {
          ...(versionID ? { version_id: versionID } : {}),
        })
        setCreatedSession(target)
        void client.invalidateQueries({ queryKey: ['private', space, 'sessions', agent.id] })
      } else if (!target && draft.files.length === 0) {
        const started = await request<Schema['SessionStartResponse']>(`${base}/sessions/start`, 'POST', {
          agent_id: agent.id,
          ...(versionID ? { version_id: versionID } : {}),
          idempotency_key: draft.key,
          text: draft.text,
        })
        setCreatedSession(started.session)
        void client.invalidateQueries({ queryKey: ['private', space, 'sessions', agent.id] })
        return { target: started.session, run: started.run, attachments: [], reusedExisting: false }
      } else if (!target) {
        if (createKey.current?.version !== versionID) createKey.current = { version: versionID, key: newRequestKey() }
        target = await request<Schema['RuntimeSession']>(`${base}/sessions`, 'POST', {
          agent_id: agent.id, version_id: versionID, idempotency_key: createKey.current.key,
        })
        setCreatedSession(target)
        void client.invalidateQueries({ queryKey: ['private', space, 'sessions', agent.id] })
      }
      const attachments: Attachment[] = []
      const url = `${base}/sessions/${target.id}`
      for (const file of draft.files) {
        let attachment = uploaded.current.get(file)
        if (!attachment) {
          attachment = await uploadAttachment(url, file)
          uploaded.current.set(file, attachment)
        }
        attachments.push(attachment)
      }
      const run = await request<Run>(`${url}/runs`, 'POST', {
        text: draft.text, attachment_ids: attachments.map(a => a.id), idempotency_key: draft.key,
      })
      return { target, run, attachments, reusedExisting }
    },
    onSuccess: ({ target, run, attachments }, draft) => {
      if (initialPrompt && !draft.workspaceCleanup) onInitialAccepted?.()
      setAccepted({ run, text: draft.text, attachments })
      if (draft.workspaceCleanup) {
        cleanupKey.current = null
      } else {
        setText('')
        setFiles([])
        requestKey.current = null
      }
      const key = ['private', space, run.session_id]
      if (target) client.setQueryData([...key, 'session'], target)
      client.setQueryData<Run[]>([...key, 'runs'], previous => [run, ...(previous ?? []).filter(r => r.id !== run.id)])
      client.setQueryData([...key, 'run', run.id], run)
      if (!draft.workspaceCleanup && !target?.title && !session.data?.title) {
        void client.invalidateQueries({ queryKey: [...key, 'session'] })
        void client.invalidateQueries({ queryKey: ['private', space, 'sessions', agent.id] })
      }
      composer.current?.focus()
    },
  })
  const cancel = useMutation({
    mutationFn: ({ id, forceStale }: { id: string; forceStale?: boolean }) =>
      request<Run>(`${base}/runs/${id}/cancel${forceStale ? '?force_stale=true' : ''}`, 'POST'),
    onSuccess: run => {
      client.setQueryData([...sessionKey, 'run', run.id], run)
      void client.invalidateQueries({ queryKey: runsKey })
      void client.invalidateQueries({ queryKey: [...sessionKey, 'session'] })
    },
  })
  const answerKey = useRef<{ sig: string; key: string } | null>(null)
  const answer = useMutation({
    mutationFn: (input: {
      runID: string
      callID?: string
      answers?: Schema['InteractionAnswerItem'][]
      note?: string
      skipped?: boolean
      key: string
      clearComposer?: boolean
    }) => request<Run>(`${base}/runs/${input.runID}/answer`, 'POST', {
      idempotency_key: input.key,
      ...(input.callID ? { call_id: input.callID } : {}),
      ...(input.answers ? { answers: input.answers } : {}),
      ...(input.note ? { note: input.note } : {}),
      ...(input.skipped ? { skipped: true } : {}),
    }),
    onSuccess: (run, input) => {
      answerKey.current = null
      if (input.clearComposer) {
        setText('')
        setFiles([])
        requestKey.current = null
      }
      client.setQueryData([...sessionKey, 'run', run.id], run)
      client.setQueryData<Run[]>(runsKey, previous => previous?.map(r => r.id === run.id ? run : r))
      void client.invalidateQueries({ queryKey: runsKey })
      if (!stream.connected) setGeneration(x => x + 1)
      composer.current?.focus()
    },
  })
  const submitAnswer = (payload: { answers?: Schema['InteractionAnswerItem'][]; note?: string; skipped?: boolean; clearComposer?: boolean }) => {
    if (!latest || answer.isPending) return
    const callID = pendingInteraction?.call_id
    const sig = JSON.stringify({ runID: latest.id, callID, ...payload })
    if (answerKey.current?.sig !== sig) answerKey.current = { sig, key: newRequestKey() }
    jumpToLatest()
    answer.mutate({ runID: latest.id, callID, key: answerKey.current.key, ...payload })
  }
  const { showSnackbar } = useSnackbar()
  const workspaceAction = useMutation({
    mutationFn: (action: string) => request(`${sessionURL}/${action}`, 'POST'),
    onSuccess: (_data, action) => {
      void client.invalidateQueries({ queryKey: sessionKey })
      void client.invalidateQueries({ queryKey: ['private', space, 'sessions'] })
      showSnackbar({
        title: action.includes('restore') ? '已恢复最近已提交快照' : '工作区快照已重试保存',
        icon: 'check',
      })
    },
  })
  const workspaceActionPending = workspaceAction.isPending || submit.isPending
  const workspaceBusy = busy || waiting || workspaceActionPending
  const committedSnapshotID = currentRun?.workspace_snapshot_committed ? currentRun.workspace_snapshot_id ?? '' : ''
  useLayoutEffect(() => {
    onWorkspaceStateChange?.({ sessionID, busy: workspaceBusy, committedSnapshotID })
  }, [onWorkspaceStateChange, sessionID, workspaceBusy, committedSnapshotID])

  const validVersion = !!createdSession || reusingCompanion || availableVersions.some(version => version.id === versionID)
  const canSend = waiting && !!latest
    ? !submitBlocked && !answer.isPending && !!text.trim()
    : (sessionID ? ownsSession && runs.isSuccess && !session.data?.workspace_error : !agent.archived && validVersion)
      && !busy && !submitBlocked && !submit.isPending && (!!text.trim() || files.length > 0)
  const submitMessage = submit.mutate
  useEffect(() => {
    if (!initialPrompt || initialAttempted.current || !canSend || waiting || text !== initialPrompt.text || files.length) return
    initialAttempted.current = true
    const draft = { ...initialPrompt, files }
    requestKey.current = draft
    submitMessage(draft)
  }, [canSend, files, initialPrompt, submitMessage, text, waiting])
  const send = () => {
    if (!canSend) return
    if (waiting && latest) {
      submitAnswer({ note: text.trim(), clearComposer: true })
      return
    }
    const useCompanion = showCompanionToggle && companionMode
    if (requestKey.current?.text !== text || requestKey.current.files !== files || requestKey.current.version !== versionID || !!requestKey.current.companion !== useCompanion) {
      requestKey.current = { text, files, version: versionID, companion: useCompanion, key: newRequestKey() }
    }
    jumpToLatest()
    submit.mutate(requestKey.current, {
      onSuccess: ({ target, reusedExisting }) => {
        if (!sessionID && target) {
          if (!reusedExisting) onCreated?.(target.id)
          navigate(agentSessionsPath(space, agent.id, target.id), { replace: true })
        }
      },
    })
  }
  const jumpToLatest = () => {
    follow.current = true
    olderAnchor.current = null
    if (viewport.current) {
      viewport.current.scrollTop = viewport.current.scrollHeight
      programmaticScrollTop.current = viewport.current.scrollTop
      lastScrollTop.current = viewport.current.scrollTop
    }
    setShowJump(false)
  }
  const pageCount = messages.data?.pages.length ?? 0
  const reconcileOlderAnchor = (
    node: HTMLElement,
    body: HTMLElement,
    anchor: { key: string; offsetInContent: number },
  ): number | null => {
    const el = findTurnElement(body, anchor.key)
    if (!el) return null
    const nextOffset = el.getBoundingClientRect().top - body.getBoundingClientRect().top
    const delta = nextOffset - anchor.offsetInContent
    if (Math.abs(delta) > 0.5) {
      node.scrollTop = Math.max(0, node.scrollTop + delta)
      programmaticScrollTop.current = node.scrollTop
      lastScrollTop.current = node.scrollTop
    }
    return nextOffset
  }
  const loadOlder = async () => {
    const node = viewport.current, body = content.current
    if (!node || !body || loadingOlderRef.current || messages.isFetching || !messages.hasNextPage) return
    loadingOlderRef.current = true
    olderErrorBlocked.current = false
    const anchor = captureTurnAnchor(node, body)
    olderAnchor.current = anchor ? { ...anchor, pageCount, phase: 'fetching', settleUntil: 0 } : null
    follow.current = false
    try {
      const result = await messages.fetchNextPage({ cancelRefetch: false })
      if (result.isError) {
        olderAnchor.current = null
        olderErrorBlocked.current = true
      } else if (result.data?.pages.length === pageCount) {
        olderAnchor.current = null
      }
    } finally {
      loadingOlderRef.current = false
    }
  }
  useLayoutEffect(() => {
    const node = viewport.current, body = content.current, anchor = olderAnchor.current
    if (node && body && anchor && anchor.phase === 'fetching' && anchor.pageCount !== pageCount) {
      if (follow.current) {
        node.scrollTop = node.scrollHeight
        programmaticScrollTop.current = node.scrollTop
        lastScrollTop.current = node.scrollTop
        olderAnchor.current = null
        return
      }
      const nextOffset = reconcileOlderAnchor(node, body, anchor)
      olderAnchor.current = nextOffset === null ? null : {
        key: anchor.key,
        offsetInContent: nextOffset,
        pageCount,
        phase: 'settling',
        settleUntil: performance.now() + PREPEND_SETTLE_MS,
      }
    }
  }, [pageCount])
  useLayoutEffect(() => {
    const node = viewport.current
    if (!node || !follow.current || pageCount === 0) return
    node.scrollTop = node.scrollHeight
    programmaticScrollTop.current = node.scrollTop
    lastScrollTop.current = node.scrollTop
    initialBottomSettled.current = true
  }, [sessionID, ownsSession, pageCount])
  useLayoutEffect(() => {
    const node = viewport.current, body = content.current
    if (!node || !body) return
    const observer = new ResizeObserver(() => {
      if (follow.current) {
        node.scrollTop = node.scrollHeight
        programmaticScrollTop.current = node.scrollTop
        lastScrollTop.current = node.scrollTop
        if (pageCount > 0) initialBottomSettled.current = true
        return
      }
      const anchor = olderAnchor.current
      if (anchor?.phase === 'settling') {
        if (performance.now() < anchor.settleUntil) {
          const nextOffset = reconcileOlderAnchor(node, body, anchor)
          if (nextOffset !== null) {
            anchor.offsetInContent = nextOffset
          }
        } else {
          olderAnchor.current = null
        }
      }
    })
    observer.observe(body)
    observer.observe(node)
    return () => observer.disconnect()
  }, [sessionID, ownsSession, pageCount])
  useLayoutEffect(() => {
    const node = composer.current
    if (!node) return
    node.style.height = 'auto'
    const nextHeight = Math.min(Math.max(node.scrollHeight, COMPOSER_MIN_HEIGHT), COMPOSER_MAX_HEIGHT)
    node.style.height = `${nextHeight}px`
    node.style.overflowY = node.scrollHeight > COMPOSER_MAX_HEIGHT ? 'auto' : 'hidden'
  }, [text, sessionID, ownsSession])

  const historyPending = !!sessionID && messages.isPending
  const history = messages.data?.pages.slice().reverse().flatMap(page => page.items) ?? []
  const runsByOrigin = new Map(sorted.map(run => [run.user_event_id, run.id]))
  const runsByID = new Map(sorted.map(run => [run.id, run]))
  const turns: Turn[] = []
  if (!historyPending) {
    for (const message of history) {
      const id = message.run_id || runsByOrigin.get(message.source_event_id)
      let turn = turns.at(-1)
      if (!turn || !id || turn.runID !== id || message.role === 'user') {
        turn = { key: id ?? message.id, runID: id, assistant: [] }
        turns.push(turn)
      }
      if (message.role === 'user') turn.user = message
      else turn.assistant.push(message)
    }
    const showAcceptedHere = accepted && !history.some(m => m.source_event_id === accepted.run.user_event_id)
    if (showAcceptedHere && !turns.some(turn => turn.runID === accepted.run.id)) {
      turns.push({ key: accepted.run.id, runID: accepted.run.id, assistant: [] })
    }
    if (latest && !turns.some(turn => turn.runID === latest.id)) {
      turns.push({ key: latest.id, runID: latest.id, assistant: [] })
    }
  }
  const showAccepted = !historyPending && !!accepted && !history.some(m => m.source_event_id === accepted.run.user_event_id)
  const pending = submit.isPending ? submit.variables : undefined
  const liveMessage = liveState?.messages.some(m => m.text && !m.closed)
  const errors = [runs.error, current.error, remoteActive ? remoteSnapshot.error : null, messages.error, publishedVersions.error, debugSnapshots.error, submit.error, cancel.error, workspaceAction.error].filter(Boolean)
  const openRun = (id: string) => { setParams({ run: id }); setShowDetails(true) }
  const closeDetails = () => {
    setShowDetails(false)
    if (chosenRun) setParams({}, { replace: true })
  }
  if (sessionID && (session.isPending || !ownsSession || session.isError)) return <>
    {back && <header className="conversation-topbar">{back}</header>}
    <p className="session-loading" role={session.isPending ? 'status' : 'alert'}>
      {session.error?.message ?? (session.isPending ? '正在读取会话…' : '此会话不属于当前 Agent。')}
    </p>
  </>
  const fixedVersion = session.data?.version_id ?? createdSession?.version_id
  const fixedVersionDebug = session.data?.version_debug ?? createdSession?.version_debug
  const fixedVersionLabel = session.data?.version_label || createdSession?.version_label || ''
  const fixedVersionText = fixedVersion
    ? (fixedVersionDebug ? `调试快照 ${fixedVersion.slice(0, 8)}` : fixedVersionLabel || fixedVersion.slice(0, 8))
    : ''
  const draftRevision = session.data?.draft_revision ?? createdSession?.draft_revision
  const sessionTitle = session.data?.title || createdSession?.title || ''
  const displayTitle = sessionTitle || sessionID || agent.name
  return <section className="conversation-page">
    <header className="session-toolbar conversation-topbar">
      {back}
      <div className="conversation-title">
        <h1 title={sessionID ? (sessionTitle ? `${sessionTitle} (${sessionID})` : sessionID) : agent.name}>{displayTitle}</h1>
        {(isCompanionSession || (showCompanionToggle && companionMode)) && <span className="companion-badge"><Icon name="sparkle" size={13} />伴随会话</span>}
        {sessionID && <CopyIDButton label="会话" value={sessionID} icon />}
      </div>
      {context}
      <div className="conversation-actions">
        {sessionID && <button type="button" className="secondary" disabled={!latest} onClick={() => setShowDetails(true)}>
          <Icon name="activity" />运行详情
        </button>}
        {toolbarActions}
        {workspaceToggle}
      </div>
    </header>
    <div className="conversation-body" ref={viewport} tabIndex={0} aria-label="对话记录" onScroll={event => {
      const node = event.currentTarget
      if (programmaticScrollTop.current !== null && Math.abs(node.scrollTop - programmaticScrollTop.current) <= 2) {
        programmaticScrollTop.current = null
        lastScrollTop.current = node.scrollTop
        if (follow.current) {
          if (!atBottom(node)) {
            node.scrollTop = node.scrollHeight
            programmaticScrollTop.current = node.scrollTop
            lastScrollTop.current = node.scrollTop
          }
          setShowJump(false)
        } else {
          setShowJump(!atBottom(node))
        }
        return
      }
      programmaticScrollTop.current = null
      const bottom = atBottom(node)
      const prevTop = lastScrollTop.current
      lastScrollTop.current = node.scrollTop
      follow.current = bottom
      setShowJump(!bottom)
      if (bottom && olderAnchor.current?.phase !== 'fetching') {
        olderAnchor.current = null
      }
      if (node.scrollTop > AUTO_LOAD_TOP_PX) {
        olderErrorBlocked.current = false
      } else if (
        initialBottomSettled.current
        && !bottom
        && node.scrollTop < prevTop
        && messages.hasNextPage
        && !messages.isFetching
        && !loadingOlderRef.current
        && !olderErrorBlocked.current
      ) {
        void loadOlder()
      }
    }}>
      <div className="conversation-content chat-history" ref={content}>
        {messages.hasNextPage && <div className="older-messages">
          <button type="button" className="secondary" disabled={messages.isFetching} onClick={() => { void loadOlder() }}>
            <Icon name="arrowUp" size={15} />
            {messages.isFetchingNextPage ? '正在读取…' : '加载更早的消息'}
          </button>
        </div>}
        {sessionID && messages.isPending && <p className="muted" role="status">正在读取消息…</p>}
        {(!sessionID || messages.isSuccess) && !history.length && !pending && !showAccepted && !busy && !liveState?.messages.length &&
          <div className="empty-conversation"><Icon name="bot" size={42} /><h2>开始对话</h2>{!sessionID && agent.archived ? <p>此 Agent 已归档。</p>
            : !sessionID && versionsLoaded && availableVersions.length === 0 ? <p>请先发布 Agent 版本。</p> : null}</div>}
        {turns.map(({ key, runID, user, assistant }) => {
          const isLatest = !!runID && runID === latest?.id
          const run = runID ? (isLatest ? currentRun : runsByID.get(runID)) : undefined
          const previous = runID && !isLatest ? runsByID.get(runID) : undefined
          const draft = showAccepted && accepted.run.id === runID ? accepted : undefined
          return <div key={key} data-turn-key={key}>
            {user && (user.content || !!user.attachments?.length) && <ChatMessage role="user" text={user.content} attachments={user.attachments} space={space} sessionID={sessionID}
              contentID={user.truncated ? user.content_id : undefined} timestamp={run?.created_at} />}
            {draft && <ChatMessage role="user" text={draft.text} attachments={draft.attachments} space={space} sessionID={sessionID} timestamp={draft.run.created_at} />}
            <AssistantTurn space={space} sessionID={sessionID} messages={assistant} state={isLatest ? liveState : null} run={run} isLatest={isLatest} />
            {assistant.some(m => m.proactive && m.source_run_id) && (() => {
              const proactiveMsg = assistant.find(m => m.proactive && m.source_run_id)!
              const ep = (episodes.data?.items ?? []).find(item => item.run_id === proactiveMsg.source_run_id)
              return <div className="past-run proactive-delivery-bar">
                <span><Icon name="sparkle" size={14} />后台任务自动回传</span>
                {ep && <button type="button" className="text-link" onClick={() => setInspectEpisode({ sessionID: ep.session_id, runID: ep.run_id })}>
                  <Icon name="activity" size={15} />查看执行过程
                </button>}
              </div>
            })()}
            {previous && <PastRunPlan space={space} runID={previous.id} />}
            {previous && <div className="past-run">
              {previous.status !== 'succeeded' && <span>{statuses[previous.status]}{previous.error && ` · ${previous.error}`}</span>}
              <button type="button" className="text-link" onClick={() => openRun(previous.id)}><Icon name="activity" size={15} />查看本轮运行</button>
            </div>}
          </div>
        })}
        {!historyPending && latest && <>
          <RunActivity key={latest.id} state={liveState} />
          {!readOnly && waiting && pendingInteraction && (
            <AskUserCard
              key={pendingInteraction.call_id}
              interaction={pendingInteraction}
              pending={answer.isPending}
              error={answer.error?.message}
              onSubmit={payload => submitAnswer(payload)}
            />
          )}
          <div className="run-status" data-status={status} data-testid="run-status" role="status">
            {(busy || waiting) && <span className={`working-dot${waiting ? ' is-waiting' : ''}`} aria-hidden="true" />}
            {status === 'succeeded' && <Icon name="check" size={18} />}
            {status === 'failed' && <Icon name="alert" size={18} />}
            <strong>{statuses[status ?? ''] ?? status}</strong>
            <span>{busy && stopRequested ? '正在停止，等待文件收尾' : waiting ? '请回答上方问题或在下方输入框回复' : currentRun?.error || liveState?.error}</span>
            {busy && !stopRequested && !liveMessage && <span>等待回复…</span>}
            {!readOnly && waiting && (
              <button type="button" className="text-link run-status-cancel" disabled={cancel.isPending || stopRequested} onClick={() => cancel.mutate({ id: latest.id })}>
                <Icon name="stop" size={13} />{stopRequested || cancel.isPending ? '正在停止' : '取消本次运行'}
              </button>
            )}
          </div>
          {!remoteActive && stream.error && <p role="alert" className="stream-error">{stream.error} <button type="button" className="secondary" onClick={() => setGeneration(x => x + 1)}><Icon name="refresh" />重新同步事件</button></p>}
        </>}
        {pending && <ChatMessage role="user" text={pending.text} localImages={pending.files.length ? previewURLs : undefined} space={space} pending />}
      </div>
    </div>
    {!readOnly && <div className="composer-dock">
      {showJump && <button type="button" className="secondary jump-to-latest" onClick={jumpToLatest}><Icon name="arrowDown" size={15} />回到最新消息</button>}
      {remoteStale && latest && <div className="error workspace-notice" role="status">
        <p role="alert">原运行实例已离线，当前会话处于锁定状态。</p>
        <div className="actions">
          <button type="button" disabled={cancel.isPending} onClick={() => cancel.mutate({ id: latest.id, forceStale: true })}>
            <Icon name="stop" size={14} />强制中断并释放
          </button>
        </div>
        <p>强制中断会结束当前运行；若原设备有未保存文件，后续可恢复最近已提交快照。</p>
      </div>}
      {session.data?.workspace_error && !busy && <div className="error workspace-notice">
        <p role="alert">工作目录尚未确认持久化，已阻止下一轮运行。</p>
        <div className="actions">
          <button disabled={workspaceActionPending} onClick={() => workspaceAction.mutate('workspace-snapshots/retry')}><Icon name="refresh" />仅重试保存文件</button>
          <button className="secondary" disabled={workspaceActionPending || !runs.isSuccess} onClick={() => {
            cleanupKey.current ??= newRequestKey()
            workspaceAction.reset()
            jumpToLatest()
            submit.mutate({ text: cleanupText, files: [], key: cleanupKey.current, workspaceCleanup: true })
          }}><Icon name="bot" />尝试Agent清理文件</button>
          <button className="secondary" disabled={workspaceActionPending} onClick={() => workspaceAction.mutate('workspace/restore')}><Icon name="folder" />恢复最近已提交快照</button>
        </div>
        <p>恢复会丢弃当前未保存文件。</p>
      </div>}
      {fileError && <p role="alert">{fileError}</p>}
      {errors.map((error, i) => <p role="alert" key={i}>{error?.message}</p>)}
      {files.length > 0 && <ul className="composer-files">{files.map((file, index) => <li className="composer-image-item" key={`${file.name}-${file.size}-${index}`}>
        <img className="composer-image-thumb" src={previewURLs[index]} alt={file.name} title={file.name} />
        <button className="icon-button composer-image-remove" type="button" disabled={submit.isPending} aria-label={`移除图片 ${file.name}`} title={`移除图片 ${file.name}`}
          onClick={() => { setFileError(''); setFiles(items => items.filter(item => item !== file)) }}><Icon name="close" size={12} /></button>
      </li>)}</ul>}
      {reusingCompanion && <p className="composer-companion-notice" role="status">
        <Icon name="sparkle" size={13} />该 Agent 已有专属伴随会话，发送后将自动续接并保留既有版本。
      </p>}
      <form className={`chat-composer${draggingImages ? ' is-dragging' : ''}`}
        onSubmit={event => { event.preventDefault(); send() }}
        onDragOver={event => {
          if (submit.isPending || waiting) return
          if (Array.from(event.dataTransfer.types).includes('Files')) {
            event.preventDefault()
            setDraggingImages(true)
          }
        }}
        onDragLeave={event => {
          if (!event.currentTarget.contains(event.relatedTarget as Node | null)) setDraggingImages(false)
        }}
        onDrop={event => {
          event.preventDefault()
          setDraggingImages(false)
          if (submit.isPending || waiting) return
          if (event.dataTransfer.files?.length) addImages(event.dataTransfer.files)
        }}>
        <div className="composer-attach-wrap">
          <input ref={fileInput} type="file" accept={IMAGE_ACCEPT} multiple hidden aria-label="选择图片文件" disabled={submit.isPending || waiting || files.length >= MAX_IMAGES_PER_TURN}
            onChange={event => {
              const picked = event.currentTarget.files
              if (picked?.length) addImages(picked)
              event.currentTarget.value = ''
            }} />
          <button type="button" className="composer-attach-button" aria-label="添加图片" disabled={submit.isPending || waiting || files.length >= MAX_IMAGES_PER_TURN}
            onClick={() => fileInput.current?.click()} title={waiting ? '回答等待中的问题时不支持添加图片' : `添加图片（超过 3 MB 将自动降级为 JPG，单张不超过 20 MB，单轮最多 ${MAX_IMAGES_PER_TURN} 张）`}>
            <Icon name="plus" size={20} />
          </button>
          {files.length > 0 && <span className="composer-attach-badge" aria-hidden="true">{files.length}</span>}
        </div>
        <textarea ref={composer} aria-label="输入任务" value={text} onChange={event => setText(event.target.value)} readOnly={submit.isPending || answer.isPending}
          maxLength={262144} rows={1} placeholder={waiting
            ? '也可以直接在这里输入回复，继续当前任务…'
            : (showCompanionToggle && companionMode
              ? (reusingCompanion ? '输入消息，发送后将续接已有伴随会话…' : '开启伴随模式，发送消息以创建伴随主会话…')
              : '输入任务，或粘贴/拖拽图片…')}
          onPaste={event => {
            if (submit.isPending || answer.isPending) return
            const pastedImages: File[] = []
            if (!waiting) {
              for (const item of Array.from(event.clipboardData?.items ?? [])) {
                if (item.kind === 'file') {
                  const file = item.getAsFile()
                  if (file) pastedImages.push(file)
                }
              }
            }
            const markdown = extractClipboardMarkdown(event.clipboardData)
            if (pastedImages.length > 0) {
              if (!markdown && !event.clipboardData?.getData('text/plain')) event.preventDefault()
              addImages(pastedImages)
            }
            if (markdown) {
              event.preventDefault()
              insertTextareaText(event.currentTarget, markdown, text, setText)
            }
          }}
          onKeyDown={event => {
            if (event.key === 'Enter' && !event.shiftKey && !event.nativeEvent.isComposing && event.keyCode !== 229) {
              event.preventDefault()
              if (!event.repeat) send()
            }
          }} />
        {showCompanionToggle && (
          <button
            type="button"
            className="composer-companion-button"
            aria-label="伴随会话模式"
            aria-pressed={companionMode}
            disabled={submit.isPending}
            title={companionMode
              ? (existingCompanion ? '伴随会话模式（已开启，发送后将续接已有伴随会话）：点击切回普通会话' : '伴随会话模式（已开启）：点击切回普通会话')
              : (existingCompanion ? '伴随会话模式（未开启）：点击开启，发送后自动续接已有伴随会话' : '伴随会话模式（未开启）：点击开启，发送后创建专属伴随会话')}
            onClick={() => setCompanionMode(v => !v)}
          >
            <svg className="icon" width={18} height={18} viewBox="0 0 24 24" fill="currentColor" stroke="none" aria-hidden="true">
              <path d="M11.5 2.5c.3 0 .6.2.7.5l1.8 5.2 5.2 1.8c.3.1.5.4.5.7s-.2.6-.5.7L14 13.2l-1.8 5.2c-.1.3-.4.5-.7.5s-.6-.2-.7-.5L9 13.2l-5.2-1.8c-.3-.1-.5-.4-.5-.7s.2-.6.5-.7L9 8.2l1.8-5.2c.1-.3.4-.5.7-.5z" />
              <path d="M18.8 14.8c.2 0 .4.1.5.3l.7 2 2 .7c.2.1.3.3.3.5s-.1.4-.3.5l-2 .7-.7 2c-.1.2-.3.3-.5.3s-.4-.1-.5-.3l-.7-2-2-.7c-.2-.1-.3-.3-.3-.5s.1-.4.3-.5l2-.7.7-2c.1-.2.3-.3.5-.3z" />
            </svg>
          </button>
        )}
        {(() => {
          const stopping = !!(busy && latest)
          const stopPending = cancel.isPending || stopRequested
          const sendPending = submit.isPending || answer.isPending
          return <button
            type={stopping ? 'button' : 'submit'}
            className={`composer-action-button ${stopping ? 'stop-button' : 'send-button'}`}
            aria-label={stopping ? '取消运行' : waiting ? '发送回复' : '发送任务'}
            title={stopping
              ? (stopPending ? '正在停止…' : '停止运行')
              : (sendPending ? '正在发送…' : waiting ? '发送回复' : '发送任务')}
            aria-busy={stopping ? stopPending : sendPending}
            disabled={stopping ? stopPending : !canSend}
            onClick={stopping ? () => cancel.mutate({ id: latest.id }) : undefined}
          >
            {stopping
              ? (stopPending
                ? <Icon name="loader" size={18} className="icon-spin" />
                : <svg className="icon" width={15} height={15} viewBox="0 0 24 24" fill="currentColor" aria-hidden="true"><rect x="5" y="5" width="14" height="14" rx="3" /></svg>)
              : <Icon name={sendPending ? 'loader' : 'arrowUp'} size={20} className={sendPending ? 'icon-spin' : undefined} />}
          </button>
        })()}
      </form>
      <div className="composer-meta">
        <div className="composer-version-wrap">
          {draftRevision ? <span className="composer-version">草稿调试 · r{draftRevision}</span>
            : fixedVersion ? <select className="composer-version" aria-label="当前版本" disabled value={fixedVersion} title={fixedVersion}>
              <option value={fixedVersion}>{fixedVersionText}</option>
            </select>
            : <select className="composer-version" aria-label="Agent 版本" disabled={submit.isPending || reusingCompanion || !availableVersions.length}
              value={validVersion ? versionID : ''} onChange={event => setSelectedVersion(event.target.value)}>
              <option value="" disabled>选择 Agent 版本</option>
              {availableVersions.map(version => <option key={version.id} value={version.id}>
                {version.debug ? `调试快照 ${version.id.slice(0, 8)}` : version.label}
              </option>)}
            </select>}
        </div>
        <p className="composer-hint">Enter 发送 · Shift + Enter 换行</p>
      </div>
    </div>
    }
    {readOnly && <p className="readonly-replay">测评会话 · 只读回放</p>}
    {showDetails && session.data && <RunDetails space={space} session={session.data} runs={sorted} current={currentRun}
      chosenRun={chosenRun} onClose={closeDetails} />}
    {inspectEpisode && <EpisodeTraceDialog space={space} sessionID={inspectEpisode.sessionID} runID={inspectEpisode.runID}
      onClose={() => setInspectEpisode(null)} />}
  </section>
}

function EpisodeTraceDialog({ space, sessionID, runID, onClose }: { space: string; sessionID: string; runID: string; onClose: () => void }) {
  const dialog = useRef<HTMLDialogElement>(null)
  const epSession = useQuery({
    queryKey: ['private', space, sessionID, 'session'],
    queryFn: ({ signal }) => request<Schema['RuntimeSession']>(`/spaces/${space}/sessions/${sessionID}`, 'GET', undefined, signal),
  })
  const epRun = useQuery({
    queryKey: ['private', space, sessionID, 'run', runID],
    queryFn: ({ signal }) => request<Schema['RuntimeRun']>(`/spaces/${space}/runs/${runID}`, 'GET', undefined, signal),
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
          <Trace key={runID} space={space} sessionID={sessionID} session={epSession.data}
            runs={epRun.data ? [epRun.data] : []} focusedRunID={runID} onClose={onClose} />
        </Suspense>}
    </div>
  </dialog>
}

async function uploadAttachment(sessionURL: string, file: File) {
  const mediaType = resolveImageMediaType(file)
  if (!mediaType) throw new Error('仅支持 JPG、PNG、WebP、GIF 图片')
  const bytes = new Uint8Array(await file.arrayBuffer())
  let binary = ''
  for (let i = 0; i < bytes.length; i += 32768) binary += String.fromCharCode(...bytes.subarray(i, i + 32768))
  return request<Attachment>(`${sessionURL}/attachments`, 'POST', { name: file.name || `image.${mediaType.split('/')[1]}`, media_type: mediaType, content_base64: btoa(binary) })
}

function ChatMessage({ role, text, live, attachments, localImages, space, sessionID, contentID, pending, timestamp }: {
  role: 'user' | 'assistant'; text: string; live?: Schema['UIMessage']; attachments?: Attachment[]
  localImages?: string[]; space: string; sessionID?: string; contentID?: string; pending?: boolean; timestamp?: string
}) {
  const { showSnackbar } = useSnackbar()
  const [lightbox, setLightbox] = useState<{ src: string; name: string; download?: string } | null>(null)
  const [copied, setCopied] = useState(false)
  const copyTimer = useRef<number | null>(null)
  useEffect(() => () => {
    if (copyTimer.current !== null) window.clearTimeout(copyTimer.current)
  }, [])
  const imageAttachments = attachments?.filter(isImageAttachment) ?? []
  const fileAttachments = attachments?.filter(a => !isImageAttachment(a)) ?? []
  const formattedTime = role === 'user' ? formatMessageTime(timestamp) : ''
  const sessionQuery = sessionID ? `?session_id=${encodeURIComponent(sessionID)}` : ''
  const inlineQuery = sessionID ? `?inline=1&session_id=${encodeURIComponent(sessionID)}` : '?inline=1'
  const handleCopy = async () => {
    let value = text
    if (contentID) {
      try {
        value = await payloadText(`/spaces/${space}/payloads/${contentID}${sessionQuery}`, undefined, { maxBytes: 4 * 1024 * 1024 })
      } catch {
        value = text
      }
    }
    const ok = await copyText(value)
    if (ok) {
      setCopied(true)
      showSnackbar({ title: '已复制消息内容', icon: 'copy' })
      if (copyTimer.current !== null) window.clearTimeout(copyTimer.current)
      copyTimer.current = window.setTimeout(() => setCopied(false), 2000)
    } else {
      showSnackbar({ title: '复制失败', detail: '请手动复制消息内容', icon: 'alert', role: 'alert' })
    }
  }
  const bubble = <div className="chat-turn-content">
    {imageAttachments.length > 0 && <div className="attached-images">
      {imageAttachments.map(a => {
        const inlineURL = `/api/v1/spaces/${space}/payloads/${a.ref.object_id}${inlineQuery}`
        const downloadURL = `/api/v1/spaces/${space}/payloads/${a.ref.object_id}${sessionQuery}`
        return <button key={a.id} type="button" className="attached-image-button" title={a.name}
          onClick={() => setLightbox({ src: inlineURL, name: a.name, download: downloadURL })}>
          <img className="attached-image-thumb" src={inlineURL} alt={a.name} loading="lazy" />
        </button>
      })}
    </div>}
    {localImages && localImages.length > 0 && <div className="attached-images">
      {localImages.map((src, i) => <img key={i} className="attached-image-thumb" src={src} alt={`待发送图片 ${i + 1}`} />)}
    </div>}
    <MessageText text={text} plain={role === 'user'} live={live} />
    {fileAttachments.map(a => <a className="attached-file icon-link" key={a.id} href={`/api/v1/spaces/${space}/payloads/${a.ref.object_id}${sessionQuery}`} download><Icon name="file" size={16} />{a.name}</a>)}
    {contentID && <a className="attached-file icon-link" href={`/api/v1/spaces/${space}/payloads/${contentID}${sessionQuery}`} download><Icon name="download" size={16} />下载完整内容</a>}
    {pending && <small>正在发送…</small>}
  </div>
  return <article className={`chat-turn ${role}`}>
    {role === 'assistant' ? <>
      <span className="assistant-gutter" aria-hidden="true"><Icon name="sparkle" size={18} className="assistant-icon" /></span>
      <div className="chat-turn-content">
        {bubble}
        {live?.incomplete && <small className="assistant-incomplete">输出未完成</small>}
      </div>
    </> : <div className={`user-message-stack${copied ? ' is-copied' : ''}`}>
      {text && <div className="user-message-actions">
        <button
          type="button"
          className={`icon-button user-message-copy${copied ? ' is-copied' : ''}`}
          aria-label={copied ? '已复制消息' : '复制消息'}
          title={copied ? '已复制' : '复制消息'}
          onClick={() => { void handleCopy() }}
        >
          <Icon name={copied ? 'check' : 'copy'} size={15} />
        </button>
      </div>}
      {bubble}
      {formattedTime && <time className="user-message-time" dateTime={timestamp}>{formattedTime}</time>}
    </div>}
    {lightbox && <div className="image-lightbox" role="dialog" aria-modal="true" aria-label={lightbox.name} onClick={() => setLightbox(null)}>
      <div className="image-lightbox-body" onClick={event => event.stopPropagation()}>
        <div className="image-lightbox-bar">
          <span title={lightbox.name}>{lightbox.name}</span>
          <div className="image-lightbox-actions">
            {lightbox.download && <a className="icon-link" href={lightbox.download} download><Icon name="download" size={15} />下载原图</a>}
            <button type="button" className="icon-button" aria-label="关闭预览" onClick={() => setLightbox(null)}><Icon name="close" size={16} /></button>
          </div>
        </div>
        <img src={lightbox.src} alt={lightbox.name} />
      </div>
    </div>}
  </article>
}

function MessageText({ text, plain, live }: { text: string; plain?: boolean; live?: Schema['UIMessage'] }) {
  if (!text) return null
  if (plain || live && (!live.closed || live.incomplete)) {
    return <div className="chat-plain">{text}{live && !live.closed && !live.incomplete && <span className="typing-cursor" aria-hidden="true" />}</div>
  }
  return <Suspense fallback={<div className="chat-plain">{text}</div>}><SafeMarkdown text={text} showSource={false} /></Suspense>
}

function AssistantStepView({ space, sessionID, step, subagents }: { space: string; sessionID?: string; step: AssistantStep; subagents?: Schema['UISubagent'][] }) {
  const sessionQuery = sessionID ? `?session_id=${encodeURIComponent(sessionID)}` : ''
  return <div className="assistant-step">
    <MessageText text={step.text} live={step.live} />
    {step.live?.incomplete && <small className="assistant-incomplete">输出未完成</small>}
    {step.contentID && <a className="attached-file icon-link" href={`/api/v1/spaces/${space}/payloads/${step.contentID}${sessionQuery}`} download><Icon name="download" size={16} />下载完整内容</a>}
    <ToolActivity tools={step.tools} subagents={subagents} />
  </div>
}

function AssistantTurn({ space, sessionID, messages, state, run, isLatest }: {
  space: string; sessionID?: string; messages: Message[]; state: Schema['UIState'] | null; run?: Run; isLatest?: boolean
}) {
  const [processOpen, setProcessOpen] = useState(false)
  const { steps, processSteps, finalStep, unattached, collapseProcess, reasoningCount, toolCount } = buildAssistantTurn(messages, state, run, isLatest)
  if (!steps.length && !unattached.length) return null
  const showCollapsedProcess = collapseProcess && !!finalStep

  return <article className="chat-turn assistant">
    <span className={`assistant-gutter${showCollapsedProcess ? ' is-process-first' : ''}`} aria-hidden="true">
      <Icon name="sparkle" size={18} className="assistant-icon" />
    </span>
    <div className="chat-turn-content assistant-steps">
      {showCollapsedProcess ? <>
        <button type="button" className="assistant-process-trigger" onClick={() => setProcessOpen(true)}>
          <span>{processSummaryLabel(reasoningCount, toolCount)}</span>
          <Icon name="chevron" size={14} className="assistant-process-chevron" />
        </button>
        <AssistantStepView key={finalStep.id} space={space} sessionID={sessionID} step={finalStep} subagents={state?.subagents} />
        {processOpen && <AssistantProcessDialog
          space={space}
          sessionID={sessionID}
          processSteps={processSteps}
          unattached={unattached}
          subagents={state?.subagents}
          reasoningCount={reasoningCount}
          toolCount={toolCount}
          onClose={() => setProcessOpen(false)}
        />}
      </> : <>
        {steps.map(step => <AssistantStepView key={step.id} space={space} sessionID={sessionID} step={step} subagents={state?.subagents} />)}
        <ToolActivity tools={unattached} subagents={state?.subagents} />
      </>}
    </div>
  </article>
}

function summarizeToolArgs(raw?: string): string {
  if (!raw) return ''
  const parsed = parseJSONObject(raw)
  if (parsed) {
    for (const key of ['command', 'path', 'file_path', 'query', 'pattern', 'url', 'task']) {
      const value = parsed[key]
      if (typeof value === 'string' && value.trim()) return value.trim()
    }
  }
  return raw.replace(/\s+/g, ' ').trim()
}

function ProcessDialogToolList({ tools, subagents }: { tools: Tool[]; subagents?: Schema['UISubagent'][] }) {
  const [limit, setLimit] = useState(50)
  if (!tools.length) return null
  const subByCall = new Map(subagents?.map(s => [s.parent_call_id, s]))
  return <div className="process-tool-list">
    {tools.length > limit && <button type="button" className="secondary process-tool-more" onClick={() => setLimit(n => n + 50)}>
      <Icon name="arrowUp" size={14} />显示更早的工具调用（剩余 {tools.length - limit} 项）
    </button>}
    {tools.slice(-limit).map(t => {
      if (t.name === 'run_subagent') {
        return <SubagentToolCard key={t.id} tool={t} live={subByCall.get(t.id)} />
      }
      const argPreview = t.standard ? summarizeToolArgs(t.arguments) : ''
      const statusLabel = toolStatuses[t.status] ?? t.status
      return <details key={t.id} className="process-tool-card" data-status={t.status}>
        <summary className="process-tool-summary">
          <Icon name="chevron" size={13} className="process-tool-chevron" />
          <span className="process-tool-name">{t.name}</span>
          {argPreview && <span className="process-tool-arg" title={argPreview}>{argPreview}</span>}
          <span className="process-tool-status" data-status={t.status}>{statusLabel}</span>
        </summary>
        <div className="process-tool-detail">
          {t.standard && t.arguments ? <div className="process-tool-section">
            <div className="process-tool-label">参数</div>
            <pre>{t.arguments}</pre>
          </div> : (!t.standard && <p className="muted">完整参数可在运行详情的 Trace 中查看。</p>)}
          {t.result && <div className="process-tool-section">
            <div className="process-tool-label">结果</div>
            <pre>{t.result}</pre>
          </div>}
        </div>
      </details>
    })}
  </div>
}

function AssistantProcessDialog({ space, sessionID, processSteps, unattached, subagents, reasoningCount, toolCount, onClose }: {
  space: string
  sessionID?: string
  processSteps: AssistantStep[]
  unattached: Tool[]
  subagents?: Schema['UISubagent'][]
  reasoningCount: number
  toolCount: number
  onClose: () => void
}) {
  const dialog = useRef<HTMLDialogElement>(null)
  const sessionQuery = sessionID ? `?session_id=${encodeURIComponent(sessionID)}` : ''
  const title = reasoningCount > 0 && toolCount > 0 ? '思考与工具过程'
    : toolCount > 0 ? '工具执行过程'
      : '思考过程'
  const summaryParts: string[] = []
  if (reasoningCount > 0) summaryParts.push(`${reasoningCount} 段思考`)
  if (toolCount > 0) summaryParts.push(`${toolCount} 次工具调用`)
  const summaryBadge = summaryParts.join(' · ')
  let thoughtIndex = 0

  useEffect(() => {
    const node = dialog.current
    node?.showModal()
    return () => node?.close()
  }, [])

  return <dialog
    className="assistant-process-dialog"
    ref={dialog}
    aria-label={title}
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
    <header className="assistant-process-dialog-header">
      <div className="assistant-process-dialog-title">
        <Icon name="sparkle" size={18} className="assistant-icon" />
        <h2>{title}</h2>
        {summaryBadge && <span className="assistant-process-dialog-badge">{summaryBadge}</span>}
      </div>
      <button type="button" className="icon-button assistant-process-dialog-close" aria-label="关闭" onClick={onClose}>
        <Icon name="close" size={16} />
      </button>
    </header>
    <div className="assistant-process-dialog-body">
      {processSteps.map(step => {
        const hasThought = Boolean(step.text.trim() || step.contentID)
        const currentThought = hasThought ? ++thoughtIndex : 0
        return <div key={step.id} className="assistant-process-step">
          {hasThought && <div className="assistant-process-thought">
            {reasoningCount > 1 && <div className="assistant-process-thought-label">步骤 {currentThought} · 思考过程</div>}
            <MessageText text={step.text} live={step.live} />
            {step.live?.incomplete && <small className="assistant-incomplete">输出未完成</small>}
            {step.contentID && <a className="attached-file icon-link" href={`/api/v1/spaces/${space}/payloads/${step.contentID}${sessionQuery}`} download><Icon name="download" size={16} />下载完整内容</a>}
          </div>}
          <ProcessDialogToolList tools={step.tools} subagents={subagents} />
        </div>
      })}
      <ProcessDialogToolList tools={unattached} subagents={subagents} />
    </div>
  </dialog>
}

function PastRunPlan({ space, runID }: { space: string; runID: string }) {
  const plan = useQuery({
    queryKey: ['private', space, 'run', runID, 'plan'],
    queryFn: ({ signal }) => request<Schema['RuntimePlan']>(`/spaces/${space}/runs/${runID}/plan`, 'GET', undefined, signal),
    staleTime: Infinity,
    retry: false,
  })
  if (!plan.data?.steps.length) return null
  return <div className="run-output"><RunPlan plan={plan.data} /></div>
}

function parseJSONObject(raw?: string): Record<string, unknown> | null {
  if (!raw) return null
  try {
    const parsed: unknown = JSON.parse(raw)
    return parsed && typeof parsed === 'object' && !Array.isArray(parsed) ? parsed as Record<string, unknown> : null
  } catch {
    return null
  }
}

function formatCompactTokens(usage?: { input_tokens?: number | null; output_tokens?: number | null }): string {
  if (!usage) return ''
  const total = (usage.input_tokens ?? 0) + (usage.output_tokens ?? 0)
  if (!total) return ''
  return total >= 1000 ? `${(total / 1000).toFixed(1)}K tokens` : `${total} tokens`
}

function SubagentToolCard({ tool, live }: { tool: Tool; live?: Schema['UISubagent'] }) {
  const args = parseJSONObject(tool.arguments)
  const res = parseJSONObject(tool.result)
  const data = res && res.data && typeof res.data === 'object' && !Array.isArray(res.data)
    ? res.data as Record<string, unknown>
    : null
  const agentAlias = live?.agent_alias || (typeof data?.agent_alias === 'string' && data.agent_alias) || (typeof args?.subagent === 'string' && args.subagent) || ''
  const resumedFrom = live?.resumed_from || (typeof data?.resumed_from === 'string' && data.resumed_from) || (typeof args?.resume_id === 'string' && args.resume_id) || ''
  const subagentId = live?.subagent_id || (typeof data?.subagent_id === 'string' && data.subagent_id) || ''
  const role = live?.role || (typeof data?.role === 'string' && data.role) || (typeof args?.role === 'string' && args.role) || (agentAlias ? `@${agentAlias}` : 'Sub-Agent')
  const mode = live?.mode || (typeof data?.mode === 'string' && data.mode) || (typeof args?.mode === 'string' && args.mode) || 'read_only'
  const task = typeof args?.task === 'string' ? args.task : ''
  const summary = typeof data?.summary === 'string' ? data.summary : ''
  const errCode = (typeof data?.error === 'string' && data.error) || live?.error || (typeof res?.error === 'string' ? res.error : '')
  const errDetail = typeof data?.error_detail === 'string' ? data.error_detail : ''
  const steps = typeof data?.steps_used === 'number' ? data.steps_used : live?.steps_completed
  const durationMs = typeof data?.duration_ms === 'number' ? data.duration_ms : live?.duration_ms
  const usage = (data?.usage && typeof data.usage === 'object' ? data.usage : live?.usage) as { input_tokens?: number | null; output_tokens?: number | null } | undefined
  const touched = Array.isArray(data?.touched_files) ? data.touched_files.filter((x): x is string => typeof x === 'string') : []
  const statusText = live?.status === 'running' || tool.status === 'running'
    ? `运行中${steps ? ` · 第 ${steps} 步` : ''}${live?.active_tool ? ` · ${live.active_tool}` : ''}`
    : toolStatuses[tool.status] ?? tool.status
  const tokensText = formatCompactTokens(usage)
  const durationText = typeof durationMs === 'number' && durationMs > 0
    ? (durationMs >= 1000 ? `${(durationMs / 1000).toFixed(1)}s` : `${durationMs}ms`)
    : ''

  return <details className="subagent-card" data-status={live?.status ?? tool.status}>
    <summary className="subagent-card-summary">
      <Icon name="bot" size={14} />
      <strong className="subagent-card-role">{role}</strong>
      {agentAlias && role !== `@${agentAlias}` && <span className="subagent-mode-badge is-alias">@{agentAlias}</span>}
      {resumedFrom && <span className="subagent-mode-badge is-resumed">续聊</span>}
      <span className={`subagent-mode-badge is-${mode}`}>{mode === 'workspace' ? '工作区' : '只读'}</span>
      <span className="subagent-card-meta">
        {statusText}
        {typeof steps === 'number' && steps > 0 && tool.status !== 'running' && ` · ${steps} 步`}
        {durationText && ` · ${durationText}`}
        {tokensText && ` · ${tokensText}`}
      </span>
    </summary>
    <div className="subagent-card-body">
      {(subagentId || resumedFrom) && <div className="subagent-card-id-row">
        {subagentId && <code>ID: {subagentId}</code>}
        {resumedFrom && <span>续聊自 <code>{resumedFrom}</code></span>}
      </div>}
      {task && <div className="subagent-card-section">
        <div className="subagent-card-label">委派任务</div>
        <div className="chat-plain">{task}</div>
      </div>}
      {touched.length > 0 && <div className="subagent-card-section">
        <div className="subagent-card-label">修改文件</div>
        <div className="subagent-files">{touched.map(file => <code key={file}>{file}</code>)}</div>
      </div>}
      {errCode && <div className="subagent-card-error" role="alert">
        {errCode}{errDetail ? `：${errDetail}` : ''}
      </div>}
      {summary ? <div className="subagent-card-section">
        <div className="subagent-card-label">返回结论</div>
        <Suspense fallback={<div className="chat-plain">{summary}</div>}><SafeMarkdown text={summary} showSource={false} /></Suspense>
      </div> : (tool.result && !errCode && <pre>{tool.result}</pre>)}
    </div>
  </details>
}

function ToolActivity({ tools, subagents }: { tools: Tool[]; subagents?: Schema['UISubagent'][] }) {
  const [limit, setLimit] = useState(50)
  if (!tools.length) return null
  const subByCall = new Map(subagents?.map(s => [s.parent_call_id, s]))
  return <details className="tool-activity" open={tools.some(t => t.name === 'run_subagent' && t.status === 'running')}>
    <summary><Icon name="chevron" size={14} />工具调用 · {tools.length}</summary>
    {tools.length > limit && <button className="secondary" onClick={() => setLimit(n => n + 50)}><Icon name="arrowUp" size={15} />显示更早的工具调用</button>}
    {tools.slice(-limit).map(t => t.name === 'run_subagent'
      ? <SubagentToolCard key={t.id} tool={t} live={subByCall.get(t.id)} />
      : <details key={t.id}>
        <summary>{t.name} · {toolStatuses[t.status] ?? t.status}</summary>
        {t.standard ? <pre>{t.arguments}</pre> : <p className="muted">完整参数可在运行详情的 Trace 中查看。</p>}
        {t.result && <pre>{t.result}</pre>}
      </details>)}
  </details>
}

const planStatuses: Record<Schema['RuntimePlan']['steps'][number]['status'], string> = {
  pending: '待处理',
  in_progress: '进行中',
  completed: '已完成',
  skipped: '已跳过',
}

function RunPlan({ plan }: { plan: Schema['RuntimePlan'] }) {
  const [open, setOpen] = useState(true)
  const total = plan.steps.length
  const resolved = plan.steps.filter(step => step.status === 'completed' || step.status === 'skipped').length
  const active = plan.steps.find(step => step.status === 'in_progress')
  const allDone = total > 0 && resolved === total
  const percent = total > 0 ? Math.round((resolved / total) * 100) : 0

  return <aside aria-label="当前运行计划" className="run-plan" data-complete={allDone ? 'true' : undefined}>
    <div className="run-plan-progress" aria-hidden="true">
      <div className="run-plan-progress-fill" style={{ width: `${percent}%` }} />
    </div>
    <button type="button" className="run-plan-head" aria-expanded={open} onClick={() => setOpen(v => !v)}>
      <span className="run-plan-lead-icon"><Icon name="list" size={16} /></span>
      <strong className="run-plan-title">任务计划</strong>
      <span className={`run-plan-count${allDone ? ' is-done' : active ? ' is-running' : ''}`}>{resolved}/{total}</span>
      {!open && active && <span className="run-plan-summary">· {active.title}</span>}
      {!open && !active && allDone && <span className="run-plan-summary is-done">· 全部完成</span>}
      <span className="run-plan-meta">
        <span className="run-plan-revision">修订 {plan.revision}</span>
        <Icon name="chevron" size={15} className="run-plan-chevron" />
      </span>
    </button>
    {open && <ol className="run-plan-list">{plan.steps.map(step => <li key={step.id} className={`run-plan-step is-${step.status}`}>
      <span className="run-plan-step-icon" aria-hidden="true">
        {step.status === 'completed' && <span className="run-plan-badge is-completed"><Icon name="check" size={11} /></span>}
        {step.status === 'in_progress' && <span className="run-plan-dot-active" />}
        {step.status === 'skipped' && <span className="run-plan-badge is-skipped"><Icon name="minus" size={10} /></span>}
        {step.status === 'pending' && <span className="run-plan-ring" />}
      </span>
      <span className="run-plan-step-text">
        <span className="sr-only">{planStatuses[step.status]} · </span>
        <span className="run-plan-step-title">{step.title}</span>
      </span>
      {step.status === 'in_progress' && <span className="run-plan-tag is-running" aria-hidden="true">进行中</span>}
      {step.status === 'skipped' && <span className="run-plan-tag is-skipped" aria-hidden="true">已跳过</span>}
    </li>)}</ol>}
  </aside>
}

function RunActivity({ state, showTools }: { state: Schema['UIState'] | null; showTools?: boolean }) {
  if (!state || !state.plan && !state.artifacts.length && !(showTools && state.tools.length)) return null
  return <div className="run-output">
    {state.plan && <RunPlan plan={state.plan} />}
    {showTools && <ToolActivity tools={state.tools} subagents={state.subagents} />}
    {state.artifacts.length > 0 && <div className="run-artifacts">{state.artifacts.map(a => <a key={a.id} href={a.download_url} download
      aria-label={`下载 ${a.name}`} title={`下载 ${a.name}`}>
      <Icon name="file" size={22} />
      <span><strong>{a.name}</strong><small>{a.media_type}</small></span>
      <Icon name="download" size={20} />
    </a>)}</div>}
  </div>
}

function RunDetails({ space, session, chosenRun, runs, current, onClose }: {
  space: string; session: Schema['RuntimeSession']; chosenRun: string; runs: Run[]; current?: Run
  onClose: () => void
}) {
  const dialog = useRef<HTMLDialogElement>(null)
  const mergedRuns = runs.map(run => current && run.id === current.id ? current : run)
  if (current && !mergedRuns.some(run => run.id === current.id)) {
    mergedRuns.unshift(current)
  }
  useEffect(() => {
    const node = dialog.current
    node?.showModal()
    return () => node?.close()
  }, [])
  return <dialog
    className="run-details-dialog run-details-drawer"
    ref={dialog}
    aria-labelledby="run-details-heading"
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
    <div className="run-drawer-body">
      <Suspense
        fallback={(
          <>
            <div className="run-drawer-header">
              <header>
                <h2 id="run-details-heading" className="icon-link"><Icon name="activity" size={21} />运行详情</h2>
                <button type="button" className="secondary" onClick={onClose}><Icon name="close" />关闭</button>
              </header>
            </div>
            <p className="session-loading" role="status">正在载入 Trace…</p>
          </>
        )}
      >
        <Trace
          key={session.id}
          space={space}
          sessionID={session.id}
          session={session}
          runs={mergedRuns}
          focusedRunID={chosenRun || undefined}
          onClose={onClose}
        />
      </Suspense>
    </div>
  </dialog>
}

function CopyIDButton({ label, value, icon = false }: { label: string; value: string; icon?: boolean }) {
  const { showSnackbar } = useSnackbar()
  const copy = async () => {
    try {
      await navigator.clipboard.writeText(value)
      showSnackbar({ title: `已复制${label} ID`, detail: value, icon: 'copy' })
    } catch {
      showSnackbar({ title: '复制失败', detail: `请手动复制${label} ID`, icon: 'alert', role: 'alert' })
    }
  }
  const title = `复制${label} ID`
  return <button type="button" className={icon ? 'icon-button conversation-copy-id' : 'secondary'}
    aria-label={title} title={icon ? title : undefined} onClick={copy}>
    <Icon name="copy" size={17} />{!icon && '复制'}
  </button>
}
