import { Link, useNavigate, useParams, useSearchParams } from 'react-router-dom'
import Markdown from 'react-markdown'
import remarkGfm from 'remark-gfm'
import { agentSessionsPath, creativitySessionPath } from '../../app/routes'
import { FormDialog } from '../../components/FormDialog'
import { Icon } from '../../components/Icon'
import { useSnackbar } from '../../components/Snackbar'
import { WorkspaceListTable, WorkspaceListToolbar } from '../../components/WorkspaceList'
import { useEffect, useMemo, useRef, useState } from 'react'
import { createPortal } from 'react-dom'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { APIError, list, newRequestKey, request, type Schema } from '../../lib/api'
import { sortByTimestampDesc } from '../../lib/sort'
import { AgentEditor } from './AgentEditor'
import { DeleteSkillDialog, SkillEditor } from './SkillEditor'

type Kind = 'agent' | 'skill'
type Draft = Schema['DefinitionDraft']
const errorText = (e: unknown) => e instanceof Error ? e.message : '操作未完成'
const definitionNamePattern = String.raw`[a-z][a-z0-9_\-]{0,63}`
const definitionNameHint = '以小写英文字母开头，最多 64 个字符，可使用小写英文字母、数字、连字符（-）和下划线（_）。'
const definitionDate = new Intl.DateTimeFormat('sv-SE')
const skillHourParts = new Intl.DateTimeFormat('sv-SE', {
  year: 'numeric', month: '2-digit', day: '2-digit', hour: '2-digit', hourCycle: 'h23',
})
const formatSkillUpdatedHour = (value: string) => {
  const parts = Object.fromEntries(skillHourParts.formatToParts(new Date(value)).map(p => [p.type, p.value]))
  return `${parts.year}-${parts.month}-${parts.day} ${parts.hour}:00`
}
const formatAssetSize = (size: number) => {
  if (size < 1024) return `${size} B`
  if (size < 1024 * 1024) return `${(size / 1024).toFixed(1)} KB`
  return `${(size / (1024 * 1024)).toFixed(1)} MB`
}
export function Catalog({ space, kind }: { space: Schema['Space']; kind: Kind }) {
  const { definitionId: selected = '' } = useParams(), navigate = useNavigate()
  const [searchParams, setSearchParams] = useSearchParams()
  const { showSnackbar } = useSnackbar()
  const [name, setName] = useState('')
  const [creating, setCreating] = useState(false)
  const [copiedId, setCopiedId] = useState<string | null>(null)
  const [deleteSkill, setDeleteSkill] = useState<Schema['Definition'] | null>(null)
  const [deleteAgent, setDeleteAgent] = useState<Schema['Definition'] | null>(null)
  const [viewingBuiltin, setViewingBuiltin] = useState<Schema['Definition'] | null>(null)
  const [togglingBuiltinId, setTogglingBuiltinId] = useState<string | null>(null)
  const copyTimer = useRef<number | null>(null)
  const importInput = useRef<HTMLInputElement>(null)
  const skillTab = kind === 'skill' && searchParams.get('tab') === 'builtin' ? 'builtin' : 'custom'
  const setSkillTab = (next: 'custom' | 'builtin') => {
    const updated = new URLSearchParams(searchParams)
    if (next === 'builtin') updated.set('tab', 'builtin')
    else updated.delete('tab')
    setSearchParams(updated, { replace: true })
  }
  useEffect(() => () => {
    if (copyTimer.current !== null) window.clearTimeout(copyTimer.current)
  }, [])
  const copyAgentId = async (id: string) => {
    let copied = false
    if (navigator.clipboard?.writeText) {
      try {
        await navigator.clipboard.writeText(id)
        copied = true
      } catch {
        copied = false
      }
    }
    if (!copied) {
      const textarea = document.createElement('textarea')
      textarea.value = id
      textarea.style.position = 'fixed'
      textarea.style.opacity = '0'
      document.body.appendChild(textarea)
      textarea.select()
      try {
        copied = document.execCommand('copy')
      } finally {
        document.body.removeChild(textarea)
      }
    }
    if (copied) {
      setCopiedId(id)
      showSnackbar({ title: '已复制 Agent ID', detail: id, icon: 'copy' })
      if (copyTimer.current !== null) window.clearTimeout(copyTimer.current)
      copyTimer.current = window.setTimeout(() => {
        setCopiedId(current => current === id ? null : current)
      }, 2000)
    } else {
      showSnackbar({ title: '复制失败', detail: '请手动复制 Agent ID', icon: 'alert', role: 'alert' })
    }
  }
  const client = useQueryClient(), base = `/spaces/${space.id}/${kind}s`
  const creativityBase = `/spaces/${space.id}/creativity`
  const availability = useQuery({
    queryKey: ['private', space.id, 'creativity'], enabled: kind === 'agent',
    queryFn: ({ signal }) => request<Schema['CreativityAvailability']>(creativityBase, 'GET', undefined, signal),
  })
  const iterationKey = useRef<{ target: string; key: string } | null>(null)
  const iterate = useMutation({
    mutationFn: (target: string) => {
      if (iterationKey.current?.target !== target) iterationKey.current = { target, key: newRequestKey() }
      return request<Schema['RuntimeSession']>(`${creativityBase}/sessions`, 'POST', {
        idempotency_key: iterationKey.current.key, target_agent_id: target,
      })
    },
    onSuccess: session => {
      iterationKey.current = null
      client.setQueryData(['private', space.id, session.id, 'session'], session)
      navigate(creativitySessionPath(space.id, session.id))
    },
    onError: error => {
      if (error instanceof APIError && error.code === 'iteration_draft_changed') iterationKey.current = null
    },
  })
  const iterationButton = (id: string, name?: string) => {
    const pending = iterate.isPending && iterate.variables === id
    const label = pending ? '正在恢复…' : '在创意中迭代'
    return <button type="button" className={name ? 'icon-button agent-action' : 'secondary'}
      disabled={!availability.data?.available || iterate.isPending} aria-label={name ? `在创意中迭代 ${name}` : undefined}
      title={name ? label : undefined} aria-busy={pending} onClick={() => iterate.mutate(id)}>
      <Icon name={pending ? 'loader' : 'branch'} className={pending ? 'icon-spin' : undefined} />{!name && label}
    </button>
  }
  const isAgent = kind === 'agent', kindLabel = isAgent ? 'Agent' : 'Skill'
  const query = useQuery({
    queryKey: ['private', space.id, kind, 'list'],
    queryFn: ({ signal }) => list<Schema['Definition']>(base, signal),
    enabled: !selected && (isAgent || skillTab === 'custom'),
    refetchInterval: q => q.state.error ? false : 5000,
  })
  const builtinQuery = useQuery({
    queryKey: ['private', space.id, 'skill', 'builtin'],
    queryFn: ({ signal }) => list<Schema['Definition']>(`${base}?source=builtin`, signal),
    enabled: !selected && !isAgent && skillTab === 'builtin',
    refetchInterval: q => q.state.error ? false : 5000,
  })
  const toggleBuiltin = useMutation({
    mutationFn: ({ skill, enabled }: { skill: Schema['Definition']; enabled: boolean }) =>
      request<Schema['Definition']>(`${base}/${skill.id}/enabled`, 'PUT', { enabled }),
    onMutate: async ({ skill, enabled }) => {
      setTogglingBuiltinId(skill.id)
      const key = ['private', space.id, 'skill', 'builtin']
      await client.cancelQueries({ queryKey: key })
      const previous = client.getQueryData<Schema['Definition'][]>(key)
      if (previous) {
        client.setQueryData<Schema['Definition'][]>(key, previous.map(item =>
          item.id === skill.id ? { ...item, enabled, archived: !enabled } : item,
        ))
      }
      return { previous }
    },
    onSuccess: updated => {
      const key = ['private', space.id, 'skill', 'builtin']
      const label = updated.title || updated.name
      const enabled = updated.enabled ?? !updated.archived
      client.setQueryData<Schema['Definition'][]>(key, current =>
        current ? current.map(item => item.id === updated.id ? updated : item) : current,
      )
      showSnackbar({
        title: enabled ? `已开启内置 Skill「${label}」` : `已关闭内置 Skill「${label}」`,
        icon: 'check',
      })
    },
    onError: (error, _vars, context) => {
      if (context?.previous) {
        client.setQueryData(['private', space.id, 'skill', 'builtin'], context.previous)
      }
      showSnackbar({ title: '切换内置 Skill 状态失败', detail: errorText(error), icon: 'alert', role: 'alert' })
    },
    onSettled: () => {
      setTogglingBuiltinId(null)
    },
  })
  const refresh = () => { void client.invalidateQueries({ queryKey: ['private', space.id] }) }
  const select = (id: string) => navigate(`${base}/${id}`)
  const items = useMemo(
    () => sortByTimestampDesc(query.data ?? [], item => item.updated_at),
    [query.data],
  )
  const create = useMutation({
    mutationFn: () => request<Draft>(base, 'POST', { name }),
    onSuccess: d => {
      setCreating(false)
      showSnackbar({ title: `已创建 ${kindLabel}「${d.name}」`, icon: 'check' })
      select(d.id)
      setName('')
      refresh()
    },
  })
  const importSkill = useMutation({
    mutationFn: (file: File) => request<Draft>(`${base}/import?${new URLSearchParams({ filename: file.name })}`, 'POST', new Blob([file], { type: 'application/zip' })),
    onSuccess: d => {
      showSnackbar({ title: `已导入 Skill「${d.name}」`, icon: 'check' })
      select(d.id)
      refresh()
    },
  })
  const iterationNotice = <>
    {kind === 'agent' && availability.data && !availability.data.available && <p className="muted">创作 Agent 暂不可用，无法开始创意迭代。</p>}
    {(iterate.error || availability.error) && <p role="alert">{(iterate.error || availability.error)?.message}</p>}
  </>
  const columns = isAgent ? ['名称', 'ID', '最新版本', '更新日期', '迭代', '对话', '操作'] : ['名称', '最新版本', '更新时间', '操作']
  const builtinItems = builtinQuery.data ?? []
  const isBuiltinTab = !isAgent && skillTab === 'builtin'
  if (!selected) return <section aria-label={`${kindLabel}s`}>
    <WorkspaceListToolbar space={space} name={`${kindLabel}s`}>
      {!isBuiltinTab && !isAgent && <button type="button" className="secondary" disabled={importSkill.isPending || create.isPending}
        onClick={() => importInput.current?.click()}><Icon name={importSkill.isPending ? 'loader' : 'upload'} className={importSkill.isPending ? 'icon-spin' : undefined} />{importSkill.isPending ? '正在导入…' : '导入 Skill ZIP'}</button>}
      {!isBuiltinTab && <button type="button" disabled={importSkill.isPending} onClick={() => setCreating(true)}><Icon name="plus" />创建 {kindLabel}</button>}
    </WorkspaceListToolbar>
    {!isAgent && <div className="skill-source-tabs" role="tablist" aria-label="Skill 来源">
      <button type="button" role="tab" className="skill-source-tab"
        aria-selected={skillTab === 'custom'} onClick={() => setSkillTab('custom')}>自定义 Skill</button>
      <button type="button" role="tab" className="skill-source-tab"
        aria-selected={skillTab === 'builtin'} onClick={() => setSkillTab('builtin')}>内置 Skill</button>
    </div>}
    {!isAgent && <input ref={importInput} type="file" accept=".zip" aria-label="Skill ZIP 文件" hidden onChange={event => {
      const file = event.currentTarget.files?.[0]
      event.currentTarget.value = ''
      if (file) importSkill.mutate(file)
    }} />}
    {iterationNotice}
    {isBuiltinTab ? <>
      {builtinQuery.error && <p role="alert">{errorText(builtinQuery.error)}</p>}
      {builtinQuery.isPending && <p role="status">正在读取内置 Skill…</p>}
      {builtinQuery.data?.length === 0 && <p className="muted">当前服务未配置内置 Skill。</p>}
      {!!builtinItems.length && <WorkspaceListTable label="内置 Skill 列表" columns={['名称', '简介', '版本', '启用状态']} className="builtin-skill-table"
        columnGroup={<colgroup><col className="builtin-skill-name-column" /><col /><col className="builtin-skill-version-column" /><col className="builtin-skill-toggle-column" /></colgroup>}>
        {builtinItems.map(d => {
          const enabled = d.enabled ?? !d.archived
          const busy = toggleBuiltin.isPending && togglingBuiltinId === d.id
          const displayName = d.title || d.name
          return <tr key={d.id}>
            <td>
              <button type="button" className="workspace-list-name builtin-skill-name-btn" onClick={() => setViewingBuiltin(d)}>
                <span>{displayName}</span>
                {d.title && d.title !== d.name && <code className="builtin-skill-slug">{d.name}</code>}
              </button>
            </td>
            <td className="builtin-skill-desc">{d.description || '—'}</td>
            <td>{d.latest_version || '—'}</td>
            <td>
              <div className="builtin-skill-toggle-cell">
                <button type="button" role="switch" className={`builtin-skill-switch${enabled ? ' is-checked' : ''}`}
                  aria-checked={enabled} aria-label={`${enabled ? '关闭' : '开启'}内置 Skill ${displayName}`}
                  disabled={busy} onClick={() => toggleBuiltin.mutate({ skill: d, enabled: !enabled })}>
                  <span className="builtin-skill-switch-thumb" aria-hidden="true" />
                </button>
                <span className={`builtin-skill-status${enabled ? ' is-enabled' : ''}`}>{enabled ? '已开启' : '已关闭'}</span>
              </div>
            </td>
          </tr>
        })}
      </WorkspaceListTable>}
    </> : <>
      {[query.error, importSkill.error].filter(Boolean).map((error, i) => <p role="alert" key={i}>{errorText(error)}</p>)}
      {query.isPending && <p role="status">正在读取定义…</p>}
      {query.data?.length === 0 && <p className="muted">还没有 {kindLabel}，创建第一个定义开始使用。</p>}
      {!!items.length && <WorkspaceListTable label={`${kindLabel} 列表`} columns={columns} className={isAgent ? 'agent-table' : 'skill-table'}
        columnGroup={<colgroup><col />{isAgent && <col className="agent-id-column" />}<col className="definition-version-column" /><col className={isAgent ? 'definition-date-column' : 'skill-time-column'} />
          {isAgent ? <col className="agent-action-column" span={3} /> : <col className="agent-action-column" />}</colgroup>}>
        {items.map(d => <tr key={d.id}>
            <td><Link className="workspace-list-name" to={`${base}/${d.id}`}>{d.name}{d.archived ? '（已归档）' : ''}</Link></td>
            {isAgent && <td>
              <div className="agent-id-cell">
                <code className="agent-id-value">{d.id}</code>
                <button type="button" className="icon-button openapi-copy-icon"
                  aria-label={`复制 ${d.name} 的 ID`} title={copiedId === d.id ? '已复制' : '复制 ID'}
                  onClick={() => { void copyAgentId(d.id) }}>
                  <Icon name={copiedId === d.id ? 'check' : 'copy'} size={15} />
                </button>
              </div>
            </td>}
            <td>{d.latest_version || '未发布'}</td>
            <td>{d.updated_at ? <time className="definition-date" dateTime={d.updated_at}>{isAgent ? definitionDate.format(new Date(d.updated_at)) : formatSkillUpdatedHour(d.updated_at)}</time> : '—'}</td>
            {isAgent ? <><td>{iterationButton(d.id, d.name)}</td>
              <td><Link className="agent-action" to={agentSessionsPath(space.id, d.id)} aria-label={`打开 ${d.name} 的会话`} title="打开会话">
                <Icon name="chat" size={18} />
              </Link></td>
              <td><DefinitionRowMenu item={d} onDelete={() => setDeleteAgent(d)} /></td></> : <td>
              <DefinitionRowMenu item={d} onDelete={() => setDeleteSkill(d)} />
            </td>}
          </tr>)}
      </WorkspaceListTable>}
    </>}
    {creating && <CreateDefinitionDialog kind={kindLabel} name={name} setName={value => { setName(value); if (create.isError) create.reset() }}
      pending={create.isPending} error={create.error}
      submit={() => create.mutate()} close={() => { setCreating(false); setName(''); create.reset() }} />}
    {viewingBuiltin && <BuiltinSkillDetailDialog spaceId={space.id} base={base} skill={viewingBuiltin}
      onClose={() => setViewingBuiltin(null)} />}
    {deleteSkill && <DeleteSkillDialog key={deleteSkill.id} space={space.id} base={base} skill={deleteSkill}
      onClose={() => setDeleteSkill(null)} onDeleted={() => { showSnackbar({ title: `已删除 Skill「${deleteSkill.name}」`, icon: 'trash' }); setDeleteSkill(null); refresh() }} />}
    {deleteAgent && <DeleteAgentDialog base={base} agent={deleteAgent}
      onClose={() => setDeleteAgent(null)} onDeleted={() => { showSnackbar({ title: `已删除 Agent「${deleteAgent.name}」`, icon: 'trash' }); setDeleteAgent(null); refresh() }} />}
  </section>
  if (isAgent) return <AgentEditor
    key={`agent-${selected}`}
    space={space}
    id={selected}
    onCopied={select}
    onDeleted={() => navigate(base)}
    onIterate={() => iterate.mutate(selected)}
    iteratePending={iterate.isPending && iterate.variables === selected}
    iterateAvailable={!!availability.data?.available}
    refresh={refresh}
  />
  return <SkillEditor
    key={`skill-${selected}`}
    space={space}
    id={selected}
    onCopied={select}
    onDeleted={() => navigate(base)}
    refresh={refresh}
  />
}
function CreateDefinitionDialog({ kind, name, setName, pending, error, submit, close }: {
  kind: string; name: string; setName: (name: string) => void; pending: boolean; error: Error | null; submit: () => void; close: () => void
}) {
  const errorMessage = error instanceof APIError && error.code === 'definition_name_conflict'
    ? `当前空间已存在同名 ${kind}，请更换名称。` : error?.message
  return <FormDialog title={`创建 ${kind}`} pending={pending} close={close}>{dismiss =>
    <form onSubmit={event => { event.preventDefault(); if (!pending) submit() }}>
      <label>名称<input value={name} onChange={event => setName(event.target.value)} pattern={definitionNamePattern}
        aria-describedby="create-definition-name-hint" placeholder="例如 report_writer" maxLength={64} required autoFocus readOnly={pending} /></label>
      <small id="create-definition-name-hint">{definitionNameHint}</small>
      {errorMessage && <p role="alert">{errorMessage}</p>}
      <div className="dialog-actions">
        <button type="button" className="secondary" disabled={pending} onClick={dismiss}><Icon name="close" />取消</button>
        <button type="submit" disabled={pending || !name}><Icon name={pending ? 'loader' : 'plus'} className={pending ? 'icon-spin' : undefined} />{pending ? '正在创建…' : '创建'}</button>
      </div>
    </form>
  }</FormDialog>
}
function DefinitionRowMenu({ item, onDelete }: {
  item: Schema['Definition']; onDelete: () => void
}) {
  const [pos, setPos] = useState<{ top: number; right: number } | null>(null)
  const triggerRef = useRef<HTMLButtonElement>(null)
  const menuRef = useRef<HTMLDivElement>(null)
  const open = pos !== null

  useEffect(() => {
    if (!open) return
    const close = () => setPos(null)
    const onPointerDown = (event: PointerEvent) => {
      const target = event.target as Node | null
      if (target && (menuRef.current?.contains(target) || triggerRef.current?.contains(target))) return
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
  }, [open])

  const toggle = () => {
    if (open) {
      setPos(null)
      return
    }
    const rect = triggerRef.current?.getBoundingClientRect()
    if (!rect) return
    const menuHeight = 52
    const below = rect.bottom + 6 + menuHeight <= window.innerHeight
    setPos({
      top: below ? rect.bottom + 6 : Math.max(8, rect.top - menuHeight - 6),
      right: Math.max(8, window.innerWidth - rect.right),
    })
  }

  return <>
    <button ref={triggerRef} type="button" className="icon-button agent-action skill-menu-trigger"
      aria-haspopup="menu" aria-expanded={open}
      aria-label={`操作 ${item.name}`} title="操作"
      onClick={toggle}>
      <Icon name="more" size={18} />
    </button>
    {open && createPortal(
      <div ref={menuRef} className="skill-action-menu" role="menu" aria-label={`${item.name} 操作`}
        style={{ top: pos.top, right: pos.right }}>
        <button type="button" role="menuitem" className="skill-menu-item danger"
          onClick={() => { setPos(null); onDelete() }}>
          <Icon name="trash" size={15} />删除
        </button>
      </div>,
      document.body,
    )}
  </>
}
function DeleteAgentDialog({ base, agent, onClose, onDeleted }: {
  base: string; agent: Schema['Definition']; onClose: () => void; onDeleted: () => void
}) {
  const remove = useMutation({
    mutationFn: () => request<void>(`${base}/${agent.id}`, 'DELETE'),
    onSuccess: onDeleted,
  })
  return <FormDialog title={`删除「${agent.name}」`} pending={remove.isPending} close={onClose}>{dismiss =>
    <div className="skill-delete-dialog">
      <div className="skill-delete-warning">
        <Icon name="alert" size={16} />
        <span>删除后无法恢复，确定要删除 Agent「{agent.name}」吗？</span>
      </div>
      {remove.error && <p role="alert">{errorText(remove.error)}</p>}
      <div className="dialog-actions">
        <button type="button" className="secondary" disabled={remove.isPending} onClick={dismiss}><Icon name="close" />取消</button>
        <button type="button" className="danger" disabled={remove.isPending} onClick={() => remove.mutate()}>
          <Icon name={remove.isPending ? 'loader' : 'trash'} size={15} className={remove.isPending ? 'icon-spin' : undefined} />{remove.isPending ? '正在删除…' : '确认删除'}
        </button>
      </div>
    </div>
  }</FormDialog>
}
function BuiltinSkillDetailDialog({ spaceId, base, skill, onClose }: {
  spaceId: string; base: string; skill: Schema['Definition']; onClose: () => void
}) {
  const detail = useQuery({
    queryKey: ['private', spaceId, 'skill', 'builtin', skill.id, 'detail'],
    queryFn: ({ signal }) => request<Draft>(`${base}/${skill.id}/draft`, 'GET', undefined, signal),
  })
  const draft = detail.data
  const enabled = (draft?.enabled ?? skill.enabled) ?? !(draft?.archived ?? skill.archived)
  const assets = draft?.document.assets ?? []
  const displayName = skill.title || skill.name
  return <FormDialog title={displayName} pending={false} close={onClose} className="builtin-skill-detail-dialog">{dismiss =>
    <div className="builtin-skill-detail-body">
      <div className="builtin-skill-meta">
        <code>{skill.name}</code>
        {skill.latest_version && <span className="builtin-skill-badge">v{skill.latest_version.replace(/^v/i, '')}</span>}
        <span className={`builtin-skill-badge${enabled ? ' is-enabled' : ''}`}>{enabled ? '已开启' : '已关闭'}</span>
      </div>
      {detail.isPending && <p role="status">正在读取 Skill 说明…</p>}
      {detail.error && <p role="alert">{errorText(detail.error)}</p>}
      {draft && <>
        <div className="builtin-skill-markdown safe-markdown">
          <Markdown remarkPlugins={[remarkGfm]} skipHtml components={{
            img: () => null,
            a: ({ href, children }) => href && /^https?:\/\//i.test(href)
              ? <a href={href} target="_blank" rel="noreferrer">{children}</a>
              : <span>{children}</span>,
          }}>{draft.document.markdown}</Markdown>
        </div>
        {assets.length > 0 && <div className="builtin-skill-files">
          <h3>包含文件</h3>
          <ul>
            {assets.map(asset => <li key={asset.path}>
              <code>{asset.path}</code>
              <span>{formatAssetSize(asset.size)}</span>
            </li>)}
          </ul>
        </div>}
      </>}
      <div className="dialog-actions">
        <button type="button" className="secondary" onClick={dismiss}><Icon name="close" />关闭</button>
      </div>
    </div>
  }</FormDialog>
}
