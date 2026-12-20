package com.afinn.mass

import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertTrue
import org.junit.Test

class SessionKeyboardStateTest {

    @Test
    fun keyboardHiddenBeforeBackgroundStaysHiddenOnResume() {
        val tracker = SessionKeyboardStateTracker()

        // User opens keyboard then dismisses it while staying in foreground.
        assertFalse(tracker.onImeVisibilityChanged(isImeVisible = true, isResumed = true, hasWindowFocus = true))
        assertTrue(tracker.imeVisibleWhileActive)
        assertTrue(tracker.onImeVisibilityChanged(isImeVisible = false, isResumed = true, hasWindowFocus = true))
        assertFalse(tracker.imeVisibleWhileActive)

        // Going to background should request clearing focus and keeping hidden on resume.
        assertTrue(tracker.onPause(currentImeVisible = false, isComposerFocused = false))
        assertEquals(
            ResumeKeyboardAction.KEEP_HIDDEN,
            tracker.consumeResumeAction(isResumed = true, hasWindowFocus = true)
        )
        assertEquals(
            ResumeKeyboardAction.NONE,
            tracker.consumeResumeAction(isResumed = true, hasWindowFocus = true)
        )
    }

    @Test
    fun keyboardOpenBeforeBackgroundRestoresOnResumeEvenIfGestureHidesImeEarly() {
        val tracker = SessionKeyboardStateTracker()

        // User has keyboard open while actively focused.
        assertFalse(tracker.onImeVisibilityChanged(isImeVisible = true, isResumed = true, hasWindowFocus = true))
        assertTrue(tracker.imeVisibleWhileActive)

        // Gesture navigation removes window focus and hides IME before ON_PAUSE fires.
        assertFalse(tracker.onImeVisibilityChanged(isImeVisible = false, isResumed = true, hasWindowFocus = false))
        assertTrue(tracker.imeVisibleWhileActive)

        // ON_PAUSE remembers that keyboard was visible while active.
        assertFalse(tracker.onPause(currentImeVisible = false, isComposerFocused = true))
        assertTrue(tracker.composerFocusedOnPause)

        // Returning to foreground: waits until both resumed & window-focused.
        assertEquals(
            ResumeKeyboardAction.NONE,
            tracker.consumeResumeAction(isResumed = true, hasWindowFocus = false)
        )
        assertEquals(
            ResumeKeyboardAction.RESTORE_KEYBOARD,
            tracker.consumeResumeAction(isResumed = true, hasWindowFocus = true)
        )
        assertTrue(tracker.awaitingKeyboardRestore)

        // Transient isImeVisible=false while keyboard open animation runs must NOT clear focus.
        assertFalse(tracker.onImeVisibilityChanged(isImeVisible = false, isResumed = true, hasWindowFocus = true))
        assertTrue(tracker.imeVisibleWhileActive)

        // Once IME finishes opening, normal falling-edge detection resumes.
        assertFalse(tracker.onImeVisibilityChanged(isImeVisible = true, isResumed = true, hasWindowFocus = true))
        assertFalse(tracker.awaitingKeyboardRestore)
        assertTrue(tracker.onImeVisibilityChanged(isImeVisible = false, isResumed = true, hasWindowFocus = true))
        assertFalse(tracker.imeVisibleWhileActive)
    }

    @Test
    fun freshSessionNeverOpenedKeyboardStaysHiddenAfterBackgroundTrip() {
        val tracker = SessionKeyboardStateTracker()

        assertTrue(tracker.onPause(currentImeVisible = false, isComposerFocused = false))
        assertEquals(
            ResumeKeyboardAction.KEEP_HIDDEN,
            tracker.consumeResumeAction(isResumed = true, hasWindowFocus = true)
        )
    }

    @Test
    fun restoreTimeoutSyncsStateWhenSystemDoesNotReopenKeyboard() {
        val tracker = SessionKeyboardStateTracker()

        tracker.onImeVisibilityChanged(isImeVisible = true, isResumed = true, hasWindowFocus = true)
        tracker.onPause(currentImeVisible = true, isComposerFocused = true)
        assertEquals(
            ResumeKeyboardAction.RESTORE_KEYBOARD,
            tracker.consumeResumeAction(isResumed = true, hasWindowFocus = true)
        )
        tracker.onRestoreTimeout(currentImeVisible = false)
        assertFalse(tracker.awaitingKeyboardRestore)
        assertFalse(tracker.imeVisibleWhileActive)
    }
}
