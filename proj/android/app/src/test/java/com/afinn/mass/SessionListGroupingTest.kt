package com.afinn.mass

import org.junit.Assert.assertEquals
import org.junit.Assert.assertNotNull
import org.junit.Assert.assertNull
import org.junit.Test
import java.util.TimeZone

class SessionListGroupingTest {

    private val tzShanghai = TimeZone.getTimeZone("GMT+08:00")

    private fun sampleSession(id: String, updatedAt: String, kind: String = "standard") = SessionSummary(
        id = id,
        spaceId = "sp1",
        title = "Title $id",
        definitionId = "ag1",
        agentName = "Agent",
        versionLabel = "",
        draftRevision = 0L,
        workspaceError = "",
        lastSequence = "",
        createdAt = updatedAt,
        updatedAt = updatedAt,
        hide = false,
        kind = kind
    )

    @Test
    fun parsesIsoUtcAndOffsetTimestamps() {
        val utc = parseIsoTimestampMillis("2026-12-17T14:18:00Z", tzShanghai)
        val frac = parseIsoTimestampMillis("2026-12-17T14:18:00.123456Z", tzShanghai)
        val offset = parseIsoTimestampMillis("2026-12-17T22:18:00+08:00", tzShanghai)
        assertNotNull(utc)
        assertEquals(utc, offset)
        assertEquals(utc!! + 123L, frac)
        assertNull(parseIsoTimestampMillis("not-a-timestamp", tzShanghai))
    }

    @Test
    fun groupsSessionsIntoTodayYesterdayAndEarlierInLocalZone() {
        // Now: 2026-12-17 22:30:00 +08:00
        val nowMs = parseIsoTimestampMillis("2026-12-17T22:30:00+08:00", tzShanghai)!!

        val s1 = sampleSession("s1", "2026-12-17T14:18:00Z") // 22:18 +08 -> Today
        val s2 = sampleSession("s2", "2026-12-16T16:05:00Z") // 2026-12-17 00:05 +08 -> Today
        val s3 = sampleSession("s3", "2026-12-16T15:55:00Z") // 2026-12-16 23:55 +08 -> Yesterday
        val s4 = sampleSession("s4", "2026-12-14T11:20:00Z") // 2026-12-14 19:20 +08 -> Earlier
        val s5 = sampleSession("s5", "2025-11-05T03:00:00Z") // 2025-11-05 11:00 +08 -> Earlier (prev year)

        val sections = groupSessionsByTime(listOf(s1, s2, s3, s4, s5), nowMillis = nowMs, timeZone = tzShanghai)
        assertEquals(3, sections.size)

        assertEquals(SessionTimeBucket.TODAY, sections[0].bucket)
        assertEquals(listOf("s1", "s2"), sections[0].items.map { it.id })

        assertEquals(SessionTimeBucket.YESTERDAY, sections[1].bucket)
        assertEquals(listOf("s3"), sections[1].items.map { it.id })

        assertEquals(SessionTimeBucket.EARLIER, sections[2].bucket)
        assertEquals(listOf("s4", "s5"), sections[2].items.map { it.id })

        assertEquals("22:18", formatSessionRowTime(s1.effectiveUpdatedAt, SessionTimeBucket.TODAY, nowMs, tzShanghai))
        assertEquals("00:05", formatSessionRowTime(s2.effectiveUpdatedAt, SessionTimeBucket.TODAY, nowMs, tzShanghai))
        assertEquals("23:55", formatSessionRowTime(s3.effectiveUpdatedAt, SessionTimeBucket.YESTERDAY, nowMs, tzShanghai))
        assertEquals("12-14", formatSessionRowTime(s4.effectiveUpdatedAt, SessionTimeBucket.EARLIER, nowMs, tzShanghai))
        assertEquals("2025-11-05", formatSessionRowTime(s5.effectiveUpdatedAt, SessionTimeBucket.EARLIER, nowMs, tzShanghai))
    }

    @Test
    fun omitsEmptySectionsAndFallsBackGracefullyOnMalformedTimestamp() {
        val nowMs = parseIsoTimestampMillis("2026-12-17T22:30:00+08:00", tzShanghai)!!
        val bad = sampleSession("bad", "invalid-date")
        val sections = groupSessionsByTime(listOf(bad), nowMillis = nowMs, timeZone = tzShanghai)
        assertEquals(1, sections.size)
        assertEquals(SessionTimeBucket.EARLIER, sections[0].bucket)
        assertEquals("invalid-date", formatSessionRowTime(bad.effectiveUpdatedAt, SessionTimeBucket.EARLIER, nowMs, tzShanghai))
    }

    @Test
    fun pinsCompanionPrimarySessionsToTopPersonalAssistantSection() {
        val nowMs = parseIsoTimestampMillis("2026-12-17T22:30:00+08:00", tzShanghai)!!
        val todayStd = sampleSession("std_today", "2026-12-17T14:18:00Z")
        val oldCompanion = sampleSession("comp_old", "2026-12-10T03:00:00Z", kind = "companion_primary")
        val todayCompanion = sampleSession("comp_today", "2026-12-17T13:00:00Z", kind = "companion_primary")

        val sections = groupSessionsByTime(
            listOf(todayStd, oldCompanion, todayCompanion),
            nowMillis = nowMs,
            timeZone = tzShanghai
        )
        assertEquals(2, sections.size)
        assertEquals(SessionTimeBucket.COMPANION, sections[0].bucket)
        assertEquals("", sections[0].bucket.label)
        assertEquals(listOf("comp_old", "comp_today"), sections[0].items.map { it.id })
        assertEquals(SessionTimeBucket.TODAY, sections[1].bucket)
        assertEquals(listOf("std_today"), sections[1].items.map { it.id })

        assertEquals("12-10", formatSessionRowTime(oldCompanion.effectiveUpdatedAt, SessionTimeBucket.COMPANION, nowMs, tzShanghai))
        assertEquals("21:00", formatSessionRowTime(todayCompanion.effectiveUpdatedAt, SessionTimeBucket.COMPANION, nowMs, tzShanghai))
    }
}
