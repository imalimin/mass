package com.afinn.mass

import android.util.Base64
import org.json.JSONArray
import org.json.JSONObject
import java.io.BufferedReader
import java.io.InputStreamReader
import java.net.HttpURLConnection
import java.net.URL
import java.net.URLEncoder
import java.nio.charset.StandardCharsets
import java.util.UUID

data class OpenApiContext(
    val spaceId: String,
    val userId: String,
    val username: String
)

data class AgentSummary(
    val id: String,
    val name: String,
    val archived: Boolean,
    val latestVersion: String
)

internal fun normalizeIsoTimestampForSort(iso: String): String {
    val trimmed = iso.trim()
    val zIdx = trimmed.indexOf('Z')
    if (zIdx < 19) return trimmed
    val dotIdx = trimmed.indexOf('.')
    val base = if (dotIdx in 19 until zIdx) trimmed.substring(0, dotIdx) else trimmed.substring(0, zIdx)
    val frac = if (dotIdx in 19 until zIdx) trimmed.substring(dotIdx + 1, zIdx) else ""
    return "$base.${frac.padEnd(9, '0').take(9)}Z"
}

data class SessionSummary(
    val id: String,
    val spaceId: String,
    val title: String,
    val definitionId: String,
    val agentName: String,
    val versionLabel: String,
    val draftRevision: Long,
    val workspaceError: String,
    val lastSequence: String,
    val createdAt: String,
    val updatedAt: String = "",
    val hide: Boolean,
    val kind: String = "standard",
    val actorId: String = ""
) {
    val displayTitle: String get() = title.ifBlank { id }
    val effectiveUpdatedAt: String get() = updatedAt.ifBlank { createdAt }
    val isCompanionPrimary: Boolean get() = kind == "companion_primary"

    companion object {
        val BY_UPDATED_DESC: Comparator<SessionSummary> =
            compareByDescending<SessionSummary> { normalizeIsoTimestampForSort(it.effectiveUpdatedAt) }
                .thenByDescending { it.id }
    }
}

data class EpisodeSummary(
    val sessionId: String,
    val parentSessionId: String,
    val runId: String,
    val title: String,
    val status: String,
    val error: String = "",
    val deliveryDisposition: String = "",
    val scheduleId: String = "",
    val scheduleName: String = "",
    val createdAt: String = "",
    val startedAt: String = "",
    val finishedAt: String = "",
    val updatedAt: String = ""
) {
    val displayTitle: String get() = title.ifBlank { runId }
    val isActive: Boolean get() = status == "queued" || status == "running" || status == "waiting_input"
}

data class WorkspaceDirEntry(
    val name: String,
    val directory: Boolean
)

data class WorkspaceEntryView(
    val directory: Boolean,
    val entries: List<WorkspaceDirEntry> = emptyList(),
    val text: String = "",
    val status: String = ""
)

data class KnowledgeFileView(
    val name: String,
    val exists: Boolean,
    val sha256: String = "",
    val size: Long = 0L,
    val content: String = ""
)

data class CompanionPolicy(
    val spaceId: String,
    val actorId: String = "",
    val agentId: String = "",
    val paused: Boolean = false,
    val timezone: String = "",
    val quietHoursStart: String = "",
    val quietHoursEnd: String = "",
    val maxDailyAmbientRuns: Int = 0,
    val maxDailyAmbientTokens: Long = 0L,
    val budgetDay: String = "",
    val usedDailyRuns: Int = 0,
    val usedDailyTokens: Long = 0L,
    val updatedAt: String = ""
)

data class CompanionSchedule(
    val id: String,
    val name: String,
    val kind: String,
    val spec: String,
    val taskPrompt: String = "",
    val consumeDigest: Boolean = false,
    val enabled: Boolean = true,
    val nextFireAt: String = "",
    val activeRunId: String = "",
    val consecutiveFailures: Int = 0,
    val lastFiredAt: String = "",
    val lastStatus: String = "",
    val createdAt: String = "",
    val updatedAt: String = ""
)

data class CompanionWatcherConfig(
    val method: String = "GET",
    val url: String = "",
    val extractPath: String = "",
    val operator: String = "",
    val threshold: Double? = null,
    val targetValue: String = ""
)

data class CompanionWatcher(
    val id: String,
    val name: String,
    val driver: String = "http_json",
    val intervalSeconds: Int = 0,
    val config: CompanionWatcherConfig = CompanionWatcherConfig(),
    val topicKey: String = "",
    val cooldownSeconds: Int = 0,
    val enabled: Boolean = true,
    val nextCheckAt: String = "",
    val activeRunId: String = "",
    val lastRunId: String = "",
    val consecutiveErrors: Int = 0,
    val lastCheckedAt: String = "",
    val lastTriggeredAt: String = ""
)

data class CompanionWebhook(
    val id: String,
    val name: String,
    val debounceSeconds: Int = 0,
    val pendingCount: Int = 0,
    val pendingFlushAt: String = "",
    val enabled: Boolean = true,
    val endpointTemplate: String = ""
)

data class CompanionWatchersSnapshot(
    val watchers: List<CompanionWatcher> = emptyList(),
    val webhooks: List<CompanionWebhook> = emptyList()
)

data class SessionPage(
    val items: List<SessionSummary>,
    val nextCursor: String
)

data class SessionStartResult(
    val session: SessionSummary,
    val run: RunSummary
)

data class InteractionOption(
    val label: String,
    val description: String = ""
)

data class InteractionQuestion(
    val id: String,
    val header: String = "",
    val prompt: String,
    val type: String,
    val options: List<InteractionOption> = emptyList(),
    val allowCustom: Boolean = false,
    val required: Boolean = true,
    val placeholder: String = ""
)

data class PendingInteraction(
    val callId: String,
    val toolCallId: String = "",
    val questions: List<InteractionQuestion> = emptyList(),
    val pausedAt: String = "",
    val expiresAt: String = ""
)

data class InteractionAnswerItem(
    val questionId: String,
    val selected: List<String> = emptyList(),
    val customText: String = "",
    val text: String = ""
)

