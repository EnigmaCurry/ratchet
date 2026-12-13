package tech.rymcg.ratchet

import android.app.NotificationChannel
import android.app.NotificationManager
import android.app.Service
import android.content.Context
import android.content.Intent
import android.content.pm.ServiceInfo
import android.media.AudioAttributes
import android.media.AudioDeviceInfo
import android.media.AudioFocusRequest
import android.media.AudioFormat
import android.media.AudioManager
import android.media.AudioTrack
import android.os.Build
import android.os.IBinder
import android.os.PowerManager
import android.speech.tts.TextToSpeech
import android.speech.tts.UtteranceProgressListener
import android.util.Log
import androidx.core.app.NotificationCompat
import androidx.core.app.ServiceCompat
import androidx.core.content.ContextCompat
import java.time.Instant
import java.util.UUID
import java.util.concurrent.CountDownLatch
import java.util.concurrent.LinkedBlockingQueue
import java.util.concurrent.TimeUnit
import java.util.concurrent.atomic.AtomicBoolean

/**
 * Short-lived `mediaPlayback` foreground service that announces incoming push
 * voice summaries while the phone is locked/asleep or Ratchet is backgrounded.
 *
 * Strategy (Option C):
 * 1. Primary: streams 16-bit mono PCM in the bot's Phonon voice from the
 *    generic `POST /api/push/device/{id}/tts` endpoint directly into an
 *    [AudioTrack] with transient ducking audio focus.
 * 2. Fallback: if Phonon fails or times out (e.g. tunnel / offline / TTS
 *    unconfigured), automatically falls back to Android's on-device
 *    [TextToSpeech] engine using the already-decrypted summary text.
 *
 * Guardrails:
 * - Honors the user's mode (`headphones` default, `always`, `off`).
 * - Skips whenever Ratchet's TWA is visibly open on screen (avoids double TTS).
 * - Skips during Do Not Disturb, active phone calls, and Silent/Vibrate mode
 *   (when not wearing headphones).
 * - Stops itself automatically as soon as the queue drains.
 */
class BackgroundVoiceService : Service() {

    private data class Announcement(
        val text: String,
        val voice: String,
        val botName: String,
        val force: Boolean = false,
        val enqueuedAtMs: Long = System.currentTimeMillis(),
    )

    private val queue = LinkedBlockingQueue<Announcement>()
    private val workerRunning = AtomicBoolean(false)
    private var localTts: TextToSpeech? = null

    override fun onBind(intent: Intent?): IBinder? = null

    override fun onStartCommand(intent: Intent?, flags: Int, startId: Int): Int {
        ensureServiceChannel()
        val notif = NotificationCompat.Builder(this, CHANNEL_SPEAKING)
            .setSmallIcon(R.drawable.ic_stat_ratchet)
            .setContentTitle(getString(R.string.voice_service_notif_title))
            .setContentText(getString(R.string.voice_service_notif_text))
            .setPriority(NotificationCompat.PRIORITY_LOW)
            .setSilent(true)
            .setOngoing(true)
            .build()
        try {
            ServiceCompat.startForeground(
                this,
                NOTIF_ID,
                notif,
                ServiceInfo.FOREGROUND_SERVICE_TYPE_MEDIA_PLAYBACK,
            )
        } catch (e: Exception) {
            Log.w(TAG, "startForeground failed", e)
            stopSelf()
            return START_NOT_STICKY
        }

        val text = intent?.getStringExtra(EXTRA_TEXT)?.trim().orEmpty()
        val voice = intent?.getStringExtra(EXTRA_VOICE)?.trim().orEmpty()
        val botName = intent?.getStringExtra(EXTRA_BOT_NAME)?.trim().orEmpty()
        val forceSpeak = intent?.getBooleanExtra(EXTRA_FORCE, false) ?: false
        if (text.isNotEmpty()) {
            // Bound queue so a burst of notifications never speaks endlessly.
            while (queue.size >= MAX_QUEUE_SIZE) {
                queue.poll()
            }
            queue.offer(Announcement(text = text, voice = voice, botName = botName, force = forceSpeak))
        }

        if (workerRunning.compareAndSet(false, true)) {
            Thread({ drainQueue() }, "RatchetBgVoice").start()
        }
        return START_NOT_STICKY
    }

    override fun onDestroy() {
        try {
            localTts?.stop()
            localTts?.shutdown()
        } catch (_: Exception) {
            // ignore
        }
        localTts = null
        super.onDestroy()
    }

