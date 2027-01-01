package com.afinn.mass

import java.text.SimpleDateFormat
import java.util.Date
import java.util.Locale
import java.util.TimeZone
import kotlin.math.max
import kotlin.math.roundToInt

internal enum class PlanVisualState {
    ENABLED,
    RUNNING,
    WAITING,
    TRIPPED,
    COMPLETED,
    DISABLED
}

internal data class PlanItemVisualState(
    val state: PlanVisualState,
    val label: String
)

internal data class PartitionedCompanionPlans(
    val activeSchedules: List<CompanionSchedule>,
    val expiredSchedules: List<CompanionSchedule>,
    val activeWatchers: List<CompanionWatcher>,
    val expiredWatchers: List<CompanionWatcher>,
    val activeWebhooks: List<CompanionWebhook>,
    val expiredWebhooks: List<CompanionWebhook>
) {
    val expiredCount: Int
        get() = expiredSchedules.size + expiredWatchers.size + expiredWebhooks.size
}

internal fun isScheduleTripped(item: CompanionSchedule): Boolean =
    item.lastStatus == "circuit_tripped" || item.consecutiveFailures >= 3

internal fun isScheduleExpired(item: CompanionSchedule): Boolean {
    if (item.enabled) return false
    if (item.kind == "once") return true
    return isScheduleTripped(item) || item.lastStatus == "permission_revoked"
}

internal fun getScheduleState(item: CompanionSchedule): PlanItemVisualState {
    if (isScheduleTripped(item)) return PlanItemVisualState(PlanVisualState.TRIPPED, "已熔断")
    if (item.lastStatus == "permission_revoked") return PlanItemVisualState(PlanVisualState.TRIPPED, "权限失效")
    if (item.enabled) return PlanItemVisualState(PlanVisualState.ENABLED, "启用中")
    if (item.kind == "once") {
        if (item.lastStatus == "cancelled") return PlanItemVisualState(PlanVisualState.DISABLED, "已取消")
        return PlanItemVisualState(PlanVisualState.COMPLETED, "已完成")
    }
    return PlanItemVisualState(PlanVisualState.DISABLED, "已暂停")
}

internal fun isWatcherExpired(item: CompanionWatcher): Boolean = !item.enabled

internal fun getWatcherState(item: CompanionWatcher): PlanItemVisualState {
    if (item.enabled) return PlanItemVisualState(PlanVisualState.ENABLED, "监控中")
    if (item.consecutiveErrors >= 3) return PlanItemVisualState(PlanVisualState.TRIPPED, "已熔断")
    return PlanItemVisualState(PlanVisualState.DISABLED, "已失效")
}

internal fun isWebhookExpired(item: CompanionWebhook): Boolean = !item.enabled

internal fun getWebhookState(item: CompanionWebhook): PlanItemVisualState {
    if (item.enabled) return PlanItemVisualState(PlanVisualState.ENABLED, "启用中")
    return PlanItemVisualState(PlanVisualState.DISABLED, "已失效")
}

internal fun getEpisodeVisualState(status: String): PlanVisualState = when (status) {
    "succeeded" -> PlanVisualState.ENABLED
    "running", "queued" -> PlanVisualState.RUNNING
    "waiting_input" -> PlanVisualState.WAITING
    "failed" -> PlanVisualState.TRIPPED
    else -> PlanVisualState.COMPLETED
}

internal fun partitionCompanionPlans(
    schedules: List<CompanionSchedule>,
    watchers: List<CompanionWatcher>,
    webhooks: List<CompanionWebhook>
): PartitionedCompanionPlans {
    val activeSchedules = mutableListOf<CompanionSchedule>()
    val expiredSchedules = mutableListOf<CompanionSchedule>()
    for (item in schedules) {
        if (isScheduleExpired(item)) expiredSchedules.add(item) else activeSchedules.add(item)
    }

    val activeWatchers = mutableListOf<CompanionWatcher>()
    val expiredWatchers = mutableListOf<CompanionWatcher>()
    for (item in watchers) {
        if (isWatcherExpired(item)) expiredWatchers.add(item) else activeWatchers.add(item)
    }

    val activeWebhooks = mutableListOf<CompanionWebhook>()
    val expiredWebhooks = mutableListOf<CompanionWebhook>()
    for (item in webhooks) {
        if (isWebhookExpired(item)) expiredWebhooks.add(item) else activeWebhooks.add(item)
    }

    return PartitionedCompanionPlans(
        activeSchedules = activeSchedules,
        expiredSchedules = expiredSchedules,
        activeWatchers = activeWatchers,
        expiredWatchers = expiredWatchers,
        activeWebhooks = activeWebhooks,
        expiredWebhooks = expiredWebhooks
    )
}