data class RuntimeUsage(
    val inputTokens: Long? = null,
    val outputTokens: Long? = null,
    val cacheReadTokens: Long? = null,
    val cacheWriteTokens: Long? = null
)

data class SubagentState(
    val subagentId: String,
    val parentCallId: String,
    val agentAlias: String = "",
    val resumedFrom: String = "",
    val role: String = "",
    val mode: String = "read_only",
    val status: String = "",
    val stepsCompleted: Int = 0,
    val activeTool: String = "",
    val usage: RuntimeUsage? = null,
    val durationMs: Long = 0L,
    val error: String = ""
)

data class RunSummary(
    val id: String,
    val status: String,
    val error: String,
    val cancelRequested: Boolean,
    val createdAt: String,
    val userEventId: String = "",
    val finalResponseEventId: String = "",
    val ownedLocally: Boolean = true,
    val ownerStale: Boolean = false,
    val pendingInteraction: PendingInteraction? = null
) {
    val isActive: Boolean get() = status == "queued" || status == "running"
    val isWaitingInput: Boolean get() = status == "waiting_input"
    val isNonTerminal: Boolean get() = isActive || isWaitingInput
}

data class UiSnapshotMessage(
    val id: String,
    val text: String,
    val closed: Boolean,
    val incomplete: Boolean = false
)

data class UiSnapshotResult(
    val streamId: String,
    val cursor: String,
    val closed: Boolean,
    val status: String,
    val error: String,
    val cancelRequested: Boolean,
    val messages: List<UiSnapshotMessage>,
    val tools: List<ToolCallState>,
    val subagents: List<SubagentState> = emptyList(),
    val plan: RunPlan? = null,
    val pendingInteraction: PendingInteraction? = null
)

data class PlanStep(
    val id: String,
    val title: String,
    val status: String
)

data class RunPlan(
    val revision: Long,
    val steps: List<PlanStep>
)

data class AttachmentInfo(
    val id: String,
    val name: String,
    val mediaType: String,
    val sizeBytes: Long,
    val objectId: String = "",
    val path: String = "",
    val width: Int = 0,
    val height: Int = 0
) {
    val isImage: Boolean get() = isSupportedImageMediaType(mediaType)
}

data class ToolCallState(
    val id: String,
    val name: String,
    val status: String,
    val arguments: String = "",
    val result: String = "",
    val standard: Boolean = true,
    val parentMessageId: String = ""
)

data class ChatMessage(
    val id: String,
    val runId: String,
    val role: String,
    val sequence: String,
    val content: String,
    val sourceEventId: String = "",
    val sourceRunId: String = "",
    val proactive: Boolean = false,
    val complete: Boolean = true,
    val truncated: Boolean = false,
    val attachments: List<AttachmentInfo> = emptyList(),
    val tools: List<ToolCallState> = emptyList()
)

data class MessagesPage(
    val items: List<ChatMessage>,
    val nextAfter: String,
    val hasMore: Boolean
)

data class AguiStreamEvent(
    val sequence: String,
    val type: String,
    val payload: JSONObject
)

class OpenApiException(
    val statusCode: Int,
    val errorCode: String,
    override val message: String
) : Exception(message)

object MassOpenApiClient {
    private const val CONNECT_TIMEOUT_MS = 10_000
    private const val READ_TIMEOUT_MS = 20_000
    private const val SESSION_READ_TIMEOUT_MS = 65_000

    fun getContext(baseUrl: String, token: String): OpenApiContext {
        val json = requestJson(
            baseUrl = baseUrl,
            token = token,
            method = "GET",
            path = "/api/v1/openapi/context"
        )
        val user = json.optJSONObject("user")
        return OpenApiContext(
            spaceId = json.optString("space_id"),
            userId = user?.optString("id").orEmpty(),
            username = user?.optString("username").orEmpty()
        )
    }

    fun listAgents(baseUrl: String, token: String, spaceId: String): List<AgentSummary> {
        val json = requestJson(
            baseUrl = baseUrl,
            token = token,
            method = "GET",
            path = "/api/v1/spaces/${enc(spaceId)}/agents?limit=100"
        )
        val arr = json.optJSONArray("items") ?: JSONArray()
        return buildList(arr.length()) {
            for (i in 0 until arr.length()) {
                val obj = arr.optJSONObject(i) ?: continue
                add(
                    AgentSummary(
                        id = obj.optString("id"),
                        name = obj.optString("name").ifBlank { obj.optString("id") },
                        archived = obj.optBoolean("archived", false),
                        latestVersion = obj.optString("latest_version")
                    )
                )
            }
        }
    }

    fun listSessions(
        baseUrl: String,
        token: String,
        spaceId: String,
        agentId: String = "",
        cursor: String = "",
        limit: Int = 50
    ): SessionPage {
        val query = buildString {
            append("?limit=").append(limit)
            if (cursor.isNotBlank()) {
                append("&cursor=").append(enc(cursor))
            }
        }
        val path = if (agentId.isNotBlank()) {
            "/api/v1/spaces/${enc(spaceId)}/agents/${enc(agentId)}/sessions$query"
        } else {
            "/api/v1/spaces/${enc(spaceId)}/sessions$query"
        }
        val json = requestJson(
            baseUrl = baseUrl,
            token = token,
            method = "GET",
            path = path
        )
        val arr = json.optJSONArray("items") ?: JSONArray()
        val items = buildList(arr.length()) {
            for (i in 0 until arr.length()) {
                val obj = arr.optJSONObject(i) ?: continue
                add(parseSession(obj))
            }
        }
        return SessionPage(
            items = items,
            nextCursor = json.optString("next_cursor")
        )
    }

    fun getSession(baseUrl: String, token: String, spaceId: String, sessionId: String): SessionSummary {
        val json = requestJson(
            baseUrl = baseUrl,
            token = token,
            method = "GET",
            path = "/api/v1/spaces/${enc(spaceId)}/sessions/${enc(sessionId)}",
            readTimeoutMs = SESSION_READ_TIMEOUT_MS
        )
        return parseSession(json)
    }

