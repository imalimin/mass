package com.afinn.mass.control

internal object ManualTakeoverPolicy {
    const val MIN_LONG_PRESS_MS = 400L
    const val MAX_LONG_PRESS_MS = 650L
    const val IDLE_TIMEOUT_MS = 5_000L
    const val COUNTDOWN_TICK_MS = 250L
    const val AGENT_GESTURE_OUTSIDE_GUARD_MS = 200L

    fun resolveLongPressTimeoutMs(systemTimeoutMs: Long): Long =
        systemTimeoutMs.coerceIn(MIN_LONG_PRESS_MS, MAX_LONG_PRESS_MS)

    fun isWithinTouchSlop(
        downX: Float,
        downY: Float,
        currentX: Float,
        currentY: Float,
        touchSlopPx: Float
    ): Boolean {
        val slop = touchSlopPx.coerceAtLeast(1f)
        val dx = currentX - downX
        val dy = currentY - downY
        return (dx * dx + dy * dy) <= (slop * slop)
    }

    /**
     * Returns true when an outside touch event should extend the manual-takeover idle window.
     * Ignores synthetic touches injected by AccessibilityService gestures while [passThroughDepth]
     * is active or within [AGENT_GESTURE_OUTSIDE_GUARD_MS] after an agent gesture completes.
     */
    fun shouldResetIdleTimer(
        manualTakeoverActive: Boolean,
        passThroughDepth: Int,
        nowUptimeMs: Long,
        lastAgentGestureEndUptimeMs: Long
    ): Boolean {
        if (!manualTakeoverActive) return false
        if (passThroughDepth > 0) return false
        if (lastAgentGestureEndUptimeMs > 0L) {
            val sinceGestureEnd = nowUptimeMs - lastAgentGestureEndUptimeMs
            if (sinceGestureEnd in 0 until AGENT_GESTURE_OUTSIDE_GUARD_MS) {
                return false
            }
        }
        return true
    }

    fun remainingMs(deadlineUptimeMs: Long, nowUptimeMs: Long): Long =
        (deadlineUptimeMs - nowUptimeMs).coerceAtLeast(0L)

    fun remainingSecondsCeil(deadlineUptimeMs: Long, nowUptimeMs: Long): Int {
        val rem = remainingMs(deadlineUptimeMs, nowUptimeMs)
        if (rem <= 0L) return 0
        return ((rem + 999L) / 1_000L).toInt()
    }

    fun shouldBlockFullScreen(
        shouldHideVisual: Boolean,
        passThroughDepth: Int,
        manualTakeoverActive: Boolean
    ): Boolean = !shouldHideVisual && passThroughDepth == 0 && !manualTakeoverActive
}
