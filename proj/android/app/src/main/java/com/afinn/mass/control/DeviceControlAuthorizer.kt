package com.afinn.mass.control

import android.content.Context
import android.graphics.Color
import android.graphics.PixelFormat
import android.graphics.Typeface
import android.graphics.drawable.GradientDrawable
import android.os.Handler
import android.os.Looper
import android.text.TextUtils
import android.util.TypedValue
import android.view.Gravity
import android.view.View
import android.view.WindowManager
import android.widget.FrameLayout
import android.widget.LinearLayout
import android.widget.TextView
import kotlinx.coroutines.CompletableDeferred
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.NonCancellable
import kotlinx.coroutines.withContext
import kotlinx.coroutines.delay
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.asStateFlow
import kotlinx.coroutines.sync.Mutex
import kotlinx.coroutines.sync.withLock
import java.util.concurrent.ConcurrentHashMap
import java.util.concurrent.atomic.AtomicReference

enum class AuthDecision {
    ALLOWED_CACHED,
    ALLOW_ONCE,
    ALLOW_SESSION,
    DENY,
    TIMEOUT,
    EMERGENCY_STOPPED
}

object DeviceControlAuthorizer {
    private const val AUTH_TIMEOUT_SECONDS = 60
    private const val OVERLAY_SETTLE_DELAY_MS = 160L
    private const val EMERGENCY_STOP_COOLDOWN_MS = 15_000L
    private const val DEFAULT_SESSION_ID = "default"

    private data class ActiveRunCancelHook(
        val sessionId: String,
        val runId: String,
        val onCancel: () -> Unit
    )

    // Pure in-memory session-scoped target app whitelist (Option A: no disk persistence).
    private val sessionAllowList = ConcurrentHashMap<String, MutableSet<String>>()
    // Tracks emergency-stop expiry timestamp per sessionId (plus "*" for global stop).
    private val emergencyStoppedUntilMs = ConcurrentHashMap<String, Long>()
    // Tracks sessions that performed external app control so MASS auto-returns on Run completion.
    private val controlledSessions = ConcurrentHashMap.newKeySet<String>()
    private val activeUiSessionId = AtomicReference("")
    private val activeRunCancelHook = AtomicReference<ActiveRunCancelHook?>(null)
    private val promptMutex = Mutex()
    private val mainHandler = Handler(Looper.getMainLooper())

    @Volatile
    private var activeOverlayDismiss: (() -> Unit)? = null

    private val _authorizedCount = MutableStateFlow(0)
    val authorizedCount: StateFlow<Int> = _authorizedCount.asStateFlow()

    fun setActiveUiSessionId(sessionId: String) {
        activeUiSessionId.set(sessionId.trim())
    }

    fun setActiveRunCancelHook(sessionId: String, runId: String, onCancel: () -> Unit) {
        val sid = sessionId.trim()
        val rid = runId.trim()
        if (rid.isEmpty()) {
            activeRunCancelHook.set(null)
            return
        }
        val prev = activeRunCancelHook.get()
        if (prev == null || prev.runId != rid) {
            clearEmergencyStop(sid)
        }
        activeRunCancelHook.set(ActiveRunCancelHook(sid, rid, onCancel))
    }

    fun clearActiveRunCancelHook(runId: String) {
        val cur = activeRunCancelHook.get() ?: return
        if (runId.isBlank() || cur.runId == runId) {
            activeRunCancelHook.compareAndSet(cur, null)
        }
    }

    fun clearEmergencyStop(sessionId: String = "") {
        if (sessionId.isBlank()) {
            emergencyStoppedUntilMs.clear()
        } else {
            emergencyStoppedUntilMs.remove(sessionId)
            emergencyStoppedUntilMs.remove("*")
        }
    }

    fun isEmergencyStopped(sessionId: String): Boolean {
        val now = System.currentTimeMillis()
        val globalUntil = emergencyStoppedUntilMs["*"] ?: 0L
        if (globalUntil > now) return true
        val sessUntil = emergencyStoppedUntilMs[sessionId] ?: 0L
        return sessUntil > now
    }

    fun triggerEmergencyStop(sessionId: String = "") {
        val until = System.currentTimeMillis() + EMERGENCY_STOP_COOLDOWN_MS
        emergencyStoppedUntilMs["*"] = until
        if (sessionId.isNotBlank()) {
            emergencyStoppedUntilMs[sessionId] = until
        }
        sessionAllowList.clear()
        DeviceControlServer.clearScreenFrames()
        dismissActiveDialog()
        ControlOverlayController.hide()
        refreshCount()
        val hook = activeRunCancelHook.get()
        if (hook != null) {
            runCatching { hook.onCancel() }
        }
    }

