import { useEffect, useMemo, useRef, useState } from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Link, useNavigate, useParams, useSearchParams } from 'react-router-dom'
import { spacePath } from '../../app/routes'
import { Icon } from '../../components/Icon'
import { useSnackbar } from '../../components/Snackbar'
import { request, type Schema } from '../../lib/api'
import {
  MAX_CASE_TURNS,
  MAX_DATASET_BYTES,
  MAX_DATASET_CASES,
  MAX_IMAGES_PER_TURN,
  addTurnImages,
  buildExportJSON,
  collectExternalImageURLs,
  estimateDatasetBytes,
  formatBytes,
  isExternalHttpImageURL,
  isValidEvaluationImageURL,
  makeCase,
  makeTurn,
  normalizeDraftForSave,
  parseImportedCases,
  removeTurnImage,
  setTurnText,
  turnImages,
  turnText,
  validateDatasetDraft,
  type DatasetCase,
  type DatasetInput,
  type DatasetIssue,
  type DatasetPart,
  type ImportFormat,
} from './datasetImport'
import {
  IMAGE_ACCEPT,
  resolveImageMediaType,
  transloadDatasetImages,
  uploadEvaluationImage,
  uploadEvaluationImageFromURL,
} from './evaluationImages'
import { turnPreview } from './experimentMetrics'
import './datasetEditor.css'

type Dataset = Schema['EvaluationDataset']

function imageLabel(url: string, index: number): string {
  if (url.startsWith('/api/v1/spaces/')) return `已上传图片 ${index + 1}`
  try {
    const parsed = new URL(url)
    const seg = parsed.pathname.split('/').filter(Boolean).at(-1)
    return seg ? decodeURIComponent(seg) : parsed.hostname
  } catch {
    return `图片 ${index + 1}`
  }
}

function issueLabel(kind: DatasetIssue['kind']): string {
  switch (kind) {
    case 'empty': return '为空'
    case 'oversized': return '超长'
    case 'too_many_images': return `图片超过 ${MAX_IMAGES_PER_TURN} 张`
    case 'invalid_image': return '图片链接无效'
    case 'unsupported_media': return '包含不支持的视频'
  }
}

function issueDetail(kind: DatasetIssue['kind']): string {
  switch (kind) {
    case 'empty': return '请填写本轮用户输入或添加图片，或移除此空轮次'
    case 'oversized': return '本轮文本超过 256 KB 限制'
    case 'too_many_images': return `单轮最多支持 ${MAX_IMAGES_PER_TURN} 张图片`
    case 'invalid_image': return '包含无效的图片链接（仅支持当前空间已上传到 TOS 的图片）'
    case 'unsupported_media': return '暂不支持视频输入 (video_url)'
  }
}

function clonePart(part: DatasetPart): DatasetPart {
  if (part.type === 'image_url') return { type: 'image_url', image_url: { url: part.image_url.url } }
  if (part.type === 'video_url') return { type: 'video_url', video_url: { url: part.video_url.url } }
  return { type: 'text', text: part.text }
}

const evaluationDateTime = new Intl.DateTimeFormat('sv-SE', {
  year: 'numeric',
  month: '2-digit',
  day: '2-digit',
  hour: '2-digit',
  minute: '2-digit',
  hourCycle: 'h23',
})

function moveItem<T>(items: T[], index: number, delta: number): T[] {
  const target = index + delta
  if (target < 0 || target >= items.length) return items
  const next = [...items]
  ;[next[index], next[target]] = [next[target], next[index]]
  return next
}

function padCaseNum(index: number): string {
  return `#${String(index + 1).padStart(2, '0')}`
}

function countTurns(cases: DatasetCase[]): number {
  return cases.reduce((sum, item) => sum + item.turns.length, 0)
}

function countCaseImages(c: DatasetCase): number {
  return c.turns.reduce((sum, _, idx) => sum + turnImages(c, idx).length, 0)
}

function cloneDraft(source: DatasetInput): DatasetInput {
  return {
    name: source.name,
    cases: source.cases.map(c => ({
      turns: c.turns.map(t => ({
        content: t.content.map(clonePart),
      })),
    })),
  }
}

