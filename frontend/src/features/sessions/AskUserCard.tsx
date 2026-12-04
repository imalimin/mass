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
  const questions = interaction.questions
  const total = questions.length
  const isMultiStep = total > 1

  const [drafts, setDrafts] = useState<Record<string, DraftAnswer>>(() =>
    Object.fromEntries(questions.map(q => [q.id, emptyDraft()])),
  )
  const [activeStep, setActiveStep] = useState(0)
  const [now, setNow] = useState(() => Date.now())

  useEffect(() => {
    const timer = window.setInterval(() => setNow(Date.now()), 30000)
    return () => window.clearInterval(timer)
  }, [])

  const updateDraft = (id: string, updater: (prev: DraftAnswer) => DraftAnswer) => {
    setDrafts(prev => ({ ...prev, [id]: updater(prev[id] ?? emptyDraft()) }))
  }

  const safeStep = Math.min(activeStep, Math.max(0, total - 1))
  const currentQuestion = questions[safeStep]
  const currentDraft = currentQuestion ? (drafts[currentQuestion.id] ?? emptyDraft()) : emptyDraft()
  const currentAnswered = currentQuestion ? isQuestionAnswered(currentQuestion, currentDraft) : false
  const currentMissingRequired = !!currentQuestion?.required && !currentAnswered
  const isLastStep = safeStep >= total - 1

  const answeredCount = questions.filter(q => isQuestionAnswered(q, drafts[q.id] ?? emptyDraft())).length
  const progressPercent = total > 0 ? Math.round((answeredCount / total) * 100) : 0
  const firstMissingIndex = questions.findIndex(q => q.required && !isQuestionAnswered(q, drafts[q.id] ?? emptyDraft()))

  const canSubmit = questions.every(q =>
    !q.required || isQuestionAnswered(q, drafts[q.id] ?? emptyDraft()),
  )

  const submitAnswers = () => {
    if (!canSubmit || pending) return
    const answers: AnswerItem[] = []
    for (const q of questions) {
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
      {isMultiStep && (
        <div className="ask-user-progress" aria-hidden="true">
          <div className="ask-user-progress-fill" style={{ width: `${progressPercent}%` }} />
        </div>
      )}

      <div className="ask-user-inner">
        <header className="ask-user-head">
          <span className="ask-user-lead-icon" aria-hidden="true"><Icon name="chat" size={16} /></span>
          <strong className="ask-user-title">需要你的确认</strong>
          <span className="ask-user-count">
            {isMultiStep ? `第 ${safeStep + 1} / ${total} 步` : `${total} 题`}
          </span>
          {remaining && (
            <span className="ask-user-expiry" title="超时后 Agent 会自动按合理默认继续执行">
              <Icon name="clock" size={13} />
              {remaining} · 超时自动继续
            </span>
          )}
        </header>

        {isMultiStep && (
          <nav className="ask-user-stepper" role="tablist" aria-label="问题步骤">
            {questions.map((q, index) => {
              const answered = isQuestionAnswered(q, drafts[q.id] ?? emptyDraft())
              const active = index === safeStep
              const stepLabel = q.header || `第 ${index + 1} 题`
              return (
                <button
                  key={q.id}
                  type="button"
                  role="tab"
                  aria-selected={active}
                  aria-label={`第 ${index + 1} 步：${stepLabel}${answered ? '（已完成）' : ''}`}
                  className={`ask-user-step${active ? ' is-active' : ''}${answered ? ' is-done' : ''}`}
                  disabled={pending}
                  title={`${index + 1}. ${q.prompt}`}
                  onClick={() => setActiveStep(index)}
                >
                  <span className="ask-user-step-badge" aria-hidden="true">
                    {answered ? <Icon name="check" size={11} /> : index + 1}
                  </span>
                  <span className="ask-user-step-label">{stepLabel}</span>
                </button>
              )
            })}
          </nav>
        )}

        {currentQuestion && (
          <div className="ask-user-questions" role={isMultiStep ? 'tabpanel' : undefined}>
            <fieldset key={currentQuestion.id} className="ask-user-question" disabled={pending}>
              <legend className="ask-user-prompt">
                {isMultiStep && <span className="ask-user-index">{safeStep + 1}.</span>}
                {currentQuestion.header && <span className="ask-user-header-tag">{currentQuestion.header}</span>}
                <span>{currentQuestion.prompt}</span>
                {currentQuestion.type === 'multi_select' && <span className="ask-user-type-hint">可多选</span>}
                {!currentQuestion.required && <span className="ask-user-optional">可选</span>}
              </legend>

              {(currentQuestion.type === 'single_select' || currentQuestion.type === 'multi_select') && (
                <div className="ask-user-options" role={currentQuestion.type === 'single_select' ? 'radiogroup' : 'group'}>
                  {(currentQuestion.options ?? []).map(opt => {
                    const checked = currentDraft.selected.includes(opt.label)
                    return (
                      <button
                        key={opt.label}
                        type="button"
                        role={currentQuestion.type === 'single_select' ? 'radio' : 'checkbox'}
                        aria-checked={checked}
                        className={`ask-user-option${checked ? ' is-selected' : ''}`}
                        onClick={() => {
                          if (currentQuestion.type === 'single_select') {
                            updateDraft(currentQuestion.id, prev => ({
                              ...prev,
                              selected: checked ? [] : [opt.label],
                              useCustom: false,
                              customText: '',
                            }))
                          } else {
                            updateDraft(currentQuestion.id, prev => ({
                              ...prev,
                              selected: checked
                                ? prev.selected.filter(item => item !== opt.label)
                                : [...prev.selected, opt.label],
                            }))
                          }
                        }}
                      >
                        <span
                          className={`ask-user-indicator ${currentQuestion.type === 'single_select' ? 'is-radio' : 'is-check'}`}
                          aria-hidden="true"
                        >
                          {checked && (currentQuestion.type === 'single_select'
                            ? <span className="ask-user-radio-dot" />
                            : <Icon name="check" size={11} />)}
                        </span>
                        <span className="ask-user-option-body">
                          <span className="ask-user-option-label">{opt.label}</span>
                          {opt.description && <span className="ask-user-option-desc">{opt.description}</span>}
                        </span>
                      </button>
                    )
                  })}

                  {currentQuestion.allow_custom && (
                    <div className={`ask-user-custom${currentDraft.useCustom || currentDraft.customText.trim() ? ' is-selected' : ''}`}>
                      <button
                        type="button"
                        className="ask-user-custom-toggle"
                        aria-pressed={currentDraft.useCustom || !!currentDraft.customText.trim()}
                        onClick={() => {
                          if (currentQuestion.type === 'single_select') {
                            updateDraft(currentQuestion.id, prev => ({
                              ...prev,
                              selected: [],
                              useCustom: !prev.useCustom,
                              customText: prev.useCustom ? '' : prev.customText,
                            }))
                          } else {
                            updateDraft(currentQuestion.id, prev => ({
                              ...prev,
                              useCustom: !prev.useCustom,
                              customText: prev.useCustom ? '' : prev.customText,
                            }))
                          }
                        }}
                      >
                        <span
                          className={`ask-user-indicator ${currentQuestion.type === 'single_select' ? 'is-radio' : 'is-check'}`}
                          aria-hidden="true"
                        >
                          {(currentDraft.useCustom || !!currentDraft.customText.trim()) && (currentQuestion.type === 'single_select'
                            ? <span className="ask-user-radio-dot" />
                            : <Icon name="check" size={11} />)}
                        </span>
                        <span className="ask-user-option-label">其他</span>
                        <span className="ask-user-option-desc">输入自定义内容</span>
                      </button>
                      {(currentDraft.useCustom || !!currentDraft.customText) && (
                        <input
                          type="text"
                          className="ask-user-custom-input"
                          value={currentDraft.customText}
                          maxLength={4096}
                          placeholder="请输入你的补充或自定义选项…"
                          aria-label={`${currentQuestion.prompt} 自定义输入`}
                          onChange={event => {
                            const val = event.target.value
                            updateDraft(currentQuestion.id, prev => ({
                              ...prev,
                              selected: currentQuestion.type === 'single_select' && val.trim() ? [] : prev.selected,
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

              {currentQuestion.type === 'text' && (
                <textarea
                  className="ask-user-text-input"
                  rows={2}
                  maxLength={8192}
                  value={currentDraft.text}
                  placeholder="请输入回答…"
                  aria-label={currentQuestion.prompt}
                  onChange={event => {
                    const val = event.target.value
                    updateDraft(currentQuestion.id, prev => ({ ...prev, text: val }))
                  }}
                />
              )}
            </fieldset>
          </div>
        )}

        {isMultiStep && isLastStep && !canSubmit && firstMissingIndex !== -1 && firstMissingIndex !== safeStep && (
          <p className="ask-user-missing-hint" role="status">
            <span>还有必填题未完成：</span>
            <button
              type="button"
              className="text-link ask-user-jump-missing"
              disabled={pending}
              onClick={() => setActiveStep(firstMissingIndex)}
            >
              前往第 {firstMissingIndex + 1} 步
            </button>
          </p>
        )}

        {error && <p className="ask-user-error" role="alert">{error}</p>}

        <footer className="ask-user-actions">
          {isMultiStep && safeStep > 0 && (
            <button
              type="button"
              className="secondary"
              disabled={pending}
              onClick={() => setActiveStep(s => Math.max(0, s - 1))}
            >
              <Icon name="arrowLeft" size={14} />上一步
            </button>
          )}

          {isMultiStep && !isLastStep ? (
            <button
              type="button"
              disabled={pending || currentMissingRequired}
              title={currentMissingRequired ? '请先完成当前必答题' : undefined}
              onClick={() => setActiveStep(s => Math.min(total - 1, s + 1))}
            >
              下一题<Icon name="chevron" size={14} />
            </button>
          ) : (
            <button type="button" onClick={submitAnswers} disabled={!canSubmit || pending}>
              {pending ? <Icon name="loader" size={15} className="icon-spin" /> : <Icon name="check" size={15} />}
              {pending ? '正在提交…' : '提交回答'}
            </button>
          )}

          <button
            type="button"
            className="secondary ask-user-skip"
            disabled={pending}
            onClick={() => onSubmit({ answers: [], skipped: true })}
          >
            跳过，让 Agent 自行决定
          </button>
        </footer>
      </div>
    </aside>
  )
}
