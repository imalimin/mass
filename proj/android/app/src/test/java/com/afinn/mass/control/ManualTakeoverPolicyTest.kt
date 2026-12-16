package com.afinn.mass.control

import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertTrue
import org.junit.Test

class ManualTakeoverPolicyTest {

    @Test
    fun longPressTimeoutClampsSystemValue() {
        assertEquals(ManualTakeoverPolicy.MIN_LONG_PRESS_MS, ManualTakeoverPolicy.resolveLongPressTimeoutMs(200L))
        assertEquals(500L, ManualTakeoverPolicy.resolveLongPressTimeoutMs(500L))
        assertEquals(ManualTakeoverPolicy.MAX_LONG_PRESS_MS, ManualTakeoverPolicy.resolveLongPressTimeoutMs(1500L))
    }

    @Test
    fun touchSlopAllowsSmallJitterAndCancelsDrag() {
        assertTrue(ManualTakeoverPolicy.isWithinTouchSlop(100f, 200f, 108f, 206f, 12f))
        assertTrue(ManualTakeoverPolicy.isWithinTouchSlop(100f, 200f, 112f, 200f, 12f))
        assertFalse(ManualTakeoverPolicy.isWithinTouchSlop(100f, 200f, 113f, 200f, 12f))
        assertFalse(ManualTakeoverPolicy.isWithinTouchSlop(100f, 200f, 109f, 209f, 12f))
    }

    @Test
    fun outsideTouchResetsIdleTimerOnlyForHumanInputDuringTakeover() {
        // Inactive takeover ignores outside touches.
        assertFalse(
            ManualTakeoverPolicy.shouldResetIdleTimer(
                manualTakeoverActive = false,
                passThroughDepth = 0,
                nowUptimeMs = 10_000L,
                lastAgentGestureEndUptimeMs = 0L
            )
        )

        // Active takeover with no agent gesture resets timer.
        assertTrue(
            ManualTakeoverPolicy.shouldResetIdleTimer(
                manualTakeoverActive = true,
                passThroughDepth = 0,
                nowUptimeMs = 10_000L,
                lastAgentGestureEndUptimeMs = 0L
            )
        )

        // Agent gesture currently in flight does NOT reset user idle timer.
        assertFalse(
            ManualTakeoverPolicy.shouldResetIdleTimer(
                manualTakeoverActive = true,
                passThroughDepth = 1,
                nowUptimeMs = 10_000L,
                lastAgentGestureEndUptimeMs = 9_000L
            )
        )

        // Outside touch arriving inside post-gesture guard window is ignored.
        assertFalse(
            ManualTakeoverPolicy.shouldResetIdleTimer(
                manualTakeoverActive = true,
                passThroughDepth = 0,
                nowUptimeMs = 10_199L,
                lastAgentGestureEndUptimeMs = 10_000L
            )
        )

        // Human touch after guard window elapses resets timer again.
        assertTrue(
            ManualTakeoverPolicy.shouldResetIdleTimer(
                manualTakeoverActive = true,
                passThroughDepth = 0,
                nowUptimeMs = 10_200L,
                lastAgentGestureEndUptimeMs = 10_000L
            )
        )
    }

    @Test
    fun countdownRoundsUpSecondsAndStopsAtZero() {
        val deadline = 15_000L
        assertEquals(5, ManualTakeoverPolicy.remainingSecondsCeil(deadline, 10_000L))
        assertEquals(5, ManualTakeoverPolicy.remainingSecondsCeil(deadline, 10_001L))
        assertEquals(4, ManualTakeoverPolicy.remainingSecondsCeil(deadline, 11_000L))
        assertEquals(1, ManualTakeoverPolicy.remainingSecondsCeil(deadline, 14_999L))
        assertEquals(0, ManualTakeoverPolicy.remainingSecondsCeil(deadline, 15_000L))
        assertEquals(0, ManualTakeoverPolicy.remainingSecondsCeil(deadline, 16_000L))
    }

    @Test
    fun fullScreenTouchBlockDisabledDuringTakeoverOrPassThroughOrHidden() {
        assertTrue(
            ManualTakeoverPolicy.shouldBlockFullScreen(
                shouldHideVisual = false,
                passThroughDepth = 0,
                manualTakeoverActive = false
            )
        )
        assertFalse(
            ManualTakeoverPolicy.shouldBlockFullScreen(
                shouldHideVisual = false,
                passThroughDepth = 0,
                manualTakeoverActive = true
            )
        )
        assertFalse(
            ManualTakeoverPolicy.shouldBlockFullScreen(
                shouldHideVisual = false,
                passThroughDepth = 1,
                manualTakeoverActive = false
            )
        )
        assertFalse(
            ManualTakeoverPolicy.shouldBlockFullScreen(
                shouldHideVisual = true,
                passThroughDepth = 0,
                manualTakeoverActive = false
            )
        )
    }
}
