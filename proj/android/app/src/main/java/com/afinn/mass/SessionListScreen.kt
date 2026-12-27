package com.afinn.mass

import android.widget.Toast
import androidx.compose.foundation.background
import androidx.compose.foundation.clickable
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.PaddingValues
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.height
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.layout.width
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.items
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.foundation.verticalScroll
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.filled.Add
import androidx.compose.material3.Button
import androidx.compose.material3.ButtonDefaults
import androidx.compose.material3.CircularProgressIndicator
import androidx.compose.material3.ExperimentalMaterial3Api
import androidx.compose.material3.ExtendedFloatingActionButton
import androidx.compose.material3.Icon
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.Surface
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.material3.pulltorefresh.PullToRefreshContainer
import androidx.compose.material3.pulltorefresh.rememberPullToRefreshState
import androidx.compose.runtime.Composable
import androidx.compose.runtime.DisposableEffect
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.draw.clip
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.input.nestedscroll.nestedScroll
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.platform.LocalLifecycleOwner
import androidx.compose.ui.res.painterResource
import androidx.lifecycle.Lifecycle
import androidx.lifecycle.LifecycleEventObserver
import androidx.compose.ui.text.TextStyle
import androidx.compose.ui.text.font.FontFamily
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.dp
import androidx.compose.ui.unit.sp
import com.afinn.mass.ui.theme.MassColors

private val SectionLabelColor = Color(0xFF7D7985)
private val RowTitleColor = Color(0xFFF0EFF2)
private val RowTimeColor = Color(0xFF7A7682)

data class SessionListUiState(
    val loadedKey: String = "",
    val spaceId: String = "",
    val sessions: List<SessionSummary> = emptyList(),
    val agentMap: Map<String, AgentSummary> = emptyMap(),
    val nextCursor: String = "",
    val loading: Boolean = false,
    val refreshing: Boolean = false,
    val loadingMore: Boolean = false,
    val errorMessage: String = ""
)

