import { lazy, Suspense, useEffect, useMemo, useRef, useState } from 'react'
import { createPortal } from 'react-dom'
import { Link } from 'react-router-dom'
import { useMutation, useQuery } from '@tanstack/react-query'
import Markdown from 'react-markdown'
import remarkGfm from 'remark-gfm'
import { agentSessionsPath, spacePath } from '../../app/routes'
import { FormDialog } from '../../components/FormDialog'
import { Icon } from '../../components/Icon'
import { useSnackbar } from '../../components/Snackbar'
import { APIError, list, request, type Schema } from '../../lib/api'
import './agentEditor.css'

const CodeEditor = lazy(() => import('./CodeEditor'))

type Draft = Schema['DefinitionDraft']
type Doc = Schema['DefinitionDocument']
type Version = Schema['DefinitionVersion']
type ConfigAction = 'draft' | 'publish' | 'debug'
type StudioTab = 'config' | 'versions' | 'json'

const agentLimits = {
  max_steps: { label: '最大步数', unit: '步', max: 1000, initial: 200 },
  timeout_seconds: { label: '运行超时（秒）', unit: '秒', max: 86400, initial: 7200 },
} as const

type Limit = keyof typeof agentLimits
const limitFields = Object.keys(agentLimits) as Limit[]
const validLimit = (key: Limit, value: string) =>
  Number.isInteger(Number(value)) && Number(value) >= 1 && Number(value) <= agentLimits[key].max

const toolCatalog = [
  { id: 'read_file', desc: '读取工作区与 Skill 文件' },
  { id: 'write_file', desc: '创建或覆盖工作区文件' },
  { id: 'edit_file', desc: '局部精准替换文件内容' },
  { id: 'glob', desc: '按通配模式查找工作区与 Skill 文件' },
  { id: 'grep', desc: '按正则或关键字搜索文件内容' },
  { id: 'update_plan', desc: '维护与展示任务执行计划' },
  { id: 'ask_user', desc: '向用户提出 1–4 个结构化问题并等待回复' },
  { id: 'run_command', desc: '在隔离沙箱中执行 Shell 命令与脚本', wide: true },
] as const

const toolIds: string[] = toolCatalog.map(t => t.id)
const errorText = (e: unknown) => e instanceof Error ? e.message : '操作未完成'
const displayVersion = (v: Version) => v.debug ? `调试快照 ${v.id.slice(0, 8)}` : v.label

const definitionNamePattern = String.raw`[a-z][a-z0-9_\-]{0,63}`
const definitionNameHint = '以小写英文字母开头，最多 64 个字符，可使用小写英文字母、数字、连字符（-）和下划线（_）。'

function parseConfig(value: string) {
  if (!value.trim()) return undefined
  try {
    const parsed: unknown = JSON.parse(value)
    return parsed && typeof parsed === 'object' && !Array.isArray(parsed)
      ? parsed as Schema['DefinitionConfig']
      : undefined
  } catch {
    return undefined
  }
}

function formatK(n: number): string {
  return n >= 1024 ? `${Math.round(n / 1024)}K` : String(n)
}

function formatVersionTime(value?: string): string {
  if (!value) return ''
  const d = new Date(value)
  if (Number.isNaN(d.getTime())) return ''
  return `${d.getFullYear()}-${String(d.getMonth() + 1).padStart(2, '0')}-${String(d.getDate()).padStart(2, '0')} ${String(d.getHours()).padStart(2, '0')}:${String(d.getMinutes()).padStart(2, '0')}`
}

async function copyText(text: string): Promise<boolean> {
  if (navigator.clipboard?.writeText) {
    try {
      await navigator.clipboard.writeText(text)
      return true
    } catch {
      return false
    }
  }
  return false
}

export function AgentEditor({
  space,
  id,
  onCopied,
  onDeleted,
  onIterate,
  iteratePending,
  iterateAvailable,
  refresh,
}: {
  space: Schema['Space']
  id: string
  onCopied: (id: string) => void
  onDeleted: () => void
  onIterate: () => void
  iteratePending: boolean
  iterateAvailable: boolean
  refresh: () => void
}) {
  const query = useQuery({
    queryKey: ['private', space.id, 'agent', id, 'draft'],
    queryFn: ({ signal }) => request<Draft>(`/spaces/${space.id}/agents/${id}/draft`, 'GET', undefined, signal),
  })
  if (query.error && !query.data) return <div className="agent-empty-center"><p role="alert">{query.error.message}</p></div>
  if (!query.data) return <div className="agent-empty-center"><p role="status">正在读取 Agent 定义…</p></div>
  return (
    <AgentEditorStudio
      space={space}
      id={id}
      initial={query.data}
      onCopied={onCopied}
      onDeleted={onDeleted}
      onIterate={onIterate}
      iteratePending={iteratePending}
      iterateAvailable={iterateAvailable}
      refresh={refresh}
    />
  )
}

type Selection = {
  model: string
  skills: Record<string, string>
  tools: string[]
  input: number
  limits: Record<Limit, string>
}

type Overrides = {
  model?: string
  skills?: Record<string, string>
  tools?: string[]
  input?: number
  limits?: Partial<Record<Limit, string>>
}

