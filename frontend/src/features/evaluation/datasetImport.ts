import type { Schema } from '../../lib/api'

export type DatasetPart = Schema['EvaluationPart']
export type DatasetTurn = Schema['EvaluationTurn']
export type DatasetCase = Schema['EvaluationCase']
export type DatasetInput = Schema['EvaluationDatasetInput']
export type ImportFormat = 'json' | 'lines'

export const MAX_DATASET_CASES = 100
export const MAX_CASE_TURNS = 10
export const MAX_TURN_BYTES = 256 * 1024
export const MAX_DATASET_BYTES = 1024 * 1024
export const MAX_IMAGES_PER_TURN = 8
export const MAX_PARTS_PER_TURN = 16
export const MAX_IMAGE_UPLOAD_BYTES = 20 * 1024 * 1024
export const MAX_IMAGE_URL_LENGTH = 4096

const SPACE_IMAGE_PATH_RE = /^\/api\/v1\/spaces\/([a-z2-7]{16})\/evaluation\/images\/([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}\.(?:jpg|png|webp|gif))$/

const encoder = new TextEncoder()

export function utf8Bytes(value: string): number {
  return encoder.encode(value).length
}

export function estimateDatasetBytes(input: DatasetInput): number {
  return utf8Bytes(JSON.stringify(input))
}

export function formatBytes(bytes: number): string {
  if (bytes < 1024) return `${bytes} B`
  if (bytes < 1024 * 1024) return `${(bytes / 1024).toFixed(1)} KB`
  return `${(bytes / (1024 * 1024)).toFixed(2)} MB`
}

export function isValidEvaluationImageURL(rawURL: string, space?: string): boolean {
  if (!rawURL || rawURL.length > MAX_IMAGE_URL_LENGTH) return false
  for (let i = 0; i < rawURL.length; i++) {
    const code = rawURL.charCodeAt(i)
    if (code <= 0x20 || code === 0x7f) return false
  }
  const spaceMatch = SPACE_IMAGE_PATH_RE.exec(rawURL)
  if (!spaceMatch) return false
  return !space || spaceMatch[1] === space
}

export function isExternalHttpImageURL(rawURL: string): boolean {
  if (!rawURL || rawURL.length > MAX_IMAGE_URL_LENGTH) return false
  for (let i = 0; i < rawURL.length; i++) {
    const code = rawURL.charCodeAt(i)
    if (code <= 0x20 || code === 0x7f) return false
  }
  try {
    const parsed = new URL(rawURL)
    if (parsed.protocol !== 'http:' && parsed.protocol !== 'https:') return false
    if (!parsed.hostname || parsed.username || parsed.password) return false
    return true
  } catch {
    return false
  }
}

export function isImportableEvaluationImageURL(rawURL: string, space?: string): boolean {
  return isValidEvaluationImageURL(rawURL, space) || isExternalHttpImageURL(rawURL)
}

export function collectExternalImageURLs(cases: DatasetCase[]): string[] {
  const seen = new Set<string>()
  const urls: string[] = []
  for (const c of cases) {
    for (const turn of c.turns) {
      for (const part of turn.content) {
        if (part.type === 'image_url' && part.image_url?.url) {
          const url = part.image_url.url
          if (isExternalHttpImageURL(url) && !seen.has(url)) {
            seen.add(url)
            urls.push(url)
          }
        }
      }
    }
  }
  return urls
}

export function replaceDatasetImageURLs(cases: DatasetCase[], replacements: ReadonlyMap<string, string>): DatasetCase[] {
  if (replacements.size === 0) return cases
  return cases.map(c => ({
    turns: c.turns.map(turn => ({
      content: turn.content.map(part => {
        if (part.type === 'image_url' && part.image_url?.url) {
          const next = replacements.get(part.image_url.url)
          if (next) return { type: 'image_url' as const, image_url: { url: next } }
        }
        return part
      }),
    })),
  }))
}

export function turnText(c: DatasetCase, turnIndex: number): string {
  const turn = c.turns[turnIndex]
  if (!turn) return ''
  const parts: string[] = []
  for (const part of turn.content) {
    if (part.type === 'text' && part.text) parts.push(part.text)
  }
  return parts.join('\n')
}

