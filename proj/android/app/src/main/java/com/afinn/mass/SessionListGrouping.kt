package com.afinn.mass

import java.util.Calendar
import java.util.Locale
import java.util.TimeZone

internal enum class SessionTimeBucket(val label: String) {
    COMPANION(""),
    TODAY("今天"),
    YESTERDAY("昨天"),
    EARLIER("更早")
}

internal data class SessionSection(
    val bucket: SessionTimeBucket,
    val items: List<SessionSummary>
)

private val ISO_TIMESTAMP_REGEX = Regex(
    """^(\d{4})-(\d{2})-(\d{2})[T ](\d{2}):(\d{2})(?::(\d{2}))?(?:\.(\d+))?(Z|[+-]\d{2}:?\d{2})?$"""
)

internal fun parseIsoTimestampMillis(
    iso: String,
    defaultTimeZone: TimeZone = TimeZone.getDefault()
): Long? {
    val trimmed = iso.trim()
    if (trimmed.isEmpty()) return null
    val match = ISO_TIMESTAMP_REGEX.matchEntire(trimmed) ?: return null

    val year = match.groupValues[1].toIntOrNull() ?: return null
    val month = match.groupValues[2].toIntOrNull() ?: return null
    val day = match.groupValues[3].toIntOrNull() ?: return null
    val hour = match.groupValues[4].toIntOrNull() ?: return null
    val minute = match.groupValues[5].toIntOrNull() ?: return null
    val second = match.groupValues[6].toIntOrNull() ?: 0
    val fracRaw = match.groupValues[7]
    val millis = if (fracRaw.isEmpty()) 0 else fracRaw.padEnd(3, '0').take(3).toIntOrNull() ?: 0
    val tzRaw = match.groupValues[8]

    val tz: TimeZone = when {
        tzRaw.isEmpty() -> defaultTimeZone
        tzRaw == "Z" -> TimeZone.getTimeZone("UTC")
        else -> {
            val normalized = if (tzRaw.length == 5) {
                tzRaw.substring(0, 3) + ":" + tzRaw.substring(3)
            } else {
                tzRaw
            }
            TimeZone.getTimeZone("GMT$normalized")
        }
    }

    val cal = Calendar.getInstance(tz).apply {
        isLenient = false
        clear()
        set(year, month - 1, day, hour, minute, second)
        set(Calendar.MILLISECOND, millis)
    }
    return runCatching { cal.timeInMillis }.getOrNull()
}

internal fun classifySessionTimeBucket(
    timestampMillis: Long?,
    nowMillis: Long = System.currentTimeMillis(),
    timeZone: TimeZone = TimeZone.getDefault()
): SessionTimeBucket {
    if (timestampMillis == null) return SessionTimeBucket.EARLIER
    val startOfToday = Calendar.getInstance(timeZone).apply {
        timeInMillis = nowMillis
        set(Calendar.HOUR_OF_DAY, 0)
        set(Calendar.MINUTE, 0)
        set(Calendar.SECOND, 0)
        set(Calendar.MILLISECOND, 0)
    }
    if (timestampMillis >= startOfToday.timeInMillis) {
        return SessionTimeBucket.TODAY
    }
    startOfToday.add(Calendar.DAY_OF_YEAR, -1)
    if (timestampMillis >= startOfToday.timeInMillis) {
        return SessionTimeBucket.YESTERDAY
    }
    return SessionTimeBucket.EARLIER
}

internal fun groupSessionsByTime(
    sessions: List<SessionSummary>,
    nowMillis: Long = System.currentTimeMillis(),
    timeZone: TimeZone = TimeZone.getDefault()
): List<SessionSection> {
    if (sessions.isEmpty()) return emptyList()
    val grouped = LinkedHashMap<SessionTimeBucket, MutableList<SessionSummary>>(SessionTimeBucket.entries.size)
    for (bucket in SessionTimeBucket.entries) {
        grouped[bucket] = mutableListOf()
    }
    for (session in sessions) {
        val bucket = if (session.isCompanionPrimary) {
            SessionTimeBucket.COMPANION
        } else {
            val ts = parseIsoTimestampMillis(session.effectiveUpdatedAt, timeZone)
            classifySessionTimeBucket(ts, nowMillis, timeZone)
        }
        grouped.getValue(bucket).add(session)
    }
    return SessionTimeBucket.entries.mapNotNull { bucket ->
        val items = grouped.getValue(bucket)
        if (items.isEmpty()) null else SessionSection(bucket, items)
    }
}

internal fun formatSessionRowTime(
    iso: String,
    bucket: SessionTimeBucket,
    nowMillis: Long = System.currentTimeMillis(),
    timeZone: TimeZone = TimeZone.getDefault()
): String {
    val ts = parseIsoTimestampMillis(iso, timeZone) ?: return formatTimestamp(iso)
    val effectiveBucket = if (bucket == SessionTimeBucket.COMPANION) {
        classifySessionTimeBucket(ts, nowMillis, timeZone)
    } else {
        bucket
    }
    val target = Calendar.getInstance(timeZone).apply { timeInMillis = ts }
    val now = Calendar.getInstance(timeZone).apply { timeInMillis = nowMillis }

    return when (effectiveBucket) {
        SessionTimeBucket.TODAY, SessionTimeBucket.YESTERDAY -> {
            String.format(
                Locale.US,
                "%02d:%02d",
                target.get(Calendar.HOUR_OF_DAY),
                target.get(Calendar.MINUTE)
            )
        }
        SessionTimeBucket.COMPANION, SessionTimeBucket.EARLIER -> {
            val month = target.get(Calendar.MONTH) + 1
            val day = target.get(Calendar.DAY_OF_MONTH)
            if (target.get(Calendar.YEAR) == now.get(Calendar.YEAR)) {
                String.format(Locale.US, "%02d-%02d", month, day)
            } else {
                String.format(Locale.US, "%04d-%02d-%02d", target.get(Calendar.YEAR), month, day)
            }
        }
    }
}
