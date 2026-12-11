import type { Schema } from '../../lib/api'

const timestampFraction = (time: string) => (time.match(/\.(\d+)/)?.[1] ?? '').padEnd(9, '0')

export function sortSkillsByUpdatedAt(skills: readonly Schema['Definition'][]): Schema['Definition'][] {
  return [...skills].sort((a, b) => {
    const ta = a.updated_at ? Date.parse(a.updated_at) : Number.NaN
    const tb = b.updated_at ? Date.parse(b.updated_at) : Number.NaN
    const validA = !Number.isNaN(ta)
    const validB = !Number.isNaN(tb)
    if (validA !== validB) return validB ? 1 : -1
    if (validA && validB) {
      if (tb !== ta) return tb - ta
      const frac = timestampFraction(b.updated_at!).localeCompare(timestampFraction(a.updated_at!))
      if (frac !== 0) return frac
    }
    return a.name.localeCompare(b.name) || a.id.localeCompare(b.id)
  })
}
