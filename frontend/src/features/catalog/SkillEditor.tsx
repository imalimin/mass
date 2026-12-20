import { lazy, Suspense, useEffect, useMemo, useRef, useState, type ReactNode } from 'react'
import { createPortal } from 'react-dom'
import { Link } from 'react-router-dom'
import { useMutation, useQuery } from '@tanstack/react-query'
import Markdown from 'react-markdown'
import remarkGfm from 'remark-gfm'
import { spacePath } from '../../app/routes'
import { FormDialog } from '../../components/FormDialog'
import { Icon } from '../../components/Icon'
import { useSnackbar } from '../../components/Snackbar'
import { APIError, list, payloadText, request, type Schema } from '../../lib/api'
import { sortVersionsDesc } from '../../lib/versions'
import './skillEditor.css'

const CodeEditor = lazy(() => import('./CodeEditor'))

type Draft = Schema['DefinitionDraft']
type Doc = Schema['DefinitionDocument']
type Asset = Schema['DefinitionAsset']
type Version = Schema['DefinitionVersion']
type FolderNode = { folders: Map<string, FolderNode>; files: Asset[] }

const SKILL_DOCUMENT = 'SKILL.md'
const MAX_RESOURCE_BYTES = 8 * 1024 * 1024
const DEFINITION_NAME_PATTERN = String.raw`[a-z][a-z0-9_\-]{0,63}`
const DEFINITION_NAME_HINT = '以小写英文字母开头，最多 64 个字符，可使用小写英文字母、数字、连字符（-）和下划线（_）。'

const LANGUAGES: Record<string, { monaco: string; label: string }> = {
  md: { monaco: 'markdown', label: 'Markdown' },
  yaml: { monaco: 'yaml', label: 'YAML' },
  yml: { monaco: 'yaml', label: 'YAML' },
  js: { monaco: 'javascript', label: 'JavaScript' },
  mjs: { monaco: 'javascript', label: 'JavaScript' },
  cjs: { monaco: 'javascript', label: 'JavaScript' },
  ts: { monaco: 'typescript', label: 'TypeScript' },
  py: { monaco: 'python', label: 'Python' },
  json: { monaco: 'json', label: 'JSON' },
  sh: { monaco: 'shell', label: 'Shell' },
  bash: { monaco: 'shell', label: 'Shell' },
  html: { monaco: 'html', label: 'HTML' },
  css: { monaco: 'css', label: 'CSS' },
  sql: { monaco: 'sql', label: 'SQL' },
  go: { monaco: 'go', label: 'Go' },
  txt: { monaco: 'plaintext', label: 'Text' },
}

const newFolder = (): FolderNode => ({ folders: new Map(), files: [] })
const errorText = (e: unknown) => (e instanceof Error ? e.message : '操作未完成')
const resourceParent = (path: string) => path.slice(0, Math.max(0, path.lastIndexOf('/')))

function assetPayload(space: string, asset: Asset): string {
  const path = `/spaces/${space}/payloads/${asset.object_id}`
  return asset.package ? `${path}?${new URLSearchParams({ path: asset.path })}` : path
}

function getLanguageInfo(path: string): { monaco: string; label: string } {
  const ext = path.split('.').at(-1)?.toLowerCase() ?? ''
  return Object.hasOwn(LANGUAGES, ext) ? LANGUAGES[ext] : { monaco: 'plaintext', label: ext ? ext.toUpperCase() : 'Text' }
}

function formatBytes(bytes: number): string {
  if (bytes < 1024) return `${bytes} B`
  if (bytes < 1024 * 1024) return `${(bytes / 1024).toFixed(1)} KB`
  return `${(bytes / (1024 * 1024)).toFixed(2)} MB`
}

function formatVersionTime(value?: string): string {
  if (!value) return ''
  const d = new Date(value)
  if (Number.isNaN(d.getTime())) return ''
  return `${d.getFullYear()}-${String(d.getMonth() + 1).padStart(2, '0')}-${String(d.getDate()).padStart(2, '0')} ${String(d.getHours()).padStart(2, '0')}:${String(d.getMinutes()).padStart(2, '0')}`
}

function countLines(text?: string): number {
  if (!text) return 0
  return text.split('\n').length
}

function readBlobAsBase64(bytes: Blob): Promise<string> {
  return new Promise((resolve, reject) => {
    const reader = new FileReader()
    reader.onload = () => resolve(String(reader.result).split(',')[1] ?? '')
    reader.onerror = () => reject(new Error('读取文件失败'))
    reader.readAsDataURL(bytes)
  })
}

export function SkillEditor({
  space,
  id,
  onCopied,
  onDeleted,
  refresh,
}: {
  space: Schema['Space']
  id: string
  onCopied: (id: string) => void
  onDeleted: () => void
  refresh: () => void
}) {
  const query = useQuery({
    queryKey: ['private', space.id, 'skill', id, 'draft'],
    queryFn: ({ signal }) => request<Draft>(`/spaces/${space.id}/skills/${id}/draft`, 'GET', undefined, signal),
  })
  if (query.error && !query.data) {
    return <div className="skill-empty-center"><p role="alert">{query.error.message}</p></div>
  }
  if (!query.data) {
    return <div className="skill-empty-center"><p role="status">正在读取 Skill 定义…</p></div>
  }
  return (
    <SkillEditorStudio
      space={space}
      id={id}
      initial={query.data}
      onCopied={onCopied}
      onDeleted={onDeleted}
      refresh={refresh}
    />
  )
}

