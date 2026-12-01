import { useEffect, useState } from 'react'

export const CREATIVITY_TIPS: readonly string[] = [
  '创建一个后端线上排障 Agent，分析 JSONL 诊断日志并输出根因与修复建议。',
  '帮我创建一个研发周报 Agent，汇总本周任务进展、风险项与下周计划并输出 Markdown。',
  '创建一个数据分析 Agent，读取上传的 CSV / JSON 文件并生成统计摘要与可视化图表。',
  '创建一个代码审查 Agent，排查边界条件与并发风险，并自动补齐核心单元测试。',
  '创建一个接口文档助手 Agent，根据代码或 OpenAPI 规范生成清晰的调用示例与排错指南。',
  '创建一个多轮评测集设计 Agent，围绕核心业务场景生成覆盖正常与异常边界的测试用例。',
]

type Phase = 'typing' | 'pausing' | 'deleting'

const TYPE_DELAY_MS = 38
const PAUSE_DELAY_MS = 2600
const DELETE_DELAY_MS = 16
const REDUCED_MOTION_INTERVAL_MS = 4500

function prefersReducedMotion(): boolean {
  return typeof window !== 'undefined'
    && typeof window.matchMedia === 'function'
    && window.matchMedia('(prefers-reduced-motion: reduce)').matches
}

export function CreativityTips({
  disabled,
  onSelect,
  tips = CREATIVITY_TIPS,
}: {
  disabled: boolean
  onSelect: (tip: string) => void
  tips?: readonly string[]
}) {
  const [reducedMotion, setReducedMotion] = useState(prefersReducedMotion)
  const [tipIndex, setTipIndex] = useState(0)
  const [charCount, setCharCount] = useState(() => (prefersReducedMotion() ? (tips[0]?.length ?? 0) : 0))
  const [phase, setPhase] = useState<Phase>(() => (prefersReducedMotion() ? 'pausing' : 'typing'))
  const [paused, setPaused] = useState(false)
  const [justFilled, setJustFilled] = useState(false)

  useEffect(() => {
    if (typeof window === 'undefined' || typeof window.matchMedia !== 'function') return
    const mq = window.matchMedia('(prefers-reduced-motion: reduce)')
    const onChange = (event: MediaQueryListEvent) => setReducedMotion(event.matches)
    mq.addEventListener('change', onChange)
    return () => mq.removeEventListener('change', onChange)
  }, [])

  const currentTip = tips[tipIndex % tips.length] ?? ''

  useEffect(() => {
    if (tips.length === 0 || paused) return

    if (reducedMotion) {
      const timer = window.setTimeout(() => {
        setTipIndex(prev => (prev + 1) % tips.length)
      }, REDUCED_MOTION_INTERVAL_MS)
      return () => window.clearTimeout(timer)
    }

    if (phase === 'typing') {
      if (charCount < currentTip.length) {
        const timer = window.setTimeout(() => setCharCount(c => c + 1), TYPE_DELAY_MS)
        return () => window.clearTimeout(timer)
      }
      const timer = window.setTimeout(() => setPhase('pausing'), 0)
      return () => window.clearTimeout(timer)
    }

    if (phase === 'pausing') {
      const timer = window.setTimeout(() => setPhase('deleting'), PAUSE_DELAY_MS)
      return () => window.clearTimeout(timer)
    }

    if (charCount > 0) {
      const timer = window.setTimeout(() => setCharCount(c => Math.max(0, c - 1)), DELETE_DELAY_MS)
      return () => window.clearTimeout(timer)
    }

    const timer = window.setTimeout(() => {
      setTipIndex(prev => (prev + 1) % tips.length)
      setPhase('typing')
    }, 180)
    return () => window.clearTimeout(timer)
  }, [tips.length, paused, reducedMotion, phase, charCount, currentTip.length])

  useEffect(() => {
    if (!justFilled) return
    const timer = window.setTimeout(() => setJustFilled(false), 1400)
    return () => window.clearTimeout(timer)
  }, [justFilled])

  if (tips.length === 0) return null

  const visibleText = reducedMotion ? currentTip : currentTip.slice(0, charCount)

  return (
    <div className="creativity-tip-wrap">
      <button
        type="button"
        className={justFilled ? 'creativity-tip-ticker is-filled' : 'creativity-tip-ticker'}
        disabled={disabled}
        title={disabled ? undefined : `点击填入：${currentTip}`}
        aria-label={`示例灵感：${currentTip}，点击填入输入框`}
        onMouseEnter={() => setPaused(true)}
        onMouseLeave={() => setPaused(false)}
        onFocus={() => setPaused(true)}
        onBlur={() => setPaused(false)}
        onClick={() => {
          setCharCount(currentTip.length)
          setPhase('pausing')
          onSelect(currentTip)
          setJustFilled(true)
        }}
      >
        <span className="creativity-tip-prompt" aria-hidden="true">&gt;_</span>
        <span className="creativity-tip-text">
          {visibleText}
          {!reducedMotion && <span className="creativity-tip-cursor" aria-hidden="true" />}
        </span>
        <span className={justFilled ? 'creativity-tip-hint is-done' : 'creativity-tip-hint'} aria-hidden="true">
          {justFilled ? '✓ 已填入' : '↵ 填入'}
        </span>
      </button>
    </div>
  )
}
