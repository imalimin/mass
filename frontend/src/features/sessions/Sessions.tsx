import { Link, Navigate, NavLink, useLocation, useNavigate, useParams } from 'react-router-dom'
import { useEffect, useRef, useState } from 'react'
import { createPortal } from 'react-dom'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { agentSessionsPath, creativitySessionPath, spacePath } from '../../app/routes'
import { FormDialog } from '../../components/FormDialog'
import { Icon } from '../../components/Icon'
import { list, request, type Schema } from '../../lib/api'
import { Conversation } from './Conversation'
import { WorkspaceFiles } from './WorkspaceFiles'
import './sessions.css'

const timestampFraction = (time: string) => (time.match(/\.(\d+)/)?.[1] ?? '').padEnd(9, '0')
const compareTimestampDesc = (a: string, b: string) => {
  const ta = Date.parse(a), tb = Date.parse(b)
  const diff = (Number.isNaN(tb) ? 0 : tb) - (Number.isNaN(ta) ? 0 : ta)
  return diff || timestampFraction(b).localeCompare(timestampFraction(a))
}

export function SessionWorkspace({ space }: { space: string }) {
  const { agentId = '', sessionId = '' } = useParams()
  return <AgentConversations key={agentId} space={space} agentID={agentId} sessionID={sessionId} />
}

