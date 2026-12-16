package com.afinn.mass.control

import android.app.KeyguardManager
import android.content.Context
import android.os.Build
import android.os.PowerManager
import android.os.SystemClock
import android.util.Log
import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.CoroutineExceptionHandler
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.cancel
import kotlinx.coroutines.coroutineScope
import kotlinx.coroutines.isActive
import kotlinx.coroutines.sync.Mutex
import kotlinx.coroutines.sync.withLock
import kotlinx.coroutines.withTimeoutOrNull
import kotlinx.coroutines.delay
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.asStateFlow
import kotlinx.coroutines.launch
import org.json.JSONArray
import org.json.JSONObject
import java.io.BufferedInputStream
import java.io.ByteArrayOutputStream
import java.io.IOException
import java.io.OutputStream
import java.net.InetAddress
import java.net.ServerSocket
import java.net.Socket
import java.net.SocketTimeoutException
import java.net.URLDecoder
import java.nio.charset.StandardCharsets
import java.util.UUID
import kotlin.math.roundToInt

object DeviceControlServer {
    const val DEFAULT_HOST = "127.0.0.1"
    const val DEFAULT_PORT = 15338
    private const val TAG = "DeviceControlServer"
    private const val MAX_BODY_BYTES = 1024 * 1024
    private const val SOCKET_READ_TIMEOUT_MS = 15_000

    private val exceptionHandler = CoroutineExceptionHandler { _, throwable ->
        if (throwable !is IOException && throwable !is CancellationException) {
            Log.w(TAG, "Unhandled control server coroutine error", throwable)
        }
    }

    private val lock = Any()
    private val controlWrites = Mutex()
    private val writePaths = setOf("/tap", "/long-press", "/swipe", "/input", "/key", "/app/open", "/app/return", "/batch")
    private const val SAMPLE_INTERVAL_MS = 500L
    private const val FRAME_TTL_MS = 5 * 60 * 1000L
    private const val FRAME_LIMIT = 32
    private val screenFrames = linkedMapOf<FrameKey, ScreenFrame>()
    private var serverSocket: ServerSocket? = null
    private var scope: CoroutineScope? = null
    private var appContext: Context? = null

    private val _isRunning = MutableStateFlow(false)
    val isRunning: StateFlow<Boolean> = _isRunning.asStateFlow()

    fun start(context: Context, port: Int = DEFAULT_PORT) {
        synchronized(lock) {
            if (serverSocket != null && _isRunning.value) return
            appContext = context.applicationContext
            val ss = runCatching {
                ServerSocket(port, 32, InetAddress.getByName(DEFAULT_HOST)).apply {
                    reuseAddress = true
                }
            }.getOrNull() ?: return
            val s = CoroutineScope(SupervisorJob() + Dispatchers.IO + exceptionHandler)
            serverSocket = ss
            scope = s
            _isRunning.value = true

            s.launch {
                try {
                    while (!ss.isClosed) {
                        val client = try {
                            ss.accept()
                        } catch (_: Throwable) {
                            break
                        }
                        s.launch {
                            handleClient(client)
                        }
                    }
                } finally {
                    _isRunning.value = false
                }
            }
        }
    }

    fun stop() {
        synchronized(lock) {
            val ss = serverSocket
            serverSocket = null
            val s = scope
            scope = null
            _isRunning.value = false
            runCatching { ss?.close() }
            runCatching { s?.cancel() }
            DeviceControlAuthorizer.clearAll()
            MassAccessibilityService.instance()?.clearKeepScreenOn()
        }
    }

    private suspend fun handleClient(socket: Socket) {
        try {
            socket.use { sock ->
                sock.soTimeout = SOCKET_READ_TIMEOUT_MS
                val input = BufferedInputStream(sock.getInputStream())
                val output = sock.getOutputStream()

                val req = when (val parsed = readHttpRequest(input)) {
                    is ReadRequestResult.Eof -> return
                    is ReadRequestResult.Malformed -> {
                        writeJson(output, 400, errorJson("bad_request", parsed.reason))
                        return
                    }
                    is ReadRequestResult.Ok -> parsed.request
                }

                try {
                    if (req.method == "POST" && (req.path == "/batch" || req.path == "/wait-change")) {
                        watchDisconnect(sock, input) { dispatchRequest(req, output) }
                    } else {
                        dispatchRequest(req, output)
                    }
                } catch (e: CancellationException) {
                    throw e
                } catch (e: IOException) {
                    // Client disconnected/reset socket before response completed.
                } catch (e: ControlException) {
                    writeJson(output, e.httpStatus, errorJson(e.code, e.message))
                } catch (t: Throwable) {
                    writeJson(output, 500, errorJson("internal_error", t.message ?: "Unexpected control server error."))
                }
            }
        } catch (e: CancellationException) {
            throw e
        } catch (_: IOException) {
            // Normal client disconnect, broken pipe, or connection reset.
        } catch (t: Throwable) {
            Log.w(TAG, "Client handler error", t)
        }
    }

    private suspend fun watchDisconnect(
        socket: Socket,
        input: BufferedInputStream,
        block: suspend () -> Unit
    ) = coroutineScope {
        socket.soTimeout = 250
        val request = launch { block() }
        val reader = launch {
            while (isActive) {
                try {
                    // These endpoints use one request per connection. EOF or more input ends it.
                    input.read()
                    request.cancel()
                    break
                } catch (_: SocketTimeoutException) {
                    continue
                } catch (_: IOException) {
                    request.cancel()
                    break
                }
            }
        }
        try {
            request.join()
        } finally {
            reader.cancel()
        }
    }

    private suspend fun dispatchRequest(req: HttpRequest, output: OutputStream) {
        if (req.method == "POST" && req.path in writePaths) {
            controlWrites.withLock { routeRequest(req, output) }
        } else {
            routeRequest(req, output)
        }
    }

