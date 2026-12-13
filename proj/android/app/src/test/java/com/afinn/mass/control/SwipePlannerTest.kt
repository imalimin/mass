package com.afinn.mass.control

import org.junit.Assert.assertEquals
import org.junit.Assert.assertNotEquals
import org.junit.Assert.assertNotNull
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Test

class SwipePlannerTest {
    @Test
    fun screenSafeZonePreventsStatusBarAndNavBarGesturesEvenAtMaxDistance() {
        val sw = 1440
        val sh = 3200
        val upMax = SwipePlanner.planDirectionalSwipe(sw, sh, "up", distance = 1.0)
        // Finger drags top -> bottom to scroll up; must start well below status bar (640px)
        // and stop above bottom navigation/gesture bar (2496px).
        assertEquals(720f, upMax.x1, 0.5f)
        assertEquals(720f, upMax.x2, 0.5f)
        assertTrue("y1=${upMax.y1} must stay >= 20% height", upMax.y1 >= sh * 0.20f - 0.5f)
        assertTrue("y2=${upMax.y2} must stay <= 78% height", upMax.y2 <= sh * 0.78f + 0.5f)
        assertTrue(upMax.y2 > upMax.y1)

        val downDefault = SwipePlanner.planDirectionalSwipe(sw, sh, "down", distance = 0.5)
        // Finger drags bottom -> top to reveal lower content.
        assertTrue(downDefault.y1 > downDefault.y2)
        assertEquals(sh * 0.58f * 0.5f, downDefault.y1 - downDefault.y2, 1f)

        val leftMax = SwipePlanner.planDirectionalSwipe(sw, sh, "left", distance = 1.0)
        assertTrue(leftMax.x1 >= sw * 0.12f - 0.5f)
        assertTrue(leftMax.x2 <= sw * 0.88f + 0.5f)
        assertTrue(leftMax.x2 > leftMax.x1)
    }

    @Test
    fun containerBoundsConstrainSwipeWithinInnerSafeArea() {
        val sw = 1440
        val sh = 3200
        // Simulate RecyclerView below header and above bottom bar: [0, 873, 1440, 2962]
        val container = SwipeContainerBounds(0, 873, 1440, 2962, "持仓列表")
        val planned = SwipePlanner.planDirectionalSwipe(sw, sh, "down", distance = 0.8, container = container)
        assertTrue("y1=${planned.y1} should stay above OS bottom guardrail", planned.y1 <= sh * 0.90f)
        assertTrue("y2=${planned.y2} should stay inside container top+padding", planned.y2 >= 873f)
        assertTrue(planned.y1 > planned.y2)
        assertTrue(planned.summary.contains("持仓列表"))
    }

    @Test
    fun findMatchingNodePrefersExactAndSkipsOffScreenNodes() {
        fun node(ref: Int, text: String, top: Int, bottom: Int, desc: String = "") = UiNode(
            ref = ref,
            text = text,
            contentDesc = desc,
            hint = "",
            resourceId = "item_$ref",
            fullResourceId = "pkg:id/item_$ref",
            className = "TextView",
            left = 40,
            top = top,
            right = 1400,
            bottom = bottom,
            clickable = true,
            longClickable = false,
            editable = false,
            scrollable = false,
            checkable = false,
            checked = false,
            selected = false,
            enabled = true,
            focused = false,
            password = false
        )

        val snap = UiSnapshot(
            snapshotId = "snap1",
            packageName = "com.example",
            appName = "Example",
            activity = "Main",
            screenWidth = 1440,
            screenHeight = 3200,
            rotation = 0,
            imeVisible = false,
            timestampMs = 1L,
            nodes = listOf(
                node(1, "账户", top = -200, bottom = -50), // off-screen
                node(2, "全部账户 (2)", top = 200, bottom = 280),
                node(3, "账户", top = 2900, bottom = 3050)
            ),
            truncated = false
        )

        val exact = SwipePlanner.findMatchingNode(snap, "账户")
        assertNotNull(exact)
        assertEquals(3, exact!!.ref)

        val partial = SwipePlanner.findMatchingNode(snap, "全部账户")
        assertNotNull(partial)
        assertEquals(2, partial!!.ref)

        assertNull(SwipePlanner.findMatchingNode(snap, "不存在"))
    }

    @Test
    fun uiFingerprintDetectsScrollMovementAndBoundary() {
        fun snapAt(yOffset: Int): UiSnapshot {
            val item = UiNode(
                ref = 1, text = "NVDA", contentDesc = "", hint = "",
                resourceId = "code_tv", fullResourceId = "pkg:id/code_tv", className = "TextView",
                left = 50, top = 1000 + yOffset, right = 300, bottom = 1080 + yOffset,
                clickable = false, longClickable = false, editable = false, scrollable = false,
                checkable = false, checked = false, selected = false, enabled = true,
                focused = false, password = false
            )
            return UiSnapshot(
                snapshotId = "s", packageName = "pkg", appName = "App", activity = "Main",
                screenWidth = 1440, screenHeight = 3200, rotation = 0, imeVisible = false,
                timestampMs = 1L, nodes = listOf(item), truncated = false
            )
        }

        assertEquals(SwipePlanner.uiFingerprint(snapAt(0)), SwipePlanner.uiFingerprint(snapAt(0)))
        assertNotEquals(SwipePlanner.uiFingerprint(snapAt(0)), SwipePlanner.uiFingerprint(snapAt(-50)))
    }
}
