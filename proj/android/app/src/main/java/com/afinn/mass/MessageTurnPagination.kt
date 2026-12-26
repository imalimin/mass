package com.afinn.mass

internal data class TurnSlice(
    val items: List<ChatMessage>,
    val turnCount: Int,
    val hasOlderInInput: Boolean
)

/**
 * Selects up to [turnLimit] complete trailing conversation turns from a
 * chronologically ordered list of [ChatMessage] items, matching the turn
 * boundary rules of backend `run.SelectTurnsBefore` and web `Conversation.tsx`.
 */
internal fun selectTrailingTurns(items: List<ChatMessage>, turnLimit: Int): TurnSlice {
    if (turnLimit <= 0 || items.isEmpty()) {
        return TurnSlice(emptyList(), 0, false)
    }
    val starts = mutableListOf<Int>()
    var lastRunId: String? = null
    for (i in items.indices) {
        val msg = items[i]
        val rid = msg.runId.ifBlank { null }
        if (starts.isEmpty() || msg.role == "user" || rid == null || lastRunId != rid) {
            starts.add(i)
            lastRunId = rid
        }
    }
    if (starts.size <= turnLimit) {
        return TurnSlice(items, starts.size, false)
    }
    val firstIndex = starts[starts.size - turnLimit]
    return TurnSlice(items.subList(firstIndex, items.size), turnLimit, true)
}

/**
 * Loads up to [turnLimit] complete turns using [fetchPage].
 *
 * Against updated servers that honor `turn_limit`, a single request already
 * returns exact complete turns and terminates immediately. Against older remote
 * servers that ignore `turn_limit`, this helper fetches additional batches up
 * to [maxFallbackPages] until [turnLimit] complete turns are assembled (or no
 * older messages remain) and slices on a clean turn boundary.
 */
internal fun loadMessageTurns(
    turnLimit: Int = 5,
    initialBeforeSequence: String = "0",
    maxFallbackPages: Int = 6,
    fetchPage: (beforeSequence: String) -> MessagesPage
): MessagesPage {
    var cursor = initialBeforeSequence
    val collected = mutableListOf<ChatMessage>()
    val seenIds = mutableSetOf<String>()
    var remoteHasMore = false
    var lastNextAfter = "0"
    var fetchedPages = 0

    while (fetchedPages < maxFallbackPages) {
        val page = fetchPage(cursor)
        fetchedPages++
        if (collected.isEmpty()) {
            lastNextAfter = page.nextAfter
        }
        remoteHasMore = page.hasMore
        if (page.items.isEmpty()) {
            break
        }
        val prepended = page.items.filter { seenIds.add(it.id) }
        if (prepended.isEmpty()) {
            break
        }
        collected.addAll(0, prepended)

        val slice = selectTrailingTurns(collected, turnLimit)
        val oldestTurnStartsWithUser = slice.items.firstOrNull()?.role == "user"
        val satisfied = slice.hasOlderInInput ||
            !remoteHasMore ||
            (slice.turnCount >= turnLimit && oldestTurnStartsWithUser)
        if (satisfied) {
            return MessagesPage(
                items = slice.items,
                nextAfter = slice.items.lastOrNull()?.sequence ?: lastNextAfter,
                hasMore = slice.hasOlderInInput || remoteHasMore
            )
        }

        val nextCursor = collected.firstOrNull()?.sequence.orEmpty()
        if (nextCursor.isBlank() || nextCursor == cursor) {
            break
        }
        cursor = nextCursor
    }

    val slice = selectTrailingTurns(collected, turnLimit)
    return MessagesPage(
        items = slice.items,
        nextAfter = slice.items.lastOrNull()?.sequence ?: lastNextAfter,
        hasMore = slice.hasOlderInInput || remoteHasMore
    )
}

/**
 * Merges a freshly loaded latest-turns page into already loaded history so
 * previously loaded older turns are preserved whenever the two windows overlap.
 */
internal fun mergeRefreshedMessages(
    existing: List<ChatMessage>,
    existingHasMore: Boolean,
    refreshed: MessagesPage
): Pair<List<ChatMessage>, Boolean> {
    if (existing.isEmpty() || refreshed.items.isEmpty()) {
        return refreshed.items to refreshed.hasMore
    }
    val refreshedIds = refreshed.items.map { it.id }.toSet()
    val firstRefreshedSeq = refreshed.items.first().sequence.toLongOrNull()
    val overlaps = existing.any { msg ->
        msg.id in refreshedIds ||
            (firstRefreshedSeq != null && (msg.sequence.toLongOrNull() ?: Long.MIN_VALUE) >= firstRefreshedSeq)
    }
    if (!overlaps) {
        return refreshed.items to refreshed.hasMore
    }
    val olderPrefix = existing.filter { msg ->
        if (msg.id in refreshedIds) return@filter false
        val seq = msg.sequence.toLongOrNull()
        firstRefreshedSeq != null && seq != null && seq < firstRefreshedSeq
    }
    if (olderPrefix.isEmpty()) {
        return refreshed.items to refreshed.hasMore
    }
    return (olderPrefix + refreshed.items) to existingHasMore
}