    private suspend fun routeRequest(req: HttpRequest, output: OutputStream) {
        val ctx = appContext ?: throw ControlException(500, "not_initialized", "Control server context unavailable.")
        val headerSessionId = req.headers["x-mass-session-id"]

        when {
            req.method == "GET" && req.path == "/status" -> {
                val svc = MassAccessibilityService.instance()
                if (svc != null) {
                    writeJson(output, 200, svc.buildStatusJson(ctx))
                } else {
                    val pm = ctx.getSystemService(Context.POWER_SERVICE) as PowerManager
                    val km = ctx.getSystemService(Context.KEYGUARD_SERVICE) as KeyguardManager
                    val json = JSONObject().apply {
                        put("ok", true)
                        put("accessibility_enabled", false)
                        put("api_level", Build.VERSION.SDK_INT)
                        put("screenshot_supported", Build.VERSION.SDK_INT >= Build.VERSION_CODES.R)
                        put("screen_on", pm.isInteractive)
                        put("device_locked", km.isKeyguardLocked)
                        put("notifications_enabled", DeviceNotifier.areNotificationsEnabled(ctx))
                        put("active_session_authorizations", DeviceControlAuthorizer.authorizedEntryCount())
                        put("hint", "Please enable 'MASS 本机自控助手' in Android Accessibility Settings.")
                    }
                    writeJson(output, 200, json)
                }
            }

            req.method == "GET" && req.path == "/apps" -> {
                val query = req.query["query"].orEmpty()
                val apps = AppLauncher.listLaunchableApps(ctx, query)
                val arr = JSONArray()
                for (app in apps) {
                    arr.put(app.toJson())
                }
                val json = JSONObject().apply {
                    put("ok", true)
                    put("count", apps.size)
                    put("apps", arr)
                }
                writeJson(output, 200, json)
            }

            req.method == "GET" && req.path == "/ui" -> {
                val svc = requireReadyService()
                val fgPkg = svc.getForegroundPackage()
                requireAuthorization(svc, headerSessionId, fgPkg, "", "读取当前界面结构")
                val interactiveOnly = req.query["interactive_only"]?.lowercase() != "false"
                val maxNodes = req.query["max_nodes"]?.toIntOrNull() ?: 120
                val snap = svc.dumpUiTree(interactiveOnly = interactiveOnly, maxNodes = maxNodes)
                writeJson(output, 200, snap.toJson())
            }

            req.method == "POST" && req.path == "/screenshot" -> {
                val target = screenTarget(headerSessionId)
                val options = screenshotOptions(parseJsonBody(req.body))
                writeScreen(output, target, captureScreen(target, options))
            }

            req.method == "POST" && req.path == "/batch" -> {
                batch(parseJsonBody(req.body), headerSessionId, output)
            }

            req.method == "POST" && req.path == "/wait-change" -> {
                waitForScreenChange(parseJsonBody(req.body), headerSessionId, output)
            }

            req.method == "POST" && (req.path == "/tap" || req.path == "/long-press") -> {
                val svc = requireReadyService()
                val body = parseJsonBody(req.body)
                val isLong = req.path == "/long-press"
                val defaultDur = if (isLong) 800L else 60L
                val durationMs = body.optLong("duration_ms", defaultDur).coerceIn(30L, 4000L)
                val ref = if (body.has("ref") && !body.isNull("ref")) body.optInt("ref") else null
                val snapshotId = body.optString("snapshot_id", "").ifBlank { null }
                val textQuery = body.optString("text", "").ifBlank { null }
                val resIdQuery = body.optString("id", "").ifBlank { null }
                val hasXY = body.has("x") && body.has("y") && !body.isNull("x") && !body.isNull("y")
                val hasNorm = body.has("norm_x") && body.has("norm_y") && !body.isNull("norm_x") && !body.isNull("norm_y")

                val verb = if (isLong) "长按" else "点击"
                val summary = when {
                    ref != null -> {
                        val cachedLabel = svc.lastSnapshot()?.nodes?.firstOrNull { it.ref == ref }?.displayLabel()
                        if (!cachedLabel.isNullOrBlank()) "$verb「$cachedLabel」(#$ref)" else "${verb}控件 #$ref"
                    }
                    textQuery != null -> "$verb「${textQuery.take(30)}」"
                    resIdQuery != null -> "${verb}控件 $resIdQuery"
                    hasXY -> "${verb}坐标 (${body.optDouble("x").roundToInt()}, ${body.optDouble("y").roundToInt()})"
                    hasNorm -> "${verb}归一化坐标 (${body.optDouble("norm_x").roundToInt()}, ${body.optDouble("norm_y").roundToInt()})"
                    else -> throw ControlException(400, "bad_request", "Provide one of ref, text, id, (x,y), or (norm_x,norm_y).")
                }

                val fgPkg = svc.getForegroundPackage()
                requireAuthorization(svc, headerSessionId, fgPkg, "", summary)

                val (tx, ty, targetLabel) = when {
                    hasXY -> Triple(body.optDouble("x").toFloat(), body.optDouble("y").toFloat(), "xy")
                    hasNorm -> {
                        val (sw, sh, _) = svc.getScreenMetrics()
                        val nx = body.optDouble("norm_x").coerceIn(0.0, 1000.0)
                        val ny = body.optDouble("norm_y").coerceIn(0.0, 1000.0)
                        Triple((nx / 1000.0 * sw).toFloat(), (ny / 1000.0 * sh).toFloat(), "norm")
                    }
                    else -> {
                        val node = svc.resolveNodeFromSnapshot(ref, snapshotId, textQuery, resIdQuery)
                        Triple(node.centerX.toFloat(), node.centerY.toFloat(), node.displayLabel())
                    }
                }

                val dispatched = svc.dispatchTap(tx, ty, durationMs)
                if (!dispatched) {
                    throw ControlException(500, "gesture_failed", "System rejected or cancelled gesture dispatch.")
                }
                val (sw, sh, _) = svc.getScreenMetrics()
                val resNormX = if (sw > 0) ((tx / sw.toFloat()) * 1000f).roundToInt().coerceIn(0, 1000) else 0
                val resNormY = if (sh > 0) ((ty / sh.toFloat()) * 1000f).roundToInt().coerceIn(0, 1000) else 0
                writeJson(
                    output,
                    200,
                    JSONObject().apply {
                        put("ok", true)
                        put("action", if (isLong) "long_press" else "tap")
                        put("x", tx.roundToInt())
                        put("y", ty.roundToInt())
                        put("norm_x", resNormX)
                        put("norm_y", resNormY)
                        put("duration_ms", durationMs)
                        put("target", targetLabel)
                        put("ime_visible", svc.isImeVisible())
                    }
                )
            }

            req.method == "POST" && req.path == "/swipe" -> {
                val svc = requireReadyService()
                val body = parseJsonBody(req.body)
                var direction = body.optString("direction", "").trim().lowercase()
                val untilText = body.optString("until_text", "").trim()
                val maxSteps = body.optInt("max_steps", 6).coerceIn(1, 15)
                val fling = body.optBoolean("fling", false)
                val defaultDuration = if (fling) {
                    SwipePlanner.DEFAULT_FLING_DURATION_MS
                } else {
                    SwipePlanner.DEFAULT_PRECISE_DURATION_MS
                }
                val durationMs = if (body.has("duration_ms") && !body.isNull("duration_ms")) {
                    body.optLong("duration_ms", defaultDuration).coerceIn(50L, 4000L)
                } else {
                    defaultDuration
                }
                val holdEndMs = if (fling) {
                    0L
                } else if (body.has("hold_end_ms") && !body.isNull("hold_end_ms")) {
                    body.optLong("hold_end_ms", SwipePlanner.DEFAULT_PRECISE_HOLD_END_MS).coerceIn(0L, 400L)
                } else {
                    SwipePlanner.DEFAULT_PRECISE_HOLD_END_MS
                }
                val ref = if (body.has("ref") && !body.isNull("ref")) body.optInt("ref") else null
                val snapshotId = body.optString("snapshot_id", "").ifBlank { null }
                val (sw, sh, _) = svc.getScreenMetrics()

                val container = if (ref != null) {
                    val node = svc.resolveNodeFromSnapshot(
                        ref = ref,
                        snapshotId = snapshotId,
                        textQuery = null,
                        resIdQuery = null
                    )
                    SwipeContainerBounds(
                        left = node.left,
                        top = node.top,
                        right = node.right,
                        bottom = node.bottom,
                        label = node.displayLabel()
                    )
                } else {
                    null
                }

                if (direction.isEmpty() && untilText.isNotEmpty()) {
                    direction = "down"
                }

                val planned = if (direction.isNotEmpty()) {
                    val dist = if (body.has("distance") && !body.isNull("distance")) {
                        body.optDouble("distance", SwipePlanner.DEFAULT_PRECISE_DISTANCE)
                    } else {
                        SwipePlanner.DEFAULT_PRECISE_DISTANCE
                    }
                    SwipePlanner.planDirectionalSwipe(
                        screenWidth = sw,
                        screenHeight = sh,
                        direction = direction,
                        distance = dist,
                        container = container
                    )
                } else if (body.has("x1") && body.has("y1") && body.has("x2") && body.has("y2")) {
                    val sx1 = body.optDouble("x1").toFloat()
                    val sy1 = body.optDouble("y1").toFloat()
                    val sx2 = body.optDouble("x2").toFloat()
                    val sy2 = body.optDouble("y2").toFloat()
                    PlannedSwipe(
                        sx1,
                        sy1,
                        sx2,
                        sy2,
                        "滑动屏幕 (${sx1.roundToInt()},${sy1.roundToInt()} → ${sx2.roundToInt()},${sy2.roundToInt()})"
                    )
                } else {
                    throw ControlException(400, "bad_request", "Provide either direction or (x1,y1,x2,y2).")
                }

                val fgPkg = svc.getForegroundPackage()
                val authSummary = if (untilText.isNotEmpty()) {
                    "${planned.summary}查找「${untilText.take(24)}」"
                } else {
                    planned.summary
                }
                requireAuthorization(svc, headerSessionId, fgPkg, "", authSummary)

                if (untilText.isNotEmpty()) {
                    var snap = svc.dumpUiTree(interactiveOnly = false, maxNodes = 250)
                    var matchedNode = SwipePlanner.findMatchingNode(snap, untilText)
                    var stepsDone = 0
                    var stopReason = if (matchedNode != null) "matched" else "max_steps_reached"
                    if (matchedNode == null) {
                        var prevFp = SwipePlanner.uiFingerprint(snap)
                        for (step in 1..maxSteps) {
                            if (DeviceControlAuthorizer.isEmergencyStopped(headerSessionId.orEmpty())) {
                                throw ControlException(
                                    403,
                                    "emergency_stopped",
                                    "User pressed Emergency Stop for this session."
                                )
                            }
                            val ok = svc.dispatchSwipe(
                                planned.x1,
                                planned.y1,
                                planned.x2,
                                planned.y2,
                                durationMs,
                                holdEndMs
                            )
                            if (!ok) {
                                throw ControlException(500, "gesture_failed", "System rejected or cancelled swipe gesture.")
                            }
                            stepsDone = step
                            delay(150L)
                            snap = svc.dumpUiTree(interactiveOnly = false, maxNodes = 250)
                            matchedNode = SwipePlanner.findMatchingNode(snap, untilText)
                            if (matchedNode != null) {
                                stopReason = "matched"
                                break
                            }
                            val curFp = SwipePlanner.uiFingerprint(snap)
                            if (snap.nodes.isNotEmpty() && curFp == prevFp) {
                                stopReason = "boundary_reached"
                                break
                            }
                            prevFp = curFp
                        }
                    }
                    writeJson(
                        output,
                        200,
                        JSONObject().apply {
                            put("ok", true)
                            put("found", matchedNode != null)
                            put("steps", stepsDone)
                            put("stop_reason", stopReason)
                            put("snapshot_id", snap.snapshotId)
                            if (matchedNode != null) {
                                put("matched_node", matchedNode.toJson())
                            }
                            put("x1", planned.x1.roundToInt())
                            put("y1", planned.y1.roundToInt())
                            put("x2", planned.x2.roundToInt())
                            put("y2", planned.y2.roundToInt())
                            put("duration_ms", durationMs)
                            put("hold_end_ms", holdEndMs)
                            put("fling", fling)
                        }
                    )
                } else {
                    val beforeSnap = if (direction.isNotEmpty()) {
                        svc.dumpUiTree(interactiveOnly = false, maxNodes = 200)
                    } else {
                        null
                    }
                    val ok = svc.dispatchSwipe(
                        planned.x1,
                        planned.y1,
                        planned.x2,
                        planned.y2,
                        durationMs,
                        holdEndMs
                    )
                    if (!ok) {
                        throw ControlException(500, "gesture_failed", "System rejected or cancelled swipe gesture.")
                    }
                    var changed: Boolean? = null
                    var afterSnapshotId: String? = null
                    if (beforeSnap != null && beforeSnap.nodes.isNotEmpty()) {
                        delay(80L)
                        val afterSnap = svc.dumpUiTree(interactiveOnly = false, maxNodes = 200)
                        changed = SwipePlanner.uiFingerprint(afterSnap) != SwipePlanner.uiFingerprint(beforeSnap)
                        afterSnapshotId = afterSnap.snapshotId
                    }
                    writeJson(
                        output,
                        200,
                        JSONObject().apply {
                            put("ok", true)
                            put("x1", planned.x1.roundToInt())
                            put("y1", planned.y1.roundToInt())
                            put("x2", planned.x2.roundToInt())
                            put("y2", planned.y2.roundToInt())
                            put("duration_ms", durationMs)
                            put("hold_end_ms", holdEndMs)
                            put("fling", fling)
                            if (changed != null) {
                                put("changed", changed)
                            }
                            if (!afterSnapshotId.isNullOrBlank()) {
                                put("snapshot_id", afterSnapshotId)
                            }
                        }
                    )
                }
            }

            req.method == "POST" && req.path == "/input" -> {
                val svc = requireReadyService()
                val body = parseJsonBody(req.body)
                if (!body.has("text")) {
                    throw ControlException(400, "bad_request", "Missing required field 'text'.")
                }
                val text = body.optString("text", "")
                val ref = if (body.has("ref") && !body.isNull("ref")) body.optInt("ref") else null
                val snapshotId = body.optString("snapshot_id", "").ifBlank { null }
                val hasXY = body.has("x") && body.has("y") && !body.isNull("x") && !body.isNull("y")
                val hasNorm = body.has("norm_x") && body.has("norm_y") && !body.isNull("norm_x") && !body.isNull("norm_y")
                val clear = body.optBoolean("clear", false)
                val enter = body.optBoolean("enter", false)

                val fgPkg = svc.getForegroundPackage()
                val summary = if (ref != null) {
                    "向控件 #$ref 输入文本（${text.length} 字符）"
                } else {
                    "输入文本（${text.length} 字符）"
                }
                requireAuthorization(svc, headerSessionId, fgPkg, "", summary)

                var tapX: Float? = null
                var tapY: Float? = null
                if (hasXY) {
                    tapX = body.optDouble("x").toFloat()
                    tapY = body.optDouble("y").toFloat()
                } else if (hasNorm) {
                    val (sw, sh, _) = svc.getScreenMetrics()
                    val nx = body.optDouble("norm_x").coerceIn(0.0, 1000.0)
                    val ny = body.optDouble("norm_y").coerceIn(0.0, 1000.0)
                    tapX = (nx / 1000.0 * sw).toFloat()
                    tapY = (ny / 1000.0 * sh).toFloat()
                }
                val result = svc.inputText(
                    text = text,
                    ref = ref,
                    snapshotId = snapshotId,
                    tapX = tapX,
                    tapY = tapY,
                    clear = clear,
                    enter = enter
                )
                writeJson(output, 200, result)
            }

            req.method == "POST" && req.path == "/key" -> {
                val svc = requireReadyService()
                val body = parseJsonBody(req.body)
                val key = body.optString("key", "").trim()
                if (key.isEmpty()) {
                    throw ControlException(400, "bad_request", "Missing required field 'key'.")
                }
                val fgPkg = svc.getForegroundPackage()
                val isEscapeKey = key.equals("back", ignoreCase = true) || key.equals("home", ignoreCase = true)
                requireAuthorization(svc, headerSessionId, fgPkg, "", "按下按键：$key", allowOnSensitiveScreen = isEscapeKey)
                val ok = svc.performKeyAction(key)
                if (!ok) {
                    throw ControlException(500, "key_failed", "Failed to perform key action '$key'.")
                }
                writeJson(output, 200, JSONObject().put("ok", true).put("key", key))
            }

            req.method == "POST" && req.path == "/app/return" -> {
                val svc = MassAccessibilityService.instance()
                    ?: throw ControlException(503, "accessibility_not_enabled", "MASS Accessibility Service is not enabled.")
                val sessionId = DeviceControlAuthorizer.resolveSessionId(headerSessionId)
                DeviceControlAuthorizer.consumeDeviceControlled(sessionId)
                val returned = svc.bringMassToForeground()
                writeJson(output, 200, JSONObject().put("ok", returned).put("package", ctx.packageName))
            }

            req.method == "POST" && req.path == "/app/open" -> {
                val svc = requireReadyService()
                val body = parseJsonBody(req.body)
                val target = body.optString("target", "")
                    .ifBlank { body.optString("package", "") }
                    .ifBlank { body.optString("query", "") }
                    .trim()
                if (target.isEmpty()) {
                    throw ControlException(400, "bad_request", "Missing required field 'target' (package name or app name).")
                }
                val app = AppLauncher.resolveTargetPackage(ctx, target)
                    ?: throw ControlException(404, "app_not_found", "No launchable app matched '$target'. Run `android-ctl app list` to inspect installed apps.")
                requireAuthorization(svc, headerSessionId, app.packageName, app.label, "打开应用「${app.label}」")
                val launched = AppLauncher.launchPackage(ctx, app.packageName)
                if (!launched) {
                    throw ControlException(500, "launch_failed", "Failed to launch app '${app.packageName}'.")
                }
                delay(350L)
                writeJson(
                    output,
                    200,
                    JSONObject().apply {
                        put("ok", true)
                        put("package", app.packageName)
                        put("label", app.label)
                    }
                )
            }

            req.method == "POST" && req.path == "/wait" -> {
                val svc = requireReadyService()
                val body = parseJsonBody(req.body)
                val wantText = body.optString("text", "").trim()
                val wantPkg = body.optString("package", "").trim()
                val wantIdle = body.optBoolean("idle", false)
                val timeoutSec = body.optDouble("timeout_sec", 10.0).coerceIn(1.0, 30.0)
                if (wantText.isEmpty() && wantPkg.isEmpty() && !wantIdle) {
                    throw ControlException(400, "bad_request", "Provide at least one of 'text', 'package', or 'idle': true.")
                }
                val targetPkg = wantPkg.ifEmpty { svc.getForegroundPackage() }
                val summary = when {
                    wantText.isNotEmpty() -> "等待页面出现「${wantText.take(24)}」"
                    wantPkg.isNotEmpty() -> "等待应用 $wantPkg 切换到前台"
                    else -> "等待界面加载稳定"
                }
                requireAuthorization(svc, headerSessionId, targetPkg, "", summary)

                val startMs = System.currentTimeMillis()
                val deadlineMs = startMs + (timeoutSec * 1000.0).toLong()
                var lastSig = ""
                var stableCount = 0

                while (System.currentTimeMillis() <= deadlineMs) {
                    val fg = svc.getForegroundPackage()
                    if (wantPkg.isNotEmpty() && fg.equals(wantPkg, ignoreCase = true) && wantText.isEmpty() && !wantIdle) {
                        writeJson(
                            output,
                            200,
                            JSONObject()
                                .put("ok", true)
                                .put("matched", true)
                                .put("package", fg)
                                .put("elapsed_ms", System.currentTimeMillis() - startMs)
                        )
                        return
                    }
                    val snap = svc.dumpUiTree(interactiveOnly = false, maxNodes = 160)
                    val pkgOk = wantPkg.isEmpty() || snap.packageName.equals(wantPkg, ignoreCase = true)
                    if (wantText.isNotEmpty()) {
                        val hit = pkgOk && snap.nodes.any {
                            it.text.contains(wantText, ignoreCase = true) ||
                                it.contentDesc.contains(wantText, ignoreCase = true)
                        }
                        if (hit) {
                            writeJson(
                                output,
                                200,
                                JSONObject()
                                    .put("ok", true)
                                    .put("matched", true)
                                    .put("package", snap.packageName)
                                    .put("snapshot_id", snap.snapshotId)
                                    .put("elapsed_ms", System.currentTimeMillis() - startMs)
                            )
                            return
                        }
                    } else if (wantIdle && pkgOk) {
                        val sig = buildString {
                            append(snap.packageName).append('|').append(snap.nodes.size)
                            snap.nodes.take(12).forEach { n ->
                                append('|').append(n.text).append(':').append(n.left).append(',').append(n.top)
                            }
                        }
                        if (sig == lastSig && sig.isNotEmpty()) {
                            stableCount++
                            if (stableCount >= 1) {
                                writeJson(
                                    output,
                                    200,
                                    JSONObject()
                                        .put("ok", true)
                                        .put("matched", true)
                                        .put("package", snap.packageName)
                                        .put("snapshot_id", snap.snapshotId)
                                        .put("elapsed_ms", System.currentTimeMillis() - startMs)
                                )
                                return
                            }
                        } else {
                            lastSig = sig
                            stableCount = 0
                        }
                    }
                    delay(350L)
                }
                throw ControlException(408, "wait_timeout", "Timed out after ${timeoutSec}s waiting for condition.")
            }

            req.method == "POST" && req.path == "/notify" -> {
                val body = parseJsonBody(req.body)
                val title = body.optString("title", "")
                val message = body.optString("body", "")
                val priority = body.optString("priority", "default")
                val tag = body.optString("tag", "")
                val explicitId = if (body.has("id") && !body.isNull("id")) body.optInt("id") else null
                val ongoing = body.optBoolean("ongoing", false)
                val autoCancel = body.optBoolean("auto_cancel", true)
                val res = DeviceNotifier.send(
                    context = ctx,
                    title = title,
                    body = message,
                    priority = priority,
                    tag = tag,
                    explicitId = explicitId,
                    ongoing = ongoing,
                    autoCancel = autoCancel
                )
                writeJson(output, 200, res)
            }

            req.method == "POST" && req.path == "/notify/cancel" -> {
                val body = parseJsonBody(req.body)
                val explicitId = if (body.has("id") && !body.isNull("id")) body.optInt("id") else null
                val tag = body.optString("tag", "")
                val cancelAll = body.optBoolean("all", false)
                val res = DeviceNotifier.cancel(
                    context = ctx,
                    explicitId = explicitId,
                    tag = tag,
                    cancelAll = cancelAll
                )
                writeJson(output, 200, res)
            }

            else -> {
                throw ControlException(404, "not_found", "Unknown endpoint: ${req.method} ${req.path}")
            }
        }
    }

