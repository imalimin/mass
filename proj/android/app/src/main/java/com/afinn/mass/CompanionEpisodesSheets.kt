package com.afinn.mass

import androidx.compose.foundation.BorderStroke
import androidx.compose.foundation.background
import androidx.compose.foundation.clickable
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.PaddingValues
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.height
import androidx.compose.foundation.layout.heightIn
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.layout.width
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.shape.CircleShape
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.foundation.verticalScroll
import androidx.compose.material3.BottomSheetDefaults
import androidx.compose.material3.CircularProgressIndicator
import androidx.compose.material3.ExperimentalMaterial3Api
import androidx.compose.material3.HorizontalDivider
import androidx.compose.material3.Icon
import androidx.compose.material3.ModalBottomSheet
import androidx.compose.material3.OutlinedButton
import androidx.compose.material3.Surface
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.material3.rememberModalBottomSheetState
import androidx.compose.runtime.Composable
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.draw.clip
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.res.painterResource
import androidx.compose.ui.text.font.FontFamily
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.dp
import androidx.compose.ui.unit.sp
import com.afinn.mass.ui.theme.MassColors
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.delay
import kotlinx.coroutines.isActive
import kotlinx.coroutines.withContext

internal fun episodeStatusLabel(status: String): String = when (status) {
    "queued" -> "排队中"
    "running" -> "运行中"
    "waiting_input" -> "等待回复"
    "succeeded" -> "已完成"
    "failed" -> "失败"
    "cancelled" -> "已取消"
    else -> status.ifBlank { "未知" }
}

internal fun detectNewlySettledEpisodes(
    previousSnapshot: String,
    current: List<EpisodeSummary>
): Pair<String, Boolean> {
    val nextSignature = current.joinToString("|") { "${it.runId}:${it.status}" }
    if (previousSnapshot.isBlank() || previousSnapshot == nextSignature) {
        return nextSignature to false
    }
    val prevMap = previousSnapshot
        .split("|")
        .filter { it.contains(":") }
        .associate {
            val idx = it.indexOf(':')
            it.substring(0, idx) to it.substring(idx + 1)
        }
    val newlySettled = current.any { item ->
        val oldStatus = prevMap[item.runId]
        (item.status == "succeeded" || item.status == "failed") && oldStatus != item.status
    }
    return nextSignature to newlySettled
}

@Composable
internal fun ProactiveDeliveryBar(
    hasEpisode: Boolean,
    onInspect: () -> Unit
) {
    Row(
        modifier = Modifier
            .fillMaxWidth()
            .padding(start = 30.dp),
        verticalAlignment = Alignment.CenterVertically,
        horizontalArrangement = Arrangement.spacedBy(10.dp)
    ) {
        Row(
            verticalAlignment = Alignment.CenterVertically,
            horizontalArrangement = Arrangement.spacedBy(4.dp)
        ) {
            Icon(
                painter = painterResource(id = R.drawable.ic_mass_sparkle),
                contentDescription = null,
                tint = MassColors.AccentText,
                modifier = Modifier.size(13.dp)
            )
            Text(
                text = "后台任务自动回传",
                color = MassColors.AccentText,
                fontSize = 12.sp
            )
        }
        if (hasEpisode) {
            Row(
                modifier = Modifier
                    .clip(RoundedCornerShape(6.dp))
                    .clickable(onClick = onInspect)
                    .padding(horizontal = 4.dp, vertical = 2.dp),
                verticalAlignment = Alignment.CenterVertically,
                horizontalArrangement = Arrangement.spacedBy(4.dp)
            ) {
                Icon(
                    painter = painterResource(id = R.drawable.ic_mass_activity),
                    contentDescription = null,
                    tint = MassColors.AccentText,
                    modifier = Modifier.size(14.dp)
                )
                Text(
                    text = "查看执行过程",
                    color = MassColors.AccentText,
                    fontSize = 12.sp,
                    fontWeight = FontWeight.Medium
                )
            }
        }
    }
}