    private fun drainQueue() {
        val pm = getSystemService(Context.POWER_SERVICE) as? PowerManager
        val wakeLock = pm?.newWakeLock(PowerManager.PARTIAL_WAKE_LOCK, "ratchet:BgVoice")
        try {
            wakeLock?.acquire(MAX_WAKELOCK_MS)
            while (true) {
                val item = queue.poll(300, TimeUnit.MILLISECONDS) ?: break
                if (System.currentTimeMillis() - item.enqueuedAtMs > MAX_LIVE_AGE_MS) continue
                if (!item.force && !shouldSpeakNow(this)) continue
                speakOne(item)
            }
        } catch (e: Exception) {
            Log.w(TAG, "background voice drain failed", e)
        } finally {
            workerRunning.set(false)
            try {
                if (wakeLock?.isHeld == true) wakeLock.release()
            } catch (_: Exception) {
                // ignore
            }
            // If a new item arrived right before we released workerRunning, restart drain.
            if (queue.isNotEmpty() && workerRunning.compareAndSet(false, true)) {
                Thread({ drainQueue() }, "RatchetBgVoice").start()
            } else {
                stopForeground(STOP_FOREGROUND_REMOVE)
                stopSelf()
            }
        }
    }

    private fun speakOne(item: Announcement) {
        val am = getSystemService(Context.AUDIO_SERVICE) as? AudioManager ?: return
        val attrs = speechAudioAttributes()
        val focusReq = AudioFocusRequest.Builder(AudioManager.AUDIOFOCUS_GAIN_TRANSIENT_MAY_DUCK)
            .setAudioAttributes(attrs)
            .setAcceptsDelayedFocusGain(false)
            .setOnAudioFocusChangeListener { /* short transient announcement */ }
            .build()

        val focusResult = am.requestAudioFocus(focusReq)
        if (focusResult != AudioManager.AUDIOFOCUS_REQUEST_GRANTED) {
            Log.d(TAG, "audio focus not granted ($focusResult); skipping announcement")
            return
        }
        try {
            val spokeRemote = tryPlayPhononStream(item, attrs)
            if (!spokeRemote) {
                val fallbackText = if (item.botName.isNotBlank() &&
                    !item.text.startsWith(item.botName, ignoreCase = true)
                ) {
                    "${item.botName}. ${item.text}"
                } else {
                    item.text
                }
                speakLocalTts(fallbackText, attrs)
            }
        } finally {
            am.abandonAudioFocusRequest(focusReq)
        }
    }

    /**
     * Streams Phonon 16-bit mono PCM from `POST /api/push/device/{id}/tts`
     * directly into an [AudioTrack]. Returns true if audio bytes were played.
     */
    private fun tryPlayPhononStream(item: Announcement, attrs: AudioAttributes): Boolean {
        val origin = PushStore.getOrigin(this) ?: return false
        val deviceId = PushStore.getDeviceId(this) ?: return false
        val secret = PushStore.getDeviceSecret(this) ?: return false

        var track: AudioTrack? = null
        return try {
            PushApiClient.streamTts(origin, deviceId, secret, item.text, item.voice).use { stream ->
                val sampleRate = stream.sampleRateHz
                val minBuf = AudioTrack.getMinBufferSize(
                    sampleRate,
                    AudioFormat.CHANNEL_OUT_MONO,
                    AudioFormat.ENCODING_PCM_16BIT,
                ).coerceAtLeast(4096)
                val bufSize = (minBuf * 2).coerceAtLeast(8192)

                val audioTrack = AudioTrack.Builder()
                    .setAudioAttributes(attrs)
                    .setAudioFormat(
                        AudioFormat.Builder()
                            .setEncoding(AudioFormat.ENCODING_PCM_16BIT)
                            .setSampleRate(sampleRate)
                            .setChannelMask(AudioFormat.CHANNEL_OUT_MONO)
                            .build(),
                    )
                    .setBufferSizeInBytes(bufSize)
                    .setTransferMode(AudioTrack.MODE_STREAM)
                    .build()
                track = audioTrack

                val readBuf = ByteArray(4096)
                var hasCarry = false
                var carryByte: Byte = 0
                var totalBytes = 0L
                var started = false

                while (true) {
                    val n = stream.body.read(readBuf)
                    if (n <= 0) break

                    // Maintain strict 2-byte PCM16 frame alignment across HTTP chunks.
                    val chunk: ByteArray
                    val chunkLen: Int
                    if (hasCarry) {
                        chunk = ByteArray(n + 1)
                        chunk[0] = carryByte
                        System.arraycopy(readBuf, 0, chunk, 1, n)
                        chunkLen = n + 1
                        hasCarry = false
                    } else {
                        chunk = readBuf
                        chunkLen = n
                    }

                    val evenLen = chunkLen and 1.inv()
                    if (chunkLen != evenLen) {
                        carryByte = chunk[evenLen]
                        hasCarry = true
                    }
                    if (evenLen <= 0) continue

                    if (!started) {
                        audioTrack.play()
                        started = true
                    }
                    var offset = 0
                    while (offset < evenLen) {
                        val written = audioTrack.write(chunk, offset, evenLen - offset)
                        if (written < 0) {
                            throw IllegalStateException("AudioTrack.write failed: $written")
                        }
                        offset += written
                        totalBytes += written
                    }
                }

                if (started && totalBytes > 0) {
                    // Wait briefly for the final audio buffer to drain before releasing focus.
                    val bytesPerMs = (sampleRate * 2) / 1000
                    val drainMs = (bufSize / bytesPerMs.coerceAtLeast(1)).toLong().coerceIn(150L, 600L)
                    try {
                        Thread.sleep(drainMs)
                    } catch (_: InterruptedException) {
                        // ignore
                    }
                    audioTrack.stop()
                    true
                } else {
                    false
                }
            }
        } catch (e: Exception) {
            Log.w(TAG, "Phonon TTS stream failed, falling back to local TTS: ${e.message}")
            false
        } finally {
            try {
                track?.release()
            } catch (_: Exception) {
                // ignore
            }
        }
    }