    fun createSession(
        baseUrl: String,
        token: String,
        spaceId: String,
        agentId: String,
        title: String = "",
        interactive: Boolean = true
    ): SessionSummary {
        val body = JSONObject().apply {
            put("idempotency_key", "android-sess-${UUID.randomUUID()}")
            put("agent_id", agentId)
            put("interactive", interactive)
            if (title.isNotBlank()) {
                put("title", title.trim())
            }
        }
        val json = requestJson(
            baseUrl = baseUrl,
            token = token,
            method = "POST",
            path = "/api/v1/spaces/${enc(spaceId)}/sessions",
            body = body
        )
        return parseSession(json)
    }

    fun openCompanionSession(
        baseUrl: String,
        token: String,
        spaceId: String,
        agentId: String,
        title: String = ""
    ): SessionSummary {
        val body = JSONObject().apply {
            if (title.isNotBlank()) {
                put("title", title.trim())
            }
        }
        val json = requestJson(
            baseUrl = baseUrl,
            token = token,
            method = "POST",
            path = "/api/v1/spaces/${enc(spaceId)}/agents/${enc(agentId)}/companion/session",
            body = body
        )
        return parseSession(json)
    }

    fun listEpisodes(
        baseUrl: String,
        token: String,
        spaceId: String,
        sessionId: String,
        limit: Int = 20
    ): List<EpisodeSummary> {
        val json = requestJson(
            baseUrl = baseUrl,
            token = token,
            method = "GET",
            path = "/api/v1/spaces/${enc(spaceId)}/sessions/${enc(sessionId)}/episodes?limit=$limit",
            readTimeoutMs = SESSION_READ_TIMEOUT_MS
        )
        val arr = json.optJSONArray("items") ?: JSONArray()
        return buildList(arr.length()) {
            for (i in 0 until arr.length()) {
                val obj = arr.optJSONObject(i) ?: continue
                parseEpisode(obj)?.let { add(it) }
            }
        }
    }

    fun getWorkspaceEntry(
        baseUrl: String,
        token: String,
        spaceId: String,
        sessionId: String,
        path: String = "."
    ): WorkspaceEntryView {
        val cleanPath = path.ifBlank { "." }
        val json = requestJson(
            baseUrl = baseUrl,
            token = token,
            method = "GET",
            path = "/api/v1/spaces/${enc(spaceId)}/sessions/${enc(sessionId)}/workspace/files?path=${enc(cleanPath)}",
            readTimeoutMs = SESSION_READ_TIMEOUT_MS
        )
        return parseWorkspaceEntry(json)
    }

    fun getKnowledgeFile(
        baseUrl: String,
        token: String,
        spaceId: String,
        sessionId: String,
        name: String
    ): KnowledgeFileView {
        val json = requestJson(
            baseUrl = baseUrl,
            token = token,
            method = "GET",
            path = "/api/v1/spaces/${enc(spaceId)}/sessions/${enc(sessionId)}/knowledge/${enc(name)}",
            readTimeoutMs = SESSION_READ_TIMEOUT_MS
        )
        return parseKnowledgeFile(json, fallbackName = name)
    }

    fun getCompanionPolicy(
        baseUrl: String,
        token: String,
        spaceId: String,
        sessionId: String
    ): CompanionPolicy {
        val json = requestJson(
            baseUrl = baseUrl,
            token = token,
            method = "GET",
            path = "/api/v1/spaces/${enc(spaceId)}/sessions/${enc(sessionId)}/companion/policy",
            readTimeoutMs = SESSION_READ_TIMEOUT_MS
        )
        return parseCompanionPolicy(json)
    }

    fun patchCompanionPolicy(
        baseUrl: String,
        token: String,
        spaceId: String,
        sessionId: String,
        paused: Boolean
    ): CompanionPolicy {
        val body = JSONObject().apply {
            put("paused", paused)
        }
        val json = requestJson(
            baseUrl = baseUrl,
            token = token,
            method = "PATCH",
            path = "/api/v1/spaces/${enc(spaceId)}/sessions/${enc(sessionId)}/companion/policy",
            body = body
        )
        return parseCompanionPolicy(json)
    }

    fun listCompanionSchedules(
        baseUrl: String,
        token: String,
        spaceId: String,
        sessionId: String
    ): List<CompanionSchedule> {
        val json = requestJson(
            baseUrl = baseUrl,
            token = token,
            method = "GET",
            path = "/api/v1/spaces/${enc(spaceId)}/sessions/${enc(sessionId)}/companion/schedules",
            readTimeoutMs = SESSION_READ_TIMEOUT_MS
        )
        val arr = json.optJSONArray("items") ?: JSONArray()
        return buildList(arr.length()) {
            for (i in 0 until arr.length()) {
                val obj = arr.optJSONObject(i) ?: continue
                parseCompanionSchedule(obj)?.let { add(it) }
            }
        }
    }

    fun listCompanionWatchers(
        baseUrl: String,
        token: String,
        spaceId: String,
        sessionId: String
    ): CompanionWatchersSnapshot {
        val json = requestJson(
            baseUrl = baseUrl,
            token = token,
            method = "GET",
            path = "/api/v1/spaces/${enc(spaceId)}/sessions/${enc(sessionId)}/companion/watchers",
            readTimeoutMs = SESSION_READ_TIMEOUT_MS
        )
        return parseCompanionWatchersSnapshot(json)
    }

    fun startSession(
        baseUrl: String,
        token: String,
        spaceId: String,
        agentId: String,
        text: String,
        title: String = "",
        interactive: Boolean = true,
        idempotencyKey: String = "android-start-${UUID.randomUUID()}"
    ): SessionStartResult {
        val body = JSONObject().apply {
            put("idempotency_key", idempotencyKey)
            put("agent_id", agentId)
            put("interactive", interactive)
            put("text", text)
            if (title.isNotBlank()) {
                put("title", title.trim())
            }
        }
        val json = requestJson(
            baseUrl = baseUrl,
            token = token,
            method = "POST",
            path = "/api/v1/spaces/${enc(spaceId)}/sessions/start",
            body = body
        )
        val sessionObj = json.optJSONObject("session")
            ?: throw OpenApiException(500, "invalid_response", "Missing session in start response")
        val runObj = json.optJSONObject("run")
            ?: throw OpenApiException(500, "invalid_response", "Missing run in start response")
        return SessionStartResult(
            session = parseSession(sessionObj),
            run = parseRun(runObj)
        )
    }

