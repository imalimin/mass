package com.afinn.mass.control

import android.annotation.SuppressLint
import android.content.Context
import android.graphics.Color
import android.graphics.PixelFormat
import android.graphics.RectF
import android.graphics.Typeface
import android.graphics.drawable.GradientDrawable
import android.os.Build
import android.os.Handler
import android.os.Looper
import android.text.TextUtils
import android.util.TypedValue
import android.view.Gravity
import android.view.MotionEvent
import android.view.View
import android.view.WindowInsets
import android.view.WindowManager
import android.widget.FrameLayout
import android.widget.LinearLayout
import android.widget.TextView
import android.widget.Toast
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.NonCancellable
import kotlinx.coroutines.delay
import kotlinx.coroutines.withContext
import kotlin.math.roundToInt

/**
 * Displays a lightweight, translucent single-row TYPE_ACCESSIBILITY_OVERLAY capsule while
 * MASS is actively controlling another app, split into three coordinated windows for maximum
 * fault tolerance, zero visual flicker, and uninterrupted Emergency Stop responsiveness:
 *
 * 1. [visualRootView]: Always FLAG_NOT_TOUCHABLE. Renders a subtle screen-edge border and a
 *    compact 35%-opacity single-row floating pill (no blur, no bottom scrim so underlying UI
 *    remains visible to both the user and vision models) containing the live status and a
 *    translucent red "停止" button. Hidden via View.GONE during screenshots and auth dialogs.
 * 2. [touchBlockerView]: 100% transparent full-screen touch interceptor. Swallows all user
 *    touches outside the "停止" button (and forwards taps on the button to Emergency Stop).
 *    Removed synchronously via [WindowManager.removeViewImmediate] around injected gestures.
 * 3. [stopPillTouchView]: 100% transparent compact hit-target window aligned strictly over the
 *    right-hand "停止" button. Stays attached and clickable even mid-swipe / mid-tap whenever
 *    the injected gesture does not intersect the button area, and is only detached when a
 *    gesture actually targets the button's screen region.
 */
object ControlOverlayController {
    private const val IDLE_HIDE_MS = 90_000L
    private const val SCREENSHOT_HIDE_SETTLE_MS = 150L
    private const val GESTURE_PRE_SETTLE_MS = 80L
    private const val GESTURE_POST_SETTLE_MS = 25L
    private const val ACTION_PRIORITY_MS = 2_500L
    private const val LOCK_HINT_FLASH_MS = 1_800L

    // Pure alpha translucency (35% = 0x59) without backdrop blur.
    private const val COLOR_SHIELD_FILL = "#080A0E17"
    private const val COLOR_SHIELD_STROKE = "#599333EA"
    private const val COLOR_CAPSULE_FILL = "#5912141C"
    private const val COLOR_CAPSULE_STROKE = "#4DFFFFFF"
    private const val COLOR_CAPSULE_STROKE_LOCKED = "#99FBBF24"
    private const val COLOR_DOT_ACTIVE = "#CC4ADE80"
    private const val COLOR_DOT_LOCKED = "#E6FBBF24"
    private const val COLOR_APP_NORMAL = "#F0E9D5FF"
    private const val COLOR_TEXT_NORMAL = "#F5F5F7"
    private const val COLOR_TEXT_LOCKED = "#FDE68A"
    private const val COLOR_SEP = "#80FFFFFF"
    private const val COLOR_STOP_FILL = "#59DC2626"
    private const val COLOR_STOP_STROKE = "#73FECACA"
    private const val COLOR_TEXT_SHADOW = "#B3000000"

    private val mainHandler = Handler(Looper.getMainLooper())

    @Volatile
    private var visualRootView: View? = null
    @Volatile
    private var touchBlockerView: View? = null
    @Volatile
    private var stopPillTouchView: View? = null
    @Volatile
    private var stopPillTouchParams: WindowManager.LayoutParams? = null
    @Volatile
    private var stopPillView: View? = null
    @Volatile
    private var capsuleBackground: GradientDrawable? = null
    @Volatile
    private var liveDotDrawable: GradientDrawable? = null
    @Volatile
    private var appLabelView: TextView? = null
    @Volatile
    private var statusTextView: TextView? = null
    @Volatile
    private var boundService: MassAccessibilityService? = null

