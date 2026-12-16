package com.afinn.mass.control

import android.accessibilityservice.AccessibilityService
import android.accessibilityservice.GestureDescription
import android.app.KeyguardManager
import androidx.annotation.RequiresApi
import android.content.ClipData
import android.content.ClipboardManager
import android.content.Context
import android.graphics.Bitmap
import android.graphics.Canvas
import android.graphics.Color
import android.graphics.Paint
import android.graphics.Path
import android.graphics.PixelFormat
import android.graphics.Rect
import android.graphics.RectF
import android.graphics.Typeface
import android.os.Build
import android.os.Bundle
import android.os.Handler
import android.os.Looper
import android.os.PowerManager
import android.provider.Settings
import android.util.DisplayMetrics
import android.view.Display
import android.view.Gravity
import android.view.Surface
import android.view.View
import android.view.WindowManager
import android.view.accessibility.AccessibilityEvent
import android.view.accessibility.AccessibilityNodeInfo
import android.view.accessibility.AccessibilityWindowInfo
import kotlinx.coroutines.CompletableDeferred
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.ExperimentalCoroutinesApi
import kotlinx.coroutines.suspendCancellableCoroutine
import kotlinx.coroutines.sync.Mutex
import kotlinx.coroutines.sync.withLock
import kotlinx.coroutines.delay
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.asStateFlow
import kotlinx.coroutines.withContext
import kotlinx.coroutines.withTimeoutOrNull
import org.json.JSONObject
import java.io.ByteArrayOutputStream
import java.util.UUID
import java.util.concurrent.atomic.AtomicReference
import kotlin.math.max
import kotlin.math.min
import kotlin.math.roundToInt
import kotlin.coroutines.resumeWithException

class MassAccessibilityService : AccessibilityService() {

    private data class TapMarker(
        val normX: Int,
        val normY: Int,
        val timestampMs: Long
    )

    private val screenshotMutex = Mutex()
    private val mainHandler = Handler(Looper.getMainLooper())
    private val lastSnapshotRef = AtomicReference<UiSnapshot?>(null)
    private val lastTapRef = AtomicReference<TapMarker?>(null)
    @Volatile
    private var lastActivityName: String = ""
    @Volatile
    private var lastPackageName: String = ""
    @Volatile
    private var keepScreenOnView: View? = null

    private val clearKeepScreenOnRunnable = Runnable {
        removeKeepScreenOnView()
    }

    override fun onServiceConnected() {
        super.onServiceConnected()
        serviceInstance = this
        _isConnected.value = true
    }

    override fun onAccessibilityEvent(event: AccessibilityEvent?) {
        if (event == null) return
        if (event.eventType == AccessibilityEvent.TYPE_WINDOW_STATE_CHANGED) {
            val pkg = event.packageName?.toString()?.trim().orEmpty()
            val cls = event.className?.toString()?.trim().orEmpty()
            if (pkg.isNotEmpty() && !isIgnorableOverlayEvent(pkg, cls)) {
                lastPackageName = pkg
                if (cls.isNotEmpty()) {
                    lastActivityName = cls
                }
            }
        }
    }

    override fun onInterrupt() {
        // Nothing to interrupt actively.
    }

    override fun onUnbind(intent: android.content.Intent?): Boolean {
        cleanup()
        return super.onUnbind(intent)
    }

    override fun onDestroy() {
        cleanup()
        super.onDestroy()
    }

    private fun cleanup() {
        removeKeepScreenOnView()
        ControlOverlayController.hide()
        DeviceControlAuthorizer.dismissActiveDialog()
        if (serviceInstance === this) {
            serviceInstance = null
        }
        _isConnected.value = false
    }

    private fun isIgnorableOverlayEvent(pkg: String, cls: String): Boolean {
        if (cls.startsWith("android.widget.") || cls.startsWith("android.view.")) {
            return true
        }
        if (pkg == "com.android.systemui" && cls.contains("VolumeDialog", ignoreCase = true)) {
            return true
        }
        return false
    }