    fun listRuns(
        baseUrl: String,
        token: String,
        spaceId: String,
        sessionId: String,
        limit: Int = 5
    ): List<RunSummary> {
        val json = requestJson(
            baseUrl = baseUrl,
            token = token,
            method = "GET",
            path = "/api/v1/spaces/${enc(spaceId)}/sessions/${enc(sessionId)}/runs?limit=$limit",
            readTimeoutMs = SESSION_READ_TIMEOUT_MS
        )
        val arr = json.optJSONArray("items") ?: JSONArray()
        return buildList(arr.length()) {
            for (i in 0 until arr.length()) {
                val obj = arr.optJSONObject(i) ?: continue
                add(parseRun(obj))
            }
        }
    }

    private const val HISTORY_FALLBACK_LIMIT = 100
    private const val MAX_TURN_FALLBACK_PAGES = 6

    fun listMessages(
        baseUrl: String,
        token: String,
        spaceId: String,
        sessionId: String,
        beforeSequence: String = "0",
        limit: Int = 50,
        turnLimit: Int? = null
    ): MessagesPage {
        val params = buildList {
            add("before_sequence=${enc(beforeSequence)}")
            if (turnLimit != null && turnLimit > 0) {
                add("turn_limit=$turnLimit")
            }
            add("limit=$limit")
        }.joinToString("&")
        val query = "?$params"
        val json = requestJson(
            baseUrl = baseUrl,
            token = token,
            method = "GET",
            path = "/api/v1/spaces/${enc(spaceId)}/sessions/${enc(sessionId)}/messages$query",
            readTimeoutMs = SESSION_READ_TIMEOUT_MS
        )
        val arr = json.optJSONArray("items") ?: JSONArray()
        val items = buildList(arr.length()) {
            for (i in 0 until arr.length()) {
                val obj = arr.optJSONObject(i) ?: continue
                add(parseMessage(obj))
            }
        }
        return MessagesPage(
            items = items,
            nextAfter = json.optString("next_after"),
            hasMore = json.optBoolean("has_more", false)
        )
    }

    fun listMessagesByTurns(
        baseUrl: String,
        token: String,
        spaceId: String,
        sessionId: String,
        beforeSequence: String = "0",
        turnLimit: Int = 5
    ): MessagesPage = loadMessageTurns(
        turnLimit = turnLimit,
        initialBeforeSequence = beforeSequence,
        maxFallbackPages = MAX_TURN_FALLBACK_PAGES
    ) { cursor ->
        listMessages(
            baseUrl = baseUrl,
            token = token,
            spaceId = spaceId,
            sessionId = sessionId,
            beforeSequence = cursor,
            limit = HISTORY_FALLBACK_LIMIT,
            turnLimit = turnLimit
        )
    }

    fun uploadAttachment(
        baseUrl: String,
        token: String,
        spaceId: String,
        sessionId: String,
        name: String,
        mediaType: String,
        bytes: ByteArray
    ): AttachmentInfo {
        val body = JSONObject().apply {
            put("name", name)
            put("media_type", mediaType.ifBlank { "application/octet-stream" })
            put("content_base64", Base64.encodeToString(bytes, Base64.NO_WRAP))
        }
        val json = requestJson(
            baseUrl = baseUrl,
            token = token,
            method = "POST",
            path = "/api/v1/spaces/${enc(spaceId)}/sessions/${enc(sessionId)}/attachments",
            body = body,
            readTimeoutMs = 60_000
        )
        return parseAttachment(json, fallbackName = name, fallbackMediaType = mediaType, fallbackSize = bytes.size.toLong())
    }

    fun downloadPayloadBytes(
        baseUrl: String,
        token: String,
        spaceId: String,
        objectId: String,
        inline: Boolean = true
    ): ByteArray {
        val cleanBase = baseUrl.trim().trimEnd('/')
        if (cleanBase.isEmpty()) {
            throw OpenApiException(0, "missing_base_url", "Backend base URL is empty")
        }
        val cleanToken = token.trim()
        if (cleanToken.isEmpty()) {
            throw OpenApiException(401, "missing_token", "OpenAPI Bearer token is empty")
        }
        val query = if (inline) "?inline=1" else ""
        val url = URL("$cleanBase/api/v1/spaces/${enc(spaceId)}/payloads/${enc(objectId)}$query")
        val conn = (url.openConnection() as HttpURLConnection).apply {
            requestMethod = "GET"
            connectTimeout = CONNECT_TIMEOUT_MS
            readTimeout = 30_000
            setRequestProperty("Authorization", "Bearer $cleanToken")
        }
        try {
            val code = conn.responseCode
            if (code !in 200..299) {
                throw parseError(code, readBody(conn.errorStream))
            }
            return conn.inputStream.use { input ->
                val maxBytes = 24 * 1024 * 1024
                val out = java.io.ByteArrayOutputStream()
                val buf = ByteArray(16 * 1024)
                var total = 0
                while (true) {
                    val n = input.read(buf)
                    if (n < 0) break
                    total += n
                    if (total > maxBytes) {
                        throw OpenApiException(413, "payload_too_large", "Image payload exceeds 24 MiB limit")
                    }
                    out.write(buf, 0, n)
                }
                out.toByteArray()
            }
        } finally {
            conn.disconnect()
        }
    }

    fun submitRun(
        baseUrl: String,
        token: String,
        spaceId: String,
        sessionId: String,
        text: String,
        attachmentIds: List<String> = emptyList()
    ): RunSummary {
        val body = JSONObject().apply {
            put("idempotency_key", "android-run-${UUID.randomUUID()}")
            put("text", text)
            if (attachmentIds.isNotEmpty()) {
                put("attachment_ids", JSONArray(attachmentIds))
            }
        }
        val json = requestJson(
            baseUrl = baseUrl,
            token = token,
            method = "POST",
            path = "/api/v1/spaces/${enc(spaceId)}/sessions/${enc(sessionId)}/runs",
            body = body
        )
        return parseRun(json)
    }