    @Volatile
    private var activeSessionId: String = ""
    @Volatile
    private var activeAppLabel: String = ""
    @Volatile
    private var lastActionText: String = ""
    @Volatile
    private var lastActionTimestampMs: Long = 0L
    @Volatile
    private var latestRunStatusText: String = ""

    // Accessed only on main thread.
    private var passThroughDepth: Int = 0
    private var stopPillPassThroughDepth: Int = 0
    private var hiddenForScreenshotDepth: Int = 0
    private var suspendedForDialogDepth: Int = 0
    private var lastTouchHintAtMs: Long = 0L
    private var lockHintActive: Boolean = false
    private var downInStopPill: Boolean = false
    private var stopTriggeredForActiveOverlay: Boolean = false
    private var cachedNavBottomInset: Int = 0
    private var capsuleStrokeWidthPx: Int = 2

    private val idleHideRunnable = Runnable {
        removeAllOverlaysOnMain()
    }

    private val restoreLockHintRunnable = Runnable {
        lockHintActive = false
        refreshLabelsOnMain()
    }

    fun currentSessionId(): String = activeSessionId

    fun showActive(
        service: MassAccessibilityService,
        sessionId: String,
        appLabel: String,
        actionSummary: String = ""
    ) {
        activeSessionId = sessionId
        if (appLabel.isNotBlank()) {
            activeAppLabel = appLabel.trim()
        }
        if (actionSummary.isNotBlank()) {
            lastActionText = actionSummary.trim()
            lastActionTimestampMs = System.currentTimeMillis()
        }
        mainHandler.post {
            mainHandler.removeCallbacks(idleHideRunnable)
            stopTriggeredForActiveOverlay = false
            if (visualRootView == null || boundService !== service) {
                removeAllOverlaysOnMain()
                attachVisualOverlayOnMain(service)
            } else {
                refreshLabelsOnMain()
            }
            applyOverlayStateOnMain()
            mainHandler.postDelayed(idleHideRunnable, IDLE_HIDE_MS)
        }
    }

    /**
     * Pushes the latest Run session status (from SSE / UI polling in SessionChatScreen)
     * into the single-row status capsule while the control overlay is active.
     */
    fun updateRunStatus(sessionId: String, statusText: String) {
        val clean = statusText.trim()
        if (clean.isEmpty()) return
        if (activeSessionId.isNotBlank() && sessionId.isNotBlank() && activeSessionId != sessionId) {
            return
        }
        latestRunStatusText = clean
        mainHandler.post {
            if (visualRootView != null) {
                refreshLabelsOnMain()
                // Keep the watchdog alive while the Run is actively streaming updates.
                mainHandler.removeCallbacks(idleHideRunnable)
                mainHandler.postDelayed(idleHideRunnable, IDLE_HIDE_MS)
            }
        }
    }

    fun hide() {
        mainHandler.post {
            mainHandler.removeCallbacks(idleHideRunnable)
            mainHandler.removeCallbacks(restoreLockHintRunnable)
            lockHintActive = false
            removeAllOverlaysOnMain()
            lastActionText = ""
            lastActionTimestampMs = 0L
            latestRunStatusText = ""
            activeAppLabel = ""
        }
    }

