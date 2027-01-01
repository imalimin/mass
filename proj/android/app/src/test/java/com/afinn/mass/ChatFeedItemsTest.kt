package com.afinn.mass

import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNotNull
import org.junit.Assert.assertTrue
import org.junit.Test

class ChatFeedItemsTest {

    @Test
    fun flattensLongMarkdownReplyIntoTypedReusableItemsWithFirstLineIcon() {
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
            episodesByRunId = emptyMap()
        )

        val types = items.map { it.contentType }
        assertEquals(
            listOf(
                "user_msg",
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

        val firstBlock = items[1] as ChatFeedItem.AssistantMarkdownBlock
        val secondBlock = items[2] as ChatFeedItem.AssistantMarkdownBlock
        assertTrue(firstBlock.showAssistantIcon)
        assertFalse(secondBlock.showAssistantIcon)
    }

    @Test
    fun collapsedProcessExposesSheetDataWithoutInlineExpansion() {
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

        val snapshot = buildChatFeedSnapshot(
            turns = listOf(turn),
            runsById = mapOf("r1" to run),
            latestRunId = "r1",
            liveState = null,
            episodesByRunId = emptyMap()
        )
        assertEquals(listOf("process_toggle", "md_paragraph"), snapshot.items.map { it.contentType })

        val toggle = snapshot.items.filterIsInstance<ChatFeedItem.ProcessToggle>().single()
        assertTrue(toggle.showAssistantIcon)
        val finalBlock = snapshot.items[1] as ChatFeedItem.AssistantMarkdownBlock
        assertFalse(finalBlock.showAssistantIcon)

        val sheetData = snapshot.processByKey[toggle.processKey]
        assertNotNull(sheetData)
        assertEquals(1, sheetData!!.reasoningCount)
        assertEquals(1, sheetData.toolCount)
        assertEquals(1, sheetData.processSteps.size)
        assertEquals("run_command", sheetData.processSteps.single().tools.single().name)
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