    fun resolveSessionId(headerSessionId: String?): String {
        val fromHeader = headerSessionId?.trim().orEmpty()
        if (fromHeader.isNotEmpty()) return fromHeader
        val fromUi = activeUiSessionId.get().trim()
        if (fromUi.isNotEmpty()) return fromUi
        return DEFAULT_SESSION_ID
    }

    fun isAuthorized(sessionId: String, targetPackage: String): Boolean {
        if (sessionId.isBlank() || targetPackage.isBlank()) return false
        return sessionAllowList[sessionId]?.contains(targetPackage) == true
    }

    fun authorizedEntryCount(): Int {
        var total = 0
        for (pkgs in sessionAllowList.values) {
            total += pkgs.size
        }
        return total
    }

    fun clearSession(sessionId: String) {
        if (sessionId.isBlank()) return
        sessionAllowList.remove(sessionId)
        DeviceControlServer.clearScreenFrames(sessionId)
        refreshCount()
    }

    fun markDeviceControlled(sessionId: String) {
        val key = sessionId.trim().ifBlank { DEFAULT_SESSION_ID }
        controlledSessions.add(key)
    }

    fun consumeDeviceControlled(sessionId: String): Boolean {
        val key = sessionId.trim().ifBlank { DEFAULT_SESSION_ID }
        val removedSpecific = controlledSessions.remove(key)
        val removedDefault = if (key != DEFAULT_SESSION_ID) controlledSessions.remove(DEFAULT_SESSION_ID) else false
        return removedSpecific || removedDefault
    }

    fun clearAll() {
        sessionAllowList.clear()
        DeviceControlServer.clearScreenFrames()
        emergencyStoppedUntilMs.clear()
        controlledSessions.clear()
        dismissActiveDialog()
        ControlOverlayController.hide()
        refreshCount()
    }

    fun dismissActiveDialog() {
        mainHandler.post {
            activeOverlayDismiss?.invoke()
            activeOverlayDismiss = null
        }
    }

    private fun recordSessionGrant(sessionId: String, targetPackage: String) {
        val set = sessionAllowList.computeIfAbsent(sessionId) { ConcurrentHashMap.newKeySet() }
        set.add(targetPackage)
        refreshCount()
    }

    private fun refreshCount() {
        _authorizedCount.value = authorizedEntryCount()
    }

    /**
     * Checks per-session, per-app authorization. If not already whitelisted for
     * (sessionId, targetPackage), displays an interactive TYPE_ACCESSIBILITY_OVERLAY
     * prompt serialized across concurrent requests.
     */
    suspend fun authorize(
        service: MassAccessibilityService,
        headerSessionId: String?,
        targetPackage: String,
        targetAppName: String,
        actionSummary: String
    ): AuthDecision {
        val sessionId = resolveSessionId(headerSessionId)
        val pkg = targetPackage.trim().ifBlank { "unknown.app" }
        val appLabel = targetAppName.trim().ifBlank { AppLauncher.resolveAppLabel(service, pkg) }.ifBlank { pkg }

        if (isEmergencyStopped(sessionId)) {
            return AuthDecision.EMERGENCY_STOPPED
        }

        if (isAuthorized(sessionId, pkg)) {
            return AuthDecision.ALLOWED_CACHED
        }

        return promptMutex.withLock {
            if (isEmergencyStopped(sessionId)) {
                return@withLock AuthDecision.EMERGENCY_STOPPED
            }
            // Re-check inside lock: a preceding queued prompt for the same app may have granted session access.
            if (isAuthorized(sessionId, pkg)) {
                return@withLock AuthDecision.ALLOWED_CACHED
            }

            val decision = ControlOverlayController.withSuspendedForDialog {
                showOverlayPrompt(
                    service = service,
                    sessionId = sessionId,
                    targetPackage = pkg,
                    targetAppName = appLabel,
                    actionSummary = actionSummary
                )
            }

            when (decision) {
                AuthDecision.ALLOW_SESSION -> {
                    recordSessionGrant(sessionId, pkg)
                    delay(OVERLAY_SETTLE_DELAY_MS)
                }
                AuthDecision.ALLOW_ONCE -> {
                    delay(OVERLAY_SETTLE_DELAY_MS)
                }
                else -> Unit
            }
            decision
        }
    }