    /** Fallback: Android's built-in on-device TextToSpeech engine. */
    private fun speakLocalTts(text: String, attrs: AudioAttributes) {
        val tts = ensureLocalTts() ?: return
        val utteranceId = UUID.randomUUID().toString()
        val done = CountDownLatch(1)
        tts.setAudioAttributes(attrs)
        tts.setOnUtteranceProgressListener(object : UtteranceProgressListener() {
            override fun onStart(id: String?) {}
            override fun onDone(id: String?) {
                if (id == utteranceId) done.countDown()
            }
            @Deprecated("Deprecated in Android API")
            override fun onError(id: String?) {
                if (id == utteranceId) done.countDown()
            }
            override fun onError(id: String?, errorCode: Int) {
                if (id == utteranceId) done.countDown()
            }
        })
        val res = tts.speak(text, TextToSpeech.QUEUE_FLUSH, null, utteranceId)
        if (res == TextToSpeech.SUCCESS) {
            done.await(25, TimeUnit.SECONDS)
        }
    }

    private fun ensureLocalTts(): TextToSpeech? {
        localTts?.let { return it }
        val ready = CountDownLatch(1)
        var ok = false
        var instance: TextToSpeech? = null
        instance = TextToSpeech(applicationContext) { status ->
            ok = (status == TextToSpeech.SUCCESS)
            ready.countDown()
        }
        ready.await(4, TimeUnit.SECONDS)
        if (!ok) {
            try {
                instance.shutdown()
            } catch (_: Exception) {
                // ignore
            }
            return null
        }
        localTts = instance
        return instance
    }

    // Use USAGE_MEDIA (standard Media volume stream) rather than USAGE_ASSISTANT
    // (whose hidden volume slider only appears while actively speaking), so the
    // user can adjust volume anytime with the regular Android Media slider and
    // it matches the web UI's TTS volume.
    private fun speechAudioAttributes(): AudioAttributes =
        AudioAttributes.Builder()
            .setUsage(AudioAttributes.USAGE_MEDIA)
            .setContentType(AudioAttributes.CONTENT_TYPE_SPEECH)
            .build()

    private fun ensureServiceChannel() {
        val nm = getSystemService(NotificationManager::class.java) ?: return
        nm.createNotificationChannel(
            NotificationChannel(
                CHANNEL_SPEAKING,
                getString(R.string.channel_voice_service_name),
                NotificationManager.IMPORTANCE_LOW,
            ).apply {
                description = getString(R.string.channel_voice_service_desc)
                setShowBadge(false)
            },
        )
    }

