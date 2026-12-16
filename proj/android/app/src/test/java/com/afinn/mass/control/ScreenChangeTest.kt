package com.afinn.mass.control

import org.junit.Assert.assertFalse
import org.junit.Assert.assertTrue
import org.junit.Test

class ScreenChangeTest {
    private val region = ScreenRegion(0, 500, 1000, 1000)

    private fun frame(timer: Int = 0, board: Int = 0) = ScreenSample(
        16, 16, IntArray(16 * 16) { if (it < 128) timer else board }
    )

    @Test
    fun ignoresChangesOutsideRegionAndConfirmsStableChange() {
        val change = ScreenChange(frame(), region)
        assertFalse(change.confirm(frame(timer = 0xffffff)))
        assertFalse(change.confirm(frame(timer = 0x444444)))
        assertFalse(change.confirm(frame(board = 0xffffff)))
        assertTrue(change.confirm(frame(timer = 0xffffff, board = 0xfefefe)))
    }

    @Test
    fun animationAndRestoredBaselineDoNotConfirmChange() {
        val change = ScreenChange(frame(), region)
        assertFalse(change.confirm(frame(board = 0x777777)))
        assertFalse(change.confirm(frame(board = 0xffffff)))
        assertFalse(change.confirm(frame()))
        assertFalse(change.confirm(frame(board = 0xffffff)))
        assertTrue(change.confirm(frame(board = 0xffffff)))
    }
}
