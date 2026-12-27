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
import androidx.compose.foundation.background
import androidx.compose.foundation.clickable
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
import androidx.compose.material3.ExperimentalMaterial3Api
import androidx.compose.material3.HorizontalDivider
import androidx.compose.material3.Icon
import androidx.compose.material3.IconButton
import androidx.compose.material3.LinearProgressIndicator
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

    val vmDirPath = remember(settingsContext) { config.vmDir(settingsContext).absolutePath }
    val qemuReady = remember(settingsContext) {
        val libDir = settingsContext.applicationInfo.nativeLibraryDir.orEmpty()
        libDir.isNotBlank() && File(libDir, "libqemu-system-aarch64.so").isFile
    }
    var vmStatus by remember { mutableStateOf(MassBridge.vmImageStatus(vmDirPath)) }
    var configExpanded by remember { mutableStateOf(false) }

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

    val dividerColor = MassColors.Border.copy(alpha = 0.45f)
    val serviceDotColor = when {
        config.configError.isNotBlank() || status.isError -> MassColors.Danger
        config.useRemoteServer || status.isRunning -> MassColors.Success
        status.isStarting || status.state == MassStatus.STATE_STOPPING -> MassColors.Warning
        else -> MassColors.Subtle
    }
    val serviceStateText = when {
        config.configError.isNotBlank() -> "配置无效"
        config.useRemoteServer -> "远端连接"
        status.isRunning -> "运行中"
        status.isStarting -> "启动中"
        status.state == MassStatus.STATE_STOPPING -> "停止中"
        status.isError -> "异常"
        else -> "未启动"
    }
    val serviceSub = if (config.useRemoteServer) {
        config.remoteBaseUrl
    } else {
        buildList {
            add(serviceStateText)
            if (status.version.isNotBlank()) add(status.version)
            add(config.listenAddress)
        }.joinToString(" · ")
    }
    val serviceError = config.configError.ifBlank { status.error }

    val vmDotColor = when (vmStatus.state) {
        VmImageStatus.STATE_READY -> MassColors.Success
        VmImageStatus.STATE_DOWNLOADING, VmImageStatus.STATE_VERIFYING -> MassColors.Focus
        VmImageStatus.STATE_CANCELED -> MassColors.Warning
        VmImageStatus.STATE_ERROR -> MassColors.Danger
        else -> MassColors.Subtle
    }
    val vmSub = when (vmStatus.state) {
        VmImageStatus.STATE_READY -> "已就绪 · ${vmStatus.version.ifBlank { "v1" }} · ${formatBytesMB(vmStatus.totalBytes)}"
        VmImageStatus.STATE_DOWNLOADING -> "下载中 ${(vmStatus.progressFraction * 100).toInt()}% · ${formatBytesMB(vmStatus.downloadedBytes)} / ${formatBytesMB(vmStatus.totalBytes)}"
        VmImageStatus.STATE_VERIFYING -> "校验中（${vmStatus.phase}）"
        VmImageStatus.STATE_CANCELED -> "已取消 · 支持断点续传"
        VmImageStatus.STATE_ERROR -> "下载失败：${vmStatus.error}"
        else -> "未下载 · Alpine ARM64"
    }

    val batteryDotColor = if (batteryOptExempt) MassColors.Success else MassColors.Warning
    val batterySub = if (batteryOptExempt) {
        if (wakeLockHeld) "已豁免 · 防休眠锁已持有" else "已豁免"
    } else {
        "未豁免 · 锁屏后本地任务可能中断"
    }

    val a11yDotColor = when {
        a11yConnected -> MassColors.Success
        a11yEnabledInSystem -> MassColors.Warning
        else -> MassColors.Subtle
    }
    val a11ySub = buildList {
        add(
            when {
                a11yConnected -> "已连接"
                a11yEnabledInSystem -> "等待系统绑定"
                else -> "未开启"
            }
        )
        if (controlServerRunning) add("控机端口就绪")
        if (authGrantCount > 0) add("$authGrantCount 项授权")
    }.joinToString(" · ")

    val openAccessibilitySettings = {
        runCatching {
            val intent = Intent(Settings.ACTION_ACCESSIBILITY_SETTINGS).apply {
                addFlags(Intent.FLAG_ACTIVITY_NEW_TASK)
            }
            settingsContext.startActivity(intent)
        }
        Unit
    }

    Column(
        modifier = Modifier
            .fillMaxSize()
            .background(MassColors.Bg)
            .verticalScroll(rememberScrollState())
            .padding(horizontal = 16.dp, vertical = 4.dp)
    ) {
        // 1. Local / Remote Service
        SettingsFlatRow(
            title = if (config.useRemoteServer) "远端服务" else "本地服务",
            subtitle = serviceSub,
            subtitleMonospace = true,
            dotColor = serviceDotColor,
            extraContent = if (serviceError.isNotBlank()) {
                {
                    Text(
                        text = serviceError,
                        color = MassColors.Danger,
                        fontSize = 12.sp,
                        lineHeight = 17.sp,
                        modifier = Modifier.padding(top = 4.dp)
                    )
                }
            } else null,
            trailing = {
                if (!config.useRemoteServer && config.canStartLocalServer()) {
                    Surface(
                        color = MassColors.AccentSoft,
                        shape = RoundedCornerShape(8.dp),
                        modifier = Modifier
                            .clip(RoundedCornerShape(8.dp))
                            .clickable(onClick = onStartOrRestartLocalServer)
                    ) {
                        Text(
                            text = "重启",
                            color = MassColors.AccentText,
                            fontSize = 13.sp,
                            fontWeight = FontWeight.Medium,
                            modifier = Modifier.padding(horizontal = 12.dp, vertical = 6.dp)
                        )
                    }
                }
            }
        )
        HorizontalDivider(color = dividerColor, thickness = 0.5.dp)

        // 2. Linux Sandbox VM Image
        SettingsFlatRow(
            title = "Linux 沙箱镜像",
            subtitle = vmSub,
            subtitleColor = if (vmStatus.state == VmImageStatus.STATE_ERROR) MassColors.Danger else MassColors.Subtle,
            dotColor = vmDotColor,
            extraContent = if (vmStatus.isActive || !qemuReady) {
                {
                    if (vmStatus.isActive) {
                        LinearProgressIndicator(
                            progress = { vmStatus.progressFraction },
                            color = MassColors.Focus,
                            trackColor = Color.White.copy(alpha = 0.08f),
                            modifier = Modifier
                                .fillMaxWidth()
                                .padding(top = 7.dp)
                                .height(3.dp)
                                .clip(RoundedCornerShape(999.dp))
                        )
                    }
                    if (!qemuReady) {
                        Text(
                            text = "当前 APK 未包含内置 QEMU 运行库",
                            color = MassColors.Warning,
                            fontSize = 11.5.sp,
                            modifier = Modifier.padding(top = 4.dp)
                        )
                    }
                }
            } else null,
            trailing = {
                if (vmStatus.isActive) {
                    SettingsTextAction(
                        label = "取消",
                        color = MassColors.Danger,
                        onClick = {
                            settingsScope.launch {
                                vmStatus = withContext(Dispatchers.IO) { MassBridge.vmImageCancel() }
                            }
                        }
                    )
                } else {
                    Row(
                        verticalAlignment = Alignment.CenterVertically,
                        horizontalArrangement = Arrangement.spacedBy(10.dp)
                    ) {
                        SettingsTextAction(
                            label = if (vmStatus.isReady) "更新" else "下载",
                            color = if (config.hasTosCredentials()) MassColors.AccentText else MassColors.Subtle.copy(alpha = 0.5f),
                            enabled = config.hasTosCredentials(),
                            onClick = {
                                settingsScope.launch {
                                    val req = config.toVmImageDownloadRequestJson(settingsContext)
                                    vmStatus = withContext(Dispatchers.IO) { MassBridge.vmImageDownload(req) }
                                }
                            }
                        )
                        if (vmStatus.isReady || vmStatus.downloadedBytes > 0L) {
                            SettingsTextAction(
                                label = "删除",
                                color = MassColors.Danger,
                                onClick = {
                                    settingsScope.launch {
                                        vmStatus = withContext(Dispatchers.IO) { MassBridge.vmImageDelete(vmDirPath) }
                                    }
                                }
                            )
                        }
                    }
                }
            }
        )
        HorizontalDivider(color = dividerColor, thickness = 0.5.dp)

        // 3. Battery optimization & WakeLock
        SettingsFlatRow(
            title = "电池优化与保活",
            subtitle = batterySub,
            subtitleColor = if (batteryOptExempt) MassColors.Subtle else MassColors.Warning,
            dotColor = batteryDotColor,
            onRowClick = {
                if (!batteryOptExempt) {
                    BatteryOptimizationHelper.markPrompted(settingsContext)
                    BatteryOptimizationHelper.requestIgnoreBatteryOptimizations(settingsContext)
                } else {
                    BatteryOptimizationHelper.openAppDetailsSettings(settingsContext)
                }
            },
            trailing = {
                Row(
                    verticalAlignment = Alignment.CenterVertically,
                    horizontalArrangement = Arrangement.spacedBy(10.dp)
                ) {
                    if (!batteryOptExempt) {
                        SettingsTextAction(
                            label = "去关闭",
                            color = MassColors.Warning,
                            onClick = {
                                BatteryOptimizationHelper.markPrompted(settingsContext)
                                BatteryOptimizationHelper.requestIgnoreBatteryOptimizations(settingsContext)
                            }
                        )
                    }
                    SettingsTextAction(
                        label = if (batteryOptExempt) "应用详情 ›" else "详情 ›",
                        color = MassColors.Subtle,
                        onClick = { BatteryOptimizationHelper.openAppDetailsSettings(settingsContext) }
                    )
                }
            }
        )
        HorizontalDivider(color = dividerColor, thickness = 0.5.dp)

        // 4. Accessibility & Device control
        SettingsFlatRow(
            title = "无障碍自控",
            subtitle = a11ySub,
            dotColor = a11yDotColor,
            onRowClick = openAccessibilitySettings,
            trailing = {
                Row(
                    verticalAlignment = Alignment.CenterVertically,
                    horizontalArrangement = Arrangement.spacedBy(10.dp)
                ) {
                    if (authGrantCount > 0) {
                        SettingsTextAction(
                            label = "清空",
                            color = MassColors.Danger,
                            onClick = { DeviceControlAuthorizer.clearAll() }
                        )
                    }
                    SettingsTextAction(
                        label = if (a11yConnected) "设置 ›" else "去开启 ›",
                        color = if (a11yConnected) MassColors.Subtle else MassColors.AccentText,
                        onClick = openAccessibilitySettings
                    )
                }
            }
        )
        HorizontalDivider(color = dividerColor, thickness = 0.5.dp)

        // 5. Collapsible bundled mass.yaml details
        SettingsFlatRow(
            title = "内置配置（mass.yaml）",
            titleColor = MassColors.Muted,
            subtitle = if (configExpanded) {
                "Space: ${config.spaceId.ifBlank { "-" }}\nAgent: ${config.agentId.ifBlank { "-" }}\nTOS Prefix: ${config.tosPrefix.trim().ifEmpty { "mass/" }}"
            } else {
                "只读 · 点击查看 Space / Agent 参数"
            },
            subtitleMonospace = configExpanded,
            subtitleMaxLines = if (configExpanded) 4 else 1,
            onRowClick = { configExpanded = !configExpanded },
            trailing = {
                Text(
                    text = if (configExpanded) "▾" else "▸",
                    color = MassColors.Subtle,
                    fontSize = 14.sp,
                    modifier = Modifier.padding(horizontal = 4.dp)
                )
            }
        )

        Spacer(modifier = Modifier.height(16.dp))
    }
}

