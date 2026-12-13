package com.afinn.mass.control

import kotlin.math.max
import kotlin.math.min

data class SwipeContainerBounds(
    val left: Int,
    val top: Int,
    val right: Int,
    val bottom: Int,
    val label: String = ""
)

data class PlannedSwipe(
    val x1: Float,
    val y1: Float,
    val x2: Float,
    val y2: Float,
    val summary: String
)

/**
 * Pure geometry and UI matching helpers for controlled, zero-fling scrolling.
 */
object SwipePlanner {
    const val DEFAULT_PRECISE_DISTANCE = 0.5
    const val DEFAULT_PRECISE_DURATION_MS = 450L
    const val DEFAULT_PRECISE_HOLD_END_MS = 110L
    const val DEFAULT_FLING_DURATION_MS = 260L

    // Screen-level safe area avoiding status bar / notification pull-down,
    // top app bars, bottom navigation / gesture bar, and side back-gesture edges.
    const val SAFE_TOP_RATIO = 0.20f
    const val SAFE_BOTTOM_RATIO = 0.78f
    const val SAFE_LEFT_RATIO = 0.12f
    const val SAFE_RIGHT_RATIO = 0.88f

    // Minimum OS edge guardrails even when scrolling inside an explicit container.
    private const val EDGE_TOP_RATIO = 0.08f
    private const val EDGE_BOTTOM_RATIO = 0.90f
    private const val EDGE_LEFT_RATIO = 0.06f
    private const val EDGE_RIGHT_RATIO = 0.94f
    private const val CONTAINER_INNER_PAD_RATIO = 0.10f
    private const val MIN_AXIS_SPAN_PX = 40f

    fun planDirectionalSwipe(
        screenWidth: Int,
        screenHeight: Int,
        direction: String,
        distance: Double = DEFAULT_PRECISE_DISTANCE,
        container: SwipeContainerBounds? = null
    ): PlannedSwipe {
        val dir = direction.trim().lowercase()
        if (dir !in setOf("up", "down", "left", "right")) {
            throw ControlException(
                400,
                "bad_request",
                "Unsupported direction '$direction'. Expected up|down|left|right."
            )
        }
        val sw = max(1, screenWidth).toFloat()
        val sh = max(1, screenHeight).toFloat()
        val dist = distance.coerceIn(0.1, 1.0).toFloat()

        var left = sw * SAFE_LEFT_RATIO
        var right = sw * SAFE_RIGHT_RATIO
        var top = sh * SAFE_TOP_RATIO
        var bottom = sh * SAFE_BOTTOM_RATIO

        if (container != null) {
            val clampedLeft = max(container.left.toFloat(), sw * EDGE_LEFT_RATIO)
            val clampedRight = min(container.right.toFloat(), sw * EDGE_RIGHT_RATIO)
            val clampedTop = max(container.top.toFloat(), sh * EDGE_TOP_RATIO)
            val clampedBottom = min(container.bottom.toFloat(), sh * EDGE_BOTTOM_RATIO)
            val cw = clampedRight - clampedLeft
            val ch = clampedBottom - clampedTop
            if (cw >= MIN_AXIS_SPAN_PX && ch >= MIN_AXIS_SPAN_PX) {
                val padX = cw * CONTAINER_INNER_PAD_RATIO
                val padY = ch * CONTAINER_INNER_PAD_RATIO
                val innerLeft = clampedLeft + padX
                val innerRight = clampedRight - padX
                val innerTop = clampedTop + padY
                val innerBottom = clampedBottom - padY
                if (innerRight - innerLeft >= MIN_AXIS_SPAN_PX) {
                    left = innerLeft
                    right = innerRight
                }
                if (innerBottom - innerTop >= MIN_AXIS_SPAN_PX) {
                    top = innerTop
                    bottom = innerBottom
                }
            }
        }

        val cx = (left + right) * 0.5f
        val cy = (top + bottom) * 0.5f
        val halfDx = (right - left) * dist * 0.5f
        val halfDy = (bottom - top) * dist * 0.5f
        val targetSuffix = container?.label?.takeIf { it.isNotBlank() }?.let { "（$it）" }.orEmpty()

        return when (dir) {
            // scroll down = reveal lower content = finger drags bottom -> top
            "down" -> PlannedSwipe(cx, cy + halfDy, cx, cy - halfDy, "向下滚动页面$targetSuffix")
            "up" -> PlannedSwipe(cx, cy - halfDy, cx, cy + halfDy, "向上滚动页面$targetSuffix")
            "right" -> PlannedSwipe(cx + halfDx, cy, cx - halfDx, cy, "向右滑动页面$targetSuffix")
            else -> PlannedSwipe(cx - halfDx, cy, cx + halfDx, cy, "向左滑动页面$targetSuffix")
        }
    }

    fun findMatchingNode(snapshot: UiSnapshot, query: String): UiNode? {
        val needle = query.trim()
        if (needle.isEmpty()) return null
        fun onScreen(node: UiNode): Boolean {
            if (snapshot.screenWidth <= 0 || snapshot.screenHeight <= 0) return true
            return node.right > 0 && node.left < snapshot.screenWidth &&
                node.bottom > 0 && node.top < snapshot.screenHeight
        }

        val candidates = snapshot.nodes.filter(::onScreen)
        candidates.firstOrNull {
            it.text.equals(needle, ignoreCase = true) ||
                it.contentDesc.equals(needle, ignoreCase = true)
        }?.let { return it }

        return candidates.firstOrNull {
            it.text.contains(needle, ignoreCase = true) ||
                it.contentDesc.contains(needle, ignoreCase = true) ||
                it.hint.contains(needle, ignoreCase = true)
        }
    }

    fun uiFingerprint(snapshot: UiSnapshot): String {
        val sb = StringBuilder(snapshot.nodes.size * 48)
        sb.append(snapshot.packageName).append('|').append(snapshot.activity).append('\n')
        for (n in snapshot.nodes) {
            sb.append(n.resourceId).append('|')
                .append(n.text).append('|')
                .append(n.contentDesc).append('|')
                .append(n.left).append(',').append(n.top).append(',')
                .append(n.right).append(',').append(n.bottom)
                .append('\n')
        }
        return sb.toString()
    }
}
