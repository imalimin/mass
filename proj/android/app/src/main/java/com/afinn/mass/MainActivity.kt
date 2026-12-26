package com.afinn.mass

import android.Manifest
import android.content.Intent
import android.content.pm.PackageManager
import android.graphics.Color as AndroidColor
import android.os.Build
import android.os.Bundle
import android.provider.Settings
import androidx.activity.ComponentActivity
import androidx.activity.SystemBarStyle
import androidx.activity.compose.BackHandler
import androidx.activity.compose.setContent
import androidx.activity.enableEdgeToEdge
import androidx.activity.result.contract.ActivityResultContracts
import androidx.compose.foundation.BorderStroke
import androidx.compose.foundation.background
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.height
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.layout.width
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.shape.CircleShape
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.foundation.verticalScroll
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.automirrored.filled.ArrowBack
import androidx.compose.material.icons.filled.Settings
import androidx.compose.material3.Button
import androidx.compose.material3.ButtonDefaults
import androidx.compose.material3.ExperimentalMaterial3Api
import androidx.compose.material3.HorizontalDivider
import androidx.compose.material3.Icon
import androidx.compose.material3.IconButton
import androidx.compose.material3.LinearProgressIndicator
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.OutlinedButton
import androidx.compose.material3.Scaffold
import androidx.compose.material3.Surface
import androidx.compose.material3.Text
import androidx.compose.material3.TopAppBar
import androidx.compose.material3.TopAppBarDefaults
import androidx.compose.runtime.Composable
import androidx.compose.runtime.DisposableEffect
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.collectAsState
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.rememberCoroutineScope
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.draw.clip
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.platform.LocalLifecycleOwner
import androidx.compose.ui.res.painterResource
import androidx.compose.ui.text.font.FontFamily
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.dp
import androidx.compose.ui.unit.sp
import androidx.core.content.ContextCompat
import androidx.lifecycle.Lifecycle
import androidx.lifecycle.LifecycleEventObserver
import com.afinn.mass.control.DeviceControlAuthorizer
import com.afinn.mass.control.DeviceControlServer
import com.afinn.mass.control.MassAccessibilityService
import com.afinn.mass.ui.theme.MassColors
import com.afinn.mass.ui.theme.MassTheme
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.delay
import kotlinx.coroutines.launch
import kotlinx.coroutines.withContext
import java.io.File
import java.util.Locale

class MainActivity : ComponentActivity() {
    private val notificationPermissionLauncher = registerForActivityResult(
        ActivityResultContracts.RequestPermission()
    ) { /* optional for foreground notification visibility */ }

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        enableEdgeToEdge(
            statusBarStyle = SystemBarStyle.dark(AndroidColor.TRANSPARENT),
            navigationBarStyle = SystemBarStyle.dark(AndroidColor.TRANSPARENT)
        )
        requestNotificationPermissionIfNeeded()
        MassServerService.refreshStatus()

        val initialConfig = MassConfigStore.load(this)
        if (initialConfig.canStartLocalServer() &&
            !MassServerService.status.value.isRunning &&
            !MassServerService.status.value.isStarting
        ) {
            MassServerService.start(this)
            BatteryOptimizationHelper.maybePromptOnceForLocalServer(this)
        }

        setContent {
            MassTheme {
                MassHomeApp(config = initialConfig)
            }
        }
    }

    private fun requestNotificationPermissionIfNeeded() {
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.TIRAMISU) {
            val granted = ContextCompat.checkSelfPermission(
                this,
                Manifest.permission.POST_NOTIFICATIONS
            ) == PackageManager.PERMISSION_GRANTED
            if (!granted) {
                notificationPermissionLauncher.launch(Manifest.permission.POST_NOTIFICATIONS)
            }
        }
    }
}