export function turnImages(c: DatasetCase, turnIndex: number): string[] {
  const turn = c.turns[turnIndex]
  if (!turn) return []
  const urls: string[] = []
  for (const part of turn.content) {
    if (part.type === 'image_url' && part.image_url?.url) {
      urls.push(part.image_url.url)
    }
  }
  return urls
}

export function turnImageUrls(turn: DatasetTurn): string[] {
  const urls: string[] = []
  for (const part of turn.content) {
    if (part.type === 'image_url' && part.image_url?.url) {
      urls.push(part.image_url.url)
    }
  }
  return urls
}

export function makeTurn(text = '', imageUrls: string[] = []): DatasetTurn {
  const content: DatasetPart[] = []
  if (text.length > 0 || imageUrls.length === 0) {
    content.push({ type: 'text', text })
  }
  for (const url of imageUrls) {
    content.push({ type: 'image_url', image_url: { url } })
  }
  return { content }
}

export function setTurnText(turn: DatasetTurn, text: string): DatasetTurn {
  const images = turnImageUrls(turn)
  return makeTurn(text, images)
}

export function addTurnImages(turn: DatasetTurn, urls: string[]): DatasetTurn {
  const text = turn.content
    .filter((part): part is Extract<DatasetPart, { type: 'text' }> => part.type === 'text')
    .map(part => part.text)
    .join('\n')
  const images = [...turnImageUrls(turn), ...urls].slice(0, MAX_IMAGES_PER_TURN)
  return makeTurn(text, images)
}

export function removeTurnImage(turn: DatasetTurn, imageIndex: number): DatasetTurn {
  const text = turn.content
    .filter((part): part is Extract<DatasetPart, { type: 'text' }> => part.type === 'text')
    .map(part => part.text)
    .join('\n')
  const images = turnImageUrls(turn).filter((_, idx) => idx !== imageIndex)
  return makeTurn(text, images)
}

export function normalizeDraftForSave(draft: DatasetInput): DatasetInput {
  return {
    name: draft.name.trim(),
    cases: draft.cases.map(c => ({
      turns: c.turns.map(turn => {
        const imageParts = turn.content.filter(part => part.type !== 'text')
        const nonEmptyTextParts = turn.content.filter(part => part.type === 'text' && part.text.trim() !== '')
        if (imageParts.length > 0) {
          return { content: [...nonEmptyTextParts, ...imageParts] }
        }
        return { content: turn.content }
      }),
    })),
  }
}

export function makeCase(turns: (string | DatasetTurn)[] = ['']): DatasetCase {
  return {
    turns: turns.map(item => (typeof item === 'string' ? makeTurn(item) : item)),
  }
}

export type DatasetIssue = {
  caseIndex: number
  turnIndex: number
  kind: 'empty' | 'oversized' | 'too_many_images' | 'invalid_image' | 'unsupported_media'
}

export type DatasetValidation = {
  nameError: string
  caseCountError: string
  sizeError: string
  issues: DatasetIssue[]
  bytes: number
  valid: boolean
}