function AgentConversations({ space, agentID, sessionID }: { space: string; agentID: string; sessionID: string }) {
  const { state } = useLocation() as { state?: { creativitySessionID?: string } }
  const navigate = useNavigate()
  const queryClient = useQueryClient()
  const creativitySessionID = sessionID ? state?.creativitySessionID : undefined
  const [startedSession, setStartedSession] = useState('')
  const [draftNumber, setDraftNumber] = useState(0)
  const [menuSessionID, setMenuSessionID] = useState('')
  const [deleteTarget, setDeleteTarget] = useState<Schema['RuntimeSession'] | null>(null)
  const startNew = () => {
    setStartedSession('')
    setDraftNumber(n => n + 1)
  }
  const current = useQuery({
    queryKey: ['private', space, sessionID, 'session'],
    queryFn: ({ signal }) => request<Schema['RuntimeSession']>(`/spaces/${space}/sessions/${sessionID}`, 'GET', undefined, signal),
    enabled: !!sessionID,
  })
  const sharedAgent = current.data?.agent_source_space_id
    ? { id: agentID, name: current.data.agent_name ?? agentID, archived: false }
    : undefined
  const agent = useQuery({
    queryKey: ['private', space, 'agent', agentID, 'draft'],
    queryFn: ({ signal }) => request<Schema['DefinitionDraft']>(`/spaces/${space}/agents/${agentID}/draft`, 'GET', undefined, signal),
    enabled: !sessionID || !!current.data && !sharedAgent,
  })
  const fixedDraftAgent = current.data?.draft_revision
    ? { id: agentID, name: current.data.agent_name ?? agentID, archived: false }
    : undefined
  const conversationAgent = sharedAgent ?? fixedDraftAgent ?? agent.data
  const me = useQuery({
    queryKey: ['me'],
    queryFn: ({ signal }) => request<Schema['User']>('/auth/me', 'GET', undefined, signal),
    retry: false,
  })
  const sessions = useQuery({
    queryKey: ['private', space, 'sessions', agentID, me.data?.id ?? ''],
    queryFn: ({ signal }) => list<Schema['RuntimeSession']>(`/spaces/${space}/agents/${agentID}/sessions`, signal),
    enabled: !creativitySessionID && me.isSuccess,
    refetchInterval: q => q.state.error ? false : 5000,
  })
  const recent = [...(sessions.data ?? [])].sort((a, b) =>
    compareTimestampDesc(a.updated_at || a.created_at, b.updated_at || b.created_at) || b.id.localeCompare(a.id),
  )
  const existingCompanion = me.data ? recent.find(s => s.kind === 'companion_primary' && s.actor_id === me.data.id) : undefined
  const allowCompanion = !creativitySessionID && !sharedAgent && !!agent.data && !agent.data.archived
  if (sessionID && !creativitySessionID && current.data?.creativity) {
    return <Navigate replace to={creativitySessionPath(space, sessionID)} />
  }
  const handleDeleted = (deleted: Schema['RuntimeSession']) => {
    setDeleteTarget(null)
    setMenuSessionID('')
    queryClient.removeQueries({ queryKey: ['private', space, deleted.id] })
    void queryClient.invalidateQueries({ queryKey: ['private', space, 'sessions', agentID] })
    if (startedSession === deleted.id) setStartedSession('')
    if (sessionID === deleted.id) {
      startNew()
      navigate(agentSessionsPath(space, agentID), { replace: true })
    }
  }
  return <div className={creativitySessionID ? 'session-workspace' : 'session-workspace session-workspace--history'}>
    {!creativitySessionID && <div className="session-back"><Link className="text-link icon-link" to={spacePath(space, 'agents')}
      aria-label="← Agents"><Icon name="arrowLeft" />Agents</Link></div>}
    {!creativitySessionID && <nav aria-label="会话列表" className="session-rail">
      <div className="session-rail-top">
        {!sharedAgent && agent.data && !agent.data.archived && <NavLink end to={agentSessionsPath(space, agentID)} aria-label="新建会话"
          onClick={startNew}><Icon name="plus" />新建会话</NavLink>}
      </div>
      <div className="session-links">
        <h2>历史会话</h2>
        {recent.map(s => <div key={s.id} className={`session-item${s.id === sessionID ? ' is-active' : ''}${menuSessionID === s.id ? ' is-menu-open' : ''}`}>
          <NavLink to={s.creativity ? creativitySessionPath(space, s.id) : agentSessionsPath(space, agentID, s.id)} end
            onClick={() => { if (s.id !== sessionID) setStartedSession('') }} title={s.title ? `${s.title} (${s.id})` : s.id}>
            <Icon name={s.kind === 'companion_primary' ? 'sparkle' : 'chat'} size={16} />
            <span>{s.title || s.id}{s.draft_revision && <small>草稿调试</small>}{s.workspace_error && <small>文件待恢复</small>}</span>
          </NavLink>
          <SessionItemMenu
            session={s}
            open={menuSessionID === s.id}
            onOpenChange={open => setMenuSessionID(open ? s.id : '')}
            onDelete={() => setDeleteTarget(s)}
          />
        </div>)}
        {sessions.isPending && <p role="status">正在读取会话…</p>}
        {sessions.data?.length === 0 && <p>还没有会话</p>}
        {sessions.error && <p role="alert">{sessions.error.message}</p>}
      </div>
    </nav>}
    <WorkspaceFiles space={space} sessionID={sessionID} isCompanion={current.data?.kind === 'companion_primary'}>
      {workspaceToggle => conversationAgent ? <Conversation key={!sessionID || sessionID === startedSession ? `draft-${draftNumber}` : sessionID} space={space}
        agent={conversationAgent} sessionID={sessionID} onCreated={setStartedSession} workspaceToggle={workspaceToggle}
        allowCompanion={allowCompanion} existingCompanion={existingCompanion}
        back={creativitySessionID && <Link className="text-link icon-link" to={creativitySessionPath(space, creativitySessionID)}
          aria-label="← 返回创意会话"><Icon name="arrowLeft" />返回创意会话</Link>} />
        : <p className="session-loading" role={current.error || agent.error ? 'alert' : 'status'}>{(current.error || agent.error)?.message ?? '正在读取会话…'}</p>}
    </WorkspaceFiles>
    {deleteTarget && <DeleteSessionDialog
      space={space}
      session={deleteTarget}
      onClose={() => setDeleteTarget(null)}
      onDeleted={() => handleDeleted(deleteTarget)}
    />}
  </div>
}