@OptIn(ExperimentalMaterial3Api::class)
@Composable
private fun MassHomeApp(
    config: MassConfig
) {
    val context = LocalContext.current
    val scope = rememberCoroutineScope()
    val status by MassServerService.status.collectAsState()
    val listUiState by SessionListCache.state.collectAsState()
    var showSettings by remember { mutableStateOf(false) }

    BackHandler(enabled = showSettings) {
        showSettings = false
    }

    val baseUrl = config.effectiveApiBaseUrl(status)
    val backendReady = config.configError.isBlank() && (config.useRemoteServer || status.isRunning)
    val effectiveSpaceId = config.spaceId.trim()
    val effectiveAgentId = config.agentId.trim()
    val listKey = "$baseUrl|${config.openapiToken}|$effectiveSpaceId|$effectiveAgentId"
    val cacheKey = "${config.useRemoteServer}|$effectiveSpaceId|$effectiveAgentId"

    val openDiagnostics = remember(context, effectiveSpaceId, effectiveAgentId, baseUrl) {
        {
            DiagnosticsActivity.start(
                context = context,
                spaceId = effectiveSpaceId,
                sessionId = "",
                agentId = effectiveAgentId,
                runId = "",
                baseUrl = baseUrl
            )
        }
    }

    LaunchedEffect(cacheKey) {
        if (effectiveSpaceId.isNotBlank()) {
            SessionListCache.hydrateFromDisk(context, cacheKey, effectiveSpaceId)
        }
    }

    fun fetchSessions(isPullRefresh: Boolean) {
        if (!backendReady || !config.hasAndroidClientConfig()) return
        // Fetch agent names asynchronously so they never block rendering the session list.
        scope.launch {
            val agents = withContext(Dispatchers.IO) {
                runCatching {
                    MassOpenApiClient.listAgents(baseUrl, config.openapiToken, effectiveSpaceId)
                }.getOrDefault(emptyList())
            }
            if (agents.isNotEmpty()) {
                SessionListCache.update { cur ->
                    cur.copy(agentMap = agents.associateBy { it.id })
                }
            }
        }
        scope.launch {
            SessionListCache.update { cur ->
                cur.copy(
                    loading = !isPullRefresh && cur.sessions.isEmpty(),
                    refreshing = isPullRefresh,
                    errorMessage = ""
                )
            }
            try {
                val page = withContext(Dispatchers.IO) {
                    MassOpenApiClient.listSessions(
                        baseUrl = baseUrl,
                        token = config.openapiToken,
                        spaceId = effectiveSpaceId,
                        agentId = effectiveAgentId,
                        cursor = "",
                        limit = 50
                    )
                }
                val sorted = page.items.filterNot { it.hide }
                    .sortedWith(SessionSummary.BY_UPDATED_DESC)
                SessionListCache.update { cur ->
                    cur.copy(
                        loadedKey = listKey,
                        spaceId = effectiveSpaceId,
                        sessions = sorted,
                        nextCursor = page.nextCursor,
                        loading = false,
                        refreshing = false,
                        errorMessage = ""
                    )
                }
                withContext(Dispatchers.IO) {
                    SessionListCache.persistToDisk(context, cacheKey, sorted)
                }
            } catch (t: Throwable) {
                SessionListCache.update { cur ->
                    cur.copy(
                        loadedKey = listKey,
                        loading = false,
                        refreshing = false,
                        errorMessage = t.message ?: "加载会话列表失败"
                    )
                }
            }
        }
    }

    fun loadMoreSessions() {
        val cursor = listUiState.nextCursor
        if (!backendReady || !config.hasAndroidClientConfig() || cursor.isBlank() || listUiState.loadingMore) return
        scope.launch {
            SessionListCache.update { it.copy(loadingMore = true) }
            try {
                val page = withContext(Dispatchers.IO) {
                    MassOpenApiClient.listSessions(
                        baseUrl = baseUrl,
                        token = config.openapiToken,
                        spaceId = effectiveSpaceId,
                        agentId = effectiveAgentId,
                        cursor = cursor,
                        limit = 50
                    )
                }
                val existingIds = listUiState.sessions.map { it.id }.toSet()
                val appended = page.items.filterNot { it.hide || it.id in existingIds }
                SessionListCache.update { cur ->
                    val merged = (cur.sessions + appended)
                        .sortedWith(SessionSummary.BY_UPDATED_DESC)
                    cur.copy(
                        sessions = merged,
                        nextCursor = page.nextCursor,
                        loadingMore = false
                    )
                }
            } catch (t: Throwable) {
                SessionListCache.update { cur ->
                    cur.copy(
                        loadingMore = false,
                        errorMessage = t.message ?: "加载更多失败"
                    )
                }
            }
        }
    }

    // Load only on first readiness or when connection/space/agent changes.
    // Returning from SessionChatActivity does NOT trigger an automatic refresh.
    LaunchedEffect(backendReady, listKey) {
        if (backendReady && listUiState.loadedKey != listKey) {
            fetchSessions(isPullRefresh = false)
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
                        if (showSettings) {
                            IconButton(onClick = { showSettings = false }) {
                                Icon(Icons.AutoMirrored.Filled.ArrowBack, contentDescription = "返回")
                            }
                        }
                    },
                    title = {
                        if (showSettings) {
                            Text(
                                text = "设置",
                                fontWeight = FontWeight.SemiBold,
                                maxLines = 1,
                                overflow = TextOverflow.Ellipsis
                            )
                        } else {
                            Row(verticalAlignment = Alignment.CenterVertically) {
                                StatusDot(
                                    state = when {
                                        config.configError.isNotBlank() -> MassStatus.STATE_ERROR
                                        config.useRemoteServer -> MassStatus.STATE_RUNNING
                                        else -> status.state
                                    }
                                )
                                Spacer(modifier = Modifier.width(10.dp))
                                Text(
                                    text = "MASS",
                                    fontSize = 19.sp,
                                    fontWeight = FontWeight.Bold,
                                    letterSpacing = 0.6.sp,
                                    color = MassColors.Text,
                                    maxLines = 1
                                )
                            }
                        }
                    },
                    actions = {
                        IconButton(onClick = openDiagnostics) {
                            Icon(
                                painter = painterResource(id = R.drawable.ic_mass_activity),
                                contentDescription = "诊断信息",
                                tint = MassColors.Muted
                            )
                        }
                        IconButton(onClick = { showSettings = !showSettings }) {
                            Icon(Icons.Default.Settings, contentDescription = "设置")
                        }
                    }
                )
                if (showSettings) {
                    HorizontalDivider(color = MassColors.Border.copy(alpha = 0.4f), thickness = 0.5.dp)
                }
            }
        }
    ) { innerPadding ->
        Box(
            modifier = Modifier
                .fillMaxSize()
                .padding(innerPadding)
        ) {
            if (showSettings) {
                RuntimeSettingsScreen(
                    config = config,
                    status = status,
                    onStartOrRestartLocalServer = {
                        if (config.canStartLocalServer()) {
                            MassServerService.start(context)
                            BatteryOptimizationHelper.maybePromptOnceForLocalServer(context)
                        }
                    }
                )
            } else {
                SessionListScreen(
                    config = config,
                    serverStatus = status,
                    uiState = listUiState,
                    onRefresh = { fetchSessions(isPullRefresh = true) },
                    onLoadMore = { loadMoreSessions() },
                    onSelectSession = { spaceId, session, agentName ->
                        SessionChatActivity.start(
                            context = context,
                            spaceId = spaceId,
                            agentId = session.definitionId.ifBlank { effectiveAgentId },
                            agentName = agentName,
                            session = session
                        )
                    },
                    onNewSession = { spaceId, agentId, agentName ->
                        SessionChatActivity.start(
                            context = context,
                            spaceId = spaceId,
                            agentId = agentId,
                            agentName = agentName,
                            session = null
                        )
                    },
                    onRetryStartServer = {
                        if (config.canStartLocalServer()) {
                            MassServerService.start(context)
                        }
                    },
                    onOpenDiagnostics = openDiagnostics
                )
            }
        }
    }
}

