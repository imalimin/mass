type HtmlNode = HtmlElement | HtmlText

interface HtmlElement {
  kind: 'element'
  tag: string
  attrs: Record<string, string>
  children: HtmlNode[]
}

interface HtmlText {
  kind: 'text'
  text: string
}

const VOID_TAGS = new Set([
  'area', 'base', 'br', 'col', 'embed', 'hr', 'img', 'input',
  'link', 'meta', 'param', 'source', 'track', 'wbr',
])

const SKIP_TAGS = new Set([
  'head', 'title', 'style', 'script', 'noscript', 'template', 'svg', 'button',
])

const SEMANTIC_TAGS = new Set([
  'h1', 'h2', 'h3', 'h4', 'h5', 'h6',
  'ul', 'ol', 'li',
  'blockquote', 'pre', 'code',
  'strong', 'b', 'em', 'i', 'del', 's', 'strike',
  'a', 'table', 'hr',
])

const BLOCK_TAGS = new Set([
  'address', 'article', 'aside', 'blockquote', 'dd', 'details', 'dialog', 'div',
  'dl', 'dt', 'fieldset', 'figcaption', 'figure', 'footer', 'form',
  'h1', 'h2', 'h3', 'h4', 'h5', 'h6', 'header', 'hr', 'li', 'main', 'nav',
  'ol', 'p', 'pre', 'section', 'table', 'tbody', 'td', 'tfoot', 'th', 'thead',
  'tr', 'ul',
])

const NAMED_ENTITIES: Record<string, string> = {
  amp: '&',
  lt: '<',
  gt: '>',
  quot: '"',
  apos: "'",
  nbsp: ' ',
  ensp: ' ',
  emsp: ' ',
  mdash: '—',
  ndash: '–',
  hellip: '…',
  copy: '©',
  middot: '·',
}

function decodeHtmlEntities(input: string): string {
  return input.replace(/&(#x[0-9a-fA-F]+|#\d+|[a-zA-Z]+);/g, (full, body: string) => {
    if (body.startsWith('#x') || body.startsWith('#X')) {
      const cp = Number.parseInt(body.slice(2), 16)
      return Number.isFinite(cp) && cp >= 0 && cp <= 0x10ffff ? String.fromCodePoint(cp) : full
    }
    if (body.startsWith('#')) {
      const cp = Number.parseInt(body.slice(1), 10)
      return Number.isFinite(cp) && cp >= 0 && cp <= 0x10ffff ? String.fromCodePoint(cp) : full
    }
    return NAMED_ENTITIES[body.toLowerCase()] ?? full
  })
}

function parseAttributes(raw: string): Record<string, string> {
  const attrs: Record<string, string> = {}
  const re = /([a-zA-Z_:][a-zA-Z0-9_.:-]*)(?:\s*=\s*(?:"([^"]*)"|'([^']*)'|([^\s"'=<>`]+)))?/g
  let match: RegExpExecArray | null
  while ((match = re.exec(raw)) !== null) {
    const name = match[1].toLowerCase()
    const val = match[2] ?? match[3] ?? match[4] ?? ''
    attrs[name] = decodeHtmlEntities(val)
  }
  return attrs
}