export function DatasetEditor({ space }: { space: string }) {
  const { datasetId = 'new' } = useParams()
  const [params, setParams] = useSearchParams()
  const navigate = useNavigate()
  const client = useQueryClient()
  const { showSnackbar } = useSnackbar()

  const fresh = datasetId === 'new'
  const versionParam = params.get('version')
  const base = `/spaces/${space}/evaluation/datasets`
  const listPath = spacePath(space, 'evaluation/datasets')

  // Always know the latest version number so the version selector lists v1..vN.
  const latestQuery = useQuery({
    queryKey: ['private', space, 'evaluation', 'dataset', datasetId, null],
    enabled: !fresh,
    queryFn: ({ signal }) => request<Dataset>(`${base}/${datasetId}`, 'GET', undefined, signal),
  })

  const activeQuery = useQuery({
    queryKey: ['private', space, 'evaluation', 'dataset', datasetId, versionParam],
    enabled: !fresh && !!versionParam,
    queryFn: ({ signal }) =>
      request<Dataset>(`${base}/${datasetId}/versions/${encodeURIComponent(versionParam!)}`, 'GET', undefined, signal),
  })

  const viewedDataset = versionParam ? activeQuery.data : latestQuery.data
  const latestVersion = latestQuery.data?.version ?? viewedDataset?.version ?? 0
  const viewingVersion = viewedDataset?.version ?? (versionParam ? Number(versionParam) : latestVersion)
  const readOnly = !fresh && !!versionParam && (latestVersion === 0 || viewingVersion !== latestVersion)

  const [draft, setDraft] = useState<DatasetInput>(() => ({ name: '', cases: [makeCase()] }))
  const [baseSnapshot, setBaseSnapshot] = useState<string>(() => JSON.stringify({ name: '', cases: [makeCase()] }))
  const [selectedIndex, setSelectedIndex] = useState(0)
  const [search, setSearch] = useState('')
  const [versionMenuOpen, setVersionMenuOpen] = useState(false)
  const [importOpen, setImportOpen] = useState(false)
  const [showErrors, setShowErrors] = useState(false)
  const [restoredFrom, setRestoredFrom] = useState<number | null>(null)
  const [uploadingTurnKey, setUploadingTurnKey] = useState<string | null>(null)
  const [dragTurnKey, setDragTurnKey] = useState<string | null>(null)
  const [urlInputTurnKey, setUrlInputTurnKey] = useState<string | null>(null)
  const [urlDraft, setUrlDraft] = useState('')
  const [urlError, setUrlError] = useState('')
  const [lightbox, setLightbox] = useState<{ src: string; name: string } | null>(null)

  const pendingRestoreRef = useRef<DatasetInput | null>(null)
  const versionMenuRef = useRef<HTMLDivElement>(null)
  const turnRefs = useRef<Record<string, HTMLTextAreaElement | null>>({})
  const imageInputRefs = useRef<Record<string, HTMLInputElement | null>>({})
  const focusTargetRef = useRef<{ caseIndex: number; turnIndex: number } | null>(null)

  // Synchronize draft when loaded dataset/version changes.
  useEffect(() => {
    if (fresh) return
    if (pendingRestoreRef.current && !versionParam) {
      const restored = pendingRestoreRef.current
      pendingRestoreRef.current = null
      setDraft(cloneDraft(restored))
      if (latestQuery.data) {
        setBaseSnapshot(JSON.stringify({ name: latestQuery.data.name, cases: latestQuery.data.cases ?? [] }))
      }
      setSelectedIndex(0)
      setShowErrors(false)
      return
    }
    if (!viewedDataset) return
    const nextDraft: DatasetInput = {
      name: viewedDataset.name,
      cases: viewedDataset.cases ? cloneDraft({ name: viewedDataset.name, cases: viewedDataset.cases }).cases : [],
    }
    setDraft(nextDraft)
    setBaseSnapshot(JSON.stringify(nextDraft))
    setSelectedIndex(prev => (nextDraft.cases.length === 0 ? 0 : Math.min(prev, nextDraft.cases.length - 1)))
    setShowErrors(false)
    setRestoredFrom(null)
  }, [fresh, versionParam, viewedDataset, latestQuery.data])

  // Close version dropdown on outside click or Escape.
  useEffect(() => {
    if (!versionMenuOpen) return
    const onPointerDown = (event: PointerEvent) => {
      if (!versionMenuRef.current?.contains(event.target as Node)) setVersionMenuOpen(false)
    }
    const onKeyDown = (event: KeyboardEvent) => {
      if (event.key === 'Escape') setVersionMenuOpen(false)
    }
    window.addEventListener('pointerdown', onPointerDown)
    window.addEventListener('keydown', onKeyDown)
    return () => {
      window.removeEventListener('pointerdown', onPointerDown)
      window.removeEventListener('keydown', onKeyDown)
    }
  }, [versionMenuOpen])

  // Focus newly added or jumped-to turn textarea after render.
  useEffect(() => {
    const target = focusTargetRef.current
    if (!target || target.caseIndex !== selectedIndex) return
    focusTargetRef.current = null
    const node = turnRefs.current[`${target.caseIndex}:${target.turnIndex}`]
    if (node) {
      node.focus()
      node.scrollIntoView({ block: 'nearest' })
    }
  }, [selectedIndex, draft.cases])

  // Close lightbox on Escape.
  useEffect(() => {
    if (!lightbox) return
    const onKeyDown = (event: KeyboardEvent) => {
      if (event.key === 'Escape') setLightbox(null)
    }
    window.addEventListener('keydown', onKeyDown)
    return () => window.removeEventListener('keydown', onKeyDown)
  }, [lightbox])

  const validation = useMemo(() => validateDatasetDraft(draft, space), [draft, space])
  const dirty = useMemo(() => (fresh ? true : JSON.stringify(draft) !== baseSnapshot), [fresh, draft, baseSnapshot])

  const save = useMutation({
    mutationFn: async () => {
      const normalized = normalizeDraftForSave(draft)
      if (estimateDatasetBytes(normalized) > MAX_DATASET_BYTES) {
        throw new Error('整份评测集不能超过 1 MB，请减少输入内容。')
      }
      return request<Dataset>(fresh ? base : `${base}/${datasetId}/versions`, 'POST', normalized)
    },
    onSuccess: saved => {
      const nextSnap = JSON.stringify({ name: saved.name, cases: saved.cases ?? [] })
      setBaseSnapshot(nextSnap)
      setRestoredFrom(null)
      setShowErrors(false)
      client.setQueryData(['private', space, 'evaluation', 'dataset', saved.id, null], saved)
      void client.invalidateQueries({ queryKey: ['private', space, 'evaluation', 'datasets'] })
      showSnackbar({
        title: fresh ? '已创建评测集 v1' : `已保存为评测集 v${saved.version}`,
        detail: saved.name,
        icon: 'check',
      })
      if (fresh) {
        navigate(spacePath(space, `evaluation/datasets/${saved.id}`), { replace: true })
      } else if (versionParam) {
        setParams({}, { replace: true })
      }
    },
  })

  const attemptSave = () => {
    if (readOnly || save.isPending) return
    const trimmedDraft = draft.name !== draft.name.trim()
      ? { ...draft, name: draft.name.trim() }
      : draft
    if (trimmedDraft !== draft) setDraft(trimmedDraft)
    const check = validateDatasetDraft(trimmedDraft, space)
    if (!check.valid) {
      setShowErrors(true)
      if (check.issues.length > 0) {
        const first = check.issues[0]
        jumpToIssue(first.caseIndex, first.turnIndex)
      }
      return
    }
    save.mutate()
  }

  // Global keyboard shortcuts: Cmd/Ctrl+S to save, Alt+ArrowUp/Down to switch cases.
  const attemptSaveRef = useRef(attemptSave)
  attemptSaveRef.current = attemptSave
  useEffect(() => {
    const onKeyDown = (event: KeyboardEvent) => {
      if ((event.metaKey || event.ctrlKey) && event.key.toLowerCase() === 's') {
        event.preventDefault()
        attemptSaveRef.current()
        return
      }
      if (event.altKey && (event.key === 'ArrowUp' || event.key === 'ArrowDown')) {
        event.preventDefault()
        setSelectedIndex(prev => {
          const next = event.key === 'ArrowUp' ? prev - 1 : prev + 1
          return Math.max(0, Math.min(draft.cases.length - 1, next))
        })
      }
    }
    window.addEventListener('keydown', onKeyDown)
    return () => window.removeEventListener('keydown', onKeyDown)
  }, [draft.cases.length])

  const jumpToIssue = (caseIndex: number, turnIndex: number) => {
    setSearch('')
    setSelectedIndex(caseIndex)
    focusTargetRef.current = { caseIndex, turnIndex }
    window.setTimeout(() => {
      const node = turnRefs.current[`${caseIndex}:${turnIndex}`]
      if (node) {
        node.focus()
        node.scrollIntoView({ block: 'nearest' })
      }
    }, 0)
  }

  const disabled = readOnly || save.isPending
  const safeIndex = draft.cases.length === 0 ? -1 : Math.min(selectedIndex, draft.cases.length - 1)
  const activeCase = safeIndex >= 0 ? draft.cases[safeIndex] : undefined

  const issueByCase = useMemo(() => {
    const map = new Map<number, typeof validation.issues>()
    for (const issue of validation.issues) {
      const list = map.get(issue.caseIndex) ?? []
      list.push(issue)
      map.set(issue.caseIndex, list)
    }
    return map
  }, [validation.issues])

  const filteredCases = useMemo(() => {
    const q = search.trim().toLowerCase()
    return draft.cases
      .map((item, index) => ({ item, index }))
      .filter(({ item, index }) => {
        if (!q) return true
        const tag = padCaseNum(index).toLowerCase()
        if (tag.includes(q) || String(index + 1) === q) return true
        return item.turns.some((_, t) =>
          turnText(item, t).toLowerCase().includes(q)
          || turnImages(item, t).some(url => url.toLowerCase().includes(q)),
        )
      })
  }, [draft.cases, search])

  const updateCase = (index: number, nextCase: DatasetCase) => {
    setDraft(prev => ({
      ...prev,
      cases: prev.cases.map((c, i) => (i === index ? nextCase : c)),
    }))
  }

  const handleUploadTurnImages = async (caseIndex: number, turnIndex: number, incoming: Iterable<File>) => {
    if (disabled) return
    const selected = Array.from(incoming)
    if (selected.length === 0) return
    const currentCase = draft.cases[caseIndex]
    const currentTurn = currentCase?.turns[turnIndex]
    if (!currentCase || !currentTurn) return
    const existingCount = turnImages(currentCase, turnIndex).length
    const remaining = MAX_IMAGES_PER_TURN - existingCount
    if (remaining <= 0) {
      showSnackbar({ title: '图片数量已达上限', detail: `单轮最多支持 ${MAX_IMAGES_PER_TURN} 张图片`, icon: 'alert', role: 'alert' })
      return
    }
    const batch = selected.slice(0, remaining)
    const turnKey = `${caseIndex}:${turnIndex}`
    setUploadingTurnKey(turnKey)
    const uploadedURLs: string[] = []
    let firstErr = ''
    try {
      for (const file of batch) {
        try {
          const uploaded = await uploadEvaluationImage(space, file)
          uploadedURLs.push(uploaded.url)
        } catch (err) {
          if (!firstErr) firstErr = err instanceof Error ? err.message : '图片上传失败'
        }
      }
      if (uploadedURLs.length > 0) {
        setDraft(prev => ({
          ...prev,
          cases: prev.cases.map((c, ci) => (
            ci === caseIndex
              ? { turns: c.turns.map((t, ti) => (ti === turnIndex ? addTurnImages(t, uploadedURLs) : t)) }
              : c
          )),
        }))
      }
      if (firstErr) {
        showSnackbar({ title: '部分或全部图片上传失败', detail: firstErr, icon: 'alert', role: 'alert', durationMs: 5000 })
      } else if (selected.length > remaining) {
        showSnackbar({ title: `已添加 ${uploadedURLs.length} 张图片`, detail: `单轮最多支持 ${MAX_IMAGES_PER_TURN} 张，多余图片已忽略`, icon: 'check' })
      }
    } finally {
      setUploadingTurnKey(current => (current === turnKey ? null : current))
    }
  }

  const handleAddImageURL = async (caseIndex: number, turnIndex: number) => {
    if (disabled) return
    const trimmed = urlDraft.trim()
    if (!trimmed) {
      setUrlError('请输入图片 URL')
      return
    }
    const isSpaceURL = isValidEvaluationImageURL(trimmed, space)
    const isExternalURL = !isSpaceURL && isExternalHttpImageURL(trimmed)
    if (!isSpaceURL && !isExternalURL) {
      setUrlError('请输入当前空间已上传图片路径或有效的 http/https 图片链接')
      return
    }
    const currentCase = draft.cases[caseIndex]
    if (!currentCase) return
    if (turnImages(currentCase, turnIndex).length >= MAX_IMAGES_PER_TURN) {
      setUrlError(`单轮最多支持 ${MAX_IMAGES_PER_TURN} 张图片`)
      return
    }

    let finalURL = trimmed
    if (isExternalURL) {
      const turnKey = `${caseIndex}:${turnIndex}`
      setUploadingTurnKey(turnKey)
      setUrlError('')
      try {
        const uploaded = await uploadEvaluationImageFromURL(space, trimmed)
        finalURL = uploaded.url
      } catch (err) {
        setUrlError(err instanceof Error ? err.message : '图片转存到 TOS 失败')
        return
      } finally {
        setUploadingTurnKey(current => (current === turnKey ? null : current))
      }
    }

    setDraft(prev => ({
      ...prev,
      cases: prev.cases.map((c, ci) => (
        ci === caseIndex
          ? { turns: c.turns.map((t, ti) => (ti === turnIndex ? addTurnImages(t, [finalURL]) : t)) }
          : c
      )),
    }))
    setUrlDraft('')
    setUrlError('')
    setUrlInputTurnKey(null)
    if (isExternalURL) {
      showSnackbar({ title: '图片已转存到空间 TOS', icon: 'check' })
    }
  }

  const addCase = () => {
    if (disabled || draft.cases.length >= MAX_DATASET_CASES) return
    const nextIndex = draft.cases.length
    setDraft(prev => ({ ...prev, cases: [...prev.cases, makeCase()] }))
    setSearch('')
    setSelectedIndex(nextIndex)
    focusTargetRef.current = { caseIndex: nextIndex, turnIndex: 0 }
  }

  const duplicateCase = (index: number) => {
    if (disabled || draft.cases.length >= MAX_DATASET_CASES) return
    const source = draft.cases[index]
    if (!source) return
    const copy = cloneDraft({ name: '', cases: [source] }).cases[0]
    const nextIndex = index + 1
    setDraft(prev => {
      const next = [...prev.cases]
      next.splice(nextIndex, 0, copy)
      return { ...prev, cases: next }
    })
    setSelectedIndex(nextIndex)
  }

  const removeCase = (index: number) => {
    if (disabled) return
    setDraft(prev => ({ ...prev, cases: prev.cases.filter((_, i) => i !== index) }))
    setSelectedIndex(prev => {
      if (index < prev) return prev - 1
      if (index === prev) return Math.max(0, Math.min(prev, draft.cases.length - 2))
      return prev
    })
  }

  const moveCaseBy = (index: number, delta: number) => {
    if (disabled) return
    const target = index + delta
    if (target < 0 || target >= draft.cases.length) return
    setDraft(prev => ({ ...prev, cases: moveItem(prev.cases, index, delta) }))
    setSelectedIndex(target)
  }

  const addTurn = (caseIndex: number) => {
    if (disabled) return
    const current = draft.cases[caseIndex]
    if (!current || current.turns.length >= MAX_CASE_TURNS) return
    const nextTurnIndex = current.turns.length
    updateCase(caseIndex, { turns: [...current.turns, makeTurn()] })
    focusTargetRef.current = { caseIndex, turnIndex: nextTurnIndex }
  }

  const exportDataset = () => {
    const content = buildExportJSON(draft.name || 'dataset', draft.cases)
    const blob = new Blob([content], { type: 'application/json;charset=utf-8' })
    const url = URL.createObjectURL(blob)
    const a = document.createElement('a')
    const slug = (draft.name.trim() || 'dataset').replace(/[^\w\u4e00-\u9fa5.-]+/g, '_')
    a.href = url
    a.download = `${slug}${viewingVersion ? `-v${viewingVersion}` : ''}.json`
    document.body.appendChild(a)
    a.click()
    document.body.removeChild(a)
    URL.revokeObjectURL(url)
    showSnackbar({ title: '已导出评测集 JSON', detail: a.download, icon: 'download' })
  }

  const restoreHistoryAsDraft = () => {
    if (!viewedDataset) return
    pendingRestoreRef.current = {
      name: viewedDataset.name,
      cases: viewedDataset.cases ?? [],
    }
    setRestoredFrom(viewedDataset.version)
    setParams({})
    showSnackbar({
      title: `已载入 v${viewedDataset.version} 内容为新草稿`,
      detail: `确认修改后点击「保存为 v${latestVersion + 1}」生效`,
      icon: 'clock',
    })
  }

  const loading = !fresh && (versionParam ? activeQuery.isPending : latestQuery.isPending)
  const loadError = versionParam ? activeQuery.error : latestQuery.error

  if (loading) {
    return (
      <div className="dataset-studio">
        <div className="dataset-studio-center"><p role="status">正在读取评测集…</p></div>
      </div>
    )
  }
  if (loadError) {
    return (
      <div className="dataset-studio">
        <div className="dataset-studio-center">
          <p role="alert">{loadError.message}</p>
          <Link className="secondary" to={listPath}>返回评测集列表</Link>
        </div>
      </div>
    )
  }

  const totalTurns = countTurns(draft.cases)
  const quotaPct = Math.min(100, Math.round((validation.bytes / MAX_DATASET_BYTES) * 100))
  const quotaTone = validation.bytes > MAX_DATASET_BYTES ? 'is-danger' : quotaPct >= 80 ? 'is-warning' : ''
  const versionList = latestVersion > 0 ? Array.from({ length: latestVersion }, (_, i) => latestVersion - i) : []
  const firstIssue = validation.issues[0]

  return (
    <div className="dataset-studio" data-testid="dataset-studio">
      <header className="dataset-studio-header">
        <div className="dataset-header-left">
          <Link className="dataset-crumb-back" to={listPath}>
            <Icon name="arrowLeft" size={14} />评测集
          </Link>
          <span className="dataset-crumb-sep" aria-hidden="true">/</span>
          <label className={`dataset-name-wrap${readOnly ? ' is-readonly' : ''}${showErrors && validation.nameError ? ' is-invalid' : ''}`}>
            <span className="sr-only">评测集名称</span>
            <input
              type="text"
              aria-label="评测集名称"
              placeholder="输入评测集名称…"
              autoFocus={fresh}
              maxLength={100}
              disabled={disabled}
              value={draft.name}
              onChange={event => setDraft(prev => ({ ...prev, name: event.target.value }))}
            />
            {!readOnly && <Icon name="edit" size={13} className="dataset-name-edit-ico" />}
          </label>

          {!fresh && latestVersion > 0 && (
            <div className="dataset-version-picker" ref={versionMenuRef}>
              <button
                type="button"
                className={`dataset-pill is-version${versionMenuOpen ? ' is-open' : ''}`}
                aria-haspopup="menu"
                aria-expanded={versionMenuOpen}
                onClick={() => setVersionMenuOpen(open => !open)}
              >
                <span>{readOnly ? `v${viewingVersion} · 历史只读` : `v${latestVersion} · 当前`}</span>
                <Icon name="chevron" size={12} className="dataset-version-chevron" />
              </button>
              {versionMenuOpen && (
                <div className="dataset-version-menu" role="menu" aria-label="切换评测集版本">
                  <div className="dataset-version-menu-head">切换版本（共 {latestVersion} 个版本）</div>
                  <div className="dataset-version-menu-list">
                    {versionList.map(v => {
                      const isCurrent = v === latestVersion
                      const isViewing = v === viewingVersion
                      return (
                        <button
                          key={v}
                          type="button"
                          role="menuitemradio"
                          aria-checked={isViewing}
                          className={`dataset-version-option${isViewing ? ' is-active' : ''}`}
                          onClick={() => {
                            setVersionMenuOpen(false)
                            if (isCurrent) setParams({})
                            else setParams({ version: String(v) })
                          }}
                        >
                          <span className="dataset-version-option-title">
                            <strong>v{v}</strong>
                            {isCurrent && <span className="dataset-version-now-tag">当前</span>}
                            {v === 1 && !isCurrent && <span className="dataset-version-sub">· 初始版本</span>}
                          </span>
                          <small>{isViewing ? '正在查看' : isCurrent ? '可编辑' : '历史只读'}</small>
                        </button>
                      )
                    })}
                  </div>
                </div>
              )}
            </div>
          )}

          {fresh && (
            <span className="dataset-pill is-dirty">
              <span className="dot" aria-hidden="true" />新建 · 将创建 v1
            </span>
          )}
          {!fresh && !readOnly && (
            <span className={`dataset-pill ${dirty ? 'is-dirty' : 'is-saved'}`}>
              <span className="dot" aria-hidden="true" />
              {restoredFrom ? `已载入 v${restoredFrom} · 未保存` : dirty ? '未保存更改' : '已保存'}
            </span>
          )}
        </div>

        <div className="dataset-header-actions">
          {readOnly ? (
            <>
              <button type="button" className="ghost" disabled={draft.cases.length === 0} onClick={exportDataset}>
                <Icon name="download" size={14} />导出 v{viewingVersion}
              </button>
              <button type="button" className="subtle-accent" onClick={restoreHistoryAsDraft}>
                <Icon name="clock" size={14} />基于 v{viewingVersion} 恢复为草稿
              </button>
              <button type="button" onClick={() => setParams({})}>
                回到当前 v{latestVersion}
              </button>
            </>
          ) : (
            <>
              <button type="button" className="ghost" disabled={disabled} onClick={() => setImportOpen(true)}>
                <Icon name="upload" size={14} />批量导入
              </button>
              <button type="button" className="ghost" disabled={draft.cases.length === 0} onClick={exportDataset}>
                <Icon name="download" size={14} />导出 JSON
              </button>
              {!fresh && (
                <button
                  type="button"
                  className="subtle-accent"
                  disabled={draft.cases.length === 0}
                  onClick={() => navigate(`${spacePath(space, 'evaluation/experiments')}?dataset=${encodeURIComponent(datasetId)}`)}
                >
                  <Icon name="play" size={14} />发起实验
                </button>
              )}
              <button
                type="button"
                disabled={save.isPending || (!fresh && !dirty)}
                onClick={attemptSave}
              >
                {save.isPending ? <Icon name="loader" size={14} className="icon-spin" /> : <Icon name="check" size={14} />}
                <span>{save.isPending ? '正在保存…' : fresh ? '创建 v1' : `保存为 v${latestVersion + 1}`}</span>
                <kbd className="dataset-kbd">⌘S</kbd>
              </button>
            </>
          )}
        </div>
      </header>

      {save.error && (
        <div className="dataset-save-error" role="alert">
          <Icon name="alert" size={15} />
          <span>{save.error.message}</span>
        </div>
      )}

      <div className="dataset-workspace-split">
        {/* Left Master Case Rail */}
        <aside className="dataset-case-rail" aria-label="用例目录">
          <div className="dataset-rail-top">
            <label className="dataset-search-box">
              <Icon name="search" size={14} />
              <span className="sr-only">搜索用例</span>
              <input
                type="search"
                value={search}
                placeholder="搜索用例编号或提示词内容…"
                onChange={event => setSearch(event.target.value)}
              />
              {search && (
                <button type="button" className="dataset-search-clear" aria-label="清空搜索" onClick={() => setSearch('')}>
                  <Icon name="close" size={12} />
                </button>
              )}
            </label>
            <div className="dataset-rail-metrics">
              <div className="dataset-rail-metrics-row">
                <span><strong>{draft.cases.length}</strong> / {MAX_DATASET_CASES} 用例 · <strong>{totalTurns}</strong> 轮</span>
                <span className={quotaTone}>{formatBytes(validation.bytes)} / 1 MB</span>
              </div>
              <div className="dataset-quota-bar" aria-hidden="true">
                <div className={`dataset-quota-fill ${quotaTone}`} style={{ width: `${Math.max(2, quotaPct)}%` }} />
              </div>
            </div>
          </div>

          <div className="dataset-case-list" role="listbox" aria-label="用例列表">
            {filteredCases.length === 0 && (
              <div className="dataset-rail-empty">
                {draft.cases.length === 0 ? '暂无用例，点击下方添加或批量导入。' : '未匹配到相关用例。'}
              </div>
            )}
            {filteredCases.map(({ item, index }) => {
              const selected = index === safeIndex
              const caseIssues = issueByCase.get(index)
              const firstEmpty = caseIssues?.[0]
              const preview = item.turns[0] ? turnPreview(item.turns[0]) : ''
              const imageCount = countCaseImages(item)
              return (
                <div
                  key={index}
                  role="option"
                  aria-selected={selected}
                  tabIndex={0}
                  className={`dataset-case-item${selected ? ' is-selected' : ''}${firstEmpty ? ' is-error' : ''}`}
                  onClick={() => setSelectedIndex(index)}
                  onKeyDown={event => {
                    if (event.key === 'Enter' || event.key === ' ') {
                      event.preventDefault()
                      setSelectedIndex(index)
                    }
                  }}
                >
                  <div className="dataset-case-item-head">
                    <span className="dataset-case-num">{padCaseNum(index)}</span>
                    <span className="dataset-case-turns-badge">{item.turns.length} 轮</span>
                    {imageCount > 0 && (
                      <span className="dataset-case-images-badge">{imageCount} 图</span>
                    )}
                    {firstEmpty ? (
                      <span className="dataset-case-err-dot">
                        <Icon name="alert" size={11} />
                        第 {firstEmpty.turnIndex + 1} 轮{issueLabel(firstEmpty.kind)}
                      </span>
                    ) : !readOnly && (
                      <span className="dataset-case-hover-actions">
                        <button
                          type="button"
                          className="dataset-mini-icon"
                          title={`复制用例 ${padCaseNum(index)}`}
                          aria-label={`复制用例 ${index + 1}`}
                          disabled={disabled || draft.cases.length >= MAX_DATASET_CASES}
                          onClick={event => {
                            event.stopPropagation()
                            duplicateCase(index)
                          }}
                        >
                          <Icon name="copy" size={12} />
                        </button>
                        <button
                          type="button"
                          className="dataset-mini-icon is-danger"
                          title={`删除用例 ${padCaseNum(index)}`}
                          aria-label={`删除用例 ${index + 1}`}
                          disabled={disabled}
                          onClick={event => {
                            event.stopPropagation()
                            removeCase(index)
                          }}
                        >
                          <Icon name="trash" size={12} />
                        </button>
                      </span>
                    )}
                  </div>
                  <div className={`dataset-case-preview${preview ? '' : ' is-empty'}`}>
                    {preview || '（第 1 轮尚未填写内容）'}
                  </div>
                </div>
              )
            })}
          </div>

          {!readOnly && (
            <div className="dataset-rail-footer">
              <button
                type="button"
                className="subtle-accent"
                disabled={disabled || draft.cases.length >= MAX_DATASET_CASES}
                onClick={addCase}
              >
                <Icon name="plus" size={14} />添加用例
              </button>
            </div>
          )}
        </aside>

        {/* Right Detail Turn Timeline */}
        <section className="dataset-detail-pane" aria-label="用例详情编辑器">
          <div className="dataset-detail-scroll">
            <div className="dataset-detail-inner">
              {readOnly && viewedDataset && (
                <div className="dataset-readonly-banner" role="status">
                  <div className="dataset-readonly-banner-left">
                    <Icon name="clock" size={15} />
                    <span>
                      正在查看历史只读版本 <strong>v{viewedDataset.version}</strong>
                      （保存于 {evaluationDateTime.format(new Date(viewedDataset.saved_at))}），已锁定修改。
                    </span>
                  </div>
                  <button type="button" className="subtle-accent sm" onClick={restoreHistoryAsDraft}>
                    以此版本继续编辑（将存为 v{latestVersion + 1}）
                  </button>
                </div>
              )}

              {!activeCase ? (
                <div className="dataset-empty-detail">
                  <Icon name="list" size={34} />
                  <h3>还没有测试用例</h3>
                  <p>每条用例会单独开启会话，同一用例下的多轮用户输入按顺序依次发送。</p>
                  {!readOnly && (
                    <div className="dataset-empty-actions">
                      <button type="button" onClick={addCase}><Icon name="plus" size={15} />添加第一条用例</button>
                      <button type="button" className="secondary" onClick={() => setImportOpen(true)}><Icon name="upload" size={15} />批量导入用例</button>
                    </div>
                  )}
                </div>
              ) : (
                <>
                  <div className="dataset-detail-head">
                    <div className="dataset-detail-title-group">
                      <h2 className="dataset-detail-title">用例 {padCaseNum(safeIndex)}</h2>
                      <span className="dataset-pill">{activeCase.turns.length} / {MAX_CASE_TURNS} 轮对话</span>
                      <span className="dataset-detail-subtitle">独立会话 · 按顺序逐轮发送</span>
                    </div>
                    {!readOnly && (
                      <div className="dataset-detail-actions">
                        <button
                          type="button"
                          className="ghost sm"
                          aria-label={`上移用例 ${safeIndex + 1}`}
                          disabled={disabled || safeIndex === 0}
                          onClick={() => moveCaseBy(safeIndex, -1)}
                        >
                          <Icon name="arrowUp" size={13} />上移
                        </button>
                        <button
                          type="button"
                          className="ghost sm"
                          aria-label={`下移用例 ${safeIndex + 1}`}
                          disabled={disabled || safeIndex === draft.cases.length - 1}
                          onClick={() => moveCaseBy(safeIndex, 1)}
                        >
                          <Icon name="arrowDown" size={13} />下移
                        </button>
                        <button
                          type="button"
                          className="ghost sm"
                          disabled={disabled || draft.cases.length >= MAX_DATASET_CASES}
                          onClick={() => duplicateCase(safeIndex)}
                        >
                          <Icon name="copy" size={13} />复制用例
                        </button>
                        <button
                          type="button"
                          className="ghost sm is-danger"
                          disabled={disabled}
                          onClick={() => removeCase(safeIndex)}
                        >
                          <Icon name="trash" size={13} />删除
                        </button>
                      </div>
                    )}
                  </div>

                  <div className="dataset-timeline">
                    {activeCase.turns.map((_, turnIndex) => {
                      const text = turnText(activeCase, turnIndex)
                      const images = turnImages(activeCase, turnIndex)
                      const charCount = Array.from(text).length
                      const turnKey = `${safeIndex}:${turnIndex}`
                      const uploadingThisTurn = uploadingTurnKey === turnKey
                      const dragOverThisTurn = dragTurnKey === turnKey
                      const urlOpenThisTurn = urlInputTurnKey === turnKey
                      const turnIssue = issueByCase.get(safeIndex)?.find(i => i.turnIndex === turnIndex)
                      const showTurnError = !!turnIssue && (showErrors || turnIssue.kind !== 'empty')
                      return (
                        <div className="dataset-turn-row" key={turnIndex}>
                          <div className="dataset-turn-rail" aria-hidden="true">
                            <span className={`dataset-turn-node${readOnly ? ' is-readonly' : ''}${showTurnError ? ' is-error' : ''}`}>
                              {turnIndex + 1}
                            </span>
                            {turnIndex < activeCase.turns.length - 1 && <span className="dataset-turn-line" />}
                          </div>
                          <div
                            className={`dataset-turn-card${readOnly ? ' is-readonly' : ''}${showTurnError ? ' is-error' : ''}${dragOverThisTurn ? ' is-drag-over' : ''}`}
                            onDragOver={event => {
                              if (readOnly || disabled) return
                              if (Array.from(event.dataTransfer.items).some(item => item.kind === 'file')) {
                                event.preventDefault()
                                setDragTurnKey(turnKey)
                              }
                            }}
                            onDragLeave={event => {
                              if (dragOverThisTurn && !event.currentTarget.contains(event.relatedTarget as Node | null)) {
                                setDragTurnKey(null)
                              }
                            }}
                            onDrop={event => {
                              if (readOnly || disabled) return
                              event.preventDefault()
                              setDragTurnKey(null)
                              const dropped = Array.from(event.dataTransfer.files).filter(file => !!resolveImageMediaType(file))
                              if (dropped.length > 0) {
                                void handleUploadTurnImages(safeIndex, turnIndex, dropped)
                              }
                            }}
                          >
                            <div className="dataset-turn-card-head">
                              <div className="dataset-turn-card-label">
                                <span>第 {turnIndex + 1} 轮</span>
                                <span className="dataset-turn-role-tag">{turnIndex === 0 ? '首轮任务' : '多轮追问'}</span>
                                {images.length > 0 && (
                                  <span className="dataset-turn-image-tag">{images.length} / {MAX_IMAGES_PER_TURN} 图</span>
                                )}
                              </div>
                              <div className="dataset-turn-meta-right">
                                <span>{charCount} 字符</span>
                                {!readOnly && (
                                  <>
                                    <button
                                      type="button"
                                      className="ghost icon-only"
                                      title="上移本轮"
                                      aria-label={`上移用例 ${safeIndex + 1} 第 ${turnIndex + 1} 轮`}
                                      disabled={disabled || turnIndex === 0}
                                      onClick={() => updateCase(safeIndex, { turns: moveItem(activeCase.turns, turnIndex, -1) })}
                                    >
                                      <Icon name="arrowUp" size={13} />
                                    </button>
                                    <button
                                      type="button"
                                      className="ghost icon-only"
                                      title="下移本轮"
                                      aria-label={`下移用例 ${safeIndex + 1} 第 ${turnIndex + 1} 轮`}
                                      disabled={disabled || turnIndex === activeCase.turns.length - 1}
                                      onClick={() => updateCase(safeIndex, { turns: moveItem(activeCase.turns, turnIndex, 1) })}
                                    >
                                      <Icon name="arrowDown" size={13} />
                                    </button>
                                    <button
                                      type="button"
                                      className="ghost icon-only is-danger"
                                      title="移除本轮"
                                      aria-label={`移除用例 ${safeIndex + 1} 第 ${turnIndex + 1} 轮`}
                                      disabled={disabled || activeCase.turns.length === 1}
                                      onClick={() => updateCase(safeIndex, { turns: activeCase.turns.filter((__, i) => i !== turnIndex) })}
                                    >
                                      <Icon name="trash" size={13} />
                                    </button>
                                  </>
                                )}
                              </div>
                            </div>
                            <textarea
                              ref={node => { turnRefs.current[turnKey] = node }}
                              className="dataset-turn-textarea"
                              aria-label={`用例 ${safeIndex + 1} 第 ${turnIndex + 1} 轮用户输入`}
                              placeholder={turnIndex === 0
                                ? '输入本条用例的首轮用户任务（可直接粘贴或拖入图片）…'
                                : '输入后续追问或补充指令（可直接粘贴或拖入图片）…'}
                              rows={3}
                              readOnly={readOnly}
                              disabled={save.isPending}
                              value={text}
                              onChange={event => {
                                const val = event.target.value
                                updateCase(safeIndex, {
                                  turns: activeCase.turns.map((t, i) => (i === turnIndex ? setTurnText(t, val) : t)),
                                })
                              }}
                              onPaste={event => {
                                if (readOnly || disabled) return
                                const pastedImages = Array.from(event.clipboardData.items)
                                  .filter(item => item.kind === 'file' && item.type.startsWith('image/'))
                                  .map(item => item.getAsFile())
                                  .filter((file): file is File => file !== null)
                                if (pastedImages.length > 0) {
                                  event.preventDefault()
                                  void handleUploadTurnImages(safeIndex, turnIndex, pastedImages)
                                }
                              }}
                              onKeyDown={event => {
                                if (!readOnly && (event.metaKey || event.ctrlKey) && event.key === 'Enter') {
                                  event.preventDefault()
                                  addTurn(safeIndex)
                                }
                              }}
                            />
                            {images.length > 0 && (
                              <div className="dataset-turn-images" aria-label={`第 ${turnIndex + 1} 轮图片列表`}>
                                {images.map((imgUrl, imgIndex) => {
                                  const label = imageLabel(imgUrl, imgIndex)
                                  const invalidUrl = !isValidEvaluationImageURL(imgUrl, space)
                                  return (
                                    <div key={`${imgUrl}-${imgIndex}`} className={`dataset-turn-image-card${invalidUrl ? ' is-invalid' : ''}`}>
                                      <button
                                        type="button"
                                        className="dataset-turn-image-preview"
                                        title={`点击放大查看：${imgUrl}`}
                                        onClick={() => setLightbox({ src: imgUrl, name: label })}
                                      >
                                        <img src={imgUrl} alt={label} loading="lazy" />
                                      </button>
                                      <div className="dataset-turn-image-meta">
                                        <span className="dataset-turn-image-name" title={imgUrl}>{label}</span>
                                        {!readOnly && (
                                          <button
                                            type="button"
                                            className="dataset-turn-image-remove"
                                            title="移除图片"
                                            aria-label={`移除第 ${turnIndex + 1} 轮第 ${imgIndex + 1} 张图片`}
                                            disabled={disabled}
                                            onClick={() => updateCase(safeIndex, {
                                              turns: activeCase.turns.map((t, i) => (i === turnIndex ? removeTurnImage(t, imgIndex) : t)),
                                            })}
                                          >
                                            <Icon name="close" size={11} />
                                          </button>
                                        )}
                                      </div>
                                    </div>
                                  )
                                })}
                              </div>
                            )}
                            {!readOnly && (
                              <div className="dataset-turn-media-bar">
                                <input
                                  ref={node => { imageInputRefs.current[turnKey] = node }}
                                  type="file"
                                  hidden
                                  multiple
                                  accept={IMAGE_ACCEPT}
                                  onChange={event => {
                                    const files = event.currentTarget.files
                                    if (files && files.length > 0) {
                                      void handleUploadTurnImages(safeIndex, turnIndex, files)
                                    }
                                    event.currentTarget.value = ''
                                  }}
                                />
                                <button
                                  type="button"
                                  className="ghost sm"
                                  disabled={disabled || uploadingThisTurn || images.length >= MAX_IMAGES_PER_TURN}
                                  onClick={() => imageInputRefs.current[turnKey]?.click()}
                                >
                                  <Icon name={uploadingThisTurn ? 'loader' : 'upload'} size={13} className={uploadingThisTurn ? 'icon-spin' : undefined} />
                                  <span>{uploadingThisTurn ? '上传中…' : '上传图片'}</span>
                                </button>
                                <button
                                  type="button"
                                  className={`ghost sm${urlOpenThisTurn ? ' is-active' : ''}`}
                                  disabled={disabled || uploadingThisTurn || images.length >= MAX_IMAGES_PER_TURN}
                                  onClick={() => {
                                    if (urlOpenThisTurn) {
                                      setUrlInputTurnKey(null)
                                      setUrlError('')
                                    } else {
                                      setUrlInputTurnKey(turnKey)
                                      setUrlDraft('')
                                      setUrlError('')
                                    }
                                  }}
                                >
                                  <Icon name="plus" size={13} />
                                  <span>图片链接</span>
                                </button>
                                <span className="dataset-turn-media-hint">
                                  JPG/PNG/WebP/GIF · 超过 3 MB 自动降级 · 最多 {MAX_IMAGES_PER_TURN} 张
                                </span>
                              </div>
                            )}
                            {!readOnly && urlOpenThisTurn && (
                              <div className="dataset-turn-url-row">
                                <input
                                  type="url"
                                  className="dataset-turn-url-input"
                                  aria-label={`用例 ${safeIndex + 1} 第 ${turnIndex + 1} 轮图片 URL`}
                                  placeholder="粘贴公网图片 URL（https://...，将自动转存到当前空间 TOS）"
                                  disabled={disabled || uploadingThisTurn}
                                  value={urlDraft}
                                  onChange={event => { setUrlDraft(event.target.value); setUrlError('') }}
                                  onKeyDown={event => {
                                    if (event.key === 'Enter') {
                                      event.preventDefault()
                                      void handleAddImageURL(safeIndex, turnIndex)
                                    } else if (event.key === 'Escape' && !uploadingThisTurn) {
                                      setUrlInputTurnKey(null)
                                      setUrlError('')
                                    }
                                  }}
                                />
                                <button
                                  type="button"
                                  className="secondary sm"
                                  disabled={disabled || uploadingThisTurn}
                                  onClick={() => void handleAddImageURL(safeIndex, turnIndex)}
                                >
                                  {uploadingThisTurn ? '转存中…' : '转存添加'}
                                </button>
                                {urlError && <span className="dataset-turn-url-err">{urlError}</span>}
                              </div>
                            )}
                            {showTurnError && turnIssue && (
                              <div className="dataset-turn-error" role="alert">
                                <Icon name="alert" size={12} />
                                <span>{issueDetail(turnIssue.kind)}</span>
                              </div>
                            )}
                          </div>
                        </div>
                      )
                    })}
                  </div>

                  {!readOnly && (
                    <button
                      type="button"
                      className="dataset-add-turn-btn"
                      disabled={disabled || activeCase.turns.length >= MAX_CASE_TURNS}
                      onClick={() => addTurn(safeIndex)}
                    >
                      <Icon name="plus" size={14} />
                      <span>
                        {activeCase.turns.length >= MAX_CASE_TURNS
                          ? `已达单条用例上限（${MAX_CASE_TURNS} 轮）`
                          : `添加第 ${activeCase.turns.length + 1} 轮追问`}
                      </span>
                      {activeCase.turns.length < MAX_CASE_TURNS && (
                        <span className="hint">（⌘ + Enter · 最多 {MAX_CASE_TURNS} 轮）</span>
                      )}
                    </button>
                  )}
                </>
              )}
            </div>
          </div>

          <footer className="dataset-detail-footer">
            <div className="dataset-footer-status">
              {readOnly ? (
                <span>历史版本不可覆盖，可一键基于 v{viewingVersion} 恢复为新草稿并保存为 v{latestVersion + 1}。</span>
              ) : validation.nameError ? (
                <span className="is-error"><Icon name="alert" size={13} />{validation.nameError}</span>
              ) : validation.sizeError ? (
                <span className="is-error"><Icon name="alert" size={13} />{validation.sizeError}</span>
              ) : firstIssue ? (
                <>
                  <span className="is-error">
                    <Icon name="alert" size={13} />
                    {validation.issues.length} 处待修复：用例 {padCaseNum(firstIssue.caseIndex)} 第 {firstIssue.turnIndex + 1} 轮
                    {issueLabel(firstIssue.kind)}
                  </span>
                  <button
                    type="button"
                    className="dataset-jump-link"
                    onClick={() => jumpToIssue(firstIssue.caseIndex, firstIssue.turnIndex)}
                  >
                    立即跳转
                  </button>
                </>
              ) : (
                <span className="is-ok">
                  <Icon name="check" size={13} />校验通过 · 保存将生成不可变新版本（已有版本保持不变）
                </span>
              )}
            </div>
            {draft.cases.length > 0 && (
              <div className="dataset-footer-nav">
                <span>用例 {safeIndex + 1} / {draft.cases.length}</span>
                <button
                  type="button"
                  className="ghost sm"
                  disabled={safeIndex <= 0}
                  onClick={() => setSelectedIndex(i => Math.max(0, i - 1))}
                >
                  <Icon name="arrowUp" size={13} />上一条
                </button>
                <button
                  type="button"
                  className="ghost sm"
                  disabled={safeIndex >= draft.cases.length - 1}
                  onClick={() => setSelectedIndex(i => Math.min(draft.cases.length - 1, i + 1))}
                >
                  <Icon name="arrowDown" size={13} />下一条
                </button>
              </div>
            )}
          </footer>
        </section>
      </div>

      {importOpen && (
        <BatchImportDialog
          space={space}
          existingCount={draft.cases.length}
          onClose={() => setImportOpen(false)}
          onImport={(importedCases, mode, importedName) => {
            const firstNewIndex = mode === 'append' ? draft.cases.length : 0
            setDraft(prev => ({
              name: !prev.name.trim() && importedName ? importedName : prev.name,
              cases: mode === 'append' ? [...prev.cases, ...importedCases] : importedCases,
            }))
            setSearch('')
            setSelectedIndex(firstNewIndex)
            setImportOpen(false)
            showSnackbar({
              title: `已导入 ${importedCases.length} 条用例`,
              detail: mode === 'append' ? '已追加到当前列表末尾，别忘了保存版本' : '已替换当前全部用例，别忘了保存版本',
              icon: 'check',
            })
          }}
        />
      )}

      {lightbox && (
        <div
          className="eval-image-lightbox"
          role="dialog"
          aria-modal="true"
          aria-label={lightbox.name}
          onClick={() => setLightbox(null)}
        >
          <div className="eval-image-lightbox-body" onClick={event => event.stopPropagation()}>
            <div className="eval-image-lightbox-bar">
              <span title={lightbox.src}>{lightbox.name}</span>
              <div className="eval-image-lightbox-actions">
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
    </div>
  )
}

function BatchImportDialog({
  space,
  existingCount,
  onClose,
  onImport,
}: {
  space: string
  existingCount: number
  onClose: () => void
  onImport: (cases: DatasetCase[], mode: 'append' | 'replace', importedName?: string) => void
}) {
  const dialogRef = useRef<HTMLDialogElement>(null)
  const fileRef = useRef<HTMLInputElement>(null)
  const [format, setFormat] = useState<ImportFormat>('json')
  const [raw, setRaw] = useState('')
  const [mode, setMode] = useState<'append' | 'replace'>('append')
  const [fileError, setFileError] = useState('')
  const [importing, setImporting] = useState(false)
  const [importProgress, setImportProgress] = useState<{ done: number; total: number } | null>(null)
  const [importError, setImportError] = useState('')

  useEffect(() => {
    const node = dialogRef.current
    node?.showModal()
    return () => node?.close()
  }, [])

  const parsed = useMemo(() => parseImportedCases(raw, format, space), [raw, format, space])
  const externalURLs = useMemo(() => collectExternalImageURLs(parsed.cases), [parsed.cases])
  const mergedCount = mode === 'append' ? existingCount + parsed.cases.length : parsed.cases.length
  const exceedsLimit = mergedCount > MAX_DATASET_CASES
  const canConfirm = parsed.cases.length > 0 && !parsed.error && !exceedsLimit && !importing

  const handleFile = async (file?: File) => {
    if (!file) return
    if (file.size > 2 * 1024 * 1024) {
      setFileError('文件大小超过 2 MB，请先拆分后再导入。')
      return
    }
    setFileError('')
    setImportError('')
    const text = await file.text()
    setRaw(text)
    if (file.name.endsWith('.txt')) setFormat('lines')
    else setFormat('json')
  }

  const handleConfirmImport = async () => {
    if (!canConfirm) return
    if (externalURLs.length === 0) {
      onImport(parsed.cases, mode, parsed.name)
      return
    }
    setImporting(true)
    setImportError('')
    setImportProgress({ done: 0, total: externalURLs.length })
    try {
      const { cases: transloaded } = await transloadDatasetImages(space, parsed.cases, {
        onProgress: (done, total) => setImportProgress({ done, total }),
      })
      onImport(transloaded, mode, parsed.name)
    } catch (err) {
      setImportError(err instanceof Error ? err.message : '外部图片转存 TOS 失败')
    } finally {
      setImporting(false)
      setImportProgress(null)
    }
  }

  return (
    <dialog
      ref={dialogRef}
      className="dataset-import-dialog"
      aria-labelledby="dataset-import-heading"
      onCancel={event => { event.preventDefault(); if (!importing) onClose() }}
      onClick={event => {
        if (importing) return
        if (event.target === event.currentTarget) {
          const rect = event.currentTarget.getBoundingClientRect()
          if (event.clientX < rect.left || event.clientX > rect.right || event.clientY < rect.top || event.clientY > rect.bottom) {
            onClose()
          }
        }
      }}
    >
      <header className="dataset-import-head">
        <h3 id="dataset-import-heading">批量导入用例</h3>
        <button type="button" className="ghost icon-only" aria-label="关闭导入弹窗" disabled={importing} onClick={onClose}>
          <Icon name="close" size={15} />
        </button>
      </header>

      <div className="dataset-import-body">
        <div className="dataset-import-toolbar">
          <div className="dataset-format-tabs" role="tablist" aria-label="导入格式">
            <button
              type="button"
              role="tab"
              aria-selected={format === 'json'}
              className={`dataset-format-tab${format === 'json' ? ' is-active' : ''}`}
              onClick={() => setFormat('json')}
            >
              JSONL / JSON
            </button>
            <button
              type="button"
              role="tab"
              aria-selected={format === 'lines'}
              className={`dataset-format-tab${format === 'lines' ? ' is-active' : ''}`}
              onClick={() => setFormat('lines')}
            >
              每行一条纯文本（单轮）
            </button>
          </div>
          <input
            ref={fileRef}
            type="file"
            hidden
            accept=".json,.jsonl,.txt,application/json,text/plain"
            onChange={event => {
              const file = event.currentTarget.files?.[0]
              event.currentTarget.value = ''
              void handleFile(file)
            }}
          />
          <button type="button" className="ghost sm" onClick={() => fileRef.current?.click()}>
            <Icon name="upload" size={13} />从本地文件选择…
          </button>
        </div>

        <textarea
          className="dataset-import-textarea"
          aria-label="批量导入内容"
          rows={8}
          disabled={importing}
          value={raw}
          placeholder={format === 'json'
            ? '{"turns": ["检查 config.yaml 是否存在明文密钥", "给出脱敏修改补丁"]}\n{"turns": [{"text": "识别图中的报错信息", "images": ["https://example.com/error.png"]}]}'
            : '每行输入一条单轮测试任务，空行会自动忽略…'}
          onChange={event => { setFileError(''); setImportError(''); setRaw(event.target.value) }}
        />

        {fileError && <p className="dataset-import-alert" role="alert"><Icon name="alert" size={14} />{fileError}</p>}
        {importError && <p className="dataset-import-alert" role="alert"><Icon name="alert" size={14} />{importError}</p>}
        {parsed.error && <p className="dataset-import-alert" role="alert"><Icon name="alert" size={14} />{parsed.error}</p>}
        {exceedsLimit && !parsed.error && (
          <p className="dataset-import-alert" role="alert">
            <Icon name="alert" size={14} />合并后共 {mergedCount} 条用例，超出 {MAX_DATASET_CASES} 条上限；请减少条数或选择「覆盖」。
          </p>
        )}
        {parsed.cases.length > 0 && !parsed.error && !exceedsLimit && (
          <div className="dataset-import-summary" role="status">
            <div className="dataset-import-summary-main">
              <Icon name="check" size={14} />
              <span>
                实时校验通过：已识别 <strong>{parsed.cases.length} 条用例</strong>（共 <strong>{parsed.turnCount} 轮</strong>输入，约 {formatBytes(parsed.bytes)}）
              </span>
            </div>
            <div className="dataset-import-summary-sub">
              {externalURLs.length > 0
                ? `检测到 ${externalURLs.length} 张外部图片链接，确认导入时将自动转存到当前空间 TOS（仅支持可公开访问的图片链接；内网或私有图片请下载后本地上传）。`
                : `支持本系统导出的完整 JSON（含 image_url）、简写多轮 JSONL：{"turns": ["第1轮", "第2轮"]} 及图片简写：{"text": "...", "images": ["https://..."]}（外部公网图片将自动转存到 TOS）`}
            </div>
          </div>
        )}

        <div className="dataset-import-mode" role="radiogroup" aria-label="导入方式">
          <span className="dataset-import-mode-label">导入方式：</span>
          <label className="dataset-radio-option">
            <input type="radio" name="import-mode" disabled={importing} checked={mode === 'append'} onChange={() => setMode('append')} />
            <span>追加到当前列表末尾（合并后 {existingCount + parsed.cases.length} / {MAX_DATASET_CASES} 条）</span>
          </label>
          <label className="dataset-radio-option">
            <input type="radio" name="import-mode" disabled={importing} checked={mode === 'replace'} onChange={() => setMode('replace')} />
            <span>覆盖当前全部用例</span>
          </label>
        </div>
      </div>

      <footer className="dataset-import-foot">
        <button type="button" className="ghost" disabled={importing} onClick={onClose}>取消</button>
        <button type="button" disabled={!canConfirm} onClick={() => void handleConfirmImport()}>
          <Icon name={importing ? 'loader' : 'plus'} size={14} className={importing ? 'icon-spin' : undefined} />
          {importing && importProgress
            ? `正在转存图片 (${importProgress.done}/${importProgress.total})…`
            : parsed.cases.length > 0
              ? (externalURLs.length > 0 ? `转存图片并导入 ${parsed.cases.length} 条用例` : `确认导入 ${parsed.cases.length} 条用例`)
              : '确认导入'}
        </button>
      </footer>
    </dialog>
  )
}
