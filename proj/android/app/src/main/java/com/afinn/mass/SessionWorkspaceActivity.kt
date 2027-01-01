package com.afinn.mass

import android.content.ClipData
import android.content.ClipboardManager
import android.content.Context
import android.content.Intent
import android.graphics.Color as AndroidColor
import android.os.Bundle
import androidx.activity.ComponentActivity
import androidx.activity.SystemBarStyle
import androidx.activity.compose.setContent
import androidx.activity.enableEdgeToEdge
import androidx.compose.foundation.BorderStroke
import androidx.compose.foundation.background
import androidx.compose.foundation.clickable
import androidx.compose.foundation.horizontalScroll
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.IntrinsicSize
import androidx.compose.foundation.layout.PaddingValues
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.fillMaxHeight
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.height
import androidx.compose.foundation.layout.heightIn
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.layout.width
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.shape.CircleShape
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.foundation.text.selection.SelectionContainer
import androidx.compose.foundation.verticalScroll
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.automirrored.filled.ArrowBack
import androidx.compose.material3.BottomSheetDefaults
import androidx.compose.material3.CircularProgressIndicator
import androidx.compose.material3.ExperimentalMaterial3Api
import androidx.compose.material3.HorizontalDivider
import androidx.compose.material3.Icon
import androidx.compose.material3.IconButton
import androidx.compose.material3.ModalBottomSheet
import androidx.compose.material3.Scaffold
import androidx.compose.material3.Surface
import androidx.compose.material3.Switch
import androidx.compose.material3.SwitchDefaults
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.material3.TopAppBar
import androidx.compose.material3.TopAppBarDefaults
import androidx.compose.material3.rememberModalBottomSheetState
import androidx.compose.runtime.Composable
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.collectAsState
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableIntStateOf
import androidx.compose.runtime.mutableStateMapOf
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.rememberCoroutineScope
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.draw.alpha
import androidx.compose.ui.draw.clip
import androidx.compose.ui.draw.rotate
import androidx.compose.ui.draw.scale
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.res.painterResource
import androidx.compose.ui.text.font.FontFamily
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.dp
import androidx.compose.ui.unit.sp
import com.afinn.mass.ui.theme.MassColors
import com.afinn.mass.ui.theme.MassTheme
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.delay
import kotlinx.coroutines.isActive
import kotlinx.coroutines.launch
import kotlinx.coroutines.withContext

private enum class WorkspacePanelTab(val label: String, val iconRes: Int) {
    FILES("文件", R.drawable.ic_mass_folder),
    KNOWLEDGE("记忆", R.drawable.ic_mass_database),
    SCHEDULES("计划", R.drawable.ic_mass_clock),
    EPISODES("后台", R.drawable.ic_mass_layers)
}

private val KNOWLEDGE_FILE_NAMES = listOf("MEMORY.md", "KNOWLEDGE.md")

class SessionWorkspaceActivity : ComponentActivity() {
    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        enableEdgeToEdge(
            statusBarStyle = SystemBarStyle.dark(AndroidColor.TRANSPARENT),
            navigationBarStyle = SystemBarStyle.dark(AndroidColor.TRANSPARENT)
        )

        val config = MassConfigStore.load(this)
        val spaceId = intent.getStringExtra(EXTRA_SPACE_ID)
            ?.takeIf { it.isNotBlank() }
            ?: config.spaceId.trim()
        val sessionId = intent.getStringExtra(EXTRA_SESSION_ID).orEmpty()
        val agentId = intent.getStringExtra(EXTRA_AGENT_ID)
            ?.takeIf { it.isNotBlank() }
            ?: config.agentId.trim()
        val sessionTitle = intent.getStringExtra(EXTRA_SESSION_TITLE).orEmpty()
        val isCompanion = intent.getBooleanExtra(EXTRA_IS_COMPANION, false)
        val explicitBaseUrl = intent.getStringExtra(EXTRA_BASE_URL).orEmpty()

        setContent {
            MassTheme {
                val serverStatus by MassServerService.status.collectAsState()
                val baseUrl = explicitBaseUrl.ifBlank { config.effectiveApiBaseUrl(serverStatus) }
                SessionWorkspaceScreen(
                    baseUrl = baseUrl,
                    token = config.openapiToken,
                    spaceId = spaceId,
                    sessionId = sessionId,
                    agentId = agentId,
                    sessionTitle = sessionTitle,
                    isCompanion = isCompanion,
                    onBack = { finish() }
                )
            }
        }
    }

    companion object {
        private const val EXTRA_SPACE_ID = "extra_space_id"
        private const val EXTRA_SESSION_ID = "extra_session_id"
        private const val EXTRA_AGENT_ID = "extra_agent_id"
        private const val EXTRA_SESSION_TITLE = "extra_session_title"
        private const val EXTRA_IS_COMPANION = "extra_is_companion"
        private const val EXTRA_BASE_URL = "extra_base_url"

        fun start(
            context: Context,
            baseUrl: String,
            spaceId: String,
            sessionId: String,
            agentId: String,
            sessionTitle: String,
            isCompanion: Boolean
        ) {
            val intent = Intent(context, SessionWorkspaceActivity::class.java).apply {
                putExtra(EXTRA_BASE_URL, baseUrl)
                putExtra(EXTRA_SPACE_ID, spaceId)
                putExtra(EXTRA_SESSION_ID, sessionId)
                putExtra(EXTRA_AGENT_ID, agentId)
                putExtra(EXTRA_SESSION_TITLE, sessionTitle)
                putExtra(EXTRA_IS_COMPANION, isCompanion)
            }
            context.startActivity(intent)
        }
    }
}