function AgentEditorStudio({
  space,
  id,
  initial,
  onCopied,
  onDeleted,
  onIterate,
  iteratePending,
  iterateAvailable,
  refresh,
}: {
  space: Schema['Space']
  id: string
  initial: Draft
  onCopied: (id: string) => void
  onDeleted: () => void
  onIterate: () => void
  iteratePending: boolean
  iterateAvailable: boolean
  refresh: () => void
}) {
  const base = `/spaces/${space.id}/agents/${id}`
  const { showSnackbar } = useSnackbar()
  const [draft, setDraft] = useState(initial)
  const [doc, setDoc] = useState<Doc>(initial.document)
  const [activeTab, setActiveTab] = useState<StudioTab>('config')
  const [promptMode, setPromptMode] = useState<'edit' | 'preview'>('edit')
  const [conflict, setConflict] = useState<Draft | null>(null)
  const [versionID, setVersionID] = useState('')
  const [fromID, setFromID] = useState('')
  const [edits, setEdits] = useState<{ base: string; selection: Partial<Selection> }>()
  const [bindingSkill, setBindingSkill] = useState(false)
  const [copyDialogOpen, setCopyDialogOpen] = useState(false)
  const [deleteDialogOpen, setDeleteDialogOpen] = useState(false)
  const [copiedAgentId, setCopiedAgentId] = useState(false)

  const showNotice = (
    title: string,
    options?: { detail?: string; icon?: 'check' | 'rocket'; showVersionsAction?: boolean },
  ) => {
    showSnackbar({
      title,
      detail: options?.detail,
      icon: options?.icon ?? 'check',
      action: options?.showVersionsAction && activeTab !== 'versions'
        ? { label: '查看版本 →', onClick: () => setActiveTab('versions') }
        : undefined,
    })
  }

  const models = useQuery({
    queryKey: ['private', space.id, 'catalog-models'],
    queryFn: ({ signal }) => list<Schema['Model']>(`/spaces/${space.id}/models?available=true`, signal),
  })
  const skills = useQuery({
    queryKey: ['private', space.id, 'catalog-skills'],
    queryFn: async ({ signal }) => {
      const definitions = await list<Schema['Definition']>(`/spaces/${space.id}/skills`, signal)
      return Promise.all(
        definitions
          .filter(d => !d.archived)
          .map(async d => ({
            ...d,
            versions: (await list<Version>(`/spaces/${space.id}/skills/${d.id}/versions`, signal)).filter(v => !v.archived),
          })),
      )
    },
  })
  const versions = useQuery({
    queryKey: ['private', space.id, 'agent', id, 'versions'],
    queryFn: ({ signal }) => list<Version>(`${base}/versions`, signal),
  })
  const snapshots = useQuery({
    queryKey: ['private', space.id, 'agent', id, 'snapshots'],
    queryFn: ({ signal }) => list<Version>(`${base}/debug-snapshots`, signal),
  })

  const allVersions = useMemo(() => {
    const items = [...(versions.data ?? []), ...(snapshots.data ?? [])]
    return items.sort((a, b) => (b.created_at ?? '').localeCompare(a.created_at ?? '') || b.id.localeCompare(a.id))
  }, [versions.data, snapshots.data])

  const defaultVersion = allVersions.find(v => v.id === draft.default_version_id)
  const effectiveVersionID = versionID && allVersions.some(v => v.id === versionID)
    ? versionID
    : (defaultVersion?.id ?? allVersions[0]?.id ?? '')
  const selectedVersion = allVersions.find(v => v.id === effectiveVersionID)

  const detail = useQuery({
    queryKey: ['private', space.id, 'agent', id, 'version', effectiveVersionID],
    queryFn: ({ signal }) => request<Version>(
      `${base}/${selectedVersion?.debug ? 'debug-snapshots' : 'versions'}/${effectiveVersionID}`,
      'GET',
      undefined,
      signal,
    ),
    enabled: !!selectedVersion && activeTab === 'versions',
  })

  const diff = useQuery({
    queryKey: ['private', space.id, 'agent', id, 'diff', fromID, effectiveVersionID],
    queryFn: ({ signal }) => request<Schema['DefinitionDiff']>(`${base}/diff?from=${fromID}&to=${effectiveVersionID}`, 'GET', undefined, signal),
    enabled: !!fromID && !!effectiveVersionID && fromID !== effectiveVersionID && activeTab === 'versions',
  })

  // Bidirectional config builder state synchronized with doc.config_yaml
  const existing = useMemo(() => parseConfig(doc.config_yaml), [doc.config_yaml])
  const previous = useMemo(() => parseConfig(edits?.base ?? ''), [edits?.base])

  const overrides = useMemo<Overrides | undefined>(() => {
    if (!edits) return undefined
    const sel = edits.selection
    const before = previous
    const raw = existing
    const result: Overrides = {}
    if (sel.model !== undefined && (before?.model ?? '') === (raw?.model ?? '')) result.model = sel.model
    if (sel.skills) {
      const changed: Record<string, string> = {}
      for (const [skillId, version] of Object.entries(sel.skills)) {
        const old = before?.skills?.find(skill => skill.id === skillId)?.version ?? ''
        const now = raw?.skills?.find(skill => skill.id === skillId)?.version ?? ''
        if (old === now) changed[skillId] = version
      }
      if (Object.keys(changed).length > 0) result.skills = changed
    }
    if (sel.tools && JSON.stringify(before?.tools ?? []) === JSON.stringify(raw?.tools ?? [])) result.tools = sel.tools
    if (sel.input !== undefined && (before?.context?.max_input_tokens ?? 24000) === (raw?.context?.max_input_tokens ?? 24000)) {
      result.input = sel.input
    }
    if (sel.limits) {
      const changed: Partial<Record<Limit, string>> = {}
      for (const key of limitFields) {
        if (String(before?.limits?.[key] ?? agentLimits[key].initial) === String(raw?.limits?.[key] ?? agentLimits[key].initial)) {
          changed[key] = sel.limits[key]
        }
      }
      if (Object.keys(changed).length > 0) result.limits = changed
    }
    return result
  }, [edits, previous, existing])

  const { limits: editedLimits, ...configEdits } = overrides ?? {}
  const state: Selection = {
    model: existing?.model ?? '',
    skills: Object.fromEntries(
      Array.isArray(existing?.skills)
        ? existing.skills.filter(skill => skill?.id).map(skill => [skill.id, skill.version])
        : [],
    ),
    tools: existing
      ? (Array.isArray(existing.tools) ? existing.tools.filter(tool => toolIds.includes(tool)) : [])
      : ['read_file', 'write_file'],
    input: existing?.context?.max_input_tokens ?? 24000,
    ...configEdits,
    limits: {
      max_steps: String(editedLimits?.max_steps ?? existing?.limits?.max_steps ?? agentLimits.max_steps.initial),
      timeout_seconds: String(editedLimits?.timeout_seconds ?? existing?.limits?.timeout_seconds ?? agentLimits.timeout_seconds.initial),
    },
  }

  const updateSelection = (change: Partial<Selection>) => setEdits(current => current
    ? { ...current, selection: { ...current.selection, ...change } }
    : { base: doc.config_yaml, selection: { ...change } })

  const selectedModel = models.data?.find(m => m.id === state.model)
  const configValid = !doc.config_yaml.trim() || !!existing
  const limitsValid = limitFields.every(key => validLimit(key, state.limits[key]))
  const builderPending = !!overrides && Object.keys(overrides).length > 0
  const documentChanged = JSON.stringify(doc) !== JSON.stringify(draft.document)
  const changed = documentChanged || builderPending
  const canSave = limitsValid && configValid && (!builderPending || !!selectedModel)
  const canPublish = canSave && (builderPending || !!doc.config_yaml.trim())

  const materializeConfig = (): string => {
    if (!builderPending) return doc.config_yaml
    if (!selectedModel) return doc.config_yaml
    const output = Math.min(
      existing?.context?.max_tokens ?? 32000,
      selectedModel.max_output_tokens,
      Math.floor(selectedModel.context_window / 2),
    )
    return JSON.stringify({
      schema_version: 1,
      name: draft.name,
      model: state.model,
      skills: Object.entries(state.skills)
        .filter(([, version]) => version)
        .map(([skillId, version]) => ({ id: skillId, version })),
      tools: state.tools,
      context: {
        max_input_tokens: Math.min(state.input, selectedModel.context_window - output),
        max_tokens: output,
        compression: existing?.context?.compression ?? 'summary',
      },
      limits: {
        max_steps: Number(state.limits.max_steps),
        timeout_seconds: Number(state.limits.timeout_seconds),
      },
    }, null, 2)
  }

  const accept = (next: Draft) => {
    setDraft(next)
    setDoc(next.document)
    setEdits(undefined)
    setConflict(null)
    refresh()
  }

  const handleError = async (err: Error) => {
    if (err instanceof APIError && err.code === 'draft_conflict') {
      try {
        setConflict(await request<Draft>(`${base}/draft`))
      } catch {
        /* request handles revoked access */
      }
    }
  }

  const saveDocument = (document: Doc) => request<Draft>(`${base}/draft`, 'PUT', { expected_revision: draft.revision, document })

  const save = useMutation({
    mutationFn: (configJSON: string) => saveDocument({ ...doc, config_yaml: configJSON }),
    onSuccess: next => {
      accept(next)
      showNotice('草稿已保存', { detail: `草稿 r${next.revision} 已更新` })
    },
    onError: handleError,
  })

  const publish = useMutation({
    mutationFn: async ({ debug, configJSON }: { debug: boolean; configJSON: string }) => {
      let revision = draft.revision
      if (documentChanged || configJSON !== doc.config_yaml) {
        const saved = await saveDocument({ ...doc, config_yaml: configJSON })
        accept(saved)
        revision = saved.revision
      }
      return request<Version>(`${base}/${debug ? 'debug-snapshots' : 'versions'}`, 'POST', { expected_revision: revision })
    },
    onSuccess: v => {
      refresh()
      setVersionID(v.id)
      showNotice(
        v.debug ? `调试快照 ${v.id.slice(0, 8)} 已创建` : `已发布版本 ${v.label}`,
        {
          detail: v.debug ? '快照已固定，可在「版本与差异」或会话中调试' : '版本已固定，可立即查看或发起调试',
          icon: 'rocket',
          showVersionsAction: true,
        },
      )
    },
    onError: handleError,
  })

  const mutateState = useMutation({
    mutationFn: ({ suffix, body }: { suffix: string; body: unknown }) => request(`${base}/${suffix}`, 'PUT', body),
    onSuccess: async () => {
      accept(await request<Draft>(`${base}/draft`))
      showNotice('状态已更新')
    },
  })

  const visibility = useMutation({
    mutationFn: (value: Schema['AgentVisibility']) => request<Schema['Definition']>(`${base}/visibility`, 'PUT', { visibility: value }),
    onSuccess: def => {
      setDraft(current => ({ ...current, visibility: def.visibility }))
      showNotice('访问权限已更新', { detail: def.visibility === 'public' ? '已设为公开，其他空间可使用默认发布版本' : '已设为仅空间内可见' })
      refresh()
    },
  })

  const downloadPackage = useMutation({
    mutationFn: async () => {
      const response = await fetch(`/api/v1${base}/package`, { credentials: 'same-origin' })
      if (!response.ok) {
        const data = await response.json().catch(() => ({})) as Partial<Schema['Error']>
        if (response.status === 401) window.dispatchEvent(new Event('mass-session-expired'))
        throw new APIError(response.status, data.code ?? 'unknown', data.message, data.details)
      }
      const blob = await response.blob()
      const disposition = response.headers.get('Content-Disposition') ?? ''
      const matched = disposition.match(/filename\*?=(?:UTF-8''|")?([^";\n]+)"?/i)
      const filename = matched ? decodeURIComponent(matched[1]) : `${draft.name}.zip`
      const url = URL.createObjectURL(blob)
      const link = document.createElement('a')
      link.href = url
      link.download = filename
      document.body.appendChild(link)
      link.click()
      link.remove()
      URL.revokeObjectURL(url)
      return filename
    },
    onSuccess: filename => {
      showSnackbar({
        title: '已下载 Agent 包',
        detail: `${filename}（含 AGENTS.md 与所有绑定 Skill）`,
        icon: 'download',
      })
    },
    onError: error => {
      showSnackbar({
        title: '下载失败',
        detail: errorText(error) || '请稍后重试',
        icon: 'alert',
        role: 'alert',
        durationMs: 6000,
      })
    },
  })

  const pending = save.isPending || publish.isPending || mutateState.isPending
  const editorDisabled = pending || draft.archived
  const builderDisabled = editorDisabled || !configValid

  const triggerAction = (action: ConfigAction) => {
    if (editorDisabled) return
    if (action === 'draft' && !canSave) return
    if (action !== 'draft' && !canPublish) return
    const configJSON = materializeConfig()
    if (action === 'draft') save.mutate(configJSON)
    else publish.mutate({ debug: action === 'debug', configJSON })
  }

  // Cmd/Ctrl+S quick save
  const quickSaveRef = useRef<() => void>(() => {})
  quickSaveRef.current = () => {
    if (!editorDisabled && canSave && changed) triggerAction('draft')
  }
  useEffect(() => {
    const onKeyDown = (event: KeyboardEvent) => {
      if ((event.metaKey || event.ctrlKey) && event.key.toLowerCase() === 's') {
        event.preventDefault()
        quickSaveRef.current()
      }
    }
    window.addEventListener('keydown', onKeyDown)
    return () => window.removeEventListener('keydown', onKeyDown)
  }, [])

  // Bound & unbound skills
  const boundSkillEntries = Object.entries(state.skills).filter(([, version]) => !!version)
  const skillsById = new Map((skills.data ?? []).map(s => [s.id, s]))
  const unboundSkills = (skills.data ?? []).filter(s => s.versions.length > 0 && !state.skills[s.id])

  const markdownLines = doc.markdown ? doc.markdown.split('\n').length : 0
  const markdownChars = doc.markdown.length

  const errors = [
    save.error,
    publish.error,
    mutateState.error,
    visibility.error,
    models.error,
    skills.error,
    versions.error,
    snapshots.error,
    detail.error,
    diff.error,
  ].filter(Boolean)

  return (
    <section className="agent-studio" aria-label={`编辑 Agent ${draft.name}`}>
      {/* Sticky Top Header */}
      <header className="agent-studio-header">
        <div className="agent-studio-header-left">
          <nav className="breadcrumbs" aria-label="面包屑">
            <Link to={spacePath(space.id)} title={space.name}>{space.name}</Link>
            <span aria-hidden="true">/</span>
            <Link to={spacePath(space.id, 'agents')}>Agents</Link>
            <span aria-hidden="true">/</span>
            <span aria-current="page">{draft.name}</span>
          </nav>
          <span className={`agent-status-pill ${changed ? 'is-dirty' : 'is-saved'}`}>
            <span className="dot" aria-hidden="true" />
            草稿 r{draft.revision} · {changed ? '未保存修改' : '已保存'}
          </span>
          {defaultVersion && (
            <span className="agent-status-pill is-version">默认 {defaultVersion.label}</span>
          )}
          {draft.archived && (
            <span className="agent-status-pill is-archived">已归档</span>
          )}
        </div>

        <div className="agent-studio-actions">
          <button
            type="button"
            className="ghost"
            disabled={!iterateAvailable || iteratePending}
            onClick={onIterate}
          >
            <Icon name={iteratePending ? 'loader' : 'branch'} size={15} className={iteratePending ? 'icon-spin' : undefined} />
            {iteratePending ? '正在进入…' : '在创意中迭代'}
          </button>
          <button
            type="button"
            className="secondary"
            disabled={editorDisabled || !canSave}
            onClick={() => triggerAction('draft')}
          >
            {save.isPending ? <Icon name="loader" size={14} className="icon-spin" /> : null}
            保存草稿
          </button>
          <button
            type="button"
            className="secondary"
            disabled={editorDisabled || !canPublish}
            onClick={() => triggerAction('debug')}
          >
            <Icon name="play" size={14} />创建调试快照
          </button>
          <button
            type="button"
            disabled={editorDisabled || !canPublish}
            onClick={() => triggerAction('publish')}
          >
            <Icon name={publish.isPending ? 'loader' : 'rocket'} size={15} className={publish.isPending ? 'icon-spin' : undefined} />
            发布版本
          </button>
          <AgentOverflowMenu
            archived={draft.archived}
            disabled={pending || changed}
            downloading={downloadPackage.isPending}
            downloadTitle={changed ? '请先保存草稿后再下载' : '打包下载 AGENTS.md 与所有绑定 Skill'}
            onDownload={() => downloadPackage.mutate()}
            onCopy={() => setCopyDialogOpen(true)}
            onToggleArchive={() => mutateState.mutate({ suffix: 'archive', body: { archived: !draft.archived } })}
            onDelete={() => setDeleteDialogOpen(true)}
          />
        </div>
      </header>

      {/* Sub-navigation Tabs */}
      <div className="agent-studio-tabs">
        <div className="agent-tab-list" role="tablist" aria-label="Agent 编辑视图">
          <button
            type="button"
            role="tab"
            className="agent-tab"
            aria-selected={activeTab === 'config'}
            onClick={() => setActiveTab('config')}
          >
            <Icon name="edit" size={14} />配置与指令
          </button>
          <button
            type="button"
            role="tab"
            className="agent-tab"
            aria-selected={activeTab === 'versions'}
            onClick={() => setActiveTab('versions')}
          >
            <Icon name="branch" size={14} />版本与差异
            <span className="agent-tab-badge">{allVersions.length}</span>
          </button>
          <button
            type="button"
            role="tab"
            className="agent-tab"
            aria-selected={activeTab === 'json'}
            onClick={() => setActiveTab('json')}
          >
            <Icon name="code" size={14} />高级配置 (agent.json)
          </button>
        </div>
        <div className="agent-tab-meta">
          <span>ID: <code>{id}</code></span>
          <button
            type="button"
            className="icon-button openapi-copy-icon"
            aria-label="复制 Agent ID"
            title={copiedAgentId ? '已复制' : '复制 Agent ID'}
            onClick={async () => {
              if (await copyText(id)) {
                setCopiedAgentId(true)
                showSnackbar({ title: '已复制 Agent ID', detail: id, icon: 'copy' })
                window.setTimeout(() => setCopiedAgentId(false), 1800)
              } else {
                showSnackbar({ title: '复制失败', detail: '请手动复制 Agent ID', icon: 'alert', role: 'alert' })
              }
            }}
          >
            <Icon name={copiedAgentId ? 'check' : 'copy'} size={14} />
          </button>
        </div>
      </div>

      {/* Banners: Errors & Conflicts */}
      <div className="agent-studio-banners">
        {!configValid && (
          <div className="agent-notice-bar is-error" role="alert">
            <span>Agent 配置必须是有效的 JSON 对象，请在「高级配置 (agent.json)」中修复。</span>
            {activeTab !== 'json' && (
              <div className="agent-notice-actions">
                <button type="button" className="secondary" onClick={() => setActiveTab('json')}>前往修复</button>
              </div>
            )}
          </div>
        )}
        {errors.map((err, i) => (
          <div className="agent-notice-bar is-error" role="alert" key={i}>
            <span>{errorText(err)}</span>
          </div>
        ))}
        {conflict && (
          <div className="agent-conflict-box">
            <p role="alert" style={{ margin: 0 }}>草稿已被其他编辑者修改。本地内容已保留，请查看差异后重新编辑。</p>
            <Suspense fallback={<p className="muted">读取差异…</p>}>
              <CodeEditor
                label="草稿冲突差异"
                language="yaml"
                original={JSON.stringify(conflict.document, null, 2)}
                value={JSON.stringify(doc, null, 2)}
              />
            </Suspense>
            <div className="actions">
              <button
                type="button"
                disabled={pending}
                onClick={() => {
                  accept(conflict)
                  save.reset()
                }}
              >
                载入服务器草稿
              </button>
            </div>
          </div>
        )}
      </div>

      {/* Tab 1: Config & Prompt Studio */}
      {activeTab === 'config' && (
        <div className="agent-studio-split">
          {/* Left Pane: AGENTS.md */}
          <section className="agent-prompt-pane" aria-label="系统指令编辑器">
            <div className="agent-pane-bar">
              <span className="agent-pane-title">
                <Icon name="file" size={15} />
                AGENTS.md
                <small>系统提示词与工作流指令</small>
              </span>
              <div className="agent-seg-toggle" role="group" aria-label="指令视图切换">
                <button
                  type="button"
                  className={promptMode === 'edit' ? 'is-active' : undefined}
                  aria-pressed={promptMode === 'edit'}
                  onClick={() => setPromptMode('edit')}
                >
                  <Icon name="edit" size={13} />编辑
                </button>
                <button
                  type="button"
                  className={promptMode === 'preview' ? 'is-active' : undefined}
                  aria-pressed={promptMode === 'preview'}
                  onClick={() => setPromptMode('preview')}
                >
                  <Icon name="eye" size={13} />预览
                </button>
              </div>
            </div>
            <div className="agent-prompt-body">
              {promptMode === 'edit' ? (
                <Suspense fallback={<div className="agent-empty-center">正在载入编辑器…</div>}>
                  <CodeEditor
                    label="AGENTS.md"
                    value={doc.markdown}
                    onChange={markdown => setDoc(d => ({ ...d, markdown }))}
                    readOnly={editorDisabled}
                  />
                </Suspense>
              ) : (
                <div className="markdown-preview agent-prompt-preview">
                  {doc.markdown.trim() ? (
                    <Markdown
                      remarkPlugins={[remarkGfm]}
                      skipHtml
                      components={{
                        img: () => null,
                        a: ({ href, children }) => href && /^https?:\/\//i.test(href)
                          ? <a href={href} target="_blank" rel="noreferrer">{children}</a>
                          : <span>{children}</span>,
                      }}
                    >
                      {doc.markdown}
                    </Markdown>
                  ) : (
                    <p className="muted">尚未编写系统提示词。</p>
                  )}
                </div>
              )}
            </div>
            <div className="agent-prompt-footer">
              <span>Markdown · UTF-8 · {markdownLines} 行 · {markdownChars} 字符</span>
              <span>⌘S / Ctrl+S 保存草稿</span>
            </div>
          </section>

          {/* Right Pane: Structured Config Cards */}
          <aside className="agent-config-pane" aria-label="模型、Skill、工具与运行限制">
            {/* Card 1: Model & Limits */}
            <section className="agent-config-card">
              <div className="agent-card-head">
                <span className="agent-card-title"><Icon name="chip" size={16} />模型与运行限制</span>
                <span className="agent-card-sub">
                  {existing?.context?.compression === 'reject' ? '超限拒绝' : '摘要压缩 · 自动'}
                </span>
              </div>

              <label>
                <span className="agent-field-label-row">
                  <span>绑定模型</span>
                  {selectedModel && (
                    <span className="agent-field-hint">
                      上下文 {formatK(selectedModel.context_window)} · 最大输出 {formatK(selectedModel.max_output_tokens)}
                    </span>
                  )}
                </span>
                <select
                  aria-label="绑定模型"
                  disabled={builderDisabled}
                  value={state.model}
                  onChange={e => updateSelection({ model: e.target.value })}
                >
                  <option value="">选择可用模型</option>
                  {models.data?.map(m => (
                    <option value={m.id} key={m.id}>{m.name}</option>
                  ))}
                </select>
              </label>

              <div className="agent-limits-grid">
                <label>
                  输入 Token 上限
                  <input
                    disabled={builderDisabled}
                    type="number"
                    min={1}
                    max={2000000}
                    value={state.input}
                    onChange={e => updateSelection({ input: Number(e.target.value) })}
                  />
                  <small>默认 24000 tok</small>
                </label>

                {limitFields.map(key => {
                  const { label, max, initial: initialLimit } = agentLimits[key]
                  const invalid = !validLimit(key, state.limits[key])
                  return (
                    <label key={key}>
                      {label}
                      <input
                        id={key}
                        aria-describedby={`${key}-hint`}
                        aria-invalid={invalid}
                        aria-label={label}
                        disabled={builderDisabled}
                        required
                        type="number"
                        min={1}
                        max={max}
                        step={1}
                        value={state.limits[key]}
                        onChange={e => updateSelection({ limits: { ...state.limits, [key]: e.target.value } })}
                      />
                      <small id={`${key}-hint`} role={invalid ? 'alert' : undefined}>
                        {invalid ? `请输入 1–${max} 的整数` : `默认 ${initialLimit} · 1–${max}`}
                      </small>
                    </label>
                  )
                })}
              </div>
            </section>

            {/* Card 2: Built-in Tools */}
            <section className="agent-config-card">
              <div className="agent-card-head">
                <span className="agent-card-title"><Icon name="wrench" size={15} />内置工具</span>
                <span className="agent-card-sub">已启用 {state.tools.length} / {toolCatalog.length}</span>
              </div>

              <div className="agent-tools-grid">
                {toolCatalog.map(tool => {
                  const checked = state.tools.includes(tool.id)
                  const wide = 'wide' in tool && tool.wide
                  return (
                    <label
                      key={tool.id}
                      className={`agent-tool-card${checked ? ' is-enabled' : ''}${wide ? ' is-wide' : ''}${builderDisabled ? ' is-disabled' : ''}`}
                    >
                      <input
                        type="checkbox"
                        className="sr-only"
                        disabled={builderDisabled}
                        checked={checked}
                        onChange={e => updateSelection({
                          tools: e.target.checked
                            ? [...state.tools, tool.id]
                            : state.tools.filter(t => t !== tool.id),
                        })}
                      />
                      <span className="agent-tool-info">
                        <span className="agent-tool-name">{tool.id}</span>
                        <span className="agent-tool-desc">{tool.desc}</span>
                      </span>
                      <span className="agent-switch" aria-hidden="true" />
                    </label>
                  )
                })}
              </div>

              {state.tools.includes('run_command') && (
                <div className="agent-tool-warning">
                  <Icon name="alert" size={14} />
                  <span>run_command 在隔离沙箱中执行 Shell 命令与 PATH 工具，可读写当前会话目录并联网。</span>
                </div>
              )}
            </section>

            {/* Card 3: Bound Skills */}
            <section className="agent-config-card">
              <div className="agent-card-head">
                <span className="agent-card-title"><Icon name="layers" size={15} />绑定 Skills</span>
                <button
                  type="button"
                  className="agent-add-skill-btn"
                  disabled={builderDisabled || unboundSkills.length === 0}
                  title={unboundSkills.length === 0 ? '没有更多可绑定的已发布 Skill' : '绑定 Skill'}
                  onClick={() => setBindingSkill(true)}
                >
                  <Icon name="plus" size={13} />绑定 Skill
                </button>
              </div>

              {boundSkillEntries.length === 0 ? (
                <p className="muted" style={{ margin: 0 }}>
                  {skills.isPending
                    ? '正在读取空间 Skills…'
                    : '尚未绑定 Skill，点击右上角「绑定 Skill」按需添加。'}
                </p>
              ) : (
                <div className="agent-skill-list">
                  {boundSkillEntries.map(([skillId, versionLabel]) => {
                    const skillInfo = skillsById.get(skillId)
                    const skillName = skillInfo?.name ?? skillId
                    const versionOptions = skillInfo?.versions ?? []
                    const hasCurrent = versionOptions.some(v => v.label === versionLabel)
                    return (
                      <div className="agent-skill-row" key={skillId}>
                        <div className="agent-skill-left">
                          <span className="agent-skill-icon" aria-hidden="true">
                            <Icon name="layers" size={14} />
                          </span>
                          <div className="agent-skill-text">
                            <strong title={skillName}>{skillName}</strong>
                            <span>ID: {skillId}</span>
                          </div>
                        </div>
                        <div className="agent-skill-right">
                          <select
                            aria-label={`Skill 版本：${skillName}`}
                            disabled={builderDisabled}
                            value={versionLabel}
                            onChange={e => updateSelection({
                              skills: { ...state.skills, [skillId]: e.target.value },
                            })}
                          >
                            {!hasCurrent && <option value={versionLabel}>{versionLabel}</option>}
                            {versionOptions.map(v => (
                              <option key={v.id} value={v.label}>{v.label}</option>
                            ))}
                          </select>
                          <button
                            type="button"
                            className="icon-button"
                            disabled={builderDisabled}
                            aria-label={`移除 Skill ${skillName}`}
                            title="解除绑定"
                            onClick={() => updateSelection({
                              skills: { ...state.skills, [skillId]: '' },
                            })}
                          >
                            <Icon name="close" size={14} />
                          </button>
                        </div>
                      </div>
                    )
                  })}
                </div>
              )}
            </section>

            {/* Card 4: Visibility */}
            <section className="agent-config-card">
              <div className="agent-vis-row">
                <div className="agent-vis-text">
                  <strong>访问权限范围</strong>
                  <span>设为公开后，其他空间可使用已发布的默认版本。绑定的 Skill 内容可能通过输出被其他空间用户看到。</span>
                </div>
                <div className="agent-seg-toggle" role="group" aria-label="权限范围">
                  <button
                    type="button"
                    className={(draft.visibility ?? 'space') === 'space' ? 'is-active' : undefined}
                    aria-pressed={(draft.visibility ?? 'space') === 'space'}
                    disabled={pending || visibility.isPending}
                    onClick={() => { if ((draft.visibility ?? 'space') !== 'space') visibility.mutate('space') }}
                  >
                    空间内
                  </button>
                  <button
                    type="button"
                    className={draft.visibility === 'public' ? 'is-active' : undefined}
                    aria-pressed={draft.visibility === 'public'}
                    disabled={pending || visibility.isPending}
                    onClick={() => { if (draft.visibility !== 'public') visibility.mutate('public') }}
                  >
                    公开
                  </button>
                </div>
              </div>
            </section>
          </aside>
        </div>
      )}

      {/* Tab 2: Versions & Diff */}
      {activeTab === 'versions' && (
        <div className="agent-versions-split">
          <section className="agent-version-rail" aria-label="历史版本与快照">
            <div className="agent-pane-bar">
              <span className="agent-pane-title"><Icon name="branch" size={15} />历史版本与快照</span>
              <span className="agent-card-sub">共 {allVersions.length} 个</span>
            </div>
            {allVersions.length === 0 ? (
              <div className="agent-empty-center">
                <p>尚未发布任何版本或调试快照。<br />点击右上角「发布版本」或「创建调试快照」。</p>
              </div>
            ) : (
              <div className="agent-version-list">
                {allVersions.map(v => {
                  const isSelected = v.id === effectiveVersionID
                  const isDefault = draft.default_version_id === v.id
                  return (
                    <button
                      key={v.id}
                      type="button"
                      className={`agent-version-item${isSelected ? ' is-selected' : ''}`}
                      onClick={() => { setVersionID(v.id); if (fromID === v.id) setFromID('') }}
                    >
                      <div className="agent-version-item-top">
                        <strong>{displayVersion(v)}</strong>
                        {isDefault && <span className="agent-ver-tag">默认版本</span>}
                        {v.debug && <span className="agent-ver-tag is-debug">调试快照</span>}
                        {v.archived && <span className="agent-ver-tag is-archived">已归档</span>}
                      </div>
                      <div className="agent-version-item-meta">
                        <span>{formatVersionTime(v.created_at) || v.id.slice(0, 8)}</span>
                        <span>{v.debug ? '调试' : '正式'}</span>
                      </div>
                    </button>
                  )
                })}
              </div>
            )}
          </section>

          <section className="agent-version-detail" aria-label="版本详情与差异">
            {!selectedVersion ? (
              <div className="agent-empty-center">请选择左侧版本查看不可变快照与差异对比。</div>
            ) : (
              <>
                <div className="agent-version-detail-head">
                  <div className="agent-version-detail-title">
                    <h3>
                      {displayVersion(selectedVersion)}
                      {draft.default_version_id === selectedVersion.id && <span className="agent-ver-tag">默认版本</span>}
                      {selectedVersion.debug && <span className="agent-ver-tag is-debug">调试快照</span>}
                      {selectedVersion.archived && <span className="agent-ver-tag is-archived">已归档</span>}
                    </h3>
                    {detail.data && (
                      <code title={detail.data.sha256}>
                        SHA-256: {detail.data.sha256.slice(0, 12)}…{detail.data.sha256.slice(-8)}
                      </code>
                    )}
                  </div>
                  <div className="agent-version-detail-actions">
                    <select
                      aria-label="对比基准"
                      value={fromID}
                      onChange={e => setFromID(e.target.value)}
                    >
                      <option value="">不对比差异</option>
                      {allVersions.filter(v => v.id !== effectiveVersionID).map(v => (
                        <option key={v.id} value={v.id}>对比 {displayVersion(v)}</option>
                      ))}
                    </select>
                    {!selectedVersion.debug && !selectedVersion.archived && draft.default_version_id !== selectedVersion.id && (
                      <button
                        type="button"
                        className="secondary"
                        disabled={pending || draft.archived}
                        onClick={() => mutateState.mutate({ suffix: 'default-version', body: { version_id: effectiveVersionID } })}
                      >
                        设为默认版本
                      </button>
                    )}
                    <button
                      type="button"
                      className="secondary"
                      disabled={pending}
                      onClick={() => mutateState.mutate({ suffix: `versions/${effectiveVersionID}/archive`, body: { archived: !selectedVersion.archived } })}
                    >
                      {selectedVersion.archived ? '恢复版本选择' : '归档此版本'}
                    </button>
                    {!draft.archived && !selectedVersion.archived && (
                      <Link
                        className="primary-link"
                        to={`${agentSessionsPath(space.id, id)}?version=${encodeURIComponent(selectedVersion.id)}`}
                      >
                        <Icon name="chat" size={15} />使用此版本开始调试
                      </Link>
                    )}
                  </div>
                </div>

                <div className="agent-version-detail-body">
                  {detail.isPending && <p className="muted" role="status">正在读取版本快照…</p>}

                  {detail.data && detail.data.bundle.bindings.length > 0 && (
                    <div className="agent-version-bindings">
                      {detail.data.bundle.bindings.map(b => (
                        <span className="agent-binding-pill" key={b.skill_id}>
                          <Icon name="layers" size={13} />
                          {skillsById.get(b.skill_id)?.name ?? b.skill_id} @ {b.version}
                        </span>
                      ))}
                    </div>
                  )}

                  {fromID && diff.isPending && <p className="muted" role="status">正在计算版本差异…</p>}
                  {diff.data && (
                    <div className="agent-version-diff-wrap">
                      <Suspense fallback={<div className="agent-empty-center">载入差异对比…</div>}>
                        <CodeEditor
                          key={`${fromID}-${effectiveVersionID}`}
                          label="版本差异"
                          language="yaml"
                          original={JSON.stringify(diff.data.from.bundle, null, 2)}
                          value={JSON.stringify(diff.data.to.bundle, null, 2)}
                        />
                      </Suspense>
                    </div>
                  )}

                  {!fromID && detail.data && (
                    <>
                      <div className="agent-version-code-block">
                        <header>AGENTS.md</header>
                        <pre data-testid="version-markdown">{detail.data.bundle.document.markdown || '（空）'}</pre>
                      </div>
                      <div className="agent-version-code-block">
                        <header>agent.json</header>
                        <pre data-testid="version-config">{detail.data.bundle.document.config_yaml || '（空）'}</pre>
                      </div>
                    </>
                  )}
                </div>
              </>
            )}
          </section>
        </div>
      )}

      {/* Tab 3: Advanced JSON Editor */}
      {activeTab === 'json' && (
        <div className="agent-json-pane">
          <section className="agent-prompt-pane" aria-label="高级配置 JSON">
            <div className="agent-pane-bar">
              <span className="agent-pane-title">
                <Icon name="code" size={15} />
                agent.json
                <small>与可视化配置双向同步</small>
              </span>
              <span className={`agent-status-pill ${configValid ? 'is-saved' : 'is-archived'}`}>
                {configValid ? 'JSON 有效' : 'JSON 语法错误'}
              </span>
            </div>
            <div className="agent-prompt-body">
              <Suspense fallback={<div className="agent-empty-center">正在载入 JSON 编辑器…</div>}>
                <CodeEditor
                  label="agent.json"
                  language="json"
                  value={builderPending ? materializeConfig() : doc.config_yaml}
                  onChange={config_yaml => {
                    setEdits(undefined)
                    setDoc(d => ({ ...d, config_yaml }))
                  }}
                  readOnly={editorDisabled}
                />
              </Suspense>
            </div>
          </section>
        </div>
      )}

      {/* Bind Skill Dialog */}
      {bindingSkill && (
        <BindSkillDialog
          skills={unboundSkills}
          onClose={() => setBindingSkill(false)}
          onBind={(skillId, version) => {
            updateSelection({ skills: { ...state.skills, [skillId]: version } })
            setBindingSkill(false)
          }}
        />
      )}

      {/* Copy Agent Dialog */}
      {copyDialogOpen && (
        <CopyAgentDialog
          base={base}
          sourceName={draft.name}
          onClose={() => setCopyDialogOpen(false)}
          onCopied={newId => {
            setCopyDialogOpen(false)
            showSnackbar({ title: '已复制 Agent', detail: '已打开新 Agent 编辑页', icon: 'copy' })
            refresh()
            onCopied(newId)
          }}
        />
      )}

      {/* Delete Agent Dialog */}
      {deleteDialogOpen && (
        <DeleteAgentConfirmDialog
          base={base}
          name={draft.name}
          onClose={() => setDeleteDialogOpen(false)}
          onDeleted={() => {
            setDeleteDialogOpen(false)
            showSnackbar({ title: `已删除 Agent「${draft.name}」`, icon: 'trash' })
            refresh()
            onDeleted()
          }}
        />
      )}
    </section>
  )
}