    /**
     * Synchronously removes the invisible touch-blocker window while an injected
     * AccessibilityService gesture executes, keeping the visual overlay rock-steady
     * (zero flicker) and keeping the "停止" button clickable unless [gestureBounds]
     * overlaps the button area. Waits [GESTURE_PRE_SETTLE_MS] before injecting and
     * [GESTURE_POST_SETTLE_MS] after completion before re-locking.
     */
    suspend fun <T> withPassThroughForGesture(
        gestureBounds: RectF? = null,
        block: suspend () -> T
    ): T {
        val (detachedAny, detachedStopPill) = withContext(Dispatchers.Main) {
            val svc = boundService
            val overlapsPill = svc == null || gestureOverlapsStopPillOnMain(svc, gestureBounds)
            passThroughDepth += 1
            if (overlapsPill) {
                stopPillPassThroughDepth += 1
            }
            val hadTouchWindow = touchBlockerView != null || (overlapsPill && stopPillTouchView != null)
            applyOverlayStateOnMain()
            hadTouchWindow to overlapsPill
        }
        if (detachedAny) {
            delay(GESTURE_PRE_SETTLE_MS)
        }
        return try {
            block()
        } finally {
            if (detachedAny) {
                withContext(NonCancellable) {
                    delay(GESTURE_POST_SETTLE_MS)
                }
            }
            withContext(Dispatchers.Main + NonCancellable) {
                passThroughDepth = (passThroughDepth - 1).coerceAtLeast(0)
                if (detachedStopPill) {
                    stopPillPassThroughDepth = (stopPillPassThroughDepth - 1).coerceAtLeast(0)
                }
                applyOverlayStateOnMain()
            }
        }
    }

    /**
     * Temporarily hides the visual overlay (View.GONE) and detaches touch windows before
     * taking a screenshot so neither contaminates the vision model image.
     */
    suspend fun <T> withHiddenForScreenshot(block: suspend () -> T): T {
        val hadVisual = withContext(Dispatchers.Main) {
            hiddenForScreenshotDepth += 1
            val active = visualRootView != null
            applyOverlayStateOnMain()
            active
        }
        if (hadVisual) {
            delay(SCREENSHOT_HIDE_SETTLE_MS)
        }
        return try {
            block()
        } finally {
            withContext(Dispatchers.Main + NonCancellable) {
                hiddenForScreenshotDepth = (hiddenForScreenshotDepth - 1).coerceAtLeast(0)
                applyOverlayStateOnMain()
            }
        }
    }

    /**
     * Temporarily hides the visual overlay and detaches touch windows while an
     * interactive authorization prompt is shown (e.g., switching to another app).
     */
    suspend fun <T> withSuspendedForDialog(block: suspend () -> T): T {
        withContext(Dispatchers.Main) {
            suspendedForDialogDepth += 1
            applyOverlayStateOnMain()
        }
        return try {
            block()
        } finally {
            withContext(Dispatchers.Main + NonCancellable) {
                suspendedForDialogDepth = (suspendedForDialogDepth - 1).coerceAtLeast(0)
                applyOverlayStateOnMain()
            }
        }
    }

    private fun applyOverlayStateOnMain() {
        val visual = visualRootView
        val svc = boundService
        if (visual == null || svc == null) {
            removeTouchBlockerOnMain()
            removeStopPillTouchOnMain()
            return
        }

        val shouldHideVisual = hiddenForScreenshotDepth > 0 || suspendedForDialogDepth > 0
        val desiredVisibility = if (shouldHideVisual) View.GONE else View.VISIBLE
        if (visual.visibility != desiredVisibility) {
            visual.visibility = desiredVisibility
        }

        val shouldBlockFullScreen = !shouldHideVisual && passThroughDepth == 0
        val shouldKeepStopPillTouchable = !shouldHideVisual && stopPillPassThroughDepth == 0

        if (shouldBlockFullScreen) {
            ensureTouchBlockerAttachedOnMain(svc)
        } else {
            removeTouchBlockerOnMain()
        }

        if (shouldKeepStopPillTouchable) {
            ensureStopPillTouchAttachedOnMain(svc)
        } else {
            removeStopPillTouchOnMain()
        }
    }