    fun getRun(baseUrl: String, token: String, spaceId: String, runId: String): RunSummary {
        val json = requestJson(
            baseUrl = baseUrl,
            token = token,
            method = "GET",
            path = "/api/v1/spaces/${enc(spaceId)}/runs/${enc(runId)}"
        )
        return parseRun(json)
    }

    fun getUiSnapshot(baseUrl: String, token: String, spaceId: String, runId: String): UiSnapshotResult {
        val json = requestJson(
            baseUrl = baseUrl,
            token = token,
            method = "GET",
            path = "/api/v1/spaces/${enc(spaceId)}/runs/${enc(runId)}/ui-snapshot"
        )
        val state = json.optJSONObject("state") ?: JSONObject()
        val msgsArr = state.optJSONArray("messages")
        val messages = buildList {
            if (msgsArr != null) {
                for (i in 0 until msgsArr.length()) {
                    val m = msgsArr.optJSONObject(i) ?: continue
                    add(
                        UiSnapshotMessage(
                            id = m.optString("id"),
                            text = m.optString("text"),
                            closed = m.optBoolean("closed", true),
                            incomplete = m.optBoolean("incomplete", false)
                        )
                    )
                }
            }
        }
        val toolsArr = state.optJSONArray("tools")
        val tools = buildList {
            if (toolsArr != null) {
                for (i in 0 until toolsArr.length()) {
                    val t = toolsArr.optJSONObject(i) ?: continue
                    add(
                        ToolCallState(
                            id = t.optString("id"),
                            name = t.optString("name").ifBlank { "tool" },
                            status = t.optString("status"),
                            arguments = t.optString("arguments"),
                            result = t.optString("result"),
                            standard = t.optBoolean("standard", true),
                            parentMessageId = t.optString("parent_message_id")
                        )
                    )
                }
            }
        }
        val subagentsArr = state.optJSONArray("subagents")
        val subagents = buildList {
            if (subagentsArr != null) {
                for (i in 0 until subagentsArr.length()) {
                    val s = subagentsArr.optJSONObject(i) ?: continue
                    parseSubagent(s)?.let { add(it) }
                }
            }
        }
        return UiSnapshotResult(
            streamId = json.optString("stream_id"),
            cursor = json.optString("cursor", "0"),
            closed = json.optBoolean("closed", false),
            status = state.optString("status"),
            error = state.optString("error"),
            cancelRequested = state.optBoolean("cancel_requested", false),
            messages = messages,
            tools = tools,
            subagents = subagents,
            plan = parsePlan(state.optJSONObject("plan")),
            pendingInteraction = parsePendingInteraction(state.optJSONObject("pending_interaction"))
        )
    }

    fun cancelRun(
        baseUrl: String,
        token: String,
        spaceId: String,
        runId: String,
        forceStale: Boolean = false
    ): RunSummary {
        val query = if (forceStale) "?force_stale=true" else ""
        val json = requestJson(
            baseUrl = baseUrl,
            token = token,
            method = "POST",
            path = "/api/v1/spaces/${enc(spaceId)}/runs/${enc(runId)}/cancel$query",
            body = JSONObject()
        )
        return parseRun(json)
    }

    fun answerRun(
        baseUrl: String,
        token: String,
        spaceId: String,
        runId: String,
        callId: String = "",
        answers: List<InteractionAnswerItem> = emptyList(),
        note: String = "",
        skipped: Boolean = false
    ): RunSummary {
        val body = JSONObject().apply {
            put("idempotency_key", "android-ans-${UUID.randomUUID()}")
            if (callId.isNotBlank()) put("call_id", callId)
            if (answers.isNotEmpty()) {
                val arr = JSONArray()
                answers.forEach { item ->
                    arr.put(JSONObject().apply {
                        put("question_id", item.questionId)
                        if (item.selected.isNotEmpty()) put("selected", JSONArray(item.selected))
                        if (item.customText.isNotBlank()) put("custom_text", item.customText)
                        if (item.text.isNotBlank()) put("text", item.text)
                    })
                }
                put("answers", arr)
            }
            if (note.isNotBlank()) put("note", note)
            if (skipped) put("skipped", true)
        }
        val json = requestJson(
            baseUrl = baseUrl,
            token = token,
            method = "POST",
            path = "/api/v1/spaces/${enc(spaceId)}/runs/${enc(runId)}/answer",
            body = body
        )
        return parseRun(json)
    }

    fun retryWorkspaceSave(baseUrl: String, token: String, spaceId: String, sessionId: String) {
        requestJson(
            baseUrl = baseUrl,
            token = token,
            method = "POST",
            path = "/api/v1/spaces/${enc(spaceId)}/sessions/${enc(sessionId)}/workspace-snapshots/retry",
            body = JSONObject()
        )
    }

    fun restoreWorkspace(baseUrl: String, token: String, spaceId: String, sessionId: String) {
        requestJson(
            baseUrl = baseUrl,
            token = token,
            method = "POST",
            path = "/api/v1/spaces/${enc(spaceId)}/sessions/${enc(sessionId)}/workspace/restore",
            body = JSONObject()
        )
    }

    fun streamRunEvents(
        baseUrl: String,
        token: String,
        spaceId: String,
        runId: String,
        after: String = "0",
        isCancelled: () -> Boolean,
        onEvent: (AguiStreamEvent) -> Unit
    ) {
        val url = URL("${baseUrl.trimEnd('/')}/api/v1/spaces/${enc(spaceId)}/runs/${enc(runId)}/events?after=${enc(after)}")
        val conn = (url.openConnection() as HttpURLConnection).apply {
            requestMethod = "GET"
            connectTimeout = CONNECT_TIMEOUT_MS
            readTimeout = 60_000
            setRequestProperty("Authorization", "Bearer ${token.trim()}")
            setRequestProperty("Accept", "text/event-stream")
            setRequestProperty("Cache-Control", "no-cache")
        }
        try {
            val code = conn.responseCode
            if (code !in 200..299) {
                throw parseError(code, readBody(conn.errorStream))
            }
            BufferedReader(InputStreamReader(conn.inputStream, StandardCharsets.UTF_8)).use { reader ->
                var eventId = ""
                val dataLines = mutableListOf<String>()
                while (!isCancelled()) {
                    val line = reader.readLine() ?: break
                    when {
                        line.isEmpty() -> {
                            if (dataLines.isNotEmpty()) {
                                val raw = dataLines.joinToString("\n")
                                dataLines.clear()
                                val payload = runCatching { JSONObject(raw) }.getOrNull()
                                if (payload != null) {
                                    onEvent(
                                        AguiStreamEvent(
                                            sequence = eventId,
                                            type = payload.optString("type"),
                                            payload = payload
                                        )
                                    )
                                }
                            }
                            eventId = ""
                        }
                        line.startsWith(":") -> {
                            // SSE comment / heartbeat
                        }
                        line.startsWith("id:") -> {
                            eventId = line.removePrefix("id:").trim()
                        }
                        line.startsWith("data:") -> {
                            dataLines.add(line.removePrefix("data:").trimStart())
                        }
                    }
                }
            }
        } finally {
            conn.disconnect()
        }
    }