export function validateDatasetDraft(
  draft: DatasetInput,
  space?: string,
  options?: { allowExternalImages?: boolean },
): DatasetValidation {
  const bytes = estimateDatasetBytes(normalizeDraftForSave(draft))
  const allowExternalImages = options?.allowExternalImages ?? false
  let nameError = ''
  const trimmedName = draft.name.trim()
  if (!trimmedName) {
    nameError = '请输入评测集名称'
  } else if (trimmedName !== draft.name) {
    nameError = '名称首尾不能包含空白字符'
  } else if (/[\r\n\0]/.test(draft.name)) {
    nameError = '名称不能包含换行符'
  } else if (Array.from(draft.name).length > 100) {
    nameError = '名称不能超过 100 个字符'
  }

  const caseCountError = draft.cases.length > MAX_DATASET_CASES
    ? `用例数量不能超过 ${MAX_DATASET_CASES} 条`
    : ''

  const sizeError = bytes > MAX_DATASET_BYTES
    ? `整份评测集已达 ${formatBytes(bytes)}，超过 1 MB 上限`
    : ''

  const issues: DatasetIssue[] = []
  draft.cases.forEach((c, caseIndex) => {
    c.turns.forEach((turn, turnIndex) => {
      if (turn.content.some(part => part.type === 'video_url')) {
        issues.push({ caseIndex, turnIndex, kind: 'unsupported_media' })
        return
      }
      const images = turnImages(c, turnIndex)
      if (images.length > MAX_IMAGES_PER_TURN) {
        issues.push({ caseIndex, turnIndex, kind: 'too_many_images' })
        return
      }
      const isAllowedImage = (url: string) => (
        allowExternalImages
          ? isImportableEvaluationImageURL(url, space)
          : isValidEvaluationImageURL(url, space)
      )
      if (images.some(url => !isAllowedImage(url))) {
        issues.push({ caseIndex, turnIndex, kind: 'invalid_image' })
        return
      }
      const text = turnText(c, turnIndex)
      if (utf8Bytes(text) > MAX_TURN_BYTES) {
        issues.push({ caseIndex, turnIndex, kind: 'oversized' })
        return
      }
      if (!text.trim() && images.length === 0) {
        issues.push({ caseIndex, turnIndex, kind: 'empty' })
      }
    })
  })

  return {
    nameError,
    caseCountError,
    sizeError,
    issues,
    bytes,
    valid: !nameError && !caseCountError && !sizeError && issues.length === 0,
  }
}

export type ParsedImport = {
  name?: string
  cases: DatasetCase[]
  turnCount: number
  bytes: number
  error: string
}

function normalizeTurn(raw: unknown, caseNum: number, turnNum: number, space?: string): { turn?: DatasetTurn; error?: string } {
  if (typeof raw === 'string') {
    if (!raw.trim()) return { error: `第 ${caseNum} 条用例第 ${turnNum} 轮为空` }
    if (utf8Bytes(raw) > MAX_TURN_BYTES) return { error: `第 ${caseNum} 条用例第 ${turnNum} 轮超过 256 KB` }
    return { turn: makeTurn(raw) }
  }
  if (raw && typeof raw === 'object' && !Array.isArray(raw)) {
    const obj = raw as Record<string, unknown>
    if (Array.isArray(obj.content)) {
      if (obj.content.length < 1 || obj.content.length > MAX_PARTS_PER_TURN) {
        return { error: `第 ${caseNum} 条用例第 ${turnNum} 轮 content 数量必须在 1–${MAX_PARTS_PER_TURN} 之间` }
      }
      const content: DatasetPart[] = []
      let textBytes = 0
      let hasText = false
      let imageCount = 0
      for (const rawPart of obj.content) {
        if (!rawPart || typeof rawPart !== 'object' || Array.isArray(rawPart)) {
          return { error: `第 ${caseNum} 条用例第 ${turnNum} 轮 content 项格式无效` }
        }
        const part = rawPart as Record<string, unknown>
        if (part.type === 'text') {
          if (typeof part.text !== 'string') {
            return { error: `第 ${caseNum} 条用例第 ${turnNum} 轮文本段缺少有效 text` }
          }
          textBytes += utf8Bytes(part.text)
          if (textBytes > MAX_TURN_BYTES) {
            return { error: `第 ${caseNum} 条用例第 ${turnNum} 轮文本超过 256 KB` }
          }
          if (part.text.trim()) {
            hasText = true
            content.push({ type: 'text', text: part.text })
          }
        } else if (part.type === 'image_url') {
          const img = part.image_url as Record<string, unknown> | undefined
          if (!img || typeof img !== 'object' || typeof img.url !== 'string' || !isImportableEvaluationImageURL(img.url, space)) {
            return { error: `第 ${caseNum} 条用例第 ${turnNum} 轮图片 URL 无效（需为当前空间已上传图片或可转存的公网 http/https 链接）` }
          }
          imageCount++
          if (imageCount > MAX_IMAGES_PER_TURN) {
            return { error: `第 ${caseNum} 条用例第 ${turnNum} 轮图片不能超过 ${MAX_IMAGES_PER_TURN} 张` }
          }
          content.push({ type: 'image_url', image_url: { url: img.url } })
        } else if (part.type === 'video_url') {
          return { error: `第 ${caseNum} 条用例第 ${turnNum} 轮暂不支持视频输入 (video_url)` }
        } else {
          return { error: `第 ${caseNum} 条用例第 ${turnNum} 轮仅支持 text 与 image_url 类型` }
        }
      }
      if (!hasText && imageCount === 0) {
        return { error: `第 ${caseNum} 条用例第 ${turnNum} 轮文本与图片不能同时为空` }
      }
      return { turn: { content } }
    }
    const text = typeof obj.text === 'string' ? obj.text : ''
    const rawImages = Array.isArray(obj.images) ? obj.images : undefined
    if (typeof obj.text === 'string' || rawImages !== undefined) {
      if (utf8Bytes(text) > MAX_TURN_BYTES) {
        return { error: `第 ${caseNum} 条用例第 ${turnNum} 轮超过 256 KB` }
      }
      const images: string[] = []
      if (rawImages) {
        if (rawImages.length > MAX_IMAGES_PER_TURN) {
          return { error: `第 ${caseNum} 条用例第 ${turnNum} 轮图片不能超过 ${MAX_IMAGES_PER_TURN} 张` }
        }
        for (const item of rawImages) {
          if (typeof item !== 'string' || !isImportableEvaluationImageURL(item, space)) {
            return { error: `第 ${caseNum} 条用例第 ${turnNum} 轮图片 URL 无效` }
          }
          images.push(item)
        }
      }
      if (!text.trim() && images.length === 0) {
        return { error: `第 ${caseNum} 条用例第 ${turnNum} 轮文本与图片不能同时为空` }
      }
      return { turn: makeTurn(text.trim() ? text : '', images) }
    }
  }
  return { error: `第 ${caseNum} 条用例第 ${turnNum} 轮格式无法识别` }
}

