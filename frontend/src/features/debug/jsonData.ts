export type ParsedJsonResult =
  | { isJson: true; value: Record<string, unknown> | unknown[]; rawText: string }
  | { isJson: false; value: unknown; rawText: string }

export function isPlainObject(value: unknown): value is Record<string, unknown> {
  return typeof value === 'object' && value !== null && !Array.isArray(value)
}

export function isJsonContainer(value: unknown): value is Record<string, unknown> | unknown[] {
  return typeof value === 'object' && value !== null
}

/**
 * If value is a JSON string representing an object or array, parse it so callers
 * can render it structurally while preserving the exact original string for Raw view.
 */
export function tryParseJsonContainer(value: unknown): Record<string, unknown> | unknown[] | null {
  if (isJsonContainer(value)) return value
  if (typeof value !== 'string') return null
  const trimmed = value.trim()
  if (trimmed.length < 2) return null
  const first = trimmed[0]
  const last = trimmed[trimmed.length - 1]
  if (!((first === '{' && last === '}') || (first === '[' && last === ']'))) return null
  try {
    const parsed: unknown = JSON.parse(trimmed)
    return isJsonContainer(parsed) ? parsed : null
  } catch {
    return null
  }
}

export function formatRawValue(value: unknown): string {
  if (typeof value === 'string') {
    const parsed = tryParseJsonContainer(value)
    if (parsed !== null) {
      try {
        return JSON.stringify(parsed, null, 2)
      } catch {
        return value
      }
    }
    return value
  }
  if (value === undefined) return 'undefined'
  try {
    return JSON.stringify(value, null, 2)
  } catch {
    return String(value)
  }
}

export function formatExactRaw(value: unknown): string {
  if (typeof value === 'string') return value
  if (value === undefined) return 'undefined'
  try {
    return JSON.stringify(value, null, 2)
  } catch {
    return String(value)
  }
}

export function resolveJsonData(value: unknown): ParsedJsonResult {
  if (isJsonContainer(value)) {
    return { isJson: true, value, rawText: formatExactRaw(value) }
  }
  const parsed = tryParseJsonContainer(value)
  if (parsed !== null) {
    return { isJson: true, value: parsed, rawText: typeof value === 'string' ? value : formatExactRaw(value) }
  }
  return { isJson: false, value, rawText: formatExactRaw(value) }
}
