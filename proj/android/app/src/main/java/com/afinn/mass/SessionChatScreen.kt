package com.afinn.mass

import android.net.Uri
import android.provider.OpenableColumns
import android.view.ViewTreeObserver
import androidx.activity.compose.BackHandler
import androidx.activity.compose.rememberLauncherForActivityResult
import androidx.activity.result.contract.ActivityResultContracts
import androidx.compose.foundation.BorderStroke
import androidx.compose.foundation.background
import androidx.compose.foundation.border
import androidx.compose.foundation.clickable
import androidx.compose.foundation.gestures.scrollBy
import androidx.compose.foundation.horizontalScroll
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.ExperimentalLayoutApi
import androidx.compose.foundation.layout.FlowRow
import androidx.compose.foundation.layout.PaddingValues
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.WindowInsets
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.height
import androidx.compose.foundation.layout.heightIn
import androidx.compose.foundation.layout.imePadding
import androidx.compose.foundation.layout.isImeVisible
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.layout.width
import androidx.compose.foundation.layout.widthIn
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.LazyListState
import androidx.compose.foundation.lazy.items
import androidx.compose.foundation.lazy.rememberLazyListState
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.shape.CircleShape
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.foundation.text.BasicTextField
import androidx.compose.foundation.text.selection.SelectionContainer
import androidx.compose.foundation.verticalScroll
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.automirrored.filled.Send
import androidx.compose.material.icons.filled.Add
import androidx.compose.material.icons.filled.Close
import androidx.compose.material3.BottomSheetDefaults
import androidx.compose.material3.Button
import androidx.compose.material3.ButtonDefaults
import androidx.compose.material3.CircularProgressIndicator
import androidx.compose.material3.ExperimentalMaterial3Api
import androidx.compose.material3.HorizontalDivider
import androidx.compose.material3.Icon
import androidx.compose.material3.IconButton
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.ModalBottomSheet
import androidx.compose.material3.Surface
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.material3.rememberModalBottomSheetState
import androidx.compose.runtime.Composable
import androidx.compose.runtime.DisposableEffect
import androidx.compose.runtime.Immutable
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.collectAsState
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.rememberCoroutineScope
import androidx.compose.runtime.setValue
import androidx.compose.runtime.snapshotFlow
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.draw.clip
import androidx.compose.ui.draw.drawBehind
import androidx.compose.ui.focus.FocusRequester
import androidx.compose.ui.focus.focusRequester
import androidx.compose.ui.focus.onFocusChanged
import androidx.compose.ui.geometry.Offset
import androidx.compose.ui.geometry.Size
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.graphics.SolidColor
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.platform.LocalFocusManager
import androidx.compose.ui.platform.LocalLifecycleOwner
import androidx.compose.ui.platform.LocalSoftwareKeyboardController
import androidx.compose.ui.platform.LocalView
import androidx.compose.ui.res.painterResource
import androidx.compose.ui.text.TextStyle
import androidx.compose.ui.text.font.FontFamily
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.Dp
import androidx.compose.ui.unit.dp
import androidx.compose.ui.unit.sp
import androidx.core.view.ViewCompat
import androidx.core.view.WindowInsetsCompat
import androidx.lifecycle.Lifecycle
import androidx.lifecycle.LifecycleEventObserver
import com.afinn.mass.control.ControlOverlayController
import com.afinn.mass.control.DeviceControlAuthorizer
import com.afinn.mass.control.MassAccessibilityService
import com.afinn.mass.ui.theme.MassColors
import com.afinn.mass.ui.theme.MassType
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.Job
import kotlinx.coroutines.delay
import kotlinx.coroutines.flow.distinctUntilChanged
import kotlinx.coroutines.isActive
import kotlinx.coroutines.launch
import kotlinx.coroutines.withContext
import org.json.JSONObject

private const val HISTORY_TURNS_PER_PAGE = 5

internal data class LiveUiMessage(
    val id: String,
    val text: String,
    val closed: Boolean,
    val incomplete: Boolean = false
)

internal data class LiveRunState(
    val runId: String,
    val status: String = "queued",
    val error: String = "",
    val cancelRequested: Boolean = false,
    val messages: List<LiveUiMessage> = emptyList(),
    val tools: List<ToolCallState> = emptyList(),
    val subagents: List<SubagentState> = emptyList(),
    val plan: RunPlan? = null,
    val pendingInteraction: PendingInteraction? = null
)

private data class SubmittedDraft(
    val run: RunSummary,
    val text: String,
    val attachments: List<AttachmentInfo>
)

private data class PendingSendDraft(
    val text: String,
    val images: List<PendingLocalImage>
)

internal data class AssistantStep(
    val id: String,
    val sourceEventId: String = "",
    val text: String,
    val live: LiveUiMessage? = null,
    val truncated: Boolean = false,
    val tools: List<ToolCallState> = emptyList()
)

internal data class AssistantTurnModel(
    val steps: List<AssistantStep>,
    val processSteps: List<AssistantStep>,
    val finalStep: AssistantStep?,
    val unattached: List<ToolCallState>,
    val collapseProcess: Boolean,
    val reasoningCount: Int,
    val toolCount: Int
)

internal data class ConversationTurn(
    val key: String,
    val runId: String?,
    val user: ChatMessage? = null,
    val assistant: List<ChatMessage> = emptyList()
)

private fun runStatusLabel(status: String): String = when (status) {
    "queued" -> "排队中"
    "running" -> "运行中"
    "waiting_input" -> "等待回复"
    "succeeded" -> "已完成"
    "failed" -> "失败"
    "cancelled" -> "已取消"
    else -> status
}

private fun toolStatusLabel(status: String): String = when (status) {
    "parameters", "parameters_complete" -> "准备中"
    "not_started" -> "待执行"
    "running" -> "运行中"
    "waiting_input" -> "等待回复"
    "completed", "succeeded" -> "已完成"
    "failed", "error" -> "失败"
    "cancelled" -> "已取消"
    "result_unavailable" -> "结果不可用"
    else -> status.ifBlank { "运行中" }
}

private fun isRunStatusActive(status: String?): Boolean = status == "queued" || status == "running"
private fun isRunStatusWaiting(status: String?): Boolean = status == "waiting_input"

private fun latestCleanMessageLine(raw: String): String {
    val lines = raw
        .lineSequence()
        .map { line ->
            line.trim()
                .removePrefix("- ")
                .removePrefix("* ")
                .replace(Regex("^#+\\s*"), "")
                .replace("**", "")
                .replace("`", "")
                .trim()
        }
        .filter { it.isNotBlank() }
        .toList()
    return lines.lastOrNull().orEmpty().take(90)
}

private fun buildOverlayRunStatus(
    liveState: LiveRunState?,
    effectiveRunStatus: String,
    stopRequested: Boolean
): String {
    if (stopRequested) return "正在中止当前任务…"
    if (liveState != null) {
        val activeTool = liveState.tools.lastOrNull {
            it.status == "running" ||
                it.status == "parameters" ||
                it.status == "parameters_complete" ||
                it.status == "not_started"
        }
        if (activeTool != null) {
            return when (activeTool.name) {
                "run_command" -> "正在执行控机命令…"
                "read_file" -> {
                    if (activeTool.arguments.contains("screen-") || activeTool.arguments.contains(".jpg")) {
                        "正在查看屏幕截图…"
                    } else {
                        "正在读取文件…"
                    }
                }
                "ask_user" -> "等待用户回复…"
                else -> "正在调用工具：${activeTool.name}"
            }
        }
        val streamingLine = liveState.messages
            .lastOrNull { !it.closed && it.text.isNotBlank() }
            ?.let { latestCleanMessageLine(it.text) }
            .orEmpty()
        if (streamingLine.isNotBlank()) {
            return streamingLine
        }
        val activePlanTitle = liveState.plan?.steps
            ?.firstOrNull { it.status == "in_progress" }
            ?.title
            ?.trim()
            .orEmpty()
        if (activePlanTitle.isNotBlank()) {
            return "步骤：${activePlanTitle.take(70)}"
        }
        val lastTool = liveState.tools.lastOrNull()
        val lastMsgLine = liveState.messages
            .lastOrNull { it.text.isNotBlank() }
            ?.let { latestCleanMessageLine(it.text) }
            .orEmpty()
        if (lastTool != null && lastMsgLine.isBlank()) {
            return "正在分析结果并规划下一步…"
        }
        if (lastMsgLine.isNotBlank()) {
            return lastMsgLine
        }
    }
    return when (effectiveRunStatus) {
        "queued" -> "任务排队中…"
        "running" -> "正在思考下一步…"
        else -> runStatusLabel(effectiveRunStatus).ifBlank { "正在运行当前任务…" }
    }
}

internal enum class ResumeKeyboardAction {
    NONE,
    RESTORE_KEYBOARD,
    KEEP_HIDDEN
}

internal class SessionKeyboardStateTracker {
    var imeVisibleWhileActive: Boolean = false
        private set
    var restoreKeyboardOnResume: Boolean = false
        private set
    var composerFocusedOnPause: Boolean = false
        private set
    var pendingResumeSync: Boolean = false
        private set
    var awaitingKeyboardRestore: Boolean = false
        private set

    fun onImeVisibilityChanged(isImeVisible: Boolean, isResumed: Boolean, hasWindowFocus: Boolean): Boolean {
        if (!isResumed || !hasWindowFocus || pendingResumeSync) {
            return false
        }
        if (awaitingKeyboardRestore) {
            if (isImeVisible) {
                awaitingKeyboardRestore = false
                imeVisibleWhileActive = true
            }
            return false
        }
        val wasVisible = imeVisibleWhileActive
        imeVisibleWhileActive = isImeVisible
        return wasVisible && !isImeVisible
    }

    fun onPause(currentImeVisible: Boolean, isComposerFocused: Boolean): Boolean {
        val shouldRestore = imeVisibleWhileActive || currentImeVisible
        restoreKeyboardOnResume = shouldRestore
        composerFocusedOnPause = shouldRestore && isComposerFocused
        pendingResumeSync = true
        awaitingKeyboardRestore = false
        return !shouldRestore
    }

    fun consumeResumeAction(isResumed: Boolean, hasWindowFocus: Boolean): ResumeKeyboardAction {
        if (!isResumed || !hasWindowFocus || !pendingResumeSync) {
            return ResumeKeyboardAction.NONE
        }
        pendingResumeSync = false
        return if (restoreKeyboardOnResume) {
            restoreKeyboardOnResume = false
            awaitingKeyboardRestore = true
            ResumeKeyboardAction.RESTORE_KEYBOARD
        } else {
            composerFocusedOnPause = false
            awaitingKeyboardRestore = false
            imeVisibleWhileActive = false
            ResumeKeyboardAction.KEEP_HIDDEN
        }
    }

    fun onRestoreTimeout(currentImeVisible: Boolean) {
        if (awaitingKeyboardRestore) {
            awaitingKeyboardRestore = false
            imeVisibleWhileActive = currentImeVisible
        }
    }
}

