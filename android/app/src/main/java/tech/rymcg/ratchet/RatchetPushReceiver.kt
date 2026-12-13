package tech.rymcg.ratchet

import android.content.Context
import android.os.Build
import android.util.Log
import org.unifiedpush.android.connector.MessagingReceiver

/**
 * UnifiedPush `MessagingReceiver` (connector 2.x signatures).
 *
 * - [onNewEndpoint]: completes a pending pairing, or rotates the endpoint of an
 *   already-paired device (background thread via `goAsync()`).
 * - [onMessage]: decrypts the RFC 8291 `aes128gcm` body and posts a notification.
 * - [onUnregistered]: best-effort `DELETE` of the device, then clears local state.
 * - [onRegistrationFailed]: broadcasts the failure to `PairActivity`.
 */
class RatchetPushReceiver : MessagingReceiver() {

    override fun onNewEndpoint(context: Context, endpoint: String, instance: String) {
        runAsync(context) { ctx -> handleNewEndpoint(ctx, endpoint) }
    }

    override fun onMessage(context: Context, message: ByteArray, instance: String) {
        runAsync(context) { ctx -> handleMessage(ctx, message) }
    }

    override fun onUnregistered(context: Context, instance: String) {
        runAsync(context) { ctx ->
            val origin = PushStore.getOrigin(ctx)
            val deviceId = PushStore.getDeviceId(ctx)
            val secret = PushStore.getDeviceSecret(ctx)
            if (origin != null && deviceId != null && secret != null) {
                try {
                    PushApiClient.unregister(origin, deviceId, secret)
                } catch (e: Exception) {
                    Log.w(TAG, "best-effort unregister failed", e)
                }
            }
            PushStore.clear(ctx)
            PushBackstopWorker.cancel(ctx)
        }
    }

    override fun onRegistrationFailed(context: Context, instance: String) {
        PairActivity.broadcastPairingFailed(context, "distributor registration failed")
        PushStore.clearPendingPair(context)
    }

    // --- handlers (background threads) ---------------------------------------

    private fun handleNewEndpoint(context: Context, endpoint: String) {
        val pendingCode = PushStore.getPendingPairCode(context)
        if (pendingCode != null) {
            val origin = PushStore.getPendingOrigin(context)
            val label = PushStore.getPendingLabel(context) ?: "Android"
            if (origin == null) {
                PushStore.clearPendingPair(context)
                return
            }
            try {
                completeRegistration(context, origin, pendingCode, label, endpoint)
                PushStore.clearPendingPair(context)
                PairActivity.broadcastPairingComplete(context, origin)
            } catch (e: Exception) {
                Log.e(TAG, "registration failed", e)
                PairActivity.broadcastPairingFailed(context, e.message ?: "registration failed")
            }
        } else if (PushStore.isPaired(context)) {
            rotateEndpoint(context, endpoint)
        }
    }

    private fun handleMessage(context: Context, message: ByteArray) {
        val uaPriv = PushStore.getUaPrivateKeyB64(context)
        val uaPub = PushStore.getUaPublicKeyB64(context)
        val auth = PushStore.getAuthSecretB64(context)
        if (uaPriv == null || uaPub == null || auth == null) {
            Log.w(TAG, "cannot decrypt: device credentials missing")
            return
        }
        val plain = PushCrypto.decrypt(
            message,
            Base64Url.decode(uaPriv),
            Base64Url.decode(uaPub),
            Base64Url.decode(auth),
        )
        val payload = PushPayload.fromJson(String(plain, Charsets.UTF_8))
        val speakingInWeb = BackgroundVoiceService.isTwaVisiblyInteractive(context) &&
            !payload.redacted &&
            payload.spokenText.isNotBlank()
        // Try launching the mediaPlayback FGS first (returns in <1ms). If FGS
        // succeeds, silence the tray notification so no chime competes with
        // speech. If FGS is denied on Android 15+, AudioHardening mutes non-FGS
        // background AudioTrack anyway — so let the normal notification chime
        // play instead of swallowing the alert into total silence.
        val eligibleForBgVoice = !speakingInWeb && BackgroundVoiceService.willSpeak(context, payload)
        val fgsStarted = eligibleForBgVoice &&
            BackgroundVoiceService.tryStartForegroundService(context, payload)
        val willSpeakInlineLegacy = eligibleForBgVoice && !fgsStarted && Build.VERSION.SDK_INT < 35
        NotificationHelper.show(
            context,
            payload,
            silent = fgsStarted || willSpeakInlineLegacy || speakingInWeb,
        )
        PushStore.markEventSeen(context, payload.id, payload.ts)
        if (willSpeakInlineLegacy) {
            BackgroundVoiceService.enqueue(context, payload)
        }
    }

    private fun completeRegistration(
        context: Context,
        origin: String,
        code: String,
        label: String,
        endpoint: String,
    ) {
        val (uaPub, uaPriv) = PushCrypto.generateKeyPair()
        val auth = PushCrypto.generateAuthSecret()
        val uaPubB64 = Base64Url.encode(uaPub)
        val uaPrivB64 = Base64Url.encode(uaPriv)
        val authB64 = Base64Url.encode(auth)

        val result = PushApiClient.register(origin, code, label, endpoint, uaPubB64, authB64)

        PushStore.setOrigin(context, origin)
        PushStore.setDeviceId(context, result.deviceId)
        PushStore.setDeviceSecret(context, result.deviceSecret)
        PushStore.setLabel(context, label)
        PushStore.setEndpoint(context, endpoint)
        PushStore.setUaPublicKeyB64(context, uaPubB64)
        PushStore.setUaPrivateKeyB64(context, uaPrivB64)
        PushStore.setAuthSecretB64(context, authB64)
        PushBackstopWorker.schedule(context)
    }

    private fun rotateEndpoint(context: Context, endpoint: String) {
        val origin = PushStore.getOrigin(context) ?: return
        val deviceId = PushStore.getDeviceId(context) ?: return
        val secret = PushStore.getDeviceSecret(context) ?: return
        val label = PushStore.getLabel(context) ?: "Android"
        val uaPub = PushStore.getUaPublicKeyB64(context) ?: return
        val auth = PushStore.getAuthSecretB64(context) ?: return

        try {
            val ok = PushApiClient.updateEndpoint(origin, deviceId, secret, endpoint, label, uaPub, auth)
            if (ok) PushStore.setEndpoint(context, endpoint)
        } catch (e: Exception) {
            Log.e(TAG, "endpoint rotation failed", e)
        }
    }

    // --- goAsync + background thread -----------------------------------------

    private fun runAsync(context: Context, block: (Context) -> Unit) {
        val pending = goAsync()
        val appContext = context.applicationContext
        Thread {
            try {
                block(appContext)
            } catch (e: Exception) {
                Log.e(TAG, "background work failed", e)
            } finally {
                pending.finish()
            }
        }.start()
    }

    private companion object {
        const val TAG = "RatchetPushReceiver"
    }
}
