package com.afinn.mass

import android.Manifest
import android.app.NotificationChannel
import android.app.NotificationManager
import android.app.PendingIntent
import android.content.Context
import android.content.Intent
import android.content.pm.PackageManager
import android.os.Build
import androidx.core.app.NotificationCompat
import androidx.core.content.ContextCompat
import java.util.concurrent.atomic.AtomicReference

/**
 * Posts a high-priority local notification when a MASS Run enters waiting_input
 * (ask_user) while the app is in the background (for example, when an Agent is
 * controlling another Android app and asks the user to confirm a high-risk action
 * or unlock the screen).
 */
object MassInteractionNotifier {
    private const val CHANNEL_ID = "mass_interaction_alerts"
    private const val NOTIFICATION_ID = 1002

    private val lastNotifiedCallId = AtomicReference("")

    fun notifyWaitingInput(
        context: Context,
        spaceId: String,
        agentId: String,
        session: SessionSummary?,
        interaction: PendingInteraction
    ) {
        val callId = interaction.callId.ifBlank { interaction.toolCallId }
        if (callId.isNotBlank() && lastNotifiedCallId.get() == callId) {
            return
        }
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.TIRAMISU) {
            val granted = ContextCompat.checkSelfPermission(
                context,
                Manifest.permission.POST_NOTIFICATIONS
            ) == PackageManager.PERMISSION_GRANTED
            if (!granted) return
        }

        ensureChannel(context)

        val firstQ = interaction.questions.firstOrNull()
        val title = firstQ?.header?.takeIf { it.isNotBlank() }?.let { "MASS 需要你的确认 · $it" }
            ?: "MASS 需要你的确认"
        val body = firstQ?.prompt?.takeIf { it.isNotBlank() }
            ?: "当前任务正在等待你回复后继续执行，点击返回会话。"

        val launchIntent = SessionChatActivity.buildIntent(
            context = context,
            spaceId = spaceId,
            agentId = agentId,
            agentName = session?.agentName.orEmpty(),
            session = session
        ).apply {
            flags = Intent.FLAG_ACTIVITY_SINGLE_TOP or
                Intent.FLAG_ACTIVITY_CLEAR_TOP or
                Intent.FLAG_ACTIVITY_NEW_TASK
        }
        val pendingIntent = PendingIntent.getActivity(
            context,
            NOTIFICATION_ID,
            launchIntent,
            PendingIntent.FLAG_UPDATE_CURRENT or PendingIntent.FLAG_IMMUTABLE
        )

        val notification = NotificationCompat.Builder(context, CHANNEL_ID)
            .setSmallIcon(R.drawable.ic_stat_mass)
            .setContentTitle(title)
            .setContentText(body)
            .setStyle(NotificationCompat.BigTextStyle().bigText(body))
            .setPriority(NotificationCompat.PRIORITY_HIGH)
            .setCategory(NotificationCompat.CATEGORY_MESSAGE)
            .setVisibility(NotificationCompat.VISIBILITY_PUBLIC)
            .setAutoCancel(true)
            .setDefaults(NotificationCompat.DEFAULT_ALL)
            .setContentIntent(pendingIntent)
            .build()

        val nm = context.getSystemService(NotificationManager::class.java)
        runCatching {
            nm.notify(NOTIFICATION_ID, notification)
            if (callId.isNotBlank()) {
                lastNotifiedCallId.set(callId)
            }
        }
    }

    fun cancel(context: Context, clearDedup: Boolean = false) {
        if (clearDedup) {
            lastNotifiedCallId.set("")
        }
        val nm = context.getSystemService(NotificationManager::class.java)
        runCatching { nm.cancel(NOTIFICATION_ID) }
    }

    private fun ensureChannel(context: Context) {
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.O) {
            val channel = NotificationChannel(
                CHANNEL_ID,
                "MASS 人工确认提醒",
                NotificationManager.IMPORTANCE_HIGH
            ).apply {
                description = "当后台运行的 Agent 发起 ask_user 问询或需要安全确认时立即提醒"
                enableVibration(true)
            }
            val nm = context.getSystemService(NotificationManager::class.java)
            nm.createNotificationChannel(channel)
        }
    }
}