@OptIn(ExperimentalLayoutApi::class)
@Composable
fun SessionChatScreen(
    navKey: String,
    baseUrl: String,
    token: String,
    spaceId: String,
    agentId: String,
    initialSession: SessionSummary?,
    refreshTrigger: Int,
    onTitleUpdated: (String) -> Unit,
    onSessionUpserted: (SessionSummary) -> Unit,
    onLatestRunChanged: (String) -> Unit = {},
    onCompanionDisplayChanged: (Boolean) -> Unit = {},
    onActiveEpisodesChanged: (Int) -> Unit = {},
    onBack: () -> Unit,
    modifier: Modifier = Modifier
) {
    val context = LocalContext.current
    val view = LocalView.current
    val focusManager = LocalFocusManager.current
    val keyboardController = LocalSoftwareKeyboardController.current
    val composerFocusRequester = remember(navKey) { FocusRequester() }
    val keyboardTracker = remember(navKey) { SessionKeyboardStateTracker() }
    val isImeVisible = WindowInsets.isImeVisible
    val scope = rememberCoroutineScope()
    val listState = rememberLazyListState()

    var session by remember(navKey) { mutableStateOf(initialSession) }
    var messages by remember(navKey) { mutableStateOf<List<ChatMessage>>(emptyList()) }
    var runs by remember(navKey) { mutableStateOf<List<RunSummary>>(emptyList()) }
    var hasMoreOlder by remember(navKey) { mutableStateOf(false) }
    var loading by remember(navKey) { mutableStateOf(initialSession != null) }
    var loadingOlder by remember(navKey) { mutableStateOf(false) }
    var skipNextAutoScroll by remember(navKey) { mutableStateOf(false) }
    var pendingOlderAnchor by remember(navKey) { mutableStateOf<Pair<String, Int>?>(null) }
    var initialScrollSettled by remember(navKey) { mutableStateOf(initialSession == null) }
    var olderAutoLoadBlocked by remember(navKey) { mutableStateOf(false) }
    var errorMessage by remember(navKey) { mutableStateOf("") }

    var inputText by remember(navKey) { mutableStateOf("") }
    var inputFocused by remember(navKey) { mutableStateOf(false) }
    var pendingImages by remember(navKey) { mutableStateOf<List<PendingLocalImage>>(emptyList()) }
    var localUriByObjectId by remember(navKey) { mutableStateOf<Map<String, Uri>>(emptyMap()) }
    var lightboxImage by remember(navKey) { mutableStateOf<LightboxImage?>(null) }
    var sending by remember(navKey) { mutableStateOf(false) }
    var pendingDraft by remember(navKey) { mutableStateOf<PendingSendDraft?>(null) }
    var acceptedDraft by remember(navKey) { mutableStateOf<SubmittedDraft?>(null) }

    var liveState by remember(navKey) { mutableStateOf<LiveRunState?>(null) }
    var streamJob by remember(navKey) { mutableStateOf<Job?>(null) }
    var workspaceActionPending by remember(navKey) { mutableStateOf(false) }
    var answering by remember(navKey) { mutableStateOf(false) }
    var answerError by remember(navKey) { mutableStateOf("") }
    var cancelling by remember(navKey) { mutableStateOf(false) }

    val cachedSessionsState by SessionListCache.state.collectAsState()
    val existingCompanion = remember(cachedSessionsState.sessions, agentId) {
        cachedSessionsState.sessions.firstOrNull {
            it.isCompanionPrimary && (agentId.isBlank() || it.definitionId == agentId)
        }
    }
    var companionMode by remember(navKey) { mutableStateOf(false) }
    var episodes by remember(navKey) { mutableStateOf<List<EpisodeSummary>>(emptyList()) }
    var inspectingEpisode by remember(navKey) { mutableStateOf<EpisodeSummary?>(null) }
    var cancellingEpisodeRunId by remember(navKey) { mutableStateOf("") }
    var prevEpisodeSnapshot by remember(navKey) { mutableStateOf("") }
    var activeProcessKey by remember(navKey) { mutableStateOf<String?>(null) }

    BackHandler {
        onBack()
    }

    DisposableEffect(navKey) {
        onDispose {
            streamJob?.cancel()
        }
    }

    suspend fun ensureSessionCreated(): SessionSummary {
        session?.let { return it }
        val created = withContext(Dispatchers.IO) {
            MassOpenApiClient.createSession(
                baseUrl = baseUrl,
                token = token,
                spaceId = spaceId,
                agentId = agentId
            )
        }
        session = created
        onTitleUpdated(created.displayTitle)
        onSessionUpserted(created)
        return created
    }

    suspend fun refreshSessionSnapshot(targetSessionId: String, clearLiveForRunId: String? = null) {
        val settled = runCatching {
            withContext(Dispatchers.IO) {
                val detail = runCatching {
                    MassOpenApiClient.getSession(baseUrl, token, spaceId, targetSessionId)
                }.getOrNull()
                val msgPage = MassOpenApiClient.listMessagesByTurns(
                    baseUrl = baseUrl,
                    token = token,
                    spaceId = spaceId,
                    sessionId = targetSessionId,
                    beforeSequence = "0",
                    turnLimit = HISTORY_TURNS_PER_PAGE
                )
                val updatedRuns = runCatching {
                    MassOpenApiClient.listRuns(baseUrl, token, spaceId, targetSessionId, limit = 20)
                }.getOrNull()
                Triple(detail, msgPage, updatedRuns)
            }
        }.getOrNull() ?: return

        val (detail, msgPage, updatedRuns) = settled
        if (detail != null) {
            session = detail
            onTitleUpdated(detail.displayTitle)
            onSessionUpserted(detail)
        }
        val (mergedMessages, mergedHasMore) = mergeRefreshedMessages(messages, hasMoreOlder, msgPage)
        messages = mergedMessages
        hasMoreOlder = mergedHasMore
        if (updatedRuns != null) {
            runs = updatedRuns
        }
        if (clearLiveForRunId != null) {
            if (acceptedDraft != null &&
                msgPage.items.any { it.sourceEventId == acceptedDraft?.run?.userEventId || it.runId == clearLiveForRunId }
            ) {
                acceptedDraft = null
            }
            val latestForRun = updatedRuns?.firstOrNull { it.id == clearLiveForRunId }
            if (latestForRun?.isActive != true) {
                liveState = null
            }
        }
    }

    fun startPollingRemoteRun(targetSessionId: String, runId: String) {
        streamJob?.cancel()
        liveState = LiveRunState(runId = runId, status = "running")

        streamJob = scope.launch {
            while (isActive) {
                val polledRun = runCatching {
                    withContext(Dispatchers.IO) {
                        MassOpenApiClient.getRun(baseUrl, token, spaceId, runId)
                    }
                }.getOrNull()

                if (polledRun != null) {
                    runs = listOf(polledRun) + runs.filterNot { it.id == polledRun.id }
                    if (!polledRun.isActive) {
                        refreshSessionSnapshot(targetSessionId, clearLiveForRunId = runId)
                        return@launch
                    }
                }

                val snap = runCatching {
                    withContext(Dispatchers.IO) {
                        MassOpenApiClient.getUiSnapshot(baseUrl, token, spaceId, runId)
                    }
                }.getOrNull()

                if (snap != null) {
                    liveState = LiveRunState(
                        runId = runId,
                        status = snap.status.ifBlank { polledRun?.status ?: "running" },
                        error = snap.error,
                        cancelRequested = snap.cancelRequested || (polledRun?.cancelRequested == true),
                        messages = snap.messages.map {
                            LiveUiMessage(
                                id = it.id,
                                text = it.text,
                                closed = it.closed,
                                incomplete = it.incomplete
                            )
                        },
                        tools = snap.tools,
                        subagents = snap.subagents,
                        plan = snap.plan,
                        pendingInteraction = snap.pendingInteraction ?: polledRun?.pendingInteraction
                    )
                    if (snap.closed || !isRunStatusActive(snap.status.ifBlank { polledRun?.status })) {
                        refreshSessionSnapshot(targetSessionId, clearLiveForRunId = runId)
                        return@launch
                    }
                }
                delay(2_000L)
            }
        }
    }

    fun startStreamingRun(targetSessionId: String, runId: String) {
        streamJob?.cancel()
        liveState = LiveRunState(runId = runId, status = "queued")

        streamJob = scope.launch {
            var currentState = LiveRunState(runId = runId, status = "queued")
            var streamErr = ""
            var switchToRemotePoll = false

            fun publish(next: LiveRunState) {
                currentState = next
                scope.launch {
                    liveState = next
                }
            }

            try {
                withContext(Dispatchers.IO) {
                    MassOpenApiClient.streamRunEvents(
                        baseUrl = baseUrl,
                        token = token,
                        spaceId = spaceId,
                        runId = runId,
                        after = "0",
                        isCancelled = { !isActive }
                    ) { event ->
                        val next = reduceAguiEvent(currentState, event.type, event.payload)
                        publish(next)
                    }
                }
            } catch (t: Throwable) {
                if (isActive) {
                    if (t is OpenApiException && t.statusCode == 409) {
                        val checkRun = runCatching {
                            withContext(Dispatchers.IO) {
                                MassOpenApiClient.getRun(baseUrl, token, spaceId, runId)
                            }
                        }.getOrNull()
                        if (checkRun != null && checkRun.isActive && !checkRun.ownedLocally) {
                            runs = listOf(checkRun) + runs.filterNot { it.id == checkRun.id }
                            switchToRemotePoll = true
                        } else {
                            streamErr = t.message ?: "事件流连接中断"
                        }
                    } else {
                        streamErr = t.message ?: "事件流连接中断"
                    }
                }
            } finally {
                if (isActive) {
                    if (switchToRemotePoll) {
                        startPollingRemoteRun(targetSessionId, runId)
                    } else {
                        refreshSessionSnapshot(targetSessionId, clearLiveForRunId = runId)
                        if (streamErr.isNotBlank() && liveState != null) {
                            errorMessage = streamErr
                            liveState = currentState.copy(
                                status = if (isRunStatusActive(currentState.status)) "failed" else currentState.status,
                                error = currentState.error.ifBlank { streamErr }
                            )
                        }
                    }
                }
            }
        }
    }

    fun startWatchingRun(targetSessionId: String, run: RunSummary) {
        if (!run.isActive) return
        if (run.ownedLocally) {
            startStreamingRun(targetSessionId, run.id)
        } else {
            startPollingRemoteRun(targetSessionId, run.id)
        }
    }

    LaunchedEffect(navKey, refreshTrigger) {
        val currentSession = session ?: initialSession
        if (currentSession == null) {
            loading = false
            return@LaunchedEffect
        }
        loading = true
        errorMessage = ""
        try {
            val loaded = withContext(Dispatchers.IO) {
                val detail = runCatching {
                    MassOpenApiClient.getSession(baseUrl, token, spaceId, currentSession.id)
                }.getOrDefault(currentSession)
                val msgPage = MassOpenApiClient.listMessagesByTurns(
                    baseUrl = baseUrl,
                    token = token,
                    spaceId = spaceId,
                    sessionId = currentSession.id,
                    beforeSequence = "0",
                    turnLimit = HISTORY_TURNS_PER_PAGE
                )
                val runList = runCatching {
                    MassOpenApiClient.listRuns(baseUrl, token, spaceId, currentSession.id, limit = 20)
                }.getOrDefault(emptyList())
                Triple(detail, msgPage, runList)
            }
            val (detail, msgPage, runList) = loaded
            session = detail
            onTitleUpdated(detail.displayTitle)
            onSessionUpserted(detail)
            messages = msgPage.items
            hasMoreOlder = msgPage.hasMore
            runs = runList
            val running = runList.firstOrNull { it.isActive }
            if (running != null && liveState?.runId != running.id) {
                startWatchingRun(detail.id, running)
            }
        } catch (t: Throwable) {
            errorMessage = t.message ?: "加载会话失败"
        } finally {
            loading = false
        }
    }

    val imagePicker = rememberLauncherForActivityResult(
        contract = ActivityResultContracts.OpenMultipleDocuments()
    ) { uris: List<Uri> ->
        if (uris.isEmpty()) return@rememberLauncherForActivityResult
        scope.launch {
            val cr = context.contentResolver
            val next = mutableListOf<PendingLocalImage>()
            var fileErr = ""
            var remaining = MAX_IMAGES_PER_TURN - pendingImages.size
            withContext(Dispatchers.IO) {
                for (uri in uris) {
                    val mime = cr.getType(uri)
                    var fileName = ""
                    var sizeBytes = -1L
                    cr.query(uri, arrayOf(OpenableColumns.DISPLAY_NAME, OpenableColumns.SIZE), null, null, null)?.use { c ->
                        if (c.moveToFirst()) {
                            val nameIdx = c.getColumnIndex(OpenableColumns.DISPLAY_NAME)
                            if (nameIdx >= 0) fileName = c.getString(nameIdx).orEmpty()
                            val sizeIdx = c.getColumnIndex(OpenableColumns.SIZE)
                            if (sizeIdx >= 0 && !c.isNull(sizeIdx)) sizeBytes = c.getLong(sizeIdx)
                        }
                    }
                    val resolvedMime = resolveImageMediaType(mime, fileName)
                    if (resolvedMime.isEmpty()) {
                        fileErr = "仅支持 JPG、PNG、WebP、GIF 图片"
                        continue
                    }
                    if (sizeBytes < 0L) {
                        sizeBytes = runCatching {
                            cr.openAssetFileDescriptor(uri, "r")?.use { it.length } ?: -1L
                        }.getOrDefault(-1L)
                    }
                    if (sizeBytes == 0L || sizeBytes > MAX_IMAGE_UPLOAD_BYTES) {
                        fileErr = "单张图片不能超过 20 MB"
                        continue
                    }
                    if (remaining <= 0) {
                        fileErr = "单轮最多上传 $MAX_IMAGES_PER_TURN 张图片"
                        break
                    }
                    val ext = resolvedMime.substringAfter('/', "jpg").replace("jpeg", "jpg")
                    val safeName = fileName.ifBlank { "image.$ext" }
                    remaining--
                    next.add(
                        PendingLocalImage(
                            uri = uri,
                            name = safeName,
                            mediaType = resolvedMime,
                            sizeBytes = sizeBytes.coerceAtLeast(0L)
                        )
                    )
                }
            }
            if (fileErr.isNotBlank()) {
                errorMessage = fileErr
            }
            if (next.isNotEmpty()) {
                pendingImages = pendingImages + next
            }
        }
    }

    val sortedRuns = remember(runs) {
        runs.sortedWith(compareByDescending<RunSummary> { it.createdAt }.thenByDescending { it.id })
    }
    val latestRun = sortedRuns.firstOrNull()
    val effectiveRunStatus = remember(latestRun, liveState) {
        val streamSt = liveState?.status
        when {
            liveState != null && streamSt != null -> streamSt
            latestRun != null -> latestRun.status
            else -> ""
        }
    }
    val busy = isRunStatusActive(effectiveRunStatus) || (liveState != null && isRunStatusActive(liveState?.status))
    val waiting = isRunStatusWaiting(effectiveRunStatus)
    val pendingInteraction = if (waiting) (liveState?.pendingInteraction ?: latestRun?.pendingInteraction) else null
    val remoteActive = latestRun != null && latestRun.isActive && !latestRun.ownedLocally
    val remoteStale = remoteActive && latestRun?.ownerStale == true
    val hasWorkspaceError = session?.workspaceError?.isNotBlank() == true
    val stopRequested = (liveState?.cancelRequested == true) || (latestRun?.cancelRequested == true)
    val activeRunId = liveState?.runId ?: latestRun?.takeIf { it.isActive }?.id.orEmpty()
    val reportedRunId = liveState?.runId ?: latestRun?.id.orEmpty()
    val isCompanionSession = session?.isCompanionPrimary == true
    val showCompanionToggle = session == null && !waiting
    val reusingCompanion = showCompanionToggle && companionMode && existingCompanion != null
    val activeEpisodeCount = remember(episodes) { episodes.count { it.isActive } }

    suspend fun refreshEpisodes(targetSessionId: String) {
        if (targetSessionId.isBlank()) return
        runCatching {
            withContext(Dispatchers.IO) {
                MassOpenApiClient.listEpisodes(baseUrl, token, spaceId, targetSessionId, limit = 20)
            }
        }.onSuccess { list ->
            if (episodes != list) {
                episodes = list
            }
            val (nextSig, newlySettled) = detectNewlySettledEpisodes(prevEpisodeSnapshot, list)
            prevEpisodeSnapshot = nextSig
            if (newlySettled) {
                refreshSessionSnapshot(targetSessionId)
            }
        }
    }

    fun cancelBackgroundEpisode(episode: EpisodeSummary) {
        val currentSessionId = session?.id.orEmpty()
        if (cancellingEpisodeRunId.isNotBlank()) return
        scope.launch {
            cancellingEpisodeRunId = episode.runId
            runCatching {
                withContext(Dispatchers.IO) {
                    MassOpenApiClient.cancelRun(baseUrl, token, spaceId, episode.runId)
                }
            }.onSuccess {
                if (currentSessionId.isNotBlank()) {
                    refreshEpisodes(currentSessionId)
                }
            }
            cancellingEpisodeRunId = ""
        }
    }

    LaunchedEffect(isCompanionSession, showCompanionToggle, companionMode) {
        onCompanionDisplayChanged(isCompanionSession || (showCompanionToggle && companionMode))
    }
    LaunchedEffect(activeEpisodeCount) {
        onActiveEpisodesChanged(activeEpisodeCount)
    }

    fun submitAnswer(
        answers: List<InteractionAnswerItem> = emptyList(),
        note: String = "",
        skipped: Boolean = false,
        clearInput: Boolean = false
    ) {
        val targetRun = latestRun ?: return
        val currentSessionId = session?.id ?: return
        if (answering) return
        answering = true
        answerError = ""
        errorMessage = ""
        scope.launch {
            try {
                val resumed = withContext(Dispatchers.IO) {
                    MassOpenApiClient.answerRun(
                        baseUrl = baseUrl,
                        token = token,
                        spaceId = spaceId,
                        runId = targetRun.id,
                        callId = pendingInteraction?.callId.orEmpty(),
                        answers = answers,
                        note = note,
                        skipped = skipped
                    )
                }
                if (clearInput) {
                    inputText = ""
                    pendingImages = emptyList()
                }
                runs = listOf(resumed) + runs.filterNot { it.id == resumed.id }
                startWatchingRun(currentSessionId, resumed)
            } catch (t: Throwable) {
                val msg = t.message ?: "提交回复失败"
                answerError = msg
                errorMessage = msg
            } finally {
                answering = false
            }
        }
    }
    LaunchedEffect(reportedRunId) {
        onLatestRunChanged(reportedRunId)
    }

    // Track foreground & window focus state so background ask_user pauses trigger a high-priority
    // local notification and returning from background preserves the previous keyboard state.
    val lifecycleOwner = LocalLifecycleOwner.current
    var isActivityResumed by remember {
        mutableStateOf(lifecycleOwner.lifecycle.currentState.isAtLeast(Lifecycle.State.RESUMED))
    }
    var hasWindowFocus by remember(view) { mutableStateOf(view.hasWindowFocus()) }
    var resumeSyncTick by remember(navKey) { mutableStateOf(0) }

    DisposableEffect(view) {
        val listener = ViewTreeObserver.OnWindowFocusChangeListener { focused ->
            hasWindowFocus = focused
        }
        view.viewTreeObserver.addOnWindowFocusChangeListener(listener)
        onDispose {
            view.viewTreeObserver.removeOnWindowFocusChangeListener(listener)
        }
    }

    DisposableEffect(lifecycleOwner, context, view, navKey) {
        val observer = LifecycleEventObserver { _, event ->
            when (event) {
                Lifecycle.Event.ON_RESUME -> {
                    isActivityResumed = true
                    MassInteractionNotifier.cancel(context)
                    if (keyboardTracker.pendingResumeSync) {
                        resumeSyncTick++
                    }
                }
                Lifecycle.Event.ON_PAUSE -> {
                    isActivityResumed = false
                    val rootImeVisible = ViewCompat.getRootWindowInsets(view)
                        ?.isVisible(WindowInsetsCompat.Type.ime()) == true
                    if (keyboardTracker.onPause(rootImeVisible, inputFocused)) {
                        focusManager.clearFocus(force = true)
                        keyboardController?.hide()
                    }
                }
                else -> Unit
            }
        }
        lifecycleOwner.lifecycle.addObserver(observer)
        onDispose {
            lifecycleOwner.lifecycle.removeObserver(observer)
        }
    }

    LaunchedEffect(isImeVisible, isActivityResumed, hasWindowFocus) {
        if (keyboardTracker.onImeVisibilityChanged(isImeVisible, isActivityResumed, hasWindowFocus)) {
            focusManager.clearFocus()
        }
    }

    LaunchedEffect(isActivityResumed, hasWindowFocus, resumeSyncTick) {
        when (keyboardTracker.consumeResumeAction(isActivityResumed, hasWindowFocus)) {
            ResumeKeyboardAction.RESTORE_KEYBOARD -> {
                if (keyboardTracker.composerFocusedOnPause && !inputFocused) {
                    runCatching { composerFocusRequester.requestFocus() }
                }
                keyboardController?.show()
                delay(600)
                val currentIme = ViewCompat.getRootWindowInsets(view)
                    ?.isVisible(WindowInsetsCompat.Type.ime()) == true
                keyboardTracker.onRestoreTimeout(currentIme)
            }
            ResumeKeyboardAction.KEEP_HIDDEN -> {
                focusManager.clearFocus(force = true)
                keyboardController?.hide()
                view.post {
                    if (!keyboardTracker.imeVisibleWhileActive && !keyboardTracker.awaitingKeyboardRestore) {
                        focusManager.clearFocus(force = true)
                        keyboardController?.hide()
                    }
                }
            }
            ResumeKeyboardAction.NONE -> Unit
        }
    }

    LaunchedEffect(waiting, pendingInteraction?.callId, isActivityResumed, session?.id) {
        if (waiting && pendingInteraction != null && !isActivityResumed) {
            MassInteractionNotifier.notifyWaitingInput(
                context = context,
                spaceId = spaceId,
                agentId = agentId,
                session = session,
                interaction = pendingInteraction
            )
        } else if (!waiting) {
            MassInteractionNotifier.cancel(context, clearDedup = true)
        }
    }

    LaunchedEffect(session?.id, isCompanionSession, isActivityResumed, latestRun?.id, busy) {
        val sid = session?.id.orEmpty()
        if (sid.isBlank()) {
            episodes = emptyList()
            prevEpisodeSnapshot = ""
            return@LaunchedEffect
        }
        refreshEpisodes(sid)
        while (isActive && isActivityResumed) {
            val shouldPoll = isCompanionSession || episodes.any { it.isActive }
            if (!shouldPoll) break
            delay(3_000L)
            refreshEpisodes(sid)
        }
    }

    // Connect the floating Emergency Stop button to cancel the active Run immediately,
    // and hide the status capsule once the Run finishes.
    DisposableEffect(activeRunId, session?.id, baseUrl, token, spaceId) {
        val sid = session?.id.orEmpty()
        if (activeRunId.isNotBlank()) {
            DeviceControlAuthorizer.setActiveRunCancelHook(sid, activeRunId) {
                scope.launch(Dispatchers.IO) {
                    runCatching {
                        MassOpenApiClient.cancelRun(baseUrl, token, spaceId, activeRunId)
                    }
                }
            }
        }
        onDispose {
            if (activeRunId.isNotBlank()) {
                DeviceControlAuthorizer.clearActiveRunCancelHook(activeRunId)
            }
        }
    }

    val overlayRunStatus = remember(liveState, effectiveRunStatus, stopRequested) {
        buildOverlayRunStatus(liveState, effectiveRunStatus, stopRequested)
    }
    LaunchedEffect(busy, session?.id, overlayRunStatus) {
        if (busy) {
            ControlOverlayController.updateRunStatus(session?.id.orEmpty(), overlayRunStatus)
        }
    }

    var hadBusyRun by remember { mutableStateOf(false) }
    LaunchedEffect(busy, waiting, isActivityResumed, session?.id) {
        if (busy) {
            hadBusyRun = true
        } else {
            // Always unlock & hide the full-screen control shield when the Run is no longer actively running
            // (including waiting_input / ask_user, so the user can interact freely).
            ControlOverlayController.hide()
            if (!waiting && hadBusyRun) {
                hadBusyRun = false
                val sid = session?.id.orEmpty()
                if (!isActivityResumed && DeviceControlAuthorizer.consumeDeviceControlled(sid)) {
                    MassAccessibilityService.instance()?.bringMassToForeground()
                }
            }
        }
    }

    // Group persisted history + active run into ConversationTurns exactly like frontend Conversation.tsx
    val turns = remember(messages, sortedRuns, acceptedDraft, latestRun, liveState) {
        val runsByOrigin = sortedRuns
            .filter { it.userEventId.isNotBlank() }
            .associate { it.userEventId to it.id }
        val result = mutableListOf<ConversationTurn>()
        for (msg in messages) {
            val rid = msg.runId.ifBlank { runsByOrigin[msg.sourceEventId].orEmpty() }.ifBlank { null }
            val last = result.lastOrNull()
            if (last == null || rid == null || last.runId != rid || msg.role == "user") {
                val created = ConversationTurn(
                    key = rid ?: msg.id,
                    runId = rid,
                    user = if (msg.role == "user") msg else null,
                    assistant = if (msg.role == "user") emptyList() else listOf(msg)
                )
                result.add(created)
            } else {
                result[result.lastIndex] = last.copy(assistant = last.assistant + msg)
            }
        }

        val draft = acceptedDraft
        if (draft != null && messages.none { it.sourceEventId == draft.run.userEventId && draft.run.userEventId.isNotBlank() }) {
            val draftUserMsg = ChatMessage(
                id = "accepted-user-${draft.run.id}",
                runId = draft.run.id,
                role = "user",
                sequence = "",
                content = draft.text,
                attachments = draft.attachments
            )
            val existingIdx = result.indexOfFirst { it.runId == draft.run.id }
            if (existingIdx >= 0) {
                if (result[existingIdx].user == null) {
                    result[existingIdx] = result[existingIdx].copy(user = draftUserMsg)
                }
            } else {
                result.add(ConversationTurn(key = draft.run.id, runId = draft.run.id, user = draftUserMsg))
            }
        }

        val liveId = liveState?.runId ?: latestRun?.id
        if (!liveId.isNullOrBlank() && result.none { it.runId == liveId }) {
            result.add(ConversationTurn(key = liveId, runId = liveId))
        }
        result
    }

    val runsById = remember(sortedRuns) { sortedRuns.associateBy { it.id } }
    val episodesByRunId = remember(episodes) { episodes.associateBy { it.runId } }
    val feedSnapshot = remember(turns, runsById, latestRun?.id, liveState, episodesByRunId) {
        buildChatFeedSnapshot(
            turns = turns,
            runsById = runsById,
            latestRunId = latestRun?.id,
            liveState = liveState,
            episodesByRunId = episodesByRunId
        )
    }
    val feedItems = feedSnapshot.items
    val localUriMap = remember(localUriByObjectId) { LocalUriMap(localUriByObjectId) }

    val scrollSignature = remember(
        turns.size,
        liveState?.messages?.size,
        liveState?.messages?.lastOrNull()?.text?.length,
        liveState?.tools?.size,
        liveState?.subagents?.size,
        liveState?.subagents?.lastOrNull()?.stepsCompleted,
        pendingDraft
    ) {
        "${turns.size}:${liveState?.messages?.size}:${liveState?.messages?.lastOrNull()?.text?.length}:${liveState?.tools?.size}:${liveState?.subagents?.size}:${liveState?.subagents?.lastOrNull()?.stepsCompleted}:${pendingDraft != null}"
    }

    fun loadOlderMessages() {
        val currentId = session?.id.orEmpty()
        val firstSeq = messages.firstOrNull()?.sequence.orEmpty()
        if (currentId.isBlank() || firstSeq.isBlank() || loadingOlder || !hasMoreOlder) return
        olderAutoLoadBlocked = false
        scope.launch {
            loadingOlder = true
            try {
                val older = withContext(Dispatchers.IO) {
                    MassOpenApiClient.listMessagesByTurns(
                        baseUrl = baseUrl,
                        token = token,
                        spaceId = spaceId,
                        sessionId = currentId,
                        beforeSequence = firstSeq,
                        turnLimit = HISTORY_TURNS_PER_PAGE
                    )
                }
                val existing = messages.map { it.id }.toSet()
                val prepended = older.items.filterNot { it.id in existing }
                if (prepended.isNotEmpty()) {
                    // Capture the visible feed item anchor right before mutating messages so
                    // momentum scrolling during network IO does not make it stale.
                    val anchor = run {
                        val feedKeys = feedItems.mapTo(HashSet()) { it.key }
                        val visibleItem = listState.layoutInfo.visibleItemsInfo.firstOrNull { info ->
                            (info.key as? String) in feedKeys
                        }
                        if (visibleItem != null) {
                            (visibleItem.key as String) to visibleItem.offset
                        } else {
                            feedItems.firstOrNull()?.let { it.key to 0 }
                        }
                    }
                    skipNextAutoScroll = true
                    pendingOlderAnchor = anchor
                    messages = prepended + messages
                }
                hasMoreOlder = older.hasMore
            } catch (t: Throwable) {
                olderAutoLoadBlocked = true
                errorMessage = t.message ?: "加载历史消息失败"
            } finally {
                loadingOlder = false
            }
        }
    }

    LaunchedEffect(scrollSignature, pendingOlderAnchor) {
        val anchor = pendingOlderAnchor
        if (skipNextAutoScroll || anchor != null) {
            skipNextAutoScroll = false
            pendingOlderAnchor = null
            if (anchor != null) {
                val (anchorKey, savedOffset) = anchor
                val currentVisible = listState.layoutInfo.visibleItemsInfo.firstOrNull { it.key == anchorKey }
                if (currentVisible != null && kotlin.math.abs(currentVisible.offset - savedOffset) <= 2) {
                    return@LaunchedEffect
                }
                val itemIndex = feedItems.indexOfFirst { it.key == anchorKey }
                if (itemIndex >= 0) {
                    val headerCount = if (hasMoreOlder && session != null) 1 else 0
                    val targetIndex = headerCount + itemIndex
                    if (savedOffset <= 0) {
                        listState.scrollToItem(targetIndex, -savedOffset)
                    } else {
                        listState.scrollToItem(targetIndex, 0)
                        listState.scrollBy(-savedOffset.toFloat())
                    }
                }
            }
            return@LaunchedEffect
        }
        val totalItems = feedItems.size +
            (if (hasMoreOlder && session != null) 1 else 0) +
            (if (liveState?.plan != null && liveState?.plan?.steps?.isNotEmpty() == true) 1 else 0) +
            (if (waiting && pendingInteraction != null) 1 else 0) +
            (if (latestRun != null || liveState != null) 1 else 0) +
            (if (pendingDraft != null) 1 else 0)
        if (totalItems > 0) {
            listState.scrollToItem(totalItems - 1)
            if (!loading) {
                initialScrollSettled = true
            }
        }
    }

    LaunchedEffect(navKey, session?.id) {
        snapshotFlow {
            val idx = listState.firstVisibleItemIndex
            val nearTop = idx <= 1
            val scrollable = listState.canScrollForward
            Triple(nearTop, scrollable, idx > 3)
        }.distinctUntilChanged().collect { (nearTop, scrollable, awayFromTop) ->
            if (awayFromTop) {
                olderAutoLoadBlocked = false
            } else if (
                nearTop &&
                scrollable &&
                initialScrollSettled &&
                hasMoreOlder &&
                !loading &&
                !loadingOlder &&
                !olderAutoLoadBlocked &&
                pendingOlderAnchor == null
            ) {
                loadOlderMessages()
            }
        }
    }

    Column(
        modifier = modifier
            .fillMaxSize()
            .background(MassColors.Bg)
            .imePadding()
    ) {
        if (errorMessage.isNotBlank()) {
            Surface(
                color = MassColors.ErrorBg,
                modifier = Modifier.fillMaxWidth()
            ) {
                Row(
                    modifier = Modifier
                        .fillMaxWidth()
                        .padding(horizontal = 14.dp, vertical = 10.dp),
                    verticalAlignment = Alignment.CenterVertically
                ) {
                    SelectionContainer(modifier = Modifier.weight(1f)) {
                        Text(
                            text = errorMessage,
                            color = MassColors.Danger,
                            style = MaterialTheme.typography.bodySmall
                        )
                    }
                    IconButton(onClick = { errorMessage = "" }, modifier = Modifier.size(28.dp)) {
                        Icon(
                            Icons.Default.Close,
                            contentDescription = "关闭",
                            tint = MassColors.Danger,
                            modifier = Modifier.size(16.dp)
                        )
                    }
                }
            }
        }

        Box(modifier = Modifier.weight(1f).fillMaxWidth()) {
            when {
                loading && turns.isEmpty() -> {
                    Column(
                        modifier = Modifier.fillMaxSize(),
                        verticalArrangement = Arrangement.Center,
                        horizontalAlignment = Alignment.CenterHorizontally
                    ) {
                        CircularProgressIndicator(
                            color = MassColors.Focus,
                            strokeWidth = 2.5.dp,
                            modifier = Modifier.size(28.dp)
                        )
                        Spacer(modifier = Modifier.height(10.dp))
                        Text("正在读取消息…", color = MassColors.Muted, fontSize = MassType.Item)
                    }
                }

                turns.isEmpty() && pendingDraft == null -> {
                    Column(
                        modifier = Modifier
                            .fillMaxSize()
                            .padding(24.dp),
                        verticalArrangement = Arrangement.Center,
                        horizontalAlignment = Alignment.CenterHorizontally
                    ) {
                        Icon(
                            painter = painterResource(id = R.drawable.ic_mass_bot),
                            contentDescription = null,
                            tint = MassColors.AccentText,
                            modifier = Modifier.size(42.dp)
                        )
                        Spacer(modifier = Modifier.height(12.dp))
                        Text(
                            text = "开始对话",
                            color = MassColors.Text,
                            fontSize = MassType.HeroTitle,
                            fontWeight = FontWeight.SemiBold
                        )
                        Spacer(modifier = Modifier.height(6.dp))
                        Text(
                            text = "发送第一条消息开始对话",
                            color = MassColors.Muted,
                            fontSize = MassType.Item
                        )
                    }
                }

                else -> {
                    val onImageClick = remember { { img: LightboxImage -> lightboxImage = img } }
                    val onOpenProcess = remember { { processKey: String -> activeProcessKey = processKey } }
                    val onInspectEpisode = remember { { ep: EpisodeSummary -> inspectingEpisode = ep } }
                    val onLoadOlder = remember(session?.id, hasMoreOlder) { { loadOlderMessages() } }
                    val currentPlan = liveState?.plan?.takeIf { it.steps.isNotEmpty() }
                    val hasRunStatus = latestRun != null || liveState != null
                    val hasLiveText = liveState?.messages?.any { it.text.isNotEmpty() && !it.closed } == true
                    val statusErr = liveState?.error?.ifBlank { latestRun?.error.orEmpty() }
                        ?: latestRun?.error.orEmpty()
                    val onCancelWaiting: (() -> Unit)? = remember(waiting, latestRun?.id, session?.id, baseUrl, token, spaceId) {
                        if (waiting && latestRun != null) {
                            val runToCancel = latestRun.id
                            val sid = session?.id.orEmpty()
                            val action: () -> Unit = {
                                scope.launch {
                                    cancelling = true
                                    runCatching {
                                        withContext(Dispatchers.IO) {
                                            MassOpenApiClient.cancelRun(baseUrl, token, spaceId, runToCancel)
                                        }
                                    }.onSuccess { cancelled ->
                                        runs = listOf(cancelled) + runs.filterNot { it.id == cancelled.id }
                                        if (sid.isNotBlank()) refreshSessionSnapshot(sid, clearLiveForRunId = runToCancel)
                                    }.onFailure { err ->
                                        errorMessage = err.message ?: "取消失败"
                                    }
                                    cancelling = false
                                }
                            }
                            action
                        } else {
                            null
                        }
                    }
                    val onSubmitAnswer = remember(latestRun?.id, session?.id, pendingInteraction?.callId) {
                        { items: List<InteractionAnswerItem> -> submitAnswer(answers = items) }
                    }
                    val onSkipAnswer = remember(latestRun?.id, session?.id, pendingInteraction?.callId) {
                        { submitAnswer(skipped = true) }
                    }

                    SessionMessageFeed(
                        listState = listState,
                        feed = feedSnapshot,
                        showLoadOlder = hasMoreOlder && session != null,
                        loadingOlder = loadingOlder,
                        baseUrl = baseUrl,
                        token = token,
                        spaceId = spaceId,
                        localUriMap = localUriMap,
                        currentPlan = currentPlan,
                        waitingInteraction = if (waiting) pendingInteraction else null,
                        answering = answering,
                        answerError = answerError,
                        hasRunStatus = hasRunStatus,
                        effectiveRunStatus = effectiveRunStatus,
                        busy = busy,
                        waiting = waiting,
                        stopRequested = stopRequested,
                        hasLiveText = hasLiveText,
                        statusError = statusErr,
                        pendingDraft = pendingDraft,
                        onLoadOlder = onLoadOlder,
                        onImageClick = onImageClick,
                        onOpenProcess = onOpenProcess,
                        onInspectEpisode = onInspectEpisode,
                        onSubmitAnswer = onSubmitAnswer,
                        onSkipAnswer = onSkipAnswer,
                        onCancelWaiting = onCancelWaiting
                    )
                }
            }
        }

        if (pendingImages.isNotEmpty()) {
            Row(
                modifier = Modifier
                    .fillMaxWidth()
                    .horizontalScroll(rememberScrollState())
                    .padding(horizontal = 14.dp, vertical = 6.dp),
                horizontalArrangement = Arrangement.spacedBy(8.dp)
            ) {
                pendingImages.forEach { img ->
                    Surface(
                        color = MassColors.SurfaceRaised,
                        shape = RoundedCornerShape(10.dp),
                        border = BorderStroke(1.dp, MassColors.Border.copy(alpha = 0.75f))
                    ) {
                        Row(
                            verticalAlignment = Alignment.CenterVertically,
                            horizontalArrangement = Arrangement.spacedBy(8.dp),
                            modifier = Modifier.padding(start = 5.dp, end = 4.dp, top = 5.dp, bottom = 5.dp)
                        ) {
                            LocalUriThumbnail(
                                uri = img.uri,
                                contentDescription = img.name,
                                modifier = Modifier.size(40.dp),
                                onClick = {
                                    lightboxImage = LightboxImage(name = img.name, localUri = img.uri)
                                }
                            )
                            Text(
                                text = img.name,
                                color = MassColors.Text,
                                fontSize = MassType.Meta,
                                maxLines = 1,
                                overflow = TextOverflow.Ellipsis,
                                modifier = Modifier.widthIn(max = 120.dp)
                            )
                            IconButton(
                                enabled = !sending,
                                onClick = {
                                    errorMessage = ""
                                    pendingImages = pendingImages.filterNot { it.localId == img.localId }
                                },
                                modifier = Modifier.size(24.dp)
                            ) {
                                Icon(
                                    Icons.Default.Close,
                                    contentDescription = "移除图片",
                                    tint = MassColors.Muted,
                                    modifier = Modifier.size(14.dp)
                                )
                            }
                        }
                    }
                }
            }
        }

        if (remoteStale && latestRun != null) {
            Surface(
                color = MassColors.ErrorBg,
                shape = RoundedCornerShape(12.dp),
                border = BorderStroke(1.dp, MassColors.Danger.copy(alpha = 0.5f)),
                modifier = Modifier
                    .fillMaxWidth()
                    .padding(horizontal = 12.dp, vertical = 4.dp)
            ) {
                Column(
                    modifier = Modifier.padding(horizontal = 12.dp, vertical = 10.dp),
                    verticalArrangement = Arrangement.spacedBy(8.dp)
                ) {
                    Text(
                        text = "原运行实例已离线，当前会话处于锁定状态。",
                        color = MassColors.Danger,
                        fontSize = MassType.SubBody,
                        lineHeight = MassType.SubBodyLineHeight
                    )
                    Row(horizontalArrangement = Arrangement.spacedBy(8.dp)) {
                        Button(
                            enabled = !cancelling,
                            shape = RoundedCornerShape(8.dp),
                            contentPadding = PaddingValues(horizontal = 12.dp, vertical = 6.dp),
                            colors = ButtonDefaults.buttonColors(
                                containerColor = MassColors.Danger,
                                contentColor = Color.White
                            ),
                            onClick = {
                                val runToForce = latestRun.id
                                val sid = session?.id.orEmpty()
                                scope.launch {
                                    cancelling = true
                                    errorMessage = ""
                                    runCatching {
                                        withContext(Dispatchers.IO) {
                                            MassOpenApiClient.cancelRun(
                                                baseUrl = baseUrl,
                                                token = token,
                                                spaceId = spaceId,
                                                runId = runToForce,
                                                forceStale = true
                                            )
                                        }
                                    }.onSuccess { forced ->
                                        runs = listOf(forced) + runs.filterNot { it.id == forced.id }
                                        if (sid.isNotBlank()) {
                                            refreshSessionSnapshot(sid, clearLiveForRunId = runToForce)
                                        }
                                    }.onFailure { err ->
                                        errorMessage = err.message ?: "强制中断失败"
                                    }
                                    cancelling = false
                                }
                            }
                        ) {
                            Text(if (cancelling) "正在中断…" else "强制中断并释放", fontSize = MassType.SubBody)
                        }
                    }
                }
            }
        }

        if (hasWorkspaceError && !busy && session != null) {
            Surface(
                color = MassColors.ErrorBg,
                shape = RoundedCornerShape(12.dp),
                border = BorderStroke(1.dp, MassColors.Danger.copy(alpha = 0.5f)),
                modifier = Modifier
                    .fillMaxWidth()
                    .padding(horizontal = 12.dp, vertical = 4.dp)
            ) {
                Column(
                    modifier = Modifier.padding(horizontal = 12.dp, vertical = 10.dp),
                    verticalArrangement = Arrangement.spacedBy(8.dp)
                ) {
                    Text(
                        text = "工作目录尚未确认持久化，已阻止下一轮运行。",
                        color = MassColors.Danger,
                        fontSize = MassType.SubBody,
                        lineHeight = MassType.SubBodyLineHeight,
                        fontWeight = FontWeight.Medium
                    )
                    Row(horizontalArrangement = Arrangement.spacedBy(8.dp)) {
                        Button(
                            enabled = !workspaceActionPending,
                            shape = RoundedCornerShape(8.dp),
                            contentPadding = PaddingValues(horizontal = 10.dp, vertical = 6.dp),
                            colors = ButtonDefaults.buttonColors(
                                containerColor = MassColors.SurfaceRaised,
                                contentColor = MassColors.Text
                            ),
                            onClick = {
                                val sid = session?.id.orEmpty()
                                if (sid.isBlank()) return@Button
                                scope.launch {
                                    workspaceActionPending = true
                                    errorMessage = ""
                                    runCatching {
                                        withContext(Dispatchers.IO) {
                                            MassOpenApiClient.retryWorkspaceSave(baseUrl, token, spaceId, sid)
                                        }
                                    }.onSuccess {
                                        refreshSessionSnapshot(sid)
                                    }.onFailure { err ->
                                        errorMessage = err.message ?: "重试保存工作区失败"
                                    }
                                    workspaceActionPending = false
                                }
                            }
                        ) {
                            Text("仅重试保存文件", fontSize = MassType.SubBody)
                        }
                        Button(
                            enabled = !workspaceActionPending,
                            shape = RoundedCornerShape(8.dp),
                            contentPadding = PaddingValues(horizontal = 10.dp, vertical = 6.dp),
                            colors = ButtonDefaults.buttonColors(
                                containerColor = MassColors.Accent,
                                contentColor = Color.White
                            ),
                            onClick = {
                                val sid = session?.id.orEmpty()
                                if (sid.isBlank()) return@Button
                                scope.launch {
                                    workspaceActionPending = true
                                    errorMessage = ""
                                    runCatching {
                                        withContext(Dispatchers.IO) {
                                            MassOpenApiClient.restoreWorkspace(baseUrl, token, spaceId, sid)
                                        }
                                    }.onSuccess {
                                        refreshSessionSnapshot(sid)
                                    }.onFailure { err ->
                                        errorMessage = err.message ?: "恢复工作区快照失败"
                                    }
                                    workspaceActionPending = false
                                }
                            }
                        ) {
                            Text("恢复最近已提交快照", fontSize = MassType.SubBody)
                        }
                    }
                    Text(
                        text = "恢复会丢弃当前未保存文件。",
                        color = MassColors.Muted,
                        fontSize = MassType.Meta
                    )
                }
            }
        }

        if (reusingCompanion) {
            Surface(
                color = MassColors.AccentSoft,
                shape = RoundedCornerShape(10.dp),
                modifier = Modifier
                    .fillMaxWidth()
                    .padding(horizontal = 12.dp, vertical = 2.dp)
            ) {
                Row(
                    modifier = Modifier.padding(horizontal = 10.dp, vertical = 7.dp),
                    verticalAlignment = Alignment.CenterVertically,
                    horizontalArrangement = Arrangement.spacedBy(6.dp)
                ) {
                    Icon(
                        painter = painterResource(id = R.drawable.ic_mass_sparkle),
                        contentDescription = null,
                        tint = MassColors.AccentText,
                        modifier = Modifier.size(15.dp)
                    )
                    Text(
                        text = "该 Agent 已有专属个人助理，发送后将自动续接并保留既有版本。",
                        color = MassColors.AccentText,
                        fontSize = MassType.SubBody,
                        lineHeight = MassType.SubBodyLineHeight
                    )
                }
            }
        }

        // Composer matching frontend .chat-composer
        val composerShape = RoundedCornerShape(20.dp)
        val composerBorder = if (inputFocused) MassColors.Focus else MassColors.Border.copy(alpha = 0.7f)
        Row(
            modifier = Modifier
                .fillMaxWidth()
                .padding(horizontal = 12.dp, vertical = 10.dp)
                .clip(composerShape)
                .background(MassColors.SurfaceRaised)
                .border(1.dp, composerBorder, composerShape)
                .padding(start = 6.dp, end = 8.dp, top = 6.dp, bottom = 6.dp),
            verticalAlignment = Alignment.Bottom,
            horizontalArrangement = Arrangement.spacedBy(6.dp)
        ) {
            Box(contentAlignment = Alignment.Center) {
                IconButton(
                    enabled = !busy && !waiting && !sending && !hasWorkspaceError && pendingImages.size < MAX_IMAGES_PER_TURN,
                    onClick = {
                        imagePicker.launch(arrayOf("image/jpeg", "image/png", "image/webp", "image/gif"))
                    },
                    modifier = Modifier.size(38.dp)
                ) {
                    Icon(
                        Icons.Default.Add,
                        contentDescription = "添加图片",
                        tint = if (pendingImages.size < MAX_IMAGES_PER_TURN && !waiting && !busy && !sending && !hasWorkspaceError) {
                            MassColors.Muted
                        } else {
                            MassColors.Subtle.copy(alpha = 0.5f)
                        }
                    )
                }
                if (pendingImages.isNotEmpty()) {
                    Surface(
                        color = MassColors.Accent,
                        shape = CircleShape,
                        modifier = Modifier
                            .align(Alignment.TopEnd)
                            .padding(top = 2.dp, end = 2.dp)
                    ) {
                        Text(
                            text = "${pendingImages.size}",
                            color = Color.White,
                            fontSize = 11.sp,
                            fontWeight = FontWeight.Bold,
                            modifier = Modifier.padding(horizontal = 4.dp, vertical = 0.5.dp)
                        )
                    }
                }
            }

            Box(
                modifier = Modifier
                    .weight(1f)
                    .padding(vertical = 8.dp),
                contentAlignment = Alignment.CenterStart
            ) {
                if (inputText.isEmpty()) {
                    val placeholder = when {
                        waiting -> "也可以直接在这里输入回复，继续当前任务…"
                        reusingCompanion -> "输入消息，发送后将续接已有个人助理…"
                        showCompanionToggle && companionMode -> "开启个人助理模式，发送消息以创建个人助理…"
                        else -> "输入任务，或添加图片…"
                    }
                    Text(
                        text = placeholder,
                        color = MassColors.Subtle,
                        fontSize = MassType.Body,
                        lineHeight = 24.sp
                    )
                }
                BasicTextField(
                    value = inputText,
                    onValueChange = { inputText = it },
                    textStyle = TextStyle(
                        color = MassColors.Text,
                        fontSize = MassType.Body,
                        lineHeight = 24.sp
                    ),
                    cursorBrush = SolidColor(MassColors.Focus),
                    maxLines = 5,
                    modifier = Modifier
                        .fillMaxWidth()
                        .focusRequester(composerFocusRequester)
                        .onFocusChanged { inputFocused = it.isFocused }
                )
            }

            if (showCompanionToggle) {
                Surface(
                    shape = RoundedCornerShape(10.dp),
                    color = if (companionMode) MassColors.AccentSoft else Color.Transparent,
                    modifier = Modifier.size(38.dp)
                ) {
                    IconButton(
                        enabled = !sending,
                        onClick = { companionMode = !companionMode },
                        modifier = Modifier.size(38.dp)
                    ) {
                        Icon(
                            painter = painterResource(id = R.drawable.ic_mass_sparkle),
                            contentDescription = if (companionMode) "个人助理模式已开启" else "开启个人助理模式",
                            tint = if (companionMode) MassColors.AccentText else MassColors.Muted.copy(alpha = 0.72f),
                            modifier = Modifier.size(18.dp)
                        )
                    }
                }
            }

            if (busy && activeRunId.isNotBlank()) {
                Button(
                    enabled = !stopRequested && !cancelling,
                    shape = RoundedCornerShape(10.dp),
                    contentPadding = PaddingValues(horizontal = 12.dp, vertical = 0.dp),
                    colors = ButtonDefaults.buttonColors(
                        containerColor = MassColors.ErrorBg,
                        contentColor = MassColors.Danger,
                        disabledContainerColor = MassColors.Surface,
                        disabledContentColor = MassColors.Muted
                    ),
                    modifier = Modifier.height(38.dp),
                    onClick = {
                        val runToCancel = activeRunId
                        scope.launch {
                            cancelling = true
                            runCatching {
                                withContext(Dispatchers.IO) {
                                    MassOpenApiClient.cancelRun(baseUrl, token, spaceId, runToCancel)
                                }
                            }.onSuccess { cancelled ->
                                runs = listOf(cancelled) + runs.filterNot { it.id == cancelled.id }
                                liveState = liveState?.copy(cancelRequested = true)
                            }.onFailure { err ->
                                errorMessage = err.message ?: "取消失败"
                            }
                            cancelling = false
                        }
                    }
                ) {
                    Text(if (stopRequested || cancelling) "正在停止" else "停止", fontSize = MassType.SubBody)
                }
            } else {
                val canSend = if (waiting) {
                    inputText.isNotBlank() && !answering
                } else {
                    (inputText.isNotBlank() || pendingImages.isNotEmpty()) && !sending && !hasWorkspaceError
                }
                Surface(
                    shape = RoundedCornerShape(10.dp),
                    color = if (canSend) MassColors.Accent else MassColors.Hover,
                    modifier = Modifier.size(38.dp)
                ) {
                    IconButton(
                        enabled = canSend,
                        onClick = {
                            val textToSend = inputText.trim()
                            if (waiting) {
                                if (textToSend.isEmpty()) return@IconButton
                                submitAnswer(note = textToSend, clearInput = true)
                                return@IconButton
                            }
                            val imagesToSend = pendingImages
                            if (textToSend.isEmpty() && imagesToSend.isEmpty()) return@IconButton
                            inputText = ""
                            pendingImages = emptyList()
                            pendingDraft = PendingSendDraft(text = textToSend, images = imagesToSend)
                            sending = true
                            errorMessage = ""

                            scope.launch {
                                val updatedImages = imagesToSend.toMutableList()
                                try {
                                    var ensuredSession: SessionSummary? = session
                                    val uploadedAttachments = mutableListOf<AttachmentInfo>()
                                    var startedRun: RunSummary? = null

                                    if (ensuredSession == null && companionMode) {
                                        val opened = withContext(Dispatchers.IO) {
                                            MassOpenApiClient.openCompanionSession(
                                                baseUrl = baseUrl,
                                                token = token,
                                                spaceId = spaceId,
                                                agentId = agentId
                                            )
                                        }
                                        ensuredSession = opened
                                        session = opened
                                        onTitleUpdated(opened.displayTitle)
                                        onSessionUpserted(opened)
                                        if (opened.lastSequence.isNotBlank() && opened.lastSequence != "0") {
                                            val existingPage = runCatching {
                                                withContext(Dispatchers.IO) {
                                                    MassOpenApiClient.listMessagesByTurns(
                                                        baseUrl = baseUrl,
                                                        token = token,
                                                        spaceId = spaceId,
                                                        sessionId = opened.id,
                                                        beforeSequence = "0",
                                                        turnLimit = HISTORY_TURNS_PER_PAGE
                                                    )
                                                }
                                            }.getOrNull()
                                            if (existingPage != null) {
                                                messages = existingPage.items
                                                hasMoreOlder = existingPage.hasMore
                                            }
                                        }
                                    } else if (ensuredSession == null && updatedImages.isEmpty()) {
                                        val started = try {
                                            withContext(Dispatchers.IO) {
                                                MassOpenApiClient.startSession(
                                                    baseUrl = baseUrl,
                                                    token = token,
                                                    spaceId = spaceId,
                                                    agentId = agentId,
                                                    text = textToSend
                                                )
                                            }
                                        } catch (e: OpenApiException) {
                                            if (e.statusCode == 404 || e.statusCode == 405) {
                                                null
                                            } else {
                                                throw e
                                            }
                                        }
                                        if (started != null) {
                                            ensuredSession = started.session
                                            session = started.session
                                            startedRun = started.run
                                        }
                                    }

                                    val activeSession = ensuredSession ?: ensureSessionCreated()
                                    val submittedRun = startedRun ?: run {
                                        val newUriMapping = mutableMapOf<String, Uri>()
                                        withContext(Dispatchers.IO) {
                                            val cr = context.contentResolver
                                            for (i in updatedImages.indices) {
                                                val item = updatedImages[i]
                                                val existingAtt = item.uploadedAttachment
                                                val att = if (existingAtt != null) {
                                                    existingAtt
                                                } else {
                                                    val rawBytes = cr.openInputStream(item.uri)?.use { it.readBytes() }
                                                        ?: throw IllegalStateException("无法读取所选图片：${item.name}")
                                                    if (rawBytes.isEmpty() || rawBytes.size.toLong() > MAX_IMAGE_UPLOAD_BYTES) {
                                                        throw IllegalStateException("单张图片不能超过 20 MB")
                                                    }
                                                    val prepared = prepareImageForUpload(
                                                        rawBytes = rawBytes,
                                                        mediaType = item.mediaType,
                                                        fileName = item.name
                                                    )
                                                    MassOpenApiClient.uploadAttachment(
                                                        baseUrl = baseUrl,
                                                        token = token,
                                                        spaceId = spaceId,
                                                        sessionId = activeSession.id,
                                                        name = prepared.name,
                                                        mediaType = prepared.mediaType,
                                                        bytes = prepared.bytes
                                                    ).also { uploaded ->
                                                        updatedImages[i] = item.copy(uploadedAttachment = uploaded)
                                                    }
                                                }
                                                if (att.objectId.isNotBlank()) {
                                                    newUriMapping[att.objectId] = item.uri
                                                }
                                                uploadedAttachments.add(att)
                                            }
                                        }
                                        if (newUriMapping.isNotEmpty()) {
                                            localUriByObjectId = localUriByObjectId + newUriMapping
                                        }
                                        withContext(Dispatchers.IO) {
                                            MassOpenApiClient.submitRun(
                                                baseUrl = baseUrl,
                                                token = token,
                                                spaceId = spaceId,
                                                sessionId = activeSession.id,
                                                text = textToSend,
                                                attachmentIds = uploadedAttachments.map { it.id }
                                            )
                                        }
                                    }
                                    pendingDraft = null
                                    acceptedDraft = SubmittedDraft(submittedRun, textToSend, uploadedAttachments)
                                    runs = listOf(submittedRun) + runs.filterNot { it.id == submittedRun.id }
                                    val currentSession = session ?: activeSession
                                    val refreshedTitle = if (currentSession.title.isBlank()) {
                                        runCatching {
                                            withContext(Dispatchers.IO) {
                                                MassOpenApiClient.getSession(baseUrl, token, spaceId, activeSession.id)
                                            }
                                        }.getOrNull()?.title.orEmpty()
                                    } else {
                                        ""
                                    }
                                    val touched = currentSession.let { current ->
                                        val nextUpdated = submittedRun.createdAt.ifBlank { current.effectiveUpdatedAt }
                                        current.copy(
                                            title = current.title.ifBlank { refreshedTitle },
                                            updatedAt = nextUpdated
                                        )
                                    }
                                    session = touched
                                    onTitleUpdated(touched.displayTitle)
                                    onSessionUpserted(touched)
                                    startWatchingRun(activeSession.id, submittedRun)
                                } catch (t: Throwable) {
                                    pendingDraft = null
                                    inputText = textToSend
                                    pendingImages = updatedImages
                                    errorMessage = t.message ?: "发送消息失败"
                                } finally {
                                    sending = false
                                }
                            }
                        }
                    ) {
                        if (sending || answering) {
                            CircularProgressIndicator(
                                color = Color.White,
                                modifier = Modifier.size(18.dp),
                                strokeWidth = 2.dp
                            )
                        } else {
                            Icon(
                                Icons.AutoMirrored.Filled.Send,
                                contentDescription = if (waiting) "发送回复" else "发送",
                                tint = if (canSend) Color.White else MassColors.Subtle,
                                modifier = Modifier.size(18.dp)
                            )
                        }
                    }
                }
            }
        }
    }

    val previewTarget = lightboxImage
    if (previewTarget != null) {
        ImageLightboxDialog(
            image = previewTarget,
            baseUrl = baseUrl,
            token = token,
            spaceId = spaceId,
            onDismiss = { lightboxImage = null }
        )
    }

    val processToInspect = activeProcessKey?.let { feedSnapshot.processByKey[it] }
    if (processToInspect != null) {
        AssistantProcessBottomSheet(
            data = processToInspect,
            onDismiss = { activeProcessKey = null }
        )
    }

    val episodeToInspect = inspectingEpisode
    if (episodeToInspect != null) {
        EpisodeProcessSheet(
            baseUrl = baseUrl,
            token = token,
            spaceId = spaceId,
            episode = episodeToInspect,
            cancelling = cancellingEpisodeRunId == episodeToInspect.runId,
            onCancel = { cancelBackgroundEpisode(episodeToInspect) },
            onOpenDiagnostics = {
                DiagnosticsActivity.start(
                    context = context,
                    spaceId = spaceId,
                    sessionId = episodeToInspect.sessionId,
                    agentId = agentId,
                    runId = episodeToInspect.runId,
                    baseUrl = baseUrl
                )
            },
            onDismiss = { inspectingEpisode = null }
        )
    }
}

