package com.afinn.mass

import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNotNull
import org.junit.Assert.assertTrue
import org.junit.Test

class MassSyncUnitTest {
    @Test
    fun imageMediaTypeResolutionMatchesServerRules() {
        assertEquals("image/jpeg", resolveImageMediaType("image/jpg", "photo.bin"))
        assertEquals("image/jpeg", resolveImageMediaType("IMAGE/JPEG; charset=utf-8", "a.dat"))
        assertEquals("image/png", resolveImageMediaType("application/octet-stream", "shot.PNG"))
        assertEquals("image/webp", resolveImageMediaType(null, "diagram.webp"))
        assertEquals("image/gif", resolveImageMediaType("", "anim.gif"))
        assertEquals("", resolveImageMediaType("application/pdf", "spec.pdf"))
        assertEquals("", resolveImageMediaType("image/svg+xml", "icon.svg"))

        assertTrue(isSupportedImageMediaType("image/png"))
        assertTrue(isSupportedImageMediaType("image/jpg"))
        assertFalse(isSupportedImageMediaType("text/plain"))
        assertFalse(isSupportedImageMediaType("image/bmp"))
    }

    @Test
    fun askUserQuestionValidationAndAnswerBuilding() {
        val q1 = InteractionQuestion(
            id = "q1",
            header = "目标环境",
            prompt = "选择部署环境",
            type = "single_select",
            options = listOf(InteractionOption("Staging", "预发环境"), InteractionOption("Prod", "生产环境")),
            allowCustom = true,
            required = true
        )
        val q2 = InteractionQuestion(
            id = "q2",
            header = "备注",
            prompt = "补充说明",
            type = "text",
            required = false
        )

        assertFalse(isInteractionQuestionAnswered(q1, QuestionDraftAnswer()))
        assertTrue(isInteractionQuestionAnswered(q1, QuestionDraftAnswer(selected = listOf("Staging"))))
        assertTrue(isInteractionQuestionAnswered(q1, QuestionDraftAnswer(customText = "Dev")))
        assertFalse(isInteractionQuestionAnswered(q2, QuestionDraftAnswer(text = "   ")))
        assertTrue(isInteractionQuestionAnswered(q2, QuestionDraftAnswer(text = "先灰度发布")))

        val items = buildInteractionAnswerItems(
            listOf(q1, q2),
            mapOf(
                "q1" to QuestionDraftAnswer(selected = listOf("Prod")),
                "q2" to QuestionDraftAnswer(text = "  立即执行  ")
            )
        )
        assertEquals(2, items.size)
        assertEquals(listOf("Prod"), items[0].selected)
        assertEquals("立即执行", items[1].text)
    }

    @Test
    fun askUserCountdownFormattingHandlesRfc3339Timestamps() {
        val base = parseIsoTimestampMillis("2026-12-06T10:00:00Z")
        assertNotNull(base)
        val now = base!!
        assertEquals("即将自动继续", formatInteractionRemaining("2026-12-06T09:59:55Z", now))
        assertEquals("45s 后自动继续", formatInteractionRemaining("2026-12-06T10:00:45Z", now))
        assertEquals("12m 后自动继续", formatInteractionRemaining("2026-12-06T10:12:30.123456Z", now))
        assertEquals("2h 15m 后自动继续", formatInteractionRemaining("2026-12-06T12:15:00Z", now))
        assertEquals("2h 后自动继续", formatInteractionRemaining("2026-12-06T12:00:00Z", now))
    }

    @Test
    fun subagentFormattingAndLiveDisplayData() {
        assertEquals("1.5K tokens", formatCompactTokens(RuntimeUsage(inputTokens = 1000, outputTokens = 500)))
        assertEquals("420 tokens", formatCompactTokens(RuntimeUsage(inputTokens = 300, outputTokens = 120)))
        assertEquals("", formatCompactTokens(RuntimeUsage(inputTokens = 0, outputTokens = 0)))
        assertEquals("2.4s", formatDurationMs(2400L))
        assertEquals("850ms", formatDurationMs(850L))

        val tool = ToolCallState(id = "call-1", name = "run_subagent", status = "running")
        val live = SubagentState(
            subagentId = "sub_01",
            parentCallId = "call-1",
            agentAlias = "coder",
            resumedFrom = "sub_00",
            role = "后端工程师",
            mode = "workspace",
            status = "running",
            stepsCompleted = 3,
            activeTool = "edit_file",
            usage = RuntimeUsage(inputTokens = 1200, outputTokens = 300),
            durationMs = 4500L
        )
        val display = parseSubagentDisplayData(tool, live)
        assertTrue(display.isRunning)
        assertEquals("后端工程师", display.role)
        assertEquals("coder", display.agentAlias)
        assertEquals("sub_00", display.resumedFrom)
        assertEquals("workspace", display.mode)
        assertEquals("运行中 · 第 3 步 · edit_file", display.statusText)
        assertEquals("运行中 · 第 3 步 · edit_file · 4.5s · 1.5K tokens", display.metaLine)
    }

    @Test
    fun assistantTurnCollapsesProcessStepsWhenRunSucceeded() {
        val m1 = ChatMessage(
            id = "m1",
            runId = "r1",
            role = "assistant",
            sequence = "1",
            content = "我先查一下代码",
            sourceEventId = "ev1",
            tools = listOf(ToolCallState(id = "t1", name = "run_subagent", status = "completed"))
        )
        val m2 = ChatMessage(
            id = "m2",
            runId = "r1",
            role = "assistant",
            sequence = "2",
            content = "全部完成！",
            sourceEventId = "ev2"
        )
        val run = RunSummary(
            id = "r1",
            status = "succeeded",
            error = "",
            cancelRequested = false,
            createdAt = "2026-12-06T10:00:00Z",
            finalResponseEventId = "ev2"
        )

        val model = buildAssistantTurn(listOf(m1, m2), liveState = null, run = run, isLatest = true)
        assertTrue(model.collapseProcess)
        assertEquals("m2", model.finalStep?.id)
        assertEquals(1, model.processSteps.size)
        assertEquals(1, model.reasoningCount)
        assertEquals(1, model.toolCount)
        assertEquals("思考与工具过程 · 1 段思考 · 1 次工具调用", processSummaryLabel(model.reasoningCount, model.toolCount))
    }
}
