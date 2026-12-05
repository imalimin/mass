import { describe, expect, it } from 'vitest'
import {
  addTurnImages,
  buildExportJSON,
  makeCase,
  makeTurn,
  normalizeDraftForSave,
  parseImportedCases,
  parseImportedDatasetFile,
  removeTurnImage,
  setTurnText,
  turnImages,
  turnText,
  validateDatasetDraft,
} from './datasetImport'

describe('datasetImport', () => {
  it('parses full exported JSON dataset cleanly', () => {
    const json = buildExportJSON('回归集', [
      makeCase(['第一轮任务', '第二轮追问']),
      makeCase(['单轮任务']),
    ])
    const result = parseImportedCases(json, 'json')
    expect(result.error).toBe('')
    expect(result.cases).toHaveLength(2)
    expect(result.turnCount).toBe(3)
    expect(turnText(result.cases[0], 1)).toBe('第二轮追问')
  })

  it('parses shorthand JSONL with turns string arrays and prompt objects', () => {
    const jsonl = [
      '{"turns": ["检查 config.yaml", "给出修复建议"]}',
      '{"prompt": "统计日志错误"}',
    ].join('\n')
    const result = parseImportedCases(jsonl, 'json')
    expect(result.error).toBe('')
    expect(result.cases).toHaveLength(2)
    expect(result.turnCount).toBe(3)
    expect(turnText(result.cases[1], 0)).toBe('统计日志错误')
  })

  it('parses plain text lines as single-turn cases and ignores empty lines', () => {
    const result = parseImportedCases('  第一条任务 \n\n 第二条任务\n', 'lines')
    expect(result.error).toBe('')
    expect(result.cases).toHaveLength(2)
    expect(turnText(result.cases[0], 0)).toBe('第一条任务')
    expect(turnText(result.cases[1], 0)).toBe('第二条任务')
  })

  it('rejects malformed JSONL and empty turns with clear errors', () => {
    expect(parseImportedCases('{"turns": []}', 'json').error).toContain('轮次')
    expect(parseImportedCases('{"turns": ["ok"]}\nnot-json', 'json').error).toContain('第 2 行')
  })

  it('validates dataset draft name, empty turns, and case count', () => {
    const invalid = validateDatasetDraft({
      name: '  有空格 ',
      cases: [makeCase(['正常', '   '])],
    })
    expect(invalid.valid).toBe(false)
    expect(invalid.nameError).toContain('首尾')
    expect(invalid.issues).toEqual([{ caseIndex: 0, turnIndex: 1, kind: 'empty' }])

    const valid = validateDatasetDraft({
      name: '代码助手回归集',
      cases: [makeCase(['检查安全漏洞', '输出修复方案'])],
    })
    expect(valid.valid).toBe(true)
    expect(valid.issues).toHaveLength(0)
  })

  it('imports a full dataset from a JSON file using embedded name or filename fallback', () => {
    const exported = buildExportJSON('核心回归集', [makeCase(['首轮', '追问'])])
    const fromExport = parseImportedDatasetFile('ignored.json', exported)
    expect(fromExport.error).toBe('')
    expect(fromExport.input?.name).toBe('核心回归集')
    expect(fromExport.input?.cases).toHaveLength(1)
    expect(fromExport.turnCount).toBe(2)

    const fromArray = parseImportedDatasetFile('sql-benchmark-v3.json', JSON.stringify([
      { turns: ['分析慢查询', '给出索引建议'] },
      { prompt: '检查锁冲突' },
    ]))
    expect(fromArray.error).toBe('')
    expect(fromArray.input?.name).toBe('sql-benchmark')
    expect(fromArray.input?.cases).toHaveLength(2)
    expect(fromArray.turnCount).toBe(3)

    expect(parseImportedDatasetFile('empty.json', '   ').error).toContain('为空')
  })

  it('supports multimodal image_url turns on import, export, edit, and validation', () => {
    const space = 'aaaaaaaaaaaaaaaa'
    const otherSpace = 'bbbbbbbbbbbbbbbb'
    const uploadedUrl = `/api/v1/spaces/${space}/evaluation/images/11111111-2222-3333-4444-555555555555.png`
    const otherSpaceUrl = `/api/v1/spaces/${otherSpace}/evaluation/images/11111111-2222-3333-4444-555555555555.png`

    const multimodalCase = makeCase([
      makeTurn('分析这张架构图', [uploadedUrl]),
      makeTurn('', ['https://example.com/diagram.webp']),
    ])
    const exported = buildExportJSON('视觉评测集', [multimodalCase])
    const imported = parseImportedCases(exported, 'json', space)
    expect(imported.error).toBe('')
    expect(imported.cases).toHaveLength(1)
    expect(turnText(imported.cases[0], 0)).toBe('分析这张架构图')
    expect(turnImages(imported.cases[0], 0)).toEqual([uploadedUrl])
    expect(turnText(imported.cases[0], 1)).toBe('')
    expect(turnImages(imported.cases[0], 1)).toEqual(['https://example.com/diagram.webp'])

    const shorthand = parseImportedCases(
      '{"turns": [{"text": "找异常", "images": ["https://example.com/err.png"]}, {"images": ["https://example.com/log.jpg"]}]}\n{"prompt": "单图", "images": ["https://example.com/a.png"]}',
      'json',
      space,
    )
    expect(shorthand.error).toBe('')
    expect(shorthand.cases).toHaveLength(2)
    expect(turnImages(shorthand.cases[0], 1)).toEqual(['https://example.com/log.jpg'])
    expect(turnImages(shorthand.cases[1], 0)).toEqual(['https://example.com/a.png'])

    // Editing text must preserve attached images; removing/adding works cleanly.
    const edited = setTurnText(addTurnImages(makeTurn('初始', [uploadedUrl]), ['https://example.com/2.png']), '更新文案')
    expect(edited.content).toEqual([
      { type: 'text', text: '更新文案' },
      { type: 'image_url', image_url: { url: uploadedUrl } },
      { type: 'image_url', image_url: { url: 'https://example.com/2.png' } },
    ])
    const removed = removeTurnImage(edited, 0)
    expect(removed.content).toEqual([
      { type: 'text', text: '更新文案' },
      { type: 'image_url', image_url: { url: 'https://example.com/2.png' } },
    ])
    const normalized = normalizeDraftForSave({
      name: '  视觉集 ',
      cases: [{ turns: [setTurnText(makeTurn('x', [uploadedUrl]), '   ')] }],
    })
    expect(normalized.name).toBe('视觉集')
    expect(normalized.cases[0].turns[0].content).toEqual([{ type: 'image_url', image_url: { url: uploadedUrl } }])

    expect(validateDatasetDraft({ name: 'ok', cases: [multimodalCase] }, space).valid).toBe(true)
    const crossSpace = validateDatasetDraft({
      name: 'bad',
      cases: [makeCase([makeTurn('跨空间', [otherSpaceUrl])])],
    }, space)
    expect(crossSpace.valid).toBe(false)
    expect(crossSpace.issues).toEqual([{ caseIndex: 0, turnIndex: 0, kind: 'invalid_image' }])

    expect(parseImportedCases(JSON.stringify([{ turns: [{ content: [{ type: 'video_url', video_url: { url: 'https://example.com/a.mp4' } }] }] }]), 'json', space).error).toContain('video_url')
  })
})