    private data class FrameKey(val sessionId: String, val packageName: String)
    private data class ScreenTarget(
        val service: MassAccessibilityService,
        val key: FrameKey,
        val metrics: Triple<Int, Int, Int>
    )
    private data class ScreenshotOptions(val som: Boolean, val grid: Boolean?, val maxWidth: Int)
    private data class ScreenFrame(
        val id: String,
        val sample: ScreenSample,
        val metrics: Triple<Int, Int, Int>,
        val expiresAt: Long
    )
    private data class ScreenshotFrame(val sample: ScreenSample, val screenshot: CapturedScreenshot)
    private sealed interface BatchAction {
        data class Tap(val x: Double, val y: Double) : BatchAction
        data class Delay(val ms: Long) : BatchAction
        data class Screenshot(val options: ScreenshotOptions) : BatchAction
    }

    internal fun clearScreenFrames(sessionId: String? = null) {
        synchronized(screenFrames) {
            if (sessionId == null) screenFrames.clear()
            else screenFrames.keys.removeAll { it.sessionId == sessionId }
        }
    }

    private fun screenTarget(headerSessionId: String?): ScreenTarget {
        val svc = requireReadyService()
        return ScreenTarget(
            svc,
            FrameKey(DeviceControlAuthorizer.resolveSessionId(headerSessionId), svc.getForegroundPackage()),
            svc.getScreenMetrics()
        )
    }

