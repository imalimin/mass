import { mkdtempSync, rmSync, writeFileSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { join } from 'node:path'
import { describe, expect, it } from 'vitest'
import { DEFAULT_ICP_PLACEHOLDER, getICPDisplay } from './icp'
import { parseICPNumberFromYAML, resolveICPNumber } from './icpConfig'

describe('parseICPNumberFromYAML', () => {
  it('reads unquoted, double-quoted, single-quoted, and commented values under web', () => {
    expect(parseICPNumberFromYAML('web:\n  icp_number: 京ICP备2026000001号-1\n')).toBe('京ICP备2026000001号-1')
    expect(parseICPNumberFromYAML('web:\n  icp_number: "京ICP备2026000001号-2" # filing\n')).toBe('京ICP备2026000001号-2')
    expect(parseICPNumberFromYAML("web:\n  icp_number: '京ICP备2026000001号-3'\n")).toBe('京ICP备2026000001号-3')
    expect(parseICPNumberFromYAML('web:\n  icp_number: 京ICP备2026000001号-4   # trailing comment\n')).toBe('京ICP备2026000001号-4')
    expect(parseICPNumberFromYAML('web: { icp_number: "京ICP备2026000001号-5" }\n')).toBe('京ICP备2026000001号-5')
  })

  it('ignores icp_number under unrelated sections and handles empty/null values', () => {
    expect(parseICPNumberFromYAML('tools:\n  web:\n    icp_number: wrong\n')).toBe('')
    expect(parseICPNumberFromYAML('http:\n  icp_number: wrong\nweb:\n  icp_number: ""\n')).toBe('')
    expect(parseICPNumberFromYAML('web:\n  icp_number: null\n')).toBe('')
    expect(parseICPNumberFromYAML('web:\n  icp_number: ~\n')).toBe('')
    expect(parseICPNumberFromYAML('http:\n  listen: 127.0.0.1:8080\n')).toBe('')
  })
})

describe('resolveICPNumber', () => {
  it('reads from an existing config file and returns empty string when missing', () => {
    const dir = mkdtempSync(join(tmpdir(), 'mass-icp-'))
    try {
      writeFileSync(join(dir, 'mass.yaml'), 'http:\n  listen: 127.0.0.1:8080\nweb:\n  icp_number: "沪ICP备2026123456号-1"\n', 'utf8')
      expect(resolveICPNumber({ configPath: 'mass.yaml', repoRoot: dir })).toBe('沪ICP备2026123456号-1')
      expect(resolveICPNumber({ configPath: 'missing.yaml', repoRoot: dir })).toBe('')
    } finally {
      rmSync(dir, { recursive: true, force: true })
    }
  })
})

describe('getICPDisplay', () => {
  it('returns configured filing number when present and placeholder when empty', () => {
    expect(getICPDisplay('京ICP备2026000001号-1')).toEqual({ text: '京ICP备2026000001号-1', configured: true })
    expect(getICPDisplay('   ')).toEqual({ text: DEFAULT_ICP_PLACEHOLDER, configured: false })
    expect(getICPDisplay('')).toEqual({ text: DEFAULT_ICP_PLACEHOLDER, configured: false })
  })
})
