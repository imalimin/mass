import { describe, expect, it } from 'vitest'
import { buildExportJSON, makeCase, parseImportedCases, parseImportedDatasetFile, turnText, validateDatasetDraft } from './datasetImport'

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
})