    private fun refreshLabelsOnMain() {
        if (lockHintActive) {
            capsuleBackground?.setStroke(capsuleStrokeWidthPx, Color.parseColor(COLOR_CAPSULE_STROKE_LOCKED))
            liveDotDrawable?.setColor(Color.parseColor(COLOR_DOT_LOCKED))
            appLabelView?.apply {
                text = "已锁定"
                setTextColor(Color.parseColor(COLOR_TEXT_LOCKED))
            }
            statusTextView?.apply {
                text = "控机中，请点右侧「停止」"
                setTextColor(Color.parseColor(COLOR_TEXT_LOCKED))
            }
            return
        }

        capsuleBackground?.setStroke(capsuleStrokeWidthPx, Color.parseColor(COLOR_CAPSULE_STROKE))
        liveDotDrawable?.setColor(Color.parseColor(COLOR_DOT_ACTIVE))

        val app = activeAppLabel.take(10).ifBlank { "MASS" }
        appLabelView?.apply {
            text = app
            setTextColor(Color.parseColor(COLOR_APP_NORMAL))
        }

        val now = System.currentTimeMillis()
        val actionFresh = lastActionText.isNotBlank() && (now - lastActionTimestampMs) <= ACTION_PRIORITY_MS
        val runText = latestRunStatusText
        val displayStatus = when {
            actionFresh && (runText.isBlank() || runText.startsWith("正在执行")) -> lastActionText
            runText.isNotBlank() -> runText
            lastActionText.isNotBlank() -> lastActionText
            else -> "控机运行中…"
        }
        statusTextView?.apply {
            text = displayStatus
            setTextColor(Color.parseColor(COLOR_TEXT_NORMAL))
        }
    }

