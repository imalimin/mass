import { describe, expect, it } from 'vitest'
import { latestActiveFormalVersion, sortVersionsDesc } from './versions'

describe('versions sorting', () => {
  it('orders whole-second and fractional-second RFC3339 timestamps descending', () => {
    const sorted = sortVersionsDesc([
      { id: 'a-old', created_at: '2026-12-04T10:00:00Z' },
      { id: '0-newer', created_at: '2026-12-04T10:00:00.123456Z' },
      { id: 'z-oldest', created_at: '2026-12-03T23:59:59.999999Z' },
    ])
    expect(sorted.map(v => v.id)).toEqual(['0-newer', 'a-old', 'z-oldest'])
  })

  it('picks latest non-archived formal version and falls back when latest is archived', () => {
    const versions = [
      { id: '0000-v1', label: 'v1', created_at: '2026-12-01T00:00:00Z', debug: false, archived: false },
      { id: 'ffff-v2', label: 'v2', created_at: '2026-12-02T00:00:00Z', debug: false, archived: false },
      { id: '1111-v3', label: 'v3', created_at: '2026-12-03T00:00:00Z', debug: false, archived: true },
      { id: '9999-dbg', label: '', created_at: '2026-12-04T00:00:00Z', debug: true, archived: false },
    ]
    expect(latestActiveFormalVersion(versions)?.id).toBe('ffff-v2')
  })
})