@Immutable
private data class LocalUriMap(val map: Map<String, Uri>)

@Composable
private fun SessionMessageFeed(
    listState: LazyListState,
    feed: ChatFeedSnapshot,
    showLoadOlder: Boolean,
    loadingOlder: Boolean,
    baseUrl: String,
    token: String,
    spaceId: String,
    localUriMap: LocalUriMap,
    currentPlan: RunPlan?,
    waitingInteraction: PendingInteraction?,
    answering: Boolean,
    answerError: String,
    hasRunStatus: Boolean,
    effectiveRunStatus: String,
    busy: Boolean,
    waiting: Boolean,
    stopRequested: Boolean,
    hasLiveText: Boolean,
    statusError: String,
    pendingDraft: PendingSendDraft?,
    onLoadOlder: () -> Unit,
    onImageClick: (LightboxImage) -> Unit,
    onOpenProcess: (String) -> Unit,
    onInspectEpisode: (EpisodeSummary) -> Unit,
    onSubmitAnswer: (List<InteractionAnswerItem>) -> Unit,
    onSkipAnswer: () -> Unit,
    onCancelWaiting: (() -> Unit)?
) {
    LazyColumn(
        state = listState,
        modifier = Modifier.fillMaxSize(),
        contentPadding = PaddingValues(horizontal = 16.dp, vertical = 16.dp),
        verticalArrangement = Arrangement.Top
    ) {
        if (showLoadOlder) {
            item(key = "load-older", contentType = "load_older") {
                Box(
                    modifier = Modifier
                        .fillMaxWidth()
                        .padding(bottom = 12.dp),
                    contentAlignment = Alignment.Center
                ) {
                    if (loadingOlder) {
                        CircularProgressIndicator(
                            color = MassColors.Focus,
                            strokeWidth = 2.dp,
                            modifier = Modifier.size(22.dp)
                        )
                    } else {
                        TextButton(onClick = onLoadOlder) {
                            Text("加载更早的消息", color = MassColors.AccentText, fontSize = MassType.SubBody)
                        }
                    }
                }
            }
        }

        items(
            items = feed.items,
            key = { it.key },
            contentType = { it.contentType }
        ) { item ->
            val topPad = item.topPaddingDp.dp
            when (item) {
                is ChatFeedItem.UserMessage -> {
                    Box(modifier = Modifier.padding(top = topPad)) {
                        UserMessageBubble(
                            message = item.message,
                            pending = false,
                            baseUrl = baseUrl,
                            token = token,
                            spaceId = spaceId,
                            localUriByObjectId = localUriMap.map,
                            onImageClick = onImageClick
                        )
                    }
                }

                is ChatFeedItem.ProcessToggle -> {
                    AssistantFeedRow(
                        showIcon = item.showAssistantIcon,
                        topPadding = topPad,
                        iconTopPadding = 6.dp
                    ) {
                        ProcessTriggerPill(
                            label = processSummaryLabel(item.reasoningCount, item.toolCount),
                            onClick = { onOpenProcess(item.processKey) }
                        )
                    }
                }

                is ChatFeedItem.AssistantLiveText -> {
                    AssistantFeedRow(
                        showIcon = item.showAssistantIcon,
                        topPadding = topPad
                    ) {
                        val startPad = if (item.indented) 10.dp else 0.dp
                        SelectionContainer(
                            modifier = Modifier
                                .fillMaxWidth()
                                .padding(start = startPad)
                        ) {
                            Text(
                                text = if (item.showCursor) "${item.text} ▍" else item.text,
                                color = MassColors.Text,
                                fontSize = MassType.Body,
                                lineHeight = MassType.BodyLineHeight
                            )
                        }
                    }
                }

                is ChatFeedItem.AssistantMarkdownBlock -> {
                    AssistantFeedRow(
                        showIcon = item.showAssistantIcon,
                        topPadding = topPad
                    ) {
                        val startPad = if (item.indented) 10.dp else 0.dp
                        val blockMod = Modifier
                            .fillMaxWidth()
                            .padding(start = startPad)
                        when (item.block) {
                            MdBlock.Divider, is MdBlock.Table -> {
                                MarkdownBlockView(block = item.block, modifier = blockMod)
                            }
                            else -> {
                                SelectionContainer(modifier = blockMod) {
                                    MarkdownBlockView(block = item.block)
                                }
                            }
                        }
                    }
                }

                is ChatFeedItem.AssistantNotice -> {
                    AssistantFeedRow(
                        showIcon = item.showAssistantIcon,
                        topPadding = topPad
                    ) {
                        val startPad = if (item.indented) 10.dp else 0.dp
                        Text(
                            text = item.text,
                            color = MassColors.Warning,
                            fontSize = MassType.Meta,
                            modifier = Modifier.padding(start = startPad)
                        )
                    }
                }

                is ChatFeedItem.AssistantTools -> {
                    AssistantFeedRow(
                        showIcon = item.showAssistantIcon,
                        topPadding = topPad
                    ) {
                        val startPad = if (item.indented) 10.dp else 0.dp
                        Box(
                            modifier = Modifier
                                .fillMaxWidth()
                                .padding(start = startPad)
                        ) {
                            ToolActivityCollapsible(tools = item.tools, subagents = item.subagents)
                        }
                    }
                }

                is ChatFeedItem.ProactiveBar -> {
                    Box(modifier = Modifier.padding(start = 26.dp, top = topPad)) {
                        ProactiveDeliveryBar(
                            hasEpisode = item.episode != null,
                            onInspect = {
                                item.episode?.let(onInspectEpisode)
                            }
                        )
                    }
                }
            }
        }

        if (currentPlan != null) {
            item(key = "run-plan-${currentPlan.revision}", contentType = "run_plan") {
                Box(modifier = Modifier.padding(top = 16.dp)) {
                    RunPlanCard(plan = currentPlan)
                }
            }
        }

        if (waitingInteraction != null) {
            item(key = "pending-interaction-${waitingInteraction.callId}", contentType = "pending_interaction") {
                Box(modifier = Modifier.padding(top = 16.dp)) {
                    AskUserCard(
                        interaction = waitingInteraction,
                        pending = answering,
                        error = answerError,
                        onSubmit = onSubmitAnswer,
                        onSkip = onSkipAnswer
                    )
                }
            }
        }

        if (hasRunStatus) {
            item(key = "run-status", contentType = "run_status") {
                Box(modifier = Modifier.padding(top = 16.dp)) {
                    RunStatusRow(
                        status = effectiveRunStatus,
                        busy = busy,
                        waiting = waiting,
                        stopRequested = stopRequested,
                        hasLiveText = hasLiveText,
                        error = statusError,
                        onCancelWaiting = onCancelWaiting
                    )
                }
            }
        }

        if (pendingDraft != null) {
            item(key = "pending-user", contentType = "pending_user") {
                Box(modifier = Modifier.padding(top = 16.dp)) {
                    UserMessageBubble(
                        message = ChatMessage(
                            id = "pending-user",
                            runId = "",
                            role = "user",
                            sequence = "",
                            content = pendingDraft.text
                        ),
                        pending = true,
                        baseUrl = baseUrl,
                        token = token,
                        spaceId = spaceId,
                        localImages = pendingDraft.images,
                        onImageClick = onImageClick
                    )
                }
            }
        }
    }
}

