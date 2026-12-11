package com.afinn.mass.control

import android.Manifest
import android.app.NotificationChannel
import android.app.NotificationManager
import android.app.PendingIntent
import android.content.Context
import android.content.Intent
import android.content.pm.PackageManager
import android.os.Build
import androidx.core.app.NotificationCompat
import androidx.core.app.NotificationManagerCompat
import androidx.core.content.ContextCompat
import com.afinn.mass.R
import org.json.JSONObject
import java.util.concurrent.atomic.AtomicInteger

/**
 * Posts and cancels local Android notifications on behalf of `android-ctl notify`.
 * Notifications are isolated under the `mass_ctl:` tag namespace so they can never
 * collide with MassServerService (id=1001) or MassInteractionNotifier (id=1002).
 */
object DeviceNotifier {
    private const val TAG_PREFIX = "mass_ctl:"
    private const val LEGACY_CHANNEL_DEFAULT = "mass_agent_alerts_default"
    private const val CHANNEL_DEFAULT = "mass_agent_alerts_default_v2"
    private const val CHANNEL_HIGH = "mass_agent_alerts_high"
    private const val CHANNEL_LOW = "mass_agent_alerts_low"
    private const val TAGGED_DEFAULT_ID = 2000

    private val nextAutoId = AtomicInteger(2001)