    private fun checkScreenTarget(target: ScreenTarget, grant: AuthDecision? = null) {
        val svc = requireReadyService()
        val (sessionId, pkg) = target.key
        if (DeviceControlAuthorizer.isEmergencyStopped(sessionId)) {
            throw ControlException(403, "emergency_stopped", "The user stopped device control.")
        }
        if (svc !== target.service || svc.getForegroundPackage() != pkg || svc.getScreenMetrics() != target.metrics) {
            throw ControlException(409, "target_changed", "Foreground app or display changed. Observe the new screen before continuing.")
        }
        val guard = SensitiveScreenGuard.check(pkg, svc.getForegroundActivity(pkg))
        if (guard.blocked) throw ControlException(403, "sensitive_screen_blocked", guard.reason)
        if (grant != null && grant != AuthDecision.ALLOW_ONCE && !DeviceControlAuthorizer.isAuthorized(sessionId, pkg)) {
            throw ControlException(403, "user_denied", "Device control authorization was revoked.")
        }
    }

    private suspend fun authorizeScreen(target: ScreenTarget, summary: String): AuthDecision {
        checkScreenTarget(target)
        val grant = requireAuthorization(target.service, target.key.sessionId, target.key.packageName, "", summary)
        checkScreenTarget(target, grant)
        return grant
    }