@OptIn(ExperimentalLayoutApi::class)
@Composable
private fun UserMessageBubble(
    message: ChatMessage,
    pending: Boolean,
    baseUrl: String,
    token: String,
    spaceId: String,
    localImages: List<PendingLocalImage> = emptyList(),
    localUriByObjectId: Map<String, Uri> = emptyMap(),
    onImageClick: (LightboxImage) -> Unit = {}
) {
    val imageAttachments = remember(message.attachments) {
        message.attachments.filter { it.isImage }
    }
    val fileAttachments = remember(message.attachments) {
        message.attachments.filterNot { it.isImage }
    }
    val hasMedia = imageAttachments.isNotEmpty() || fileAttachments.isNotEmpty() || localImages.isNotEmpty()

    Row(
        modifier = Modifier.fillMaxWidth(),
        horizontalArrangement = Arrangement.End
    ) {
        Surface(
            color = MassColors.UserBubbleBg,
            shape = RoundedCornerShape(18.dp),
            border = BorderStroke(1.dp, MassColors.UserBubbleBorder),
            modifier = Modifier.widthIn(max = 310.dp)
        ) {
            Column(
                modifier = Modifier.padding(horizontal = 15.dp, vertical = 10.dp),
                verticalArrangement = Arrangement.spacedBy(8.dp)
            ) {
                if (imageAttachments.isNotEmpty()) {
                    FlowRow(
                        horizontalArrangement = Arrangement.spacedBy(8.dp),
                        verticalArrangement = Arrangement.spacedBy(8.dp)
                    ) {
                        val thumbSize = if (imageAttachments.size == 1) 168.dp else 96.dp
                        imageAttachments.forEach { att ->
                            val fallbackUri = localUriByObjectId[att.objectId]
                            RemoteAttachmentThumbnail(
                                baseUrl = baseUrl,
                                token = token,
                                spaceId = spaceId,
                                attachment = att,
                                fallbackUri = fallbackUri,
                                modifier = Modifier.size(thumbSize),
                                onClick = {
                                    onImageClick(
                                        LightboxImage(
                                            name = att.name,
                                            objectId = att.objectId,
                                            localUri = fallbackUri,
                                            width = att.width,
                                            height = att.height
                                        )
                                    )
                                }
                            )
                        }
                    }
                }
                if (localImages.isNotEmpty()) {
                    FlowRow(
                        horizontalArrangement = Arrangement.spacedBy(8.dp),
                        verticalArrangement = Arrangement.spacedBy(8.dp)
                    ) {
                        val thumbSize = if (localImages.size == 1) 168.dp else 96.dp
                        localImages.forEach { img ->
                            LocalUriThumbnail(
                                uri = img.uri,
                                contentDescription = img.name,
                                modifier = Modifier.size(thumbSize),
                                onClick = {
                                    onImageClick(LightboxImage(name = img.name, localUri = img.uri))
                                }
                            )
                        }
                    }
                }
                if (fileAttachments.isNotEmpty()) {
                    SelectionContainer {
                        Column(verticalArrangement = Arrangement.spacedBy(4.dp)) {
                            fileAttachments.forEach { att ->
                                Text(
                                    text = "📎 ${att.name}",
                                    color = MassColors.AccentText,
                                    fontSize = MassType.Meta,
                                    maxLines = 1,
                                    overflow = TextOverflow.Ellipsis
                                )
                            }
                        }
                    }
                }
                if (message.content.isNotBlank() || !hasMedia) {
                    SelectionContainer {
                        Text(
                            text = message.content.ifEmpty { "(空消息)" },
                            color = MassColors.Text,
                            fontSize = MassType.Body,
                            lineHeight = MassType.BodyLineHeight
                        )
                    }
                }
                if (pending) {
                    Text(
                        text = "正在发送…",
                        color = MassColors.Muted,
                        fontSize = MassType.Meta
                    )
                }
            }
        }
    }
}