    fun getScreenMetrics(): Triple<Int, Int, Int> {
        val wm = getSystemService(Context.WINDOW_SERVICE) as WindowManager
        return if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.R) {
            val bounds = wm.currentWindowMetrics.bounds
            val rotation = runCatching { display?.rotation ?: Surface.ROTATION_0 }.getOrDefault(Surface.ROTATION_0)
            Triple(bounds.width(), bounds.height(), rotation)
        } else {
            @Suppress("DEPRECATION")
            val display = wm.defaultDisplay
            val dm = DisplayMetrics()
            @Suppress("DEPRECATION")
            display.getRealMetrics(dm)
            @Suppress("DEPRECATION")
            Triple(dm.widthPixels, dm.heightPixels, display.rotation)
        }
    }

    fun isScreenOn(): Boolean {
        val pm = getSystemService(Context.POWER_SERVICE) as PowerManager
        return pm.isInteractive
    }

    fun isDeviceLocked(): Boolean {
        val km = getSystemService(Context.KEYGUARD_SERVICE) as KeyguardManager
        return km.isKeyguardLocked
    }

    fun isImeVisible(): Boolean {
        val allWindows = runCatching { windows }.getOrNull().orEmpty()
        val rect = Rect()
        for (win in allWindows) {
            if (win.type == AccessibilityWindowInfo.TYPE_INPUT_METHOD) {
                win.getBoundsInScreen(rect)
                if (rect.width() > 0 && rect.height() > 0) {
                    return true
                }
            }
        }
        return false
    }

    /**
     * Resolves the foreground application package name by inspecting the topmost
     * TYPE_APPLICATION window, ignoring IME and accessibility overlay windows so
     * a visible soft keyboard never triggers a false app-switch authorization prompt.
     */
    fun getForegroundPackage(): String {
        val allWindows = runCatching { windows }.getOrNull().orEmpty()
            .sortedByDescending { it.layer }
        for (win in allWindows) {
            if (win.type != AccessibilityWindowInfo.TYPE_APPLICATION) continue
            val root = runCatching { win.root }.getOrNull()
            val pkg = root?.packageName?.toString()?.trim().orEmpty()
            recycleCompat(root)
            if (pkg.isNotEmpty()) {
                return pkg
            }
        }
        val activeRoot = runCatching { rootInActiveWindow }.getOrNull()
        val activePkg = activeRoot?.packageName?.toString()?.trim().orEmpty()
        recycleCompat(activeRoot)
        if (activePkg.isNotEmpty()) {
            return activePkg
        }
        return lastPackageName
    }

    fun getForegroundActivity(foregroundPackage: String = getForegroundPackage()): String {
        return if (lastActivityName.isNotBlank() && lastPackageName == foregroundPackage) {
            lastActivityName
        } else {
            ""
        }
    }

    fun buildStatusJson(context: Context): JSONObject {
        val (w, h, rot) = getScreenMetrics()
        val fgPkg = getForegroundPackage()
        val fgAppName = if (fgPkg.isNotBlank()) AppLauncher.resolveAppLabel(context, fgPkg) else ""
        return JSONObject().apply {
            put("ok", true)
            put("accessibility_enabled", true)
            put("api_level", Build.VERSION.SDK_INT)
            put("screenshot_supported", Build.VERSION.SDK_INT >= Build.VERSION_CODES.R)
            put("screen_width", w)
            put("screen_height", h)
            put("rotation", rot)
            put("screen_on", isScreenOn())
            put("device_locked", isDeviceLocked())
            put("ime_visible", isImeVisible())
            put("notifications_enabled", DeviceNotifier.areNotificationsEnabled(context))
            put("foreground_package", fgPkg)
            if (fgAppName.isNotBlank()) put("foreground_app_name", fgAppName)
            if (lastActivityName.isNotBlank() && lastPackageName == fgPkg) {
                put("foreground_activity", lastActivityName)
            }
            put("active_session_authorizations", DeviceControlAuthorizer.authorizedEntryCount())
        }
    }

    fun touchKeepScreenOn() {
        mainHandler.post {
            mainHandler.removeCallbacks(clearKeepScreenOnRunnable)
            ensureKeepScreenOnView()
            mainHandler.postDelayed(clearKeepScreenOnRunnable, KEEP_SCREEN_ON_IDLE_MS)
        }
    }

    fun clearKeepScreenOn() {
        mainHandler.post {
            mainHandler.removeCallbacks(clearKeepScreenOnRunnable)
            removeKeepScreenOnView()
        }
    }

    private fun ensureKeepScreenOnView() {
        if (keepScreenOnView != null) return
        val wm = getSystemService(Context.WINDOW_SERVICE) as WindowManager
        val view = View(this)
        val params = WindowManager.LayoutParams(
            1,
            1,
            WindowManager.LayoutParams.TYPE_ACCESSIBILITY_OVERLAY,
            WindowManager.LayoutParams.FLAG_NOT_FOCUSABLE or
                WindowManager.LayoutParams.FLAG_NOT_TOUCHABLE or
                WindowManager.LayoutParams.FLAG_NOT_TOUCH_MODAL or
                WindowManager.LayoutParams.FLAG_KEEP_SCREEN_ON,
            PixelFormat.TRANSLUCENT
        ).apply {
            gravity = Gravity.TOP or Gravity.START
            x = 0
            y = 0
        }
        runCatching {
            wm.addView(view, params)
            keepScreenOnView = view
        }
    }

    private fun removeKeepScreenOnView() {
        val view = keepScreenOnView ?: return
        keepScreenOnView = null
        val wm = getSystemService(Context.WINDOW_SERVICE) as WindowManager
        runCatching { wm.removeViewImmediate(view) }
    }

    fun lastSnapshot(): UiSnapshot? = lastSnapshotRef.get()

    fun dumpUiTree(interactiveOnly: Boolean = true, maxNodes: Int = DEFAULT_MAX_NODES): UiSnapshot {
        val clampedMax = maxNodes.coerceIn(10, 400)
        val (screenW, screenH, rotation) = getScreenMetrics()
        val fgPkg = getForegroundPackage()
        val appName = if (fgPkg.isNotBlank()) AppLauncher.resolveAppLabel(this, fgPkg) else ""
        val imeVisible = isImeVisible()
        val screenRect = Rect(0, 0, screenW, screenH)

        fun collectPass(requireVisible: Boolean): Triple<List<UiNode>, Boolean, Pair<Int, Int>> {
            val roots = collectApplicationRoots(fgPkg)
            val rootCount = roots.size
            val rawNodes = ArrayList<UiNode>(min(clampedMax, 64))
            val seenKeys = HashSet<String>()
            var visitedCount = 0
            var truncated = false

            fun visit(node: AccessibilityNodeInfo?, depth: Int) {
                if (node == null || depth > MAX_TREE_DEPTH || visitedCount >= MAX_VISITED_NODES) {
                    return
                }
                visitedCount++
                if (rawNodes.size >= clampedMax) {
                    truncated = true
                    return
                }
                val bounds = Rect()
                node.getBoundsInScreen(bounds)
                val hasBounds = bounds.width() > 0 && bounds.height() > 0
                val clipped = Rect(bounds)
                val onScreen = hasBounds && clipped.intersect(screenRect) && clipped.width() > 0 && clipped.height() > 0
                // Never prune root/high-level containers on !isVisibleToUser (WeChat / ColorOS / Compose
                // containers frequently report isVisibleToUser=false even when their children are visible).
                // Only prune clearly off-screen non-root subtrees (e.g. inactive ViewPager pages).
                if (depth >= 2 && hasBounds && !onScreen && !node.isVisibleToUser) {
                    return
                }

                val isPassword = node.isPassword
                val rawText = node.text?.toString()?.trim().orEmpty()
                val safeText = if (isPassword && rawText.isNotEmpty()) "••••" else rawText
                val rawDesc = node.contentDescription?.toString()?.trim().orEmpty()
                val desc = if (isPassword && rawDesc.isNotEmpty()) "••••" else rawDesc
                val hint = if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.O) {
                    node.hintText?.toString()?.trim().orEmpty()
                } else {
                    ""
                }
                val fullResId = node.viewIdResourceName?.trim().orEmpty()
                val shortResId = fullResId.substringAfterLast('/', fullResId)
                val shortCls = node.className?.toString()?.substringAfterLast('.').orEmpty()

                val clickable = node.isClickable
                val longClickable = node.isLongClickable
                val editable = isEditableLike(node, shortCls)
                val scrollable = node.isScrollable
                val checkable = node.isCheckable
                val interactive = clickable || longClickable || editable || scrollable || checkable
                val childCount = node.childCount
                val hasLabel = safeText.isNotEmpty() || desc.isNotEmpty() || hint.isNotEmpty()

                val visibleOk = !requireVisible || node.isVisibleToUser
                if (onScreen && visibleOk) {
                    val include = if (interactiveOnly) {
                        interactive || (hasLabel && childCount == 0)
                    } else {
                        interactive || hasLabel || shortResId.isNotEmpty()
                    }
                    if (include) {
                        val effectiveText = if (interactive && safeText.isEmpty() && desc.isEmpty() && childCount > 0) {
                            collectChildSummaryText(node, 0, 3)
                        } else {
                            safeText
                        }
                        val dedupKey = "${clipped.left},${clipped.top},${clipped.right},${clipped.bottom}|$effectiveText|$desc|$interactive|$editable"
                        if (seenKeys.add(dedupKey)) {
                            rawNodes.add(
                                UiNode(
                                    ref = rawNodes.size + 1,
                                    text = effectiveText.take(160),
                                    contentDesc = desc.take(160),
                                    hint = hint.take(80),
                                    resourceId = shortResId,
                                    fullResourceId = fullResId,
                                    className = shortCls,
                                    left = clipped.left,
                                    top = clipped.top,
                                    right = clipped.right,
                                    bottom = clipped.bottom,
                                    clickable = clickable,
                                    longClickable = longClickable,
                                    editable = editable,
                                    scrollable = scrollable,
                                    checkable = checkable,
                                    checked = node.isChecked,
                                    selected = node.isSelected,
                                    enabled = node.isEnabled,
                                    focused = node.isFocused,
                                    password = isPassword
                                )
                            )
                        }
                    }
                }

                for (i in 0 until childCount) {
                    if (rawNodes.size >= clampedMax) {
                        truncated = true
                        break
                    }
                    val child = runCatching { node.getChild(i) }.getOrNull()
                    if (child != null) {
                        visit(child, depth + 1)
                        recycleCompat(child)
                    }
                }
            }

            for (root in roots) {
                visit(root, 0)
                recycleCompat(root)
            }
            return Triple(rawNodes, truncated, rootCount to visitedCount)
        }

        var (rawNodes, truncated, counts) = collectPass(requireVisible = true)
        if (rawNodes.isEmpty() && counts.second > 1) {
            // Fallback for OEM/custom views that mark all accessibility nodes isVisibleToUser=false.
            val fallback = collectPass(requireVisible = false)
            rawNodes = fallback.first
            truncated = fallback.second
            counts = fallback.third
        }

        val snapshot = UiSnapshot(
            snapshotId = UUID.randomUUID().toString().substring(0, 8),
            packageName = fgPkg,
            appName = appName,
            activity = if (lastPackageName == fgPkg) lastActivityName else "",
            screenWidth = screenW,
            screenHeight = screenH,
            rotation = rotation,
            imeVisible = imeVisible,
            timestampMs = System.currentTimeMillis(),
            nodes = rawNodes,
            truncated = truncated,
            rootCount = counts.first,
            visitedCount = counts.second
        )
        lastSnapshotRef.set(snapshot)
        return snapshot
    }

    private fun isEditableLike(node: AccessibilityNodeInfo, shortCls: String): Boolean {
        if (node.isEditable) return true
        if (shortCls.endsWith("EditText") || shortCls.endsWith("AutoCompleteTextView")) return true
        return runCatching {
            node.actionList?.any { it.id == AccessibilityNodeInfo.ACTION_SET_TEXT } == true
        }.getOrDefault(false)
    }

    private fun collectChildSummaryText(node: AccessibilityNodeInfo, depth: Int, maxDepth: Int): String {
        if (depth >= maxDepth) return ""
        val parts = ArrayList<String>(4)
        for (i in 0 until min(node.childCount, 8)) {
            val child = runCatching { node.getChild(i) }.getOrNull() ?: continue
            try {
                if (!child.isVisibleToUser) continue
                val t = if (child.isPassword && !child.text.isNullOrBlank()) {
                    "••••"
                } else {
                    child.text?.toString()?.trim().orEmpty().ifEmpty {
                        child.contentDescription?.toString()?.trim().orEmpty()
                    }
                }
                if (t.isNotEmpty()) {
                    parts.add(t)
                } else {
                    val nested = collectChildSummaryText(child, depth + 1, maxDepth)
                    if (nested.isNotEmpty()) parts.add(nested)
                }
                if (parts.size >= 3) break
            } finally {
                recycleCompat(child)
            }
        }
        return parts.joinToString(" ").take(120)
    }

    private fun collectApplicationRoots(foregroundPkg: String): List<AccessibilityNodeInfo> {
        val result = ArrayList<AccessibilityNodeInfo>()
        val seenWindowIds = HashSet<Int>()
        val allWindows = runCatching { windows }.getOrNull().orEmpty()
            .sortedWith(
                compareByDescending<AccessibilityWindowInfo> { it.isFocused }
                    .thenByDescending { it.isActive }
                    .thenByDescending { it.layer }
            )
        for (win in allWindows) {
            if (win.type != AccessibilityWindowInfo.TYPE_APPLICATION) continue
            val root = runCatching { win.root }.getOrNull() ?: continue
            runCatching { root.refresh() }
            val pkg = root.packageName?.toString()?.trim().orEmpty()
            if (foregroundPkg.isNotEmpty() && pkg.isNotEmpty() && pkg != foregroundPkg && result.isNotEmpty()) {
                recycleCompat(root)
                continue
            }
            seenWindowIds.add(root.windowId)
            result.add(root)
        }
        val activeRoot = runCatching { rootInActiveWindow }.getOrNull()
        if (activeRoot != null) {
            runCatching { activeRoot.refresh() }
            if (seenWindowIds.add(activeRoot.windowId)) {
                result.add(activeRoot)
            } else {
                recycleCompat(activeRoot)
            }
        }
        return result
    }

    fun resolveNodeFromSnapshot(
        ref: Int?,
        snapshotId: String?,
        textQuery: String?,
        resIdQuery: String?
    ): UiNode {
        if (ref != null) {
            val snap = lastSnapshotRef.get()
                ?: throw ControlException(409, "stale_snapshot", "No UI snapshot cached yet; run `android-ctl ui` first.")
            if (!snapshotId.isNullOrBlank() && snap.snapshotId != snapshotId) {
                throw ControlException(409, "stale_snapshot", "Snapshot $snapshotId is stale (latest is ${snap.snapshotId}); run `android-ctl ui` again.")
            }
            val currentPkg = getForegroundPackage()
            if (currentPkg.isNotBlank() && snap.packageName.isNotBlank() && currentPkg != snap.packageName) {
                throw ControlException(409, "stale_snapshot", "Foreground app changed from ${snap.packageName} to $currentPkg; run `android-ctl ui` again.")
            }
            return snap.nodes.firstOrNull { it.ref == ref }
                ?: throw ControlException(404, "node_not_found", "UI ref $ref not found in snapshot ${snap.snapshotId}.")
        }
        // Fresh dump for text or resource ID matching.
        val snap = dumpUiTree(interactiveOnly = false, maxNodes = 200)
        if (!resIdQuery.isNullOrBlank()) {
            val needle = resIdQuery.trim()
            val match = snap.nodes.firstOrNull {
                it.fullResourceId == needle || it.resourceId == needle || it.fullResourceId.endsWith("/$needle")
            } ?: throw ControlException(404, "node_not_found", "No UI element matched id '$needle'.")
            return match
        }
        if (!textQuery.isNullOrBlank()) {
            val needle = textQuery.trim()
            val exact = snap.nodes.firstOrNull {
                it.text.equals(needle, ignoreCase = true) || it.contentDesc.equals(needle, ignoreCase = true)
            }
            if (exact != null) return exact
            val partial = snap.nodes.firstOrNull {
                it.text.contains(needle, ignoreCase = true) ||
                    it.contentDesc.contains(needle, ignoreCase = true) ||
                    it.hint.contains(needle, ignoreCase = true)
            }
            if (partial != null) return partial
            throw ControlException(404, "node_not_found", "No UI element matched text '$needle'.")
        }
        throw ControlException(400, "bad_request", "Missing target selector (ref, text, id, xy, or norm).")
    }

    private enum class GestureDispatchOutcome {
        COMPLETED,
        CANCELLED,
        FAILED
    }

    suspend fun dispatchTap(
        x: Float,
        y: Float,
        durationMs: Long = 60L,
        beforeDispatch: (() -> Unit)? = null
    ): Boolean {
        val (w, h, _) = getScreenMetrics()
        val cx = x.coerceIn(1f, max(1f, (w - 1).toFloat()))
        val cy = y.coerceIn(1f, max(1f, (h - 1).toFloat()))
        val normX = if (w > 0) ((cx / w.toFloat()) * 1000f).roundToInt().coerceIn(0, 1000) else 0
        val normY = if (h > 0) ((cy / h.toFloat()) * 1000f).roundToInt().coerceIn(0, 1000) else 0
        val path = Path().apply { moveTo(cx, cy) }
        val bounds = RectF(cx - 2f, cy - 2f, cx + 2f, cy + 2f)
        val ok = dispatchPathGesture(path, durationMs.coerceIn(25L, 4000L), bounds, beforeDispatch)
        if (ok) {
            lastTapRef.set(TapMarker(normX = normX, normY = normY, timestampMs = System.currentTimeMillis()))
        }
        return ok
    }

    suspend fun dispatchSwipe(
        x1: Float,
        y1: Float,
        x2: Float,
        y2: Float,
        durationMs: Long = SwipePlanner.DEFAULT_PRECISE_DURATION_MS,
        holdEndMs: Long = SwipePlanner.DEFAULT_PRECISE_HOLD_END_MS
    ): Boolean {
        val (w, h, _) = getScreenMetrics()
        val maxX = max(1f, (w - 1).toFloat())
        val maxY = max(1f, (h - 1).toFloat())
        val sx1 = x1.coerceIn(1f, maxX)
        val sy1 = y1.coerceIn(1f, maxY)
        val sx2 = x2.coerceIn(1f, maxX)
        val sy2 = y2.coerceIn(1f, maxY)
        val moveMs = durationMs.coerceIn(50L, 4000L)
        val holdMs = if (holdEndMs > 0L) holdEndMs.coerceIn(40L, 400L) else 0L
        val bounds = RectF(min(sx1, sx2), min(sy1, sy2), max(sx1, sx2), max(sy1, sy2))
        if (holdMs > 0L && Build.VERSION.SDK_INT >= Build.VERSION_CODES.O) {
            return dispatchControlledSwipeGesture(sx1, sy1, sx2, sy2, moveMs, holdMs, bounds)
        }
        val path = Path().apply {
            moveTo(sx1, sy1)
            lineTo(sx2, sy2)
        }
        return dispatchPathGesture(path, moveMs, bounds)
    }

    /**
     * Dispatches a two-stage continued swipe (drag -> stationary dwell at endpoint -> lift)
     * so Android's VelocityTracker velocity decays to ~0 before ACTION_UP, preventing
     * high-speed fling overshoot on RecyclerView/ScrollView lists.
     */
    @RequiresApi(Build.VERSION_CODES.O)
    private suspend fun dispatchControlledSwipeGesture(
        sx1: Float,
        sy1: Float,
        sx2: Float,
        sy2: Float,
        moveDurationMs: Long,
        holdEndMs: Long,
        gestureBounds: RectF
    ): Boolean {
        suspend fun runOnce(): GestureDispatchOutcome {
            return ControlOverlayController.withPassThroughForGesture(gestureBounds) {
                val movePath = Path().apply {
                    moveTo(sx1, sy1)
                    lineTo(sx2, sy2)
                }
                val holdPath = Path().apply {
                    moveTo(sx2, sy2)
                }
                val moveStroke = GestureDescription.StrokeDescription(movePath, 0L, moveDurationMs, true)
                val holdStroke = moveStroke.continueStroke(holdPath, 0L, holdEndMs, false)
                val moveGesture = GestureDescription.Builder().addStroke(moveStroke).build()
                val holdGesture = GestureDescription.Builder().addStroke(holdStroke).build()
                val done = CompletableDeferred<GestureDispatchOutcome>()
                val scheduled = withContext(Dispatchers.Main) {
                    dispatchGesture(
                        moveGesture,
                        object : GestureResultCallback() {
                            override fun onCompleted(gestureDescription: GestureDescription?) {
                                val holdScheduled = dispatchGesture(
                                    holdGesture,
                                    object : GestureResultCallback() {
                                        override fun onCompleted(gestureDescription: GestureDescription?) {
                                            done.complete(GestureDispatchOutcome.COMPLETED)
                                        }

                                        override fun onCancelled(gestureDescription: GestureDescription?) {
                                            done.complete(GestureDispatchOutcome.CANCELLED)
                                        }
                                    },
                                    null
                                )
                                if (!holdScheduled) {
                                    done.complete(GestureDispatchOutcome.FAILED)
                                }
                            }

                            override fun onCancelled(gestureDescription: GestureDescription?) {
                                done.complete(GestureDispatchOutcome.CANCELLED)
                            }
                        },
                        null
                    )
                }
                if (!scheduled) return@withPassThroughForGesture GestureDispatchOutcome.FAILED
                withTimeoutOrNull(moveDurationMs + holdEndMs + 5000L) { done.await() }
                    ?: GestureDispatchOutcome.FAILED
            }
        }

        val first = runOnce()
        if (first == GestureDispatchOutcome.COMPLETED) return true
        if (first == GestureDispatchOutcome.CANCELLED) {
            val sid = ControlOverlayController.currentSessionId()
            if (!DeviceControlAuthorizer.isEmergencyStopped(sid)) {
                delay(150L)
                if (!DeviceControlAuthorizer.isEmergencyStopped(sid)) {
                    return runOnce() == GestureDispatchOutcome.COMPLETED
                }
            }
        }
        return false
    }

    private suspend fun dispatchPathGesture(
        path: Path,
        durationMs: Long,
        gestureBounds: RectF,
        beforeDispatch: (() -> Unit)? = null
    ): Boolean {
        suspend fun runOnce(): GestureDispatchOutcome {
            return ControlOverlayController.withPassThroughForGesture(gestureBounds) {
                val stroke = GestureDescription.StrokeDescription(path, 0L, durationMs)
                val gesture = GestureDescription.Builder().addStroke(stroke).build()
                val done = CompletableDeferred<GestureDispatchOutcome>()
                val scheduled = withContext(Dispatchers.Main) {
                    beforeDispatch?.invoke()
                    dispatchGesture(
                        gesture,
                        object : GestureResultCallback() {
                            override fun onCompleted(gestureDescription: GestureDescription?) {
                                done.complete(GestureDispatchOutcome.COMPLETED)
                            }

                            override fun onCancelled(gestureDescription: GestureDescription?) {
                                done.complete(GestureDispatchOutcome.CANCELLED)
                            }
                        },
                        null
                    )
                }
                if (!scheduled) return@withPassThroughForGesture GestureDispatchOutcome.FAILED
                withTimeoutOrNull(durationMs + 5000L) { done.await() } ?: GestureDispatchOutcome.FAILED
            }
        }

        val first = runOnce()
        if (first == GestureDispatchOutcome.COMPLETED) return true
        // Retry once if the gesture was transiently cancelled (e.g. accidental finger touch
        // during the brief pass-through window), unless the user triggered Emergency Stop.
        if (first == GestureDispatchOutcome.CANCELLED && beforeDispatch == null) {
            val sid = ControlOverlayController.currentSessionId()
            if (!DeviceControlAuthorizer.isEmergencyStopped(sid)) {
                delay(150L)
                if (!DeviceControlAuthorizer.isEmergencyStopped(sid)) {
                    return runOnce() == GestureDispatchOutcome.COMPLETED
                }
            }
        }
        return false
    }

    suspend fun inputText(
        text: String,
        ref: Int? = null,
        snapshotId: String? = null,
        tapX: Float? = null,
        tapY: Float? = null,
        clear: Boolean = false,
        enter: Boolean = false
    ): JSONObject {
        var targetNodeRect: Rect? = null
        if (ref != null) {
            val uiNode = resolveNodeFromSnapshot(ref, snapshotId, null, null)
            targetNodeRect = Rect(uiNode.left, uiNode.top, uiNode.right, uiNode.bottom)
            dispatchTap(uiNode.centerX.toFloat(), uiNode.centerY.toFloat(), 50L)
            delay(220L)
        } else if (tapX != null && tapY != null) {
            val pad = 40
            targetNodeRect = Rect(
                (tapX - pad).roundToInt(),
                (tapY - pad).roundToInt(),
                (tapX + pad).roundToInt(),
                (tapY + pad).roundToInt()
            )
            dispatchTap(tapX, tapY, 50L)
            delay(280L)
        }

        val liveNode = findEditableNode(targetNodeRect)
        if (liveNode == null) {
            if (isImeVisible() && text.isNotEmpty()) {
                withContext(Dispatchers.Main) {
                    val cm = getSystemService(Context.CLIPBOARD_SERVICE) as ClipboardManager
                    cm.setPrimaryClip(ClipData.newPlainText("mass_input", text))
                }
                return JSONObject().apply {
                    put("ok", true)
                    put("method", "clipboard_only")
                    put("verified", false)
                    put("clipboard_copied", true)
                    put("length", text.length)
                    put("cleared", false)
                    put("enter_sent", false)
                    put("ime_visible", true)
                    put(
                        "hint",
                        "No editable accessibility node was exposed, but the keyboard is open and the text has been copied to the system clipboard. Take a screenshot and tap the app's '粘贴' popup or the keyboard clipboard chip on the 0..1000 grid using --norm."
                    )
                }
            }
            throw ControlException(404, "editable_node_not_found", "No focused or editable text field found. Tap or pass --ref on an input field first.")
        }

        try {
            if (liveNode.isPassword) {
                throw ControlException(
                    403,
                    "password_input_blocked",
                    "Target field is a password input. Do not enter passwords automatically; use ask_user so the user can type credentials directly."
                )
            }
            if (!liveNode.isFocused) {
                liveNode.performAction(AccessibilityNodeInfo.ACTION_FOCUS)
            }
            val existing = liveNode.text?.toString().orEmpty()
            val hint = if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.O) {
                liveNode.hintText?.toString().orEmpty()
            } else {
                ""
            }
            val newText = if (clear || existing.isEmpty() || (hint.isNotEmpty() && existing == hint)) {
                text
            } else {
                existing + text
            }
            val args = Bundle().apply {
                putCharSequence(AccessibilityNodeInfo.ACTION_ARGUMENT_SET_TEXT_CHARSEQUENCE, newText)
            }
            var method = "set_text"
            var ok = liveNode.performAction(AccessibilityNodeInfo.ACTION_SET_TEXT, args)
            var verified = false
            if (ok) {
                delay(60L)
                runCatching { liveNode.refresh() }
                val afterText = liveNode.text?.toString().orEmpty()
                verified = text.isEmpty() || afterText.contains(text)
            }
            var clipboardCopied = false
            if (!ok || !verified) {
                // Fallback to Clipboard + ACTION_PASTE on main thread when ACTION_SET_TEXT
                // fails or is silently ignored by custom EditText implementations.
                method = "clipboard_paste"
                clipboardCopied = true
                ok = withContext(Dispatchers.Main) {
                    val cm = getSystemService(Context.CLIPBOARD_SERVICE) as ClipboardManager
                    cm.setPrimaryClip(ClipData.newPlainText("mass_input", text))
                    if (clear && existing.isNotEmpty()) {
                        val selArgs = Bundle().apply {
                            putInt(AccessibilityNodeInfo.ACTION_ARGUMENT_SELECTION_START_INT, 0)
                            putInt(AccessibilityNodeInfo.ACTION_ARGUMENT_SELECTION_END_INT, existing.length)
                        }
                        liveNode.performAction(AccessibilityNodeInfo.ACTION_SET_SELECTION, selArgs)
                    }
                    liveNode.performAction(AccessibilityNodeInfo.ACTION_PASTE)
                }
                if (ok) {
                    delay(60L)
                    runCatching { liveNode.refresh() }
                    val afterPaste = liveNode.text?.toString().orEmpty()
                    verified = text.isEmpty() || afterPaste.contains(text)
                }
            }
            if (!ok) {
                throw ControlException(500, "input_failed", "Failed to enter text into target field via ACTION_SET_TEXT and ACTION_PASTE.")
            }
            var enterSent = false
            if (enter && Build.VERSION.SDK_INT >= Build.VERSION_CODES.R) {
                delay(80L)
                enterSent = liveNode.performAction(AccessibilityNodeInfo.AccessibilityAction.ACTION_IME_ENTER.id)
            }
            return JSONObject().apply {
                put("ok", true)
                put("method", method)
                put("verified", verified)
                if (clipboardCopied) put("clipboard_copied", true)
                if (!verified && clipboardCopied) {
                    put(
                        "hint",
                        "Text was copied to the system clipboard, but the app ignored programmatic paste. Take a screenshot and tap the '粘贴' popup or the keyboard's clipboard suggestion chip on the 0..1000 grid using --norm."
                    )
                }
                put("length", text.length)
                put("cleared", clear)
                put("enter_sent", enterSent)
                put("ime_visible", isImeVisible())
            }
        } finally {
            recycleCompat(liveNode)
        }
    }

    private fun findEditableNode(preferredRect: Rect?): AccessibilityNodeInfo? {
        val roots = collectApplicationRoots(getForegroundPackage())
        val (screenW, screenH, _) = getScreenMetrics()
        val screenRect = Rect(0, 0, screenW, screenH)
        fun isCandidate(n: AccessibilityNodeInfo): Boolean {
            val shortCls = n.className?.toString()?.substringAfterLast('.').orEmpty()
            if (!isEditableLike(n, shortCls)) return false
            val r = Rect()
            n.getBoundsInScreen(r)
            return r.width() > 0 && r.height() > 0 && Rect.intersects(r, screenRect)
        }
        var matched: AccessibilityNodeInfo? = null
        try {
            // 1. If preferredRect is given, find the editable node overlapping that rect.
            if (preferredRect != null) {
                for (root in roots) {
                    val found = findNodeDfs(root, 0) { n ->
                        if (!isCandidate(n)) return@findNodeDfs false
                        val r = Rect()
                        n.getBoundsInScreen(r)
                        Rect.intersects(r, preferredRect)
                    }
                    if (found != null) {
                        matched = found
                        break
                    }
                }
            }
            // 2. Currently input-focused node.
            if (matched == null) {
                for (root in roots) {
                    val focused = runCatching { root.findFocus(AccessibilityNodeInfo.FOCUS_INPUT) }.getOrNull()
                    if (focused != null) {
                        matched = focused
                        break
                    }
                }
            }
            // 3. First visible editable node on screen (preferring isVisibleToUser first).
            if (matched == null) {
                for (root in roots) {
                    val found = findNodeDfs(root, 0) { n -> n.isVisibleToUser && isCandidate(n) }
                    if (found != null) {
                        matched = found
                        break
                    }
                }
            }
            if (matched == null) {
                for (root in roots) {
                    val found = findNodeDfs(root, 0) { n -> isCandidate(n) }
                    if (found != null) {
                        matched = found
                        break
                    }
                }
            }
        } finally {
            for (root in roots) {
                if (root !== matched) recycleCompat(root)
            }
        }
        return matched
    }

    private fun findNodeDfs(
        node: AccessibilityNodeInfo,
        depth: Int,
        predicate: (AccessibilityNodeInfo) -> Boolean
    ): AccessibilityNodeInfo? {
        if (depth > MAX_TREE_DEPTH) return null
        if (predicate(node)) return node
        for (i in 0 until node.childCount) {
            val child = runCatching { node.getChild(i) }.getOrNull() ?: continue
            val hit = findNodeDfs(child, depth + 1, predicate)
            if (hit != null) {
                if (hit !== child) recycleCompat(child)
                return hit
            }
            recycleCompat(child)
        }
        return null
    }

    fun performKeyAction(key: String): Boolean {
        return when (key.trim().lowercase()) {
            "back" -> performGlobalAction(GLOBAL_ACTION_BACK)
            "home" -> performGlobalAction(GLOBAL_ACTION_HOME)
            "recents", "overview" -> performGlobalAction(GLOBAL_ACTION_RECENTS)
            "notifications" -> performGlobalAction(GLOBAL_ACTION_NOTIFICATIONS)
            "quick-settings", "quick_settings" -> performGlobalAction(GLOBAL_ACTION_QUICK_SETTINGS)
            "enter" -> {
                if (Build.VERSION.SDK_INT < Build.VERSION_CODES.R) return false
                val focused = findEditableNode(null) ?: return false
                try {
                    focused.performAction(AccessibilityNodeInfo.AccessibilityAction.ACTION_IME_ENTER.id)
                } finally {
                    recycleCompat(focused)
                }
            }
            else -> throw ControlException(400, "bad_request", "Unsupported key '$key'. Expected back|home|recents|notifications|quick-settings|enter.")
        }
    }

    fun bringMassToForeground(): Boolean {
        ControlOverlayController.hide()
        clearKeepScreenOn()
        val intent = packageManager.getLaunchIntentForPackage(packageName)?.apply {
            addFlags(
                android.content.Intent.FLAG_ACTIVITY_NEW_TASK or
                    android.content.Intent.FLAG_ACTIVITY_RESET_TASK_IF_NEEDED
            )
        } ?: return false
        return runCatching {
            startActivity(intent)
            true
        }.getOrDefault(false)
    }

    internal suspend fun <T> withScreenshotFrame(
        beforeCapture: (() -> Unit)? = null,
        useFrame: (Bitmap) -> T
    ): T = screenshotMutex.withLock {
        if (Build.VERSION.SDK_INT < Build.VERSION_CODES.R) {
            throw ControlException(501, "screenshot_requires_api_30", "Accessibility screenshot requires Android 11 (API 30) or higher.")
        }
        val raw = ControlOverlayController.withHiddenForScreenshot {
            beforeCapture?.invoke()
            captureSoftwareBitmapApi30()
        }
        try {
            useFrame(raw)
        } finally {
            raw.recycle()
        }
    }

    internal fun sampleScreenshot(raw: Bitmap): ScreenSample {
        val ratio = 256.0 / max(raw.width, raw.height)
        val width = max(1, (raw.width * ratio).roundToInt())
        val height = max(1, (raw.height * ratio).roundToInt())
        val scaled = Bitmap.createScaledBitmap(raw, width, height, true)
        try {
            val pixels = IntArray(width * height)
            scaled.getPixels(pixels, 0, width, 0, 0, width, height)
            return ScreenSample(width, height, pixels)
        } finally {
            if (scaled !== raw) scaled.recycle()
        }
    }

    internal fun encodeScreenshot(
        raw: Bitmap,
        withSom: Boolean,
        withGrid: Boolean?,
        maxWidth: Int
    ): CapturedScreenshot {
        val (screenW, screenH, _) = getScreenMetrics()
        val snapshot = if (withSom) dumpUiTree(interactiveOnly = true, maxNodes = 80) else null
        val fgPkg = snapshot?.packageName ?: getForegroundPackage()
        val imeVisible = snapshot?.imeVisible ?: isImeVisible()
        val interactiveCount = snapshot?.nodes?.count { it.isInteractive } ?: 0
        val effectiveGrid = withGrid ?: (!withSom || interactiveCount < 5)
        val targetMaxWidth = maxWidth.coerceIn(320, 2160)
        val scaled = if (raw.width > targetMaxWidth) {
            val ratio = targetMaxWidth.toFloat() / raw.width.toFloat()
            Bitmap.createScaledBitmap(raw, targetMaxWidth, max(1, (raw.height * ratio).roundToInt()), true)
        } else {
            raw
        }
        try {
            if (effectiveGrid) drawCoordinateGrid(scaled)
            if (withSom && snapshot != null && interactiveCount > 0) drawSetOfMark(scaled, snapshot)
            if (effectiveGrid || withSom) drawRecentTapMarker(scaled)
            val jpeg = compressJpegWithinBudget(scaled, MAX_SCREENSHOT_BYTES)
            return CapturedScreenshot(
                jpegBytes = jpeg,
                width = scaled.width,
                height = scaled.height,
                screenWidth = screenW,
                screenHeight = screenH,
                packageName = fgPkg,
                imeVisible = imeVisible,
                snapshotId = snapshot?.snapshotId.orEmpty(),
                nodeCount = snapshot?.nodes?.size ?: 0,
                somApplied = withSom && interactiveCount > 0,
                gridApplied = effectiveGrid
            )
        } finally {
            if (scaled !== raw) scaled.recycle()
        }
    }

    @RequiresApi(Build.VERSION_CODES.R)
    @OptIn(ExperimentalCoroutinesApi::class)
    private suspend fun captureSoftwareBitmapApi30(): Bitmap =
        withTimeoutOrNull(8000L) {
            suspendCancellableCoroutine { continuation ->
                takeScreenshot(
                    Display.DEFAULT_DISPLAY,
                    mainExecutor,
                    object : TakeScreenshotCallback {
                        override fun onSuccess(screenshot: android.accessibilityservice.AccessibilityService.ScreenshotResult) {
                            try {
                                screenshot.hardwareBuffer.use { buffer ->
                                    if (!continuation.isActive) return
                                    val hardware = Bitmap.wrapHardwareBuffer(buffer, screenshot.colorSpace)
                                        ?: throw ControlException(500, "screenshot_failed", "Failed to wrap hardware buffer.")
                                    try {
                                        val software = hardware.copy(Bitmap.Config.ARGB_8888, true)
                                            ?: throw ControlException(500, "screenshot_failed", "Failed to copy screenshot bitmap.")
                                        continuation.resume(software) { software.recycle() }
                                    } finally {
                                        hardware.recycle()
                                    }
                                }
                            } catch (error: Exception) {
                                continuation.resumeWithException(error)
                            }
                        }

                        override fun onFailure(errorCode: Int) {
                            val rateLimited = errorCode == ERROR_TAKE_SCREENSHOT_INTERVAL_TIME_SHORT
                            continuation.resumeWithException(ControlException(
                                if (rateLimited) 429 else 500,
                                if (rateLimited) "screenshot_rate_limited" else "screenshot_failed",
                                "System takeScreenshot failed (code=$errorCode)."
                            ))
                        }
                    }
                )
            }
        } ?: throw ControlException(504, "screenshot_timeout", "Timed out waiting for system screenshot.")

    private fun drawCoordinateGrid(bitmap: Bitmap) {
        val w = bitmap.width.toFloat()
        val h = bitmap.height.toFloat()
        val canvas = Canvas(bitmap)

        val majorPaint = Paint(Paint.ANTI_ALIAS_FLAG).apply {
            style = Paint.Style.STROKE
            strokeWidth = max(1.5f, w / 640f)
            color = Color.argb(125, 0, 229, 255) // translucent cyan
        }
        val minorPaint = Paint(Paint.ANTI_ALIAS_FLAG).apply {
            style = Paint.Style.STROKE
            strokeWidth = max(1f, w / 960f)
            color = Color.argb(65, 255, 214, 0) // faint amber 50-unit helper lines
        }
        val pillPaint = Paint(Paint.ANTI_ALIAS_FLAG).apply {
            style = Paint.Style.FILL
            color = Color.argb(195, 16, 18, 24)
        }
        val labelPaint = Paint(Paint.ANTI_ALIAS_FLAG).apply {
            color = Color.argb(245, 0, 238, 255)
            textSize = max(16f, w / 52f)
            typeface = Typeface.create(Typeface.MONOSPACE, Typeface.BOLD)
        }
        val minorLabelPaint = Paint(Paint.ANTI_ALIAS_FLAG).apply {
            color = Color.argb(225, 255, 224, 90)
            textSize = max(14f, w / 62f)
            typeface = Typeface.create(Typeface.MONOSPACE, Typeface.BOLD)
        }

        fun drawPillLabel(text: String, cx: Float, cy: Float, tp: Paint) {
            val tw = tp.measureText(text)
            val fm = tp.fontMetrics
            val th = fm.descent - fm.ascent
            val padH = 5f
            val padV = 2f
            val l = (cx - tw / 2f - padH).coerceIn(2f, max(2f, w - tw - padH * 2f - 2f))
            val t = (cy - th / 2f - padV).coerceIn(2f, max(2f, h - th - padV * 2f - 2f))
            val rect = RectF(l, t, l + tw + padH * 2f, t + th + padV * 2f)
            canvas.drawRoundRect(rect, 5f, 5f, pillPaint)
            canvas.drawText(text, l + padH, t + padV - fm.ascent, tp)
        }

        // Vertical lines every 100 norm units (100..900)
        for (gx in 100..900 step 100) {
            val x = w * gx / 1000f
            canvas.drawLine(x, 0f, x, h, majorPaint)
            drawPillLabel(gx.toString(), x, max(22f, h * 0.015f), labelPaint)
            drawPillLabel(gx.toString(), x, h - max(22f, h * 0.015f), labelPaint)
        }

        // Horizontal lines every 50 norm units (50..950): 100s major cyan, 50s subtle amber
        for (gy in 50..950 step 50) {
            val y = h * gy / 1000f
            val isMajor = gy % 100 == 0
            canvas.drawLine(0f, y, w, y, if (isMajor) majorPaint else minorPaint)
            val tp = if (isMajor) labelPaint else minorLabelPaint
            drawPillLabel(gy.toString(), max(28f, w * 0.032f), y, tp)
            if (isMajor) {
                drawPillLabel(gy.toString(), w - max(28f, w * 0.032f), y, tp)
            }
        }
    }

    private fun drawRecentTapMarker(bitmap: Bitmap) {
        val marker = lastTapRef.get() ?: return
        if (System.currentTimeMillis() - marker.timestampMs > RECENT_TAP_MARKER_TTL_MS) return
        val w = bitmap.width.toFloat()
        val h = bitmap.height.toFloat()
        val x = w * marker.normX / 1000f
        val y = h * marker.normY / 1000f
        val r = max(14f, w / 55f)
        val canvas = Canvas(bitmap)

        val ringPaint = Paint(Paint.ANTI_ALIAS_FLAG).apply {
            style = Paint.Style.STROKE
            strokeWidth = max(3f, w / 280f)
            color = Color.argb(245, 0, 255, 136)
        }
        val crossPaint = Paint(Paint.ANTI_ALIAS_FLAG).apply {
            style = Paint.Style.STROKE
            strokeWidth = max(2f, w / 360f)
            color = Color.argb(245, 0, 255, 136)
        }
        canvas.drawCircle(x, y, r, ringPaint)
        canvas.drawLine(x - r * 1.4f, y, x + r * 1.4f, y, crossPaint)
        canvas.drawLine(x, y - r * 1.4f, x, y + r * 1.4f, crossPaint)

        val tag = "last(${marker.normX},${marker.normY})"
        val tp = Paint(Paint.ANTI_ALIAS_FLAG).apply {
            color = Color.argb(255, 0, 255, 136)
            textSize = max(15f, w / 56f)
            typeface = Typeface.create(Typeface.MONOSPACE, Typeface.BOLD)
        }
        val bg = Paint(Paint.ANTI_ALIAS_FLAG).apply {
            style = Paint.Style.FILL
            color = Color.argb(215, 16, 18, 24)
        }
        val tw = tp.measureText(tag)
        val fm = tp.fontMetrics
        val th = fm.descent - fm.ascent
        val lx = (x + r + 6f).coerceIn(4f, max(4f, w - tw - 14f))
        val ly = (y - th / 2f - 4f).coerceIn(4f, max(4f, h - th - 10f))
        canvas.drawRoundRect(RectF(lx, ly, lx + tw + 10f, ly + th + 6f), 6f, 6f, bg)
        canvas.drawText(tag, lx + 5f, ly + 3f - fm.ascent, tp)
    }

    private fun drawSetOfMark(bitmap: Bitmap, snapshot: UiSnapshot) {
        if (snapshot.screenWidth <= 0 || snapshot.screenHeight <= 0) return
        val canvas = Canvas(bitmap)
        val scaleX = bitmap.width.toFloat() / snapshot.screenWidth.toFloat()
        val scaleY = bitmap.height.toFloat() / snapshot.screenHeight.toFloat()

        val boxPaint = Paint(Paint.ANTI_ALIAS_FLAG).apply {
            style = Paint.Style.STROKE
            strokeWidth = max(2f, bitmap.width / 360f)
            color = Color.argb(230, 229, 57, 53)
        }
        val tagBgPaint = Paint(Paint.ANTI_ALIAS_FLAG).apply {
            style = Paint.Style.FILL
            color = Color.argb(235, 211, 47, 47)
        }
        val textPaint = Paint(Paint.ANTI_ALIAS_FLAG).apply {
            color = Color.WHITE
            textSize = max(18f, bitmap.width / 42f)
            typeface = Typeface.create(Typeface.DEFAULT, Typeface.BOLD)
        }

        val padH = max(5f, textPaint.textSize * 0.3f)
        val padV = max(3f, textPaint.textSize * 0.18f)
        val fm = textPaint.fontMetrics
        val textHeight = fm.descent - fm.ascent

        for (node in snapshot.nodes) {
            if (!node.isInteractive) continue
            val l = node.left * scaleX
            val t = node.top * scaleY
            val r = node.right * scaleX
            val b = node.bottom * scaleY
            if (r - l < 4f || b - t < 4f) continue

            canvas.drawRect(l, t, r, b, boxPaint)

            val label = node.ref.toString()
            val textW = textPaint.measureText(label)
            val tagW = textW + padH * 2f
            val tagH = textHeight + padV * 2f
            val tagL = l.coerceIn(0f, max(0f, bitmap.width - tagW))
            val tagT = t.coerceIn(0f, max(0f, bitmap.height - tagH))
            val tagRect = RectF(tagL, tagT, tagL + tagW, tagT + tagH)
            canvas.drawRoundRect(tagRect, 6f, 6f, tagBgPaint)
            canvas.drawText(label, tagL + padH, tagT + padV - fm.ascent, textPaint)
        }
    }

    private fun compressJpegWithinBudget(bitmap: Bitmap, maxBytes: Int): ByteArray {
        val qualities = intArrayOf(82, 68, 55, 42)
        var lastBytes = ByteArray(0)
        for (q in qualities) {
            val out = ByteArrayOutputStream()
            bitmap.compress(Bitmap.CompressFormat.JPEG, q, out)
            lastBytes = out.toByteArray()
            if (lastBytes.size <= maxBytes) {
                return lastBytes
            }
        }
        return lastBytes
    }

    private fun recycleCompat(node: AccessibilityNodeInfo?) {
        if (node == null) return
        if (Build.VERSION.SDK_INT < Build.VERSION_CODES.TIRAMISU) {
            @Suppress("DEPRECATION")
            runCatching { node.recycle() }
        }
    }

    companion object {
        private const val DEFAULT_MAX_NODES = 120
        private const val MAX_TREE_DEPTH = 48
        private const val MAX_VISITED_NODES = 2000
        private const val MAX_SCREENSHOT_BYTES = 1024 * 1024
        private const val KEEP_SCREEN_ON_IDLE_MS = 60_000L
        private const val RECENT_TAP_MARKER_TTL_MS = 10_000L

        @Volatile
        private var serviceInstance: MassAccessibilityService? = null

        private val _isConnected = MutableStateFlow(false)
        val isConnected: StateFlow<Boolean> = _isConnected.asStateFlow()

        fun instance(): MassAccessibilityService? = serviceInstance

        fun isEnabledInSettings(context: Context): Boolean {
            if (serviceInstance != null) return true
            val enabled = runCatching {
                Settings.Secure.getString(context.contentResolver, Settings.Secure.ENABLED_ACCESSIBILITY_SERVICES)
            }.getOrNull().orEmpty()
            val expectedShort = "${context.packageName}/.control.MassAccessibilityService"
            val expectedFull = "${context.packageName}/${MassAccessibilityService::class.java.name}"
            return enabled.split(':').any { entry ->
                entry.equals(expectedShort, ignoreCase = true) || entry.equals(expectedFull, ignoreCase = true)
            }
        }
    }
}
