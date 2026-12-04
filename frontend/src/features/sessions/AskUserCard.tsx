import { Fragment, useEffect, useRef, useState } from 'react'
import { Icon } from '../../components/Icon'
import type { Schema } from '../../lib/api'

type PendingInteraction = Schema['PendingInteraction']
type Question = Schema['InteractionQuestion']
type AnswerItem = Schema['InteractionAnswerItem']

type DraftAnswer = {
  selected: string[]
  customText: string
  text: string
}

const AUTO_ADVANCE_MS = 160

function emptyDraft(): DraftAnswer {
  return { selected: [], customText: '', text: '' }
}

function formatRemaining(expiresAt: string, now: number): string {
  const target = Date.parse(expiresAt)
  if (!Number.isFinite(target)) return ''
  const diffSec = Math.max(0, Math.floor((target - now) / 1000))
  if (diffSec === 0) return '即将自动继续'
  const hours = Math.floor(diffSec / 3600)
  const mins = Math.floor((diffSec % 3600) / 60)
  if (hours > 0) return `${mins > 0 ? `${hours}h ${mins}m` : `${hours}h`} 后自动继续`
  if (mins > 0) return `${mins}m 后自动继续`
  return `${diffSec}s 后自动继续`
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
  const autoAdvanceTimer = useRef<number | null>(null)
  const customInputRef = useRef<HTMLInputElement>(null)

  const clearAutoAdvance = () => {
    if (autoAdvanceTimer.current !== null) {
      window.clearTimeout(autoAdvanceTimer.current)
      autoAdvanceTimer.current = null
    }
  }

  useEffect(() => {
    const timer = window.setInterval(() => setNow(Date.now()), 30000)
    return () => {
      window.clearInterval(timer)
      clearAutoAdvance()
    }
  }, [])

  const goToStep = (next: number) => {
    clearAutoAdvance()
    setActiveStep(Math.max(0, Math.min(total - 1, next)))
  }

  const scheduleAutoAdvance = (fromStep: number) => {
    clearAutoAdvance()
    if (!isMultiStep || fromStep >= total - 1) return
    autoAdvanceTimer.current = window.setTimeout(() => {
      autoAdvanceTimer.current = null
      setActiveStep(current => (current === fromStep ? Math.min(total - 1, fromStep + 1) : current))
    }, AUTO_ADVANCE_MS)
  }

  const updateDraft = (id: string, updater: (prev: DraftAnswer) => DraftAnswer) => {
    setDrafts(prev => ({ ...prev, [id]: updater(prev[id] ?? emptyDraft()) }))
  }

  const safeStep = Math.min(activeStep, Math.max(0, total - 1))
  const currentQuestion = questions[safeStep]
  const currentDraft = currentQuestion ? (drafts[currentQuestion.id] ?? emptyDraft()) : emptyDraft()
  const currentAnswered = currentQuestion ? isQuestionAnswered(currentQuestion, currentDraft) : false
  const currentMissingRequired = !!currentQuestion?.required && !currentAnswered
  const isLastStep = safeStep >= total - 1
  const firstMissingIndex = questions.findIndex(q => q.required && !isQuestionAnswered(q, drafts[q.id] ?? emptyDraft()))

  const canSubmit = questions.every(q =>
    !q.required || isQuestionAnswered(q, drafts[q.id] ?? emptyDraft()),
  )

  const submitAnswers = () => {
    clearAutoAdvance()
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
  const customActive = !!currentDraft.customText.trim()

  return (
    <aside className="ask-user-card" aria-label="Agent 提问等待回复" data-testid="ask-user-card">
      {isMultiStep && (
        <header className="ask-user-topbar">
          <nav className="ask-user-steps" role="tablist" aria-label="问题步骤">
            {questions.map((q, index) => {
              const answered = isQuestionAnswered(q, drafts[q.id] ?? emptyDraft())
              const active = index === safeStep
              const stepLabel = q.header || `第 ${index + 1} 题`
              return (
                <Fragment key={q.id}>
                  {index > 0 && <span className="ask-user-step-sep" aria-hidden="true">/</span>}
                  <button
                    type="button"
                    role="tab"
                    aria-selected={active}
                    aria-label={`第 ${index + 1} 步：${stepLabel}${answered ? '（已完成）' : ''}`}
                    className={`ask-user-step-tab${active ? ' is-active' : ''}${answered ? ' is-done' : ''}`}
                    disabled={pending}
                    title={`${index + 1}. ${q.prompt}`}
                    onClick={() => goToStep(index)}
                  >
                    <span className="ask-user-step-num" aria-hidden="true">
                      {answered ? <Icon name="check" size={10} /> : index + 1}
                    </span>
                    <span className="ask-user-step-label">{stepLabel}</span>
                  </button>
                </Fragment>
              )
            })}
          </nav>

          <div className="ask-user-meta">
            <span className="ask-user-step-ratio">{safeStep + 1} / {total}</span>
            {remaining && (
              <>
                <span aria-hidden="true">·</span>
                <span title="超时后 Agent 会自动按合理默认继续执行">{remaining}</span>
              </>
            )}
          </div>
        </header>
      )}

      {currentQuestion && (
        <div className="ask-user-body" role={isMultiStep ? 'tabpanel' : undefined}>
          <fieldset key={currentQuestion.id} className="ask-user-question" disabled={pending} aria-label={currentQuestion.prompt}>
            <div className="ask-user-prompt-row">
              <p className="ask-user-prompt">
                <span>{currentQuestion.prompt}</span>
                {currentQuestion.type === 'multi_select' && <span className="ask-user-prompt-hint">可多选</span>}
                {!currentQuestion.required && <span className="ask-user-prompt-hint">可选</span>}
              </p>
              {!isMultiStep && remaining && (
                <span className="ask-user-meta" title="超时后 Agent 会自动按合理默认继续执行">
                  {remaining}
                </span>
              )}
            </div>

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
                          const selecting = !checked
                          updateDraft(currentQuestion.id, prev => ({
                            ...prev,
                            selected: selecting ? [opt.label] : [],
                            customText: '',
                          }))
                          if (selecting && isMultiStep && !isLastStep) {
                            scheduleAutoAdvance(safeStep)
                          } else {
                            clearAutoAdvance()
                          }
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
                          : <Icon name="check" size={10} />)}
                      </span>
                      <span className="ask-user-option-body">
                        <span className="ask-user-option-label">{opt.label}</span>
                        {opt.description && <span className="ask-user-option-desc">{opt.description}</span>}
                      </span>
                    </button>
                  )
                })}

                {currentQuestion.allow_custom && (
                  <div
                    className={`ask-user-other-row${customActive ? ' is-selected' : ''}`}
                    onClick={() => customInputRef.current?.focus()}
                  >
                    <span
                      className={`ask-user-indicator ${currentQuestion.type === 'single_select' ? 'is-radio' : 'is-check'}`}
                      aria-hidden="true"
                    >
                      {customActive && (currentQuestion.type === 'single_select'
                        ? <span className="ask-user-radio-dot" />
                        : <Icon name="check" size={10} />)}
                    </span>
                    <input
                      ref={customInputRef}
                      type="text"
                      className="ask-user-other-input"
                      value={currentDraft.customText}
                      maxLength={4096}
                      placeholder="其他：直接输入自定义回答…"
                      aria-label={`${currentQuestion.prompt} 自定义输入`}
                      onChange={event => {
                        clearAutoAdvance()
                        const val = event.target.value
                        updateDraft(currentQuestion.id, prev => ({
                          ...prev,
                          selected: currentQuestion.type === 'single_select' && val.trim() ? [] : prev.selected,
                          customText: val,
                        }))
                      }}
                      onKeyDown={event => {
                        if (event.key === 'Enter' && !event.nativeEvent.isComposing) {
                          event.preventDefault()
                          if (isMultiStep && !isLastStep && currentAnswered) {
                            goToStep(safeStep + 1)
                          } else if (isLastStep && canSubmit) {
                            submitAnswers()
                          }
                        }
                      }}
                    />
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

          {isMultiStep && isLastStep && !canSubmit && firstMissingIndex !== -1 && firstMissingIndex !== safeStep && (
            <p className="ask-user-missing-hint" role="status">
              <span>还有必填题未完成：</span>
              <button
                type="button"
                className="text-link ask-user-jump-missing"
                disabled={pending}
                onClick={() => goToStep(firstMissingIndex)}
              >
                前往第 {firstMissingIndex + 1} 步
              </button>
            </p>
          )}

          {error && <p className="ask-user-error" role="alert">{error}</p>}
        </div>
      )}

      <footer className="ask-user-footer">
        <button
          type="button"
          className="ask-user-ghost"
          disabled={pending}
          title="跳过，让 Agent 按默认自行决定"
          onClick={() => {
            clearAutoAdvance()
            onSubmit({ answers: [], skipped: true })
          }}
        >
          跳过
        </button>

        <div className="ask-user-footer-right">
          {isMultiStep && safeStep > 0 && (
            <button
              type="button"
              className="ask-user-ghost"
              disabled={pending}
              onClick={() => goToStep(safeStep - 1)}
            >
              上一步
            </button>
          )}

          {isMultiStep && !isLastStep ? (
            <button
              type="button"
              className="ask-user-primary"
              disabled={pending || currentMissingRequired}
              title={currentMissingRequired ? '请先完成当前必答题' : undefined}
              onClick={() => goToStep(safeStep + 1)}
            >
              下一题
            </button>
          ) : (
            <button
              type="button"
              className="ask-user-primary"
              disabled={!canSubmit || pending}
              onClick={submitAnswers}
            >
              {pending && <Icon name="loader" size={13} className="icon-spin" />}
              {pending ? '提交中…' : '提交'}
            </button>
          )}
        </div>
      </footer>
    </aside>
  )
}