function SkillEditorStudio({
  space,
  id,
  initial,
  onCopied,
  onDeleted,
  refresh,
}: {
  space: Schema['Space']
  id: string
  initial: Draft
  onCopied: (id: string) => void
  onDeleted: () => void
  refresh: () => void
}) {
  const base = `/spaces/${space.id}/skills/${id}`
  const { showSnackbar } = useSnackbar()

  const [draft, setDraft] = useState(initial)
  const [doc, setDoc] = useState<Doc>(initial.document)
  const [activePath, setActivePath] = useState(SKILL_DOCUMENT)
  const [markdownMode, setMarkdownMode] = useState<'edit' | 'preview'>('edit')
  const [resourceEdits, setResourceEdits] = useState(() => new Map<string, string>())
  const [closedFolders, setClosedFolders] = useState<string[]>([])
  const [creating, setCreating] = useState<'file' | 'directory' | null>(null)
  const [newPath, setNewPath] = useState('')
  const [createError, setCreateError] = useState('')
  const [conflict, setConflict] = useState<Draft | null>(null)
  const [copyDialogOpen, setCopyDialogOpen] = useState(false)
  const [deleteDialogOpen, setDeleteDialogOpen] = useState(false)
  const [overwriteZipFile, setOverwriteZipFile] = useState<File | null>(null)
  const uploadInputRef = useRef<HTMLInputElement>(null)
  const overwriteZipInputRef = useRef<HTMLInputElement>(null)

  const versions = useQuery({
    queryKey: ['private', space.id, 'skill', id, 'versions'],
    queryFn: ({ signal }) => list<Version>(`${base}/versions?include_bundle=false`, signal),
  })

  const { root, folders } = useMemo(() => {
    const rootNode = newFolder()
    const folderSet = new Set<string>()
    const ensureFolder = (folderPath: string) => {
      if (!folderPath) return rootNode
      let current = rootNode
      let prefix = ''
      for (const segment of folderPath.split('/')) {
        prefix = prefix ? `${prefix}/${segment}` : segment
        folderSet.add(prefix)
        if (!current.folders.has(segment)) current.folders.set(segment, newFolder())
        current = current.folders.get(segment)!
      }
      return current
    }
    for (const dir of doc.directories ?? []) ensureFolder(dir)
    for (const file of doc.assets ?? []) ensureFolder(resourceParent(file.path)).files.push(file)
    return { root: rootNode, folders: folderSet }
  }, [doc.assets, doc.directories])

  const assets = useMemo(() => doc.assets ?? [], [doc.assets])
  const activeAsset = assets.find(a => a.path === activePath)
  const activeDirectory = folders.has(activePath) ? activePath : undefined
  const resolvedPath = activeAsset?.path ?? activeDirectory ?? SKILL_DOCUMENT
  const targetParent = activeDirectory ?? resourceParent(resolvedPath)
  const payload = activeAsset ? assetPayload(space.id, activeAsset) : undefined

  const resourceContent = useQuery({
    queryKey: ['private', space.id, 'skill-file', payload],
    enabled: !!payload,
    queryFn: ({ signal }) => payloadText(payload!, signal, { maxBytes: MAX_RESOURCE_BYTES, utf8Only: true }),
    retry: false,
    staleTime: Infinity,
  })

  const documentChanged = useMemo(
    () => JSON.stringify(doc) !== JSON.stringify(draft.document),
    [doc, draft.document],
  )
  const anyChanged = documentChanged || resourceEdits.size > 0

  useEffect(() => {
    if (!anyChanged) return
    const confirmExit = (event: BeforeUnloadEvent) => {
      event.preventDefault()
      event.returnValue = ''
    }
    window.addEventListener('beforeunload', confirmExit)
    return () => window.removeEventListener('beforeunload', confirmExit)
  }, [anyChanged])

  const changeResource = (path: string, text: string | undefined) => {
    setResourceEdits(previous => {
      if (previous.get(path) === text) return previous
      const next = new Map(previous)
      if (text === undefined) next.delete(path)
      else next.set(path, text)
      return next
    })
  }

  const acceptDraft = (next: Draft) => {
    setDraft(next)
    setDoc(next.document)
    setConflict(null)
    refresh()
  }

  const acceptResourceChange = (next: Draft, target?: string) => {
    setDraft(next)
    setDoc(current => ({
      ...current,
      directories: next.document.directories,
      assets: next.document.assets?.filter(
        asset => asset.path === target || current.assets?.some(local => local.path === asset.path),
      ),
    }))
    setConflict(null)
    refresh()
  }

  const handleMutationError = async (error: Error) => {
    if (error instanceof APIError && error.code === 'draft_conflict') {
      try {
        setConflict(await request<Draft>(`${base}/draft`))
      } catch {
        // request handles revoked access
      }
    }
  }

  const saveDraft = useMutation({
    mutationFn: (options: { directory?: string; nextDoc?: Doc; removedPath?: string } = {}) => {
      const document = options.directory
        ? { ...draft.document, directories: [...(draft.document.directories ?? []), options.directory] }
        : (options.nextDoc ?? doc)
      return request<Draft>(`${base}/draft`, 'PUT', { expected_revision: draft.revision, document })
    },
    onSuccess: (next, options) => {
      if (options.directory) {
        acceptResourceChange(next)
        setActivePath(options.directory)
        showSnackbar({ title: '已新建目录', detail: options.directory, icon: 'check' })
      } else if (options.removedPath) {
        acceptDraft(next)
        changeResource(options.removedPath, undefined)
        setActivePath(SKILL_DOCUMENT)
        showSnackbar({ title: '已删除文件', detail: options.removedPath, icon: 'trash' })
      } else {
        acceptDraft(next)
        showSnackbar({ title: '草稿已保存', detail: `草稿 r${next.revision} 已更新`, icon: 'check' })
      }
    },
    onError: handleMutationError,
  })

  const uploadResource = useMutation({
    mutationFn: async ({
      target,
      bytes,
      edited,
      creating: isCreating,
    }: {
      target: string
      bytes: Blob
      edited?: Asset
      creating?: boolean
    }) => {
      if (isCreating && draft.document.assets?.some(a => a.path.toLowerCase() === target.toLowerCase())) {
        throw new Error('此位置已有同名文件。')
      }
      if (bytes.size > MAX_RESOURCE_BYTES) {
        throw new Error('资源文件不能超过 8 MiB。')
      }
      const data = await readBlobAsBase64(bytes)
      return request<Draft>(`${base}/resources`, 'POST', {
        expected_revision: draft.revision,
        path: target,
        media_type: edited?.media_type || bytes.type || 'application/octet-stream',
        data_base64: data,
      })
    },
    onSuccess: (next, { target, edited, creating: isCreating }) => {
      acceptResourceChange(next, target)
      if (edited) {
        changeResource(edited.path, undefined)
        showSnackbar({ title: '文件已保存', detail: target, icon: 'check' })
      } else if (isCreating) {
        setActivePath(target)
        showSnackbar({ title: '已新建文件', detail: target, icon: 'check' })
      } else {
        changeResource(target, undefined)
        setActivePath(target)
        showSnackbar({ title: '资源已上传', detail: target, icon: 'check' })
      }
    },
    onError: handleMutationError,
  })

  const overwriteWithZip = useMutation({
    mutationFn: (file: File) =>
      request<Draft>(
        `${base}/import?${new URLSearchParams({ expected_revision: String(draft.revision) })}`,
        'POST',
        new Blob([file], { type: 'application/zip' }),
      ),
    onSuccess: next => {
      setOverwriteZipFile(null)
      setResourceEdits(new Map())
      setClosedFolders([])
      setActivePath(SKILL_DOCUMENT)
      setMarkdownMode('edit')
      saveDraft.reset()
      uploadResource.reset()
      acceptDraft(next)
      showSnackbar({
        title: '已上传 ZIP 覆盖当前草稿',
        detail: `草稿 r${next.revision} 已更新，确认无误后可发布新版本`,
        icon: 'check',
      })
    },
    onError: async error => {
      if (error instanceof APIError && error.code === 'draft_conflict') {
        setOverwriteZipFile(null)
      }
      await handleMutationError(error)
    },
  })

  const publish = useMutation({
    mutationFn: () => request<Version>(`${base}/versions`, 'POST', { expected_revision: draft.revision }),
    onSuccess: version => {
      refresh()
      void versions.refetch()
      showSnackbar({
        title: `已发布 ${version.label}`,
        detail: '新版本已固定并可供 Agent 绑定与下载',
        icon: 'rocket',
      })
    },
    onError: handleMutationError,
  })

  const toggleSkillArchive = useMutation({
    mutationFn: () => request(`${base}/archive`, 'PUT', { archived: !draft.archived }),
    onSuccess: async () => {
      const latest = await request<Draft>(`${base}/draft`)
      acceptDraft(latest)
      showSnackbar({
        title: latest.archived ? 'Skill 已归档' : 'Skill 已恢复',
        icon: 'check',
      })
    },
    onError: handleMutationError,
  })

  const toggleVersionArchive = useMutation({
    mutationFn: (version: Version) =>
      request(`${base}/versions/${version.id}/archive`, 'PUT', { archived: !version.archived }),
    onSuccess: (_res, version) => {
      void versions.refetch()
      refresh()
      showSnackbar({
        title: version.archived ? `已恢复 ${version.label}` : `已归档 ${version.label}`,
        icon: 'check',
      })
    },
    onError: error => {
      showSnackbar({ title: '版本状态更新失败', detail: errorText(error), icon: 'alert', role: 'alert', durationMs: 6000 })
    },
  })

  const downloadPackage = useMutation({
    mutationFn: async (version: Version) => {
      const response = await fetch(`/api/v1${base}/versions/${version.id}/package`, { credentials: 'same-origin' })
      if (!response.ok) {
        const data = (await response.json().catch(() => ({}))) as Partial<Schema['Error']>
        if (response.status === 401) window.dispatchEvent(new Event('mass-session-expired'))
        throw new APIError(response.status, data.code ?? 'unknown', data.message, data.details)
      }
      const blob = await response.blob()
      const disposition = response.headers.get('Content-Disposition') ?? ''
      const matched = disposition.match(/filename\*?=(?:UTF-8''|")?([^";\n]+)"?/i)
      const filename = matched ? decodeURIComponent(matched[1]) : `${draft.name}-${version.label}.zip`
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
      showSnackbar({ title: '已下载 Skill 包', detail: filename, icon: 'download' })
    },
    onError: error => {
      showSnackbar({ title: '下载失败', detail: errorText(error), icon: 'alert', role: 'alert', durationMs: 6000 })
    },
  })

  const pending = saveDraft.isPending || uploadResource.isPending || overwriteWithZip.isPending || publish.isPending || toggleSkillArchive.isPending

  const activeResourceEdit = activeAsset ? resourceEdits.get(activeAsset.path) : undefined
  const activeValue = activeAsset
    ? (resourceContent.isError ? undefined : activeResourceEdit ?? resourceContent.data)
    : activeDirectory
      ? undefined
      : doc.markdown
  const activeChanged = activeAsset
    ? activeResourceEdit !== undefined
    : !activeDirectory && documentChanged

  const canSaveActive = !pending && !draft.archived && (
    activeAsset
      ? activeResourceEdit !== undefined
      : documentChanged
  )

  const handleSave = () => {
    if (!canSaveActive) return
    if (activeAsset && activeResourceEdit !== undefined) {
      uploadResource.mutate({
        target: activeAsset.path,
        bytes: new Blob([activeResourceEdit], { type: activeAsset.media_type || 'text/plain' }),
        edited: activeAsset,
      })
    } else if (documentChanged) {
      saveDraft.mutate({})
    }
  }

  const handleRemoveAsset = (asset: Asset) => {
    const nextAssets = assets.filter(a => a.path !== asset.path)
    if (!documentChanged) {
      saveDraft.mutate({ nextDoc: { ...doc, assets: nextAssets }, removedPath: asset.path })
    } else {
      setDoc(current => ({ ...current, assets: nextAssets }))
      changeResource(asset.path, undefined)
      setActivePath(SKILL_DOCUMENT)
      showSnackbar({ title: '已从草稿移除文件', detail: `${asset.path}（保存草稿后生效）`, icon: 'trash' })
    }
  }

  const openCreate = (kind: 'file' | 'directory') => {
    setCreating(kind)
    setNewPath(targetParent ? `${targetParent}/` : '')
    setCreateError('')
  }

  const submitCreate = async () => {
    const path = newPath.trim()
    if (!creating || !path) return
    if (/[\\:]/.test(path) || path.split('/').some(segment => !segment || segment === '.' || segment === '..')) {
      setCreateError('请输入相对于 Skill 根目录的合法路径。')
      return
    }
    const existingPaths = [...folders, SKILL_DOCUMENT, ...assets.map(file => file.path)]
    if (existingPaths.some(existing => existing.toLowerCase() === path.toLowerCase())) {
      setCreateError('此位置已有同名文件或目录。')
      return
    }
    setCreateError('')
    try {
      if (creating === 'file') {
        await uploadResource.mutateAsync({
          target: path,
          bytes: new Blob([], { type: 'text/plain' }),
          creating: true,
        })
      } else {
        await saveDraft.mutateAsync({ directory: path })
      }
      setClosedFolders(previous => previous.filter(folder => !path.startsWith(`${folder}/`)))
      setCreating(null)
    } catch (error) {
      setCreateError(errorText(error))
    }
  }

  const handleFileUpload = (file: File) => {
    const target = targetParent ? `${targetParent}/${file.name}` : file.name
    uploadResource.mutate({ target, bytes: file })
  }

  const versionList = useMemo(() => sortVersionsDesc(versions.data ?? []), [versions.data])
  const latestActiveVersion = useMemo(
    () => versionList.find(v => !v.archived) ?? versionList[0],
    [versionList],
  )
  const totalBytes = useMemo(() => {
    const markdownSize = new TextEncoder().encode(doc.markdown).length
    const assetsSize = assets.reduce((sum, item) => sum + (item.size ?? 0), 0)
    return markdownSize + assetsSize
  }, [doc.markdown, assets])

  const langInfo = getLanguageInfo(resolvedPath)
  const lineCount = countLines(activeValue)

  const renderFileItem = (path: string, dirty: boolean, depth: number) => {
    const fileName = path.split('/').at(-1) ?? path
    const isCurrent = path === resolvedPath
    return (
      <li key={path}>
        <button
          type="button"
          className="skill-tree-item"
          style={{ paddingLeft: 10 + depth * 14 }}
          aria-current={isCurrent ? 'true' : undefined}
          title={path}
          onClick={() => {
            setActivePath(path)
            if (path !== SKILL_DOCUMENT) setMarkdownMode('edit')
          }}
        >
          <Icon name={path === SKILL_DOCUMENT ? 'file' : 'code'} size={14} className="skill-tree-icon" />
          <span className="skill-tree-label">{fileName}</span>
          {dirty && <span className="skill-dirty-dot" title="未保存修改" aria-label="未保存" />}
        </button>
      </li>
    )
  }

  const renderFolderTree = (folder: FolderNode, prefix = '', depth = 0): ReactNode => (
    <>
      {[...folder.folders].sort(([a], [b]) => a.localeCompare(b)).map(([name, child]) => {
        const path = prefix ? `${prefix}/${name}` : name
        const expanded = !closedFolders.includes(path)
        const isCurrent = path === resolvedPath
        return (
          <li key={path}>
            <div className="skill-tree-folder-row" style={{ paddingLeft: 6 + depth * 14 }}>
              <button
                type="button"
                className="skill-tree-chevron"
                aria-label={`${expanded ? '折叠' : '展开'} ${path}`}
                aria-expanded={expanded}
                onClick={() =>
                  setClosedFolders(prev => (expanded ? [...prev, path] : prev.filter(p => p !== path)))
                }
              >
                <Icon name="chevron" size={13} className={expanded ? 'is-expanded' : undefined} />
              </button>
              <button
                type="button"
                className="skill-tree-item is-folder"
                aria-current={isCurrent ? 'true' : undefined}
                title={path}
                onClick={() => setActivePath(path)}
              >
                <Icon name="folder" size={14} className="skill-tree-icon" />
                <span className="skill-tree-label">{name}</span>
              </button>
            </div>
            {expanded && <ul className="skill-tree-branch">{renderFolderTree(child, path, depth + 1)}</ul>}
          </li>
        )
      })}
      {[...folder.files]
        .sort((a, b) => a.path.localeCompare(b.path))
        .map(file => renderFileItem(file.path, resourceEdits.has(file.path), depth))}
    </>
  )

  const pageErrors = [
    !saveDraft.variables?.directory && saveDraft.error,
    !uploadResource.variables?.creating && uploadResource.error,
    publish.error,
    toggleSkillArchive.error,
    versions.error,
  ].filter(Boolean)

  return (
    <div
      className="skill-studio"
      onKeyDownCapture={event => {
        if ((event.metaKey || event.ctrlKey) && event.key.toLowerCase() === 's') {
          event.preventDefault()
          handleSave()
        }
      }}
    >
      {/* Top Studio Header Bar */}
      <header className="skill-studio-header">
        <div className="skill-studio-header-left">
          <nav className="breadcrumbs" aria-label="面包屑">
            <Link to={spacePath(space.id)}>{space.name}</Link>
            <span aria-hidden="true">/</span>
            <Link to={spacePath(space.id, 'skills')}>Skills</Link>
            <span aria-hidden="true">/</span>
            <span aria-current="page">{draft.name}</span>
          </nav>

          {draft.archived ? (
            <span className="skill-status-pill is-archived">
              <span className="dot" />已归档 · 只读
            </span>
          ) : activeChanged ? (
            <span className="skill-status-pill is-dirty" role="status">
              <span className="dot" />{resolvedPath} · 未保存
            </span>
          ) : anyChanged ? (
            <span className="skill-status-pill is-dirty" role="status">
              <span className="dot" />有未保存修改
            </span>
          ) : (
            <span className="skill-status-pill is-saved" role="status">
              <span className="dot" />草稿 r{draft.revision} · 已保存
            </span>
          )}

          {latestActiveVersion ? (
            <SkillVersionPopover
              versions={versionList}
              latest={latestActiveVersion}
              downloadingId={downloadPackage.isPending ? downloadPackage.variables?.id : undefined}
              archivingId={toggleVersionArchive.isPending ? toggleVersionArchive.variables?.id : undefined}
              disabledArchive={pending || anyChanged}
              onDownload={v => downloadPackage.mutate(v)}
              onToggleArchive={v => toggleVersionArchive.mutate(v)}
            />
          ) : (
            <span className="skill-status-pill is-muted">尚未发布</span>
          )}
        </div>

        <div className="skill-studio-actions">
          <button
            type="button"
            className="secondary"
            disabled={pending || draft.archived}
            title="上传 ZIP 包覆盖当前 Skill 草稿"
            onClick={() => overwriteZipInputRef.current?.click()}
          >
            <Icon
              name={overwriteWithZip.isPending ? 'loader' : 'upload'}
              size={15}
              className={overwriteWithZip.isPending ? 'icon-spin' : undefined}
            />
            {overwriteWithZip.isPending ? '正在覆盖…' : '上传 ZIP 覆盖'}
          </button>
          <input
            ref={overwriteZipInputRef}
            type="file"
            accept=".zip"
            hidden
            aria-label="上传 Skill ZIP 包覆盖当前版本"
            onChange={event => {
              const file = event.currentTarget.files?.[0]
              event.currentTarget.value = ''
              if (file) {
                overwriteWithZip.reset()
                setOverwriteZipFile(file)
              }
            }}
          />

          <button
            type="button"
            className="secondary"
            disabled={!canSaveActive}
            title="保存当前文件（⌘S / Ctrl+S）"
            onClick={handleSave}
          >
            <Icon
              name={saveDraft.isPending || uploadResource.isPending ? 'loader' : 'check'}
              size={15}
              className={saveDraft.isPending || uploadResource.isPending ? 'icon-spin' : undefined}
            />
            {activeAsset ? '保存文件' : '保存'}
          </button>

          <button
            type="button"
            disabled={pending || anyChanged || draft.archived}
            title={anyChanged ? '请先保存修改后再发布版本' : '发布新的不可变版本'}
            onClick={() => publish.mutate()}
          >
            <Icon
              name={publish.isPending ? 'loader' : 'rocket'}
              size={15}
              className={publish.isPending ? 'icon-spin' : undefined}
            />
            {publish.isPending ? '正在发布…' : '发布版本'}
          </button>

          <SkillOverflowMenu
            archived={draft.archived}
            disabled={pending || anyChanged}
            canDownload={!!latestActiveVersion}
            downloading={downloadPackage.isPending}
            downloadTitle={latestActiveVersion ? `下载 ${latestActiveVersion.label} ZIP 包` : '发布版本后可下载 Skill 包'}
            onDownload={() => { if (latestActiveVersion) downloadPackage.mutate(latestActiveVersion) }}
            onCopy={() => setCopyDialogOpen(true)}
            onToggleArchive={() => toggleSkillArchive.mutate()}
            onDelete={() => setDeleteDialogOpen(true)}
          />
        </div>
      </header>

      {/* Inline Errors & Draft Conflict Banner */}
      {pageErrors.length > 0 && (
        <div className="skill-banner is-error" role="alert">
          <Icon name="alert" size={16} />
          <div className="skill-banner-text">
            {pageErrors.map((err, i) => <span key={i}>{errorText(err)}</span>)}
          </div>
        </div>
      )}

      {conflict && (
        <div className="skill-conflict-panel" role="alert">
          <div className="skill-conflict-head">
            <span><Icon name="alert" size={16} />草稿已被其他编辑者更新，本地修改已保留，请检查差异后重新载入。</span>
            <button
              type="button"
              className="secondary"
              disabled={pending}
              onClick={() => {
                acceptDraft(conflict)
                setResourceEdits(new Map())
                saveDraft.reset()
                uploadResource.reset()
                overwriteWithZip.reset()
              }}
            >
              载入服务器草稿
            </button>
          </div>
          <div className="skill-conflict-diff">
            <Suspense fallback={<div className="skill-empty-center">正在读取差异…</div>}>
              <CodeEditor
                label="草稿冲突差异"
                language="json"
                original={JSON.stringify(conflict.document, null, 2)}
                value={JSON.stringify(doc, null, 2)}
              />
            </Suspense>
          </div>
        </div>
      )}

      {/* Main 2-Pane IDE Workspace */}
      <div className="skill-studio-body">
        <aside className="skill-file-rail" aria-label="Skill 文件目录">
          <div className="skill-rail-header">
            <span className="skill-rail-title">文件目录</span>
            {!draft.archived && (
              <div className="skill-rail-tools">
                <button
                  type="button"
                  className="icon-button skill-rail-btn"
                  disabled={pending}
                  title="新建文件"
                  aria-label="新建文件"
                  onClick={() => openCreate('file')}
                >
                  <Icon name="plus" size={15} />
                </button>
                <button
                  type="button"
                  className="icon-button skill-rail-btn"
                  disabled={pending}
                  title="新建目录"
                  aria-label="新建目录"
                  onClick={() => openCreate('directory')}
                >
                  <Icon name="folder" size={15} />
                </button>
                <button
                  type="button"
                  className="icon-button skill-rail-btn"
                  disabled={pending}
                  title="上传资源文件（最大 8 MiB）"
                  aria-label="上传资源文件"
                  onClick={() => uploadInputRef.current?.click()}
                >
                  <Icon name={uploadResource.isPending && !uploadResource.variables?.edited && !uploadResource.variables?.creating ? 'loader' : 'upload'} size={15} className={uploadResource.isPending && !uploadResource.variables?.edited && !uploadResource.variables?.creating ? 'icon-spin' : undefined} />
                </button>
                <input
                  ref={uploadInputRef}
                  type="file"
                  hidden
                  aria-label="上传资源文件"
                  onChange={event => {
                    const file = event.currentTarget.files?.[0]
                    event.currentTarget.value = ''
                    if (file) handleFileUpload(file)
                  }}
                />
              </div>
            )}
          </div>

          {creating && (
            <form
              className="skill-inline-create"
              onSubmit={event => {
                event.preventDefault()
                if (!pending) void submitCreate()
              }}
            >
              <input
                autoFocus
                value={newPath}
                maxLength={512}
                disabled={pending}
                placeholder={creating === 'file' ? 'scripts/helper.py' : 'scripts/utils'}
                aria-label={creating === 'file' ? '新文件路径' : '新目录路径'}
                onChange={event => {
                  setNewPath(event.target.value)
                  if (createError) setCreateError('')
                }}
                onKeyDown={event => {
                  if (event.key === 'Escape') {
                    setCreating(null)
                    setCreateError('')
                  }
                }}
              />
              <div className="skill-inline-create-actions">
                <span className="skill-inline-create-hint">
                  {creating === 'file' ? '新建文件' : '新建目录'} · Enter 确认
                </span>
                <div className="skill-inline-create-btns">
                  <button type="button" className="secondary" disabled={pending} onClick={() => setCreating(null)}>
                    取消
                  </button>
                  <button type="submit" disabled={pending || !newPath.trim()}>
                    创建
                  </button>
                </div>
              </div>
              {createError && <p className="skill-inline-create-error" role="alert">{createError}</p>}
            </form>
          )}

          <ul className="skill-tree-list" role="tree" aria-label="文件树">
            {renderFileItem(SKILL_DOCUMENT, documentChanged, 0)}
            {renderFolderTree(root)}
          </ul>

          <div className="skill-rail-footer">
            <span>{1 + assets.length} 个文件</span>
            <span>{formatBytes(totalBytes)}</span>
          </div>
        </aside>

        <section className="skill-editor-pane" aria-label="代码编辑区">
          <div className="skill-pane-toolbar">
            <div className="skill-pane-file">
              <Icon name={activeDirectory ? 'folder' : resolvedPath === SKILL_DOCUMENT ? 'file' : 'code'} size={15} className="skill-pane-file-icon" />
              <strong className="skill-pane-path" title={resolvedPath}>{resolvedPath}</strong>
              {!activeDirectory && <span className="skill-lang-badge">{langInfo.label}</span>}
              {activeAsset?.size !== undefined && (
                <span className="skill-pane-meta">{formatBytes(activeAsset.size)}</span>
              )}
            </div>

            <div className="skill-pane-controls">
              {!activeAsset && !activeDirectory && (
                <div className="skill-mode-switch" role="tablist" aria-label="编辑模式">
                  <button
                    type="button"
                    role="tab"
                    aria-selected={markdownMode === 'edit'}
                    className={markdownMode === 'edit' ? 'is-active' : undefined}
                    onClick={() => setMarkdownMode('edit')}
                  >
                    <Icon name="edit" size={13} />编辑
                  </button>
                  <button
                    type="button"
                    role="tab"
                    aria-selected={markdownMode === 'preview'}
                    className={markdownMode === 'preview' ? 'is-active' : undefined}
                    onClick={() => setMarkdownMode('preview')}
                  >
                    <Icon name="eye" size={13} />预览
                  </button>
                </div>
              )}

              {activeAsset && (
                <>
                  {activeChanged && !draft.archived && (
                    <button
                      type="button"
                      className="secondary skill-pane-btn"
                      disabled={pending}
                      onClick={() => changeResource(activeAsset.path, undefined)}
                    >
                      <Icon name="refresh" size={13} />还原修改
                    </button>
                  )}
                  <a
                    className="skill-pane-link"
                    href={`/api/v1${payload}`}
                    download={activeAsset.path.split('/').at(-1)}
                  >
                    <Icon name="download" size={13} />下载
                  </a>
                  {!draft.archived && (
                    <button
                      type="button"
                      className="secondary skill-pane-btn is-danger"
                      disabled={pending}
                      onClick={() => handleRemoveAsset(activeAsset)}
                    >
                      <Icon name="trash" size={13} />删除文件
                    </button>
                  )}
                </>
              )}
            </div>
          </div>

          <div className="skill-pane-body">
            {activeDirectory ? (
              <div className="skill-empty-center">
                <div className="skill-empty-card">
                  <Icon name="folder" size={26} />
                  <strong>{activeDirectory}/</strong>
                  <p className="muted">选择此目录内的文件进行编辑，或直接在此目录新建、上传文件。</p>
                  {!draft.archived && (
                    <div className="skill-empty-actions">
                      <button type="button" className="secondary" disabled={pending} onClick={() => openCreate('file')}>
                        <Icon name="plus" size={14} />新建文件
                      </button>
                      <button type="button" className="secondary" disabled={pending} onClick={() => uploadInputRef.current?.click()}>
                        <Icon name="upload" size={14} />上传文件
                      </button>
                    </div>
                  )}
                </div>
              </div>
            ) : activeAsset && resourceContent.isPending ? (
              <div className="skill-empty-center" role="status">
                <Icon name="loader" size={18} className="icon-spin" />
                <span>正在读取文件…</span>
              </div>
            ) : activeAsset && resourceContent.isError ? (
              <div className="skill-empty-center">
                <div className="skill-empty-card">
                  <Icon name="file" size={26} />
                  <strong>无法在文本编辑器中预览此文件</strong>
                  <p className="muted" role="alert">{resourceContent.error.message}</p>
                  <div className="skill-empty-actions">
                    <button type="button" className="secondary" onClick={() => { void resourceContent.refetch() }}>
                      <Icon name="refresh" size={14} />重新读取
                    </button>
                    <a
                      className="skill-pane-link"
                      href={`/api/v1${payload}`}
                      download={activeAsset.path.split('/').at(-1)}
                    >
                      <Icon name="download" size={14} />下载文件
                    </a>
                  </div>
                </div>
              </div>
            ) : !activeAsset && markdownMode === 'preview' ? (
              <div className="skill-markdown-preview">
                {doc.markdown.trim() ? (
                  <Markdown
                    remarkPlugins={[remarkGfm]}
                    skipHtml
                    components={{
                      img: () => null,
                      a: ({ href, children }) =>
                        href && /^https?:\/\//i.test(href)
                          ? <a href={href} target="_blank" rel="noreferrer">{children}</a>
                          : <span>{children}</span>,
                    }}
                  >
                    {doc.markdown}
                  </Markdown>
                ) : (
                  <p className="muted">SKILL.md 暂无正文内容。</p>
                )}
              </div>
            ) : activeValue !== undefined ? (
              <Suspense fallback={<div className="skill-empty-center" role="status">正在载入编辑器…</div>}>
                <CodeEditor
                  key={resolvedPath}
                  label={resolvedPath}
                  language={langInfo.monaco}
                  value={activeValue}
                  readOnly={draft.archived || pending}
                  onChange={
                    activeAsset
                      ? text => changeResource(activeAsset.path, text === resourceContent.data ? undefined : text)
                      : markdown => setDoc(current => ({ ...current, markdown }))
                  }
                />
              </Suspense>
            ) : null}
          </div>

          <footer className="skill-pane-statusbar">
            <span>
              {activeDirectory
                ? `目录 · ${activeDirectory}`
                : `${langInfo.label} · UTF-8 · ${lineCount} 行`}
            </span>
            <span>{draft.archived ? '已归档 · 只读模式' : '⌘S / Ctrl+S 保存当前文件'}</span>
          </footer>
        </section>
      </div>

      {/* Overwrite Skill ZIP Confirmation Dialog */}
      {overwriteZipFile && (
        <FormDialog
          title={`覆盖当前 Skill「${draft.name}」`}
          pending={overwriteWithZip.isPending}
          close={() => {
            setOverwriteZipFile(null)
            overwriteWithZip.reset()
          }}
        >
          {dismiss => (
            <div className="skill-delete-dialog">
              <div className="skill-overwrite-file">
                <Icon name="file" size={15} />
                <strong title={overwriteZipFile.name}>{overwriteZipFile.name}</strong>
                <span className="muted">{formatBytes(overwriteZipFile.size)}</span>
              </div>
              <div className="skill-delete-warning">
                <Icon name="alert" size={16} />
                <span>
                  确认后将使用该 ZIP 包中的 SKILL.md 与全部文件覆盖当前草稿，未包含在 ZIP 包中的现有文件会被移除（已发布的历史版本不受影响）。
                  {anyChanged ? ' 当前编辑器中的未保存修改也会一并被覆盖。' : ''}
                </span>
              </div>
              {overwriteWithZip.error && <p role="alert">{errorText(overwriteWithZip.error)}</p>}
              <div className="dialog-actions">
                <button
                  type="button"
                  className="secondary"
                  disabled={overwriteWithZip.isPending}
                  onClick={() => overwriteZipInputRef.current?.click()}
                >
                  重新选择
                </button>
                <button
                  type="button"
                  className="secondary"
                  disabled={overwriteWithZip.isPending}
                  onClick={dismiss}
                >
                  <Icon name="close" />取消
                </button>
                <button
                  type="button"
                  disabled={overwriteWithZip.isPending}
                  onClick={() => overwriteWithZip.mutate(overwriteZipFile)}
                >
                  <Icon
                    name={overwriteWithZip.isPending ? 'loader' : 'upload'}
                    size={15}
                    className={overwriteWithZip.isPending ? 'icon-spin' : undefined}
                  />
                  {overwriteWithZip.isPending ? '正在覆盖…' : '确认覆盖'}
                </button>
              </div>
            </div>
          )}
        </FormDialog>
      )}

      {/* Copy Skill Dialog */}
      {copyDialogOpen && (
        <CopySkillDialog
          base={base}
          sourceName={draft.name}
          onClose={() => setCopyDialogOpen(false)}
          onCopied={newId => {
            setCopyDialogOpen(false)
            showSnackbar({ title: '已复制为新 Skill', icon: 'copy' })
            refresh()
            onCopied(newId)
          }}
        />
      )}

      {/* Delete Skill Dialog */}
      {deleteDialogOpen && (
        <DeleteSkillDialog
          space={space.id}
          base={`/spaces/${space.id}/skills`}
          skill={{ id, name: draft.name }}
          onClose={() => setDeleteDialogOpen(false)}
          onDeleted={() => {
            setDeleteDialogOpen(false)
            showSnackbar({ title: `已删除 Skill「${draft.name}」`, icon: 'trash' })
            refresh()
            onDeleted()
          }}
        />
      )}
    </div>
  )
}