@Composable
private fun SettingsFlatRow(
    title: String,
    subtitle: String,
    titleColor: Color = MassColors.Text,
    subtitleColor: Color = MassColors.Subtle,
    subtitleMonospace: Boolean = false,
    subtitleMaxLines: Int = 2,
    dotColor: Color? = null,
    onRowClick: (() -> Unit)? = null,
    extraContent: (@Composable () -> Unit)? = null,
    trailing: @Composable () -> Unit
) {
    val rowModifier = Modifier
        .fillMaxWidth()
        .then(if (onRowClick != null) Modifier.clickable(onClick = onRowClick) else Modifier)
        .padding(vertical = 15.dp)

    Row(
        modifier = rowModifier,
        verticalAlignment = Alignment.CenterVertically,
        horizontalArrangement = Arrangement.spacedBy(12.dp)
    ) {
        Column(
            modifier = Modifier.weight(1f),
            verticalArrangement = Arrangement.spacedBy(3.dp)
        ) {
            Row(
                verticalAlignment = Alignment.CenterVertically,
                horizontalArrangement = Arrangement.spacedBy(8.dp)
            ) {
                if (dotColor != null) {
                    Box(
                        modifier = Modifier
                            .size(7.dp)
                            .clip(CircleShape)
                            .background(dotColor)
                    )
                }
                Text(
                    text = title,
                    color = titleColor,
                    fontSize = 15.sp,
                    fontWeight = FontWeight.Medium,
                    maxLines = 1,
                    overflow = TextOverflow.Ellipsis
                )
            }
            Text(
                text = subtitle,
                color = subtitleColor,
                fontSize = if (subtitleMonospace) 12.sp else 12.5.sp,
                lineHeight = 18.sp,
                fontFamily = if (subtitleMonospace) FontFamily.Monospace else FontFamily.Default,
                maxLines = subtitleMaxLines,
                overflow = TextOverflow.Ellipsis
            )
            extraContent?.invoke()
        }
        trailing()
    }
}

@Composable
private fun SettingsTextAction(
    label: String,
    color: Color,
    enabled: Boolean = true,
    onClick: () -> Unit
) {
    Text(
        text = label,
        color = color,
        fontSize = 13.sp,
        fontWeight = FontWeight.Medium,
        modifier = Modifier
            .clip(RoundedCornerShape(6.dp))
            .then(if (enabled) Modifier.clickable(onClick = onClick) else Modifier)
            .padding(horizontal = 4.dp, vertical = 4.dp)
    )
}

private fun formatBytesMB(bytes: Long): String {
    if (bytes <= 0L) return "0 MB"
    val mb = bytes.toDouble() / (1024.0 * 1024.0)
    return String.format(Locale.US, "%.1f MB", mb)
}
