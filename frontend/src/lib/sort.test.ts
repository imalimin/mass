import { describe, expect, it } from 'vitest'
import type { Schema } from './api'
import { sortByTimestampDesc } from './sort'

const makeDefinition = (
  kind: 'agent' | 'skill',
  overrides: Partial<Schema['Definition']> & Pick<Schema['Definition'], 'id' | 'name'>,
): Schema['Definition'] => ({
  kind,
  archived: false,
  ...overrides,
})

const makeDataset = (
  overrides: Partial<Schema['EvaluationDataset']> & Pick<Schema['EvaluationDataset'], 'id' | 'name' | 'saved_at'>,
): Schema['EvaluationDataset'] => ({
  space_id: 'space1',
  version: 1,
  case_count: 1,
  ...overrides,
})

describe('sortByTimestampDesc', () => {
  it('sorts skills and agents by updated_at descending with microsecond precision', () => {
    const oldest = makeDefinition('agent', { id: '1', name: 'zeta', updated_at: '2026-12-10T08:00:00Z' })
    const middle = makeDefinition('agent', { id: '2', name: 'alpha', updated_at: '2026-12-11T08:00:00.100001Z' })
    const newest = makeDefinition('agent', { id: '3', name: 'beta', updated_at: '2026-12-11T08:00:00.100002Z' })
    expect(sortByTimestampDesc([oldest, middle, newest], item => item.updated_at).map(item => item.id)).toEqual(['3', '2', '1'])
  })

  it('sorts evaluation datasets by saved_at descending', () => {
    const oldest = makeDataset({ id: 'd1', name: 'a', saved_at: '2026-12-09T12:00:00Z' })
    const newest = makeDataset({ id: 'd2', name: 'z', saved_at: '2026-12-11T12:00:00.500000Z' })
    const middle = makeDataset({ id: 'd3', name: 'm', saved_at: '2026-12-11T12:00:00.100000Z' })
    expect(sortByTimestampDesc([oldest, newest, middle], item => item.saved_at).map(item => item.id)).toEqual(['d2', 'd3', 'd1'])
  })

  it('places items without timestamps after timestamped ones and breaks ties by name then id', () => {
    const dated = makeDefinition('skill', { id: 'a', name: 'z-skill', updated_at: '2026-12-11T08:00:00Z' })
    const undatedB = makeDefinition('skill', { id: 'b', name: 'b-skill' })
    const undatedA = makeDefinition('skill', { id: 'c', name: 'a-skill' })
    expect(sortByTimestampDesc([undatedB, undatedA, dated], item => item.updated_at).map(item => item.id)).toEqual(['a', 'c', 'b'])
  })

  it('does not mutate the input array', () => {
    const input = [
      makeDefinition('skill', { id: '1', name: 'old', updated_at: '2026-12-01T00:00:00Z' }),
      makeDefinition('skill', { id: '2', name: 'new', updated_at: '2026-12-02T00:00:00Z' }),
    ]
    const sorted = sortByTimestampDesc(input, item => item.updated_at)
    expect(sorted.map(item => item.id)).toEqual(['2', '1'])
    expect(input.map(item => item.id)).toEqual(['1', '2'])
  })
})
