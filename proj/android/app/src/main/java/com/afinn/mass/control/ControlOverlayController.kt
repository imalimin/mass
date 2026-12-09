package com.afinn.mass.control

import android.annotation.SuppressLint
import android.content.Context
import android.graphics.Color
import android.graphics.PixelFormat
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

/**
 * Displays a full-screen transparent TYPE_ACCESSIBILITY_OVERLAY shield while MASS is
 * actively controlling another app:
 * - Locks out accidental user touch input across the entire screen (temporarily
 *   toggling FLAG_NOT_TOUCHABLE around injected accessibility gestures).
 * - Shows the latest Run session status near the bottom edge.
 * - Anchors a centered Emergency Stop pill at the bottom edge that immediately
 *   unlocks the screen, revokes all in-memory grants, and cancels the active Run.
 * - Carries FLAG_KEEP_SCREEN_ON with an inactivity watchdog so the phone never
 *   stays permanently locked if a Run terminates unexpectedly.
 */
object ControlOverlayController {
    private const val IDLE_HIDE_MS = 90_000L
    private const val SCREENSHOT_HIDE_SETTLE_MS = 150L
    private const val GESTURE_PASSTHROUGH_SETTLE_MS = 28L
    private const val ACTION_PRIORITY_MS = 2_500L
    private const val LOCK_HINT_FLASH_MS = 2_000L

    private val mainHandler = Handler(Looper.getMainLooper())

    @Volatile
    private var rootView: View? = null
    @Volatile
    private var rootParams: WindowManager.LayoutParams? = null
    @Volatile
    private var headerTextView: TextView? = null
    @Volatile
    private var lockHintView: TextView? = null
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

    // Accessed on main thread to coordinate visibility & touchability across screenshots,
    // injected accessibility gestures, and authorization prompts.
    private var passThroughDepth: Int = 0
    private var hiddenForScreenshotDepth: Int = 0
    private var suspendedForDialogDepth: Int = 0
    private var lastTouchHintAtMs: Long = 0L

    private val idleHideRunnable = Runnable {
        removeOverlayOnMain()
    }