internal fun episodeDispositionLabel(disposition: String): String = when (disposition) {
    "delivered" -> "已推送主会话"
    "digest" -> "已攒入简报"
    "silent" -> "静默巡检"
    else -> disposition
}

internal fun scheduleKindLabel(kind: String): String = when (kind) {
    "once" -> "一次性"
    "cron" -> "定时"
    "consolidation" -> "夜间整固"
    else -> kind
}

internal fun scheduleLastStatusLabel(status: String): String = when (status) {
    "succeeded" -> "成功"
    "failed" -> "失败"
    "running" -> "执行中"
    "circuit_tripped" -> "已熔断"
    "skipped_overlap" -> "上次未结束跳过"
    "skipped_paused" -> "暂停跳过"
    "skipped_budget_runs" -> "次数预算达上限"
    "skipped_budget_tokens" -> "Token预算达上限"
    "skipped_idle" -> "无新对话跳过"
    "permission_revoked" -> "权限已撤销"
    else -> status
}

internal fun formatCompactTokens(n: Long): String = when {
    n >= 1_000_000L -> String.format(Locale.US, "%.1fM", n / 1_000_000.0)
    n >= 1_000L -> String.format(Locale.US, "%.1fK", n / 1_000.0)
    else -> n.toString()
}

internal fun formatKnowledgeBytes(size: Long): String {
    if (size < 1024L) return "$size B"
    return String.format(Locale.US, "%.1f KB", size / 1024.0)
}

internal fun formatWatcherCondition(w: CompanionWatcher): String {
    val op = w.config.operator
    val pathPrefix = if (w.config.extractPath.isNotBlank()) "${w.config.extractPath} " else ""
    val threshold = w.config.threshold
    if (threshold != null) {
        val formatted = if (threshold % 1.0 == 0.0) threshold.toLong().toString() else threshold.toString()
        return "$pathPrefix$op $formatted"
    }
    if (w.config.targetValue.isNotBlank()) {
        return "$pathPrefix$op ${w.config.targetValue}"
    }
    return "$pathPrefix$op".trim()
}

internal fun parseIsoEpochMillis(iso: String): Long? {
    val trimmed = iso.trim()
    if (trimmed.isEmpty()) return null
    val tzStart = when {
        trimmed.endsWith("Z", ignoreCase = true) -> trimmed.length - 1
        else -> {
            val plusIdx = trimmed.lastIndexOf('+')
            val minusIdx = trimmed.lastIndexOf('-')
            val offsetIdx = max(plusIdx, minusIdx)
            if (offsetIdx >= 19) offsetIdx else -1
        }
    }
    val dateTimePart = if (tzStart > 0) trimmed.substring(0, tzStart) else trimmed
    val tzPart = if (tzStart > 0) trimmed.substring(tzStart) else "Z"
    val dotIdx = dateTimePart.indexOf('.')
    val base = if (dotIdx >= 19) dateTimePart.substring(0, dotIdx) else dateTimePart
    val millis = if (dotIdx >= 19) {
        val frac = dateTimePart.substring(dotIdx + 1).takeWhile { it.isDigit() }
        frac.padEnd(3, '0').take(3).toLongOrNull() ?: 0L
    } else {
        0L
    }
    val tz = if (tzPart.equals("Z", ignoreCase = true)) {
        TimeZone.getTimeZone("UTC")
    } else {
        TimeZone.getTimeZone("GMT$tzPart")
    }
    return runCatching {
        val sdf = SimpleDateFormat("yyyy-MM-dd'T'HH:mm:ss", Locale.US).apply {
            isLenient = false
            timeZone = tz
        }
        val parsed = sdf.parse(base) ?: return@runCatching null
        parsed.time + millis
    }.getOrNull()
}

internal fun formatShortDateTime(iso: String, targetZone: TimeZone = TimeZone.getDefault()): String {
    if (iso.isBlank()) return "—"
    val epochMs = parseIsoEpochMillis(iso) ?: return iso
    val sdf = SimpleDateFormat("MM/dd HH:mm", Locale.CHINA).apply {
        timeZone = targetZone
    }
    return sdf.format(Date(epochMs))
}

internal fun formatEpisodeDuration(startedAt: String, finishedAt: String): String {
    val startMs = parseIsoEpochMillis(startedAt) ?: return ""
    val endMs = parseIsoEpochMillis(finishedAt) ?: return ""
    if (endMs < startMs) return ""
    val totalSec = max(1, ((endMs - startMs) / 1000.0).roundToInt())
    if (totalSec < 60) return "${totalSec}s"
    val min = totalSec / 60
    val sec = totalSec % 60
    if (min < 60) return if (sec > 0) "${min}m${sec}s" else "${min}m"
    val hr = min / 60
    val remMin = min % 60
    return if (remMin > 0) "${hr}h${remMin}m" else "${hr}h"
}