function SessionItemMenu({ session, open, onOpenChange, onDelete }: {
  session: Schema['RuntimeSession']
  open: boolean
  onOpenChange: (open: boolean) => void
  onDelete: () => void
}) {
  const [pos, setPos] = useState<{ top: number; left: number } | null>(null)
  const triggerRef = useRef<HTMLButtonElement>(null)
  const menuRef = useRef<HTMLDivElement>(null)
  const label = session.title || session.id

  useEffect(() => {
    if (!open) return
    const close = () => onOpenChange(false)
    const onPointerDown = (event: PointerEvent) => {
      const target = event.target as Node | null
      if (triggerRef.current?.contains(target) || menuRef.current?.contains(target)) return
      close()
    }
    const onKeyDown = (event: KeyboardEvent) => {
      if (event.key === 'Escape') {
        close()
        triggerRef.current?.focus({ preventScroll: true })
      }
    }
    window.addEventListener('pointerdown', onPointerDown)
    window.addEventListener('keydown', onKeyDown)
    window.addEventListener('resize', close)
    window.addEventListener('scroll', close, true)
    return () => {
      window.removeEventListener('pointerdown', onPointerDown)
      window.removeEventListener('keydown', onKeyDown)
      window.removeEventListener('resize', close)
      window.removeEventListener('scroll', close, true)
    }
  }, [open, onOpenChange])

  const toggle = (event: React.MouseEvent<HTMLButtonElement>) => {
    event.preventDefault()
    event.stopPropagation()
    if (open) {
      onOpenChange(false)
      return
    }
    const rect = triggerRef.current?.getBoundingClientRect()
    if (!rect) return
    const menuWidth = 132
    const menuHeight = 48
    const below = rect.bottom + 6 + menuHeight <= window.innerHeight
    const left = Math.min(Math.max(8, rect.left), Math.max(8, window.innerWidth - menuWidth - 8))
    setPos({
      top: below ? rect.bottom + 6 : Math.max(8, rect.top - menuHeight - 6),
      left,
    })
    onOpenChange(true)
  }

  return <>
    <button
      ref={triggerRef}
      type="button"
      className="icon-button session-menu-trigger"
      aria-haspopup="menu"
      aria-expanded={open}
      aria-label={`更多操作 ${label}`}
      title="更多操作"
      onClick={toggle}
    >
      <Icon name="more" size={15} />
    </button>
    {open && pos && createPortal(
      <div
        ref={menuRef}
        className="skill-action-menu"
        role="menu"
        aria-label={`${label} 操作`}
        style={{ top: pos.top, left: pos.left }}
      >
        <button
          type="button"
          role="menuitem"
          className="skill-menu-item danger"
          onClick={() => { onOpenChange(false); onDelete() }}
        >
          <Icon name="trash" size={15} />删除会话
        </button>
      </div>,
      document.body,
    )}
  </>
}

function DeleteSessionDialog({ space, session, onClose, onDeleted }: {
  space: string
  session: Schema['RuntimeSession']
  onClose: () => void
  onDeleted: () => void
}) {
  const label = session.title || session.id
  const remove = useMutation({
    mutationFn: () => request<void>(`/spaces/${space}/sessions/${session.id}`, 'DELETE'),
    onSuccess: onDeleted,
  })
  return <FormDialog title="删除会话" pending={remove.isPending} close={onClose}>{dismiss =>
    <div className="skill-delete-dialog">
      <div className="skill-delete-warning">
        <Icon name="alert" size={16} />
        <span>删除后无法恢复，确定要删除「{label}」吗？</span>
      </div>
      {remove.error && <p role="alert">{remove.error.message}</p>}
      <div className="dialog-actions">
        <button type="button" className="secondary" disabled={remove.isPending} onClick={dismiss}><Icon name="close" />取消</button>
        <button type="button" className="danger" disabled={remove.isPending} onClick={() => remove.mutate()}>
          <Icon name={remove.isPending ? 'loader' : 'trash'} size={15} className={remove.isPending ? 'icon-spin' : undefined} />
          {remove.isPending ? '正在删除…' : '确认删除'}
        </button>
      </div>
    </div>
  }</FormDialog>
}

export function LegacySession({ space }: { space: string }) {
  const { sessionId = '' } = useParams(), { search } = useLocation()
  const session = useQuery({
    queryKey: ['private', space, sessionId, 'session'],
    queryFn: ({ signal }) => request<Schema['RuntimeSession']>(`/spaces/${space}/sessions/${sessionId}`, 'GET', undefined, signal),
  })
  if (session.data) return <Navigate replace to={(session.data.creativity ? creativitySessionPath(space, sessionId)
    : agentSessionsPath(space, session.data.definition_id, sessionId)) + search} />
  return <p className="session-loading" role={session.error ? 'alert' : 'status'}>{session.error?.message ?? '正在读取会话…'}</p>
}