function normalizeCase(raw: unknown, caseNum: number, space?: string): { item?: DatasetCase; error?: string } {
  if (typeof raw === 'string') {
    const t = normalizeTurn(raw, caseNum, 1, space)
    if (t.error || !t.turn) return { error: t.error }
    return { item: makeCase([t.turn]) }
  }
  if (!raw || typeof raw !== 'object' || Array.isArray(raw)) {
    return { error: `第 ${caseNum} 条用例必须是 JSON 对象或字符串` }
  }
  const obj = raw as Record<string, unknown>
  if (Array.isArray(obj.turns)) {
    if (obj.turns.length < 1 || obj.turns.length > MAX_CASE_TURNS) {
      return { error: `第 ${caseNum} 条用例轮次必须在 1–${MAX_CASE_TURNS} 之间` }
    }
    const turns: DatasetTurn[] = []
    for (let i = 0; i < obj.turns.length; i++) {
      const t = normalizeTurn(obj.turns[i], caseNum, i + 1, space)
      if (t.error || !t.turn) return { error: t.error }
      turns.push(t.turn)
    }
    return { item: makeCase(turns) }
  }
  const singleText = typeof obj.prompt === 'string'
    ? obj.prompt
    : typeof obj.text === 'string'
      ? obj.text
      : typeof obj.input === 'string'
        ? obj.input
        : undefined
  const singleImages = Array.isArray(obj.images) ? obj.images : undefined
  if (singleText !== undefined || singleImages !== undefined) {
    const t = normalizeTurn({ text: singleText ?? '', images: singleImages }, caseNum, 1, space)
    if (t.error || !t.turn) return { error: t.error }
    return { item: makeCase([t.turn]) }
  }
  return { error: `第 ${caseNum} 条用例缺少 turns（或 prompt/text）字段` }
}

export function sanitizeDatasetName(raw: string): string {
  const cleaned = raw.replace(/[\r\n\0]+/g, ' ').trim()
  return Array.from(cleaned).slice(0, 100).join('').trim()
}

