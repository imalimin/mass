package com.afinn.mass

import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertTrue
import org.junit.Test

class MessageTurnPaginationTest {
    private fun buildHistory(): List<ChatMessage> {
        val list = mutableListOf<ChatMessage>()
        var seq = 0
        fun add(runId: String, role: String, text: String) {
            seq++
            list.add(
                ChatMessage(
                    id = "m-$seq",
                    runId = runId,
                    role = role,
                    sequence = seq.toString(),
                    content = text
                )
            )
        }
        // 7 turns: r1..r5 (2 msgs each), r6 (1 user + 12 assistant), r7 (1 user + 25 assistant) => 49 msgs total
        for (i in 1..5) {
            add("r$i", "user", "prompt $i")
            add("r$i", "assistant", "answer $i")
        }
        add("r6", "user", "prompt 6")
        repeat(12) { add("r6", "assistant", "r6 step ${it + 1}") }
        add("r7", "user", "prompt 7")
        repeat(25) { add("r7", "assistant", "r7 step ${it + 1}") }
        return list
    }

    @Test
    fun `updated server returns 5 turns in single call`() {
        val all = buildHistory()
        var calls = 0
        val page1 = loadMessageTurns(turnLimit = 5, initialBeforeSequence = "0") { before ->
            calls++
            val beforeNum = before.toLong()
            val eligible = if (beforeNum == 0L) all else all.filter { it.sequence.toLong() < beforeNum }
            val slice = selectTrailingTurns(eligible, 5)
            MessagesPage(slice.items, slice.items.lastOrNull()?.sequence ?: "0", slice.hasOlderInInput)
        }

        assertEquals(1, calls)
        assertTrue(page1.hasMore)
        assertEquals(45, page1.items.size)
        assertEquals("r3", page1.items.first().runId)
        assertEquals("user", page1.items.first().role)
        assertEquals("r7", page1.items.last().runId)
    }

    @Test
    fun `legacy server ignoring turn_limit still assembles 5 complete turns`() {
        val all = buildHistory()
        var calls = 0
        fun legacyFetch(before: String, limit: Int): MessagesPage {
            calls++
            val beforeNum = before.toLong()
            val eligible = if (beforeNum == 0L) all else all.filter { it.sequence.toLong() < beforeNum }
            val items = eligible.takeLast(limit)
            return MessagesPage(items, items.lastOrNull()?.sequence ?: "0", eligible.size > limit)
        }

        val page1 = loadMessageTurns(turnLimit = 5, initialBeforeSequence = "0") { before ->
            legacyFetch(before, limit = 20)
        }
        assertEquals(3, calls)
        assertTrue(page1.hasMore)
        assertEquals(45, page1.items.size)
        assertEquals("r3", page1.items.first().runId)
        assertEquals("user", page1.items.first().role)

        val page2 = loadMessageTurns(turnLimit = 5, initialBeforeSequence = page1.items.first().sequence) { before ->
            legacyFetch(before, limit = 20)
        }
        assertFalse(page2.hasMore)
        assertEquals(4, page2.items.size)
        assertEquals("r1", page2.items.first().runId)
        assertEquals("r2", page2.items.last().runId)
    }

    @Test
    fun `legacy server returning more than 5 turns trims to exact 5 turns with hasMore`() {
        val all = buildHistory()
        val page1 = loadMessageTurns(turnLimit = 5, initialBeforeSequence = "0") {
            MessagesPage(all, all.last().sequence, hasMore = false)
        }
        assertTrue(page1.hasMore)
        assertEquals(45, page1.items.size)
        assertEquals("r3", page1.items.first().runId)
        assertEquals("user", page1.items.first().role)
    }

    @Test
    fun `mergeRefreshedMessages keeps previously loaded older turns when windows overlap`() {
        val all = buildHistory()
        val existing = all.take(49) // r1..r7 already loaded
        val newTurn = listOf(
            ChatMessage(id = "m-50", runId = "r8", role = "user", sequence = "50", content = "prompt 8"),
            ChatMessage(id = "m-51", runId = "r8", role = "assistant", sequence = "51", content = "answer 8")
        )
        val refreshedSlice = selectTrailingTurns(all + newTurn, 5) // r4..r8
        val (merged, hasMore) = mergeRefreshedMessages(
            existing = existing,
            existingHasMore = false,
            refreshed = MessagesPage(refreshedSlice.items, "51", refreshedSlice.hasOlderInInput)
        )
        assertFalse(hasMore)
        assertEquals(51, merged.size)
        assertEquals("r1", merged.first().runId)
        assertEquals("r8", merged.last().runId)
    }
}
