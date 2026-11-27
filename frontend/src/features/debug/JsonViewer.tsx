import { useState } from 'react'
import { Icon } from '../../components/Icon'
import { formatExactRaw, isPlainObject, resolveJsonData, tryParseJsonContainer } from './jsonData'

export type DataViewMode = 'rendered' | 'raw'

const MAX_AUTO_EXPAND_DEPTH = 2
const MAX_INLINE_STRING = 480
const ARRAY_PAGE_SIZE = 50

export function StructuredDataView({
  value,
  title,
  mode,
  defaultMode = 'rendered',
  showToolbar = true,
  className,
}: {
  value: unknown
  title?: string
  mode?: DataViewMode
  defaultMode?: DataViewMode
  showToolbar?: boolean
  className?: string
}) {
  const [localMode, setLocalMode] = useState<DataViewMode>(defaultMode)
  const [copied, setCopied] = useState(false)
  const activeMode = mode ?? localMode
  const resolved = resolveJsonData(value)
  const rawString = formatExactRaw(value)

  const copyRaw = async () => {
    try {
      await navigator.clipboard.writeText(rawString)
      setCopied(true)
      window.setTimeout(() => setCopied(false), 1600)
    } catch {
      setCopied(false)
    }
  }

  return (
    <div className={className ? `data-view ${className}` : 'data-view'}>
      {showToolbar && (
        <div className="data-view-bar">
          {title ? <span className="data-view-title">{title}</span> : <span />}
          <div className="data-view-controls">
            {mode === undefined && (
              <div className="view-mode-toggle" role="group" aria-label={title ? `${title} 显示模式` : '数据显示模式'}>
                <button
                  type="button"
                  className={activeMode === 'rendered' ? 'is-active' : undefined}
                  aria-pressed={activeMode === 'rendered'}
                  onClick={() => setLocalMode('rendered')}
                >
                  渲染
                </button>
                <button
                  type="button"
                  className={activeMode === 'raw' ? 'is-active' : undefined}
                  aria-pressed={activeMode === 'raw'}
                  onClick={() => setLocalMode('raw')}
                >
                  Raw
                </button>
              </div>
            )}
            <button
              type="button"
              className="data-view-copy"
              title="复制 Raw 内容"
              aria-label={title ? `复制 ${title}` : '复制内容'}
              onClick={() => { void copyRaw() }}
            >
              <Icon name={copied ? 'check' : 'copy'} size={13} />
              <span>{copied ? '已复制' : '复制'}</span>
            </button>
          </div>
        </div>
      )}
      {activeMode === 'raw' ? (
        <pre className="data-view-raw">{rawString}</pre>
      ) : resolved.isJson ? (
        <div className="json-tree">
          <JsonValue value={resolved.value} depth={0} />
        </div>
      ) : (
        <PrimitiveTextBlock value={value} />
      )}
    </div>
  )
}

function PrimitiveTextBlock({ value }: { value: unknown }) {
  const [expanded, setExpanded] = useState(false)
  if (typeof value === 'string') {
    const long = value.length > 2000
    const shown = long && !expanded ? value.slice(0, 2000) + '…' : value
    return (
      <div className="data-view-text">
        <pre className="data-view-text-pre">{shown}</pre>
        {long && (
          <button type="button" className="json-more-btn" onClick={() => setExpanded(v => !v)}>
            {expanded ? '收起文本' : `展开全部 (${value.length} 字符)`}
          </button>
        )}
      </div>
    )
  }
  return (
    <div className="json-tree">
      <JsonValue value={value} depth={0} />
    </div>
  )
}

export function JsonValue({ value, depth = 0, fieldKey }: { value: unknown; depth?: number; fieldKey?: string }) {
  if (value === null) {
    return <span className="json-val json-null">null</span>
  }
  if (value === undefined) {
    return <span className="json-val json-null">undefined</span>
  }
  if (typeof value === 'boolean') {
    return <span className={`json-val json-bool ${value ? 'is-true' : 'is-false'}`}>{String(value)}</span>
  }
  if (typeof value === 'number') {
    return <span className="json-val json-number">{String(value)}</span>
  }
  if (typeof value === 'string') {
    return <JsonString value={value} depth={depth} fieldKey={fieldKey} />
  }
  if (Array.isArray(value)) {
    return <JsonArray items={value} depth={depth} />
  }
  if (isPlainObject(value)) {
    return <JsonObject obj={value} depth={depth} />
  }
  return <span className="json-val">{String(value)}</span>
}