export function deriveDatasetNameFromFile(fileName: string): string {
  const withoutExt = fileName.replace(/\.(jsonl|json|txt)$/i, '')
  const withoutVersion = withoutExt.replace(/-v\d+$/i, '')
  return sanitizeDatasetName(withoutVersion) || '导入的评测集'
}

export function parseImportedCases(raw: string, format: ImportFormat, space?: string): ParsedImport {
  const trimmed = raw.trim()
  if (!trimmed) return { cases: [], turnCount: 0, bytes: 0, error: '' }

  const rawItems: unknown[] = []
  let detectedName: string | undefined
  if (format === 'lines') {
    const lines = raw.split(/\r?\n/).map(line => line.trim()).filter(Boolean)
    rawItems.push(...lines)
  } else {
    let parsedWhole: unknown
    let isWholeJSON = false
    try {
      parsedWhole = JSON.parse(trimmed)
      isWholeJSON = true
    } catch {
      // Fall back to line-delimited JSONL parsing below.
    }

    if (isWholeJSON) {
      if (Array.isArray(parsedWhole)) {
        rawItems.push(...parsedWhole)
      } else if (parsedWhole && typeof parsedWhole === 'object' && Array.isArray((parsedWhole as Record<string, unknown>).cases)) {
        const obj = parsedWhole as Record<string, unknown>
        if (typeof obj.name === 'string') {
          const clean = sanitizeDatasetName(obj.name)
          if (clean) detectedName = clean
        }
        rawItems.push(...(obj.cases as unknown[]))
      } else {
        rawItems.push(parsedWhole)
      }
    } else {
      const lines = raw.split(/\r?\n/).map(line => line.trim()).filter(Boolean)
      for (let i = 0; i < lines.length; i++) {
        try {
          rawItems.push(JSON.parse(lines[i]))
        } catch {
          return { cases: [], turnCount: 0, bytes: 0, error: `第 ${i + 1} 行不是有效的 JSON` }
        }
      }
    }
  }

  if (rawItems.length === 0) {
    return { cases: [], turnCount: 0, bytes: 0, error: '未解析到任何用例' }
  }
  if (rawItems.length > MAX_DATASET_CASES) {
    return { cases: [], turnCount: 0, bytes: 0, error: `单次最多导入 ${MAX_DATASET_CASES} 条用例（当前 ${rawItems.length} 条）` }
  }

  const cases: DatasetCase[] = []
  let turnCount = 0
  for (let i = 0; i < rawItems.length; i++) {
    const normalized = normalizeCase(rawItems[i], i + 1, space)
    if (normalized.error || !normalized.item) {
      return { cases: [], turnCount: 0, bytes: 0, error: normalized.error ?? '解析失败' }
    }
    cases.push(normalized.item)
    turnCount += normalized.item.turns.length
  }

  const bytes = utf8Bytes(JSON.stringify(cases))
  if (bytes > MAX_DATASET_BYTES) {
    return { cases: [], turnCount: 0, bytes, error: `导入内容约 ${formatBytes(bytes)}，超过 1 MB 上限` }
  }

  return { name: detectedName, cases, turnCount, bytes, error: '' }
}

export function parseImportedDatasetFile(fileName: string, raw: string, space?: string): { input?: DatasetInput; turnCount: number; error: string } {
  const parsed = parseImportedCases(raw, 'json', space)
  if (parsed.error) return { turnCount: 0, error: parsed.error }
  if (parsed.cases.length === 0) return { turnCount: 0, error: '文件内容为空，未找到任何用例' }
  const input: DatasetInput = {
    name: parsed.name || deriveDatasetNameFromFile(fileName),
    cases: parsed.cases,
  }
  const check = validateDatasetDraft(input, space, { allowExternalImages: true })
  if (!check.valid) {
    return {
      turnCount: 0,
      error: check.sizeError || check.caseCountError || check.nameError || '评测集内容校验未通过',
    }
  }
  return { input, turnCount: parsed.turnCount, error: '' }
}

export function buildExportJSON(name: string, cases: DatasetCase[]): string {
  const normalized = normalizeDraftForSave({ name, cases })
  return JSON.stringify({ name: normalized.name, cases: normalized.cases }, null, 2)
}
