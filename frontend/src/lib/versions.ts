type VersionLike = {
  id: string
  created_at?: string
  debug?: boolean
  archived?: boolean
}

// Compare UTC RFC3339 timestamps descending without trailing "Z" so whole
// seconds sort before fractional seconds (e.g. "...00Z" < "...00.123456Z").
export function compareVersionsDesc(a: VersionLike, b: VersionLike): number {
  const ta = (a.created_at ?? '').replace(/Z$/, '')
  const tb = (b.created_at ?? '').replace(/Z$/, '')
  if (tb !== ta) return tb > ta ? 1 : -1
  return b.id === a.id ? 0 : (b.id > a.id ? 1 : -1)
}

export function sortVersionsDesc<T extends VersionLike>(items: readonly T[]): T[] {
  return [...items].sort(compareVersionsDesc)
}

export function latestActiveFormalVersion<T extends VersionLike>(items: readonly T[]): T | undefined {
  return sortVersionsDesc(items).find(v => !v.debug && !v.archived)
}