    companion object {
        private const val TAG = "BackgroundVoiceService"
        private const val CHANNEL_SPEAKING = "ratchet_voice_playback"
        private const val NOTIF_ID = 4201
        private const val MAX_QUEUE_SIZE = 4
        private const val MAX_WAKELOCK_MS = 45_000L
        private const val MAX_LIVE_AGE_MS = 60_000L

        private const val EXTRA_TEXT = "tech.rymcg.ratchet.extra.VOICE_TEXT"
        private const val EXTRA_VOICE = "tech.rymcg.ratchet.extra.VOICE_NAME"
        private const val EXTRA_BOT_NAME = "tech.rymcg.ratchet.extra.VOICE_BOT_NAME"
        private const val EXTRA_FORCE = "tech.rymcg.ratchet.extra.VOICE_FORCE"

        /** Plays a short test phrase immediately (for dialing in Media volume in settings). */
        fun speakTest(context: Context) {
            val intent = Intent(context, BackgroundVoiceService::class.java).apply {
                putExtra(EXTRA_TEXT, "Ratchet background voice test. Volume follows your Android Media slider.")
                putExtra(EXTRA_VOICE, "")
                putExtra(EXTRA_BOT_NAME, "")
                putExtra(EXTRA_FORCE, true)
            }
            try {
                ContextCompat.startForegroundService(context, intent)
            } catch (e: Exception) {
                Log.w(TAG, "could not start BackgroundVoiceService test", e)
            }
        }

        /**
         * Enqueues a background spoken announcement if the notification is live
         * (not backlog flushed after reconnect) and the user's mode + device
         * state (headphones, DND, ringer, call, TWA visibility) allow speaking.
         *
         * @return true if background speech was started (so the caller can
         *         post the tray notification silently instead of playing a
         *         competing notification chime over the speech).
         */
        fun enqueue(context: Context, payload: PushPayload): Boolean {
            if (payload.redacted || payload.spokenText.isBlank()) return false
            if (isPayloadStale(payload.ts)) return false
            if (!shouldSpeakNow(context)) return false

            val intent = Intent(context, BackgroundVoiceService::class.java).apply {
                putExtra(EXTRA_TEXT, payload.spokenText)
                putExtra(EXTRA_VOICE, payload.ttsVoice)
                putExtra(EXTRA_BOT_NAME, payload.botName)
            }
            return try {
                ContextCompat.startForegroundService(context, intent)
                true
            } catch (e: Exception) {
                Log.w(TAG, "could not start BackgroundVoiceService (check battery unrestricted)", e)
                false
            }
        }

        fun shouldSpeakNow(context: Context): Boolean {
            val mode = PushStore.getVoiceAnnounceMode(context)
            if (mode == PushStore.VOICE_MODE_OFF) return false

            // Avoid double-speaking when Ratchet's TWA is already visibly open.
            if (TwaPostMessageBridge.isTwaVisible()) return false

            val nm = context.getSystemService(NotificationManager::class.java)
            if (nm != null) {
                val filter = nm.currentInterruptionFilter
                if (filter != NotificationManager.INTERRUPTION_FILTER_ALL &&
                    filter != NotificationManager.INTERRUPTION_FILTER_UNKNOWN
                ) {
                    return false
                }
            }

            val am = context.getSystemService(Context.AUDIO_SERVICE) as? AudioManager ?: return false
            if (am.mode == AudioManager.MODE_IN_CALL ||
                am.mode == AudioManager.MODE_IN_COMMUNICATION ||
                am.mode == AudioManager.MODE_RINGTONE
            ) {
                return false
            }

            val headphones = hasHeadphonesConnected(am)
            if (mode == PushStore.VOICE_MODE_HEADPHONES) {
                return headphones
            }

            // VOICE_MODE_ALWAYS: still respect Silent / Vibrate when using phone speaker.
            if (!headphones && am.ringerMode != AudioManager.RINGER_MODE_NORMAL) {
                return false
            }
            return true
        }

        private fun isPayloadStale(ts: String): Boolean {
            if (ts.isBlank()) return false
            return try {
                val ageMs = System.currentTimeMillis() - Instant.parse(ts).toEpochMilli()
                ageMs > MAX_LIVE_AGE_MS
            } catch (_: Exception) {
                false
            }
        }

        private fun hasHeadphonesConnected(am: AudioManager): Boolean {
            val outputs = am.getDevices(AudioManager.GET_DEVICES_OUTPUTS)
            for (dev in outputs) {
                when (dev.type) {
                    AudioDeviceInfo.TYPE_WIRED_HEADSET,
                    AudioDeviceInfo.TYPE_WIRED_HEADPHONES,
                    AudioDeviceInfo.TYPE_USB_HEADSET,
                    AudioDeviceInfo.TYPE_BLUETOOTH_A2DP,
                    AudioDeviceInfo.TYPE_BLUETOOTH_SCO,
                    -> return true
                    else -> {
                        if (Build.VERSION.SDK_INT >= 28 && dev.type == AudioDeviceInfo.TYPE_HEARING_AID) {
                            return true
                        }
                        if (Build.VERSION.SDK_INT >= 31 && (
                                dev.type == AudioDeviceInfo.TYPE_BLE_HEADSET ||
                                    dev.type == AudioDeviceInfo.TYPE_BLE_SPEAKER
                                )
                        ) {
                            return true
                        }
                    }
                }
            }
            return false
        }
    }
}
