const timestampFraction = (time: string) => (time.match(/\.(\d+)/)?.[1] ?? '').padEnd(9, '0')

export function sortByTimestampDesc<T extends { id: string; name: string }>(
  items: readonly T[],
  getTime: (item: T) => string | undefined,
): T[] {
  return [...items].sort((a, b) => {
    const rawA = getTime(a)
    const rawB = getTime(b)
    const ta = rawA ? Date.parse(rawA) : Number.NaN
    const tb = rawB ? Date.parse(rawB) : Number.NaN
    const validA = !Number.isNaN(ta)
    const validB = !Number.isNaN(tb)
    if (validA !== validB) return validB ? 1 : -1
    if (validA && validB) {
      if (tb !== ta) return tb - ta
      const frac = timestampFraction(rawB!).localeCompare(timestampFraction(rawA!))
      if (frac !== 0) return frac
    }
    return a.name.localeCompare(b.name) || a.id.localeCompare(b.id)
  })
}
