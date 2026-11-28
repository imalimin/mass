import { useEffect, useState } from 'react'
import { Icon } from '../../components/Icon'
import type { Schema } from '../../lib/api'

type PendingInteraction = Schema['PendingInteraction']
type Question = Schema['InteractionQuestion']
type AnswerItem = Schema['InteractionAnswerItem']

type DraftAnswer = {
  selected: string[]
  useCustom: boolean
  customText: string
  text: string
}

function emptyDraft(): DraftAnswer {
  return { selected: [], useCustom: false, customText: '', text: '' }
}

function formatRemaining(expiresAt: string, now: number): string {
  const target = Date.parse(expiresAt)
  if (!Number.isFinite(target)) return ''
  const diffSec = Math.max(0, Math.floor((target - now) / 1000))
  if (diffSec === 0) return '即将自动继续'
  const hours = Math.floor(diffSec / 3600)
  const mins = Math.floor((diffSec % 3600) / 60)
  if (hours > 0) return mins > 0 ? `剩余 ${hours} 小时 ${mins} 分钟` : `剩余 ${hours} 小时`
  if (mins > 0) return `剩余 ${mins} 分钟`
  return `剩余 ${diffSec} 秒`
}

function isQuestionAnswered(question: Question, draft: DraftAnswer): boolean {
  if (question.type === 'text') return !!draft.text.trim()
  if (draft.selected.length > 0) return true
  if (question.allow_custom && draft.customText.trim()) return true
  return false
}

