package tech.rymcg.ratchet

import android.app.NotificationChannel
import android.app.NotificationManager
import android.app.PendingIntent
import android.content.Context
import android.content.Intent
import android.net.Uri
import androidx.core.app.NotificationCompat
import java.time.Instant

/**
 * Notification channels + grouped notification posting. Maps each payload
 * `kind` to the channel specified in docs/android-twa.md §6.1.
 */
object NotificationHelper {
    const val CHANNEL_ALERTS = "ratchet_alerts"
    const val CHANNEL_ACTION = "ratchet_action"
    const val CHANNEL_REPLIES = "ratchet_replies"
    private const val GROUP_PREFIX = "ratchet-bot:"

    fun ensureChannels(context: Context) {
        val nm = context.getSystemService(NotificationManager::class.java) ?: return

        nm.createNotificationChannel(
            NotificationChannel(
                CHANNEL_ALERTS,
                context.getString(R.string.channel_alerts_name),
                NotificationManager.IMPORTANCE_HIGH,
            ).apply { description = context.getString(R.string.channel_alerts_desc) },
        )
        nm.createNotificationChannel(
            NotificationChannel(
                CHANNEL_ACTION,
                context.getString(R.string.channel_action_name),
                NotificationManager.IMPORTANCE_HIGH,
            ).apply { description = context.getString(R.string.channel_action_desc) },
        )
        nm.createNotificationChannel(
            NotificationChannel(
                CHANNEL_REPLIES,
                context.getString(R.string.channel_replies_name),
                NotificationManager.IMPORTANCE_DEFAULT,
            ).apply { description = context.getString(R.string.channel_replies_desc) },
        )
    }

    fun show(context: Context, payload: PushPayload, silent: Boolean = false) {
        ensureChannels(context)
        val nm = context.getSystemService(NotificationManager::class.java) ?: return

        val origin = RatchetConfig.currentOrigin(context) ?: return
        val deepUrl = if (payload.deepLink.startsWith("http")) {
            payload.deepLink
        } else {
            origin + payload.deepLink
        }

        val intent = Intent(context, RatchetTwaActivity::class.java).apply {
            action = Intent.ACTION_VIEW
            data = Uri.parse(deepUrl)
            addFlags(Intent.FLAG_ACTIVITY_NEW_TASK)
        }
        val contentIntent = PendingIntent.getActivity(
            context,
            payload.id.hashCode(),
            intent,
            PendingIntent.FLAG_UPDATE_CURRENT or PendingIntent.FLAG_IMMUTABLE,
        )

        val channelId: String
        val groupKey: String?
        when (payload.kind) {
            "alert" -> {
                channelId = CHANNEL_ALERTS
                groupKey = null
            }
            "interview", "secret", "approval" -> {
                channelId = CHANNEL_ACTION
                groupKey = null
            }
            else -> {
                channelId = CHANNEL_REPLIES
                groupKey = GROUP_PREFIX + payload.botId
            }
        }

        val title = payload.title.ifBlank { context.getString(R.string.app_name) }
        val builder = NotificationCompat.Builder(context, channelId)
            .setSmallIcon(R.drawable.ic_stat_ratchet)
            .setContentTitle(title)
            .setContentText(payload.body)
            .setStyle(NotificationCompat.BigTextStyle().bigText(payload.body))
            .setAutoCancel(true)
            .setContentIntent(contentIntent)
            .setWhen(parseTimestamp(payload.ts))
            .setPriority(NotificationCompat.PRIORITY_DEFAULT)
            .setCategory(NotificationCompat.CATEGORY_MESSAGE)

        if (silent) builder.setSilent(true)
        if (groupKey != null) builder.setGroup(groupKey)

        nm.notify(payload.id.hashCode(), builder.build())

        if (groupKey != null) {
            postGroupSummary(context, nm, channelId, groupKey, title, contentIntent)
        }
    }

    private fun postGroupSummary(
        context: Context,
        nm: NotificationManager,
        channelId: String,
        groupKey: String,
        title: String,
        contentIntent: PendingIntent,
    ) {
        val active = nm.activeNotifications
        val count = active.count { it.notification?.group == groupKey }
        if (count <= 1) return

        val summary = NotificationCompat.Builder(context, channelId)
            .setSmallIcon(R.drawable.ic_stat_ratchet)
            .setContentTitle(title)
            .setContentText(context.getString(R.string.channel_replies_name))
            .setStyle(NotificationCompat.InboxStyle().setSummaryText("$count"))
            .setGroup(groupKey)
            .setGroupSummary(true)
            .setSilent(true)
            .setAutoCancel(true)
            .setContentIntent(contentIntent)
            .build()
        nm.notify(groupKey.hashCode(), summary)
    }

    private fun parseTimestamp(ts: String): Long {
        if (ts.isBlank()) return System.currentTimeMillis()
        return try {
            Instant.parse(ts).toEpochMilli()
        } catch (e: Exception) {
            System.currentTimeMillis()
        }
    }
}