    private fun requestJson(
        baseUrl: String,
        token: String,
        method: String,
        path: String,
        body: JSONObject? = null,
        readTimeoutMs: Int = READ_TIMEOUT_MS
    ): JSONObject {
        val cleanBase = baseUrl.trim().trimEnd('/')
        if (cleanBase.isEmpty()) {
            throw OpenApiException(0, "missing_base_url", "Backend base URL is empty")
        }
        val cleanToken = token.trim()
        if (cleanToken.isEmpty()) {
            throw OpenApiException(401, "missing_token", "OpenAPI Bearer token is empty")
        }
        val conn = (URL(cleanBase + path).openConnection() as HttpURLConnection).apply {
            requestMethod = method
            connectTimeout = CONNECT_TIMEOUT_MS
            readTimeout = readTimeoutMs
            setRequestProperty("Authorization", "Bearer $cleanToken")
            setRequestProperty("Accept", "application/json")
            if (body != null) {
                doOutput = true
                setRequestProperty("Content-Type", "application/json; charset=utf-8")
            }
        }
        try {
            if (body != null) {
                val payload = body.toString().toByteArray(StandardCharsets.UTF_8)
                conn.outputStream.use { it.write(payload) }
            }
            val code = conn.responseCode
            val raw = readBody(if (code in 200..299) conn.inputStream else conn.errorStream)
            if (code !in 200..299) {
                throw parseError(code, raw)
            }
            if (raw.isBlank()) {
                return JSONObject()
            }
            return JSONObject(raw)
        } finally {
            conn.disconnect()
        }
    }

    private fun readBody(stream: java.io.InputStream?): String {
        if (stream == null) return ""
        return stream.bufferedReader(StandardCharsets.UTF_8).use { it.readText() }
    }

    private fun parseError(statusCode: Int, rawBody: String): OpenApiException {
        val obj = runCatching { JSONObject(rawBody) }.getOrNull()
        val code = obj?.optString("code").orEmpty().ifBlank { "http_$statusCode" }
        val message = obj?.optString("message").orEmpty().ifBlank {
            rawBody.take(200).ifBlank { "HTTP $statusCode" }
        }
        return OpenApiException(statusCode, code, "$message ($code / HTTP $statusCode)")
    }

    internal fun parseSession(obj: JSONObject): SessionSummary {
        return SessionSummary(
            id = obj.optString("id"),
            spaceId = obj.optString("space_id"),
            title = obj.optString("title"),
            definitionId = obj.optString("definition_id"),
            agentName = obj.optString("agent_name"),
            versionLabel = obj.optString("version_label"),
            draftRevision = obj.optLong("draft_revision", 0L),
            workspaceError = obj.optString("workspace_error"),
            lastSequence = obj.optString("last_sequence", "0"),
            createdAt = obj.optString("created_at"),
            updatedAt = obj.optString("updated_at"),
            hide = obj.optBoolean("hide", false),
            kind = obj.optString("kind").ifBlank { "standard" },
            actorId = obj.optString("actor_id")
        )
    }

    internal fun parseEpisode(obj: JSONObject?): EpisodeSummary? {
        if (obj == null) return null
        val runId = obj.optCleanString("run_id")
        val sessionId = obj.optCleanString("session_id")
        if (runId.isBlank() && sessionId.isBlank()) return null
        return EpisodeSummary(
            sessionId = sessionId,
            parentSessionId = obj.optCleanString("parent_session_id"),
            runId = runId,
            title = obj.optCleanString("title"),
            status = obj.optCleanString("status"),
            error = obj.optCleanString("error"),
            deliveryDisposition = obj.optCleanString("delivery_disposition"),
            scheduleId = obj.optCleanString("schedule_id"),
            scheduleName = obj.optCleanString("schedule_name"),
            createdAt = obj.optCleanString("created_at"),
            startedAt = obj.optCleanString("started_at"),
            finishedAt = obj.optCleanString("finished_at"),
            updatedAt = obj.optCleanString("updated_at")
        )
    }

    internal fun parseWorkspaceEntry(obj: JSONObject): WorkspaceEntryView {
        val arr = obj.optJSONArray("entries")
        val entries = buildList {
            if (arr != null) {
                for (i in 0 until arr.length()) {
                    val item = arr.optJSONObject(i) ?: continue
                    val name = item.optCleanString("name")
                    if (name.isBlank()) continue
                    add(
                        WorkspaceDirEntry(
                            name = name,
                            directory = item.optBoolean("directory", false)
                        )
                    )
                }
            }
        }
        return WorkspaceEntryView(
            directory = obj.optBoolean("directory", false),
            entries = entries,
            text = obj.optCleanString("text"),
            status = obj.optCleanString("status")
        )
    }

    internal fun parseKnowledgeFile(obj: JSONObject, fallbackName: String = ""): KnowledgeFileView {
        return KnowledgeFileView(
            name = obj.optCleanString("name").ifBlank { fallbackName },
            exists = obj.optBoolean("exists", false),
            sha256 = obj.optCleanString("sha256"),
            size = obj.optLong("size", 0L),
            content = obj.optCleanString("content")
        )
    }

