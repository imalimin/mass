import { readFileSync } from 'node:fs'
import { isAbsolute, resolve } from 'node:path'

function parseScalar(raw: string): string {
  const trimmed = raw.trim()
  if (!trimmed) return ''
  if (trimmed.startsWith('"')) {
    let out = ''
    for (let i = 1; i < trimmed.length; i++) {
      const ch = trimmed[i]
      if (ch === '\\' && i + 1 < trimmed.length) {
        out += trimmed[++i]
        continue
      }
      if (ch === '"') return out.trim()
      out += ch
    }
    return out.trim()
  }
  if (trimmed.startsWith("'")) {
    let out = ''
    for (let i = 1; i < trimmed.length; i++) {
      const ch = trimmed[i]
      if (ch === "'" && trimmed[i + 1] === "'") {
        out += "'"
        i++
        continue
      }
      if (ch === "'") return out.trim()
      out += ch
    }
    return out.trim()
  }
  const withoutComment = trimmed.replace(/\s+#.*$/, '').trim()
  if (withoutComment === 'null' || withoutComment === '~') return ''
  return withoutComment
}

function parseFlowMap(raw: string): string {
  const match = raw.match(/(?:^|[{,\s])icp_number\s*:\s*("(?:\\.|[^"\\])*"|'(?:''|[^'])*'|[^,}#]+)/)
  return match ? parseScalar(match[1]) : ''
}

export function parseICPNumberFromYAML(content: string): string {
  let inWeb = false
  let webChildIndent: number | null = null

  for (const line of content.split(/\r?\n/)) {
    if (/^\s*(#.*)?$/.test(line)) continue
    const indent = line.length - line.trimStart().length
    if (indent === 0) {
      const top = line.match(/^([A-Za-z0-9_-]+)\s*:(.*)$/)
      if (top && top[1] === 'web') {
        const rest = top[2].trim()
        if (rest.startsWith('{')) {
          const inline = parseFlowMap(rest)
          if (inline) return inline
          inWeb = false
        } else {
          inWeb = true
          webChildIndent = null
        }
      } else {
        inWeb = false
      }
      continue
    }

    if (!inWeb) continue
    if (webChildIndent === null) webChildIndent = indent
    if (indent !== webChildIndent) continue

    const field = line.trimStart().match(/^icp_number\s*:(.*)$/)
    if (field) return parseScalar(field[1])
  }

  return ''
}

export function resolveICPNumber(options?: { configPath?: string; repoRoot?: string }): string {
  const repoRoot = options?.repoRoot ?? resolve(import.meta.dirname, '../../..')
  const rawPath = (options?.configPath ?? process.env.MASS_CONFIG ?? 'mass.yaml').trim() || 'mass.yaml'
  const filePath = isAbsolute(rawPath) ? rawPath : resolve(repoRoot, rawPath)
  try {
    const content = readFileSync(filePath, 'utf8')
    return parseICPNumberFromYAML(content)
  } catch {
    return ''
  }
}
