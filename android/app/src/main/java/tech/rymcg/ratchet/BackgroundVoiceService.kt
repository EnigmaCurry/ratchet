package tech.rymcg.ratchet

import android.app.KeyguardManager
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
import android.os.Handler
import android.os.IBinder
import android.os.Looper
import android.os.PowerManager
import android.speech.tts.TextToSpeech
import android.speech.tts.UtteranceProgressListener
import android.util.Log
import androidx.core.app.NotificationCompat
import androidx.core.app.ServiceCompat
import androidx.core.content.ContextCompat
import java.io.BufferedReader
import java.io.InputStreamReader
import java.time.Instant
import java.util.UUID
import java.util.concurrent.CountDownLatch
import java.util.concurrent.Executors
import java.util.concurrent.LinkedBlockingQueue
import java.util.concurrent.TimeUnit
import java.util.concurrent.atomic.AtomicBoolean

/**
 * Short-lived `mediaPlayback` foreground service that announces incoming push
 * voice summaries while the phone is locked/asleep or Ratchet is backgrounded,
 * and also drives the looping Harvard-sentences Voice Demo in Settings so the
 * user can adjust Android's dedicated Assistant volume stream anytime.
 *
 * Audio routing:
 * - Uses `AudioAttributes.USAGE_ASSISTANT` + `CONTENT_TYPE_SPEECH` so Ratchet's
 *   voice volume is independent of Media/Music volume, with transient ducking
 *   audio focus (`AUDIOFOCUS_GAIN_TRANSIENT_MAY_DUCK`).
 *
 * Strategy (Option C):
 * 1. Primary: streams 16-bit mono PCM in the bot's Phonon voice from the
 *    generic `POST /api/push/device/{id}/tts` endpoint directly into an
 *    [AudioTrack].
 * 2. Fallback: if Phonon fails/times out (or the device isn't paired yet),
 *    automatically falls back to Android's on-device [TextToSpeech] engine.
 */
class BackgroundVoiceService : Service() {

    private data class Announcement(
        val text: String,
        val voice: String,
        val botId: String = "",
        val botName: String,
        val force: Boolean = false,
        val foreground: Boolean = false,
        val enqueuedAtMs: Long = System.currentTimeMillis(),
    )

    private val queue = LinkedBlockingQueue<Announcement>()
    private val workerRunning = AtomicBoolean(false)
    private var localTts: TextToSpeech? = null

    @Volatile
    private var activeTrack: AudioTrack? = null

    @Volatile
    private var activeStream: TtsStream? = null

    @Volatile
    private var activeLocalLatch: CountDownLatch? = null

    override fun onBind(intent: Intent?): IBinder? = null

    override fun onStartCommand(intent: Intent?, flags: Int, startId: Int): Int {
        val action = intent?.action

        if (action == ACTION_STOP_DEMO) {
            stopDemoLoopInternal()
            if (queue.isEmpty() && !workerRunning.get()) {
                stopForeground(STOP_FOREGROUND_REMOVE)
                stopSelf()
            }
            return START_NOT_STICKY
        }

        if (action == ACTION_STOP_ALL) {
            queue.clear()
            stopDemoLoopInternal()
            TwaPostMessageBridge.sendTtsState(speaking = false)
            if (!workerRunning.get()) {
                stopForeground(STOP_FOREGROUND_REMOVE)
                stopSelf()
            }
            return START_NOT_STICKY
        }

        ensureServiceChannel()
        val isDemo = action == ACTION_START_DEMO
        val notifText = if (isDemo) {
            getString(R.string.voice_service_notif_demo)
        } else {
            getString(R.string.voice_service_notif_text)
        }
        val notif = NotificationCompat.Builder(this, CHANNEL_SPEAKING)
            .setSmallIcon(R.drawable.ic_stat_ratchet)
            .setContentTitle(getString(R.string.voice_service_notif_title))
            .setContentText(notifText)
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
            demoRunning.set(false)
            notifyDemoState(false, "")
            stopSelf()
            return START_NOT_STICKY
        }