function AgentOverflowMenu({
  archived,
  disabled,
  downloading,
  downloadTitle,
  onDownload,
  onCopy,
  onToggleArchive,
  onDelete,
}: {
  archived: boolean
  disabled: boolean
  downloading: boolean
  downloadTitle?: string
  onDownload: () => void
  onCopy: () => void
  onToggleArchive: () => void
  onDelete: () => void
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
    return () => {
      window.removeEventListener('pointerdown', onPointerDown)
      window.removeEventListener('keydown', onKeyDown)
      window.removeEventListener('resize', close)
    }
  }, [open])

  const toggle = () => {
    if (open) {
      setPos(null)
      return
    }
    const rect = triggerRef.current?.getBoundingClientRect()
    if (!rect) return
    setPos({
      top: rect.bottom + 6,
      right: Math.max(8, window.innerWidth - rect.right),
    })
  }

  return (
    <>
      <button
        ref={triggerRef}
        type="button"
        className="icon-button"
        aria-haspopup="menu"
        aria-expanded={open}
        aria-label="更多操作"
        title="更多操作"
        onClick={toggle}
      >
        <Icon name="more" size={17} />
      </button>
      {open && createPortal(
        <div
          ref={menuRef}
          className="skill-action-menu"
          role="menu"
          aria-label="更多操作"
          style={{ top: pos.top, right: pos.right, minWidth: 156 }}
        >
          <button
            type="button"
            role="menuitem"
            className="skill-menu-item"
            disabled={disabled || downloading}
            title={downloadTitle}
            onClick={() => { setPos(null); onDownload() }}
          >
            <Icon name={downloading ? 'loader' : 'download'} size={15} className={downloading ? 'icon-spin' : undefined} />
            {downloading ? '正在打包…' : '下载'}
          </button>
          <button
            type="button"
            role="menuitem"
            className="skill-menu-item"
            disabled={disabled}
            onClick={() => { setPos(null); onCopy() }}
          >
            <Icon name="copy" size={15} />复制为新 Agent
          </button>
          <button
            type="button"
            role="menuitem"
            className="skill-menu-item"
            disabled={disabled}
            onClick={() => { setPos(null); onToggleArchive() }}
          >
            <Icon name="ban" size={15} />{archived ? '恢复定义' : '归档定义'}
          </button>
          <button
            type="button"
            role="menuitem"
            className="skill-menu-item danger"
            onClick={() => { setPos(null); onDelete() }}
          >
            <Icon name="trash" size={15} />删除 Agent
          </button>
        </div>,
        document.body,
      )}
    </>
  )
}