export function AskUserCard({
  interaction,
  pending,
  error,
  onSubmit,
}: {
  interaction: PendingInteraction
  pending: boolean
  error?: string
  onSubmit: (payload: { answers: AnswerItem[]; skipped?: boolean }) => void
}) {
  const [drafts, setDrafts] = useState<Record<string, DraftAnswer>>(() =>
    Object.fromEntries(interaction.questions.map(q => [q.id, emptyDraft()])),
  )
  const [now, setNow] = useState(() => Date.now())

  useEffect(() => {
    const timer = window.setInterval(() => setNow(Date.now()), 30000)
    return () => window.clearInterval(timer)
  }, [])

  const updateDraft = (id: string, updater: (prev: DraftAnswer) => DraftAnswer) => {
    setDrafts(prev => ({ ...prev, [id]: updater(prev[id] ?? emptyDraft()) }))
  }

  const canSubmit = interaction.questions.every(q =>
    !q.required || isQuestionAnswered(q, drafts[q.id] ?? emptyDraft()),
  )

  const submitAnswers = () => {
    if (!canSubmit || pending) return
    const answers: AnswerItem[] = []
    for (const q of interaction.questions) {
      const d = drafts[q.id] ?? emptyDraft()
      if (q.type === 'text') {
        const text = d.text.trim()
        if (text) answers.push({ question_id: q.id, text })
        continue
      }
      const selected = d.selected
      const customText = q.allow_custom ? d.customText.trim() : ''
      if (selected.length > 0 || customText) {
        answers.push({
          question_id: q.id,
          ...(selected.length > 0 ? { selected } : {}),
          ...(customText ? { custom_text: customText } : {}),
        })
      }
    }
    onSubmit({ answers })
  }

  const remaining = formatRemaining(interaction.expires_at, now)

  return (
    <aside className="ask-user-card" aria-label="Agent 提问等待回复" data-testid="ask-user-card">
      <header className="ask-user-head">
        <span className="ask-user-lead-icon" aria-hidden="true"><Icon name="chat" size={16} /></span>
        <strong className="ask-user-title">需要你的确认</strong>
        <span className="ask-user-count">{interaction.questions.length} 题</span>
        {remaining && (
          <span className="ask-user-expiry" title="超时后 Agent 会自动按合理默认继续执行">
            <Icon name="clock" size={13} />
            {remaining} · 超时自动继续
          </span>
        )}
      </header>

      <div className="ask-user-questions">
        {interaction.questions.map((q, index) => {
          const d = drafts[q.id] ?? emptyDraft()
          return (
            <fieldset key={q.id} className="ask-user-question" disabled={pending}>
              <legend className="ask-user-prompt">
                {interaction.questions.length > 1 && <span className="ask-user-index">{index + 1}.</span>}
                {q.header && <span className="ask-user-header-tag">{q.header}</span>}
                <span>{q.prompt}</span>
                {q.type === 'multi_select' && <span className="ask-user-type-hint">可多选</span>}
                {!q.required && <span className="ask-user-optional">可选</span>}
              </legend>

              {(q.type === 'single_select' || q.type === 'multi_select') && (
                <div className="ask-user-options" role={q.type === 'single_select' ? 'radiogroup' : 'group'}>
                  {(q.options ?? []).map(opt => {
                    const checked = d.selected.includes(opt.label)
                    return (
                      <button
                        key={opt.label}
                        type="button"
                        role={q.type === 'single_select' ? 'radio' : 'checkbox'}
                        aria-checked={checked}
                        className={`ask-user-option${checked ? ' is-selected' : ''}`}
                        onClick={() => {
                          if (q.type === 'single_select') {
                            updateDraft(q.id, prev => ({
                              ...prev,
                              selected: checked ? [] : [opt.label],
                              useCustom: false,
                              customText: '',
                            }))
                          } else {
                            updateDraft(q.id, prev => ({
                              ...prev,
                              selected: checked
                                ? prev.selected.filter(item => item !== opt.label)
                                : [...prev.selected, opt.label],
                            }))
                          }
                        }}
                      >
                        <span className={`ask-user-indicator ${q.type === 'single_select' ? 'is-radio' : 'is-check'}`} aria-hidden="true">
                          {checked && (q.type === 'single_select' ? <span className="ask-user-radio-dot" /> : <Icon name="check" size={11} />)}
                        </span>
                        <span className="ask-user-option-body">
                          <span className="ask-user-option-label">{opt.label}</span>
                          {opt.description && <span className="ask-user-option-desc">{opt.description}</span>}
                        </span>
                      </button>
                    )
                  })}

                  {q.allow_custom && (
                    <div className={`ask-user-custom${d.useCustom || d.customText.trim() ? ' is-selected' : ''}`}>
                      <button
                        type="button"
                        className="ask-user-custom-toggle"
                        aria-pressed={d.useCustom || !!d.customText.trim()}
                        onClick={() => {
                          if (q.type === 'single_select') {
                            updateDraft(q.id, prev => ({
                              ...prev,
                              selected: [],
                              useCustom: !prev.useCustom,
                              customText: prev.useCustom ? '' : prev.customText,
                            }))
                          } else {
                            updateDraft(q.id, prev => ({
                              ...prev,
                              useCustom: !prev.useCustom,
                              customText: prev.useCustom ? '' : prev.customText,
                            }))
                          }
                        }}
                      >
                        <span className={`ask-user-indicator ${q.type === 'single_select' ? 'is-radio' : 'is-check'}`} aria-hidden="true">
                          {(d.useCustom || !!d.customText.trim()) && (q.type === 'single_select' ? <span className="ask-user-radio-dot" /> : <Icon name="check" size={11} />)}
                        </span>
                        <span className="ask-user-option-label">其他</span>
                        <span className="ask-user-option-desc">输入自定义内容</span>
                      </button>
                      {(d.useCustom || !!d.customText) && (
                        <input
                          type="text"
                          className="ask-user-custom-input"
                          value={d.customText}
                          maxLength={4096}
                          placeholder="请输入你的补充或自定义选项…"
                          aria-label={`${q.prompt} 自定义输入`}
                          onChange={event => {
                            const val = event.target.value
                            updateDraft(q.id, prev => ({
                              ...prev,
                              selected: q.type === 'single_select' && val.trim() ? [] : prev.selected,
                              useCustom: true,
                              customText: val,
                            }))
                          }}
                        />
                      )}
                    </div>
                  )}
                </div>
              )}

              {q.type === 'text' && (
                <textarea
                  className="ask-user-text-input"
                  rows={2}
                  maxLength={8192}
                  value={d.text}
                  placeholder="请输入回答…"
                  aria-label={q.prompt}
                  onChange={event => {
                    const val = event.target.value
                    updateDraft(q.id, prev => ({ ...prev, text: val }))
                  }}
                />
              )}
            </fieldset>
          )
        })}
      </div>

      {error && <p className="ask-user-error" role="alert">{error}</p>}

      <footer className="ask-user-actions">
        <button type="button" onClick={submitAnswers} disabled={!canSubmit || pending}>
          {pending ? <Icon name="loader" size={15} className="icon-spin" /> : <Icon name="check" size={15} />}
          {pending ? '正在提交…' : '提交回答'}
        </button>
        <button
          type="button"
          className="secondary"
          disabled={pending}
          onClick={() => onSubmit({ answers: [], skipped: true })}
        >
          跳过，让 Agent 自行决定
        </button>
      </footer>
    </aside>
  )
}
