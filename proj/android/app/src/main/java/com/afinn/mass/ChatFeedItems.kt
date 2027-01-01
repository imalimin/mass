package com.afinn.mass

import androidx.compose.runtime.Immutable

@Immutable
internal data class AssistantProcessSheetData(
    val processKey: String,
    val processSteps: List<AssistantStep>,
    val unattached: List<ToolCallState>,
    val subagents: List<SubagentState>,
    val reasoningCount: Int,
    val toolCount: Int
)

@Immutable
internal sealed interface ChatFeedItem {
    val key: String
    val turnKey: String
    val contentType: String
    val topPaddingDp: Int

    @Immutable
    data class UserMessage(
        override val key: String,
        override val turnKey: String,
        override val topPaddingDp: Int,
        val message: ChatMessage
    ) : ChatFeedItem {
        override val contentType: String get() = "user_msg"
    }

    @Immutable
    data class ProcessToggle(
        override val key: String,
        override val turnKey: String,
        override val topPaddingDp: Int,
        val processKey: String,
        val reasoningCount: Int,
        val toolCount: Int,
        val showAssistantIcon: Boolean = false
    ) : ChatFeedItem {
        override val contentType: String get() = "process_toggle"
    }

    @Immutable
    data class AssistantLiveText(
        override val key: String,
        override val turnKey: String,
        override val topPaddingDp: Int,
        val text: String,
        val showCursor: Boolean,
        val indented: Boolean,
        val showAssistantIcon: Boolean = false
    ) : ChatFeedItem {
        override val contentType: String get() = "asst_live_text"
    }

    @Immutable
    data class AssistantMarkdownBlock(
        override val key: String,
        override val turnKey: String,
        override val topPaddingDp: Int,
        val block: MdBlock,
        val indented: Boolean,
        val showAssistantIcon: Boolean = false
    ) : ChatFeedItem {
        override val contentType: String get() = block.contentTypeKey()
    }

    @Immutable
    data class AssistantNotice(
        override val key: String,
        override val turnKey: String,
        override val topPaddingDp: Int,
        val text: String,
        val indented: Boolean,
        val showAssistantIcon: Boolean = false
    ) : ChatFeedItem {
        override val contentType: String get() = "asst_notice"
    }

    @Immutable
    data class AssistantTools(
        override val key: String,
        override val turnKey: String,
        override val topPaddingDp: Int,
        val tools: List<ToolCallState>,
        val subagents: List<SubagentState>,
        val indented: Boolean,
        val showAssistantIcon: Boolean = false
    ) : ChatFeedItem {
        override val contentType: String get() = "asst_tools"
    }

    @Immutable
    data class ProactiveBar(
        override val key: String,
        override val turnKey: String,
        override val topPaddingDp: Int,
        val episode: EpisodeSummary?
    ) : ChatFeedItem {
        override val contentType: String get() = "proactive_bar"
    }
}

@Immutable
internal data class ChatFeedSnapshot(
    val items: List<ChatFeedItem>,
    val processByKey: Map<String, AssistantProcessSheetData> = emptyMap()
)