    private fun screenshotOptions(body: JSONObject) = ScreenshotOptions(
        body.optBoolean("som", false),
        if (body.has("grid") && !body.isNull("grid")) body.optBoolean("grid") else null,
        body.optInt("max_width", 900)
    )

    private suspend fun captureScreen(target: ScreenTarget, options: ScreenshotOptions): ScreenshotFrame {
        val grant = authorizeScreen(target, "截取当前屏幕画面")
        val svc = target.service
        try {
            return svc.withScreenshotFrame({ checkScreenTarget(target, grant) }) { raw ->
                checkScreenTarget(target, grant)
                val sample = svc.sampleScreenshot(raw)
                val shot = svc.encodeScreenshot(raw, options.som, options.grid, options.maxWidth)
                checkScreenTarget(target, grant)
                ScreenshotFrame(sample, shot)
            }
        } catch (e: ControlException) {
            if (e.code != "screenshot_rate_limited") throw e
            throw ControlException(500, "screenshot_failed", e.message)
        }
    }

    private fun writeScreen(output: OutputStream, target: ScreenTarget, frame: ScreenshotFrame, elapsedMs: Long? = null) {
        val now = SystemClock.elapsedRealtime()
        val id = UUID.randomUUID().toString()
        synchronized(screenFrames) {
            screenFrames.entries.removeAll { it.value.expiresAt <= now }
            screenFrames.remove(target.key)
            if (screenFrames.size >= FRAME_LIMIT) screenFrames.remove(screenFrames.keys.first())
            screenFrames[target.key] = ScreenFrame(id, frame.sample, target.metrics, now + FRAME_TTL_MS)
        }
        val shot = frame.screenshot
        val headers = linkedMapOf(
            "X-Mass-Width" to shot.width.toString(),
            "X-Mass-Height" to shot.height.toString(),
            "X-Mass-Screen-Width" to shot.screenWidth.toString(),
            "X-Mass-Screen-Height" to shot.screenHeight.toString(),
            "X-Mass-Package" to shot.packageName,
            "X-Mass-Ime-Visible" to shot.imeVisible.toString(),
            "X-Mass-Snapshot-Id" to shot.snapshotId,
            "X-Mass-Nodes" to shot.nodeCount.toString(),
            "X-Mass-Som" to shot.somApplied.toString(),
            "X-Mass-Grid" to shot.gridApplied.toString(),
            "X-Mass-Frame-Id" to id
        )
        if (elapsedMs != null) headers["X-Mass-Elapsed-Ms"] = elapsedMs.toString()
        writeBytes(output, 200, "image/jpeg", shot.jpegBytes, headers)
    }