@Composable
private fun StatusDot(state: String) {
    val color = when (state) {
        MassStatus.STATE_RUNNING -> MassColors.Success
        MassStatus.STATE_STARTING, MassStatus.STATE_STOPPING -> MassColors.Warning
        MassStatus.STATE_ERROR -> MassColors.Danger
        else -> MassColors.Subtle
    }
    Box(
        modifier = Modifier
            .size(8.dp)
            .clip(CircleShape)
            .background(color)
    )
}

@Composable
private fun RuntimeSettingsScreen(
    config: MassConfig,
    status: MassStatus,
    onStartOrRestartLocalServer: () -> Unit
) {
    val settingsContext = LocalContext.current
    val settingsScope = rememberCoroutineScope()
    val cardShape = RoundedCornerShape(10.dp)

    val vmDirPath = remember(settingsContext) { config.vmDir(settingsContext).absolutePath }
    val qemuReady = remember(settingsContext) {
        val libDir = settingsContext.applicationInfo.nativeLibraryDir.orEmpty()
        libDir.isNotBlank() && File(libDir, "libqemu-system-aarch64.so").isFile
    }
    var vmStatus by remember { mutableStateOf(MassBridge.vmImageStatus(vmDirPath)) }

    LaunchedEffect(vmStatus.isActive, vmDirPath) {
        while (vmStatus.isActive) {
            delay(500L)
            vmStatus = withContext(Dispatchers.IO) { MassBridge.vmImageStatus(vmDirPath) }
        }
    }

    val a11yConnected by MassAccessibilityService.isConnected.collectAsState()
    val controlServerRunning by DeviceControlServer.isRunning.collectAsState()
    val authGrantCount by DeviceControlAuthorizer.authorizedCount.collectAsState()
    val wakeLockHeld by MassServerService.wakeLockHeld.collectAsState()
    var a11yEnabledInSystem by remember(settingsContext) {
        mutableStateOf(MassAccessibilityService.isEnabledInSettings(settingsContext))
    }
    var batteryOptExempt by remember(settingsContext) {
        mutableStateOf(BatteryOptimizationHelper.isIgnoringBatteryOptimizations(settingsContext))
    }
    val lifecycleOwner = LocalLifecycleOwner.current
    DisposableEffect(lifecycleOwner, settingsContext) {
        val observer = LifecycleEventObserver { _, event ->
            if (event == Lifecycle.Event.ON_RESUME) {
                a11yEnabledInSystem = MassAccessibilityService.isEnabledInSettings(settingsContext)
                batteryOptExempt = BatteryOptimizationHelper.isIgnoringBatteryOptimizations(settingsContext)
            }
        }
        lifecycleOwner.lifecycle.addObserver(observer)
        onDispose { lifecycleOwner.lifecycle.removeObserver(observer) }
    }

    Column(
        modifier = Modifier
            .fillMaxSize()
            .background(MassColors.Bg)
            .verticalScroll(rememberScrollState())
            .padding(16.dp),
        verticalArrangement = Arrangement.spacedBy(12.dp)
    ) {
        Text(
            text = "服务状态（内置 mass.yaml）",
            style = MaterialTheme.typography.titleMedium,
            color = MassColors.Text
        )
        Text(
            text = "运行参数由打包进 APK 的根目录 mass.yaml 提供（只读）。如需调整连接或 Space/Agent，请修改根目录 mass.yaml 后重新编译安装。",
            style = MaterialTheme.typography.bodySmall,
            color = MassColors.Muted
        )
        Surface(
            color = MassColors.Surface,
            shape = cardShape,
            border = BorderStroke(1.dp, MassColors.Border),
            modifier = Modifier.fillMaxWidth()
        ) {
            Column(
                modifier = Modifier.padding(12.dp),
                verticalArrangement = Arrangement.spacedBy(8.dp)
            ) {
                val modeText = if (config.useRemoteServer) {
                    "远端服务 (${config.remoteBaseUrl})"
                } else {
                    "本地内置 Go 服务端 (${config.listenAddress})"
                }
                Text(
                    text = "运行模式：$modeText\n" +
                        "Space ID：${config.spaceId.ifBlank { "-" }}\n" +
                        "Agent ID：${config.agentId.ifBlank { "-" }}\n" +
                        "服务状态：${status.state}${if (status.version.isNotBlank()) " (${status.version})" else ""}",
                    style = MaterialTheme.typography.bodySmall,
                    fontFamily = FontFamily.Monospace,
                    color = MassColors.Text
                )
                if (config.configError.isNotBlank()) {
                    Text(
                        text = config.configError,
                        style = MaterialTheme.typography.bodySmall,
                        color = MassColors.Danger
                    )
                } else if (status.error.isNotBlank()) {
                    Text(
                        text = status.error,
                        style = MaterialTheme.typography.bodySmall,
                        color = MassColors.Danger
                    )
                }
                if (!config.useRemoteServer && config.canStartLocalServer()) {
                    Button(
                        onClick = onStartOrRestartLocalServer,
                        shape = cardShape,
                        colors = ButtonDefaults.buttonColors(
                            containerColor = MassColors.Accent,
                            contentColor = Color.White
                        )
                    ) {
                        Text("重启本地服务")
                    }
                }
            }
        }

        HorizontalDivider(color = MassColors.Border)
        Text(
            text = "Linux 沙箱镜像（ARM64 Alpine VM）",
            style = MaterialTheme.typography.titleMedium,
            color = MassColors.Text
        )
        Text(
            text = "本地 run_command 在常驻 Alpine Linux 虚拟机（QEMU TCG）内执行，内置 Python3 / Node.js / Go。镜像从 mass.yaml 配置的火山引擎 TOS（${config.tosPrefix.trim().ifEmpty { "mass/" }}android-vm/）按需下载。",
            style = MaterialTheme.typography.bodySmall,
            color = MassColors.Muted
        )
        Surface(
            color = MassColors.Surface,
            shape = cardShape,
            border = BorderStroke(1.dp, MassColors.Border),
            modifier = Modifier.fillMaxWidth()
        ) {
            Column(
                modifier = Modifier.padding(12.dp),
                verticalArrangement = Arrangement.spacedBy(8.dp)
            ) {
                val statusSummary = when (vmStatus.state) {
                    VmImageStatus.STATE_READY -> "已就绪（${vmStatus.version.ifBlank { "v1" }}，${formatBytesMB(vmStatus.totalBytes)}）"
                    VmImageStatus.STATE_DOWNLOADING -> "下载中（${vmStatus.phase}）${formatBytesMB(vmStatus.downloadedBytes)} / ${formatBytesMB(vmStatus.totalBytes)}"
                    VmImageStatus.STATE_VERIFYING -> "校验中（${vmStatus.phase}）"
                    VmImageStatus.STATE_CANCELED -> "已取消（支持断点续传）"
                    VmImageStatus.STATE_ERROR -> "下载失败：${vmStatus.error}"
                    else -> "未下载"
                }
                Text(
                    text = "镜像状态：$statusSummary",
                    style = MaterialTheme.typography.bodyMedium,
                    color = if (vmStatus.state == VmImageStatus.STATE_ERROR) MassColors.Danger else MassColors.Text
                )
                if (!qemuReady) {
                    Text(
                        text = "提示：当前 APK 尚未打包 libqemu-system-aarch64.so（请先构建并放入 jniLibs/arm64-v8a/）。",
                        style = MaterialTheme.typography.bodySmall,
                        color = MassColors.Muted
                    )
                }
                if (vmStatus.isActive) {
                    LinearProgressIndicator(
                        progress = { vmStatus.progressFraction },
                        modifier = Modifier.fillMaxWidth()
                    )
                }
                Row(
                    modifier = Modifier.fillMaxWidth(),
                    horizontalArrangement = Arrangement.spacedBy(8.dp)
                ) {
                    if (vmStatus.isActive) {
                        OutlinedButton(
                            onClick = {
                                settingsScope.launch {
                                    vmStatus = withContext(Dispatchers.IO) { MassBridge.vmImageCancel() }
                                }
                            },
                            shape = cardShape,
                            border = BorderStroke(1.dp, MassColors.Border),
                            colors = ButtonDefaults.outlinedButtonColors(contentColor = MassColors.Danger)
                        ) {
                            Text("取消下载")
                        }
                    } else {
                        Button(
                            enabled = config.hasTosCredentials(),
                            onClick = {
                                settingsScope.launch {
                                    val req = config.toVmImageDownloadRequestJson(settingsContext)
                                    vmStatus = withContext(Dispatchers.IO) { MassBridge.vmImageDownload(req) }
                                }
                            },
                            shape = cardShape,
                            colors = ButtonDefaults.buttonColors(
                                containerColor = MassColors.Accent,
                                contentColor = Color.White
                            )
                        ) {
                            Text(if (vmStatus.isReady) "更新镜像" else "从 TOS 下载镜像")
                        }
                        if (vmStatus.isReady || vmStatus.downloadedBytes > 0L) {
                            OutlinedButton(
                                onClick = {
                                    settingsScope.launch {
                                        vmStatus = withContext(Dispatchers.IO) { MassBridge.vmImageDelete(vmDirPath) }
                                    }
                                },
                                shape = cardShape,
                                border = BorderStroke(1.dp, MassColors.Border),
                                colors = ButtonDefaults.outlinedButtonColors(contentColor = MassColors.Danger)
                            ) {
                                Text("删除镜像")
                            }
                        }
                    }
                }
            }
        }

        HorizontalDivider(color = MassColors.Border)
        Text(
            text = "后台保活与防休眠",
            style = MaterialTheme.typography.titleMedium,
            color = MassColors.Text
        )
        Text(
            text = "本地服务运行期间会自动持有 CPU/Wi-Fi 唤醒锁。为防止锁屏后被系统冻结导致心跳超时或任务中断，建议关闭电池优化并在应用详情中将省电策略设为“无限制”。",
            style = MaterialTheme.typography.bodySmall,
            color = MassColors.Muted
        )
        Surface(
            color = MassColors.Surface,
            shape = cardShape,
            border = BorderStroke(1.dp, MassColors.Border),
            modifier = Modifier.fillMaxWidth()
        ) {
            Column(
                modifier = Modifier.padding(12.dp),
                verticalArrangement = Arrangement.spacedBy(8.dp)
            ) {
                Text(
                    text = if (batteryOptExempt) {
                        "电池优化：已豁免（后台运行不受 Doze 限制）"
                    } else {
                        "电池优化：未豁免（锁屏后可能被系统冻结）"
                    },
                    style = MaterialTheme.typography.bodyMedium,
                    color = if (batteryOptExempt) MassColors.Success else MassColors.Warning
                )
                Text(
                    text = "防休眠唤醒锁：${if (wakeLockHeld) "已持有（本地服务运行中）" else "未持有"}",
                    style = MaterialTheme.typography.bodySmall,
                    color = MassColors.Muted
                )
                Row(
                    modifier = Modifier.fillMaxWidth(),
                    horizontalArrangement = Arrangement.spacedBy(8.dp)
                ) {
                    if (!batteryOptExempt) {
                        Button(
                            onClick = {
                                BatteryOptimizationHelper.markPrompted(settingsContext)
                                BatteryOptimizationHelper.requestIgnoreBatteryOptimizations(settingsContext)
                            },
                            shape = cardShape,
                            colors = ButtonDefaults.buttonColors(
                                containerColor = MassColors.Accent,
                                contentColor = Color.White
                            )
                        ) {
                            Text("关闭电池优化")
                        }
                    }
                    OutlinedButton(
                        onClick = {
                            BatteryOptimizationHelper.openAppDetailsSettings(settingsContext)
                        },
                        shape = cardShape,
                        border = BorderStroke(1.dp, MassColors.Border),
                        colors = ButtonDefaults.outlinedButtonColors(contentColor = MassColors.Text)
                    ) {
                        Text("应用详情（无限制/自启动）")
                    }
                }
            }
        }

        HorizontalDivider(color = MassColors.Border)
        Text(
            text = "本机自控（无障碍服务）",
            style = MaterialTheme.typography.titleMedium,
            color = MassColors.Text
        )
        Text(
            text = "允许绑定了 android-control Skill 的 Agent 在你弹窗授权后读取屏幕结构、截图并代为操作其他应用。按会话与目标应用隔离授权，仅保存在内存中。",
            style = MaterialTheme.typography.bodySmall,
            color = MassColors.Muted
        )
        Surface(
            color = MassColors.Surface,
            shape = cardShape,
            border = BorderStroke(1.dp, MassColors.Border),
            modifier = Modifier.fillMaxWidth()
        ) {
            Column(
                modifier = Modifier.padding(12.dp),
                verticalArrangement = Arrangement.spacedBy(8.dp)
            ) {
                val a11yText = when {
                    a11yConnected -> "已连接（无障碍服务就绪）"
                    a11yEnabledInSystem -> "已开启（等待系统绑定）"
                    else -> "未开启"
                }
                Text(
                    text = "无障碍服务：$a11yText",
                    style = MaterialTheme.typography.bodyMedium,
                    color = if (a11yConnected) MassColors.Success else MassColors.Text
                )
                Text(
                    text = "控机端口：${if (controlServerRunning) "监听中 (127.0.0.1:${DeviceControlServer.DEFAULT_PORT})" else "未启动（启动本地服务后自动监听）"}",
                    style = MaterialTheme.typography.bodySmall,
                    color = MassColors.Muted
                )
                Text(
                    text = "当前内存会话授权：$authGrantCount 项（切应用或重启自动失效）",
                    style = MaterialTheme.typography.bodySmall,
                    color = MassColors.Muted
                )
                Row(
                    modifier = Modifier.fillMaxWidth(),
                    horizontalArrangement = Arrangement.spacedBy(8.dp)
                ) {
                    Button(
                        onClick = {
                            runCatching {
                                val intent = Intent(Settings.ACTION_ACCESSIBILITY_SETTINGS).apply {
                                    addFlags(Intent.FLAG_ACTIVITY_NEW_TASK)
                                }
                                settingsContext.startActivity(intent)
                            }
                        },
                        shape = cardShape,
                        colors = ButtonDefaults.buttonColors(
                            containerColor = MassColors.Accent,
                            contentColor = Color.White
                        )
                    ) {
                        Text(if (a11yConnected) "查看无障碍设置" else "前往开启无障碍")
                    }
                    if (authGrantCount > 0) {
                        OutlinedButton(
                            onClick = { DeviceControlAuthorizer.clearAll() },
                            shape = cardShape,
                            border = BorderStroke(1.dp, MassColors.Border),
                            colors = ButtonDefaults.outlinedButtonColors(contentColor = MassColors.Danger)
                        ) {
                            Text("清空授权")
                        }
                    }
                }
            }
        }
        Spacer(modifier = Modifier.height(6.dp))
    }
}

private fun formatBytesMB(bytes: Long): String {
    if (bytes <= 0L) return "0 MB"
    val mb = bytes.toDouble() / (1024.0 * 1024.0)
    return String.format(Locale.US, "%.1f MB", mb)
}
