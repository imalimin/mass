package com.afinn.mass

import android.content.Context
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.asStateFlow
import kotlinx.coroutines.flow.update
import org.json.JSONArray
import org.json.JSONObject

object SessionListCache {
    private const val PREFS_NAME = "mass_session_list_cache"
    private const val KEY_CACHE_KEY = "cache_key"
    private const val KEY_ITEMS_JSON = "items_json"
    private const val MAX_PERSISTED_ITEMS = 50

    private val _state = MutableStateFlow(SessionListUiState())
    val state: StateFlow<SessionListUiState> = _state.asStateFlow()

    fun update(transform: (SessionListUiState) -> SessionListUiState) {
        _state.update(transform)
    }

    fun hydrateFromDisk(context: Context, cacheKey: String, spaceId: String) {
        if (cacheKey.isBlank()) return
        val cur = _state.value
        if (cur.sessions.isNotEmpty() && cur.spaceId == spaceId) return
        val prefs = context.applicationContext.getSharedPreferences(PREFS_NAME, Context.MODE_PRIVATE)
        if (prefs.getString(KEY_CACHE_KEY, "") != cacheKey) return
        val raw = prefs.getString(KEY_ITEMS_JSON, "").orEmpty()
        if (raw.isBlank()) return
        val cached = runCatching { decodeSessions(raw) }.getOrDefault(emptyList())
        if (cached.isEmpty()) return
        _state.update { state ->
            if (state.sessions.isNotEmpty()) state
            else state.copy(spaceId = spaceId, sessions = cached)
        }
    }

    fun persistToDisk(context: Context, cacheKey: String, sessions: List<SessionSummary>) {
        if (cacheKey.isBlank()) return
        val encoded = runCatching { encodeSessions(sessions.take(MAX_PERSISTED_ITEMS)) }.getOrNull() ?: return
        val prefs = context.applicationContext.getSharedPreferences(PREFS_NAME, Context.MODE_PRIVATE)
        prefs.edit()
            .putString(KEY_CACHE_KEY, cacheKey)
            .putString(KEY_ITEMS_JSON, encoded)
            .apply()
    }

    fun upsertSession(updated: SessionSummary) {
        if (updated.hide) return
        _state.update { current ->
            val nextList = (listOf(updated) + current.sessions.filterNot { it.id == updated.id })
                .sortedWith(SessionSummary.BY_UPDATED_DESC)
            current.copy(sessions = nextList)
        }
    }

    private fun encodeSessions(items: List<SessionSummary>): String {
        val arr = JSONArray()
        for (item in items) {
            arr.put(
                JSONObject().apply {
                    put("id", item.id)
                    put("space_id", item.spaceId)
                    put("title", item.title)
                    put("definition_id", item.definitionId)
                    put("agent_name", item.agentName)
                    put("version_label", item.versionLabel)
                    put("draft_revision", item.draftRevision)
                    put("workspace_error", item.workspaceError)
                    put("last_sequence", item.lastSequence)
                    put("created_at", item.createdAt)
                    put("updated_at", item.updatedAt)
                    put("hide", item.hide)
                    put("kind", item.kind)
                    put("actor_id", item.actorId)
                }
            )
        }
        return arr.toString()
    }

    private fun decodeSessions(raw: String): List<SessionSummary> {
        val arr = JSONArray(raw)
        return buildList(arr.length()) {
            for (i in 0 until arr.length()) {
                val obj = arr.optJSONObject(i) ?: continue
                val id = obj.optString("id")
                if (id.isBlank()) continue
                add(
                    SessionSummary(
                        id = id,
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
                )
            }
        }
    }
}