@Composable
private fun AssistantFeedRow(
    showIcon: Boolean,
    topPadding: Dp,
    iconTopPadding: Dp = 3.dp,
    content: @Composable () -> Unit
) {
    Row(
        modifier = Modifier
            .fillMaxWidth()
            .padding(top = topPadding),
        verticalAlignment = Alignment.Top
    ) {
        Box(
            modifier = Modifier
                .width(26.dp)
                .padding(top = iconTopPadding),
            contentAlignment = Alignment.TopStart
        ) {
            if (showIcon) {
                Icon(
                    painter = painterResource(id = R.drawable.ic_mass_ai_sparkle),
                    contentDescription = "AI助手",
                    tint = MassColors.AccentText,
                    modifier = Modifier.size(18.dp)
                )
            }
        }
        Box(modifier = Modifier.weight(1f)) {
            content()
        }
    }
}

@Composable
private fun ProcessTriggerPill(
    label: String,
    onClick: () -> Unit
) {
    Surface(
        color = MassColors.Surface,
        shape = RoundedCornerShape(999.dp),
        border = BorderStroke(1.dp, Color.White.copy(alpha = 0.08f)),
        modifier = Modifier
            .clip(RoundedCornerShape(999.dp))
            .clickable(onClick = onClick)
    ) {
        Row(
            modifier = Modifier.padding(start = 11.dp, end = 9.dp, top = 5.dp, bottom = 5.dp),
            verticalAlignment = Alignment.CenterVertically,
            horizontalArrangement = Arrangement.spacedBy(5.dp)
        ) {
            Text(
                text = label,
                color = MassColors.Muted,
                fontSize = MassType.SubBody
            )
            Icon(
                painter = painterResource(id = R.drawable.ic_mass_chevron),
                contentDescription = null,
                tint = MassColors.Subtle,
                modifier = Modifier.size(13.dp)
            )
        }
    }
}