@Composable
private fun EpisodeStatusPill(status: String) {
    val (bgColor, fgColor) = when (status) {
        "running", "queued" -> MassColors.AccentSoft to MassColors.AccentText
        "waiting_input" -> MassColors.Warning.copy(alpha = 0.16f) to MassColors.Warning
        "succeeded" -> MassColors.Success.copy(alpha = 0.14f) to MassColors.Success
        "failed" -> MassColors.ErrorBg to MassColors.Danger
        else -> Color.White.copy(alpha = 0.06f) to MassColors.Muted
    }
    Surface(
        color = bgColor,
        shape = RoundedCornerShape(999.dp)
    ) {
        Row(
            modifier = Modifier.padding(horizontal = 8.dp, vertical = 3.dp),
            verticalAlignment = Alignment.CenterVertically,
            horizontalArrangement = Arrangement.spacedBy(5.dp)
        ) {
            Box(
                modifier = Modifier
                    .size(6.dp)
                    .clip(CircleShape)
                    .background(fgColor)
            )
            Text(
                text = episodeStatusLabel(status),
                color = fgColor,
                fontSize = 11.sp,
                fontWeight = FontWeight.Medium,
                maxLines = 1
            )
        }
    }
}

@OptIn(ExperimentalMaterial3Api::class)
@Composable
internal fun BackgroundEpisodesSheet(
    episodes: List<EpisodeSummary>,
    loading: Boolean,
    errorMessage: String,
    cancellingRunId: String,
    onRefresh: () -> Unit,
    onInspect: (EpisodeSummary) -> Unit,
    onCancel: (EpisodeSummary) -> Unit,
    onDismiss: () -> Unit
) {
    val sheetState = rememberModalBottomSheetState(skipPartiallyExpanded = true)
    val activeCount = episodes.count { it.isActive }
    val summaryText = when {
        activeCount > 0 -> "$activeCount 运行中 · 共 ${episodes.size} 项"
        episodes.isNotEmpty() -> "共 ${episodes.size} 项记录"
        else -> "暂无记录"
    }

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
                    .padding(horizontal = 18.dp, vertical = 4.dp),
                verticalAlignment = Alignment.CenterVertically,
                horizontalArrangement = Arrangement.SpaceBetween
            ) {
                Row(
                    verticalAlignment = Alignment.CenterVertically,
                    horizontalArrangement = Arrangement.spacedBy(8.dp)
                ) {
                    Icon(
                        painter = painterResource(id = R.drawable.ic_mass_layers),
                        contentDescription = null,
                        tint = MassColors.AccentText,
                        modifier = Modifier.size(18.dp)
                    )
                    Column {
                        Text(
                            text = "后台任务",
                            color = MassColors.Text,
                            fontSize = 16.sp,
                            fontWeight = FontWeight.SemiBold
                        )
                        Text(
                            text = summaryText,
                            color = MassColors.Subtle,
                            fontSize = 12.sp
                        )
                    }
                }
                TextButton(
                    enabled = !loading,
                    onClick = onRefresh
                ) {
                    Text(
                        text = if (loading) "刷新中…" else "刷新",
                        color = MassColors.AccentText,
                        fontSize = 13.sp
                    )
                }
            }

            HorizontalDivider(
                color = MassColors.Border.copy(alpha = 0.55f),
                modifier = Modifier.padding(top = 8.dp)
            )

            Column(
                modifier = Modifier
                    .fillMaxWidth()
                    .heightIn(min = 180.dp, max = 460.dp)
                    .verticalScroll(rememberScrollState())
                    .padding(horizontal = 16.dp, vertical = 14.dp),
                verticalArrangement = Arrangement.spacedBy(10.dp)
            ) {
                if (errorMessage.isNotBlank()) {
                    Surface(
                        color = MassColors.ErrorBg,
                        shape = RoundedCornerShape(10.dp),
                        modifier = Modifier.fillMaxWidth()
                    ) {
                        Text(
                            text = errorMessage,
                            color = MassColors.Danger,
                            fontSize = 12.5.sp,
                            modifier = Modifier.padding(12.dp)
                        )
                    }
                }

                when {
                    loading && episodes.isEmpty() -> {
                        Box(
                            modifier = Modifier
                                .fillMaxWidth()
                                .padding(vertical = 36.dp),
                            contentAlignment = Alignment.Center
                        ) {
                            CircularProgressIndicator(
                                color = MassColors.Focus,
                                strokeWidth = 2.dp,
                                modifier = Modifier.size(24.dp)
                            )
                        }
                    }

                    episodes.isEmpty() -> {
                        Box(
                            modifier = Modifier
                                .fillMaxWidth()
                                .padding(vertical = 36.dp),
                            contentAlignment = Alignment.Center
                        ) {
                            Text(
                                text = "暂无后台任务",
                                color = MassColors.Muted,
                                fontSize = 13.5.sp
                            )
                        }
                    }

                    else -> {
                        episodes.forEach { item ->
                            Surface(
                                color = MassColors.SurfaceRaised,
                                shape = RoundedCornerShape(10.dp),
                                border = BorderStroke(1.dp, MassColors.Border.copy(alpha = 0.62f)),
                                modifier = Modifier.fillMaxWidth()
                            ) {
                                Column(
                                    modifier = Modifier
                                        .fillMaxWidth()
                                        .padding(horizontal = 12.dp, vertical = 11.dp),
                                    verticalArrangement = Arrangement.spacedBy(8.dp)
                                ) {
                                    Row(
                                        modifier = Modifier.fillMaxWidth(),
                                        verticalAlignment = Alignment.Top,
                                        horizontalArrangement = Arrangement.SpaceBetween
                                    ) {
                                        Text(
                                            text = item.displayTitle,
                                            color = MassColors.Text,
                                            fontSize = 13.5.sp,
                                            fontWeight = FontWeight.Medium,
                                            lineHeight = 19.sp,
                                            maxLines = 2,
                                            overflow = TextOverflow.Ellipsis,
                                            modifier = Modifier.weight(1f)
                                        )
                                        Spacer(modifier = Modifier.width(8.dp))
                                        EpisodeStatusPill(status = item.status)
                                    }

                                    if (item.error.isNotBlank()) {
                                        Text(
                                            text = item.error,
                                            color = MassColors.Danger,
                                            fontSize = 12.sp,
                                            lineHeight = 17.sp
                                        )
                                    }

                                    Row(
                                        modifier = Modifier.fillMaxWidth(),
                                        verticalAlignment = Alignment.CenterVertically,
                                        horizontalArrangement = Arrangement.SpaceBetween
                                    ) {
                                        Row(
                                            modifier = Modifier
                                                .clip(RoundedCornerShape(6.dp))
                                                .clickable { onInspect(item) }
                                                .padding(vertical = 3.dp, horizontal = 2.dp),
                                            verticalAlignment = Alignment.CenterVertically,
                                            horizontalArrangement = Arrangement.spacedBy(5.dp)
                                        ) {
                                            Icon(
                                                painter = painterResource(id = R.drawable.ic_mass_activity),
                                                contentDescription = null,
                                                tint = MassColors.AccentText,
                                                modifier = Modifier.size(14.dp)
                                            )
                                            Text(
                                                text = "查看过程",
                                                color = MassColors.AccentText,
                                                fontSize = 12.5.sp,
                                                fontWeight = FontWeight.Medium
                                            )
                                        }

                                        if (item.isActive) {
                                            val isCancelling = cancellingRunId == item.runId
                                            TextButton(
                                                enabled = !isCancelling,
                                                contentPadding = PaddingValues(horizontal = 8.dp, vertical = 0.dp),
                                                onClick = { onCancel(item) }
                                            ) {
                                                Text(
                                                    text = if (isCancelling) "取消中…" else "取消",
                                                    color = MassColors.Danger,
                                                    fontSize = 12.5.sp
                                                )
                                            }
                                        }
                                    }
                                }
                            }
                        }
                    }
                }
            }
        }
    }
}

