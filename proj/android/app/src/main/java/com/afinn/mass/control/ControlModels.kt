package com.afinn.mass.control

import org.json.JSONArray
import org.json.JSONObject

data class UiNode(
    val ref: Int,
    val text: String,
    val contentDesc: String,
    val hint: String,
    val resourceId: String,
    val fullResourceId: String,
    val className: String,
    val left: Int,
    val top: Int,
    val right: Int,
    val bottom: Int,
    val clickable: Boolean,
    val longClickable: Boolean,
    val editable: Boolean,
    val scrollable: Boolean,
    val checkable: Boolean,
    val checked: Boolean,
    val selected: Boolean,
    val enabled: Boolean,
    val focused: Boolean,
    val password: Boolean
) {
    val centerX: Int get() = (left + right) / 2
    val centerY: Int get() = (top + bottom) / 2
    val isInteractive: Boolean get() = clickable || longClickable || editable || scrollable || checkable

    fun displayLabel(): String {
        return when {
            text.isNotBlank() -> text
            contentDesc.isNotBlank() -> contentDesc
            hint.isNotBlank() -> hint
            resourceId.isNotBlank() -> resourceId
            else -> className.ifBlank { "控件 #$ref" }
        }.take(40)
    }

    fun toJson(): JSONObject {
        val obj = JSONObject()
        obj.put("ref", ref)
        if (text.isNotBlank()) obj.put("text", text)
        if (contentDesc.isNotBlank()) obj.put("desc", contentDesc)
        if (hint.isNotBlank()) obj.put("hint", hint)
        if (resourceId.isNotBlank()) obj.put("id", resourceId)
        if (className.isNotBlank()) obj.put("cls", className)
        obj.put("bounds", JSONArray().put(left).put(top).put(right).put(bottom))
        obj.put("center", JSONArray().put(centerX).put(centerY))
        val flags = JSONArray()
        if (clickable) flags.put("clickable")
        if (longClickable) flags.put("long_clickable")
        if (editable) flags.put("editable")
        if (scrollable) flags.put("scrollable")
        if (checkable) flags.put("checkable")
        if (checked) flags.put("checked")
        if (selected) flags.put("selected")
        if (focused) flags.put("focused")
        if (password) flags.put("password")
        if (!enabled) flags.put("disabled")
        if (flags.length() > 0) obj.put("flags", flags)
        return obj
    }
}

data class UiSnapshot(
    val snapshotId: String,
    val packageName: String,
    val appName: String,
    val activity: String,
    val screenWidth: Int,
    val screenHeight: Int,
    val rotation: Int,
    val imeVisible: Boolean,
    val timestampMs: Long,
    val nodes: List<UiNode>,
    val truncated: Boolean,
    val rootCount: Int = 0,
    val visitedCount: Int = 0
) {
    fun toJson(): JSONObject {
        val obj = JSONObject()
        obj.put("ok", true)
        obj.put("snapshot_id", snapshotId)
        obj.put("package", packageName)
        if (appName.isNotBlank()) obj.put("app_name", appName)
        if (activity.isNotBlank()) obj.put("activity", activity)
        obj.put("screen_width", screenWidth)
        obj.put("screen_height", screenHeight)
        obj.put("rotation", rotation)
        obj.put("ime_visible", imeVisible)
        if (imeVisible) {
            obj.put("ime_notice", "Soft keyboard (IME) is currently visible and may cover the lower screen; use `key back` to dismiss if needed.")
        }
        if (nodes.any { it.password }) {
            obj.put("password_field_present", true)
        }
        obj.put("node_count", nodes.size)
        if (nodes.isEmpty()) {
            obj.put("tree_roots", rootCount)
            obj.put("tree_visited", visitedCount)
            obj.put(
                "empty_tree_notice",
                "This app exposed 0 accessibility nodes; use `screenshot --som` (which automatically draws a 0..1000 coordinate grid) and read_file to locate controls accurately."
            )
        }
        if (truncated) obj.put("truncated", true)
        val arr = JSONArray()
        for (node in nodes) {
            arr.put(node.toJson())
        }
        obj.put("nodes", arr)
        return obj
    }
}

data class CapturedScreenshot(
    val jpegBytes: ByteArray,
    val width: Int,
    val height: Int,
    val screenWidth: Int = 0,
    val screenHeight: Int = 0,
    val packageName: String,
    val imeVisible: Boolean,
    val snapshotId: String,
    val nodeCount: Int,
    val somApplied: Boolean,
    val gridApplied: Boolean = false
)

data class InstalledAppInfo(
    val packageName: String,
    val label: String
) {
    fun toJson(): JSONObject {
        return JSONObject()
            .put("package", packageName)
            .put("label", label)
    }
}

class ControlException(
    val httpStatus: Int,
    val code: String,
    override val message: String
) : Exception(message)
