import { describe, expect, it } from 'vitest'
import type { Schema } from '../../lib/api'
import { sortSkillsByUpdatedAt } from './skills'

const makeSkill = (overrides: Partial<Schema['Definition']> & Pick<Schema['Definition'], 'id' | 'name'>): Schema['Definition'] => ({
  kind: 'skill',
  archived: false,
  ...overrides,
})

describe('sortSkillsByUpdatedAt', () => {
  it('sorts skills by updated_at descending with microsecond precision', () => {
    const oldest = makeSkill({ id: '1', name: 'zeta', updated_at: '2026-12-10T08:00:00Z' })
    const middle = makeSkill({ id: '2', name: 'alpha', updated_at: '2026-12-11T08:00:00.100001Z' })
    const newest = makeSkill({ id: '3', name: 'beta', updated_at: '2026-12-11T08:00:00.100002Z' })
    expect(sortSkillsByUpdatedAt([oldest, middle, newest]).map(item => item.id)).toEqual(['3', '2', '1'])
  })

  it('places skills without updated_at after timestamped ones and breaks ties by name then id', () => {
    const dated = makeSkill({ id: 'a', name: 'z-skill', updated_at: '2026-12-11T08:00:00Z' })
    const undatedB = makeSkill({ id: 'b', name: 'b-skill' })
    const undatedA = makeSkill({ id: 'c', name: 'a-skill' })
    expect(sortSkillsByUpdatedAt([undatedB, undatedA, dated]).map(item => item.id)).toEqual(['a', 'c', 'b'])
  })

  it('does not mutate the input array', () => {
    const input = [
      makeSkill({ id: '1', name: 'old', updated_at: '2026-12-01T00:00:00Z' }),
      makeSkill({ id: '2', name: 'new', updated_at: '2026-12-02T00:00:00Z' }),
    ]
    const sorted = sortSkillsByUpdatedAt(input)
    expect(sorted.map(item => item.id)).toEqual(['2', '1'])
    expect(input.map(item => item.id)).toEqual(['1', '2'])
  })
})