internal fun buildChatFeedSnapshot(
    turns: List<ConversationTurn>,
    runsById: Map<String, RunSummary>,
    latestRunId: String?,
    liveState: LiveRunState?,
    episodesByRunId: Map<String, EpisodeSummary>
): ChatFeedSnapshot {
    val out = ArrayList<ChatFeedItem>(turns.size * 4)
    val processByKey = LinkedHashMap<String, AssistantProcessSheetData>()

    fun appendStepItems(
        turnKey: String,
        stepPrefix: String,
        step: AssistantStep,
        subagents: List<SubagentState>,
        indented: Boolean,
        firstTopPaddingDp: Int,
        markFirstWithAssistantIcon: Boolean
    ): Boolean {
        var nextPad = firstTopPaddingDp
        var iconPending = markFirstWithAssistantIcon
        fun consumeIcon(): Boolean {
            if (!iconPending) return false
            iconPending = false
            return true
        }

        if (step.text.isNotEmpty()) {
            val isLiveUnclosed = step.live != null && (!step.live.closed || step.live.incomplete)
            if (isLiveUnclosed) {
                val showCursor = !step.live!!.closed && !step.live.incomplete
                out.add(
                    ChatFeedItem.AssistantLiveText(
                        key = "$stepPrefix:live",
                        turnKey = turnKey,
                        topPaddingDp = nextPad,
                        text = step.text,
                        showCursor = showCursor,
                        indented = indented,
                        showAssistantIcon = consumeIcon()
                    )
                )
                nextPad = 6
            } else {
                val blocks = parseMarkdownBlocksCached(step.text)
                blocks.forEachIndexed { idx, block ->
                    out.add(
                        ChatFeedItem.AssistantMarkdownBlock(
                            key = "$stepPrefix:md:$idx",
                            turnKey = turnKey,
                            topPaddingDp = if (idx == 0) nextPad else 8,
                            block = block,
                            indented = indented,
                            showAssistantIcon = consumeIcon()
                        )
                    )
                }
                if (blocks.isNotEmpty()) {
                    nextPad = 6
                }
            }
        }
        if (step.live?.incomplete == true) {
            out.add(
                ChatFeedItem.AssistantNotice(
                    key = "$stepPrefix:incomplete",
                    turnKey = turnKey,
                    topPaddingDp = nextPad,
                    text = "输出未完成",
                    indented = indented,
                    showAssistantIcon = consumeIcon()
                )
            )
            nextPad = 6
        }
        if (step.truncated) {
            out.add(
                ChatFeedItem.AssistantNotice(
                    key = "$stepPrefix:truncated",
                    turnKey = turnKey,
                    topPaddingDp = nextPad,
                    text = "（内容超过 8192 字节已在历史接口截断）",
                    indented = indented,
                    showAssistantIcon = consumeIcon()
                )
            )
            nextPad = 6
        }
        if (step.tools.isNotEmpty()) {
            out.add(
                ChatFeedItem.AssistantTools(
                    key = "$stepPrefix:tools",
                    turnKey = turnKey,
                    topPaddingDp = nextPad,
                    tools = step.tools,
                    subagents = subagents,
                    indented = indented,
                    showAssistantIcon = consumeIcon()
                )
            )
        }
        return !iconPending
    }

    turns.forEach { turn ->
        val turnTopGap = if (out.isEmpty()) 0 else 20
        val hasUser = turn.user != null && (turn.user.content.isNotBlank() || turn.user.attachments.isNotEmpty())
        if (hasUser) {
            out.add(
                ChatFeedItem.UserMessage(
                    key = "u:${turn.key}:${turn.user!!.id}",
                    turnKey = turn.key,
                    topPaddingDp = turnTopGap,
                    message = turn.user
                )
            )
        }

        val isLatestTurn = turn.runId != null && turn.runId == latestRunId
        val turnRun = turn.runId?.let { runsById[it] }
        val turnLiveState = if (turn.runId != null && turn.runId == liveState?.runId) liveState else null
        val assistantTurn = buildAssistantTurn(turn.assistant, turnLiveState, turnRun, isLatestTurn)
        val hasAssistant = assistantTurn.steps.isNotEmpty() || assistantTurn.unattached.isNotEmpty()

        if (hasAssistant) {
            val subagents = turnLiveState?.subagents.orEmpty()
            val assistantStartPad = if (hasUser) 16 else turnTopGap

            if (assistantTurn.collapseProcess && assistantTurn.finalStep != null) {
                val processKey = "${turnRun?.id.orEmpty()}:${assistantTurn.finalStep.id}:${turn.key}"
                processByKey[processKey] = AssistantProcessSheetData(
                    processKey = processKey,
                    processSteps = assistantTurn.processSteps,
                    unattached = assistantTurn.unattached,
                    subagents = subagents,
                    reasoningCount = assistantTurn.reasoningCount,
                    toolCount = assistantTurn.toolCount
                )
                out.add(
                    ChatFeedItem.ProcessToggle(
                        key = "pt:$processKey",
                        turnKey = turn.key,
                        topPaddingDp = assistantStartPad,
                        processKey = processKey,
                        reasoningCount = assistantTurn.reasoningCount,
                        toolCount = assistantTurn.toolCount,
                        showAssistantIcon = true
                    )
                )
                appendStepItems(
                    turnKey = turn.key,
                    stepPrefix = "fs:${turn.key}:${assistantTurn.finalStep.id}",
                    step = assistantTurn.finalStep,
                    subagents = subagents,
                    indented = false,
                    firstTopPaddingDp = 10,
                    markFirstWithAssistantIcon = false
                )
            } else {
                var iconPlaced = false
                assistantTurn.steps.forEachIndexed { stepIdx, step ->
                    val stepPad = if (!iconPlaced) assistantStartPad else 12
                    val placed = appendStepItems(
                        turnKey = turn.key,
                        stepPrefix = "as:${turn.key}:$stepIdx:${step.id}",
                        step = step,
                        subagents = subagents,
                        indented = false,
                        firstTopPaddingDp = stepPad,
                        markFirstWithAssistantIcon = !iconPlaced
                    )
                    if (placed) iconPlaced = true
                }
                if (assistantTurn.unattached.isNotEmpty()) {
                    out.add(
                        ChatFeedItem.AssistantTools(
                            key = "au:${turn.key}:unattached",
                            turnKey = turn.key,
                            topPaddingDp = if (!iconPlaced) assistantStartPad else 12,
                            tools = assistantTurn.unattached,
                            subagents = subagents,
                            indented = false,
                            showAssistantIcon = !iconPlaced
                        )
                    )
                }
            }
        }

        val proactiveMsg = turn.assistant.firstOrNull { it.proactive && it.sourceRunId.isNotBlank() }
        if (proactiveMsg != null) {
            out.add(
                ChatFeedItem.ProactiveBar(
                    key = "pb:${turn.key}:${proactiveMsg.sourceRunId}",
                    turnKey = turn.key,
                    topPaddingDp = if (hasAssistant || hasUser) 12 else turnTopGap,
                    episode = episodesByRunId[proactiveMsg.sourceRunId]
                )
            )
        }
    }

    return ChatFeedSnapshot(items = out, processByKey = processByKey)
}

internal fun buildChatFeedItems(
    turns: List<ConversationTurn>,
    runsById: Map<String, RunSummary>,
    latestRunId: String?,
    liveState: LiveRunState?,
    episodesByRunId: Map<String, EpisodeSummary>
): List<ChatFeedItem> = buildChatFeedSnapshot(
    turns = turns,
    runsById = runsById,
    latestRunId = latestRunId,
    liveState = liveState,
    episodesByRunId = episodesByRunId
).items