function SkillVersionPopover({
  versions,
  latest,
  downloadingId,
  archivingId,
  disabledArchive,
  onDownload,
  onToggleArchive,
}: {
  versions: Version[]
  latest: Version
  downloadingId?: string
  archivingId?: string
  disabledArchive: boolean
  onDownload: (version: Version) => void
  onToggleArchive: (version: Version) => void
}) {
  const [pos, setPos] = useState<{ top: number; left: number } | null>(null)
  const triggerRef = useRef<HTMLButtonElement>(null)
  const popoverRef = useRef<HTMLDivElement>(null)
  const open = pos !== null

  useEffect(() => {
    if (!open) return
    const close = () => setPos(null)
    const onPointerDown = (event: PointerEvent) => {
      const target = event.target as Node | null
      if (target && (popoverRef.current?.contains(target) || triggerRef.current?.contains(target))) return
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
    const width = 310
    const left = Math.max(8, Math.min(rect.left, window.innerWidth - width - 8))
    setPos({ top: rect.bottom + 6, left })
  }

  return (
    <>
      <button
        ref={triggerRef}
        type="button"
        className="skill-status-pill is-version skill-version-trigger"
        aria-haspopup="dialog"
        aria-expanded={open}
        onClick={toggle}
      >
        <span>已发布 {latest.label}</span>
        <Icon name="chevron" size={12} className={open ? 'is-expanded' : undefined} />
      </button>

      {open && createPortal(
        <div
          ref={popoverRef}
          className="skill-version-popover"
          role="dialog"
          aria-label="已发布版本"
          style={{ top: pos.top, left: pos.left }}
        >
          <div className="skill-version-popover-head">
            <strong>已发布版本</strong>
            <span>共 {versions.length} 个</span>
          </div>
          <ul className="skill-version-popover-list">
            {versions.map(v => (
              <li key={v.id} className="skill-version-row">
                <div className="skill-version-meta">
                  <div className="skill-version-label-line">
                    <strong>{v.label}</strong>
                    {v.archived && <span className="skill-version-archived">已归档</span>}
                  </div>
                  <time dateTime={v.created_at}>{formatVersionTime(v.created_at)}</time>
                </div>
                <div className="skill-version-row-actions">
                  <button
                    type="button"
                    className="icon-button"
                    title={`下载 ${v.label} ZIP`}
                    aria-label={`下载 ${v.label} ZIP`}
                    disabled={downloadingId === v.id}
                    onClick={() => onDownload(v)}
                  >
                    <Icon
                      name={downloadingId === v.id ? 'loader' : 'download'}
                      size={14}
                      className={downloadingId === v.id ? 'icon-spin' : undefined}
                    />
                  </button>
                  <button
                    type="button"
                    className="icon-button"
                    title={v.archived ? `恢复 ${v.label}` : `归档 ${v.label}`}
                    aria-label={v.archived ? `恢复 ${v.label}` : `归档 ${v.label}`}
                    disabled={disabledArchive || archivingId === v.id}
                    onClick={() => onToggleArchive(v)}
                  >
                    <Icon
                      name={archivingId === v.id ? 'loader' : v.archived ? 'refresh' : 'ban'}
                      size={14}
                      className={archivingId === v.id ? 'icon-spin' : undefined}
                    />
                  </button>
                </div>
              </li>
            ))}
          </ul>
        </div>,
        document.body,
      )}
    </>
  )
}

function SkillOverflowMenu({
  archived,
  disabled,
  canDownload,
  downloading,
  downloadTitle,
  onDownload,
  onCopy,
  onToggleArchive,
  onDelete,
}: {
  archived: boolean
  disabled: boolean
  canDownload: boolean
  downloading: boolean
  downloadTitle: string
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
          style={{ top: pos.top, right: pos.right, minWidth: 168 }}
        >
          <button
            type="button"
            role="menuitem"
            className="skill-menu-item"
            disabled={!canDownload || downloading}
            title={downloadTitle}
            onClick={() => { setPos(null); onDownload() }}
          >
            <Icon
              name={downloading ? 'loader' : 'download'}
              size={15}
              className={downloading ? 'icon-spin' : undefined}
            />
            {downloading ? '正在打包…' : '下载 Skill 包'}
          </button>
          <button
            type="button"
            role="menuitem"
            className="skill-menu-item"
            disabled={disabled}
            onClick={() => { setPos(null); onCopy() }}
          >
            <Icon name="copy" size={15} />复制为新 Skill
          </button>
          <button
            type="button"
            role="menuitem"
            className="skill-menu-item"
            disabled={disabled}
            onClick={() => { setPos(null); onToggleArchive() }}
          >
            <Icon name="ban" size={15} />{archived ? '恢复 Skill' : '归档 Skill'}
          </button>
          <div className="skill-menu-divider" role="separator" />
          <button
            type="button"
            role="menuitem"
            className="skill-menu-item danger"
            onClick={() => { setPos(null); onDelete() }}
          >
            <Icon name="trash" size={15} />删除 Skill
          </button>
        </div>,
        document.body,
      )}
    </>
  )
}