    private suspend fun showOverlayPrompt(
        service: MassAccessibilityService,
        sessionId: String,
        targetPackage: String,
        targetAppName: String,
        actionSummary: String
    ): AuthDecision {
        val deferred = CompletableDeferred<AuthDecision>()
        var dismissPrompt: (() -> Unit)? = null

        mainHandler.post {
            if (!deferred.isActive) return@post
            val wm = service.getSystemService(Context.WINDOW_SERVICE) as WindowManager
            val dm = service.resources.displayMetrics
            fun dp(value: Int): Int = TypedValue.applyDimension(TypedValue.COMPLEX_UNIT_DIP, value.toFloat(), dm).toInt()

            var overlayView: View? = null
            var remainingSec = AUTH_TIMEOUT_SECONDS
            var finished = false
            lateinit var countdownView: TextView
            lateinit var tickRunnable: Runnable

            fun finishWith(result: AuthDecision) {
                if (finished) return
                finished = true
                mainHandler.removeCallbacks(tickRunnable)
                val v = overlayView
                overlayView = null
                activeOverlayDismiss = null
                if (v != null) {
                    runCatching { wm.removeViewImmediate(v) }
                }
                deferred.complete(result)
            }

            val shortSession = if (sessionId.length > 10) "${sessionId.take(10)}…" else sessionId

            // Root translucent scrim
            val root = FrameLayout(service).apply {
                setBackgroundColor(Color.parseColor("#A6000000"))
                setPadding(dp(20), dp(24), dp(20), dp(24))
            }

            // Card container
            val card = LinearLayout(service).apply {
                orientation = LinearLayout.VERTICAL
                setPadding(dp(20), dp(20), dp(20), dp(18))
                background = GradientDrawable().apply {
                    shape = GradientDrawable.RECTANGLE
                    cornerRadius = dp(16).toFloat()
                    setColor(Color.parseColor("#202020"))
                    setStroke(dp(1), Color.parseColor("#3B3B3B"))
                }
                elevation = dp(12).toFloat()
            }

            // Title
            val titleView = TextView(service).apply {
                text = "MASS 请求控制应用"
                setTextColor(Color.parseColor("#F2F2F2"))
                setTextSize(TypedValue.COMPLEX_UNIT_SP, 17f)
                setTypeface(Typeface.DEFAULT, Typeface.BOLD)
            }
            card.addView(titleView)

            // Target app badge box
            val targetBox = LinearLayout(service).apply {
                orientation = LinearLayout.VERTICAL
                setPadding(dp(12), dp(10), dp(12), dp(10))
                background = GradientDrawable().apply {
                    shape = GradientDrawable.RECTANGLE
                    cornerRadius = dp(10).toFloat()
                    setColor(Color.parseColor("#302338"))
                    setStroke(dp(1), Color.parseColor("#68217A"))
                }
                layoutParams = LinearLayout.LayoutParams(
                    LinearLayout.LayoutParams.MATCH_PARENT,
                    LinearLayout.LayoutParams.WRAP_CONTENT
                ).apply {
                    topMargin = dp(12)
                }
            }
            targetBox.addView(
                TextView(service).apply {
                    text = "目标应用：$targetAppName"
                    setTextColor(Color.parseColor("#DFB8F3"))
                    setTextSize(TypedValue.COMPLEX_UNIT_SP, 14f)
                    setTypeface(Typeface.DEFAULT, Typeface.BOLD)
                    maxLines = 1
                    ellipsize = TextUtils.TruncateAt.END
                }
            )
            targetBox.addView(
                TextView(service).apply {
                    text = targetPackage
                    setTextColor(Color.parseColor("#B2B0B5"))
                    setTextSize(TypedValue.COMPLEX_UNIT_SP, 12f)
                    maxLines = 1
                    ellipsize = TextUtils.TruncateAt.MIDDLE
                    layoutParams = LinearLayout.LayoutParams(
                        LinearLayout.LayoutParams.MATCH_PARENT,
                        LinearLayout.LayoutParams.WRAP_CONTENT
                    ).apply {
                        topMargin = dp(2)
                    }
                }
            )
            card.addView(targetBox)

            // Action summary
            val actionView = TextView(service).apply {
                text = "本次操作：$actionSummary"
                setTextColor(Color.parseColor("#F2F2F2"))
                setTextSize(TypedValue.COMPLEX_UNIT_SP, 14f)
                maxLines = 3
                ellipsize = TextUtils.TruncateAt.END
                layoutParams = LinearLayout.LayoutParams(
                    LinearLayout.LayoutParams.MATCH_PARENT,
                    LinearLayout.LayoutParams.WRAP_CONTENT
                ).apply {
                    topMargin = dp(12)
                }
            }
            card.addView(actionView)

            // Session + countdown meta line
            countdownView = TextView(service).apply {
                text = "会话：$shortSession · 切换其他应用时会重新问询 · ${remainingSec}s 后自动拒绝"
                setTextColor(Color.parseColor("#9E9AA3"))
                setTextSize(TypedValue.COMPLEX_UNIT_SP, 12f)
                layoutParams = LinearLayout.LayoutParams(
                    LinearLayout.LayoutParams.MATCH_PARENT,
                    LinearLayout.LayoutParams.WRAP_CONTENT
                ).apply {
                    topMargin = dp(6)
                    bottomMargin = dp(14)
                }
            }
            card.addView(countdownView)

            fun makeButton(
                label: String,
                bgHex: String,
                strokeHex: String?,
                textHex: String,
                bold: Boolean,
                topGapDp: Int,
                onClick: () -> Unit
            ): TextView {
                return TextView(service).apply {
                    text = label
                    gravity = Gravity.CENTER
                    setTextColor(Color.parseColor(textHex))
                    setTextSize(TypedValue.COMPLEX_UNIT_SP, 14f)
                    if (bold) setTypeface(Typeface.DEFAULT, Typeface.BOLD)
                    setPadding(dp(14), dp(12), dp(14), dp(12))
                    background = GradientDrawable().apply {
                        shape = GradientDrawable.RECTANGLE
                        cornerRadius = dp(10).toFloat()
                        setColor(Color.parseColor(bgHex))
                        if (strokeHex != null) {
                            setStroke(dp(1), Color.parseColor(strokeHex))
                        }
                    }
                    layoutParams = LinearLayout.LayoutParams(
                        LinearLayout.LayoutParams.MATCH_PARENT,
                        LinearLayout.LayoutParams.WRAP_CONTENT
                    ).apply {
                        topMargin = dp(topGapDp)
                    }
                    isClickable = true
                    isFocusable = true
                    setOnClickListener { onClick() }
                }
            }

            // Option 3: Allow for this session (current target app only)
            card.addView(
                makeButton(
                    label = "允许本次会话（仅 $targetAppName）",
                    bgHex = "#68217A",
                    strokeHex = null,
                    textHex = "#FFFFFF",
                    bold = true,
                    topGapDp = 0
                ) { finishWith(AuthDecision.ALLOW_SESSION) }
            )

            // Option 2: Allow once
            card.addView(
                makeButton(
                    label = "允许一次",
                    bgHex = "#262626",
                    strokeHex = "#4B4B4B",
                    textHex = "#F2F2F2",
                    bold = false,
                    topGapDp = 8
                ) { finishWith(AuthDecision.ALLOW_ONCE) }
            )

            // Option 1: Deny this request only
            card.addView(
                makeButton(
                    label = "拒绝",
                    bgHex = "#382522",
                    strokeHex = "#5A3832",
                    textHex = "#FFB4A6",
                    bold = false,
                    topGapDp = 8
                ) { finishWith(AuthDecision.DENY) }
            )

            val maxCardWidth = minOf(dp(340), dm.widthPixels - dp(40))
            val cardLp = FrameLayout.LayoutParams(
                maxCardWidth,
                FrameLayout.LayoutParams.WRAP_CONTENT,
                Gravity.CENTER
            )
            root.addView(card, cardLp)

            tickRunnable = object : Runnable {
                override fun run() {
                    if (finished) return
                    remainingSec--
                    if (remainingSec <= 0) {
                        finishWith(AuthDecision.TIMEOUT)
                        return
                    }
                    countdownView.text = "会话：$shortSession · 切换其他应用时会重新问询 · ${remainingSec}s 后自动拒绝"
                    mainHandler.postDelayed(this, 1000L)
                }
            }

            val params = WindowManager.LayoutParams(
                WindowManager.LayoutParams.MATCH_PARENT,
                WindowManager.LayoutParams.MATCH_PARENT,
                WindowManager.LayoutParams.TYPE_ACCESSIBILITY_OVERLAY,
                WindowManager.LayoutParams.FLAG_LAYOUT_IN_SCREEN or
                    WindowManager.LayoutParams.FLAG_NOT_TOUCH_MODAL,
                PixelFormat.TRANSLUCENT
            ).apply {
                gravity = Gravity.CENTER
            }

            val added = runCatching {
                wm.addView(root, params)
                overlayView = root
                dismissPrompt = { finishWith(AuthDecision.DENY) }
                activeOverlayDismiss = dismissPrompt
                mainHandler.postDelayed(tickRunnable, 1000L)
                true
            }.getOrDefault(false)

            if (!added) {
                finishWith(AuthDecision.DENY)
            }
        }

        return try {
            deferred.await()
        } finally {
            if (deferred.isActive) {
                deferred.cancel()
                withContext(Dispatchers.Main + NonCancellable) { dismissPrompt?.invoke() }
            }
        }
    }
}