function parseHtmlFragment(html: string): HtmlElement {
  const root: HtmlElement = { kind: 'element', tag: '#root', attrs: {}, children: [] }
  const stack: HtmlElement[] = [root]
  const cleaned = html.replace(/<!--[\s\S]*?-->/g, '')
  const tokenRe = /<(\/?)([a-zA-Z][a-zA-Z0-9:-]*)((?:\s+[^<>]*?)?)\s*(\/?)>|([^<]+)/g

  let skipDepth = 0
  let skipTag = ''
  let match: RegExpExecArray | null

  while ((match = tokenRe.exec(cleaned)) !== null) {
    const [, closingSlash, rawTag, rawAttrs, selfClosing, rawText] = match
    if (rawText !== undefined) {
      if (skipDepth === 0) {
        stack[stack.length - 1].children.push({ kind: 'text', text: decodeHtmlEntities(rawText) })
      }
      continue
    }

    const tag = rawTag.toLowerCase()
    const isClosing = closingSlash === '/'
    const isSelfClosing = selfClosing === '/' || VOID_TAGS.has(tag)

    if (skipDepth > 0) {
      if (tag === skipTag) {
        if (isClosing) {
          skipDepth -= 1
          if (skipDepth === 0) skipTag = ''
        } else if (!isSelfClosing) {
          skipDepth += 1
        }
      }
      continue
    }

    if (!isClosing && SKIP_TAGS.has(tag)) {
      if (!isSelfClosing) {
        skipDepth = 1
        skipTag = tag
      }
      continue
    }

    if (isClosing) {
      for (let i = stack.length - 1; i >= 1; i -= 1) {
        if (stack[i].tag === tag) {
          stack.length = i
          break
        }
      }
      continue
    }

    // Implicitly close sibling tags for malformed HTML fragments.
    const topTag = stack[stack.length - 1].tag
    if (
      (tag === 'li' && topTag === 'li') ||
      (tag === 'p' && topTag === 'p') ||
      (tag === 'tr' && topTag === 'tr') ||
      ((tag === 'td' || tag === 'th') && (topTag === 'td' || topTag === 'th'))
    ) {
      stack.pop()
    }

    const el: HtmlElement = {
      kind: 'element',
      tag,
      attrs: rawAttrs ? parseAttributes(rawAttrs) : {},
      children: [],
    }
    stack[stack.length - 1].children.push(el)
    if (!isSelfClosing) {
      stack.push(el)
    }
  }

  return root
}

function getCssProperty(style: string | undefined, prop: string): string | null {
  if (!style) return null
  const re = new RegExp(`(?:^|;)\\s*${prop}\\s*:\\s*([^;]+)`, 'i')
  const m = re.exec(style)
  return m ? m[1].trim().toLowerCase() : null
}

function isNormalWeightB(el: HtmlElement): boolean {
  if (el.tag !== 'b') return false
  const weight = getCssProperty(el.attrs.style, 'font-weight')
  if (!weight) return false
  if (weight === 'normal' || weight === 'lighter') return true
  const num = Number.parseInt(weight, 10)
  return Number.isFinite(num) && num <= 400
}

function isCssBoldSpan(el: HtmlElement): boolean {
  if (el.tag !== 'span') return false
  const weight = getCssProperty(el.attrs.style, 'font-weight')
  if (!weight) return false
  if (weight === 'bold' || weight === 'bolder') return true
  const num = Number.parseInt(weight, 10)
  return Number.isFinite(num) && num >= 600
}

function isCssItalicSpan(el: HtmlElement): boolean {
  if (el.tag !== 'span') return false
  const style = getCssProperty(el.attrs.style, 'font-style')
  return style === 'italic' || style === 'oblique'
}

function isCssStrikeSpan(el: HtmlElement): boolean {
  if (el.tag !== 'span') return false
  const deco = getCssProperty(el.attrs.style, 'text-decoration') ?? getCssProperty(el.attrs.style, 'text-decoration-line')
  return deco !== null && deco.includes('line-through')
}

function findBodyOrRoot(root: HtmlElement): HtmlElement {
  const stack: HtmlElement[] = [root]
  while (stack.length > 0) {
    const cur = stack.pop()!
    if (cur.tag === 'body') return cur
    for (let i = cur.children.length - 1; i >= 0; i -= 1) {
      const child = cur.children[i]
      if (child.kind === 'element') stack.push(child)
    }
  }
  return root
}

function hasMeaningfulSemanticMarkdown(body: HtmlElement): boolean {
  // Check whether the HTML contains genuine Markdown semantics rather than plain text or a single bare code token.
  let semanticCount = 0
  let codeOnlyCount = 0
  let nonEmptyTextOutsideCode = 0

  const walk = (node: HtmlNode, insideCode: boolean): void => {
    if (node.kind === 'text') {
      if (!insideCode && node.text.trim().length > 0) nonEmptyTextOutsideCode += 1
      return
    }
    const { tag } = node
    if (tag === 'code') {
      codeOnlyCount += 1
      for (const child of node.children) walk(child, true)
      return
    }
    if (SEMANTIC_TAGS.has(tag)) {
      if (tag === 'b' && isNormalWeightB(node)) {
        // Google Docs wraps entire copied documents in <b style="font-weight:normal">.
      } else {
        semanticCount += 1
      }
    } else if (isCssBoldSpan(node) || isCssItalicSpan(node) || isCssStrikeSpan(node)) {
      semanticCount += 1
    }
    for (const child of node.children) walk(child, insideCode)
  }

  walk(body, false)

  if (semanticCount > 0) return true
  // Single bare <code>token</code> with no surrounding text (e.g., copying an ID) should stay plain text.
  if (codeOnlyCount > 0 && (codeOnlyCount > 1 || nonEmptyTextOutsideCode > 0)) return true
  return false
}