function BindSkillDialog({
  skills,
  onClose,
  onBind,
}: {
  skills: Array<Schema['Definition'] & { versions: Version[] }>
  onClose: () => void
  onBind: (skillId: string, version: string) => void
}) {
  const [selectedVersions, setSelectedVersions] = useState<Record<string, string>>(() =>
    Object.fromEntries(skills.map(s => [s.id, s.versions[0]?.label ?? ''])),
  )

  return (
    <FormDialog title="绑定 Skill" pending={false} close={onClose}>
      {dismiss => (
        <div className="openapi-form">
          <p className="muted" style={{ margin: 0 }}>选择当前空间内已发布的 Skill 版本绑定到此 Agent。</p>
          {skills.length === 0 ? (
            <p className="muted">没有可绑定的已发布 Skill。</p>
          ) : (
            <div className="agent-bind-skill-list">
              {skills.map(skill => {
                const chosen = selectedVersions[skill.id] ?? skill.versions[0]?.label ?? ''
                return (
                  <div className="agent-bind-skill-option" key={skill.id}>
                    <strong>{skill.name}</strong>
                    <div className="agent-bind-skill-controls">
                      <select
                        aria-label={`选择 ${skill.name} 版本`}
                        value={chosen}
                        onChange={e => setSelectedVersions(prev => ({ ...prev, [skill.id]: e.target.value }))}
                      >
                        {skill.versions.map(v => (
                          <option key={v.id} value={v.label}>{v.label}</option>
                        ))}
                      </select>
                      <button
                        type="button"
                        disabled={!chosen}
                        onClick={() => onBind(skill.id, chosen)}
                      >
                        <Icon name="plus" size={14} />绑定
                      </button>
                    </div>
                  </div>
                )
              })}
            </div>
          )}
          <div className="dialog-actions">
            <button type="button" className="secondary" onClick={dismiss}>关闭</button>
          </div>
        </div>
      )}
    </FormDialog>
  )
}