@OptIn(ExperimentalMaterial3Api::class)
@Composable
private fun AssistantProcessBottomSheet(
    data: AssistantProcessSheetData,
    onDismiss: () -> Unit
) {
    val sheetState = rememberModalBottomSheetState(skipPartiallyExpanded = true)
    val title = when {
        data.reasoningCount > 0 && data.toolCount > 0 -> "思考与工具过程"
        data.toolCount > 0 -> "工具执行过程"
        else -> "思考过程"
    }
    val subtitle = buildList {
        if (data.reasoningCount > 0) add("${data.reasoningCount} 段思考")
        if (data.toolCount > 0) add("${data.toolCount} 次工具调用")
    }.joinToString(" · ")
    val subByCall = remember(data.subagents) {
        data.subagents.filter { it.parentCallId.isNotBlank() }.associateBy { it.parentCallId }
    }

    ModalBottomSheet(
        onDismissRequest = onDismiss,
        sheetState = sheetState,
        containerColor = MassColors.Surface,
        dragHandle = { BottomSheetDefaults.DragHandle(color = MassColors.Border) }
    ) {
        Column(modifier = Modifier.fillMaxWidth()) {
            Row(
                modifier = Modifier
                    .fillMaxWidth()
                    .padding(start = 18.dp, end = 10.dp, bottom = 10.dp),
                verticalAlignment = Alignment.CenterVertically,
                horizontalArrangement = Arrangement.spacedBy(10.dp)
            ) {
                Icon(
                    painter = painterResource(id = R.drawable.ic_mass_ai_sparkle),
                    contentDescription = null,
                    tint = MassColors.AccentText,
                    modifier = Modifier.size(18.dp)
                )
                Column(
                    modifier = Modifier.weight(1f),
                    verticalArrangement = Arrangement.spacedBy(2.dp)
                ) {
                    Text(
                        text = title,
                        color = MassColors.Text,
                        fontSize = MassType.SheetTitle,
                        fontWeight = FontWeight.SemiBold
                    )
                    if (subtitle.isNotBlank()) {
                        Text(
                            text = subtitle,
                            color = MassColors.AccentText,
                            fontSize = MassType.Meta
                        )
                    }
                }
                IconButton(onClick = onDismiss) {
                    Icon(
                        imageVector = Icons.Default.Close,
                        contentDescription = "关闭",
                        tint = MassColors.Muted,
                        modifier = Modifier.size(20.dp)
                    )
                }
            }

            HorizontalDivider(color = MassColors.Border.copy(alpha = 0.6f))

            Column(
                modifier = Modifier
                    .fillMaxWidth()
                    .heightIn(min = 160.dp, max = 560.dp)
                    .verticalScroll(rememberScrollState())
                    .padding(horizontal = 16.dp, vertical = 14.dp),
                verticalArrangement = Arrangement.spacedBy(12.dp)
            ) {
                var thoughtIndex = 0
                data.processSteps.forEach { step ->
                    val hasThought = step.text.trim().isNotEmpty() || step.truncated
                    if (hasThought) {
                        thoughtIndex++
                        val accentBarColor = MassColors.Focus.copy(alpha = 0.5f)
                        Column(
                            modifier = Modifier
                                .fillMaxWidth()
                                .clip(RoundedCornerShape(topEnd = 10.dp, bottomEnd = 10.dp))
                                .background(Color.White.copy(alpha = 0.03f))
                                .drawBehind {
                                    drawRect(
                                        color = accentBarColor,
                                        topLeft = Offset.Zero,
                                        size = Size(2.dp.toPx(), size.height)
                                    )
                                }
                                .padding(start = 12.dp, end = 12.dp, top = 9.dp, bottom = 10.dp),
                            verticalArrangement = Arrangement.spacedBy(6.dp)
                        ) {
                            if (data.reasoningCount > 1) {
                                Text(
                                    text = "步骤 $thoughtIndex · 思考过程",
                                    color = MassColors.AccentText,
                                    fontSize = MassType.Micro,
                                    fontWeight = FontWeight.SemiBold
                                )
                            }
                            if (step.text.isNotEmpty()) {
                                val isLiveUnclosed = step.live != null && (!step.live.closed || step.live.incomplete)
                                if (isLiveUnclosed) {
                                    SelectionContainer {
                                        Text(
                                            text = if (!step.live!!.closed && !step.live.incomplete) "${step.text} ▍" else step.text,
                                            color = MassColors.Muted,
                                            fontSize = MassType.SubBody,
                                            lineHeight = MassType.SubBodyLineHeight
                                        )
                                    }
                                } else {
                                    MassMarkdown(text = step.text)
                                }
                            }
                            if (step.live?.incomplete == true) {
                                Text(
                                    text = "输出未完成",
                                    color = MassColors.Warning,
                                    fontSize = MassType.Meta
                                )
                            }
                            if (step.truncated) {
                                Text(
                                    text = "（内容超过 8192 字节已在历史接口截断）",
                                    color = MassColors.Warning,
                                    fontSize = MassType.Meta
                                )
                            }
                        }
                    }

                    if (step.tools.isNotEmpty()) {
                        Column(
                            modifier = Modifier.fillMaxWidth(),
                            verticalArrangement = Arrangement.spacedBy(8.dp)
                        ) {
                            step.tools.forEach { tool ->
                                if (tool.name == "run_subagent") {
                                    SubagentToolCard(tool = tool, live = subByCall[tool.id])
                                } else {
                                    SingleToolItem(tool = tool)
                                }
                            }
                        }
                    }
                }

                if (data.unattached.isNotEmpty()) {
                    Column(
                        modifier = Modifier.fillMaxWidth(),
                        verticalArrangement = Arrangement.spacedBy(8.dp)
                    ) {
                        data.unattached.forEach { tool ->
                            if (tool.name == "run_subagent") {
                                SubagentToolCard(tool = tool, live = subByCall[tool.id])
                            } else {
                                SingleToolItem(tool = tool)
                            }
                        }
                    }
                }

                Spacer(modifier = Modifier.height(8.dp))
            }
        }
    }
}

