package com.afinn.mass

import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertTrue
import org.junit.Test
import java.util.TimeZone

class CompanionPlanLogicTest {

    @Test
    fun partitionCompanionPlansSeparatesActiveAndExpiredItems() {
        val activeCron = CompanionSchedule(
            id = "s1",
            name = "闲时心跳",
            kind = "cron",
            spec = "0 */2 * * *",
            enabled = true
        )
        val pausedCron = CompanionSchedule(
            id = "s2",
            name = "暂停中的定时",
            kind = "cron",
            spec = "0 9 * * *",
            enabled = false
        )
        val doneOnce = CompanionSchedule(
            id = "s3",
            name = "一次性提醒",
            kind = "once",
            spec = "2026-12-30T10:00:00Z",
            enabled = false,
            lastStatus = "succeeded"
        )
        val trippedCron = CompanionSchedule(
            id = "s4",
            name = "熔断计划",
            kind = "cron",
            spec = "*/10 * * * *",
            enabled = false,
            consecutiveFailures = 3,
            lastStatus = "circuit_tripped"
        )

        val activeWatcher = CompanionWatcher(
            id = "w1",
            name = "价格探针",
            intervalSeconds = 300,
            enabled = true,
            config = CompanionWatcherConfig(
                extractPath = "data.price",
                operator = "lt",
                threshold = 100.5
            )
        )
        val trippedWatcher = CompanionWatcher(
            id = "w2",
            name = "失效探针",
            intervalSeconds = 300,
            enabled = false,
            consecutiveErrors = 5
        )
        val activeWebhook = CompanionWebhook(id = "wh1", name = "GitHub", debounceSeconds = 30, enabled = true)
        val disabledWebhook = CompanionWebhook(id = "wh2", name = "旧回调", debounceSeconds = 30, enabled = false)

        val res = partitionCompanionPlans(
            schedules = listOf(activeCron, pausedCron, doneOnce, trippedCron),
            watchers = listOf(activeWatcher, trippedWatcher),
            webhooks = listOf(activeWebhook, disabledWebhook)
        )

        assertEquals(listOf("s1", "s2"), res.activeSchedules.map { it.id })
        assertEquals(listOf("s3", "s4"), res.expiredSchedules.map { it.id })
        assertEquals(listOf("w1"), res.activeWatchers.map { it.id })
        assertEquals(listOf("w2"), res.expiredWatchers.map { it.id })
        assertEquals(listOf("wh1"), res.activeWebhooks.map { it.id })
        assertEquals(listOf("wh2"), res.expiredWebhooks.map { it.id })
        assertEquals(4, res.expiredCount)

        assertEquals(PlanVisualState.COMPLETED, getScheduleState(doneOnce).state)
        assertEquals("已完成", getScheduleState(doneOnce).label)
        assertEquals(PlanVisualState.TRIPPED, getScheduleState(trippedCron).state)
        assertEquals(PlanVisualState.TRIPPED, getWatcherState(trippedWatcher).state)
        assertEquals("data.price lt 100.5", formatWatcherCondition(activeWatcher))
    }

    @Test
    fun formatHelpersHandleTokensBytesDatesAndDurations() {
        assertEquals("950", formatCompactTokens(950L))
        assertEquals("12.3K", formatCompactTokens(12_340L))
        assertEquals("10.0M", formatCompactTokens(10_000_000L))

        assertEquals("512 B", formatKnowledgeBytes(512L))
        assertEquals("2.5 KB", formatKnowledgeBytes(2560L))

        assertEquals(
            "12/31 16:18",
            formatShortDateTime("2026-12-31T16:18:21.262955Z", TimeZone.getTimeZone("UTC"))
        )
        assertEquals(
            "21s",
            formatEpisodeDuration("2026-12-31T16:18:21.262955Z", "2026-12-31T16:18:42.498411Z")
        )
        assertEquals(
            "6m19s",
            formatEpisodeDuration("2026-12-31T16:13:30.442400Z", "2026-12-31T16:19:49.323788Z")
        )
        assertEquals("", formatEpisodeDuration("", "2026-12-31T16:19:49Z"))
        assertFalse(isWatcherExpired(CompanionWatcher(id = "w", name = "w", enabled = true)))
        assertTrue(isWatcherExpired(CompanionWatcher(id = "w", name = "w", enabled = false)))
    }
}