function CopyAgentDialog({
  base,
  sourceName,
  onClose,
  onCopied,
}: {
  base: string
  sourceName: string
  onClose: () => void
  onCopied: (id: string) => void
}) {
  const [name, setName] = useState(`${sourceName}_copy`)
  const copy = useMutation({
    mutationFn: () => request<Draft>(`${base}/copy`, 'POST', { name: name.trim() }),
    onSuccess: d => onCopied(d.id),
  })

  return (
    <FormDialog title={`复制「${sourceName}」`} pending={copy.isPending} close={onClose}>
      {dismiss => (
        <form className="openapi-form" onSubmit={e => { e.preventDefault(); if (!copy.isPending && name.trim()) copy.mutate() }}>
          <label>
            新 Agent 名称
            <input
              value={name}
              onChange={e => { setName(e.target.value); if (copy.isError) copy.reset() }}
              pattern={definitionNamePattern}
              maxLength={64}
              required
              autoFocus
              disabled={copy.isPending}
            />
          </label>
          <small style={{ marginTop: -10 }}>{definitionNameHint}</small>
          {copy.error && <p role="alert">{errorText(copy.error)}</p>}
          <div className="dialog-actions">
            <button type="button" className="secondary" disabled={copy.isPending} onClick={dismiss}>取消</button>
            <button type="submit" disabled={copy.isPending || !name.trim()}>
              {copy.isPending ? '正在复制…' : '复制定义'}
            </button>
          </div>
        </form>
      )}
    </FormDialog>
  )
}

function DeleteAgentConfirmDialog({
  base,
  name,
  onClose,
  onDeleted,
}: {
  base: string
  name: string
  onClose: () => void
  onDeleted: () => void
}) {
  const remove = useMutation({
    mutationFn: () => request<void>(base, 'DELETE'),
    onSuccess: onDeleted,
  })
  return (
    <FormDialog title={`删除「${name}」`} pending={remove.isPending} close={onClose}>
      {dismiss => (
        <div className="skill-delete-dialog">
          <div className="skill-delete-warning">
            <Icon name="alert" size={16} />
            <span>删除后无法恢复，确定要删除 Agent「{name}」吗？</span>
          </div>
          {remove.error && <p role="alert">{errorText(remove.error)}</p>}
          <div className="dialog-actions">
            <button type="button" className="secondary" disabled={remove.isPending} onClick={dismiss}>取消</button>
            <button type="button" className="danger" disabled={remove.isPending} onClick={() => remove.mutate()}>
              <Icon name={remove.isPending ? 'loader' : 'trash'} size={15} className={remove.isPending ? 'icon-spin' : undefined} />
              {remove.isPending ? '正在删除…' : '确认删除'}
            </button>
          </div>
        </div>
      )}
    </FormDialog>
  )
}