@OptIn(ExperimentalMaterial3Api::class)
@Composable
internal fun EpisodeProcessSheet(
    baseUrl: String,
    token: String,
    spaceId: String,
    episode: EpisodeSummary,
    cancelling: Boolean,
    onCancel: () -> Unit,
    onOpenDiagnostics: () -> Unit,
    onDismiss: () -> Unit
) {
    val sheetState = rememberModalBottomSheetState(skipPartiallyExpanded = true)
    var loading by remember(episode.runId) { mutableStateOf(true) }
    var loadError by remember(episode.runId) { mutableStateOf("") }
    var runDetail by remember(episode.runId) { mutableStateOf<RunSummary?>(null) }
    var episodeMessages by remember(episode.runId) { mutableStateOf<List<ChatMessage>>(emptyList()) }
    var liveSnapshot by remember(episode.runId) { mutableStateOf<LiveRunState?>(null) }

    LaunchedEffect(episode.runId, episode.sessionId) {
        loading = true
        loadError = ""
        while (isActive) {
            val result = runCatching {
                withContext(Dispatchers.IO) {
                    val run = runCatching {
                        MassOpenApiClient.getRun(baseUrl, token, spaceId, episode.runId)
                    }.getOrNull()
                    val msgPage = runCatching {
                        MassOpenApiClient.listMessagesByTurns(
                            baseUrl = baseUrl,
                            token = token,
                            spaceId = spaceId,
                            sessionId = episode.sessionId,
                            beforeSequence = "0",
                            turnLimit = 10
                        )
                    }.getOrNull()
                    val snap = if (run?.isActive == true || (run == null && episode.isActive)) {
                        runCatching {
                            MassOpenApiClient.getUiSnapshot(baseUrl, token, spaceId, episode.runId)
                        }.getOrNull()
                    } else {
                        null
                    }
                    Triple(run, msgPage, snap)
                }
            }
            result.onSuccess { (run, msgPage, snap) ->
                if (run != null) runDetail = run
                if (msgPage != null) episodeMessages = msgPage.items
                liveSnapshot = snap?.let {
                    LiveRunState(
                        runId = episode.runId,
                        status = it.status.ifBlank { run?.status ?: episode.status },
                        error = it.error,
                        cancelRequested = it.cancelRequested,
                        messages = it.messages.map { m ->
                            LiveUiMessage(m.id, m.text, m.closed, m.incomplete)
                        },
                        tools = it.tools,
                        subagents = it.subagents,
                        plan = it.plan,
                        pendingInteraction = it.pendingInteraction
                    )
                }
                loadError = ""
            }.onFailure { err ->
                if (episodeMessages.isEmpty() && liveSnapshot == null) {
                    loadError = err.message ?: "读取后台任务过程失败"
                }
            }
            loading = false
            val stillActive = runDetail?.isActive ?: (liveSnapshot?.let { it.status == "queued" || it.status == "running" } ?: episode.isActive)
            if (!stillActive) break
            delay(2_500L)
        }
    }

    val effectiveStatus = runDetail?.status?.ifBlank { episode.status } ?: episode.status
    val effectiveError = runDetail?.error?.ifBlank { episode.error } ?: episode.error
    val assistantMessages = remember(episodeMessages) {
        episodeMessages.filter { it.role != "user" }
    }
    val userPrompt = remember(episodeMessages) {
        episodeMessages.firstOrNull { it.role == "user" }?.content.orEmpty()
    }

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
            Column(
                modifier = Modifier
                    .fillMaxWidth()
                    .padding(horizontal = 18.dp, vertical = 4.dp),
                verticalArrangement = Arrangement.spacedBy(8.dp)
            ) {
                Row(
                    modifier = Modifier.fillMaxWidth(),
                    verticalAlignment = Alignment.Top,
                    horizontalArrangement = Arrangement.SpaceBetween
                ) {
                    Text(
                        text = episode.displayTitle,
                        color = MassColors.Text,
                        fontSize = 15.5.sp,
                        fontWeight = FontWeight.SemiBold,
                        maxLines = 2,
                        overflow = TextOverflow.Ellipsis,
                        modifier = Modifier.weight(1f)
                    )
                    Spacer(modifier = Modifier.width(8.dp))
                    EpisodeStatusPill(status = effectiveStatus)
                }

                Row(
                    modifier = Modifier.fillMaxWidth(),
                    verticalAlignment = Alignment.CenterVertically,
                    horizontalArrangement = Arrangement.SpaceBetween
                ) {
                    Text(
                        text = "Run ${episode.runId}",
                        color = MassColors.Subtle,
                        fontSize = 11.5.sp,
                        fontFamily = FontFamily.Monospace,
                        maxLines = 1,
                        overflow = TextOverflow.Ellipsis,
                        modifier = Modifier.weight(1f)
                    )
                    Row(horizontalArrangement = Arrangement.spacedBy(8.dp)) {
                        OutlinedButton(
                            shape = RoundedCornerShape(8.dp),
                            border = BorderStroke(1.dp, MassColors.Border),
                            contentPadding = PaddingValues(horizontal = 10.dp, vertical = 4.dp),
                            onClick = onOpenDiagnostics
                        ) {
                            Text("诊断 ID", color = MassColors.AccentText, fontSize = 12.sp)
                        }
                        if (effectiveStatus == "queued" || effectiveStatus == "running" || effectiveStatus == "waiting_input") {
                            OutlinedButton(
                                enabled = !cancelling,
                                shape = RoundedCornerShape(8.dp),
                                border = BorderStroke(1.dp, MassColors.Danger.copy(alpha = 0.5f)),
                                contentPadding = PaddingValues(horizontal = 10.dp, vertical = 4.dp),
                                onClick = onCancel
                            ) {
                                Text(
                                    text = if (cancelling) "取消中…" else "取消任务",
                                    color = MassColors.Danger,
                                    fontSize = 12.sp
                                )
                            }
                        }
                    }
                }
            }

            HorizontalDivider(
                color = MassColors.Border.copy(alpha = 0.55f),
                modifier = Modifier.padding(top = 8.dp)
            )

            Column(
                modifier = Modifier
                    .fillMaxWidth()
                    .heightIn(min = 200.dp, max = 520.dp)
                    .verticalScroll(rememberScrollState())
                    .padding(horizontal = 16.dp, vertical = 14.dp),
                verticalArrangement = Arrangement.spacedBy(12.dp)
            ) {
                if (effectiveError.isNotBlank()) {
                    Surface(
                        color = MassColors.ErrorBg,
                        shape = RoundedCornerShape(10.dp),
                        modifier = Modifier.fillMaxWidth()
                    ) {
                        Text(
                            text = effectiveError,
                            color = MassColors.Danger,
                            fontSize = 12.5.sp,
                            modifier = Modifier.padding(12.dp)
                        )
                    }
                }

                if (loadError.isNotBlank()) {
                    Surface(
                        color = MassColors.ErrorBg,
                        shape = RoundedCornerShape(10.dp),
                        modifier = Modifier.fillMaxWidth()
                    ) {
                        Text(
                            text = loadError,
                            color = MassColors.Danger,
                            fontSize = 12.5.sp,
                            modifier = Modifier.padding(12.dp)
                        )
                    }
                }

                if (userPrompt.isNotBlank()) {
                    Surface(
                        color = MassColors.SurfaceRaised,
                        shape = RoundedCornerShape(10.dp),
                        modifier = Modifier.fillMaxWidth()
                    ) {
                        Column(
                            modifier = Modifier.padding(11.dp),
                            verticalArrangement = Arrangement.spacedBy(4.dp)
                        ) {
                            Text("任务指令", color = MassColors.Subtle, fontSize = 11.sp)
                            Text(
                                text = userPrompt,
                                color = MassColors.Text,
                                fontSize = 13.sp,
                                lineHeight = 19.sp
                            )
                        }
                    }
                }

                when {
                    loading && assistantMessages.isEmpty() && liveSnapshot == null -> {
                        Box(
                            modifier = Modifier
                                .fillMaxWidth()
                                .padding(vertical = 32.dp),
                            contentAlignment = Alignment.Center
                        ) {
                            CircularProgressIndicator(
                                color = MassColors.Focus,
                                strokeWidth = 2.dp,
                                modifier = Modifier.size(24.dp)
                            )
                        }
                    }

                    assistantMessages.isEmpty() && liveSnapshot == null -> {
                        Text(
                            text = if (effectiveStatus == "queued" || effectiveStatus == "running") {
                                "后台任务执行中，暂未产生输出…"
                            } else {
                                "暂无执行过程输出"
                            },
                            color = MassColors.Muted,
                            fontSize = 13.sp,
                            modifier = Modifier.padding(vertical = 12.dp)
                        )
                    }

                    else -> {
                        AssistantTurnView(
                            messages = assistantMessages,
                            liveState = liveSnapshot,
                            run = runDetail,
                            isLatest = true
                        )
                    }
                }

                Spacer(modifier = Modifier.height(4.dp))
            }
        }
    }
}