@OptIn(ExperimentalMaterial3Api::class)
@Composable
private fun SessionWorkspaceScreen(
    baseUrl: String,
    token: String,
    spaceId: String,
    sessionId: String,
    agentId: String,
    sessionTitle: String,
    isCompanion: Boolean,
    onBack: () -> Unit
) {
    val context = LocalContext.current
    val scope = rememberCoroutineScope()
    val visibleTabs = remember(isCompanion) {
        if (isCompanion) {
            listOf(
                WorkspacePanelTab.FILES,
                WorkspacePanelTab.KNOWLEDGE,
                WorkspacePanelTab.SCHEDULES,
                WorkspacePanelTab.EPISODES
            )
        } else {
            listOf(
                WorkspacePanelTab.FILES,
                WorkspacePanelTab.KNOWLEDGE,
                WorkspacePanelTab.EPISODES
            )
        }
    }
    var activeTab by remember { mutableStateOf(WorkspacePanelTab.FILES) }
    var refreshNonce by remember { mutableIntStateOf(0) }

    // Companion Policy state
    var policy by remember { mutableStateOf<CompanionPolicy?>(null) }
    var togglingPause by remember { mutableStateOf(false) }

    // Files state
    val dirEntries = remember { mutableStateMapOf<String, WorkspaceEntryView>() }
    val dirErrors = remember { mutableStateMapOf<String, String>() }
    val dirLoading = remember { mutableStateMapOf<String, Boolean>() }
    var expandedDirs by remember { mutableStateOf(setOf<String>()) }
    var previewFilePath by remember { mutableStateOf("") }

    // Knowledge state
    val knowledgeFiles = remember { mutableStateMapOf<String, KnowledgeFileView>() }
    val knowledgeLoading = remember { mutableStateMapOf<String, Boolean>() }
    val knowledgeErrors = remember { mutableStateMapOf<String, String>() }
    var previewKnowledgeName by remember { mutableStateOf("") }

    // Schedules & Watchers state
    var schedules by remember { mutableStateOf<List<CompanionSchedule>>(emptyList()) }
    var schedulesLoading by remember { mutableStateOf(false) }
    var schedulesError by remember { mutableStateOf("") }
    var watchersSnapshot by remember { mutableStateOf(CompanionWatchersSnapshot()) }
    var watchersError by remember { mutableStateOf("") }
    var expandedPlanKey by remember { mutableStateOf("") }
    var copiedWebhookId by remember { mutableStateOf("") }
    var showExpiredSheet by remember { mutableStateOf(false) }

    // Episodes state
    var episodes by remember { mutableStateOf<List<EpisodeSummary>>(emptyList()) }
    var episodesLoading by remember { mutableStateOf(false) }
    var episodesError by remember { mutableStateOf("") }
    var expandedEpisodeId by remember { mutableStateOf("") }
    var cancellingRunId by remember { mutableStateOf("") }
    var inspectingEpisode by remember { mutableStateOf<EpisodeSummary?>(null) }

    suspend fun loadDirectory(path: String) {
        if (sessionId.isBlank()) return
        dirLoading[path] = true
        dirErrors.remove(path)
        val result = runCatching {
            withContext(Dispatchers.IO) {
                MassOpenApiClient.getWorkspaceEntry(baseUrl, token, spaceId, sessionId, path)
            }
        }
        dirLoading[path] = false
        result.onSuccess { entry ->
            dirEntries[path] = entry
        }.onFailure { err ->
            dirErrors[path] = err.message ?: "读取目录失败"
        }
    }

    suspend fun loadKnowledgeAll() {
        if (sessionId.isBlank()) return
        KNOWLEDGE_FILE_NAMES.forEach { name ->
            knowledgeLoading[name] = true
            knowledgeErrors.remove(name)
        }
        KNOWLEDGE_FILE_NAMES.forEach { name ->
            val result = runCatching {
                withContext(Dispatchers.IO) {
                    MassOpenApiClient.getKnowledgeFile(baseUrl, token, spaceId, sessionId, name)
                }
            }
            knowledgeLoading[name] = false
            result.onSuccess { view ->
                knowledgeFiles[name] = view
            }.onFailure { err ->
                knowledgeErrors[name] = err.message ?: "读取失败"
            }
        }
    }

    suspend fun loadPlans(showSpinner: Boolean) {
        if (sessionId.isBlank() || !isCompanion) return
        if (showSpinner && schedules.isEmpty()) schedulesLoading = true
        schedulesError = ""
        watchersError = ""
        val schedResult = runCatching {
            withContext(Dispatchers.IO) {
                MassOpenApiClient.listCompanionSchedules(baseUrl, token, spaceId, sessionId)
            }
        }
        val watchResult = runCatching {
            withContext(Dispatchers.IO) {
                MassOpenApiClient.listCompanionWatchers(baseUrl, token, spaceId, sessionId)
            }
        }
        schedulesLoading = false
        schedResult.onSuccess { schedules = it }
            .onFailure { schedulesError = it.message ?: "加载计划失败" }
        watchResult.onSuccess { watchersSnapshot = it }
            .onFailure { watchersError = it.message ?: "加载探针失败" }
    }

    suspend fun loadEpisodes(showSpinner: Boolean) {
        if (sessionId.isBlank()) return
        if (showSpinner) episodesLoading = true
        val result = runCatching {
            withContext(Dispatchers.IO) {
                MassOpenApiClient.listEpisodes(baseUrl, token, spaceId, sessionId, limit = 20)
            }
        }
        episodesLoading = false
        result.onSuccess {
            episodes = it
            episodesError = ""
        }.onFailure {
            episodesError = it.message ?: "加载后台任务失败"
        }
    }

    fun cancelEpisode(ep: EpisodeSummary) {
        if (cancellingRunId.isNotBlank()) return
        cancellingRunId = ep.runId
        scope.launch {
            val result = runCatching {
                withContext(Dispatchers.IO) {
                    MassOpenApiClient.cancelRun(baseUrl, token, spaceId, ep.runId)
                }
            }
            cancellingRunId = ""
            result.onFailure { err ->
                episodesError = err.message ?: "取消失败"
            }
            loadEpisodes(showSpinner = false)
        }
    }

    fun copyWebhookTemplate(wh: CompanionWebhook) {
        if (wh.endpointTemplate.isBlank()) return
        val cm = context.getSystemService(Context.CLIPBOARD_SERVICE) as ClipboardManager
        cm.setPrimaryClip(ClipData.newPlainText(wh.name, wh.endpointTemplate))
        copiedWebhookId = wh.id
        scope.launch {
            delay(2000L)
            if (copiedWebhookId == wh.id) copiedWebhookId = ""
        }
    }

    // Companion policy polling
    LaunchedEffect(sessionId, isCompanion, baseUrl, token) {
        if (sessionId.isBlank() || !isCompanion) return@LaunchedEffect
        while (isActive) {
            runCatching {
                withContext(Dispatchers.IO) {
                    MassOpenApiClient.getCompanionPolicy(baseUrl, token, spaceId, sessionId)
                }
            }.onSuccess { policy = it }
            delay(15_000L)
        }
    }

    // Background episodes polling (also powers active dot on tab)
    LaunchedEffect(sessionId, isCompanion, baseUrl, token) {
        if (sessionId.isBlank()) return@LaunchedEffect
        loadEpisodes(showSpinner = episodes.isEmpty())
        while (isActive) {
            val shouldPoll = isCompanion || episodes.any { it.isActive }
            if (!shouldPoll) break
            delay(3_000L)
            loadEpisodes(showSpinner = false)
        }
    }

    // Active tab initial load & manual refresh
    LaunchedEffect(activeTab, refreshNonce, sessionId, baseUrl, token) {
        if (sessionId.isBlank()) return@LaunchedEffect
        when (activeTab) {
            WorkspacePanelTab.FILES -> {
                loadDirectory(".")
                expandedDirs.forEach { path -> loadDirectory(path) }
            }
            WorkspacePanelTab.KNOWLEDGE -> loadKnowledgeAll()
            WorkspacePanelTab.SCHEDULES -> loadPlans(showSpinner = schedules.isEmpty())
            WorkspacePanelTab.EPISODES -> loadEpisodes(showSpinner = episodes.isEmpty())
        }
    }

    // Periodic schedule refresh while on Schedules tab
    LaunchedEffect(activeTab, sessionId, isCompanion) {
        if (activeTab != WorkspacePanelTab.SCHEDULES || !isCompanion || sessionId.isBlank()) return@LaunchedEffect
        while (isActive) {
            delay(15_000L)
            loadPlans(showSpinner = false)
        }
    }

    val activeEpisodeCount = episodes.count { it.isActive }
    val rootEntry = dirEntries["."]
    val subbarMeta = when (activeTab) {
        WorkspacePanelTab.FILES -> when {
            sessionId.isBlank() -> "工作区"
            rootEntry == null -> "工作区根目录"
            rootEntry.entries.isEmpty() -> "根目录 · 空"
            else -> "根目录 · ${rootEntry.entries.size} 项"
        }
        WorkspacePanelTab.KNOWLEDGE -> "Agent 维护 · 只读"
        WorkspacePanelTab.SCHEDULES -> "对话中调整 · 只读"
        WorkspacePanelTab.EPISODES -> when {
            sessionId.isBlank() -> "后台任务"
            activeEpisodeCount > 0 -> "$activeEpisodeCount 运行中 · 共 ${episodes.size} 项"
            episodes.isNotEmpty() -> "共 ${episodes.size} 项记录"
            else -> "暂无记录"
        }
    }

    Scaffold(
        modifier = Modifier.fillMaxSize(),
        containerColor = MassColors.Bg,
        topBar = {
            Column {
                TopAppBar(
                    colors = TopAppBarDefaults.topAppBarColors(
                        containerColor = MassColors.Bg,
                        titleContentColor = MassColors.Text,
                        navigationIconContentColor = MassColors.Text,
                        actionIconContentColor = MassColors.Muted
                    ),
                    navigationIcon = {
                        IconButton(onClick = onBack) {
                            Icon(Icons.AutoMirrored.Filled.ArrowBack, contentDescription = "返回")
                        }
                    },
                    title = {
                        Column {
                            Text(
                                text = if (isCompanion) "伴随控制台" else "工作区",
                                fontSize = 16.5.sp,
                                fontWeight = FontWeight.SemiBold,
                                color = MassColors.Text,
                                maxLines = 1,
                                overflow = TextOverflow.Ellipsis
                            )
                            if (sessionTitle.isNotBlank()) {
                                Text(
                                    text = sessionTitle,
                                    fontSize = 11.5.sp,
                                    color = MassColors.Subtle,
                                    maxLines = 1,
                                    overflow = TextOverflow.Ellipsis
                                )
                            }
                        }
                    },
                    actions = {
                        IconButton(onClick = { refreshNonce++ }) {
                            Icon(
                                painter = painterResource(id = R.drawable.ic_mass_refresh),
                                contentDescription = "刷新",
                                tint = MassColors.Muted,
                                modifier = Modifier.size(19.dp)
                            )
                        }
                    }
                )
                HorizontalDivider(color = MassColors.Border.copy(alpha = 0.6f), thickness = 1.dp)
            }
        }
    ) { innerPadding ->
        Column(
            modifier = Modifier
                .fillMaxSize()
                .background(MassColors.Bg)
                .padding(innerPadding)
        ) {
            if (isCompanion && policy != null) {
                CompanionPolicyBar(
                    policy = policy!!,
                    updating = togglingPause,
                    onTogglePause = { nextPaused ->
                        if (togglingPause) return@CompanionPolicyBar
                        togglingPause = true
                        scope.launch {
                            runCatching {
                                withContext(Dispatchers.IO) {
                                    MassOpenApiClient.patchCompanionPolicy(
                                        baseUrl = baseUrl,
                                        token = token,
                                        spaceId = spaceId,
                                        sessionId = sessionId,
                                        paused = nextPaused
                                    )
                                }
                            }.onSuccess { updated ->
                                policy = updated
                            }
                            togglingPause = false
                        }
                    }
                )
            }

            // Segmented Tabs Bar (matching Web)
            Surface(
                color = MassColors.Surface,
                shape = RoundedCornerShape(14.dp),
                border = BorderStroke(1.dp, MassColors.Border.copy(alpha = 0.65f)),
                modifier = Modifier
                    .fillMaxWidth()
                    .padding(horizontal = 12.dp, vertical = 10.dp)
            ) {
                Row(
                    modifier = Modifier
                        .fillMaxWidth()
                        .padding(3.dp),
                    horizontalArrangement = Arrangement.spacedBy(2.dp),
                    verticalAlignment = Alignment.CenterVertically
                ) {
                    visibleTabs.forEach { tab ->
                        val selected = activeTab == tab
                        Surface(
                            color = if (selected) MassColors.AccentSoft else Color.Transparent,
                            shape = RoundedCornerShape(10.dp),
                            border = if (selected) BorderStroke(1.dp, MassColors.Focus.copy(alpha = 0.85f)) else null,
                            modifier = Modifier
                                .weight(1f)
                                .clip(RoundedCornerShape(10.dp))
                                .clickable { activeTab = tab }
                        ) {
                            Row(
                                modifier = Modifier
                                    .fillMaxWidth()
                                    .padding(vertical = 7.dp, horizontal = 4.dp),
                                verticalAlignment = Alignment.CenterVertically,
                                horizontalArrangement = Arrangement.Center
                            ) {
                                Icon(
                                    painter = painterResource(id = tab.iconRes),
                                    contentDescription = null,
                                    tint = if (selected) MassColors.AccentText else MassColors.Muted,
                                    modifier = Modifier.size(14.dp)
                                )
                                Spacer(modifier = Modifier.width(4.dp))
                                Text(
                                    text = tab.label,
                                    color = if (selected) MassColors.Text else MassColors.Muted,
                                    fontSize = 12.5.sp,
                                    fontWeight = if (selected) FontWeight.SemiBold else FontWeight.Medium,
                                    maxLines = 1
                                )
                                if (tab == WorkspacePanelTab.EPISODES && activeEpisodeCount > 0) {
                                    Spacer(modifier = Modifier.width(4.dp))
                                    Box(
                                        modifier = Modifier
                                            .size(6.dp)
                                            .clip(CircleShape)
                                            .background(MassColors.Focus)
                                    )
                                }
                            }
                        }
                    }
                }
            }

            // Subbar
            Row(
                modifier = Modifier
                    .fillMaxWidth()
                    .padding(horizontal = 16.dp, vertical = 2.dp),
                verticalAlignment = Alignment.CenterVertically,
                horizontalArrangement = Arrangement.SpaceBetween
            ) {
                Text(
                    text = subbarMeta,
                    color = MassColors.Subtle,
                    fontSize = 12.sp
                )
            }

            HorizontalDivider(
                color = MassColors.Border.copy(alpha = 0.45f),
                modifier = Modifier.padding(top = 6.dp)
            )

            // Active panel content
            Column(
                modifier = Modifier
                    .fillMaxSize()
                    .verticalScroll(rememberScrollState())
                    .padding(horizontal = 10.dp, vertical = 10.dp)
            ) {
                when (activeTab) {
                    WorkspacePanelTab.FILES -> {
                        WorkspaceFilesPanel(
                            sessionId = sessionId,
                            dirEntries = dirEntries,
                            dirLoading = dirLoading,
                            dirErrors = dirErrors,
                            expandedDirs = expandedDirs,
                            onToggleDir = { path ->
                                if (expandedDirs.contains(path)) {
                                    expandedDirs = expandedDirs - path
                                } else {
                                    expandedDirs = expandedDirs + path
                                    if (!dirEntries.containsKey(path)) {
                                        scope.launch { loadDirectory(path) }
                                    }
                                }
                            },
                            onSelectFile = { path -> previewFilePath = path }
                        )
                    }

                    WorkspacePanelTab.KNOWLEDGE -> {
                        KnowledgePanel(
                            sessionId = sessionId,
                            files = knowledgeFiles,
                            loading = knowledgeLoading,
                            errors = knowledgeErrors,
                            onSelectFile = { name -> previewKnowledgeName = name }
                        )
                    }

                    WorkspacePanelTab.SCHEDULES -> {
                        SchedulesPanel(
                            schedules = schedules,
                            watchers = watchersSnapshot.watchers,
                            webhooks = watchersSnapshot.webhooks,
                            loading = schedulesLoading,
                            schedulesError = schedulesError,
                            watchersError = watchersError,
                            expandedKey = expandedPlanKey,
                            copiedWebhookId = copiedWebhookId,
                            onToggleKey = { key ->
                                expandedPlanKey = if (expandedPlanKey == key) "" else key
                            },
                            onCopyWebhook = { wh -> copyWebhookTemplate(wh) },
                            onOpenExpired = { showExpiredSheet = true }
                        )
                    }

                    WorkspacePanelTab.EPISODES -> {
                        CompactEpisodesPanel(
                            episodes = episodes,
                            loading = episodesLoading,
                            errorMessage = episodesError,
                            expandedRunId = expandedEpisodeId,
                            cancellingRunId = cancellingRunId,
                            onToggleExpand = { runId ->
                                expandedEpisodeId = if (expandedEpisodeId == runId) "" else runId
                            },
                            onInspect = { ep -> inspectingEpisode = ep },
                            onCancel = { ep -> cancelEpisode(ep) }
                        )
                    }
                }
            }
        }
    }

    if (previewFilePath.isNotBlank()) {
        WorkspaceFilePreviewSheet(
            baseUrl = baseUrl,
            token = token,
            spaceId = spaceId,
            sessionId = sessionId,
            path = previewFilePath,
            onDismiss = { previewFilePath = "" }
        )
    }

    if (previewKnowledgeName.isNotBlank()) {
        KnowledgeFilePreviewSheet(
            baseUrl = baseUrl,
            token = token,
            spaceId = spaceId,
            sessionId = sessionId,
            fileName = previewKnowledgeName,
            initialView = knowledgeFiles[previewKnowledgeName],
            onUpdated = { updated -> knowledgeFiles[previewKnowledgeName] = updated },
            onDismiss = { previewKnowledgeName = "" }
        )
    }

    if (showExpiredSheet) {
        val partitioned = partitionCompanionPlans(schedules, watchersSnapshot.watchers, watchersSnapshot.webhooks)
        if (partitioned.expiredCount > 0) {
            ExpiredPlansSheet(
                schedules = partitioned.expiredSchedules,
                watchers = partitioned.expiredWatchers,
                webhooks = partitioned.expiredWebhooks,
                copiedWebhookId = copiedWebhookId,
                onCopyWebhook = { wh -> copyWebhookTemplate(wh) },
                onDismiss = { showExpiredSheet = false }
            )
        } else {
            showExpiredSheet = false
        }
    }

    val episodeToInspect = inspectingEpisode
    if (episodeToInspect != null) {
        EpisodeProcessSheet(
            baseUrl = baseUrl,
            token = token,
            spaceId = spaceId,
            episode = episodeToInspect,
            cancelling = cancellingRunId == episodeToInspect.runId,
            onCancel = { cancelEpisode(episodeToInspect) },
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

@Composable
private fun CompanionPolicyBar(
    policy: CompanionPolicy,
    updating: Boolean,
    onTogglePause: (Boolean) -> Unit
) {
    val runRatio = if (policy.maxDailyAmbientRuns > 0) {
        (policy.usedDailyRuns.toFloat() / policy.maxDailyAmbientRuns.toFloat()).coerceIn(0f, 1f)
    } else 0f
    val tokenRatio = if (policy.maxDailyAmbientTokens > 0L) {
        (policy.usedDailyTokens.toFloat() / policy.maxDailyAmbientTokens.toFloat()).coerceIn(0f, 1f)
    } else 0f
    val barRatio = maxOf(runRatio, tokenRatio)

    Column(
        modifier = Modifier
            .fillMaxWidth()
            .background(MassColors.SurfaceRaised.copy(alpha = 0.65f))
            .padding(horizontal = 14.dp, vertical = 9.dp),
        verticalArrangement = Arrangement.spacedBy(5.dp)
    ) {
        Row(
            modifier = Modifier.fillMaxWidth(),
            verticalAlignment = Alignment.CenterVertically,
            horizontalArrangement = Arrangement.SpaceBetween
        ) {
            Row(
                verticalAlignment = Alignment.CenterVertically,
                horizontalArrangement = Arrangement.spacedBy(6.dp)
            ) {
                Box(
                    modifier = Modifier
                        .size(7.dp)
                        .clip(CircleShape)
                        .background(if (policy.paused) MassColors.Muted else MassColors.Success)
                )
                Text(
                    text = "主动注意力",
                    color = MassColors.Text,
                    fontSize = 12.5.sp,
                    fontWeight = FontWeight.SemiBold
                )
                Text(
                    text = if (policy.paused) "已暂停" else "运行中",
                    color = if (policy.paused) MassColors.Subtle else MassColors.Success,
                    fontSize = 11.5.sp,
                    fontWeight = FontWeight.Medium
                )
            }
            Switch(
                checked = !policy.paused,
                enabled = !updating,
                onCheckedChange = { active -> onTogglePause(!active) },
                modifier = Modifier
                    .height(24.dp)
                    .scale(0.76f),
                colors = SwitchDefaults.colors(
                    checkedThumbColor = Color.White,
                    checkedTrackColor = MassColors.Success.copy(alpha = 0.72f),
                    uncheckedThumbColor = Color.White,
                    uncheckedTrackColor = MassColors.Border,
                    uncheckedBorderColor = MassColors.Border
                )
            )
        }
        Row(
            modifier = Modifier.fillMaxWidth(),
            verticalAlignment = Alignment.CenterVertically,
            horizontalArrangement = Arrangement.SpaceBetween
        ) {
            Text(
                text = "次数 ${policy.usedDailyRuns}/${policy.maxDailyAmbientRuns}",
                color = MassColors.Subtle,
                fontSize = 11.sp
            )
            Text(
                text = "Token ${formatCompactTokens(policy.usedDailyTokens)}/${formatCompactTokens(policy.maxDailyAmbientTokens)}",
                color = MassColors.Subtle,
                fontSize = 11.sp
            )
        }
        Box(
            modifier = Modifier
                .fillMaxWidth()
                .height(4.dp)
                .clip(RoundedCornerShape(999.dp))
                .background(MassColors.Border.copy(alpha = 0.55f))
        ) {
            Box(
                modifier = Modifier
                    .fillMaxWidth(barRatio)
                    .fillMaxHeight()
                    .clip(RoundedCornerShape(999.dp))
                    .background(MassColors.Accent)
            )
        }
    }
    HorizontalDivider(color = MassColors.Border.copy(alpha = 0.5f), thickness = 1.dp)
}

@Composable
private fun WorkspaceFilesPanel(
    sessionId: String,
    dirEntries: Map<String, WorkspaceEntryView>,
    dirLoading: Map<String, Boolean>,
    dirErrors: Map<String, String>,
    expandedDirs: Set<String>,
    onToggleDir: (String) -> Unit,
    onSelectFile: (String) -> Unit
) {
    if (sessionId.isBlank()) {
        EmptyHintText("会话开始后可查看文件。")
        return
    }
    WorkspaceDirectoryBranch(
        path = ".",
        depth = 0,
        dirEntries = dirEntries,
        dirLoading = dirLoading,
        dirErrors = dirErrors,
        expandedDirs = expandedDirs,
        onToggleDir = onToggleDir,
        onSelectFile = onSelectFile
    )
}

@Composable
private fun WorkspaceDirectoryBranch(
    path: String,
    depth: Int,
    dirEntries: Map<String, WorkspaceEntryView>,
    dirLoading: Map<String, Boolean>,
    dirErrors: Map<String, String>,
    expandedDirs: Set<String>,
    onToggleDir: (String) -> Unit,
    onSelectFile: (String) -> Unit
) {
    val err = dirErrors[path]
    val loading = dirLoading[path] == true
    val entry = dirEntries[path]
    val startPad = (8 + depth * 16).dp

    when {
        !err.isNullOrBlank() -> {
            Text(
                text = err,
                color = MassColors.Danger,
                fontSize = 12.sp,
                modifier = Modifier.padding(start = startPad, top = 6.dp, bottom = 6.dp)
            )
        }

        loading && entry == null -> {
            Text(
                text = "正在读取…",
                color = MassColors.Subtle,
                fontSize = 12.sp,
                modifier = Modifier.padding(start = startPad, top = 6.dp, bottom = 6.dp)
            )
        }

        entry == null || !entry.directory || entry.entries.isEmpty() -> {
            Text(
                text = "暂无文件",
                color = MassColors.Subtle,
                fontSize = 12.sp,
                modifier = Modifier.padding(start = startPad, top = 6.dp, bottom = 6.dp)
            )
        }

        else -> {
            Column(verticalArrangement = Arrangement.spacedBy(1.dp)) {
                entry.entries.forEach { child ->
                    val childPath = if (path == ".") child.name else "$path/${child.name}"
                    val isOpen = expandedDirs.contains(childPath)
                    Row(
                        modifier = Modifier
                            .fillMaxWidth()
                            .clip(RoundedCornerShape(7.dp))
                            .clickable {
                                if (child.directory) onToggleDir(childPath) else onSelectFile(childPath)
                            }
                            .padding(start = startPad, end = 8.dp, top = 7.dp, bottom = 7.dp),
                        verticalAlignment = Alignment.CenterVertically,
                        horizontalArrangement = Arrangement.spacedBy(6.dp)
                    ) {
                        if (child.directory) {
                            Icon(
                                painter = painterResource(id = R.drawable.ic_mass_chevron),
                                contentDescription = null,
                                tint = MassColors.Subtle,
                                modifier = Modifier
                                    .size(12.dp)
                                    .rotate(if (isOpen) 90f else 0f)
                            )
                        } else {
                            Spacer(modifier = Modifier.width(12.dp))
                        }
                        Icon(
                            painter = painterResource(
                                id = if (child.directory) R.drawable.ic_mass_folder else R.drawable.ic_mass_file
                            ),
                            contentDescription = null,
                            tint = if (child.directory) MassColors.AccentText else MassColors.Muted,
                            modifier = Modifier.size(15.dp)
                        )
                        Text(
                            text = child.name,
                            color = MassColors.Text,
                            fontSize = 13.sp,
                            maxLines = 1,
                            overflow = TextOverflow.Ellipsis,
                            modifier = Modifier.weight(1f)
                        )
                    }
                    if (child.directory && isOpen) {
                        WorkspaceDirectoryBranch(
                            path = childPath,
                            depth = depth + 1,
                            dirEntries = dirEntries,
                            dirLoading = dirLoading,
                            dirErrors = dirErrors,
                            expandedDirs = expandedDirs,
                            onToggleDir = onToggleDir,
                            onSelectFile = onSelectFile
                        )
                    }
                }
            }
        }
    }
}

@Composable
private fun KnowledgePanel(
    sessionId: String,
    files: Map<String, KnowledgeFileView>,
    loading: Map<String, Boolean>,
    errors: Map<String, String>,
    onSelectFile: (String) -> Unit
) {
    if (sessionId.isBlank()) {
        EmptyHintText("会话开始后可查看记忆文件。")
        return
    }
    Column(verticalArrangement = Arrangement.spacedBy(2.dp)) {
        KNOWLEDGE_FILE_NAMES.forEach { name ->
            val view = files[name]
            val isLoading = loading[name] == true
            val hasErr = !errors[name].isNullOrBlank()
            val meta = when {
                isLoading && view == null -> "…"
                hasErr -> "错误"
                view?.exists == true && view.content.isNotBlank() -> formatKnowledgeBytes(view.size)
                else -> "空"
            }
            Row(
                modifier = Modifier
                    .fillMaxWidth()
                    .clip(RoundedCornerShape(7.dp))
                    .clickable { onSelectFile(name) }
                    .padding(horizontal = 8.dp, vertical = 8.dp),
                verticalAlignment = Alignment.CenterVertically,
                horizontalArrangement = Arrangement.spacedBy(8.dp)
            ) {
                Icon(
                    painter = painterResource(id = R.drawable.ic_mass_file),
                    contentDescription = null,
                    tint = MassColors.Muted,
                    modifier = Modifier.size(15.dp)
                )
                Text(
                    text = name,
                    color = MassColors.Text,
                    fontSize = 13.sp,
                    maxLines = 1,
                    overflow = TextOverflow.Ellipsis,
                    modifier = Modifier.weight(1f)
                )
                Text(
                    text = meta,
                    color = if (hasErr) MassColors.Danger else MassColors.Subtle,
                    fontSize = 11.5.sp
                )
            }
        }
    }
}

@Composable
private fun SchedulesPanel(
    schedules: List<CompanionSchedule>,
    watchers: List<CompanionWatcher>,
    webhooks: List<CompanionWebhook>,
    loading: Boolean,
    schedulesError: String,
    watchersError: String,
    expandedKey: String,
    copiedWebhookId: String,
    onToggleKey: (String) -> Unit,
    onCopyWebhook: (CompanionWebhook) -> Unit,
    onOpenExpired: () -> Unit
) {
    if (loading && schedules.isEmpty() && watchers.isEmpty() && webhooks.isEmpty()) {
        LoadingCenter()
        return
    }
    if (schedulesError.isNotBlank()) {
        ErrorBanner(schedulesError)
    }
    val partitioned = partitionCompanionPlans(schedules, watchers, webhooks)

    Column(verticalArrangement = Arrangement.spacedBy(14.dp)) {
        // Section 1: Schedules
        Column(verticalArrangement = Arrangement.spacedBy(4.dp)) {
            PlanSectionHeader(title = "定时计划", count = partitioned.activeSchedules.size)
            if (partitioned.activeSchedules.isEmpty()) {
                EmptyHintText(
                    if (partitioned.expiredSchedules.isNotEmpty()) {
                        "暂无进行中的定时计划。"
                    } else {
                        "暂无定时计划。可直接在对话中让 Agent 创建提醒或周期任务。"
                    }
                )
            } else {
                Column(verticalArrangement = Arrangement.spacedBy(1.dp)) {
                    partitioned.activeSchedules.forEach { item ->
                        PlanScheduleItemRow(
                            item = item,
                            expanded = expandedKey == "s:${item.id}",
                            onToggle = { onToggleKey("s:${item.id}") }
                        )
                    }
                }
            }
        }

        // Section 2: Watchers & Webhooks
        Column(verticalArrangement = Arrangement.spacedBy(4.dp)) {
            PlanSectionHeader(
                title = "主动探针与 Webhook",
                count = partitioned.activeWatchers.size + partitioned.activeWebhooks.size
            )
            if (watchersError.isNotBlank()) {
                ErrorBanner(watchersError)
            } else if (partitioned.activeWatchers.isEmpty() && partitioned.activeWebhooks.isEmpty()) {
                EmptyHintText(
                    if (partitioned.expiredWatchers.isNotEmpty() || partitioned.expiredWebhooks.isNotEmpty()) {
                        "暂无生效中的探针或 Webhook。"
                    } else {
                        "暂无探针或 Webhook。可在对话中让 Agent 监控外部接口或生成 Webhook 接收地址。"
                    }
                )
            } else {
                Column(verticalArrangement = Arrangement.spacedBy(1.dp)) {
                    partitioned.activeWatchers.forEach { w ->
                        PlanWatcherItemRow(
                            item = w,
                            expanded = expandedKey == "w:${w.id}",
                            onToggle = { onToggleKey("w:${w.id}") }
                        )
                    }
                    partitioned.activeWebhooks.forEach { wh ->
                        PlanWebhookItemRow(
                            item = wh,
                            expanded = expandedKey == "wh:${wh.id}",
                            copied = copiedWebhookId == wh.id,
                            onToggle = { onToggleKey("wh:${wh.id}") },
                            onCopy = { onCopyWebhook(wh) }
                        )
                    }
                }
            }
        }

        // Expired footer trigger
        if (partitioned.expiredCount > 0) {
            Column {
                HorizontalDivider(
                    color = MassColors.Border.copy(alpha = 0.48f),
                    modifier = Modifier.padding(bottom = 6.dp)
                )
                Row(
                    modifier = Modifier
                        .fillMaxWidth()
                        .clip(RoundedCornerShape(7.dp))
                        .clickable(onClick = onOpenExpired)
                        .padding(horizontal = 8.dp, vertical = 8.dp),
                    verticalAlignment = Alignment.CenterVertically,
                    horizontalArrangement = Arrangement.spacedBy(6.dp)
                ) {
                    Icon(
                        painter = painterResource(id = R.drawable.ic_mass_clock),
                        contentDescription = null,
                        tint = MassColors.Muted,
                        modifier = Modifier.size(13.dp)
                    )
                    Text(
                        text = "已过期",
                        color = MassColors.Muted,
                        fontSize = 12.5.sp,
                        fontWeight = FontWeight.Medium,
                        modifier = Modifier.weight(1f)
                    )
                    Text(
                        text = partitioned.expiredCount.toString(),
                        color = MassColors.Subtle,
                        fontSize = 11.5.sp
                    )
                    Icon(
                        painter = painterResource(id = R.drawable.ic_mass_chevron),
                        contentDescription = null,
                        tint = MassColors.Subtle,
                        modifier = Modifier.size(12.dp)
                    )
                }
            }
        }
    }
}

@Composable
private fun CompactEpisodesPanel(
    episodes: List<EpisodeSummary>,
    loading: Boolean,
    errorMessage: String,
    expandedRunId: String,
    cancellingRunId: String,
    onToggleExpand: (String) -> Unit,
    onInspect: (EpisodeSummary) -> Unit,
    onCancel: (EpisodeSummary) -> Unit
) {
    if (errorMessage.isNotBlank()) {
        ErrorBanner(errorMessage)
        Spacer(modifier = Modifier.height(6.dp))
    }
    when {
        loading && episodes.isEmpty() -> LoadingCenter()
        episodes.isEmpty() -> EmptyHintText("暂无后台任务")
        else -> {
            Column(verticalArrangement = Arrangement.spacedBy(1.dp)) {
                episodes.forEach { item ->
                    val expanded = expandedRunId == item.runId
                    val statusLabel = episodeStatusLabel(item.status)
                    val dispositionLabel = episodeDispositionLabel(item.deliveryDisposition)
                    val visualState = getEpisodeVisualState(item.status)
                    val rightMeta = if (item.status == "succeeded") {
                        formatShortDateTime(
                            item.finishedAt.ifBlank { item.updatedAt.ifBlank { item.createdAt } }
                        )
                    } else {
                        statusLabel
                    }
                    val metaState = if (item.status == "succeeded") null else visualState
                    val duration = formatEpisodeDuration(item.startedAt, item.finishedAt)
                    val startLabel = formatShortDateTime(item.startedAt.ifBlank { item.createdAt })

                    CompactExpandableRow(
                        title = item.displayTitle,
                        dotState = visualState,
                        rightMeta = rightMeta,
                        rightMetaState = metaState,
                        dimmed = item.status == "cancelled",
                        expanded = expanded,
                        wrapTitleWhenExpanded = true,
                        onToggle = { onToggleExpand(item.runId) }
                    ) {
                        Row(
                            horizontalArrangement = Arrangement.spacedBy(5.dp),
                            verticalAlignment = Alignment.CenterVertically
                        ) {
                            Text(
                                text = statusLabel,
                                color = if (item.status == "failed") MassColors.Danger else MassColors.Subtle,
                                fontSize = 11.5.sp
                            )
                            if (dispositionLabel.isNotBlank()) {
                                Text(text = "·", color = MassColors.Subtle, fontSize = 11.5.sp)
                                Text(
                                    text = dispositionLabel,
                                    color = when (item.deliveryDisposition) {
                                        "delivered" -> MassColors.AccentText
                                        "digest" -> MassColors.Warning
                                        else -> MassColors.Subtle
                                    },
                                    fontSize = 11.5.sp
                                )
                            }
                            if (item.scheduleName.isNotBlank()) {
                                Text(text = "·", color = MassColors.Subtle, fontSize = 11.5.sp)
                                Text(
                                    text = "定时：${item.scheduleName}",
                                    color = MassColors.Subtle,
                                    fontSize = 11.5.sp,
                                    maxLines = 1,
                                    overflow = TextOverflow.Ellipsis
                                )
                            }
                        }

                        Row(
                            horizontalArrangement = Arrangement.spacedBy(5.dp),
                            verticalAlignment = Alignment.CenterVertically
                        ) {
                            Text(text = startLabel, color = MassColors.Subtle, fontSize = 11.5.sp)
                            if (duration.isNotBlank()) {
                                Text(text = "·", color = MassColors.Subtle, fontSize = 11.5.sp)
                                Text(text = "耗时 $duration", color = MassColors.Subtle, fontSize = 11.5.sp)
                            }
                        }

                        if (item.error.isNotBlank()) {
                            Text(
                                text = item.error,
                                color = MassColors.Danger,
                                fontSize = 11.5.sp,
                                lineHeight = 16.sp
                            )
                        }

                        Row(
                            modifier = Modifier.padding(top = 2.dp),
                            verticalAlignment = Alignment.CenterVertically,
                            horizontalArrangement = Arrangement.spacedBy(14.dp)
                        ) {
                            Row(
                                modifier = Modifier
                                    .clip(RoundedCornerShape(4.dp))
                                    .clickable { onInspect(item) }
                                    .padding(vertical = 2.dp),
                                verticalAlignment = Alignment.CenterVertically,
                                horizontalArrangement = Arrangement.spacedBy(4.dp)
                            ) {
                                Icon(
                                    painter = painterResource(id = R.drawable.ic_mass_activity),
                                    contentDescription = null,
                                    tint = MassColors.AccentText,
                                    modifier = Modifier.size(13.dp)
                                )
                                Text(
                                    text = "查看过程",
                                    color = MassColors.AccentText,
                                    fontSize = 12.sp,
                                    fontWeight = FontWeight.Medium
                                )
                            }

                            if (item.isActive) {
                                val cancelling = cancellingRunId == item.runId
                                Text(
                                    text = if (cancelling) "取消中…" else "取消",
                                    color = MassColors.Danger,
                                    fontSize = 12.sp,
                                    fontWeight = FontWeight.Medium,
                                    modifier = Modifier
                                        .clip(RoundedCornerShape(4.dp))
                                        .clickable(enabled = !cancelling) { onCancel(item) }
                                        .padding(vertical = 2.dp, horizontal = 4.dp)
                                )
                            }
                        }
                    }
                }
            }
        }
    }
}

@Composable
private fun PlanScheduleItemRow(
    item: CompanionSchedule,
    expanded: Boolean,
    onToggle: () -> Unit,
    expired: Boolean = false
) {
    val st = getScheduleState(item)
    val rightMeta = when {
        expired -> st.label
        st.state == PlanVisualState.ENABLED -> formatShortDateTime(item.nextFireAt)
        else -> st.label
    }
    val metaState = if (expired || st.state == PlanVisualState.TRIPPED) st.state else null
    val lastStatusText = if (item.lastStatus.isNotBlank()) scheduleLastStatusLabel(item.lastStatus) else ""

    CompactExpandableRow(
        title = item.name,
        dotState = st.state,
        rightMeta = rightMeta,
        rightMetaState = metaState,
        dimmed = st.state == PlanVisualState.DISABLED,
        expanded = expanded,
        onToggle = onToggle
    ) {
        Row(
            horizontalArrangement = Arrangement.spacedBy(5.dp),
            verticalAlignment = Alignment.CenterVertically
        ) {
            Text(text = scheduleKindLabel(item.kind), color = MassColors.Subtle, fontSize = 11.5.sp)
            Text(text = "·", color = MassColors.Subtle, fontSize = 11.5.sp)
            Text(
                text = item.spec,
                color = MassColors.Muted,
                fontSize = 11.5.sp,
                fontFamily = FontFamily.Monospace
            )
            if (item.consumeDigest) {
                Text(text = "· 汇总简报", color = MassColors.AccentText, fontSize = 11.5.sp)
            }
        }
        if (lastStatusText.isNotBlank() || item.lastFiredAt.isNotBlank() || expired) {
            Row(
                horizontalArrangement = Arrangement.spacedBy(5.dp),
                verticalAlignment = Alignment.CenterVertically
            ) {
                if (lastStatusText.isNotBlank()) {
                    Text(
                        text = "最近：$lastStatusText",
                        color = if (st.state == PlanVisualState.TRIPPED) MassColors.Danger else MassColors.Subtle,
                        fontSize = 11.5.sp
                    )
                }
                if (item.lastFiredAt.isNotBlank()) {
                    Text(
                        text = "${if (lastStatusText.isNotBlank()) "· " else ""}上次：${formatShortDateTime(item.lastFiredAt)}",
                        color = MassColors.Subtle,
                        fontSize = 11.5.sp
                    )
                }
                if (lastStatusText.isBlank() && item.lastFiredAt.isBlank()) {
                    Text(text = "状态：${st.label}", color = MassColors.Subtle, fontSize = 11.5.sp)
                }
            }
        }
    }
}

@Composable
private fun PlanWatcherItemRow(
    item: CompanionWatcher,
    expanded: Boolean,
    onToggle: () -> Unit,
    expired: Boolean = false
) {
    val st = getWatcherState(item)
    val condition = formatWatcherCondition(item)
    val rightMeta = if (expired) st.label else "每 ${item.intervalSeconds}s"
    val metaState = if (expired || st.state == PlanVisualState.TRIPPED) st.state else null

    CompactExpandableRow(
        title = item.name,
        dotState = st.state,
        rightMeta = rightMeta,
        rightMetaState = metaState,
        dimmed = st.state == PlanVisualState.DISABLED,
        expanded = expanded,
        onToggle = onToggle
    ) {
        Text(
            text = "HTTP 探针 · 每 ${item.intervalSeconds}s · $condition",
            color = MassColors.Muted,
            fontSize = 11.5.sp,
            fontFamily = FontFamily.Monospace,
            lineHeight = 16.sp
        )
        Text(
            text = "检查：${formatShortDateTime(item.lastCheckedAt)} · 触发：${formatShortDateTime(item.lastTriggeredAt)}",
            color = MassColors.Subtle,
            fontSize = 11.5.sp
        )
    }
}

@Composable
private fun PlanWebhookItemRow(
    item: CompanionWebhook,
    expanded: Boolean,
    copied: Boolean,
    onToggle: () -> Unit,
    onCopy: () -> Unit,
    expired: Boolean = false
) {
    val st = getWebhookState(item)
    val rightMeta = when {
        expired -> st.label
        item.pendingCount > 0 -> "待合批 ${item.pendingCount}"
        else -> "Webhook"
    }

    CompactExpandableRow(
        title = item.name,
        dotState = st.state,
        rightMeta = rightMeta,
        rightMetaState = if (expired) st.state else null,
        dimmed = st.state == PlanVisualState.DISABLED,
        expanded = expanded,
        onToggle = onToggle
    ) {
        Row(
            horizontalArrangement = Arrangement.spacedBy(5.dp),
            verticalAlignment = Alignment.CenterVertically
        ) {
            Text(text = "Webhook", color = MassColors.AccentText, fontSize = 11.5.sp)
            Text(text = "·", color = MassColors.Subtle, fontSize = 11.5.sp)
            Text(
                text = "防抖 ${item.debounceSeconds}s",
                color = MassColors.Muted,
                fontSize = 11.5.sp,
                fontFamily = FontFamily.Monospace
            )
            if (item.pendingCount > 0) {
                Text(text = "· 待合批 ${item.pendingCount}", color = MassColors.Subtle, fontSize = 11.5.sp)
            }
        }
        if (item.endpointTemplate.isNotBlank()) {
            Surface(
                color = MassColors.Bg.copy(alpha = 0.72f),
                shape = RoundedCornerShape(6.dp),
                modifier = Modifier.fillMaxWidth()
            ) {
                Row(
                    modifier = Modifier
                        .fillMaxWidth()
                        .padding(horizontal = 8.dp, vertical = 4.dp),
                    verticalAlignment = Alignment.CenterVertically,
                    horizontalArrangement = Arrangement.spacedBy(6.dp)
                ) {
                    Text(
                        text = item.endpointTemplate,
                        color = MassColors.Subtle,
                        fontSize = 11.sp,
                        fontFamily = FontFamily.Monospace,
                        maxLines = 1,
                        overflow = TextOverflow.Ellipsis,
                        modifier = Modifier.weight(1f)
                    )
                    Icon(
                        painter = painterResource(
                            id = if (copied) R.drawable.ic_mass_check else R.drawable.ic_mass_copy
                        ),
                        contentDescription = if (copied) "已复制" else "复制地址模板",
                        tint = if (copied) MassColors.Success else MassColors.Muted,
                        modifier = Modifier
                            .size(15.dp)
                            .clip(RoundedCornerShape(4.dp))
                            .clickable(onClick = onCopy)
                    )
                }
            }
        }
    }
}

@Composable
private fun CompactExpandableRow(
    title: String,
    dotState: PlanVisualState,
    rightMeta: String,
    rightMetaState: PlanVisualState?,
    dimmed: Boolean,
    expanded: Boolean,
    wrapTitleWhenExpanded: Boolean = false,
    onToggle: () -> Unit,
    detailContent: @Composable () -> Unit
) {
    val dotColor = when (dotState) {
        PlanVisualState.ENABLED -> MassColors.Success
        PlanVisualState.RUNNING -> MassColors.Focus
        PlanVisualState.WAITING -> MassColors.Warning
        PlanVisualState.TRIPPED -> MassColors.Danger
        PlanVisualState.COMPLETED -> MassColors.Muted
        PlanVisualState.DISABLED -> MassColors.Subtle
    }
    val metaColor = when (rightMetaState) {
        PlanVisualState.RUNNING -> MassColors.AccentText
        PlanVisualState.WAITING -> MassColors.Warning
        PlanVisualState.TRIPPED -> MassColors.Danger
        PlanVisualState.COMPLETED -> MassColors.Muted
        else -> MassColors.Subtle
    }

    Column(modifier = Modifier.fillMaxWidth()) {
        Row(
            modifier = Modifier
                .fillMaxWidth()
                .clip(RoundedCornerShape(7.dp))
                .background(if (expanded) Color.White.copy(alpha = 0.045f) else Color.Transparent)
                .alpha(if (dimmed) 0.58f else 1f)
                .clickable(onClick = onToggle)
                .padding(horizontal = 8.dp, vertical = 7.dp),
            verticalAlignment = if (expanded && wrapTitleWhenExpanded) Alignment.Top else Alignment.CenterVertically,
            horizontalArrangement = Arrangement.spacedBy(8.dp)
        ) {
            Box(
                modifier = Modifier
                    .padding(top = if (expanded && wrapTitleWhenExpanded) 6.dp else 0.dp)
                    .size(6.dp)
                    .clip(CircleShape)
                    .background(dotColor)
            )
            Text(
                text = title,
                color = MassColors.Text,
                fontSize = 13.sp,
                fontWeight = FontWeight.Normal,
                lineHeight = 18.sp,
                maxLines = if (expanded && wrapTitleWhenExpanded) Int.MAX_VALUE else 1,
                overflow = TextOverflow.Ellipsis,
                modifier = Modifier.weight(1f)
            )
            Text(
                text = rightMeta,
                color = metaColor,
                fontSize = 11.5.sp,
                maxLines = 1
            )
        }

        if (expanded) {
            Row(
                modifier = Modifier
                    .fillMaxWidth()
                    .height(IntrinsicSize.Min)
                    .padding(start = 15.dp, end = 6.dp, top = 2.dp, bottom = 6.dp)
            ) {
                Box(
                    modifier = Modifier
                        .width(1.dp)
                        .fillMaxHeight()
                        .background(MassColors.Border.copy(alpha = 0.72f))
                )
                Column(
                    modifier = Modifier
                        .weight(1f)
                        .padding(start = 10.dp, top = 3.dp, bottom = 3.dp),
                    verticalArrangement = Arrangement.spacedBy(4.dp)
                ) {
                    detailContent()
                }
            }
        }
    }
}

@Composable
private fun PlanSectionHeader(title: String, count: Int) {
    Row(
        modifier = Modifier
            .fillMaxWidth()
            .padding(horizontal = 8.dp, vertical = 2.dp),
        verticalAlignment = Alignment.CenterVertically,
        horizontalArrangement = Arrangement.SpaceBetween
    ) {
        Text(
            text = title,
            color = MassColors.Subtle,
            fontSize = 12.sp,
            fontWeight = FontWeight.Medium
        )
        Text(
            text = count.toString(),
            color = MassColors.Subtle,
            fontSize = 11.5.sp
        )
    }
}

@Composable
private fun EmptyHintText(text: String) {
    Text(
        text = text,
        color = MassColors.Subtle,
        fontSize = 12.5.sp,
        lineHeight = 19.sp,
        modifier = Modifier.padding(horizontal = 8.dp, vertical = 4.dp)
    )
}

@Composable
private fun ErrorBanner(message: String) {
    Surface(
        color = MassColors.ErrorBg,
        shape = RoundedCornerShape(8.dp),
        modifier = Modifier
            .fillMaxWidth()
            .padding(horizontal = 4.dp)
    ) {
        Text(
            text = message,
            color = MassColors.Danger,
            fontSize = 12.sp,
            modifier = Modifier.padding(10.dp)
        )
    }
}

@Composable
private fun LoadingCenter() {
    Box(
        modifier = Modifier
            .fillMaxWidth()
            .padding(vertical = 36.dp),
        contentAlignment = Alignment.Center
    ) {
        CircularProgressIndicator(
            color = MassColors.Focus,
            strokeWidth = 2.dp,
            modifier = Modifier.size(22.dp)
        )
    }
}

@OptIn(ExperimentalMaterial3Api::class)
@Composable
private fun ExpiredPlansSheet(
    schedules: List<CompanionSchedule>,
    watchers: List<CompanionWatcher>,
    webhooks: List<CompanionWebhook>,
    copiedWebhookId: String,
    onCopyWebhook: (CompanionWebhook) -> Unit,
    onDismiss: () -> Unit
) {
    val sheetState = rememberModalBottomSheetState(skipPartiallyExpanded = true)
    var expandedKey by remember { mutableStateOf("") }
    val total = schedules.size + watchers.size + webhooks.size
    val toggle = { key: String -> expandedKey = if (expandedKey == key) "" else key }

    ModalBottomSheet(
        onDismissRequest = onDismiss,
        sheetState = sheetState,
        containerColor = MassColors.Surface,
        contentColor = MassColors.Text,
        dragHandle = { BottomSheetDefaults.DragHandle(color = MassColors.Border) }
    ) {
        Column(
            modifier = Modifier
                .fillMaxWidth()
                .padding(bottom = 24.dp)
        ) {
            Column(modifier = Modifier.padding(horizontal = 18.dp, vertical = 4.dp)) {
                Text(
                    text = "已过期",
                    color = MassColors.Text,
                    fontSize = 16.sp,
                    fontWeight = FontWeight.SemiBold
                )
                Text(
                    text = "共 $total 项 · 点击条目查看详情",
                    color = MassColors.Subtle,
                    fontSize = 12.sp
                )
            }
            HorizontalDivider(
                color = MassColors.Border.copy(alpha = 0.55f),
                modifier = Modifier.padding(top = 8.dp)
            )
            Column(
                modifier = Modifier
                    .fillMaxWidth()
                    .heightIn(min = 160.dp, max = 480.dp)
                    .verticalScroll(rememberScrollState())
                    .padding(horizontal = 10.dp, vertical = 12.dp),
                verticalArrangement = Arrangement.spacedBy(14.dp)
            ) {
                if (schedules.isNotEmpty()) {
                    Column(verticalArrangement = Arrangement.spacedBy(4.dp)) {
                        PlanSectionHeader(title = "已完成 / 失效计划", count = schedules.size)
                        schedules.forEach { item ->
                            PlanScheduleItemRow(
                                item = item,
                                expired = true,
                                expanded = expandedKey == "s:${item.id}",
                                onToggle = { toggle("s:${item.id}") }
                            )
                        }
                    }
                }
                if (watchers.isNotEmpty() || webhooks.isNotEmpty()) {
                    Column(verticalArrangement = Arrangement.spacedBy(4.dp)) {
                        PlanSectionHeader(title = "失效探针与 Webhook", count = watchers.size + webhooks.size)
                        watchers.forEach { w ->
                            PlanWatcherItemRow(
                                item = w,
                                expired = true,
                                expanded = expandedKey == "w:${w.id}",
                                onToggle = { toggle("w:${w.id}") }
                            )
                        }
                        webhooks.forEach { wh ->
                            PlanWebhookItemRow(
                                item = wh,
                                expired = true,
                                expanded = expandedKey == "wh:${wh.id}",
                                copied = copiedWebhookId == wh.id,
                                onToggle = { toggle("wh:${wh.id}") },
                                onCopy = { onCopyWebhook(wh) }
                            )
                        }
                    }
                }
            }
        }
    }
}

@OptIn(ExperimentalMaterial3Api::class)
@Composable
private fun WorkspaceFilePreviewSheet(
    baseUrl: String,
    token: String,
    spaceId: String,
    sessionId: String,
    path: String,
    onDismiss: () -> Unit
) {
    val sheetState = rememberModalBottomSheetState(skipPartiallyExpanded = true)
    var loading by remember(path) { mutableStateOf(true) }
    var errorMessage by remember(path) { mutableStateOf("") }
    var entry by remember(path) { mutableStateOf<WorkspaceEntryView?>(null) }
    var showSource by remember(path) { mutableStateOf(false) }
    var reloadNonce by remember(path) { mutableIntStateOf(0) }
    val isMarkdown = path.endsWith(".md", ignoreCase = true)

    LaunchedEffect(path, reloadNonce) {
        loading = true
        errorMessage = ""
        val result = runCatching {
            withContext(Dispatchers.IO) {
                MassOpenApiClient.getWorkspaceEntry(baseUrl, token, spaceId, sessionId, path)
            }
        }
        loading = false
        result.onSuccess { entry = it }
            .onFailure { err ->
                errorMessage = if (err is OpenApiException && err.statusCode == 404) {
                    "此文件已不存在。"
                } else {
                    err.message ?: "读取文件失败"
                }
            }
    }

    ReadOnlyPreviewModalSheet(
        sheetState = sheetState,
        title = path,
        showMarkdownToggle = isMarkdown && entry != null && !entry!!.directory && entry!!.status.isBlank() && entry!!.text.isNotBlank(),
        showSource = showSource,
        loading = loading,
        onToggleSource = { showSource = !showSource },
        onRefresh = { reloadNonce++ },
        onDismiss = onDismiss
    ) {
        when {
            errorMessage.isNotBlank() -> ErrorBanner(errorMessage)
            loading && entry == null -> LoadingCenter()
            entry == null -> Unit
            entry!!.directory -> EmptyHintText("该路径已变为目录。")
            entry!!.status == "too_large" -> EmptyHintText("文件超过在线预览大小限制。")
            entry!!.status.isNotBlank() -> EmptyHintText("此文件为二进制格式，暂不支持在线预览。")
            entry!!.text.isBlank() -> EmptyHintText("（空文件）")
            isMarkdown && !showSource -> MassMarkdown(text = entry!!.text)
            else -> MonospacePreviewBlock(text = entry!!.text)
        }
    }
}

@OptIn(ExperimentalMaterial3Api::class)
@Composable
private fun KnowledgeFilePreviewSheet(
    baseUrl: String,
    token: String,
    spaceId: String,
    sessionId: String,
    fileName: String,
    initialView: KnowledgeFileView?,
    onUpdated: (KnowledgeFileView) -> Unit,
    onDismiss: () -> Unit
) {
    val sheetState = rememberModalBottomSheetState(skipPartiallyExpanded = true)
    var loading by remember(fileName) { mutableStateOf(initialView == null) }
    var errorMessage by remember(fileName) { mutableStateOf("") }
    var view by remember(fileName) { mutableStateOf(initialView) }
    var showSource by remember(fileName) { mutableStateOf(false) }
    var reloadNonce by remember(fileName) { mutableIntStateOf(0) }

    LaunchedEffect(fileName, reloadNonce) {
        if (reloadNonce == 0 && initialView != null) {
            loading = false
            return@LaunchedEffect
        }
        loading = true
        errorMessage = ""
        val result = runCatching {
            withContext(Dispatchers.IO) {
                MassOpenApiClient.getKnowledgeFile(baseUrl, token, spaceId, sessionId, fileName)
            }
        }
        loading = false
        result.onSuccess {
            view = it
            onUpdated(it)
        }.onFailure {
            errorMessage = it.message ?: "读取失败"
        }
    }

    val hasContent = view?.exists == true && view!!.content.isNotBlank()
    ReadOnlyPreviewModalSheet(
        sheetState = sheetState,
        title = fileName,
        showMarkdownToggle = hasContent,
        showSource = showSource,
        loading = loading,
        onToggleSource = { showSource = !showSource },
        onRefresh = { reloadNonce++ },
        onDismiss = onDismiss
    ) {
        when {
            errorMessage.isNotBlank() -> ErrorBanner(errorMessage)
            loading && view == null -> LoadingCenter()
            !hasContent -> EmptyHintText(
                if (fileName == "MEMORY.md") {
                    "暂未记录核心记忆。在对话中告知偏好或规则，Agent 会自动整理写入。"
                } else {
                    "暂未沉淀共享知识。"
                }
            )
            !showSource -> MassMarkdown(text = view!!.content)
            else -> MonospacePreviewBlock(text = view!!.content)
        }
    }
}

@OptIn(ExperimentalMaterial3Api::class)
@Composable
private fun ReadOnlyPreviewModalSheet(
    sheetState: androidx.compose.material3.SheetState,
    title: String,
    showMarkdownToggle: Boolean,
    showSource: Boolean,
    loading: Boolean,
    onToggleSource: () -> Unit,
    onRefresh: () -> Unit,
    onDismiss: () -> Unit,
    content: @Composable () -> Unit
) {
    ModalBottomSheet(
        onDismissRequest = onDismiss,
        sheetState = sheetState,
        containerColor = MassColors.Surface,
        contentColor = MassColors.Text,
        dragHandle = { BottomSheetDefaults.DragHandle(color = MassColors.Border) }
    ) {
        Column(
            modifier = Modifier
                .fillMaxWidth()
                .padding(bottom = 24.dp)
        ) {
            Row(
                modifier = Modifier
                    .fillMaxWidth()
                    .padding(horizontal = 16.dp, vertical = 4.dp),
                verticalAlignment = Alignment.CenterVertically,
                horizontalArrangement = Arrangement.spacedBy(8.dp)
            ) {
                Icon(
                    painter = painterResource(id = R.drawable.ic_mass_file),
                    contentDescription = null,
                    tint = MassColors.AccentText,
                    modifier = Modifier.size(16.dp)
                )
                Text(
                    text = title,
                    color = MassColors.Text,
                    fontSize = 14.sp,
                    fontWeight = FontWeight.SemiBold,
                    maxLines = 1,
                    overflow = TextOverflow.Ellipsis,
                    modifier = Modifier.weight(1f)
                )
                if (showMarkdownToggle) {
                    TextButton(
                        contentPadding = PaddingValues(horizontal = 8.dp, vertical = 0.dp),
                        onClick = onToggleSource
                    ) {
                        Icon(
                            painter = painterResource(
                                id = if (showSource) R.drawable.ic_mass_file else R.drawable.ic_mass_code
                            ),
                            contentDescription = null,
                            tint = MassColors.AccentText,
                            modifier = Modifier.size(14.dp)
                        )
                        Spacer(modifier = Modifier.width(4.dp))
                        Text(
                            text = if (showSource) "渲染" else "原文",
                            color = MassColors.AccentText,
                            fontSize = 12.sp
                        )
                    }
                }
                IconButton(
                    enabled = !loading,
                    onClick = onRefresh,
                    modifier = Modifier.size(32.dp)
                ) {
                    Icon(
                        painter = painterResource(id = R.drawable.ic_mass_refresh),
                        contentDescription = "刷新",
                        tint = MassColors.Muted,
                        modifier = Modifier.size(16.dp)
                    )
                }
            }
            HorizontalDivider(
                color = MassColors.Border.copy(alpha = 0.55f),
                modifier = Modifier.padding(top = 6.dp)
            )
            Column(
                modifier = Modifier
                    .fillMaxWidth()
                    .heightIn(min = 200.dp, max = 560.dp)
                    .verticalScroll(rememberScrollState())
                    .padding(horizontal = 16.dp, vertical = 14.dp)
            ) {
                content()
            }
        }
    }
}

@Composable
private fun MonospacePreviewBlock(text: String) {
    SelectionContainer {
        Box(
            modifier = Modifier
                .fillMaxWidth()
                .horizontalScroll(rememberScrollState())
        ) {
            Text(
                text = text,
                color = MassColors.Text,
                fontSize = 12.sp,
                lineHeight = 18.sp,
                fontFamily = FontFamily.Monospace
            )
        }
    }
}
