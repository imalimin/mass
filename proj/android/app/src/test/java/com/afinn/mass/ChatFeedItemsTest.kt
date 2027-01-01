package com.afinn.mass

import org.junit.Assert.assertEquals
import org.junit.Assert.assertTrue
import org.junit.Test

class ChatFeedItemsTest {

    @Test
    fun flattensLongMarkdownReplyIntoTypedReusableItems() {
        val user = ChatMessage(
            id = "m1",
            runId = "r1",
            role = "user",
            sequence = "1",
            content = "总结一下"
        )
        val assistant = ChatMessage(
            id = "m2",
            runId = "r1",
            role = "assistant",
            sequence = "2",
            content = """
                # 标题

                第一段内容。

                - 列表项 A
                - 列表项 B

                ```kotlin
                println("ok")
                ```
            """.trimIndent()
        )
        val turn = ConversationTurn(key = "r1", runId = "r1", user = user, assistant = listOf(assistant))

        val items = buildChatFeedItems(
            turns = listOf(turn),
            runsById = emptyMap(),
            latestRunId = null,
            liveState = null,
            episodesByRunId = emptyMap(),
            expandedProcessKeys = emptySet()
        )

        val types = items.map { it.contentType }
        assertEquals(
            listOf(
                "user_msg",
                "asst_header",
                "md_heading",
                "md_paragraph",
                "md_list",
                "md_list",
                "md_code"
            ),
            types
        )
        assertEquals(items.size, items.map { it.key }.toSet().size)
        assertEquals(0, items.first().topPaddingDp)
        assertEquals(16, items[1].topPaddingDp)
    }

    @Test
    fun collapsedProcessHidesIntermediateStepsUntilExpanded() {
        val step1 = ChatMessage(
            id = "s1",
            runId = "r1",
            role = "assistant",
            sequence = "2",
            content = "先查一下工具",
            tools = listOf(ToolCallState(id = "t1", name = "run_command", status = "completed"))
        )
        val finalMsg = ChatMessage(
            id = "s2",
            runId = "r1",
            role = "assistant",
            sequence = "3",
            content = "最终结论"
        )
        val run = RunSummary(
            id = "r1",
            status = "succeeded",
            error = "",
            cancelRequested = false,
            createdAt = "2026-12-31T16:00:00Z"
        )
        val turn = ConversationTurn(key = "r1", runId = "r1", user = null, assistant = listOf(step1, finalMsg))

        val collapsed = buildChatFeedItems(
            turns = listOf(turn),
            runsById = mapOf("r1" to run),
            latestRunId = "r1",
            liveState = null,
            episodesByRunId = emptyMap(),
            expandedProcessKeys = emptySet()
        )
        val toggle = collapsed.filterIsInstance<ChatFeedItem.ProcessToggle>().single()
        assertEquals(listOf("asst_header", "process_toggle", "md_paragraph"), collapsed.map { it.contentType })

        val expanded = buildChatFeedItems(
            turns = listOf(turn),
            runsById = mapOf("r1" to run),
            latestRunId = "r1",
            liveState = null,
            episodesByRunId = emptyMap(),
            expandedProcessKeys = setOf(toggle.processKey)
        )
        assertTrue(expanded.any { it.contentType == "asst_tools" })
        assertEquals(5, expanded.size)
    }

    @Test
    fun parseMarkdownBlocksCachedReturnsEquivalentBlocks() {
        val md = "## 概要\n\n正文内容\n\n> 引用"
        val first = parseMarkdownBlocksCached(md)
        val second = parseMarkdownBlocksCached(md)
        assertTrue(first === second)
        assertEquals(3, first.size)
    }
}