function JsonString({ value, depth, fieldKey }: { value: string; depth: number; fieldKey?: string }) {
  const [expanded, setExpanded] = useState(false)
  const parsed = depth < 6 ? tryParseJsonContainer(value) : null
  if (parsed !== null) {
    return (
      <div className="json-embedded">
        <span className="json-embedded-badge">JSON</span>
        <JsonValue value={parsed} depth={depth + 1} fieldKey={fieldKey} />
      </div>
    )
  }
  if (value === '') {
    return <span className="json-val json-empty-str">""</span>
  }
  const multiline = value.includes('\n') || value.length > MAX_INLINE_STRING
  if (multiline) {
    const long = value.length > 1600
    const shown = long && !expanded ? value.slice(0, 1600) + '…' : value
    return (
      <div className="json-multiline">
        <pre>{shown}</pre>
        {long && (
          <button type="button" className="json-more-btn" onClick={() => setExpanded(v => !v)}>
            {expanded ? '收起' : `展开全部 (${value.length} 字符)`}
          </button>
        )}
      </div>
    )
  }
  return <span className="json-val json-string">{value}</span>
}

function JsonObject({ obj, depth }: { obj: Record<string, unknown>; depth: number }) {
  const entries = Object.entries(obj).filter(([, v]) => v !== undefined)
  const [open, setOpen] = useState(depth < MAX_AUTO_EXPAND_DEPTH && entries.length <= 24)

  if (entries.length === 0) {
    return <span className="json-empty">{'{}'}</span>
  }

  if (depth === 0) {
    return (
      <div className="json-object is-root">
        {entries.map(([key, val]) => (
          <div className="json-row" key={key}>
            <span className="json-key" title={key}>{key}</span>
            <div className="json-cell">
              <JsonValue value={val} depth={depth + 1} fieldKey={key} />
            </div>
          </div>
        ))}
      </div>
    )
  }

  return (
    <div className="json-collapsible">
      <button
        type="button"
        className="json-toggle"
        aria-expanded={open}
        onClick={() => setOpen(v => !v)}
      >
        <Icon name="chevron" size={12} className={open ? 'json-chevron is-open' : 'json-chevron'} />
        <span className="json-summary">{`Object { ${entries.length} }`}</span>
        {!open && <span className="json-preview">{entries.slice(0, 3).map(([k]) => k).join(', ')}{entries.length > 3 ? ', …' : ''}</span>}
      </button>
      {open && (
        <div className="json-object">
          {entries.map(([key, val]) => (
            <div className="json-row" key={key}>
              <span className="json-key" title={key}>{key}</span>
              <div className="json-cell">
                <JsonValue value={val} depth={depth + 1} fieldKey={key} />
              </div>
            </div>
          ))}
        </div>
      )}
    </div>
  )
}

function JsonArray({ items, depth }: { items: unknown[]; depth: number }) {
  const [open, setOpen] = useState(depth < MAX_AUTO_EXPAND_DEPTH && items.length <= 12)
  const [limit, setLimit] = useState(ARRAY_PAGE_SIZE)

  if (items.length === 0) {
    return <span className="json-empty">[]</span>
  }

  const allShortPrimitives = items.length <= 8 && items.every(
    item => (typeof item === 'string' && item.length <= 40 && !item.includes('\n')) || typeof item === 'number' || typeof item === 'boolean',
  )
  if (allShortPrimitives) {
    return (
      <div className="json-chip-list">
        {items.map((item, idx) => (
          <span className="json-chip" key={idx}>
            <JsonValue value={item} depth={depth + 1} />
          </span>
        ))}
      </div>
    )
  }

  const body = (
    <div className="json-array">
      {items.slice(0, limit).map((item, idx) => (
        <div className="json-row" key={idx}>
          <span className="json-index">[{idx}]</span>
          <div className="json-cell">
            <JsonValue value={item} depth={depth + 1} />
          </div>
        </div>
      ))}
      {items.length > limit && (
        <button type="button" className="json-more-btn" onClick={() => setLimit(n => n + ARRAY_PAGE_SIZE)}>
          显示更多（剩余 {items.length - limit} 项）
        </button>
      )}
    </div>
  )

  if (depth === 0) return body

  return (
    <div className="json-collapsible">
      <button
        type="button"
        className="json-toggle"
        aria-expanded={open}
        onClick={() => setOpen(v => !v)}
      >
        <Icon name="chevron" size={12} className={open ? 'json-chevron is-open' : 'json-chevron'} />
        <span className="json-summary">{`Array [ ${items.length} ]`}</span>
      </button>
      {open && body}
    </div>
  )
}
