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
    val defaultVersionId: String,
    val latestVersion: String
)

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
    val hide: Boolean
) {
    val displayTitle: String get() = title.ifBlank { id }
}

data class SessionPage(
    val items: List<SessionSummary>,
    val nextCursor: String
)

data class InteractionOption(
    val label: String,
    val description: String = ""
)

data class InteractionQuestion(
    val id: String,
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

data class RunSummary(
    val id: String,
    val status: String,
    val error: String,
    val cancelRequested: Boolean,
    val createdAt: String,
    val userEventId: String = "",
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
    val sizeBytes: Long
)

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
                        defaultVersionId = obj.optString("default_version_id"),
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
            path = "/api/v1/spaces/${enc(spaceId)}/sessions/${enc(sessionId)}"
        )
        return parseSession(json)
    }

    fun createSession(
        baseUrl: String,
        token: String,
        spaceId: String,
        agentId: String,
        title: String = ""
    ): SessionSummary {
        val body = JSONObject().apply {
            put("idempotency_key", "android-sess-${UUID.randomUUID()}")
            put("agent_id", agentId)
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
            path = "/api/v1/spaces/${enc(spaceId)}/sessions/${enc(sessionId)}/runs?limit=$limit"
        )
        val arr = json.optJSONArray("items") ?: JSONArray()
        return buildList(arr.length()) {
            for (i in 0 until arr.length()) {
                val obj = arr.optJSONObject(i) ?: continue
                add(parseRun(obj))
            }
        }
    }

    fun listMessages(
        baseUrl: String,
        token: String,
        spaceId: String,
        sessionId: String,
        beforeSequence: String = "0",
        limit: Int = 50
    ): MessagesPage {
        val query = "?before_sequence=${enc(beforeSequence)}&limit=$limit"
        val json = requestJson(
            baseUrl = baseUrl,
            token = token,
            method = "GET",
            path = "/api/v1/spaces/${enc(spaceId)}/sessions/${enc(sessionId)}/messages$query"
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
            body = body
        )
        return AttachmentInfo(
            id = json.optString("id"),
            name = json.optString("name", name),
            mediaType = json.optString("media_type", mediaType),
            sizeBytes = json.optLong("size_bytes", bytes.size.toLong())
        )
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
        return UiSnapshotResult(
            streamId = json.optString("stream_id"),
            cursor = json.optString("cursor", "0"),
            closed = json.optBoolean("closed", false),
            status = state.optString("status"),
            error = state.optString("error"),
            cancelRequested = state.optBoolean("cancel_requested", false),
            messages = messages,
            tools = tools,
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
        body: JSONObject? = null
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
            readTimeout = READ_TIMEOUT_MS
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

    private fun parseSession(obj: JSONObject): SessionSummary {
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
            hide = obj.optBoolean("hide", false)
        )
    }

    private fun parseRun(obj: JSONObject): RunSummary {
        return RunSummary(
            id = obj.optString("id"),
            status = obj.optString("status"),
            error = obj.optString("error"),
            cancelRequested = obj.optBoolean("cancel_requested", false),
            createdAt = obj.optString("created_at"),
            userEventId = obj.optString("user_event_id"),
            ownedLocally = if (obj.has("owned_locally")) obj.optBoolean("owned_locally", true) else true,
            ownerStale = obj.optBoolean("owner_stale", false),
            pendingInteraction = parsePendingInteraction(obj.optJSONObject("pending_interaction"))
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

    private fun parseMessage(obj: JSONObject): ChatMessage {
        val attachmentsArr = obj.optJSONArray("attachments")
        val attachments = buildList {
            if (attachmentsArr != null) {
                for (i in 0 until attachmentsArr.length()) {
                    val a = attachmentsArr.optJSONObject(i) ?: continue
                    add(
                        AttachmentInfo(
                            id = a.optString("id"),
                            name = a.optString("name"),
                            mediaType = a.optString("media_type"),
                            sizeBytes = a.optLong("size_bytes", 0L)
                        )
                    )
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
            complete = obj.optBoolean("complete", true),
            truncated = obj.optBoolean("truncated", false),
            attachments = attachments,
            tools = tools
        )
    }

    private fun enc(value: String): String = URLEncoder.encode(value, "UTF-8")
}
