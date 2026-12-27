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
    fun clientImagePreDownscaleHelpersMatch16MPCap() {
        // <= 3 MiB never triggers client downscale even above 16MP.
        assertFalse(shouldClientDownscaleImage(3L * 1024L * 1024L, 8160, 6120))
        // > 3 MiB and <= 16MP is left to server's streaming box-downscaler.
        assertFalse(shouldClientDownscaleImage(5L * 1024L * 1024L, 4000, 3000))
        // > 3 MiB and > 16MP (e.g. 50MP camera photo) triggers client pre-downscale.
        assertTrue(shouldClientDownscaleImage(8L * 1024L * 1024L, 8160, 6120))

        // 50MP landscape photo fits within 4K tier (3840x2160) -> 2880x2160, sampleSize=2 (4080x3060 <= 16MP).
        assertEquals(2880 to 2160, fitImageWithinTier(8160, 6120, 3840, 2160))
        assertEquals(2, computeUploadSampleSize(8160, 6120, 2880, 2160))

        // Portrait 50MP photo swaps tier bounds (2160x3840) -> 2160x2880.
        assertEquals(2160 to 2880, fitImageWithinTier(6120, 8160, 3840, 2160))

        // Ultra-tall 24MP screenshot (1200x20000) fits to 230x3840, sampleSize=4 keeps decoded pixels well below 16MP.
        val (tw, th) = fitImageWithinTier(1200, 20000, 3840, 2160)
        assertEquals(230 to 3840, tw to th)
        assertEquals(4, computeUploadSampleSize(1200, 20000, tw, th))

        assertEquals("photo.jpg", replaceExtensionWithJpg("photo.PNG"))
        assertEquals("camera.jpg", replaceExtensionWithJpg("camera"))
        assertEquals("image.jpg", replaceExtensionWithJpg("  "))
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

    @Test
    fun companionEpisodeSettlementDetectionAndLabels() {
        val epRunning = EpisodeSummary(
            sessionId = "ep_sess_1",
            parentSessionId = "primary_1",
            runId = "ep_run_1",
            title = "后台编译任务",
            status = "running"
        )
        assertTrue(epRunning.isActive)
        assertEquals("运行中", episodeStatusLabel(epRunning.status))
        assertEquals("已完成", episodeStatusLabel("succeeded"))
        assertEquals("等待回复", episodeStatusLabel("waiting_input"))

        val (sig1, settled1) = detectNewlySettledEpisodes("", listOf(epRunning))
        assertFalse(settled1)
        assertEquals("ep_run_1:running", sig1)

        val (sig2, settled2) = detectNewlySettledEpisodes(sig1, listOf(epRunning))
        assertFalse(settled2)
        assertEquals(sig1, sig2)

        val epDone = epRunning.copy(status = "succeeded")
        assertFalse(epDone.isActive)
        val (sig3, settled3) = detectNewlySettledEpisodes(sig2, listOf(epDone))
        assertTrue(settled3)
        assertEquals("ep_run_1:succeeded", sig3)

        val (_, settledAgain) = detectNewlySettledEpisodes(sig3, listOf(epDone))
        assertFalse(settledAgain)
    }
}