    internal fun parseCompanionPolicy(obj: JSONObject): CompanionPolicy {
        return CompanionPolicy(
            spaceId = obj.optCleanString("space_id"),
            actorId = obj.optCleanString("actor_id"),
            agentId = obj.optCleanString("agent_id"),
            paused = obj.optBoolean("paused", false),
            timezone = obj.optCleanString("timezone"),
            quietHoursStart = obj.optCleanString("quiet_hours_start"),
            quietHoursEnd = obj.optCleanString("quiet_hours_end"),
            maxDailyAmbientRuns = obj.optInt("max_daily_ambient_runs", 0),
            maxDailyAmbientTokens = obj.optLong("max_daily_ambient_tokens", 0L),
            budgetDay = obj.optCleanString("budget_day"),
            usedDailyRuns = obj.optInt("used_daily_runs", 0),
            usedDailyTokens = obj.optLong("used_daily_tokens", 0L),
            updatedAt = obj.optCleanString("updated_at")
        )
    }

    internal fun parseCompanionSchedule(obj: JSONObject?): CompanionSchedule? {
        if (obj == null) return null
        val id = obj.optCleanString("id")
        if (id.isBlank()) return null
        return CompanionSchedule(
            id = id,
            name = obj.optCleanString("name").ifBlank { id },
            kind = obj.optCleanString("kind"),
            spec = obj.optCleanString("spec"),
            taskPrompt = obj.optCleanString("task_prompt"),
            consumeDigest = obj.optBoolean("consume_digest", false),
            enabled = obj.optBoolean("enabled", false),
            nextFireAt = obj.optCleanString("next_fire_at"),
            activeRunId = obj.optCleanString("active_run_id"),
            consecutiveFailures = obj.optInt("consecutive_failures", 0),
            lastFiredAt = obj.optCleanString("last_fired_at"),
            lastStatus = obj.optCleanString("last_status"),
            createdAt = obj.optCleanString("created_at"),
            updatedAt = obj.optCleanString("updated_at")
        )
    }

    internal fun parseCompanionWatcher(obj: JSONObject?): CompanionWatcher? {
        if (obj == null) return null
        val id = obj.optCleanString("id")
        if (id.isBlank()) return null
        val cfgObj = obj.optJSONObject("config")
        val threshold = if (cfgObj != null && cfgObj.has("threshold") && !cfgObj.isNull("threshold")) {
            cfgObj.optDouble("threshold").takeIf { !it.isNaN() }
        } else {
            null
        }
        val config = CompanionWatcherConfig(
            method = cfgObj?.optCleanString("method").orEmpty().ifBlank { "GET" },
            url = cfgObj?.optCleanString("url").orEmpty(),
            extractPath = cfgObj?.optCleanString("extract_path").orEmpty(),
            operator = cfgObj?.optCleanString("operator").orEmpty(),
            threshold = threshold,
            targetValue = cfgObj?.optCleanString("target_value").orEmpty()
        )
        return CompanionWatcher(
            id = id,
            name = obj.optCleanString("name").ifBlank { id },
            driver = obj.optCleanString("driver").ifBlank { "http_json" },
            intervalSeconds = obj.optInt("interval_seconds", 0),
            config = config,
            topicKey = obj.optCleanString("topic_key"),
            cooldownSeconds = obj.optInt("cooldown_seconds", 0),
            enabled = obj.optBoolean("enabled", false),
            nextCheckAt = obj.optCleanString("next_check_at"),
            activeRunId = obj.optCleanString("active_run_id"),
            lastRunId = obj.optCleanString("last_run_id"),
            consecutiveErrors = obj.optInt("consecutive_errors", 0),
            lastCheckedAt = obj.optCleanString("last_checked_at"),
            lastTriggeredAt = obj.optCleanString("last_triggered_at")
        )
    }

    internal fun parseCompanionWebhook(obj: JSONObject?): CompanionWebhook? {
        if (obj == null) return null
        val id = obj.optCleanString("id")
        if (id.isBlank()) return null
        return CompanionWebhook(
            id = id,
            name = obj.optCleanString("name").ifBlank { id },
            debounceSeconds = obj.optInt("debounce_seconds", 0),
            pendingCount = obj.optInt("pending_count", 0),
            pendingFlushAt = obj.optCleanString("pending_flush_at"),
            enabled = obj.optBoolean("enabled", false),
            endpointTemplate = obj.optCleanString("endpoint_template")
        )
    }

    internal fun parseCompanionWatchersSnapshot(obj: JSONObject): CompanionWatchersSnapshot {
        val watchersArr = obj.optJSONArray("watchers")
        val watchers = buildList {
            if (watchersArr != null) {
                for (i in 0 until watchersArr.length()) {
                    parseCompanionWatcher(watchersArr.optJSONObject(i))?.let { add(it) }
                }
            }
        }
        val webhooksArr = obj.optJSONArray("webhooks")
        val webhooks = buildList {
            if (webhooksArr != null) {
                for (i in 0 until webhooksArr.length()) {
                    parseCompanionWebhook(webhooksArr.optJSONObject(i))?.let { add(it) }
                }
            }
        }
        return CompanionWatchersSnapshot(watchers = watchers, webhooks = webhooks)
    }

    private fun JSONObject.optCleanString(key: String): String {
        return if (!has(key) || isNull(key)) "" else optString(key, "")
    }

    private fun parseRun(obj: JSONObject): RunSummary {
        return RunSummary(
            id = obj.optString("id"),
            status = obj.optString("status"),
            error = obj.optString("error"),
            cancelRequested = obj.optBoolean("cancel_requested", false),
            createdAt = obj.optString("created_at"),
            userEventId = obj.optString("user_event_id"),
            finalResponseEventId = obj.optString("final_response_event_id"),
            ownedLocally = if (obj.has("owned_locally")) obj.optBoolean("owned_locally", true) else true,
            ownerStale = obj.optBoolean("owner_stale", false),
            pendingInteraction = parsePendingInteraction(obj.optJSONObject("pending_interaction"))
        )
    }

