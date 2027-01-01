package com.afinn.mass

import androidx.compose.foundation.BorderStroke
import androidx.compose.foundation.background
import androidx.compose.foundation.clickable
import androidx.compose.foundation.horizontalScroll
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.ExperimentalLayoutApi
import androidx.compose.foundation.layout.FlowRow
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.foundation.text.selection.SelectionContainer
import androidx.compose.material3.Icon
import androidx.compose.material3.Surface
import androidx.compose.material3.Text
import androidx.compose.runtime.Composable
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
import com.afinn.mass.ui.theme.MassType
import org.json.JSONObject
import java.util.Locale

data class SubagentDisplayData(
    val subagentId: String,
    val agentAlias: String,
    val resumedFrom: String,
    val role: String,
    val mode: String,
    val task: String,
    val summary: String,
    val errCode: String,
    val errDetail: String,
    val steps: Int?,
    val durationMs: Long?,
    val usage: RuntimeUsage?,
    val touchedFiles: List<String>,
    val effectiveStatus: String,
    val isRunning: Boolean,
    val statusText: String,
    val metaLine: String
)

private fun parseJsonObjectOrNull(raw: String?): JSONObject? {
    if (raw.isNullOrBlank()) return null
    val trimmed = raw.trim()
    if (!trimmed.startsWith("{")) return null
    return runCatching { JSONObject(trimmed) }.getOrNull()
}

fun formatCompactTokens(usage: RuntimeUsage?): String {
    if (usage == null) return ""
    val total = (usage.inputTokens ?: 0L) + (usage.outputTokens ?: 0L)
    if (total <= 0L) return ""
    return if (total >= 1000L) {
        String.format(Locale.US, "%.1fK tokens", total / 1000.0)
    } else {
        "$total tokens"
    }
}

fun formatDurationMs(durationMs: Long?): String {
    if (durationMs == null || durationMs <= 0L) return ""
    return if (durationMs >= 1000L) {
        String.format(Locale.US, "%.1fs", durationMs / 1000.0)
    } else {
        "${durationMs}ms"
    }
}