function extractRawText(node: HtmlNode): string {
  if (node.kind === 'text') return node.text
  if (node.tag === 'br') return '\n'
  return node.children.map(extractRawText).join('')
}

function detectCodeLanguage(el: HtmlElement): string {
  const candidates: string[] = []
  if (el.attrs.class) candidates.push(el.attrs.class)
  if (el.attrs['data-language']) return el.attrs['data-language'].trim()
  for (const child of el.children) {
    if (child.kind === 'element' && child.tag === 'code') {
      if (child.attrs.class) candidates.push(child.attrs.class)
      if (child.attrs['data-language']) return child.attrs['data-language'].trim()
    }
  }
  for (const cls of candidates) {
    const m = /(?:^|\s)(?:language|lang)-([a-zA-Z0-9_+#.-]+)/i.exec(cls)
    if (m) return m[1].toLowerCase()
  }
  return ''
}

function wrapInline(marker: string, content: string): string {
  if (!content.trim()) return content
  const leading = /^\s*/.exec(content)?.[0] ?? ''
  const trailing = /\s*$/.exec(content)?.[0] ?? ''
  const core = content.slice(leading.length, content.length - trailing.length)
  if (!core) return content
  return `${leading}${marker}${core}${marker}${trailing}`
}

function wrapInlineCode(raw: string): string {
  const collapsed = raw.replace(/\r?\n/g, ' ')
  if (!collapsed) return ''
  const runs = collapsed.match(/`+/g)
  const maxRun = runs ? Math.max(...runs.map(r => r.length)) : 0
  const fence = '`'.repeat(maxRun + 1)
  const needsPad = collapsed.startsWith('`') || collapsed.endsWith('`') || (collapsed.startsWith(' ') && collapsed.endsWith(' ') && collapsed.trim().length > 0)
  return needsPad ? `${fence} ${collapsed} ${fence}` : `${fence}${collapsed}${fence}`
}

function collapseInlineSpaces(text: string): string {
  return text.replace(/[\t\r\n ]+/g, ' ')
}

function hasBlockChild(el: HtmlElement): boolean {
  return el.children.some(c => c.kind === 'element' && BLOCK_TAGS.has(c.tag))
}

function renderInlineChildren(nodes: HtmlNode[]): string {
  let out = ''
  for (const node of nodes) {
    out += renderInline(node)
  }
  return out
}

function renderInline(node: HtmlNode): string {
  if (node.kind === 'text') {
    return collapseInlineSpaces(node.text)
  }
  const { tag, attrs, children } = node
  switch (tag) {
    case 'br':
      return '\n'
    case 'code':
      return wrapInlineCode(extractRawText(node))
    case 'strong':
      return wrapInline('**', renderInlineChildren(children))
    case 'b':
      return isNormalWeightB(node)
        ? renderInlineChildren(children)
        : wrapInline('**', renderInlineChildren(children))
    case 'em':
    case 'i':
      return wrapInline('*', renderInlineChildren(children))
    case 'del':
    case 's':
    case 'strike':
      return wrapInline('~~', renderInlineChildren(children))
    case 'a': {
      const label = renderInlineChildren(children).trim()
      const href = (attrs.href ?? '').trim()
      if (!href || href.toLowerCase().startsWith('javascript:')) return label
      if (!label || label === href) return href
      return `[${label}](${href})`
    }
    case 'img': {
      const src = (attrs.src ?? '').trim()
      const alt = (attrs.alt ?? '').trim()
      if (!src || src.startsWith('data:') || src.startsWith('blob:')) return alt
      return `![${alt}](${src})`
    }
    case 'input':
      return ''
    case 'span': {
      let inner = renderInlineChildren(children)
      if (isCssStrikeSpan(node)) inner = wrapInline('~~', inner)
      if (isCssItalicSpan(node)) inner = wrapInline('*', inner)
      if (isCssBoldSpan(node)) inner = wrapInline('**', inner)
      return inner
    }
    default:
      return renderInlineChildren(children)
  }
}

function normalizeInlineBlock(text: string): string {
  return text
    .split('\n')
    .map(line => line.replace(/[ ]+/g, ' ').trim())
    .join('\n')
    .trim()
}

function renderList(el: HtmlElement, depth: number): string {
  const ordered = el.tag === 'ol'
  const startRaw = ordered ? Number.parseInt(el.attrs.start ?? '1', 10) : 1
  let index = Number.isFinite(startRaw) ? startRaw : 1
  const lines: string[] = []

  for (const child of el.children) {
    if (child.kind !== 'element' || child.tag !== 'li') continue
    const marker = ordered ? `${index}. ` : '- '
    index += 1
    const indent = ' '.repeat(marker.length)
    const rendered = renderListItem(child, depth)
    if (!rendered) continue
    const itemLines = rendered.split('\n')
    lines.push(`${marker}${itemLines[0]}`)
    for (let i = 1; i < itemLines.length; i += 1) {
      lines.push(itemLines[i] ? `${indent}${itemLines[i]}` : '')
    }
  }

  return lines.join('\n')
}

function extractTaskPrefix(li: HtmlElement): string {
  for (const child of li.children) {
    if (child.kind === 'element') {
      if (child.tag === 'input' && (child.attrs.type ?? '').toLowerCase() === 'checkbox') {
        return 'checked' in child.attrs ? '[x] ' : '[ ] '
      }
      if (child.tag === 'p') {
        const nested = extractTaskPrefix(child)
        if (nested) return nested
      }
    }
  }
  return ''
}

function renderListItem(li: HtmlElement, depth: number): string {
  const taskPrefix = extractTaskPrefix(li)
  const blocks: string[] = []
  let inlineBuf: HtmlNode[] = []

  const flushInline = () => {
    if (inlineBuf.length === 0) return
    const text = normalizeInlineBlock(renderInlineChildren(inlineBuf))
    inlineBuf = []
    if (text) blocks.push(text)
  }

  for (const child of li.children) {
    if (child.kind === 'element' && BLOCK_TAGS.has(child.tag)) {
      flushInline()
      const block = renderBlock(child, depth + 1)
      if (block) blocks.push(block)
    } else {
      inlineBuf.push(child)
    }
  }
  flushInline()

  if (blocks.length === 0) return ''
  // Join nested list tightly after the item lead text, separate paragraphs cleanly.
  let result = `${taskPrefix}${blocks[0]}`
  for (let i = 1; i < blocks.length; i += 1) {
    const cur = blocks[i]
    const isSubList = /^(?:- |\d+\. )/.test(cur)
    result += (isSubList ? '\n' : '\n\n') + cur
  }
  return result
}

function renderTable(table: HtmlElement): string {
  const rows: { cells: string[]; isHeader: boolean }[] = []

  const collectRows = (el: HtmlElement, inThead: boolean): void => {
    for (const child of el.children) {
      if (child.kind !== 'element') continue
      if (child.tag === 'thead') {
        collectRows(child, true)
      } else if (child.tag === 'tbody' || child.tag === 'tfoot') {
        collectRows(child, false)
      } else if (child.tag === 'tr') {
        const cells: string[] = []
        let allTh = true
        for (const cell of child.children) {
          if (cell.kind !== 'element' || (cell.tag !== 'td' && cell.tag !== 'th')) continue
          if (cell.tag !== 'th') allTh = false
          const content = normalizeInlineBlock(renderInlineChildren(cell.children))
            .replace(/\n+/g, '<br>')
            .replace(/\|/g, '\\|')
          cells.push(content)
        }
        if (cells.length > 0) {
          rows.push({ cells, isHeader: inThead || allTh })
        }
      }
    }
  }

  collectRows(table, false)
  if (rows.length === 0) return ''

  const colCount = Math.max(...rows.map(r => r.cells.length))
  const padRow = (cells: string[]) => {
    const padded = [...cells]
    while (padded.length < colCount) padded.push('')
    return `| ${padded.join(' | ')} |`
  }

  const header = rows[0].cells
  const separator = Array.from({ length: colCount }, () => '---')
  const out = [padRow(header), `| ${separator.join(' | ')} |`]
  for (let i = 1; i < rows.length; i += 1) {
    out.push(padRow(rows[i].cells))
  }
  return out.join('\n')
}

function renderPre(pre: HtmlElement): string {
  const lang = detectCodeLanguage(pre)
  const raw = extractRawText(pre).replace(/\r\n/g, '\n').replace(/^\n+|\n+$/g, '')
  const ticks = raw.match(/`{3,}/g)
  const fenceLen = ticks ? Math.max(...ticks.map(t => t.length)) + 1 : 3
  const fence = '`'.repeat(fenceLen)
  return `${fence}${lang}\n${raw}\n${fence}`
}

function renderBlocks(nodes: HtmlNode[], depth: number): string {
  const blocks: string[] = []
  let inlineBuf: HtmlNode[] = []

  const flushInline = () => {
    if (inlineBuf.length === 0) return
    const text = normalizeInlineBlock(renderInlineChildren(inlineBuf))
    inlineBuf = []
    if (text) blocks.push(text)
  }

  for (const node of nodes) {
    if (node.kind === 'element' && BLOCK_TAGS.has(node.tag)) {
      flushInline()
      const block = renderBlock(node, depth)
      if (block) blocks.push(block)
    } else {
      inlineBuf.push(node)
    }
  }
  flushInline()
  return blocks.join('\n\n')
}

function renderBlock(el: HtmlElement, depth: number): string {
  const { tag, children } = el
  switch (tag) {
    case 'h1':
    case 'h2':
    case 'h3':
    case 'h4':
    case 'h5':
    case 'h6': {
      const level = Number.parseInt(tag.slice(1), 10)
      const content = normalizeInlineBlock(renderInlineChildren(children))
      return content ? `${'#'.repeat(level)} ${content}` : ''
    }
    case 'p':
      return normalizeInlineBlock(renderInlineChildren(children))
    case 'hr':
      return '---'
    case 'pre':
      return renderPre(el)
    case 'ul':
    case 'ol':
      return renderList(el, depth)
    case 'li':
      return renderListItem(el, depth)
    case 'blockquote': {
      const inner = renderBlocks(children, depth)
      if (!inner) return ''
      return inner
        .split('\n')
        .map(line => (line ? `> ${line}` : '>'))
        .join('\n')
    }
    case 'table':
      return renderTable(el)
    default:
      return hasBlockChild(el)
        ? renderBlocks(children, depth)
        : normalizeInlineBlock(renderInlineChildren(children))
  }
}

export function htmlToMarkdown(html: string): string {
  const root = parseHtmlFragment(html)
  const body = findBodyOrRoot(root)
  return renderBlocks(body.children, 0).replace(/\n{3,}/g, '\n\n').trim()
}

export function extractClipboardMarkdown(
  clipboardData: Pick<DataTransfer, 'getData' | 'types'> | null | undefined,
): string | null {
  if (!clipboardData) return null
  const types = Array.from(clipboardData.types ?? [])
  // Respect raw plain text when pasting from code editors such as VS Code / Monaco.
  if (types.some(t => t === 'vscode-editor-data' || t === 'application/x-vscode-editor')) {
    return null
  }
  const html = clipboardData.getData('text/html')
  if (!html || !html.trim()) return null

  const root = parseHtmlFragment(html)
  const body = findBodyOrRoot(root)
  if (!hasMeaningfulSemanticMarkdown(body)) return null

  const md = renderBlocks(body.children, 0).replace(/\n{3,}/g, '\n\n').trim()
  return md || null
}

export function insertTextareaText(
  target: HTMLTextAreaElement,
  inserted: string,
  currentValue: string,
  setValue: (next: string) => void,
  maxLength = 262144,
): void {
  const start = target.selectionStart ?? currentValue.length
  const end = target.selectionEnd ?? start
  const remaining = Math.max(0, maxLength - (currentValue.length - (end - start)))
  const clipped = inserted.slice(0, remaining)
  if (!clipped) return

  // Prefer native insertText so browser Undo (Cmd/Ctrl+Z) keeps working when supported.
  try {
    target.focus()
    target.setSelectionRange(start, end)
    const before = target.value
    if (typeof document !== 'undefined' && typeof document.execCommand === 'function' && document.execCommand('insertText', false, clipped)) {
      if (target.value !== before) {
        setValue(target.value)
        return
      }
    }
  } catch {
    // Fall back to controlled state update below.
  }

  const next = currentValue.slice(0, start) + clipped + currentValue.slice(end)
  const caret = start + clipped.length
  setValue(next)
  if (typeof requestAnimationFrame === 'function') {
    requestAnimationFrame(() => {
      target.setSelectionRange(caret, caret)
    })
  }
}
