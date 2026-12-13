package com.afinn.mass

import org.junit.Assert.assertEquals
import org.junit.Test

class SessionSummarySortTest {
    private fun session(
        id: String,
        createdAt: String,
        updatedAt: String = ""
    ) = SessionSummary(
        id = id,
        spaceId = "space1",
        title = id,
        definitionId = "agent1",
        agentName = "Agent",
        versionLabel = "",
        draftRevision = 0L,
        workspaceError = "",
        lastSequence = "0",
        createdAt = createdAt,
        updatedAt = updatedAt,
        hide = false
    )

    @Test
    fun sortsByUpdatedAtDescWithFractionalSecondsAndFallback() {
        val olderCreatedRecentlyUpdated = session(
            id = "sess_old",
            createdAt = "2026-12-10T08:00:00Z",
            updatedAt = "2026-12-13T10:00:00.5Z"
        )
        val exactSecond = session(
            id = "sess_exact",
            createdAt = "2026-12-12T08:00:00Z",
            updatedAt = "2026-12-13T10:00:00Z"
        )
        val fallbackToCreated = session(
            id = "sess_fallback",
            createdAt = "2026-12-13T10:00:00.250000Z",
            updatedAt = ""
        )
        val tieBreakLowerId = session(
            id = "sess_a",
            createdAt = "2026-12-13T09:00:00Z",
            updatedAt = "2026-12-13T10:00:00Z"
        )
        val tieBreakHigherId = session(
            id = "sess_z",
            createdAt = "2026-12-13T09:00:00Z",
            updatedAt = "2026-12-13T10:00:00Z"
        )

        val sorted = listOf(
            exactSecond,
            tieBreakLowerId,
            fallbackToCreated,
            olderCreatedRecentlyUpdated,
            tieBreakHigherId
        ).sortedWith(SessionSummary.BY_UPDATED_DESC)

        assertEquals(
            listOf("sess_old", "sess_fallback", "sess_z", "sess_exact", "sess_a"),
            sorted.map { it.id }
        )
    }
}