@Composable
internal fun AssistantTurnView(
    messages: List<ChatMessage>,
    liveState: LiveRunState?,
    run: RunSummary?,
    isLatest: Boolean
) {
    val turn = remember(messages, liveState, run, isLatest) {
        buildAssistantTurn(messages, liveState, run, isLatest)
    }
    if (turn.steps.isEmpty() && turn.unattached.isEmpty()) return
    val subagents = liveState?.subagents.orEmpty()
    val showCollapsedProcess = turn.collapseProcess && turn.finalStep != null
    var processSheetOpen by remember(run?.id, turn.finalStep?.id) { mutableStateOf(false) }

    AssistantFeedRow(
        showIcon = true,
        topPadding = 0.dp,
        iconTopPadding = if (showCollapsedProcess) 6.dp else 3.dp
    ) {
        Column(
            modifier = Modifier.fillMaxWidth(),
            verticalArrangement = Arrangement.spacedBy(10.dp)
        ) {
            if (showCollapsedProcess) {
                ProcessTriggerPill(
                    label = processSummaryLabel(turn.reasoningCount, turn.toolCount),
                    onClick = { processSheetOpen = true }
                )
                AssistantStepBlock(step = turn.finalStep!!, subagents = subagents)
            } else {
                turn.steps.forEach { step ->
                    AssistantStepBlock(step = step, subagents = subagents)
                }
                if (turn.unattached.isNotEmpty()) {
                    ToolActivityCollapsible(tools = turn.unattached, subagents = subagents)
                }
            }
        }
    }

    if (processSheetOpen && showCollapsedProcess) {
        AssistantProcessBottomSheet(
            data = AssistantProcessSheetData(
                processKey = "${run?.id.orEmpty()}:${turn.finalStep!!.id}",
                processSteps = turn.processSteps,
                unattached = turn.unattached,
                subagents = subagents,
                reasoningCount = turn.reasoningCount,
                toolCount = turn.toolCount
            ),
            onDismiss = { processSheetOpen = false }
        )
    }
}

@Composable
private fun AssistantStepBlock(
    step: AssistantStep,
    subagents: List<SubagentState>
) {
    Column(
        modifier = Modifier.fillMaxWidth(),
        verticalArrangement = Arrangement.spacedBy(6.dp)
    ) {
        if (step.text.isNotEmpty()) {
            val isLiveUnclosed = step.live != null && (!step.live.closed || step.live.incomplete)
            if (isLiveUnclosed) {
                val showCursor = !step.live!!.closed && !step.live.incomplete
                SelectionContainer {
                    Text(
                        text = if (showCursor) "${step.text} ▍" else step.text,
                        color = MassColors.Text,
                        fontSize = MassType.Body,
                        lineHeight = MassType.BodyLineHeight
                    )
                }
            } else {
                MassMarkdown(text = step.text)
            }
        }
        if (step.live?.incomplete == true) {
            Text(
                text = "输出未完成",
                color = MassColors.Warning,
                fontSize = MassType.Meta
            )
        }
        if (step.truncated) {
            Text(
                text = "（内容超过 8192 字节已在历史接口截断）",
                color = MassColors.Warning,
                fontSize = MassType.Meta
            )
        }
        if (step.tools.isNotEmpty()) {
            ToolActivityCollapsible(tools = step.tools, subagents = subagents)
        }
    }
}

@Composable
private fun ToolActivityCollapsible(
    tools: List<ToolCallState>,
    subagents: List<SubagentState> = emptyList()
) {
    if (tools.isEmpty()) return
    val hasRunningSubagent = tools.any { it.name == "run_subagent" && it.status == "running" }
    var expanded by remember { mutableStateOf(hasRunningSubagent) }
    LaunchedEffect(hasRunningSubagent) {
        if (hasRunningSubagent) expanded = true
    }
    val subByCall = remember(subagents) {
        subagents.filter { it.parentCallId.isNotBlank() }.associateBy { it.parentCallId }
    }
    val runningCount = tools.count { it.status == "running" || it.status == "parameters" || it.status == "parameters_complete" }

    Column(
        modifier = Modifier.fillMaxWidth(),
        verticalArrangement = Arrangement.spacedBy(6.dp)
    ) {
        Row(
            modifier = Modifier
                .clip(RoundedCornerShape(6.dp))
                .clickable { expanded = !expanded }
                .padding(vertical = 4.dp, horizontal = 2.dp),
            verticalAlignment = Alignment.CenterVertically,
            horizontalArrangement = Arrangement.spacedBy(6.dp)
        ) {
            Text(
                text = if (expanded) "▾" else "▸",
                color = MassColors.Muted,
                fontSize = MassType.Meta
            )
            Text(
                text = if (runningCount > 0) "工具调用 · ${tools.size}（运行中）" else "工具调用 · ${tools.size}",
                color = MassColors.Muted,
                fontSize = MassType.SubBody
            )
        }

        if (expanded) {
            Column(
                modifier = Modifier
                    .fillMaxWidth()
                    .padding(start = 12.dp),
                verticalArrangement = Arrangement.spacedBy(6.dp)
            ) {
                tools.forEach { tool ->
                    if (tool.name == "run_subagent") {
                        SubagentToolCard(tool = tool, live = subByCall[tool.id])
                    } else {
                        SingleToolItem(tool = tool)
                    }
                }
            }
        }
    }
}

@Composable
private fun SingleToolItem(tool: ToolCallState) {
    var detailOpen by remember(tool.id) { mutableStateOf(false) }
    val statusColor = when (tool.status) {
        "completed", "succeeded" -> MassColors.Success
        "failed", "error", "result_unavailable" -> MassColors.Danger
        "cancelled" -> MassColors.Warning
        else -> MassColors.Focus
    }

    Surface(
        color = MassColors.Surface,
        shape = RoundedCornerShape(10.dp),
        border = BorderStroke(1.dp, MassColors.Border.copy(alpha = 0.7f)),
        modifier = Modifier.fillMaxWidth()
    ) {
        Column(modifier = Modifier.fillMaxWidth()) {
            Row(
                modifier = Modifier
                    .fillMaxWidth()
                    .clickable { detailOpen = !detailOpen }
                    .padding(horizontal = 10.dp, vertical = 9.dp),
                verticalAlignment = Alignment.CenterVertically,
                horizontalArrangement = Arrangement.spacedBy(6.dp)
            ) {
                Text(
                    text = if (detailOpen) "▾" else "▸",
                    color = MassColors.Muted,
                    fontSize = MassType.Meta
                )
                Text(
                    text = tool.name,
                    color = MassColors.Text,
                    fontSize = MassType.SubBody,
                    fontFamily = FontFamily.Monospace,
                    maxLines = 1,
                    overflow = TextOverflow.Ellipsis,
                    modifier = Modifier.weight(1f)
                )
                Text(
                    text = toolStatusLabel(tool.status),
                    color = statusColor,
                    fontSize = MassType.Meta
                )
            }

            if (detailOpen) {
                Column(
                    modifier = Modifier
                        .fillMaxWidth()
                        .padding(start = 10.dp, end = 10.dp, bottom = 10.dp),
                    verticalArrangement = Arrangement.spacedBy(8.dp)
                ) {
                    if (tool.standard && tool.arguments.isNotBlank()) {
                        ToolPayloadBox(label = "参数", content = tool.arguments)
                    } else if (!tool.standard) {
                        Text(
                            text = "完整参数可在运行详情 Trace 中查看。",
                            color = MassColors.Muted,
                            fontSize = MassType.Meta
                        )
                    }
                    if (tool.result.isNotBlank()) {
                        ToolPayloadBox(label = "结果", content = tool.result)
                    }
                }
            }
        }
    }
}

@Composable
private fun ToolPayloadBox(label: String, content: String) {
    Column(verticalArrangement = Arrangement.spacedBy(4.dp)) {
        Text(text = label, color = MassColors.Subtle, fontSize = MassType.Micro)
        Box(
            modifier = Modifier
                .fillMaxWidth()
                .clip(RoundedCornerShape(8.dp))
                .background(MassColors.SurfaceRaised)
                .horizontalScroll(rememberScrollState())
                .padding(10.dp)
        ) {
            SelectionContainer {
                Text(
                    text = content.take(12000),
                    color = MassColors.Text,
                    fontSize = MassType.Meta,
                    lineHeight = 20.sp,
                    fontFamily = FontFamily.Monospace
                )
            }
        }
    }
}

@Composable
private fun RunPlanCard(plan: RunPlan) {
    var open by remember { mutableStateOf(true) }
    val total = plan.steps.size
    val resolved = plan.steps.count { it.status == "completed" || it.status == "skipped" }
    val active = plan.steps.firstOrNull { it.status == "in_progress" }
    val allDone = total > 0 && resolved == total
    val ratio = if (total > 0) resolved.toFloat() / total.toFloat() else 0f

    Surface(
        color = MassColors.Surface,
        shape = RoundedCornerShape(14.dp),
        border = BorderStroke(1.dp, MassColors.Border.copy(alpha = 0.7f)),
        modifier = Modifier.fillMaxWidth()
    ) {
        Column(modifier = Modifier.fillMaxWidth()) {
            Box(
                modifier = Modifier
                    .fillMaxWidth()
                    .height(2.dp)
                    .background(Color.White.copy(alpha = 0.06f))
            ) {
                Box(
                    modifier = Modifier
                        .fillMaxWidth(ratio)
                        .height(2.dp)
                        .background(if (allDone) MassColors.Success else MassColors.Focus)
                )
            }
            Row(
                modifier = Modifier
                    .fillMaxWidth()
                    .clickable { open = !open }
                    .padding(horizontal = 14.dp, vertical = 10.dp),
                verticalAlignment = Alignment.CenterVertically,
                horizontalArrangement = Arrangement.spacedBy(8.dp)
            ) {
                Text(
                    text = "任务计划",
                    color = MassColors.Text,
                    fontSize = MassType.Item,
                    fontWeight = FontWeight.SemiBold
                )
                Text(
                    text = "$resolved/$total",
                    color = when {
                        allDone -> MassColors.Success
                        active != null -> MassColors.Focus
                        else -> MassColors.Muted
                    },
                    fontSize = MassType.SubBody
                )
                if (!open && active != null) {
                    Text(
                        text = "· ${active.title}",
                        color = MassColors.Muted,
                        fontSize = MassType.SubBody,
                        maxLines = 1,
                        overflow = TextOverflow.Ellipsis,
                        modifier = Modifier.weight(1f)
                    )
                } else {
                    Spacer(modifier = Modifier.weight(1f))
                }
                Text(
                    text = if (open) "▾" else "▸",
                    color = MassColors.Muted,
                    fontSize = MassType.Meta
                )
            }
            if (open) {
                Column(
                    modifier = Modifier.padding(start = 14.dp, end = 14.dp, bottom = 12.dp),
                    verticalArrangement = Arrangement.spacedBy(6.dp)
                ) {
                    plan.steps.forEach { step ->
                        val dotColor = when (step.status) {
                            "completed" -> MassColors.Success
                            "in_progress" -> MassColors.Focus
                            "skipped" -> MassColors.Subtle
                            else -> MassColors.Border
                        }
                        Row(
                            verticalAlignment = Alignment.CenterVertically,
                            horizontalArrangement = Arrangement.spacedBy(8.dp)
                        ) {
                            Box(
                                modifier = Modifier
                                    .size(7.dp)
                                    .clip(CircleShape)
                                    .background(dotColor)
                            )
                            SelectionContainer(modifier = Modifier.weight(1f)) {
                                Text(
                                    text = step.title,
                                    color = if (step.status == "skipped") MassColors.Subtle else MassColors.Text,
                                    fontSize = MassType.SubBody,
                                    lineHeight = MassType.SubBodyLineHeight
                                )
                            }
                            if (step.status == "in_progress") {
                                Text("进行中", color = MassColors.Focus, fontSize = MassType.Micro)
                            }
                        }
                    }
                }
            }
        }
    }
}

