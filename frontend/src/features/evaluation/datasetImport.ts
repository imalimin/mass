import type { Schema } from '../../lib/api'

export type DatasetCase = Schema['EvaluationCase']
export type DatasetInput = Schema['EvaluationDatasetInput']
export type ImportFormat = 'json' | 'lines'

export const MAX_DATASET_CASES = 100
export const MAX_CASE_TURNS = 10
export const MAX_TURN_BYTES = 256 * 1024
export const MAX_DATASET_BYTES = 1024 * 1024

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

export function turnText(c: DatasetCase, turnIndex: number): string {
  const turn = c.turns[turnIndex]
  if (!turn) return ''
  return turn.content.map(part => (part.type === 'text' ? part.text ?? '' : '')).join('')
}

export function makeTurn(text = '') {
  return { content: [{ type: 'text' as const, text }] }
}

export function makeCase(turns: string[] = ['']): DatasetCase {
  return { turns: turns.map(text => makeTurn(text)) }
}

export type DatasetIssue = {
  caseIndex: number
  turnIndex: number
  kind: 'empty' | 'oversized'
}

export type DatasetValidation = {
  nameError: string
  caseCountError: string
  sizeError: string
  issues: DatasetIssue[]
  bytes: number
  valid: boolean
}

export function validateDatasetDraft(draft: DatasetInput): DatasetValidation {
  const bytes = estimateDatasetBytes(draft)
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
    c.turns.forEach((_, turnIndex) => {
      const text = turnText(c, turnIndex)
      if (!text.trim()) {
        issues.push({ caseIndex, turnIndex, kind: 'empty' })
      } else if (utf8Bytes(text) > MAX_TURN_BYTES) {
        issues.push({ caseIndex, turnIndex, kind: 'oversized' })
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

function normalizeTurn(raw: unknown, caseNum: number, turnNum: number): { text?: string; error?: string } {
  if (typeof raw === 'string') {
    if (!raw.trim()) return { error: `第 ${caseNum} 条用例第 ${turnNum} 轮为空` }
    if (utf8Bytes(raw) > MAX_TURN_BYTES) return { error: `第 ${caseNum} 条用例第 ${turnNum} 轮超过 256 KB` }
    return { text: raw }
  }
  if (raw && typeof raw === 'object' && !Array.isArray(raw)) {
    const obj = raw as Record<string, unknown>
    if (Array.isArray(obj.content)) {
      if (obj.content.length !== 1) {
        return { error: `第 ${caseNum} 条用例第 ${turnNum} 轮 content 必须包含且仅包含 1 个文本段` }
      }
      const part = obj.content[0] as Record<string, unknown> | undefined
      if (!part || part.type !== 'text' || typeof part.text !== 'string') {
        return { error: `第 ${caseNum} 条用例第 ${turnNum} 轮仅支持 type: "text"` }
      }
      if (!part.text.trim()) return { error: `第 ${caseNum} 条用例第 ${turnNum} 轮文本为空` }
      if (utf8Bytes(part.text) > MAX_TURN_BYTES) return { error: `第 ${caseNum} 条用例第 ${turnNum} 轮超过 256 KB` }
      return { text: part.text }
    }
    if (typeof obj.text === 'string') {
      if (!obj.text.trim()) return { error: `第 ${caseNum} 条用例第 ${turnNum} 轮文本为空` }
      if (utf8Bytes(obj.text) > MAX_TURN_BYTES) return { error: `第 ${caseNum} 条用例第 ${turnNum} 轮超过 256 KB` }
      return { text: obj.text }
    }
  }
  return { error: `第 ${caseNum} 条用例第 ${turnNum} 轮格式无法识别` }
}

function normalizeCase(raw: unknown, caseNum: number): { item?: DatasetCase; error?: string } {
  if (typeof raw === 'string') {
    const t = normalizeTurn(raw, caseNum, 1)
    if (t.error) return { error: t.error }
    return { item: makeCase([t.text!]) }
  }
  if (!raw || typeof raw !== 'object' || Array.isArray(raw)) {
    return { error: `第 ${caseNum} 条用例必须是 JSON 对象或字符串` }
  }
  const obj = raw as Record<string, unknown>
  if (Array.isArray(obj.turns)) {
    if (obj.turns.length < 1 || obj.turns.length > MAX_CASE_TURNS) {
      return { error: `第 ${caseNum} 条用例轮次必须在 1–${MAX_CASE_TURNS} 之间` }
    }
    const texts: string[] = []
    for (let i = 0; i < obj.turns.length; i++) {
      const t = normalizeTurn(obj.turns[i], caseNum, i + 1)
      if (t.error) return { error: t.error }
      texts.push(t.text!)
    }
    return { item: makeCase(texts) }
  }
  const singleText = typeof obj.prompt === 'string'
    ? obj.prompt
    : typeof obj.text === 'string'
      ? obj.text
      : typeof obj.input === 'string'
        ? obj.input
        : undefined
  if (singleText !== undefined) {
    const t = normalizeTurn(singleText, caseNum, 1)
    if (t.error) return { error: t.error }
    return { item: makeCase([t.text!]) }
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

export function parseImportedCases(raw: string, format: ImportFormat): ParsedImport {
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
    const normalized = normalizeCase(rawItems[i], i + 1)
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

export function parseImportedDatasetFile(fileName: string, raw: string): { input?: DatasetInput; turnCount: number; error: string } {
  const parsed = parseImportedCases(raw, 'json')
  if (parsed.error) return { turnCount: 0, error: parsed.error }
  if (parsed.cases.length === 0) return { turnCount: 0, error: '文件内容为空，未找到任何用例' }
  const input: DatasetInput = {
    name: parsed.name || deriveDatasetNameFromFile(fileName),
    cases: parsed.cases,
  }
  const check = validateDatasetDraft(input)
  if (!check.valid) {
    return {
      turnCount: 0,
      error: check.sizeError || check.caseCountError || check.nameError || '评测集内容校验未通过',
    }
  }
  return { input, turnCount: parsed.turnCount, error: '' }
}

export function buildExportJSON(name: string, cases: DatasetCase[]): string {
  return JSON.stringify({ name, cases }, null, 2)
}