@OptIn(ExperimentalMaterial3Api::class)
@Composable
fun SessionListScreen(
    config: MassConfig,
    serverStatus: MassStatus,
    uiState: SessionListUiState,
    onRefresh: () -> Unit,
    onLoadMore: () -> Unit,
    onSelectSession: (spaceId: String, session: SessionSummary, agentDisplayName: String) -> Unit,
    onNewSession: (spaceId: String, agentId: String, agentDisplayName: String) -> Unit,
    onRetryStartServer: () -> Unit,
    onOpenDiagnostics: () -> Unit,
    modifier: Modifier = Modifier
) {
    val context = LocalContext.current
    val lifecycleOwner = LocalLifecycleOwner.current
    var batteryOptExempt by remember(context) {
        mutableStateOf(BatteryOptimizationHelper.isIgnoringBatteryOptimizations(context))
    }
    DisposableEffect(lifecycleOwner, context) {
        val observer = LifecycleEventObserver { _, event ->
            if (event == Lifecycle.Event.ON_RESUME) {
                batteryOptExempt = BatteryOptimizationHelper.isIgnoringBatteryOptimizations(context)
            }
        }
        lifecycleOwner.lifecycle.addObserver(observer)
        onDispose { lifecycleOwner.lifecycle.removeObserver(observer) }
    }
    val backendReady = config.configError.isBlank() && (config.useRemoteServer || serverStatus.isRunning)
    val effectiveAgentId = config.agentId.trim()
    val effectiveSpaceId = uiState.spaceId.ifBlank {
        config.spaceId.trim()
    }

    val pullRefreshState = rememberPullToRefreshState()
    LaunchedEffect(pullRefreshState.isRefreshing) {
        if (pullRefreshState.isRefreshing) {
            if (backendReady) {
                onRefresh()
            } else {
                pullRefreshState.endRefresh()
            }
        }
    }
    LaunchedEffect(uiState.refreshing, uiState.loading) {
        if (!uiState.refreshing && !uiState.loading && pullRefreshState.isRefreshing) {
            pullRefreshState.endRefresh()
        }
    }

    val openNewDraft: () -> Unit = {
        val agentName = uiState.agentMap[effectiveAgentId]?.name ?: effectiveAgentId
        onNewSession(effectiveSpaceId, effectiveAgentId, agentName)
    }

    val groupedNowMs = remember(uiState.sessions) { System.currentTimeMillis() }
    val sections = remember(uiState.sessions, groupedNowMs) {
        groupSessionsByTime(uiState.sessions, nowMillis = groupedNowMs)
    }

    Box(
        modifier = modifier
            .fillMaxSize()
            .background(MassColors.Bg)
            .nestedScroll(pullRefreshState.nestedScrollConnection)
    ) {
        when {
            config.configError.isNotBlank() -> {
                LocalServerNotReadyPlaceholder(
                    configError = config.configError,
                    serverStatus = serverStatus,
                    canRetryStart = false,
                    onRetryStartServer = onRetryStartServer,
                    onOpenDiagnostics = onOpenDiagnostics
                )
            }

            !backendReady && !config.useRemoteServer && (uiState.sessions.isEmpty() || serverStatus.state == MassStatus.STATE_ERROR) -> {
                LocalServerNotReadyPlaceholder(
                    configError = "",
                    serverStatus = serverStatus,
                    canRetryStart = config.canStartLocalServer(),
                    onRetryStartServer = onRetryStartServer,
                    onOpenDiagnostics = onOpenDiagnostics
                )
            }

            uiState.loading && uiState.sessions.isEmpty() -> {
                Column(
                    modifier = Modifier
                        .fillMaxSize()
                        .padding(24.dp),
                    verticalArrangement = Arrangement.Center,
                    horizontalAlignment = Alignment.CenterHorizontally
                ) {
                    CircularProgressIndicator(
                        color = MassColors.Focus,
                        strokeWidth = 2.5.dp,
                        modifier = Modifier.size(32.dp)
                    )
                    Spacer(modifier = Modifier.height(14.dp))
                    Text(
                        text = "正在加载会话列表…",
                        style = MaterialTheme.typography.bodyMedium,
                        color = MassColors.Muted
                    )
                }
            }

            uiState.errorMessage.isNotBlank() && uiState.sessions.isEmpty() -> {
                Column(
                    modifier = Modifier
                        .fillMaxSize()
                        .verticalScroll(rememberScrollState())
                        .padding(24.dp),
                    verticalArrangement = Arrangement.Center,
                    horizontalAlignment = Alignment.CenterHorizontally
                ) {
                    Text(
                        text = "加载会话列表失败",
                        style = MaterialTheme.typography.titleMedium,
                        color = MassColors.Text
                    )
                    Spacer(modifier = Modifier.height(12.dp))
                    Surface(
                        color = MassColors.ErrorBg,
                        shape = RoundedCornerShape(12.dp),
                        modifier = Modifier.fillMaxWidth()
                    ) {
                        Text(
                            text = uiState.errorMessage,
                            color = MassColors.Danger,
                            style = MaterialTheme.typography.bodySmall,
                            fontFamily = FontFamily.Monospace,
                            modifier = Modifier.padding(14.dp)
                        )
                    }
                    Spacer(modifier = Modifier.height(18.dp))
                    Row(horizontalArrangement = Arrangement.spacedBy(12.dp)) {
                        Button(
                            onClick = onRefresh,
                            shape = RoundedCornerShape(999.dp),
                            colors = ButtonDefaults.buttonColors(
                                containerColor = MassColors.Accent,
                                contentColor = Color.White
                            )
                        ) {
                            Text("重试")
                        }
                        TextButton(onClick = onOpenDiagnostics) {
                            Text("查看诊断", color = MassColors.Muted)
                        }
                    }
                }
            }

            uiState.sessions.isEmpty() -> {
                Column(
                    modifier = Modifier
                        .fillMaxSize()
                        .verticalScroll(rememberScrollState())
                        .padding(24.dp),
                    verticalArrangement = Arrangement.Center,
                    horizontalAlignment = Alignment.CenterHorizontally
                ) {
                    Surface(
                        color = MassColors.Surface,
                        shape = RoundedCornerShape(20.dp),
                        modifier = Modifier.fillMaxWidth()
                    ) {
                        Column(
                            modifier = Modifier.padding(horizontal = 24.dp, vertical = 36.dp),
                            horizontalAlignment = Alignment.CenterHorizontally
                        ) {
                            Text(
                                text = "还没有会话",
                                style = MaterialTheme.typography.titleMedium,
                                color = MassColors.Text
                            )
                            Spacer(modifier = Modifier.height(8.dp))
                            Text(
                                text = "下拉可手动刷新，或点击下方按钮开始新对话",
                                style = MaterialTheme.typography.bodySmall,
                                color = MassColors.Muted
                            )
                            Spacer(modifier = Modifier.height(20.dp))
                            Button(
                                onClick = openNewDraft,
                                shape = RoundedCornerShape(999.dp),
                                colors = ButtonDefaults.buttonColors(
                                    containerColor = MassColors.Accent,
                                    contentColor = Color.White
                                )
                            ) {
                                Text("新建会话")
                            }
                        }
                    }
                }
            }

            else -> {
                LazyColumn(
                    modifier = Modifier.fillMaxSize(),
                    contentPadding = PaddingValues(
                        top = 4.dp,
                        bottom = 92.dp
                    )
                ) {
                    if (!backendReady && !config.useRemoteServer) {
                        item(key = "starting-banner") {
                            Surface(
                                color = MassColors.Surface,
                                shape = RoundedCornerShape(12.dp),
                                modifier = Modifier
                                    .fillMaxWidth()
                                    .padding(horizontal = 16.dp, vertical = 6.dp)
                            ) {
                                Row(
                                    modifier = Modifier.padding(horizontal = 12.dp, vertical = 9.dp),
                                    verticalAlignment = Alignment.CenterVertically
                                ) {
                                    CircularProgressIndicator(
                                        color = MassColors.Focus,
                                        strokeWidth = 2.dp,
                                        modifier = Modifier.size(14.dp)
                                    )
                                    Spacer(modifier = Modifier.width(8.dp))
                                    Text(
                                        text = "本地服务启动中，正在同步最新会话…",
                                        color = MassColors.Muted,
                                        style = MaterialTheme.typography.bodySmall
                                    )
                                }
                            }
                        }
                    }

                    if (!config.useRemoteServer && !batteryOptExempt) {
                        item(key = "battery-opt-banner") {
                            Surface(
                                color = MassColors.Surface,
                                shape = RoundedCornerShape(12.dp),
                                modifier = Modifier
                                    .fillMaxWidth()
                                    .padding(horizontal = 16.dp, vertical = 6.dp)
                            ) {
                                Row(
                                    modifier = Modifier.padding(start = 12.dp, end = 6.dp, top = 4.dp, bottom = 4.dp),
                                    verticalAlignment = Alignment.CenterVertically,
                                    horizontalArrangement = Arrangement.SpaceBetween
                                ) {
                                    Text(
                                        text = "未关闭电池优化，锁屏后本地任务可能中断",
                                        color = MassColors.Warning,
                                        style = MaterialTheme.typography.bodySmall,
                                        modifier = Modifier.weight(1f)
                                    )
                                    TextButton(
                                        onClick = {
                                            BatteryOptimizationHelper.markPrompted(context)
                                            BatteryOptimizationHelper.requestIgnoreBatteryOptimizations(context)
                                        }
                                    ) {
                                        Text("去设置", color = MassColors.AccentText)
                                    }
                                }
                            }
                        }
                    }

                    if (uiState.errorMessage.isNotBlank()) {
                        item(key = "error-banner") {
                            Surface(
                                color = MassColors.ErrorBg,
                                shape = RoundedCornerShape(12.dp),
                                modifier = Modifier
                                    .fillMaxWidth()
                                    .padding(horizontal = 16.dp, vertical = 6.dp)
                            ) {
                                Text(
                                    text = uiState.errorMessage,
                                    color = MassColors.Danger,
                                    style = MaterialTheme.typography.bodySmall,
                                    modifier = Modifier.padding(horizontal = 12.dp, vertical = 10.dp)
                                )
                            }
                        }
                    }

                    sections.forEachIndexed { sectionIndex, section ->
                        item(key = "section-${section.bucket.name}") {
                            Text(
                                text = section.bucket.label,
                                color = SectionLabelColor,
                                fontSize = 12.sp,
                                fontWeight = FontWeight.Medium,
                                letterSpacing = 0.2.sp,
                                modifier = Modifier
                                    .fillMaxWidth()
                                    .padding(
                                        start = 22.dp,
                                        end = 22.dp,
                                        top = if (sectionIndex == 0) 6.dp else 18.dp,
                                        bottom = 6.dp
                                    )
                            )
                        }

                        items(section.items, key = { it.id }) { item ->
                            val agentName = item.agentName.ifBlank {
                                uiState.agentMap[item.definitionId]?.name ?: item.definitionId
                            }
                            val timeLabel = remember(item.effectiveUpdatedAt, section.bucket, groupedNowMs) {
                                formatSessionRowTime(
                                    iso = item.effectiveUpdatedAt,
                                    bucket = section.bucket,
                                    nowMillis = groupedNowMs
                                )
                            }
                            SessionListItemRow(
                                title = item.displayTitle,
                                timeLabel = timeLabel,
                                isCompanion = item.isCompanionPrimary,
                                onClick = {
                                    if (!backendReady) {
                                        Toast.makeText(context, "本地服务启动中，请稍候…", Toast.LENGTH_SHORT).show()
                                        return@SessionListItemRow
                                    }
                                    val spaceId = effectiveSpaceId.ifBlank { item.spaceId }
                                    onSelectSession(spaceId, item, agentName)
                                }
                            )
                        }
                    }

                    if (uiState.nextCursor.isNotBlank()) {
                        item(key = "load-more") {
                            Box(
                                modifier = Modifier
                                    .fillMaxWidth()
                                    .padding(top = 14.dp, bottom = 8.dp),
                                contentAlignment = Alignment.Center
                            ) {
                                if (uiState.loadingMore) {
                                    CircularProgressIndicator(
                                        color = MassColors.Focus,
                                        strokeWidth = 2.dp,
                                        modifier = Modifier.size(22.dp)
                                    )
                                } else {
                                    Surface(
                                        color = Color.White.copy(alpha = 0.045f),
                                        shape = RoundedCornerShape(999.dp),
                                        modifier = Modifier
                                            .clip(RoundedCornerShape(999.dp))
                                            .clickable(onClick = onLoadMore)
                                    ) {
                                        Text(
                                            text = "加载更多会话",
                                            color = Color(0xFF8D8896),
                                            fontSize = 12.5.sp,
                                            modifier = Modifier.padding(horizontal = 16.dp, vertical = 7.dp)
                                        )
                                    }
                                }
                            }
                        }
                    }
                }
            }
        }

        if (pullRefreshState.isRefreshing || pullRefreshState.progress > 0f) {
            PullToRefreshContainer(
                state = pullRefreshState,
                containerColor = MassColors.SurfaceRaised,
                contentColor = MassColors.Focus,
                modifier = Modifier.align(Alignment.TopCenter)
            )
        }

        if (backendReady) {
            ExtendedFloatingActionButton(
                onClick = openNewDraft,
                shape = RoundedCornerShape(999.dp),
                containerColor = MassColors.Accent,
                contentColor = Color.White,
                icon = {
                    Icon(
                        imageVector = Icons.Default.Add,
                        contentDescription = null,
                        modifier = Modifier.size(19.dp)
                    )
                },
                text = {
                    Text(
                        text = "新对话",
                        fontSize = 14.sp,
                        fontWeight = FontWeight.Medium
                    )
                },
                modifier = Modifier
                    .align(Alignment.BottomEnd)
                    .padding(end = 18.dp, bottom = 20.dp)
            )
        }
    }
}