    private fun parseBatch(body: JSONObject): List<BatchAction> {
        fun invalid(): Nothing = throw ControlException(400, "bad_request",
            "Batch requires one or two normalized taps, optional delays up to 1000 ms after taps, and a final screenshot.")
        val actions = body.optJSONArray("actions") ?: invalid()
        if (actions.length() !in 2..5) invalid()
        var taps = 0
        var lastWasTap = false
        return List(actions.length()) { i ->
            val action = actions.optJSONObject(i) ?: invalid()
            val last = i == actions.length() - 1
            when (action.optString("type")) {
                "tap" -> {
                    val x = action.optDouble("norm_x")
                    val y = action.optDouble("norm_y")
                    if (last || ++taps > 2 || x !in 0.0..1000.0 || y !in 0.0..1000.0) invalid()
                    lastWasTap = true
                    BatchAction.Tap(x, y)
                }
                "delay" -> {
                    val ms = action.optDouble("ms")
                    if (last || !lastWasTap || ms !in 0.0..1000.0 || ms != ms.toLong().toDouble()) invalid()
                    lastWasTap = false
                    BatchAction.Delay(ms.toLong())
                }
                "screenshot" -> {
                    if (!last || taps == 0) invalid()
                    BatchAction.Screenshot(screenshotOptions(action))
                }
                else -> invalid()
            }
        }
    }