    fun parseUsage(obj: JSONObject?): RuntimeUsage? {
        if (obj == null) return null
        fun optNullableLong(key: String): Long? =
            if (obj.has(key) && !obj.isNull(key)) obj.optLong(key) else null
        return RuntimeUsage(
            inputTokens = optNullableLong("input_tokens"),
            outputTokens = optNullableLong("output_tokens"),
            cacheReadTokens = optNullableLong("cache_read_tokens"),
            cacheWriteTokens = optNullableLong("cache_write_tokens")
        )
    }

    fun parseSubagent(obj: JSONObject?): SubagentState? {
        if (obj == null) return null
        val subagentId = obj.optString("subagent_id").ifBlank { obj.optString("subagentId") }
        val parentCallId = obj.optString("parent_call_id").ifBlank { obj.optString("parentCallId") }
        val status = obj.optString("status")
        if (subagentId.isBlank() && parentCallId.isBlank()) return null
        val steps = if (obj.has("steps_completed")) obj.optInt("steps_completed", 0) else obj.optInt("stepsCompleted", 0)
        val duration = if (obj.has("duration_ms")) obj.optLong("duration_ms", 0L) else obj.optLong("durationMs", 0L)
        return SubagentState(
            subagentId = subagentId,
            parentCallId = parentCallId,
            agentAlias = obj.optString("agent_alias").ifBlank { obj.optString("agentAlias") },
            resumedFrom = obj.optString("resumed_from").ifBlank { obj.optString("resumedFrom") },
            role = obj.optString("role"),
            mode = obj.optString("mode").ifBlank { "read_only" },
            status = status,
            stepsCompleted = steps,
            activeTool = obj.optString("active_tool").ifBlank { obj.optString("activeTool") },
            usage = parseUsage(obj.optJSONObject("usage")),
            durationMs = duration,
            error = obj.optString("error")
        )
    }

    private fun parsePlan(planObj: JSONObject?): RunPlan? {
        if (planObj == null) return null
        val rev = planObj.optLong("revision", 0L)
        if (rev < 1L) return null
        val stepsArr = planObj.optJSONArray("steps")
        val steps = buildList {
            if (stepsArr != null) {
                for (i in 0 until stepsArr.length()) {
                    val s = stepsArr.optJSONObject(i) ?: continue
                    add(
                        PlanStep(
                            id = s.optString("id"),
                            title = s.optString("title"),
                            status = s.optString("status")
                        )
                    )
                }
            }
        }
        return RunPlan(revision = rev, steps = steps)
    }

    fun parsePendingInteraction(obj: JSONObject?): PendingInteraction? {
        if (obj == null) return null
        val callId = obj.optString("call_id")
        if (callId.isBlank()) return null
        val qArr = obj.optJSONArray("questions")
        val questions = buildList {
            if (qArr != null) {
                for (i in 0 until qArr.length()) {
                    val q = qArr.optJSONObject(i) ?: continue
                    val optArr = q.optJSONArray("options")
                    val options = buildList {
                        if (optArr != null) {
                            for (j in 0 until optArr.length()) {
                                val o = optArr.optJSONObject(j) ?: continue
                                add(
                                    InteractionOption(
                                        label = o.optString("label"),
                                        description = o.optString("description")
                                    )
                                )
                            }
                        }
                    }
                    add(
                        InteractionQuestion(
                            id = q.optString("id"),
                            header = q.optString("header"),
                            prompt = q.optString("prompt"),
                            type = q.optString("type", "text"),
                            options = options,
                            allowCustom = q.optBoolean("allow_custom", false),
                            required = q.optBoolean("required", true),
                            placeholder = q.optString("placeholder")
                        )
                    )
                }
            }
        }
        return PendingInteraction(
            callId = callId,
            toolCallId = obj.optString("tool_call_id"),
            questions = questions,
            pausedAt = obj.optString("paused_at"),
            expiresAt = obj.optString("expires_at")
        )
    }

    private fun parseAttachment(
        a: JSONObject,
        fallbackName: String = "",
        fallbackMediaType: String = "",
        fallbackSize: Long = 0L
    ): AttachmentInfo {
        val size = when {
            a.has("size") -> a.optLong("size", fallbackSize)
            a.has("size_bytes") -> a.optLong("size_bytes", fallbackSize)
            else -> fallbackSize
        }
        val refObj = a.optJSONObject("ref")
        return AttachmentInfo(
            id = a.optString("id"),
            name = a.optString("name").ifBlank { fallbackName },
            mediaType = a.optString("media_type").ifBlank { fallbackMediaType },
            sizeBytes = size,
            objectId = refObj?.optString("object_id").orEmpty(),
            path = a.optString("path"),
            width = a.optInt("width", 0),
            height = a.optInt("height", 0)
        )
    }

    private fun parseMessage(obj: JSONObject): ChatMessage {
        val attachmentsArr = obj.optJSONArray("attachments")
        val attachments = buildList {
            if (attachmentsArr != null) {
                for (i in 0 until attachmentsArr.length()) {
                    val a = attachmentsArr.optJSONObject(i) ?: continue
                    add(parseAttachment(a))
                }
            }
        }
        val toolsArr = obj.optJSONArray("tools")
        val tools = buildList {
            if (toolsArr != null) {
                for (i in 0 until toolsArr.length()) {
                    val t = toolsArr.optJSONObject(i) ?: continue
                    add(
                        ToolCallState(
                            id = t.optString("id"),
                            name = t.optString("name").ifBlank { "tool" },
                            status = t.optString("status"),
                            arguments = t.optString("arguments"),
                            result = t.optString("result"),
                            standard = t.optBoolean("standard", true),
                            parentMessageId = t.optString("parent_message_id")
                        )
                    )
                }
            }
        }
        return ChatMessage(
            id = obj.optString("id"),
            runId = obj.optString("run_id"),
            role = obj.optString("role"),
            sequence = obj.optString("sequence", "0"),
            content = obj.optString("content"),
            sourceEventId = obj.optString("source_event_id"),
            sourceRunId = obj.optString("source_run_id"),
            proactive = obj.optBoolean("proactive", false),
            complete = obj.optBoolean("complete", true),
            truncated = obj.optBoolean("truncated", false),
            attachments = attachments,
            tools = tools
        )
    }

    private fun enc(value: String): String = URLEncoder.encode(value, "UTF-8")
}