@Composable
private fun LocalServerNotReadyPlaceholder(
    configError: String,
    serverStatus: MassStatus,
    canRetryStart: Boolean,
    onRetryStartServer: () -> Unit,
    onOpenDiagnostics: () -> Unit
) {
    Column(
        modifier = Modifier
            .fillMaxSize()
            .padding(24.dp),
        verticalArrangement = Arrangement.Center,
        horizontalAlignment = Alignment.CenterHorizontally
    ) {
        if (configError.isBlank() && serverStatus.isStarting) {
            CircularProgressIndicator(
                color = MassColors.Focus,
                strokeWidth = 2.5.dp,
                modifier = Modifier.size(32.dp)
            )
            Spacer(modifier = Modifier.height(16.dp))
            Text(
                text = "正在启动本地 MASS 服务端…",
                style = MaterialTheme.typography.titleMedium,
                color = MassColors.Text
            )
            Spacer(modifier = Modifier.height(8.dp))
            Text(
                text = serverStatus.logs.lastOrNull() ?: "正在连接 MariaDB / TOS 并监听本地端口",
                style = MaterialTheme.typography.bodySmall,
                color = MassColors.Muted
            )
        } else {
            val errorText = configError.ifBlank { serverStatus.error }
            Text(
                text = when {
                    configError.isNotBlank() -> "内置 mass.yaml 配置无效"
                    serverStatus.isError -> "本地服务端启动失败"
                    else -> "尚未连接 MASS 后端"
                },
                style = MaterialTheme.typography.titleMedium,
                color = MassColors.Text
            )
            Spacer(modifier = Modifier.height(10.dp))
            if (errorText.isNotBlank()) {
                Surface(
                    color = MassColors.ErrorBg,
                    shape = RoundedCornerShape(12.dp),
                    modifier = Modifier.fillMaxWidth()
                ) {
                    Text(
                        text = errorText,
                        color = MassColors.Danger,
                        style = MaterialTheme.typography.bodySmall,
                        fontFamily = FontFamily.Monospace,
                        modifier = Modifier.padding(12.dp)
                    )
                }
                Spacer(modifier = Modifier.height(14.dp))
            } else {
                Text(
                    text = "请检查打包进 APK 的根目录 mass.yaml 配置后重新构建安装。",
                    style = MaterialTheme.typography.bodySmall,
                    color = MassColors.Muted
                )
                Spacer(modifier = Modifier.height(18.dp))
            }
            Row(horizontalArrangement = Arrangement.spacedBy(12.dp)) {
                if (canRetryStart) {
                    Button(
                        onClick = onRetryStartServer,
                        shape = RoundedCornerShape(999.dp),
                        colors = ButtonDefaults.buttonColors(
                            containerColor = MassColors.Accent,
                            contentColor = Color.White
                        )
                    ) {
                        Text("重试启动")
                    }
                }
                TextButton(onClick = onOpenDiagnostics) {
                    Text("查看诊断", color = MassColors.Muted)
                }
            }
        }
    }
}