    private val restoreLockHintRunnable = Runnable {
        lockHintView?.apply {
            text = "触控已锁定"
            setTextColor(Color.parseColor("#A5A5B2"))
        }
    }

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
            if (rootView == null || boundService !== service) {
                removeOverlayOnMain()
                attachOverlayOnMain(service)
            } else {
                refreshLabelsOnMain()
                applyOverlayWindowStateOnMain()
            }
            mainHandler.postDelayed(idleHideRunnable, IDLE_HIDE_MS)
        }
    }

    /**
     * Pushes the latest Run session status (from SSE / UI polling in SessionChatScreen)
     * into the bottom status bar while the control shield is active.
     */
    fun updateRunStatus(sessionId: String, statusText: String) {
        val clean = statusText.trim()
        if (clean.isEmpty()) return
        if (activeSessionId.isNotBlank() && sessionId.isNotBlank() && activeSessionId != sessionId) {
            return
        }
        latestRunStatusText = clean
        mainHandler.post {
            if (rootView != null) {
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
            removeOverlayOnMain()
            lastActionText = ""
            lastActionTimestampMs = 0L
            latestRunStatusText = ""
            activeAppLabel = ""
        }
    }

    /**
     * Temporarily makes the full-screen shield touch-pass-through (without hiding it)
     * so AccessibilityService.dispatchGesture() touches reach the underlying app cleanly
     * without visual flicker or hitting the shield / stop pill.
     */
    suspend fun <T> withPassThroughForGesture(block: suspend () -> T): T {
        val hadOverlay = withContext(Dispatchers.Main) {
            passThroughDepth += 1
            val active = rootView != null
            if (active) {
                applyOverlayWindowStateOnMain()
            }
            active
        }
        if (hadOverlay) {
            delay(GESTURE_PASSTHROUGH_SETTLE_MS)
        }
        return try {
            block()
        } finally {
            withContext(Dispatchers.Main + NonCancellable) {
                passThroughDepth = (passThroughDepth - 1).coerceAtLeast(0)
                if (rootView != null) {
                    applyOverlayWindowStateOnMain()
                }
            }
        }
    }

    /**
     * Temporarily hides the overlay before taking a screenshot so neither the border,
     * status bar, nor Emergency Stop pill contaminates the vision model image.
     */
    suspend fun <T> withHiddenForScreenshot(block: suspend () -> T): T {
        val hadOverlay = withContext(Dispatchers.Main) {
            hiddenForScreenshotDepth += 1
            val active = rootView != null
            if (active) {
                applyOverlayWindowStateOnMain()
            }
            active
        }
        if (hadOverlay) {
            delay(SCREENSHOT_HIDE_SETTLE_MS)
        }
        return try {
            block()
        } finally {
            withContext(Dispatchers.Main + NonCancellable) {
                hiddenForScreenshotDepth = (hiddenForScreenshotDepth - 1).coerceAtLeast(0)
                if (rootView != null) {
                    applyOverlayWindowStateOnMain()
                }
            }
        }
    }

    /**
     * Temporarily hides & unlocks the shield while an interactive authorization prompt
     * is shown (e.g., switching from one target app to another).
     */
    suspend fun <T> withSuspendedForDialog(block: suspend () -> T): T {
        withContext(Dispatchers.Main) {
            suspendedForDialogDepth += 1
            if (rootView != null) {
                applyOverlayWindowStateOnMain()
            }
        }
        return try {
            block()
        } finally {
            withContext(Dispatchers.Main + NonCancellable) {
                suspendedForDialogDepth = (suspendedForDialogDepth - 1).coerceAtLeast(0)
                if (rootView != null) {
                    applyOverlayWindowStateOnMain()
                }
            }
        }
    }

    private fun computeBaseFlags(): Int {
        return WindowManager.LayoutParams.FLAG_NOT_FOCUSABLE or
            WindowManager.LayoutParams.FLAG_LAYOUT_IN_SCREEN or
            WindowManager.LayoutParams.FLAG_KEEP_SCREEN_ON
    }

    private fun applyOverlayWindowStateOnMain() {
        val view = rootView ?: return
        val params = rootParams ?: return
        val svc = boundService ?: return

        val shouldHide = hiddenForScreenshotDepth > 0 || suspendedForDialogDepth > 0
        val shouldPassThrough = shouldHide || passThroughDepth > 0

        val desiredVisibility = if (shouldHide) View.INVISIBLE else View.VISIBLE
        if (view.visibility != desiredVisibility) {
            view.visibility = desiredVisibility
        }

        val desiredFlags = if (shouldPassThrough) {
            computeBaseFlags() or WindowManager.LayoutParams.FLAG_NOT_TOUCHABLE
        } else {
            computeBaseFlags()
        }
        if (params.flags != desiredFlags) {
            params.flags = desiredFlags
            val wm = svc.getSystemService(Context.WINDOW_SERVICE) as WindowManager
            runCatching { wm.updateViewLayout(view, params) }
        }
    }

    private fun refreshLabelsOnMain() {
        val app = activeAppLabel.take(12)
        headerTextView?.text = if (app.isNotBlank()) "MASS 控机中 · $app" else "MASS 控机中"

        val now = System.currentTimeMillis()
        val actionFresh = lastActionText.isNotBlank() && (now - lastActionTimestampMs) <= ACTION_PRIORITY_MS
        val runText = latestRunStatusText
        val displayStatus = when {
            actionFresh && (runText.isBlank() || runText.startsWith("正在执行")) -> lastActionText
            runText.isNotBlank() -> runText
            lastActionText.isNotBlank() -> lastActionText
            else -> "正在运行当前任务…"
        }
        statusTextView?.text = displayStatus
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

    @SuppressLint("ClickableViewAccessibility")
    private fun attachOverlayOnMain(service: MassAccessibilityService) {
        val wm = service.getSystemService(Context.WINDOW_SERVICE) as WindowManager
        val dm = service.resources.displayMetrics
        fun dp(v: Int): Int = TypedValue.applyDimension(TypedValue.COMPLEX_UNIT_DIP, v.toFloat(), dm).toInt()

        val navBottomInset = resolveNavigationBarBottomInset(service, wm)

        // Full-screen transparent shield that locks out all user touches except the stop pill.
        val shield = FrameLayout(service).apply {
            background = GradientDrawable().apply {
                shape = GradientDrawable.RECTANGLE
                // Very light transparent veil + crisp accent border signaling active control lock.
                setColor(Color.parseColor("#120A0E17"))
                setStroke(dp(2), Color.parseColor("#8C68217A"))
            }
            isClickable = true
            isFocusable = false
            setOnTouchListener { _, event ->
                if (event.actionMasked == MotionEvent.ACTION_DOWN) {
                    val now = System.currentTimeMillis()
                    if (now - lastTouchHintAtMs >= LOCK_HINT_FLASH_MS) {
                        lastTouchHintAtMs = now
                        lockHintView?.apply {
                            text = "已锁定 · 点「紧急停机」接管"
                            setTextColor(Color.parseColor("#FDE68A"))
                        }
                        mainHandler.removeCallbacks(restoreLockHintRunnable)
                        mainHandler.postDelayed(restoreLockHintRunnable, LOCK_HINT_FLASH_MS)
                    }
                }
                true
            }
        }

        // Bottom dock with soft translucent gradient so status & stop pill remain legible over any app.
        val bottomDock = LinearLayout(service).apply {
            orientation = LinearLayout.VERTICAL
            gravity = Gravity.CENTER_HORIZONTAL
            background = GradientDrawable(
                GradientDrawable.Orientation.TOP_BOTTOM,
                intArrayOf(
                    Color.parseColor("#000D0E14"),
                    Color.parseColor("#B80D0E14"),
                    Color.parseColor("#E60D0E14")
                )
            )
            setPadding(dp(16), dp(26), dp(16), navBottomInset + dp(8))
            layoutParams = FrameLayout.LayoutParams(
                FrameLayout.LayoutParams.MATCH_PARENT,
                FrameLayout.LayoutParams.WRAP_CONTENT,
                Gravity.BOTTOM or Gravity.CENTER_HORIZONTAL
            )
        }

        // Latest Run status card sitting directly above the centered Emergency Stop pill.
        val statusCard = LinearLayout(service).apply {
            orientation = LinearLayout.VERTICAL
            setPadding(dp(13), dp(9), dp(13), dp(9))
            background = GradientDrawable().apply {
                shape = GradientDrawable.RECTANGLE
                cornerRadius = dp(14).toFloat()
                setColor(Color.parseColor("#D9181920"))
                setStroke(dp(1), Color.parseColor("#5968217A"))
            }
            elevation = dp(4).toFloat()
            layoutParams = LinearLayout.LayoutParams(
                LinearLayout.LayoutParams.MATCH_PARENT,
                LinearLayout.LayoutParams.WRAP_CONTENT
            ).apply {
                bottomMargin = dp(10)
            }
        }

        val headerRow = LinearLayout(service).apply {
            orientation = LinearLayout.HORIZONTAL
            gravity = Gravity.CENTER_VERTICAL
            layoutParams = LinearLayout.LayoutParams(
                LinearLayout.LayoutParams.MATCH_PARENT,
                LinearLayout.LayoutParams.WRAP_CONTENT
            )
        }

        val liveDot = View(service).apply {
            background = GradientDrawable().apply {
                shape = GradientDrawable.OVAL
                setColor(Color.parseColor("#A5D2AF"))
            }
            layoutParams = LinearLayout.LayoutParams(dp(7), dp(7)).apply {
                marginEnd = dp(6)
            }
        }
        headerRow.addView(liveDot)

        val headerTv = TextView(service).apply {
            setTextColor(Color.parseColor("#DFB8F3"))
            setTextSize(TypedValue.COMPLEX_UNIT_SP, 11.5f)
            setTypeface(Typeface.DEFAULT, Typeface.BOLD)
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
        headerRow.addView(headerTv)

        val lockTv = TextView(service).apply {
            text = "触控已锁定"
            setTextColor(Color.parseColor("#A5A5B2"))
            setTextSize(TypedValue.COMPLEX_UNIT_SP, 10.5f)
            maxLines = 1
            ellipsize = TextUtils.TruncateAt.END
        }
        headerRow.addView(lockTv)
        statusCard.addView(headerRow)

        val statusTv = TextView(service).apply {
            setTextColor(Color.parseColor("#F5F5F7"))
            setTextSize(TypedValue.COMPLEX_UNIT_SP, 12.5f)
            maxLines = 2
            ellipsize = TextUtils.TruncateAt.END
            layoutParams = LinearLayout.LayoutParams(
                LinearLayout.LayoutParams.MATCH_PARENT,
                LinearLayout.LayoutParams.WRAP_CONTENT
            ).apply {
                topMargin = dp(4)
            }
        }
        statusCard.addView(statusTv)
        bottomDock.addView(statusCard)

        // Centered bottom-edge Emergency Stop pill.
        val stopPill = LinearLayout(service).apply {
            orientation = LinearLayout.HORIZONTAL
            gravity = Gravity.CENTER
            setPadding(dp(22), dp(10), dp(22), dp(10))
            minimumHeight = dp(40)
            background = GradientDrawable().apply {
                shape = GradientDrawable.RECTANGLE
                cornerRadius = dp(999).toFloat()
                setColor(Color.parseColor("#D32F2F"))
                setStroke(dp(1), Color.parseColor("#59FFFFFF"))
            }
            elevation = dp(8).toFloat()
            isClickable = true
            isFocusable = true
            layoutParams = LinearLayout.LayoutParams(
                LinearLayout.LayoutParams.WRAP_CONTENT,
                LinearLayout.LayoutParams.WRAP_CONTENT
            ).apply {
                gravity = Gravity.CENTER_HORIZONTAL
            }
            setOnClickListener {
                onEmergencyStopTapped(service)
            }
        }

        val stopIcon = View(service).apply {
            background = GradientDrawable().apply {
                shape = GradientDrawable.RECTANGLE
                cornerRadius = dp(2).toFloat()
                setColor(Color.WHITE)
            }
            layoutParams = LinearLayout.LayoutParams(dp(9), dp(9)).apply {
                marginEnd = dp(8)
            }
        }
        stopPill.addView(stopIcon)

        val stopLabel = TextView(service).apply {
            text = "紧急停机"
            setTextColor(Color.WHITE)
            setTextSize(TypedValue.COMPLEX_UNIT_SP, 13.5f)
            setTypeface(Typeface.DEFAULT, Typeface.BOLD)
            maxLines = 1
        }
        stopPill.addView(stopLabel)
        bottomDock.addView(stopPill)

        shield.addView(bottomDock)

        val shouldHide = hiddenForScreenshotDepth > 0 || suspendedForDialogDepth > 0
        val shouldPassThrough = shouldHide || passThroughDepth > 0
        val initialFlags = if (shouldPassThrough) {
            computeBaseFlags() or WindowManager.LayoutParams.FLAG_NOT_TOUCHABLE
        } else {
            computeBaseFlags()
        }

        val params = WindowManager.LayoutParams(
            WindowManager.LayoutParams.MATCH_PARENT,
            WindowManager.LayoutParams.MATCH_PARENT,
            WindowManager.LayoutParams.TYPE_ACCESSIBILITY_OVERLAY,
            initialFlags,
            PixelFormat.TRANSLUCENT
        ).apply {
            gravity = Gravity.TOP or Gravity.START
            if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.P) {
                layoutInDisplayCutoutMode =
                    WindowManager.LayoutParams.LAYOUT_IN_DISPLAY_CUTOUT_MODE_SHORT_EDGES
            }
        }
        shield.visibility = if (shouldHide) View.INVISIBLE else View.VISIBLE

        val added = runCatching {
            wm.addView(shield, params)
            true
        }.getOrDefault(false)
        if (added) {
            rootView = shield
            rootParams = params
            headerTextView = headerTv
            lockHintView = lockTv
            statusTextView = statusTv
            boundService = service
            refreshLabelsOnMain()
        }
    }

    private fun onEmergencyStopTapped(service: MassAccessibilityService) {
        val sid = activeSessionId
        mainHandler.removeCallbacks(idleHideRunnable)
        mainHandler.removeCallbacks(restoreLockHintRunnable)
        removeOverlayOnMain()
        DeviceControlAuthorizer.triggerEmergencyStop(sid)
        runCatching {
            Toast.makeText(service, "MASS 已急停：已中止任务并清空授权", Toast.LENGTH_SHORT).show()
        }
    }

    private fun removeOverlayOnMain() {
        val v = rootView
        val svc = boundService
        rootView = null
        rootParams = null
        headerTextView = null
        lockHintView = null
        statusTextView = null
        boundService = null
        if (v != null && svc != null) {
            val wm = svc.getSystemService(Context.WINDOW_SERVICE) as WindowManager
            runCatching { wm.removeViewImmediate(v) }
        }
    }
}