    private suspend fun batch(body: JSONObject, headerSessionId: String?, output: OutputStream) {
        val actions = parseBatch(body)
        val target = screenTarget(headerSessionId)
        var completedTaps = 0
        for ((index, action) in actions.withIndex()) {
            try {
                when (action) {
                    is BatchAction.Tap -> {
                        val grant = authorizeScreen(target, "点击归一化坐标 (${action.x.roundToInt()}, ${action.y.roundToInt()})")
                        val (w, h) = target.metrics
                        val ok = target.service.dispatchTap(
                            (action.x * w / 1000).toFloat(),
                            (action.y * h / 1000).toFloat(),
                            beforeDispatch = { checkScreenTarget(target, grant) }
                        )
                        if (!ok) throw ControlException(500, "gesture_failed", "System rejected or cancelled gesture dispatch.")
                        completedTaps++
                    }
                    is BatchAction.Delay -> delay(action.ms)
                    is BatchAction.Screenshot -> writeScreen(output, target, captureScreen(target, action.options))
                }
            } catch (e: CancellationException) {
                throw e
            } catch (e: IOException) {
                throw e
            } catch (e: Exception) {
                val failure = e as? ControlException
                    ?: ControlException(500, "internal_error", e.message ?: "Unexpected batch error.")
                writeJson(output, failure.httpStatus, errorJson(failure.code, failure.message)
                    .put("failed_index", index)
                    .put("completed_taps", completedTaps))
                return
            }
        }
    }

    private suspend fun waitForScreenChange(body: JSONObject, headerSessionId: String?, output: OutputStream) {
        val since = body.optString("since").takeIf { it.isNotBlank() }
            ?: throw ControlException(400, "bad_request", "Provide since with the last screenshot frame ID.")
        fun invalidRegion(): Nothing = throw ControlException(400, "bad_request",
            "Provide region as [left, top, right, bottom] in integer normalized coordinates 0–1000.")
        val coords = body.optJSONArray("region") ?: invalidRegion()
        if (coords.length() != 4) invalidRegion()
        val values = IntArray(4) { i ->
            val value = coords.optDouble(i)
            if (value !in 0.0..1000.0 || value != value.toInt().toDouble()) invalidRegion()
            value.toInt()
        }
        if (values[0] >= values[2] || values[1] >= values[3]) invalidRegion()
        val region = ScreenRegion(values[0], values[1], values[2], values[3])
        val seconds = body.optDouble("timeout_sec", 10.0)
        if (seconds !in 1.0..30.0) throw ControlException(400, "bad_request", "timeout_sec must be from 1 to 30.")
        val target = screenTarget(headerSessionId)
        val baseline = synchronized(screenFrames) { screenFrames[target.key] }
        if (baseline == null || baseline.id != since || baseline.metrics != target.metrics ||
            baseline.expiresAt <= SystemClock.elapsedRealtime()
        ) {
            throw ControlException(409, "stale_frame", "This screenshot is no longer the current baseline. Take a new screenshot.")
        }

        val grant = authorizeScreen(target, "等待屏幕指定区域变化")
        val options = screenshotOptions(body)
        val started = SystemClock.elapsedRealtime()
        val frame = withTimeoutOrNull((seconds * 1000).toLong()) {
            awaitScreenChange(target, grant, ScreenChange(baseline.sample, region), options)
        } ?: throw ControlException(408, "wait_timeout", "No stable screen change within ${seconds}s.")
        checkScreenTarget(target, grant)
        writeScreen(output, target, frame, SystemClock.elapsedRealtime() - started)
    }

    private suspend fun awaitScreenChange(
        target: ScreenTarget,
        grant: AuthDecision,
        change: ScreenChange,
        options: ScreenshotOptions
    ): ScreenshotFrame {
        val svc = target.service
        while (true) {
            val frame = try {
                svc.withScreenshotFrame({ checkScreenTarget(target, grant) }) { raw ->
                    checkScreenTarget(target, grant)
                    val sample = svc.sampleScreenshot(raw)
                    if (change.confirm(sample)) {
                        ScreenshotFrame(sample, svc.encodeScreenshot(raw, options.som, options.grid, options.maxWidth))
                    } else null
                }
            } catch (e: ControlException) {
                if (e.code != "screenshot_rate_limited") throw e
                delay(1000)
                continue
            }
            if (frame != null) return frame
            delay(SAMPLE_INTERVAL_MS)
        }
    }

    private fun requireReadyService(): MassAccessibilityService {
        val svc = MassAccessibilityService.instance()
            ?: throw ControlException(
                503,
                "accessibility_not_enabled",
                "MASS Accessibility Service is not enabled. Ask the user to enable 'MASS 本机自控助手' in Android Settings -> Accessibility."
            )
        if (svc.isDeviceLocked()) {
            throw ControlException(
                423,
                "device_locked",
                "Device screen is currently locked. Ask the user to unlock the device before controlling apps."
            )
        }
        return svc
    }

    private suspend fun requireAuthorization(
        svc: MassAccessibilityService,
        headerSessionId: String?,
        targetPackage: String,
        targetAppName: String,
        actionSummary: String,
        allowOnSensitiveScreen: Boolean = false
    ): AuthDecision {
        if (!allowOnSensitiveScreen) {
            val guard = SensitiveScreenGuard.check(targetPackage, svc.getForegroundActivity(targetPackage))
            if (guard.blocked) {
                throw ControlException(403, "sensitive_screen_blocked", guard.reason)
            }
        }
        val decision = DeviceControlAuthorizer.authorize(
            service = svc,
            headerSessionId = headerSessionId,
            targetPackage = targetPackage,
            targetAppName = targetAppName,
            actionSummary = actionSummary
        )
        when (decision) {
            AuthDecision.ALLOWED_CACHED, AuthDecision.ALLOW_ONCE, AuthDecision.ALLOW_SESSION -> {
                val sessionId = DeviceControlAuthorizer.resolveSessionId(headerSessionId)
                if (targetPackage != svc.packageName) {
                    DeviceControlAuthorizer.markDeviceControlled(sessionId)
                }
                val appLabel = targetAppName.ifBlank { AppLauncher.resolveAppLabel(svc, targetPackage) }.ifBlank { "控机中" }
                ControlOverlayController.showActive(svc, sessionId, appLabel, actionSummary)
            }
            AuthDecision.EMERGENCY_STOPPED -> {
                throw ControlException(
                    403,
                    "emergency_stopped",
                    "The user pressed Emergency Stop on the device. All authorizations have been revoked; stop controlling immediately and report to the user."
                )
            }
            AuthDecision.DENY -> {
                throw ControlException(
                    403,
                    "user_denied",
                    "The user denied this device control request for '$targetPackage'. Do not retry automatically; report to the user or ask how to proceed."
                )
            }
            AuthDecision.TIMEOUT -> {
                throw ControlException(
                    403,
                    "auth_timeout",
                    "Authorization prompt timed out after 60 seconds without user response. Do not retry automatically; ask the user to confirm when ready."
                )
            }
        }
        return decision
    }