        if (isDemo) {
            demoRunning.set(true)
            notifyDemoState(true, "")
        } else {
            val text = intent?.getStringExtra(EXTRA_TEXT)?.trim().orEmpty()
            val voice = intent?.getStringExtra(EXTRA_VOICE)?.trim().orEmpty()
            val botId = intent?.getStringExtra(EXTRA_BOT_ID)?.trim().orEmpty()
            val botName = intent?.getStringExtra(EXTRA_BOT_NAME)?.trim().orEmpty()
            val isForeground = action == ACTION_SPEAK_FOREGROUND
            val forceSpeak = isForeground || (intent?.getBooleanExtra(EXTRA_FORCE, false) ?: false)
            if (text.isNotEmpty()) {
                // Foreground cues may be a long reply read aloud in many chunks
                // (verbose voice style), so they get a deeper queue.
                val maxQueue = if (isForeground) MAX_FOREGROUND_QUEUE_SIZE else MAX_QUEUE_SIZE
                while (queue.size >= maxQueue) {
                    queue.poll()
                }
                queue.offer(
                    Announcement(
                        text = text,
                        voice = voice,
                        botId = botId,
                        botName = botName,
                        force = forceSpeak,
                        foreground = isForeground,
                    ),
                )
            }
        }

        if (workerRunning.compareAndSet(false, true)) {
            Thread({ drainLoop() }, "RatchetBgVoice").start()
        }
        return START_NOT_STICKY
    }

    override fun onDestroy() {
        stopDemoLoopInternal()
        try {
            localTts?.stop()
            localTts?.shutdown()
        } catch (_: Exception) {
            // ignore
        }
        localTts = null
        super.onDestroy()
    }

    private fun stopDemoLoopInternal() {
        val wasRunning = demoRunning.getAndSet(false)
        if (wasRunning) {
            notifyDemoState(false, "")
        }
        abortActivePlayback()
    }

    private fun abortActivePlayback() {
        try {
            activeStream?.close()
        } catch (_: Exception) {
            // ignore
        }
        try {
            activeTrack?.pause()
            activeTrack?.flush()
            activeTrack?.stop()
        } catch (_: Exception) {
            // ignore
        }
        try {
            localTts?.stop()
        } catch (_: Exception) {
            // ignore
        }
        activeLocalLatch?.countDown()
    }

    private fun drainLoop() {
        val pm = getSystemService(Context.POWER_SERVICE) as? PowerManager
        val wakeLock = pm?.newWakeLock(PowerManager.PARTIAL_WAKE_LOCK, "ratchet:BgVoice")
        var demoSentences: List<String> = emptyList()
        var demoIdx = 0
        try {
            wakeLock?.acquire(MAX_WAKELOCK_MS)
            while (true) {
                // Prioritize real incoming announcements over demo sentences.
                val queued = queue.poll()
                if (queued != null) {
                    if (System.currentTimeMillis() - queued.enqueuedAtMs > maxLiveAgeMs(queued)) continue
                    if (!queued.force && !shouldSpeakNow(this)) continue
                    speakOne(queued, isDemo = false)
                    continue
                }

                if (demoRunning.get()) {
                    if (demoSentences.isEmpty()) {
                        demoSentences = loadHarvardSentences().shuffled()
                        demoIdx = 0
                    }
                    if (demoIdx >= demoSentences.size) {
                        demoSentences = demoSentences.shuffled()
                        demoIdx = 0
                    }
                    val sentence = demoSentences[demoIdx++]
                    notifyDemoState(true, sentence)
                    speakOne(
                        Announcement(text = sentence, voice = "", botName = "", force = true),
                        isDemo = true,
                    )
                    if (demoRunning.get()) {
                        try {
                            Thread.sleep(350L)
                        } catch (_: InterruptedException) {
                            // ignore
                        }
                    }
                    continue
                }

                // Wait briefly for another queued item before shutting down.
                val next = queue.poll(300, TimeUnit.MILLISECONDS)
                if (next != null) {
                    if (System.currentTimeMillis() - next.enqueuedAtMs <= maxLiveAgeMs(next) &&
                        (next.force || shouldSpeakNow(this))
                    ) {
                        speakOne(next, isDemo = false)
                    }
                } else if (!demoRunning.get()) {
                    break
                }
            }
        } catch (e: Exception) {
            Log.w(TAG, "background voice drain failed", e)
        } finally {
            workerRunning.set(false)
            if (demoRunning.getAndSet(false)) {
                notifyDemoState(false, "")
            }
            try {
                if (wakeLock?.isHeld == true) wakeLock.release()
            } catch (_: Exception) {
                // ignore
            }
            if ((queue.isNotEmpty() || demoRunning.get()) && workerRunning.compareAndSet(false, true)) {
                Thread({ drainLoop() }, "RatchetBgVoice").start()
            } else {
                stopForeground(STOP_FOREGROUND_REMOVE)
                stopSelf()
            }
        }
    }

    private fun loadHarvardSentences(): List<String> {
        val loaded = try {
            resources.openRawResource(R.raw.harvard_sentences).use { stream ->
                BufferedReader(InputStreamReader(stream, Charsets.UTF_8)).useLines { lines ->
                    lines.map { it.trim() }.filter { it.isNotEmpty() }.toList()
                }
            }
        } catch (e: Exception) {
            Log.w(TAG, "failed to load harvard_sentences", e)
            emptyList()
        }
        return loaded.ifEmpty {
            listOf(
                "The birch canoe slid on the smooth planks.",
                "Glue the sheet to the dark blue background.",
                "It's easy to tell the depth of a well.",
            )
        }
    }

    private fun speakOne(item: Announcement, isDemo: Boolean) {
        val am = getSystemService(Context.AUDIO_SERVICE) as? AudioManager ?: return
        val attrs = speechAudioAttributes()
        val focusReq = AudioFocusRequest.Builder(AudioManager.AUDIOFOCUS_GAIN_TRANSIENT_MAY_DUCK)
            .setAudioAttributes(attrs)
            .setAcceptsDelayedFocusGain(false)
            .setOnAudioFocusChangeListener { /* short transient announcement */ }
            .build()

        val focusGranted = am.requestAudioFocus(focusReq) == AudioManager.AUDIOFOCUS_REQUEST_GRANTED
        if (!focusGranted) {
            Log.d(TAG, "audio focus not granted; continuing Assistant playback without ducking")
        }
        if (item.foreground) {
            TwaPostMessageBridge.sendTtsState(speaking = true, botId = item.botId, text = item.text)
        }
        try {
            val spokeRemote = tryPlayPhononStream(item, attrs, isDemo)
            // Morse and chime cues have no spoken form: never fall back to
            // reading their text with the on-device TTS engine.
            if (!spokeRemote && !isToneVoice(item.voice) && (!isDemo || demoRunning.get())) {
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
            if (item.foreground && queue.isEmpty()) {
                TwaPostMessageBridge.sendTtsState(speaking = false, botId = item.botId)
            }
            if (focusGranted) {
                am.abandonAudioFocusRequest(focusReq)
            }
        }
    }

    /**
     * Streams Phonon 16-bit mono PCM from `POST /api/push/device/{id}/tts`
     * directly into an [AudioTrack]. Returns true if audio bytes were played.
     */
    private fun tryPlayPhononStream(item: Announcement, attrs: AudioAttributes, isDemo: Boolean): Boolean {
        val origin = PushStore.getOrigin(this) ?: return false
        val deviceId = PushStore.getDeviceId(this) ?: return false
        val secret = PushStore.getDeviceSecret(this) ?: return false

        var track: AudioTrack? = null
        return try {
            PushApiClient.streamTts(origin, deviceId, secret, item.text, item.voice).use { stream ->
                activeStream = stream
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
                activeTrack = audioTrack

                val readBuf = ByteArray(4096)
                var hasCarry = false
                var carryByte: Byte = 0
                var totalBytes = 0L
                var started = false

                while (true) {
                    if (isDemo && !demoRunning.get()) break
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
                        if (isDemo && !demoRunning.get()) break
                        val written = audioTrack.write(chunk, offset, evenLen - offset)
                        if (written < 0) {
                            throw IllegalStateException("AudioTrack.write failed: $written")
                        }
                        offset += written
                        totalBytes += written
                    }
                }

                if (started && totalBytes > 0) {
                    if (!isDemo || demoRunning.get()) {
                        val bytesPerMs = (sampleRate * 2) / 1000
                        val drainMs = (bufSize / bytesPerMs.coerceAtLeast(1)).toLong().coerceIn(150L, 600L)
                        try {
                            Thread.sleep(drainMs)
                        } catch (_: InterruptedException) {
                            // ignore
                        }
                    }
                    audioTrack.stop()
                    true
                } else {
                    false
                }
            }
        } catch (e: Exception) {
            if (!isDemo || demoRunning.get()) {
                Log.w(TAG, "Phonon TTS stream failed, falling back to local TTS: ${e.message}")
            }
            false
        } finally {
            activeStream = null
            activeTrack = null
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
        activeLocalLatch = done
        try {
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
        } finally {
            activeLocalLatch = null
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

    // Use USAGE_ASSISTANT so Ratchet gets Android's independent Assistant volume
    // stream (separate from Media/music). The Voice Demo loop in Server & Push
    // settings lets the user trigger Assistant playback anytime to adjust it.
    private fun speechAudioAttributes(): AudioAttributes =
        AudioAttributes.Builder()
            .setUsage(AudioAttributes.USAGE_ASSISTANT)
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
        private const val MAX_WAKELOCK_MS = 10 * 60_000L // up to 10 min for interactive demo loop
        private const val MAX_LIVE_AGE_MS = 60_000L
        private const val MAX_FOREGROUND_QUEUE_SIZE = 24
        private const val MAX_FOREGROUND_LIVE_AGE_MS = 10 * 60_000L

        /** Foreground cues wait their turn behind earlier chunks of the same reply. */
        private fun maxLiveAgeMs(item: Announcement): Long =
            if (item.foreground) MAX_FOREGROUND_LIVE_AGE_MS else MAX_LIVE_AGE_MS

        /** Reserved voice names the server renders as tones instead of speech. */
        private fun isToneVoice(voice: String): Boolean =
            voice.equals("morse", ignoreCase = true) || voice.equals("chime", ignoreCase = true)

        private const val ACTION_START_DEMO = "tech.rymcg.ratchet.action.START_VOICE_DEMO"
        private const val ACTION_STOP_DEMO = "tech.rymcg.ratchet.action.STOP_VOICE_DEMO"
        private const val ACTION_SPEAK_FOREGROUND = "tech.rymcg.ratchet.action.SPEAK_FOREGROUND"
        private const val ACTION_STOP_ALL = "tech.rymcg.ratchet.action.STOP_ALL_VOICE"

        private const val EXTRA_TEXT = "tech.rymcg.ratchet.extra.VOICE_TEXT"
        private const val EXTRA_VOICE = "tech.rymcg.ratchet.extra.VOICE_NAME"
        private const val EXTRA_BOT_ID = "tech.rymcg.ratchet.extra.VOICE_BOT_ID"
        private const val EXTRA_BOT_NAME = "tech.rymcg.ratchet.extra.VOICE_BOT_NAME"
        private const val EXTRA_FORCE = "tech.rymcg.ratchet.extra.VOICE_FORCE"

        private val mainHandler = Handler(Looper.getMainLooper())
        private val demoRunning = AtomicBoolean(false)
        private val inlineExecutor = Executors.newSingleThreadExecutor { r ->
            Thread(r, "RatchetInlineVoice").apply { isDaemon = true }
        }

        @Volatile
        private var currentDemoLine: String = ""

        @Volatile
        private var demoListener: ((running: Boolean, line: String) -> Unit)? = null

        fun isDemoRunning(): Boolean = demoRunning.get()

        fun currentDemoSentence(): String = currentDemoLine

        fun setDemoListener(listener: ((running: Boolean, line: String) -> Unit)?) {
            demoListener = listener
            if (listener != null) {
                val running = demoRunning.get()
                val line = currentDemoLine
                mainHandler.post { listener(running, line) }
            }
        }

        private fun notifyDemoState(running: Boolean, line: String) {
            currentDemoLine = if (running) line else ""
            val listener = demoListener ?: return
            mainHandler.post { listener(running, currentDemoLine) }
        }

        /** Starts the looping Harvard-sentences TTS demo on the Assistant stream. */
        fun startDemo(context: Context) {
            val intent = Intent(context, BackgroundVoiceService::class.java).apply {
                action = ACTION_START_DEMO
            }
            try {
                ContextCompat.startForegroundService(context, intent)
            } catch (e: Exception) {
                Log.w(TAG, "could not start BackgroundVoiceService demo", e)
            }
        }

        /** Stops the looping Voice Demo immediately. */
        fun stopDemo(context: Context) {
            if (!demoRunning.get()) return
            val intent = Intent(context, BackgroundVoiceService::class.java).apply {
                action = ACTION_STOP_DEMO
            }
            try {
                context.startService(intent)
            } catch (_: Exception) {
                demoRunning.set(false)
                notifyDemoState(false, "")
            }
        }

        /** Speaks a live foreground TWA cue on the Assistant volume stream. */
        fun speakForeground(
            context: Context,
            text: String,
            voice: String,
            botId: String,
            botName: String,
        ) {
            if (text.isBlank()) return
            val intent = Intent(context, BackgroundVoiceService::class.java).apply {
                action = ACTION_SPEAK_FOREGROUND
                putExtra(EXTRA_TEXT, text)
                putExtra(EXTRA_VOICE, voice)
                putExtra(EXTRA_BOT_ID, botId)
                putExtra(EXTRA_BOT_NAME, botName)
            }
            try {
                ContextCompat.startForegroundService(context, intent)
            } catch (e: Exception) {
                Log.w(TAG, "foreground startForegroundService denied (${e.javaClass.simpleName}); speaking inline")
                speakInlineFallback(context.applicationContext, text, voice, botName)
            }
        }

        /** Aborts all queued and active TTS playback immediately (e.g. user started mic or tapped Stop). */
        fun stopAll(context: Context) {
            val intent = Intent(context, BackgroundVoiceService::class.java).apply {
                action = ACTION_STOP_ALL
            }
            try {
                context.startService(intent)
            } catch (_: Exception) {
                // service not running
            }
        }

        /**
         * Enqueues a background spoken announcement if the notification is live
         * (not backlog flushed after reconnect) and the user's mode + device
         * state (headphones, DND, ringer, call, TWA visibility) allow speaking.
         *
         * On Android 12–15 when the phone is locked and battery usage is not
         * Unrestricted, `startForegroundService()` from a BroadcastReceiver can
         * throw `ForegroundServiceStartNotAllowedException`. In that case we
         * fall back seamlessly to speaking inline on a dedicated worker thread
         * (using a bounded `PARTIAL_WAKE_LOCK` and `USAGE_ASSISTANT`), while
         * waiting up to 7s inside the caller's `goAsync()` window so Android
         * keeps the process alive without risking a broadcast ANR timeout.
         *
         * @return true if background speech was started (so the caller can
         *         post the tray notification silently instead of playing a
         *         competing notification chime over the speech).
         */
        fun willSpeak(context: Context, payload: PushPayload): Boolean =
            !payload.redacted &&
                payload.spokenText.isNotBlank() &&
                !isPayloadStale(payload.ts) &&
                shouldSpeakNow(context)

        /**
         * Attempts to start the `mediaPlayback` foreground service synchronously.
         * Returns true if Android allowed the foreground service launch, or false
         * if blocked (e.g. `ForegroundServiceStartNotAllowedException` when
         * battery usage is Optimized).
         */
        fun tryStartForegroundService(context: Context, payload: PushPayload): Boolean {
            if (!willSpeak(context, payload)) return false
            val appCtx = context.applicationContext
            val intent = Intent(appCtx, BackgroundVoiceService::class.java).apply {
                putExtra(EXTRA_TEXT, payload.spokenText)
                putExtra(EXTRA_VOICE, payload.ttsVoice)
                putExtra(EXTRA_BOT_NAME, payload.botName)
            }
            return try {
                ContextCompat.startForegroundService(appCtx, intent)
                true
            } catch (e: Exception) {
                Log.w(TAG, "startForegroundService denied (${e.javaClass.simpleName})")
                false
            }
        }

        fun enqueue(context: Context, payload: PushPayload): Boolean {
            if (tryStartForegroundService(context, payload)) return true
            if (!willSpeak(context, payload)) return false
            if (Build.VERSION.SDK_INT >= 35) {
                // On Android 15+, AudioHardening silently mutes non-FGS background
                // AudioTrack playback. Return false so the caller lets the normal
                // notification chime play instead of silencing everything.
                Log.w(TAG, "skipping inline playback on Android 15+ without FGS (enable Unrestricted battery)")
                return false
            }
            speakInlineFallback(context.applicationContext, payload.spokenText, payload.ttsVoice, payload.botName)
            return true
        }

        /**
         * Fallback path when Android 12+ blocks `startForegroundService()` from
         * a background BroadcastReceiver (e.g. phone locked without Unrestricted
         * battery). Streams Phonon PCM (or local Android TTS) directly on
         * `USAGE_ASSISTANT` and waits up to 7s so `goAsync()` keeps the process
         * warm without approaching Android's 10s broadcast timeout.
         */
        private fun speakInlineFallback(context: Context, text: String, voice: String, botName: String) {
            val done = CountDownLatch(1)
            inlineExecutor.execute {
                val pm = context.getSystemService(Context.POWER_SERVICE) as? PowerManager
                val wakeLock = pm?.newWakeLock(PowerManager.PARTIAL_WAKE_LOCK, "ratchet:InlineVoice")
                try {
                    wakeLock?.acquire(30_000L)
                    speakBlockingStateless(context, text, voice, botName)
                } catch (e: Exception) {
                    Log.w(TAG, "inline background voice failed", e)
                } finally {
                    try {
                        if (wakeLock?.isHeld == true) wakeLock.release()
                    } catch (_: Exception) {
                        // ignore
                    }
                    done.countDown()
                }
            }
            try {
                done.await(7, TimeUnit.SECONDS)
            } catch (_: InterruptedException) {
                // ignore
            }
        }

        private fun speakBlockingStateless(context: Context, text: String, voice: String, botName: String) {
            val am = context.getSystemService(Context.AUDIO_SERVICE) as? AudioManager ?: return
            val attrs = AudioAttributes.Builder()
                .setUsage(AudioAttributes.USAGE_ASSISTANT)
                .setContentType(AudioAttributes.CONTENT_TYPE_SPEECH)
                .build()
            val focusReq = AudioFocusRequest.Builder(AudioManager.AUDIOFOCUS_GAIN_TRANSIENT_MAY_DUCK)
                .setAudioAttributes(attrs)
                .setAcceptsDelayedFocusGain(false)
                .setOnAudioFocusChangeListener { }
                .build()
            // On Android 15, AudioHardening ignores background requestAudioFocus
            // when the app isn't in a foreground service, but AudioTrack itself
            // still plays cleanly on USAGE_ASSISTANT. Treat audio focus as
            // best-effort ducking rather than a hard gate.
            val focusGranted = am.requestAudioFocus(focusReq) == AudioManager.AUDIOFOCUS_REQUEST_GRANTED
            try {
                val spokeRemote = tryStreamPhononOnce(context, text, voice, attrs)
                if (!spokeRemote && !isToneVoice(voice)) {
                    val fallbackText = if (botName.isNotBlank() && !text.startsWith(botName, ignoreCase = true)) {
                        "$botName. $text"
                    } else {
                        text
                    }
                    speakLocalTtsOnce(context, fallbackText, attrs)
                }
            } finally {
                if (focusGranted) {
                    am.abandonAudioFocusRequest(focusReq)
                }
            }
        }

        private fun tryStreamPhononOnce(
            context: Context,
            text: String,
            voice: String,
            attrs: AudioAttributes,
        ): Boolean {
            val origin = PushStore.getOrigin(context) ?: return false
            val deviceId = PushStore.getDeviceId(context) ?: return false
            val secret = PushStore.getDeviceSecret(context) ?: return false
            var track: AudioTrack? = null
            return try {
                PushApiClient.streamTts(origin, deviceId, secret, text, voice).use { stream ->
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
                            if (written < 0) throw IllegalStateException("AudioTrack.write failed: $written")
                            offset += written
                            totalBytes += written
                        }
                    }
                    if (started && totalBytes > 0) {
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
                Log.w(TAG, "inline Phonon stream failed, falling back to local TTS: ${e.message}")
                false
            } finally {
                try {
                    track?.release()
                } catch (_: Exception) {
                    // ignore
                }
            }
        }

        private fun speakLocalTtsOnce(context: Context, text: String, attrs: AudioAttributes) {
            val ready = CountDownLatch(1)
            var ok = false
            var tts: TextToSpeech? = null
            tts = TextToSpeech(context.applicationContext) { status ->
                ok = (status == TextToSpeech.SUCCESS)
                ready.countDown()
            }
            ready.await(4, TimeUnit.SECONDS)
            if (!ok) {
                try {
                    tts.shutdown()
                } catch (_: Exception) {
                    // ignore
                }
                return
            }
            val utteranceId = UUID.randomUUID().toString()
            val done = CountDownLatch(1)
            try {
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
                if (tts.speak(text, TextToSpeech.QUEUE_FLUSH, null, utteranceId) == TextToSpeech.SUCCESS) {
                    done.await(20, TimeUnit.SECONDS)
                }
            } finally {
                try {
                    tts.stop()
                    tts.shutdown()
                } catch (_: Exception) {
                    // ignore
                }
            }
        }

        /** True only when Ratchet's TWA is open AND the screen is awake and unlocked. */
        fun isTwaVisiblyInteractive(context: Context): Boolean {
            if (!TwaPostMessageBridge.isTwaVisible()) return false
            val pm = context.getSystemService(Context.POWER_SERVICE) as? PowerManager
            if (pm != null && !pm.isInteractive) return false
            val km = context.getSystemService(Context.KEYGUARD_SERVICE) as? KeyguardManager
            if (km != null && km.isKeyguardLocked) return false
            return true
        }

        fun shouldSpeakNow(context: Context): Boolean {
            val mode = PushStore.getVoiceAnnounceMode(context)
            if (mode == PushStore.VOICE_MODE_OFF) return false

            // Avoid double-speaking only when the user is actually looking at Ratchet
            // (unlocked screen + visible TWA), never while the phone is locked/asleep.
            if (isTwaVisiblyInteractive(context)) return false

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