@Composable
private fun RunStatusRow(
    status: String,
    busy: Boolean,
    waiting: Boolean = false,
    stopRequested: Boolean,
    hasLiveText: Boolean,
    error: String,
    onCancelWaiting: (() -> Unit)? = null
) {
    if (status.isBlank()) return
    val textColor = when (status) {
        "failed" -> MassColors.Danger
        "waiting_input" -> MassColors.Focus
        "succeeded" -> MassColors.Muted
        else -> MassColors.Muted
    }
    Row(
        modifier = Modifier
            .fillMaxWidth()
            .padding(vertical = 2.dp),
        verticalAlignment = Alignment.CenterVertically,
        horizontalArrangement = Arrangement.spacedBy(8.dp)
    ) {
        when {
            busy || waiting -> {
                Box(
                    modifier = Modifier
                        .size(8.dp)
                        .clip(CircleShape)
                        .background(MassColors.Focus)
                )
            }
            status == "succeeded" -> {
                Text("✓", color = MassColors.Success, fontSize = MassType.SubBody, fontWeight = FontWeight.Bold)
            }
            status == "failed" -> {
                Text("!", color = MassColors.Danger, fontSize = MassType.SubBody, fontWeight = FontWeight.Bold)
            }
        }
        Text(
            text = runStatusLabel(status),
            color = textColor,
            fontSize = MassType.SubBody,
            fontWeight = FontWeight.SemiBold
        )
        val detail = when {
            busy && stopRequested -> "正在停止，等待文件收尾"
            waiting -> "请回答上方问题或在下方输入框回复"
            error.isNotBlank() -> error
            busy && !hasLiveText -> "等待回复…"
            else -> ""
        }
        if (detail.isNotBlank()) {
            SelectionContainer(modifier = Modifier.weight(1f, fill = false)) {
                Text(
                    text = detail,
                    color = if (status == "failed") MassColors.Danger else MassColors.Muted,
                    fontSize = MassType.SubBody,
                    lineHeight = MassType.SubBodyLineHeight,
                    maxLines = 4,
                    overflow = TextOverflow.Ellipsis
                )
            }
        }
        if (waiting && onCancelWaiting != null) {
            TextButton(
                enabled = !stopRequested,
                contentPadding = PaddingValues(horizontal = 6.dp, vertical = 0.dp),
                onClick = onCancelWaiting
            ) {
                Text(if (stopRequested) "正在停止" else "取消本次运行", color = MassColors.Danger, fontSize = MassType.SubBody)
            }
        }
    }
}

private fun isCompleteFinalCandidate(step: AssistantStep?): Boolean {
    return step != null &&
        step.tools.isEmpty() &&
        step.live?.incomplete != true &&
        (step.live == null || step.live.closed) &&
        (step.text.isNotEmpty() || step.truncated)
}

internal fun processSummaryLabel(reasoningCount: Int, toolCount: Int): String {
    val parts = buildList {
        if (reasoningCount > 0) add("${reasoningCount} 段思考")
        if (toolCount > 0) add("${toolCount} 次工具调用")
    }
    val title = when {
        reasoningCount > 0 && toolCount > 0 -> "思考与工具过程"
        toolCount > 0 -> "工具执行过程"
        else -> "思考过程"
    }
    return if (parts.isNotEmpty()) "$title · ${parts.joinToString(" · ")}" else title
}

/**
 * Mirrors frontend assistantTurn.ts buildAssistantTurn():
 * merges persisted messages and live streamed messages by message ID,
 * attaches tools via parentMessageId, folds textless tool steps into the previous step,
 * and identifies collapsible intermediate process steps once a final response is ready.
 */
internal fun buildAssistantTurn(
    messages: List<ChatMessage>,
    liveState: LiveRunState?,
    run: RunSummary? = null,
    isLatest: Boolean = false
): AssistantTurnModel {
    val positions = messages.mapIndexed { idx, msg -> msg.id to idx }.toMap()
    val liveToolsById = liveState?.tools?.associateBy { it.id }.orEmpty()
    val toolsByMessage = linkedMapOf<String, MutableList<ToolCallState>>()
    liveToolsById.values.forEach { tool ->
        if (tool.parentMessageId.isNotBlank()) {
            toolsByMessage.getOrPut(tool.parentMessageId) { mutableListOf() }.add(tool)
        }
    }

    val attachedIds = mutableSetOf<String>()
    val steps = mutableListOf<AssistantStep>()

    fun addStep(saved: ChatMessage?, live: LiveUiMessage?) {
        val id = live?.id ?: saved?.id ?: return
        val savedText = saved?.content.orEmpty()
        val text = if (live != null && live.text.length >= savedText.length) live.text else savedText
        val truncated = saved?.truncated == true && text.length <= savedText.length

        val mergedTools = linkedMapOf<String, ToolCallState>()
        saved?.tools?.forEach { mergedTools[it.id] = it }
        toolsByMessage[id]?.forEach { tool ->
            if (!mergedTools.containsKey(tool.id)) {
                mergedTools[tool.id] = tool
            }
        }
        val calls = mergedTools.values.map { tool ->
            attachedIds.add(tool.id)
            val active = liveToolsById[tool.id]
            if (active != null) {
                active.copy(
                    arguments = active.arguments.ifBlank { tool.arguments },
                    result = active.result.ifBlank { tool.result }
                )
            } else {
                tool
            }
        }

        if (text.isEmpty() && !truncated) {
            if (calls.isEmpty()) return
            val previous = steps.lastOrNull()
            if (previous != null) {
                steps[steps.lastIndex] = previous.copy(tools = previous.tools + calls)
                return
            }
        }
        steps.add(
            AssistantStep(
                id = id,
                sourceEventId = saved?.sourceEventId.orEmpty(),
                text = text,
                live = live,
                truncated = truncated,
                tools = calls
            )
        )
    }

    var next = 0
    for (liveMsg in liveState?.messages.orEmpty()) {
        val pos = positions[liveMsg.id]
        if (pos == null) {
            addStep(null, liveMsg)
        } else {
            while (next < pos) {
                addStep(messages[next++], null)
            }
            addStep(messages[next++], liveMsg)
        }
    }
    while (next < messages.size) {
        addStep(messages[next++], null)
    }

    val unattached = liveToolsById.values.filter { it.id !in attachedIds }
    val runStatus = if (run != null && !run.isNonTerminal) {
        run.status
    } else {
        liveState?.status?.ifBlank { null } ?: run?.status
    }
    var finalIndex = -1
    if (!run?.finalResponseEventId.isNullOrBlank()) {
        val matched = steps.indexOfFirst { it.sourceEventId == run?.finalResponseEventId }
        if (matched >= 0 && isCompleteFinalCandidate(steps[matched])) {
            finalIndex = matched
        }
    }
    if (finalIndex == -1 && (runStatus == "succeeded" || (!isLatest && runStatus.isNullOrBlank()))) {
        val last = steps.lastOrNull()
        if (isCompleteFinalCandidate(last)) {
            finalIndex = steps.lastIndex
        }
    }

    val finalStep = if (finalIndex >= 0) steps[finalIndex] else null
    val processSteps = if (finalIndex >= 0) steps.filterIndexed { index, _ -> index != finalIndex } else steps
    val reasoningCount = processSteps.count { it.text.trim().isNotEmpty() || it.truncated }
    val toolCount = processSteps.sumOf { it.tools.size } + unattached.size
    val collapseProcess = finalStep != null && (processSteps.isNotEmpty() || unattached.isNotEmpty())

    return AssistantTurnModel(
        steps = steps,
        processSteps = processSteps,
        finalStep = finalStep,
        unattached = unattached,
        collapseProcess = collapseProcess,
        reasoningCount = reasoningCount,
        toolCount = toolCount
    )
}

/**
 * Mirrors frontend stream.ts reduceEvent() for AG-UI SSE events.
 */
internal fun reduceAguiEvent(
    previous: LiveRunState,
    type: String,
    payload: JSONObject
): LiveRunState {
    val msgs = previous.messages.toMutableList()
    val tools = previous.tools.toMutableList()
    val subagents = previous.subagents.toMutableList()
    var status = previous.status
    var error = previous.error
    var cancelRequested = previous.cancelRequested
    var plan = previous.plan
    var pendingInteraction = previous.pendingInteraction

    fun ensureParentMessage(parentId: String): String {
        if (parentId.isBlank()) return ""
        if (msgs.none { it.id == parentId }) {
            msgs.add(LiveUiMessage(id = parentId, text = "", closed = true, incomplete = false))
        }
        return parentId
    }

    when (type) {
        "RUN_STARTED" -> {
            status = "queued"
        }
        "RUN_FINISHED" -> {
            status = "succeeded"
            pendingInteraction = null
        }
        "RUN_ERROR" -> {
            val code = payload.optString("code")
            val msg = payload.optString("message").ifBlank { code }
            status = if (code == "RUN_CANCELLED") "cancelled" else "failed"
            error = if (code == "RUN_CANCELLED") "run_cancelled" else msg.ifBlank { "run_failed" }
            pendingInteraction = null
        }
        "TEXT_MESSAGE_START", "THINKING_TEXT_MESSAGE_START", "REASONING_MESSAGE_START" -> {
            val id = payload.optString("messageId").ifBlank { "msg-${msgs.size}" }
            if (msgs.none { it.id == id }) {
                msgs.add(LiveUiMessage(id = id, text = "", closed = false, incomplete = false))
            }
        }
        "TEXT_MESSAGE_CONTENT", "THINKING_TEXT_MESSAGE_CONTENT", "REASONING_MESSAGE_CONTENT" -> {
            val id = payload.optString("messageId").ifBlank { msgs.lastOrNull()?.id ?: "msg-0" }
            val delta = payload.optString("delta")
            val idx = msgs.indexOfFirst { it.id == id }
            if (idx >= 0) {
                msgs[idx] = msgs[idx].copy(text = msgs[idx].text + delta)
            } else {
                msgs.add(LiveUiMessage(id = id, text = delta, closed = false, incomplete = false))
            }
        }
        "TEXT_MESSAGE_END", "THINKING_TEXT_MESSAGE_END", "REASONING_MESSAGE_END" -> {
            val id = payload.optString("messageId")
            val idx = msgs.indexOfFirst { it.id == id }
            if (idx >= 0) {
                msgs[idx] = msgs[idx].copy(closed = true)
            }
        }
        "TOOL_CALL_START" -> {
            val id = payload.optString("toolCallId")
            val name = payload.optString("toolCallName").ifBlank { "tool" }
            val parentId = ensureParentMessage(payload.optString("parentMessageId"))
            if (id.isNotBlank() && tools.none { it.id == id }) {
                tools.add(
                    ToolCallState(
                        id = id,
                        name = name,
                        status = "parameters",
                        standard = true,
                        parentMessageId = parentId
                    )
                )
            }
        }
        "TOOL_CALL_ARGS" -> {
            val id = payload.optString("toolCallId")
            val delta = payload.optString("delta")
            val idx = tools.indexOfFirst { it.id == id }
            if (idx >= 0) {
                tools[idx] = tools[idx].copy(arguments = tools[idx].arguments + delta)
            }
        }
        "TOOL_CALL_END" -> {
            val id = payload.optString("toolCallId")
            val idx = tools.indexOfFirst { it.id == id }
            if (idx >= 0) {
                tools[idx] = tools[idx].copy(status = "parameters_complete")
            }
        }
        "TOOL_CALL_RESULT" -> {
            val id = payload.optString("toolCallId")
            val content = payload.optString("content")
            val idx = tools.indexOfFirst { it.id == id }
            if (idx >= 0) {
                tools[idx] = tools[idx].copy(result = content, status = "completed")
            }
        }
        "CUSTOM" -> {
            val customName = payload.optString("name")
            val v = payload.optJSONObject("value")
            if (v != null) {
                when (customName) {
                    "mass.run.status.v1" -> {
                        val st = v.optString("status")
                        if (st.isNotBlank()) status = st
                        if (v.has("cancelRequested")) {
                            cancelRequested = v.optBoolean("cancelRequested", cancelRequested)
                        }
                    }
                    "mass.message.status.v1" -> {
                        val msgId = v.optString("messageId")
                        if (v.optString("status") == "incomplete") {
                            val idx = msgs.indexOfFirst { it.id == msgId }
                            if (idx >= 0) {
                                msgs[idx] = msgs[idx].copy(incomplete = true)
                            }
                        }
                    }
                    "mass.tool.status.v1" -> {
                        val toolId = v.optString("toolCallId")
                        if (toolId.isNotBlank()) {
                            val st = v.optString("status")
                            val idx = tools.indexOfFirst { it.id == toolId }
                            if (idx >= 0) {
                                if (st.isNotBlank()) {
                                    tools[idx] = tools[idx].copy(status = st)
                                }
                            } else {
                                val toolName = v.optString("toolName").ifBlank { "tool" }
                                val parentId = ensureParentMessage(v.optString("parentMessageId"))
                                tools.add(
                                    ToolCallState(
                                        id = toolId,
                                        name = toolName,
                                        status = st,
                                        standard = false,
                                        parentMessageId = parentId
                                    )
                                )
                            }
                        }
                    }
                    "mass.interaction.v1" -> {
                        val st = v.optString("status")
                        if (st == "waiting_input") {
                            pendingInteraction = MassOpenApiClient.parsePendingInteraction(v.optJSONObject("interaction"))
                            status = "waiting_input"
                        } else {
                            pendingInteraction = null
                        }
                    }
                    "mass.subagent.v1" -> {
                        val item = MassOpenApiClient.parseSubagent(v)
                        if (item != null && item.status.isNotBlank()) {
                            val idx = subagents.indexOfFirst { existing ->
                                if (item.parentCallId.isNotBlank()) {
                                    existing.parentCallId == item.parentCallId
                                } else {
                                    existing.subagentId == item.subagentId
                                }
                            }
                            if (idx >= 0) {
                                subagents[idx] = item
                            } else {
                                subagents.add(item)
                            }
                        }
                    }
                    "mass.plan.v1" -> {
                        val planObj = v.optJSONObject("plan")
                        if (planObj != null) {
                            val rev = planObj.optLong("revision", 0L)
                            val stepsArr = planObj.optJSONArray("steps")
                            val parsedSteps = buildList {
                                if (stepsArr != null) {
                                    for (i in 0 until stepsArr.length()) {
                                        val s = stepsArr.optJSONObject(i) ?: continue
                                        add(
                                            PlanStep(
                                                id = s.optString("id"),
                                                title = s.optString("title"),
                                                status = s.optString("status")
                                            )
                                        )
                                    }
                                }
                            }
                            if (rev >= 1 && (plan == null || rev >= plan.revision)) {
                                plan = RunPlan(revision = rev, steps = parsedSteps)
                            }
                        }
                    }
                }
            }
        }
    }

    return previous.copy(
        status = status,
        error = error,
        cancelRequested = cancelRequested,
        messages = msgs,
        tools = tools,
        subagents = subagents,
        plan = plan,
        pendingInteraction = pendingInteraction
    )
}