@Composable
private fun SessionListItemRow(
    title: String,
    timeLabel: String,
    isCompanion: Boolean = false,
    onClick: () -> Unit
) {
    Row(
        modifier = Modifier
            .fillMaxWidth()
            .padding(horizontal = 8.dp, vertical = 1.dp)
            .clip(RoundedCornerShape(12.dp))
            .clickable(onClick = onClick)
            .padding(horizontal = 14.dp, vertical = 13.dp),
        horizontalArrangement = Arrangement.SpaceBetween,
        verticalAlignment = Alignment.CenterVertically
    ) {
        Row(
            modifier = Modifier.weight(1f),
            verticalAlignment = Alignment.CenterVertically,
            horizontalArrangement = Arrangement.spacedBy(7.dp)
        ) {
            if (isCompanion) {
                Icon(
                    painter = painterResource(id = R.drawable.ic_mass_sparkle),
                    contentDescription = "伴随会话",
                    tint = MassColors.AccentText,
                    modifier = Modifier.size(15.dp)
                )
            }
            Text(
                text = title,
                color = RowTitleColor,
                fontSize = 15.sp,
                fontWeight = FontWeight.Normal,
                maxLines = 1,
                overflow = TextOverflow.Ellipsis,
                modifier = Modifier.weight(1f, fill = false)
            )
            if (isCompanion) {
                Surface(
                    color = MassColors.AccentSoft,
                    shape = RoundedCornerShape(999.dp)
                ) {
                    Text(
                        text = "伴随",
                        color = MassColors.AccentText,
                        fontSize = 11.sp,
                        fontWeight = FontWeight.Medium,
                        maxLines = 1,
                        modifier = Modifier.padding(horizontal = 7.dp, vertical = 2.dp)
                    )
                }
            }
        }
        Spacer(modifier = Modifier.width(12.dp))
        Text(
            text = timeLabel,
            style = TextStyle(
                color = RowTimeColor,
                fontSize = 12.sp,
                fontFeatureSettings = "tnum"
            ),
            maxLines = 1
        )
    }
}

internal fun formatTimestamp(iso: String): String {
    if (iso.length >= 16) {
        return iso.substring(5, 16).replace('T', ' ')
    }
    return iso
}