function CopySkillDialog({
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
    onSuccess: created => onCopied(created.id),
  })

  return (
    <FormDialog title={`复制「${sourceName}」`} pending={copy.isPending} close={onClose}>
      {dismiss => (
        <form
          className="openapi-form"
          onSubmit={event => {
            event.preventDefault()
            if (!copy.isPending && name.trim()) copy.mutate()
          }}
        >
          <label>
            新 Skill 名称
            <input
              value={name}
              onChange={event => {
                setName(event.target.value)
                if (copy.isError) copy.reset()
              }}
              pattern={DEFINITION_NAME_PATTERN}
              maxLength={64}
              required
              autoFocus
              disabled={copy.isPending}
            />
          </label>
          <small style={{ marginTop: -10 }}>{DEFINITION_NAME_HINT}</small>
          {copy.error && <p role="alert">{errorText(copy.error)}</p>}
          <div className="dialog-actions">
            <button type="button" className="secondary" disabled={copy.isPending} onClick={dismiss}>
              取消
            </button>
            <button type="submit" disabled={copy.isPending || !name.trim()}>
              {copy.isPending ? '正在复制…' : '复制定义'}
            </button>
          </div>
        </form>
      )}
    </FormDialog>
  )
}

export function DeleteSkillDialog({
  space,
  base,
  skill,
  onClose,
  onDeleted,
}: {
  space: string
  base: string
  skill: Pick<Schema['Definition'], 'id' | 'name'>
  onClose: () => void
  onDeleted: () => void
}) {
  const [step, setStep] = useState<'confirm' | 'second'>('confirm')
  const usageQuery = useQuery({
    queryKey: ['private', space, 'skill', skill.id, 'usage'],
    queryFn: ({ signal }) => request<Schema['SkillUsageList']>(`${base}/${skill.id}/usage`, 'GET', undefined, signal),
    staleTime: 0,
    gcTime: 0,
  })
  const remove = useMutation({
    mutationFn: () => request<void>(`${base}/${skill.id}`, 'DELETE'),
    onSuccess: onDeleted,
  })
  const checking = usageQuery.isPending || usageQuery.isFetching
  const usage = usageQuery.data?.items ?? []
  const inUse = usage.length > 0
  const title = step === 'second' ? `再次确认删除「${skill.name}」` : `删除「${skill.name}」`

  return (
    <FormDialog title={title} pending={remove.isPending} close={onClose}>
      {dismiss => (
        <div className="skill-delete-dialog">
          {checking && (
            <p role="status" className="muted skill-delete-loading">
              <Icon name="loader" size={16} className="icon-spin" />
              正在检查是否有 Agent 正在使用该 Skill…
            </p>
          )}
          {!checking && usageQuery.isError && <p role="alert">{errorText(usageQuery.error)}</p>}
          {!checking && usageQuery.isSuccess && !inUse && (
            <>
              <p className="muted">当前没有 Agent 正在使用该 Skill。</p>
              <div className="skill-delete-warning">
                <Icon name="alert" size={16} />
                <span>删除后无法恢复，确定要删除 Skill「{skill.name}」吗？</span>
              </div>
            </>
          )}
          {!checking && usageQuery.isSuccess && inUse && step === 'confirm' && (
            <>
              <div className="skill-delete-warning">
                <Icon name="alert" size={16} />
                <span>
                  检测到以下 {usage.length} 个 Agent 正在使用该 Skill，删除可能影响这些 Agent 的配置或运行，且删除后无法恢复：
                </span>
              </div>
              <ul className="skill-usage-list">
                {usage.map(agent => {
                  const scopes = [...(agent.in_draft ? ['草稿'] : []), ...agent.versions]
                  return (
                    <li key={agent.agent_id}>
                      <strong>{agent.name}</strong>
                      <span>{scopes.join(' · ')}</span>
                    </li>
                  )
                })}
              </ul>
            </>
          )}
          {!checking && usageQuery.isSuccess && inUse && step === 'second' && (
            <div className="skill-delete-warning">
              <Icon name="alert" size={16} />
              <span>
                仍有 {usage.length} 个 Agent 正在使用 Skill「{skill.name}」。此操作不可撤销，删除后无法恢复，确定要永久删除吗？
              </span>
            </div>
          )}
          {remove.error && <p role="alert">{errorText(remove.error)}</p>}
          <div className="dialog-actions">
            {step === 'second' ? (
              <button type="button" className="secondary" disabled={remove.isPending} onClick={() => setStep('confirm')}>
                返回
              </button>
            ) : (
              <button type="button" className="secondary" disabled={remove.isPending} onClick={dismiss}>
                <Icon name="close" />取消
              </button>
            )}
            {checking ? (
              <button type="button" className="danger" disabled>
                <Icon name="loader" size={15} className="icon-spin" />正在检查…
              </button>
            ) : usageQuery.isError ? (
              <button type="button" className="secondary" onClick={() => { void usageQuery.refetch() }}>
                <Icon name="refresh" size={15} />重试检查
              </button>
            ) : inUse && step === 'confirm' ? (
              <button type="button" className="danger" onClick={() => setStep('second')}>
                继续删除
              </button>
            ) : (
              <button type="button" className="danger" disabled={remove.isPending} onClick={() => remove.mutate()}>
                <Icon name={remove.isPending ? 'loader' : 'trash'} size={15} className={remove.isPending ? 'icon-spin' : undefined} />
                {remove.isPending ? '正在删除…' : inUse ? '确认永久删除' : '确认删除'}
              </button>
            )}
          </div>
        </div>
      )}
    </FormDialog>
  )
}