    fun areNotificationsEnabled(context: Context): Boolean {
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.TIRAMISU) {
            val granted = ContextCompat.checkSelfPermission(
                context,
                Manifest.permission.POST_NOTIFICATIONS
            ) == PackageManager.PERMISSION_GRANTED
            if (!granted) return false
        }
        return runCatching {
            NotificationManagerCompat.from(context).areNotificationsEnabled()
        }.getOrDefault(true)
    }

    fun send(
        context: Context,
        title: String,
        body: String,
        priority: String = "default",
        tag: String = "",
        explicitId: Int? = null,
        ongoing: Boolean = false,
        autoCancel: Boolean = true
    ): JSONObject {
        val cleanTitle = title.trim()
        val cleanBody = body.trim()
        if (cleanTitle.isEmpty() && cleanBody.isEmpty()) {
            throw ControlException(400, "bad_request", "Provide at least one of 'title' or 'body'.")
        }
        if (!areNotificationsEnabled(context)) {
            throw ControlException(
                403,
                "notification_permission_denied",
                "Android notifications are disabled or POST_NOTIFICATIONS is not granted for MASS. Ask the user to enable notifications for MASS in Android Settings."
            )
        }

        val normalizedPriority = when (priority.trim().lowercase()) {
            "", "default", "normal" -> "default"
            "high", "urgent", "max" -> "high"
            "low", "silent", "min" -> "low"
            else -> throw ControlException(
                400,
                "bad_request",
                "Unsupported priority '$priority'. Expected low|default|high."
            )
        }

        val channelId = ensureChannel(context, normalizedPriority)
        val cleanTag = tag.trim().take(64)
        val fullTag = TAG_PREFIX + cleanTag.ifEmpty { "default" }
        val notifId = when {
            explicitId != null -> {
                if (explicitId <= 0) {
                    throw ControlException(400, "bad_request", "'id' must be a positive integer.")
                }
                explicitId
            }
            cleanTag.isNotEmpty() -> TAGGED_DEFAULT_ID
            else -> nextAutoId.getAndIncrement()
        }

        val displayTitle = cleanTitle.ifEmpty { "MASS 通知" }
        val launchIntent = context.packageManager.getLaunchIntentForPackage(context.packageName)?.apply {
            addFlags(
                Intent.FLAG_ACTIVITY_NEW_TASK or
                    Intent.FLAG_ACTIVITY_RESET_TASK_IF_NEEDED
            )
        }
        val pendingIntent = launchIntent?.let {
            PendingIntent.getActivity(
                context,
                (fullTag.hashCode() * 31) xor notifId,
                it,
                PendingIntent.FLAG_UPDATE_CURRENT or PendingIntent.FLAG_IMMUTABLE
            )
        }

        val compatPriority = when (normalizedPriority) {
            "high" -> NotificationCompat.PRIORITY_HIGH
            "low" -> NotificationCompat.PRIORITY_LOW
            else -> NotificationCompat.PRIORITY_DEFAULT
        }

        val builder = NotificationCompat.Builder(context, channelId)
            .setSmallIcon(R.drawable.ic_stat_mass)
            .setContentTitle(displayTitle)
            .setPriority(compatPriority)
            .setCategory(NotificationCompat.CATEGORY_MESSAGE)
            .setVisibility(NotificationCompat.VISIBILITY_PUBLIC)
            .setOngoing(ongoing)
            .setAutoCancel(autoCancel && !ongoing)

        if (cleanBody.isNotEmpty()) {
            builder.setContentText(cleanBody)
            builder.setStyle(NotificationCompat.BigTextStyle().bigText(cleanBody))
        }
        if (normalizedPriority == "high" || normalizedPriority == "default") {
            builder.setDefaults(NotificationCompat.DEFAULT_ALL)
        }
        if (pendingIntent != null) {
            builder.setContentIntent(pendingIntent)
        }

        val nm = context.getSystemService(NotificationManager::class.java)
        try {
            nm.notify(fullTag, notifId, builder.build())
        } catch (t: Throwable) {
            throw ControlException(500, "notify_failed", t.message ?: "Failed to post notification.")
        }

        return JSONObject().apply {
            put("ok", true)
            put("id", notifId)
            if (cleanTag.isNotEmpty()) put("tag", cleanTag)
            put("priority", normalizedPriority)
            put("title", displayTitle)
            put("body_length", cleanBody.length)
            put("ongoing", ongoing)
        }
    }

    fun cancel(
        context: Context,
        explicitId: Int? = null,
        tag: String = "",
        cancelAll: Boolean = false
    ): JSONObject {
        val nm = context.getSystemService(NotificationManager::class.java)
        val cleanTag = tag.trim().take(64)
        var cancelledCount = 0

        if (cancelAll || (explicitId == null && cleanTag.isEmpty())) {
            if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.M) {
                val active = runCatching { nm.activeNotifications }.getOrNull().orEmpty()
                for (sbn in active) {
                    val sbnTag = sbn.tag ?: continue
                    if (sbnTag.startsWith(TAG_PREFIX)) {
                        runCatching { nm.cancel(sbnTag, sbn.id) }
                        cancelledCount++
                    }
                }
            }
            return JSONObject().apply {
                put("ok", true)
                put("all", true)
                put("cancelled", cancelledCount)
            }
        }

        val fullTag = TAG_PREFIX + cleanTag.ifEmpty { "default" }
        if (explicitId != null) {
            if (explicitId <= 0) {
                throw ControlException(400, "bad_request", "'id' must be a positive integer.")
            }
            runCatching { nm.cancel(fullTag, explicitId) }
            cancelledCount = 1
        } else {
            // Cancel by tag: clear both the default tagged ID and any active notifications with this tag.
            runCatching { nm.cancel(fullTag, TAGGED_DEFAULT_ID) }
            if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.M) {
                val active = runCatching { nm.activeNotifications }.getOrNull().orEmpty()
                for (sbn in active) {
                    if (sbn.tag == fullTag) {
                        runCatching { nm.cancel(fullTag, sbn.id) }
                        cancelledCount++
                    }
                }
            }
            if (cancelledCount == 0) cancelledCount = 1
        }

        return JSONObject().apply {
            put("ok", true)
            if (explicitId != null) put("id", explicitId)
            if (cleanTag.isNotEmpty()) put("tag", cleanTag)
            put("cancelled", cancelledCount)
        }
    }

    private fun ensureChannel(context: Context, priority: String): String {
        val (channelId, name, desc, importance, vibrate) = when (priority) {
            "high" -> ChannelSpec(
                CHANNEL_HIGH,
                "MASS 重要提醒",
                "来自 MASS 助手的高优先级提醒通知",
                NotificationManager.IMPORTANCE_HIGH,
                true
            )
            "low" -> ChannelSpec(
                CHANNEL_LOW,
                "MASS 静默通知",
                "来自 MASS 助手的低优先级静默通知",
                NotificationManager.IMPORTANCE_LOW,
                false
            )
            else -> ChannelSpec(
                CHANNEL_DEFAULT,
                "MASS 助手通知",
                "来自 MASS 助手的常规任务与消息通知",
                NotificationManager.IMPORTANCE_DEFAULT,
                true
            )
        }
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.O) {
            val nm = context.getSystemService(NotificationManager::class.java)
            if (channelId == CHANNEL_DEFAULT) {
                // Remove pre-vibration channel so updated vibration settings take effect immediately.
                runCatching { nm.deleteNotificationChannel(LEGACY_CHANNEL_DEFAULT) }
            }
            if (nm.getNotificationChannel(channelId) == null) {
                val channel = NotificationChannel(channelId, name, importance).apply {
                    description = desc
                    enableVibration(vibrate)
                }
                nm.createNotificationChannel(channel)
            }
        }
        return channelId
    }

    private data class ChannelSpec(
        val id: String,
        val name: String,
        val description: String,
        val importance: Int,
        val vibrate: Boolean
    )
}
