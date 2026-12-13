package tech.rymcg.ratchet

import android.content.Context
import androidx.work.Constraints
import androidx.work.ExistingPeriodicWorkPolicy
import androidx.work.NetworkType
import androidx.work.PeriodicWorkRequestBuilder
import androidx.work.WorkManager
import androidx.work.Worker
import androidx.work.WorkerParameters
import java.io.IOException
import java.util.concurrent.TimeUnit

/**
 * Hourly backstop: if `ntfy` (or another distributor) silently stops delivering
 * UnifiedPush broadcasts, poll `GET /api/push/device/{id}/check` so the user
 * never goes all day missing a bot message.
 */
class PushBackstopWorker(appContext: Context, params: WorkerParameters) :
    Worker(appContext, params) {

    override fun doWork(): Result {
        val ctx = applicationContext
        val origin = PushStore.getOrigin(ctx) ?: return Result.success()
        val deviceId = PushStore.getDeviceId(ctx) ?: return Result.success()
        val secret = PushStore.getDeviceSecret(ctx) ?: return Result.success()

        val lastId = PushStore.getLastSeenEventId(ctx)
        val lastAt = PushStore.getLastSeenEventAt(ctx)

        return try {
            val check = PushApiClient.checkLatestEvent(origin, deviceId, secret, lastId, lastAt)
            if (check.hasEvent && check.payload != null &&
                check.eventId != null && check.eventId != lastId
            ) {
                NotificationHelper.show(ctx, check.payload)
                PushStore.markEventSeen(ctx, check.eventId, check.eventAt ?: check.payload.ts)
            }
            Result.success()
        } catch (e: PushApiException) {
            // 401/404: device no longer valid on the server — stop retrying.
            if (e.statusCode == 401 || e.statusCode == 404) Result.success() else Result.retry()
        } catch (e: IOException) {
            Result.retry()
        } catch (e: Exception) {
            Result.retry()
        }
    }

    companion object {
        private const val UNIQUE_NAME = "ratchet_push_backstop"

        /** Schedules the hourly backstop; idempotent (KEEP policy). */
        fun schedule(context: Context) {
            val request = PeriodicWorkRequestBuilder<PushBackstopWorker>(1, TimeUnit.HOURS)
                .setConstraints(
                    Constraints.Builder()
                        .setRequiredNetworkType(NetworkType.CONNECTED)
                        .build(),
                )
                .build()
            WorkManager.getInstance(context).enqueueUniquePeriodicWork(
                UNIQUE_NAME,
                ExistingPeriodicWorkPolicy.KEEP,
                request,
            )
        }

        fun cancel(context: Context) {
            WorkManager.getInstance(context).cancelUniqueWork(UNIQUE_NAME)
        }
    }
}