private fun subagentStatusLabel(status: String): String = when (status) {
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

fun parseSubagentDisplayData(tool: ToolCallState, live: SubagentState?): SubagentDisplayData {
    val args = parseJsonObjectOrNull(tool.arguments)
    val res = parseJsonObjectOrNull(tool.result)
    val data = res?.optJSONObject("data")

    val agentAlias = live?.agentAlias.orEmpty()
        .ifBlank { data?.optString("agent_alias").orEmpty() }
        .ifBlank { args?.optString("subagent").orEmpty() }
    val resumedFrom = live?.resumedFrom.orEmpty()
        .ifBlank { data?.optString("resumed_from").orEmpty() }
        .ifBlank { args?.optString("resume_id").orEmpty() }
    val subagentId = live?.subagentId.orEmpty()
        .ifBlank { data?.optString("subagent_id").orEmpty() }
    val role = live?.role.orEmpty()
        .ifBlank { data?.optString("role").orEmpty() }
        .ifBlank { args?.optString("role").orEmpty() }
        .ifBlank { if (agentAlias.isNotBlank()) "@$agentAlias" else "Sub-Agent" }
    val mode = live?.mode.orEmpty()
        .ifBlank { data?.optString("mode").orEmpty() }
        .ifBlank { args?.optString("mode").orEmpty() }
        .ifBlank { "read_only" }
    val task = args?.optString("task").orEmpty()
    val summary = data?.optString("summary").orEmpty()
    val errCode = data?.optString("error").orEmpty()
        .ifBlank { live?.error.orEmpty() }
        .ifBlank { res?.optString("error").orEmpty() }
    val errDetail = data?.optString("error_detail").orEmpty()

    val steps: Int? = when {
        data != null && data.has("steps_used") && !data.isNull("steps_used") -> data.optInt("steps_used")
        live != null && live.stepsCompleted > 0 -> live.stepsCompleted
        else -> null
    }
    val durationMs: Long? = when {
        data != null && data.has("duration_ms") && !data.isNull("duration_ms") -> data.optLong("duration_ms")
        live != null && live.durationMs > 0L -> live.durationMs
        else -> null
    }
    val usage = MassOpenApiClient.parseUsage(data?.optJSONObject("usage")) ?: live?.usage
    val touchedFiles = buildList {
        val arr = data?.optJSONArray("touched_files")
        if (arr != null) {
            for (i in 0 until arr.length()) {
                val item = arr.optString(i)
                if (item.isNotBlank()) add(item)
            }
        }
    }

    val effectiveStatus = live?.status?.ifBlank { null } ?: tool.status
    val isRunning = live?.status == "running" || tool.status == "running"
    val statusText = if (isRunning) {
        buildString {
            append("运行中")
            if (steps != null && steps > 0) append(" · 第 $steps 步")
            if (!live?.activeTool.isNullOrBlank()) append(" · ${live?.activeTool}")
        }
    } else {
        subagentStatusLabel(effectiveStatus)
    }

    val durationText = formatDurationMs(durationMs)
    val tokensText = formatCompactTokens(usage)
    val metaLine = buildList {
        add(statusText)
        if (!isRunning && steps != null && steps > 0) add("$steps 步")
        if (durationText.isNotBlank()) add(durationText)
        if (tokensText.isNotBlank()) add(tokensText)
    }.joinToString(" · ")

    return SubagentDisplayData(
        subagentId = subagentId,
        agentAlias = agentAlias,
        resumedFrom = resumedFrom,
        role = role,
        mode = mode,
        task = task,
        summary = summary,
        errCode = errCode,
        errDetail = errDetail,
        steps = steps,
        durationMs = durationMs,
        usage = usage,
        touchedFiles = touchedFiles,
        effectiveStatus = effectiveStatus,
        isRunning = isRunning,
        statusText = statusText,
        metaLine = metaLine
    )
}

@OptIn(ExperimentalLayoutApi::class)
@Composable
fun SubagentToolCard(
    tool: ToolCallState,
    live: SubagentState?,
    modifier: Modifier = Modifier
) {
    val display = remember(tool, live) { parseSubagentDisplayData(tool, live) }
    var expanded by remember(tool.id) { mutableStateOf(false) }

    val borderColor = when {
        display.isRunning -> MassColors.Focus.copy(alpha = 0.65f)
        display.effectiveStatus == "failed" || display.effectiveStatus == "error" || display.errCode.isNotBlank() ->
            MassColors.Danger.copy(alpha = 0.5f)
        else -> MassColors.Border.copy(alpha = 0.75f)
    }
    val statusColor = when {
        display.isRunning -> MassColors.Focus
        display.effectiveStatus == "completed" || display.effectiveStatus == "succeeded" -> MassColors.Success
        display.effectiveStatus == "failed" || display.effectiveStatus == "error" || display.errCode.isNotBlank() -> MassColors.Danger
        display.effectiveStatus == "cancelled" -> MassColors.Warning
        else -> MassColors.Muted
    }

    Surface(
        color = MassColors.Surface,
        shape = RoundedCornerShape(10.dp),
        border = BorderStroke(1.dp, borderColor),
        modifier = modifier.fillMaxWidth()
    ) {
        Column(modifier = Modifier.fillMaxWidth()) {
            Column(
                modifier = Modifier
                    .fillMaxWidth()
                    .clickable { expanded = !expanded }
                    .padding(horizontal = 10.dp, vertical = 9.dp),
                verticalArrangement = Arrangement.spacedBy(5.dp)
            ) {
                FlowRow(
                    horizontalArrangement = Arrangement.spacedBy(6.dp),
                    verticalArrangement = Arrangement.spacedBy(4.dp),
                    modifier = Modifier.fillMaxWidth()
                ) {
                    Text(
                        text = if (expanded) "▾" else "▸",
                        color = MassColors.Muted,
                        fontSize = MassType.Meta,
                        modifier = Modifier.align(Alignment.CenterVertically)
                    )
                    Icon(
                        painter = painterResource(id = R.drawable.ic_mass_bot),
                        contentDescription = null,
                        tint = MassColors.AccentText,
                        modifier = Modifier
                            .size(15.dp)
                            .align(Alignment.CenterVertically)
                    )
                    Text(
                        text = display.role,
                        color = MassColors.Text,
                        fontSize = MassType.Item,
                        fontWeight = FontWeight.SemiBold,
                        maxLines = 1,
                        overflow = TextOverflow.Ellipsis,
                        modifier = Modifier.align(Alignment.CenterVertically)
                    )
                    if (display.agentAlias.isNotBlank() && display.role != "@${display.agentAlias}") {
                        SubagentBadge(
                            text = "@${display.agentAlias}",
                            containerColor = MassColors.AccentSoft,
                            contentColor = MassColors.AccentText
                        )
                    }
                    if (display.resumedFrom.isNotBlank()) {
                        SubagentBadge(
                            text = "续聊",
                            containerColor = MassColors.Focus.copy(alpha = 0.16f),
                            contentColor = MassColors.Focus
                        )
                    }
                    SubagentBadge(
                        text = if (display.mode == "workspace") "工作区" else "只读",
                        containerColor = if (display.mode == "workspace") {
                            MassColors.Warning.copy(alpha = 0.16f)
                        } else {
                            MassColors.SurfaceRaised
                        },
                        contentColor = if (display.mode == "workspace") MassColors.Warning else MassColors.Muted
                    )
                }

                Text(
                    text = display.metaLine,
                    color = statusColor,
                    fontSize = MassType.Meta,
                    maxLines = 2,
                    overflow = TextOverflow.Ellipsis,
                    modifier = Modifier.padding(start = 16.dp)
                )
            }

            if (expanded) {
                Column(
                    modifier = Modifier
                        .fillMaxWidth()
                        .padding(start = 12.dp, end = 12.dp, bottom = 12.dp),
                    verticalArrangement = Arrangement.spacedBy(10.dp)
                ) {
                    if (display.subagentId.isNotBlank() || display.resumedFrom.isNotBlank()) {
                        SelectionContainer {
                            FlowRow(
                                horizontalArrangement = Arrangement.spacedBy(10.dp),
                                verticalArrangement = Arrangement.spacedBy(4.dp)
                            ) {
                                if (display.subagentId.isNotBlank()) {
                                    Text(
                                        text = "ID: ${display.subagentId}",
                                        color = MassColors.Subtle,
                                        fontSize = MassType.Micro,
                                        fontFamily = FontFamily.Monospace
                                    )
                                }
                                if (display.resumedFrom.isNotBlank()) {
                                    Text(
                                        text = "续聊自 ${display.resumedFrom}",
                                        color = MassColors.Subtle,
                                        fontSize = MassType.Micro,
                                        fontFamily = FontFamily.Monospace
                                    )
                                }
                            }
                        }
                    }

                    if (display.task.isNotBlank()) {
                        Column(verticalArrangement = Arrangement.spacedBy(4.dp)) {
                            Text(text = "委派任务", color = MassColors.Subtle, fontSize = MassType.Micro)
                            SelectionContainer {
                                Text(
                                    text = display.task,
                                    color = MassColors.Text,
                                    fontSize = MassType.SubBody,
                                    lineHeight = MassType.SubBodyLineHeight
                                )
                            }
                        }
                    }

                    if (display.touchedFiles.isNotEmpty()) {
                        Column(verticalArrangement = Arrangement.spacedBy(4.dp)) {
                            Text(text = "修改文件", color = MassColors.Subtle, fontSize = MassType.Micro)
                            SelectionContainer {
                                FlowRow(
                                    horizontalArrangement = Arrangement.spacedBy(6.dp),
                                    verticalArrangement = Arrangement.spacedBy(6.dp)
                                ) {
                                    display.touchedFiles.forEach { file ->
                                        Surface(
                                            color = MassColors.SurfaceRaised,
                                            shape = RoundedCornerShape(6.dp),
                                            border = BorderStroke(1.dp, MassColors.Border.copy(alpha = 0.6f))
                                        ) {
                                            Text(
                                                text = file,
                                                color = MassColors.AccentText,
                                                fontSize = MassType.Micro,
                                                fontFamily = FontFamily.Monospace,
                                                modifier = Modifier.padding(horizontal = 7.dp, vertical = 3.dp)
                                            )
                                        }
                                    }
                                }
                            }
                        }
                    }

                    if (display.errCode.isNotBlank()) {
                        Surface(
                            color = MassColors.ErrorBg,
                            shape = RoundedCornerShape(8.dp),
                            border = BorderStroke(1.dp, MassColors.Danger.copy(alpha = 0.35f)),
                            modifier = Modifier.fillMaxWidth()
                        ) {
                            SelectionContainer {
                                Text(
                                    text = if (display.errDetail.isNotBlank()) {
                                        "${display.errCode}：${display.errDetail}"
                                    } else {
                                        display.errCode
                                    },
                                    color = MassColors.Danger,
                                    fontSize = MassType.SubBody,
                                    lineHeight = MassType.SubBodyLineHeight,
                                    modifier = Modifier.padding(horizontal = 10.dp, vertical = 8.dp)
                                )
                            }
                        }
                    }

                    if (display.summary.isNotBlank()) {
                        Column(verticalArrangement = Arrangement.spacedBy(4.dp)) {
                            Text(text = "返回结论", color = MassColors.Subtle, fontSize = MassType.Micro)
                            MassMarkdown(text = display.summary)
                        }
                    } else if (tool.result.isNotBlank() && display.errCode.isBlank()) {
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
                                    text = tool.result.take(12000),
                                    color = MassColors.Text,
                                    fontSize = MassType.Meta,
                                    lineHeight = 20.sp,
                                    fontFamily = FontFamily.Monospace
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
private fun SubagentBadge(
    text: String,
    containerColor: Color,
    contentColor: Color
) {
    Surface(
        color = containerColor,
        shape = RoundedCornerShape(6.dp)
    ) {
        Text(
            text = text,
            color = contentColor,
            fontSize = MassType.Micro,
            fontWeight = FontWeight.Medium,
            maxLines = 1,
            modifier = Modifier.padding(horizontal = 6.dp, vertical = 2.dp)
        )
    }
}