    private fun resolveNavigationBarBottomInset(service: MassAccessibilityService, wm: WindowManager): Int {
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.R) {
            val inset = runCatching {
                wm.currentWindowMetrics.windowInsets
                    .getInsetsIgnoringVisibility(WindowInsets.Type.navigationBars())
                    .bottom
            }.getOrDefault(0)
            if (inset > 0) return inset
        }
        val resId = service.resources.getIdentifier("navigation_bar_height", "dimen", "android")
        return if (resId > 0) runCatching { service.resources.getDimensionPixelSize(resId) }.getOrDefault(0) else 0
    }

    private fun attachVisualOverlayOnMain(service: MassAccessibilityService) {
        val wm = service.getSystemService(Context.WINDOW_SERVICE) as WindowManager
        val dm = service.resources.displayMetrics
        fun dp(v: Float): Int = TypedValue.applyDimension(TypedValue.COMPLEX_UNIT_DIP, v, dm).roundToInt()
        fun dp(v: Int): Int = dp(v.toFloat())

        val navBottomInset = resolveNavigationBarBottomInset(service, wm)
        cachedNavBottomInset = navBottomInset
        capsuleStrokeWidthPx = dp(1f).coerceAtLeast(1)

        // Visual-only full-screen edge indicator (ALWAYS FLAG_NOT_TOUCHABLE, no blur, no bottom scrim).
        val shield = FrameLayout(service).apply {
            background = GradientDrawable().apply {
                shape = GradientDrawable.RECTANGLE
                setColor(Color.parseColor(COLOR_SHIELD_FILL))
                setStroke(dp(1.5f).coerceAtLeast(1), Color.parseColor(COLOR_SHIELD_STROKE))
            }
        }

        // Single-row compact translucent floating capsule at bottom-center.
        val pillBg = GradientDrawable().apply {
            shape = GradientDrawable.RECTANGLE
            cornerRadius = dp(999).toFloat()
            setColor(Color.parseColor(COLOR_CAPSULE_FILL))
            setStroke(capsuleStrokeWidthPx, Color.parseColor(COLOR_CAPSULE_STROKE))
        }
        val capsule = LinearLayout(service).apply {
            orientation = LinearLayout.HORIZONTAL
            gravity = Gravity.CENTER_VERTICAL
            minimumHeight = dp(42)
            setPadding(dp(12), dp(5), dp(5), dp(5))
            background = pillBg
            layoutParams = FrameLayout.LayoutParams(
                FrameLayout.LayoutParams.MATCH_PARENT,
                FrameLayout.LayoutParams.WRAP_CONTENT,
                Gravity.BOTTOM or Gravity.CENTER_HORIZONTAL
            ).apply {
                marginStart = dp(16)
                marginEnd = dp(16)
                bottomMargin = navBottomInset + dp(10)
            }
        }

        val dotDrawable = GradientDrawable().apply {
            shape = GradientDrawable.OVAL
            setColor(Color.parseColor(COLOR_DOT_ACTIVE))
        }
        val liveDot = View(service).apply {
            background = dotDrawable
            layoutParams = LinearLayout.LayoutParams(dp(6), dp(6)).apply {
                marginEnd = dp(7)
            }
        }
        capsule.addView(liveDot)

        val shadowColor = Color.parseColor(COLOR_TEXT_SHADOW)

        val appTv = TextView(service).apply {
            setTextColor(Color.parseColor(COLOR_APP_NORMAL))
            setTextSize(TypedValue.COMPLEX_UNIT_SP, 12f)
            setTypeface(Typeface.DEFAULT, Typeface.BOLD)
            setShadowLayer(2.5f, 0f, 1f, shadowColor)
            maxLines = 1
            ellipsize = TextUtils.TruncateAt.END
            maxWidth = dp(92)
            layoutParams = LinearLayout.LayoutParams(
                LinearLayout.LayoutParams.WRAP_CONTENT,
                LinearLayout.LayoutParams.WRAP_CONTENT
            )
        }
        capsule.addView(appTv)

        val sepTv = TextView(service).apply {
            text = "·"
            setTextColor(Color.parseColor(COLOR_SEP))
            setTextSize(TypedValue.COMPLEX_UNIT_SP, 12f)
            setShadowLayer(2f, 0f, 1f, shadowColor)
            maxLines = 1
            layoutParams = LinearLayout.LayoutParams(
                LinearLayout.LayoutParams.WRAP_CONTENT,
                LinearLayout.LayoutParams.WRAP_CONTENT
            ).apply {
                marginStart = dp(4)
                marginEnd = dp(4)
            }
        }
        capsule.addView(sepTv)

        val statusTv = TextView(service).apply {
            setTextColor(Color.parseColor(COLOR_TEXT_NORMAL))
            setTextSize(TypedValue.COMPLEX_UNIT_SP, 12f)
            setShadowLayer(2.5f, 0f, 1f, shadowColor)
            maxLines = 1
            ellipsize = TextUtils.TruncateAt.END
            layoutParams = LinearLayout.LayoutParams(
                0,
                LinearLayout.LayoutParams.WRAP_CONTENT,
                1f
            ).apply {
                marginEnd = dp(8)
            }
        }
        capsule.addView(statusTv)

        // Compact translucent red "停止" button aligned on the right end of the single-row capsule.
        val stopPill = LinearLayout(service).apply {
            orientation = LinearLayout.HORIZONTAL
            gravity = Gravity.CENTER
            setPadding(dp(12), dp(6), dp(12), dp(6))
            minimumHeight = dp(32)
            background = GradientDrawable().apply {
                shape = GradientDrawable.RECTANGLE
                cornerRadius = dp(999).toFloat()
                setColor(Color.parseColor(COLOR_STOP_FILL))
                setStroke(dp(1f).coerceAtLeast(1), Color.parseColor(COLOR_STOP_STROKE))
            }
            layoutParams = LinearLayout.LayoutParams(
                LinearLayout.LayoutParams.WRAP_CONTENT,
                LinearLayout.LayoutParams.WRAP_CONTENT
            )
            addOnLayoutChangeListener { _, _, _, _, _, _, _, _, _ ->
                syncStopPillTouchLayoutOnMain(service)
            }
        }

        val stopIcon = View(service).apply {
            background = GradientDrawable().apply {
                shape = GradientDrawable.RECTANGLE
                cornerRadius = dp(1.5f).toFloat()
                setColor(Color.parseColor("#F2FFFFFF"))
            }
            layoutParams = LinearLayout.LayoutParams(dp(7), dp(7)).apply {
                marginEnd = dp(5)
            }
        }
        stopPill.addView(stopIcon)

        val stopLabel = TextView(service).apply {
            text = "停止"
            setTextColor(Color.parseColor("#F5FFFFFF"))
            setTextSize(TypedValue.COMPLEX_UNIT_SP, 12f)
            setTypeface(Typeface.DEFAULT, Typeface.BOLD)
            setShadowLayer(2f, 0f, 1f, shadowColor)
            maxLines = 1
        }
        stopPill.addView(stopLabel)
        capsule.addView(stopPill)

        shield.addView(capsule)

        val shouldHide = hiddenForScreenshotDepth > 0 || suspendedForDialogDepth > 0
        val params = WindowManager.LayoutParams(
            WindowManager.LayoutParams.MATCH_PARENT,
            WindowManager.LayoutParams.MATCH_PARENT,
            WindowManager.LayoutParams.TYPE_ACCESSIBILITY_OVERLAY,
            WindowManager.LayoutParams.FLAG_NOT_FOCUSABLE or
                WindowManager.LayoutParams.FLAG_NOT_TOUCHABLE or
                WindowManager.LayoutParams.FLAG_LAYOUT_IN_SCREEN or
                WindowManager.LayoutParams.FLAG_KEEP_SCREEN_ON,
            PixelFormat.TRANSLUCENT
        ).apply {
            gravity = Gravity.TOP or Gravity.START
            if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.P) {
                layoutInDisplayCutoutMode =
                    WindowManager.LayoutParams.LAYOUT_IN_DISPLAY_CUTOUT_MODE_SHORT_EDGES
            }
        }
        shield.visibility = if (shouldHide) View.GONE else View.VISIBLE

        val added = runCatching {
            wm.addView(shield, params)
            true
        }.getOrDefault(false)
        if (added) {
            visualRootView = shield
            stopPillView = stopPill
            capsuleBackground = pillBg
            liveDotDrawable = dotDrawable
            appLabelView = appTv
            statusTextView = statusTv
            boundService = service
            refreshLabelsOnMain()
        }
    }

    private fun computeStopPillHitRect(service: MassAccessibilityService, extraDp: Float): RectF {
        val dm = service.resources.displayMetrics
        val pad = TypedValue.applyDimension(TypedValue.COMPLEX_UNIT_DIP, extraDp, dm)
        val pill = stopPillView
        if (pill != null && pill.width > 0 && pill.height > 0) {
            val loc = IntArray(2)
            pill.getLocationOnScreen(loc)
            return RectF(
                loc[0] - pad,
                loc[1] - pad,
                loc[0] + pill.width + pad,
                loc[1] + pill.height + pad
            )
        }
        // Fallback region before first layout pass: bottom-right end of the single-row capsule.
        val (sw, sh, _) = service.getScreenMetrics()
        val endMargin = TypedValue.applyDimension(TypedValue.COMPLEX_UNIT_DIP, 21f, dm)
        val bottomMargin = cachedNavBottomInset + TypedValue.applyDimension(TypedValue.COMPLEX_UNIT_DIP, 15f, dm)
        val estW = TypedValue.applyDimension(TypedValue.COMPLEX_UNIT_DIP, 72f, dm)
        val estH = TypedValue.applyDimension(TypedValue.COMPLEX_UNIT_DIP, 36f, dm)
        val right = (sw - endMargin).coerceAtLeast(estW)
        val bottom = (sh - bottomMargin).coerceAtLeast(estH)
        return RectF(
            (right - estW - pad).coerceAtLeast(0f),
            (bottom - estH - pad).coerceAtLeast(0f),
            (right + pad).coerceAtMost(sw.toFloat()),
            (bottom + pad).coerceAtMost(sh.toFloat())
        )
    }

    private fun isPointInStopPill(service: MassAccessibilityService, rawX: Float, rawY: Float): Boolean {
        val rect = computeStopPillHitRect(service, extraDp = 10f)
        return rect.contains(rawX, rawY)
    }

    private fun gestureOverlapsStopPillOnMain(
        service: MassAccessibilityService,
        gestureBounds: RectF?
    ): Boolean {
        if (gestureBounds == null) return true
        val pillZone = computeStopPillHitRect(service, extraDp = 20f)
        return RectF.intersects(pillZone, gestureBounds)
    }

    @SuppressLint("ClickableViewAccessibility")
    private fun ensureTouchBlockerAttachedOnMain(service: MassAccessibilityService) {
        if (touchBlockerView != null) return
        val wm = service.getSystemService(Context.WINDOW_SERVICE) as WindowManager

        val blocker = View(service).apply {
            setBackgroundColor(Color.TRANSPARENT)
            isClickable = true
            isFocusable = false
            setOnTouchListener { _, event ->
                when (event.actionMasked) {
                    MotionEvent.ACTION_DOWN -> {
                        if (isPointInStopPill(service, event.rawX, event.rawY)) {
                            downInStopPill = true
                            stopPillView?.alpha = 0.65f
                        } else {
                            downInStopPill = false
                            val now = System.currentTimeMillis()
                            if (now - lastTouchHintAtMs >= LOCK_HINT_FLASH_MS) {
                                lastTouchHintAtMs = now
                                lockHintActive = true
                                refreshLabelsOnMain()
                                mainHandler.removeCallbacks(restoreLockHintRunnable)
                                mainHandler.postDelayed(restoreLockHintRunnable, LOCK_HINT_FLASH_MS)
                            }
                        }
                    }
                    MotionEvent.ACTION_MOVE -> {
                        if (downInStopPill) {
                            stopPillView?.alpha =
                                if (isPointInStopPill(service, event.rawX, event.rawY)) 0.65f else 1.0f
                        }
                    }
                    MotionEvent.ACTION_UP -> {
                        stopPillView?.alpha = 1.0f
                        val hit = downInStopPill && isPointInStopPill(service, event.rawX, event.rawY)
                        downInStopPill = false
                        if (hit) {
                            onEmergencyStopTapped(service)
                        }
                    }
                    MotionEvent.ACTION_CANCEL -> {
                        stopPillView?.alpha = 1.0f
                        downInStopPill = false
                    }
                }
                true
            }
        }

        val params = WindowManager.LayoutParams(
            WindowManager.LayoutParams.MATCH_PARENT,
            WindowManager.LayoutParams.MATCH_PARENT,
            WindowManager.LayoutParams.TYPE_ACCESSIBILITY_OVERLAY,
            WindowManager.LayoutParams.FLAG_NOT_FOCUSABLE or
                WindowManager.LayoutParams.FLAG_LAYOUT_IN_SCREEN,
            PixelFormat.TRANSLUCENT
        ).apply {
            gravity = Gravity.TOP or Gravity.START
            if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.P) {
                layoutInDisplayCutoutMode =
                    WindowManager.LayoutParams.LAYOUT_IN_DISPLAY_CUTOUT_MODE_SHORT_EDGES
            }
        }

        val added = runCatching {
            wm.addView(blocker, params)
            true
        }.getOrDefault(false)
        if (added) {
            touchBlockerView = blocker
        }
    }

    /**
     * Attaches a compact transparent hit-target window aligned strictly over the right-hand
     * "停止" button so Emergency Stop remains immediately clickable even while
     * [touchBlockerView] is detached during a tap/swipe elsewhere on the screen.
     */
    @SuppressLint("ClickableViewAccessibility")
    private fun ensureStopPillTouchAttachedOnMain(service: MassAccessibilityService) {
        if (stopPillTouchView != null) {
            syncStopPillTouchLayoutOnMain(service)
            return
        }
        val wm = service.getSystemService(Context.WINDOW_SERVICE) as WindowManager
        val hitRect = computeStopPillHitRect(service, extraDp = 10f)

        var pillTouchActive = false
        val hitTarget = View(service).apply {
            setBackgroundColor(Color.TRANSPARENT)
            isClickable = true
            isFocusable = false
            setOnTouchListener { _, event ->
                when (event.actionMasked) {
                    MotionEvent.ACTION_DOWN -> {
                        pillTouchActive = true
                        stopPillView?.alpha = 0.65f
                    }
                    MotionEvent.ACTION_UP -> {
                        stopPillView?.alpha = 1.0f
                        val shouldStop = pillTouchActive
                        pillTouchActive = false
                        if (shouldStop) {
                            onEmergencyStopTapped(service)
                        }
                    }
                    MotionEvent.ACTION_CANCEL -> {
                        stopPillView?.alpha = 1.0f
                        pillTouchActive = false
                    }
                }
                true
            }
        }

        val params = WindowManager.LayoutParams(
            hitRect.width().roundToInt().coerceAtLeast(1),
            hitRect.height().roundToInt().coerceAtLeast(1),
            WindowManager.LayoutParams.TYPE_ACCESSIBILITY_OVERLAY,
            WindowManager.LayoutParams.FLAG_NOT_FOCUSABLE or
                WindowManager.LayoutParams.FLAG_NOT_TOUCH_MODAL or
                WindowManager.LayoutParams.FLAG_LAYOUT_IN_SCREEN,
            PixelFormat.TRANSLUCENT
        ).apply {
            gravity = Gravity.TOP or Gravity.START
            x = hitRect.left.roundToInt().coerceAtLeast(0)
            y = hitRect.top.roundToInt().coerceAtLeast(0)
            if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.P) {
                layoutInDisplayCutoutMode =
                    WindowManager.LayoutParams.LAYOUT_IN_DISPLAY_CUTOUT_MODE_SHORT_EDGES
            }
        }

        val added = runCatching {
            wm.addView(hitTarget, params)
            true
        }.getOrDefault(false)
        if (added) {
            stopPillTouchView = hitTarget
            stopPillTouchParams = params
        }
    }

    private fun syncStopPillTouchLayoutOnMain(service: MassAccessibilityService) {
        val hitTarget = stopPillTouchView ?: return
        val params = stopPillTouchParams ?: return
        val rect = computeStopPillHitRect(service, extraDp = 10f)
        val nextX = rect.left.roundToInt().coerceAtLeast(0)
        val nextY = rect.top.roundToInt().coerceAtLeast(0)
        val nextW = rect.width().roundToInt().coerceAtLeast(1)
        val nextH = rect.height().roundToInt().coerceAtLeast(1)
        if (params.x == nextX && params.y == nextY && params.width == nextW && params.height == nextH) {
            return
        }
        params.x = nextX
        params.y = nextY
        params.width = nextW
        params.height = nextH
        val wm = service.getSystemService(Context.WINDOW_SERVICE) as WindowManager
        runCatching { wm.updateViewLayout(hitTarget, params) }
    }

    private fun removeTouchBlockerOnMain() {
        val blocker = touchBlockerView ?: return
        touchBlockerView = null
        downInStopPill = false
        stopPillView?.alpha = 1.0f
        val svc = boundService ?: return
        val wm = svc.getSystemService(Context.WINDOW_SERVICE) as WindowManager
        runCatching { wm.removeViewImmediate(blocker) }
    }

    private fun removeStopPillTouchOnMain() {
        val hitTarget = stopPillTouchView ?: return
        stopPillTouchView = null
        stopPillTouchParams = null
        stopPillView?.alpha = 1.0f
        val svc = boundService ?: return
        val wm = svc.getSystemService(Context.WINDOW_SERVICE) as WindowManager
        runCatching { wm.removeViewImmediate(hitTarget) }
    }

    private fun onEmergencyStopTapped(service: MassAccessibilityService) {
        if (stopTriggeredForActiveOverlay) return
        stopTriggeredForActiveOverlay = true
        val sid = activeSessionId
        mainHandler.removeCallbacks(idleHideRunnable)
        mainHandler.removeCallbacks(restoreLockHintRunnable)
        lockHintActive = false
        removeAllOverlaysOnMain()
        DeviceControlAuthorizer.triggerEmergencyStop(sid)
        runCatching {
            Toast.makeText(service, "MASS 已停止控机：已中止任务并清空授权", Toast.LENGTH_SHORT).show()
        }
    }

    private fun removeAllOverlaysOnMain() {
        removeTouchBlockerOnMain()
        removeStopPillTouchOnMain()
        val v = visualRootView
        val svc = boundService
        visualRootView = null
        stopPillView = null
        capsuleBackground = null
        liveDotDrawable = null
        appLabelView = null
        statusTextView = null
        boundService = null
        if (v != null && svc != null) {
            val wm = svc.getSystemService(Context.WINDOW_SERVICE) as WindowManager
            runCatching { wm.removeViewImmediate(v) }
        }
    }
}