    private data class HttpRequest(
        val method: String,
        val path: String,
        val query: Map<String, String>,
        val headers: Map<String, String>,
        val body: ByteArray
    )

    private sealed class ReadRequestResult {
        object Eof : ReadRequestResult()
        data class Malformed(val reason: String) : ReadRequestResult()
        data class Ok(val request: HttpRequest) : ReadRequestResult()
    }

    private fun readHttpRequest(input: BufferedInputStream): ReadRequestResult {
        val requestLine = readAsciiLine(input) ?: return ReadRequestResult.Eof
        if (requestLine.isBlank()) return ReadRequestResult.Eof
        val parts = requestLine.trim().split(' ')
        if (parts.size < 2) return ReadRequestResult.Malformed("Malformed HTTP request line.")
        val method = parts[0].uppercase()
        val rawTarget = parts[1]
        val qIdx = rawTarget.indexOf('?')
        val path = if (qIdx >= 0) rawTarget.substring(0, qIdx) else rawTarget
        val query = if (qIdx >= 0) parseQuery(rawTarget.substring(qIdx + 1)) else emptyMap()

        val headers = HashMap<String, String>()
        var headerLines = 0
        while (headerLines < 128) {
            val line = readAsciiLine(input) ?: return ReadRequestResult.Eof
            if (line.isEmpty()) break
            headerLines++
            val colon = line.indexOf(':')
            if (colon > 0) {
                val key = line.substring(0, colon).trim().lowercase()
                val value = line.substring(colon + 1).trim()
                headers[key] = value
            }
        }

        val contentLen = headers["content-length"]?.toIntOrNull()?.coerceAtLeast(0) ?: 0
        if (contentLen > MAX_BODY_BYTES) {
            return ReadRequestResult.Malformed("Request body exceeds maximum size.")
        }
        val body = if (contentLen > 0) {
            val buf = ByteArray(contentLen)
            var offset = 0
            while (offset < contentLen) {
                val n = input.read(buf, offset, contentLen - offset)
                if (n < 0) break
                offset += n
            }
            if (offset < contentLen) return ReadRequestResult.Malformed("Incomplete request body.")
            buf
        } else {
            ByteArray(0)
        }
        return ReadRequestResult.Ok(HttpRequest(method, path, query, headers, body))
    }

    private fun readAsciiLine(input: BufferedInputStream): String? {
        val buf = ByteArrayOutputStream(128)
        var sawAny = false
        while (buf.size() < 16_384) {
            val b = input.read()
            if (b == -1) {
                return if (sawAny) buf.toString("ISO-8859-1").trimEnd('\r') else null
            }
            sawAny = true
            if (b == '\n'.code) {
                return buf.toString("ISO-8859-1").trimEnd('\r')
            }
            buf.write(b)
        }
        return null
    }

    private fun parseQuery(raw: String): Map<String, String> {
        if (raw.isEmpty()) return emptyMap()
        val map = LinkedHashMap<String, String>()
        for (pair in raw.split('&')) {
            if (pair.isEmpty()) continue
            val eq = pair.indexOf('=')
            val k = if (eq >= 0) pair.substring(0, eq) else pair
            val v = if (eq >= 0) pair.substring(eq + 1) else ""
            val dk = runCatching { URLDecoder.decode(k, "UTF-8") }.getOrDefault(k)
            val dv = runCatching { URLDecoder.decode(v, "UTF-8") }.getOrDefault(v)
            map[dk] = dv
        }
        return map
    }

    private fun parseJsonBody(body: ByteArray): JSONObject {
        if (body.isEmpty()) return JSONObject()
        val text = String(body, StandardCharsets.UTF_8).trim()
        if (text.isEmpty()) return JSONObject()
        return try {
            JSONObject(text)
        } catch (t: Throwable) {
            throw ControlException(400, "bad_request", "Invalid JSON body: ${t.message}")
        }
    }

    private fun errorJson(code: String, message: String): JSONObject {
        return JSONObject()
            .put("ok", false)
            .put("error", code)
            .put("message", message)
    }

    private fun writeJson(output: OutputStream, status: Int, json: JSONObject) {
        val bytes = json.toString().toByteArray(StandardCharsets.UTF_8)
        writeBytes(output, status, "application/json; charset=utf-8", bytes)
    }

    private fun writeBytes(
        output: OutputStream,
        status: Int,
        contentType: String,
        body: ByteArray,
        extraHeaders: Map<String, String> = emptyMap()
    ) {
        val reason = when (status) {
            200 -> "OK"
            400 -> "Bad Request"
            403 -> "Forbidden"
            404 -> "Not Found"
            408 -> "Request Timeout"
            409 -> "Conflict"
            423 -> "Locked"
            429 -> "Too Many Requests"
            501 -> "Not Implemented"
            503 -> "Service Unavailable"
            504 -> "Gateway Timeout"
            else -> "Error"
        }
        val sb = StringBuilder(256)
        sb.append("HTTP/1.1 ").append(status).append(' ').append(reason).append("\r\n")
        sb.append("Content-Type: ").append(contentType).append("\r\n")
        sb.append("Content-Length: ").append(body.size).append("\r\n")
        for ((k, v) in extraHeaders) {
            val cleanV = v.replace("\r", "").replace("\n", "")
            sb.append(k).append(": ").append(cleanV).append("\r\n")
        }
        sb.append("Connection: close\r\n\r\n")
        output.write(sb.toString().toByteArray(StandardCharsets.ISO_8859_1))
        output.write(body)
        output.flush()
    }
}
