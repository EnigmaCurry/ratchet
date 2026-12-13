package tech.rymcg.ratchet

import android.app.Activity
import android.content.ComponentName
import android.content.Context
import android.content.Intent
import android.net.Uri
import android.os.Bundle
import android.os.Handler
import android.os.Looper
import android.util.Log
import androidx.browser.customtabs.CustomTabColorSchemeParams
import androidx.browser.customtabs.CustomTabsCallback
import androidx.browser.customtabs.CustomTabsClient
import androidx.browser.customtabs.CustomTabsIntent
import androidx.browser.customtabs.CustomTabsService
import androidx.browser.customtabs.CustomTabsServiceConnection
import androidx.browser.customtabs.CustomTabsSession
import androidx.browser.trusted.TrustedWebActivityIntentBuilder
import androidx.core.content.ContextCompat
import com.google.androidbrowserhelper.trusted.TwaProviderPicker
import org.json.JSONObject
import java.lang.ref.WeakReference

/**
 * Process-wide Trusted Web Activity launcher + verified `postMessage` bridge.
 *
 * Holding the [CustomTabsServiceConnection] on `applicationContext` with a fixed
 * session ID gives us two things simultaneously:
 * 1. Repeated launches (app icon, notification deep-links) reuse the exact same
 *    Vanadium/Chrome TWA session and navigate smoothly without clobbering it.
 * 2. A persistent bidirectional `postMessage` channel stays alive for the life
 *    of the TWA so [VolumePttService] can drive Push-to-Talk only while Ratchet
 *    is visible with Push-to-Talk enabled.
 */
object TwaPostMessageBridge {
    private const val TAG = "TwaPostMessageBridge"
    private const val SESSION_ID = 96375
    private const val MAX_CHANNEL_ATTEMPTS_PER_NAV = 2
    private const val CHANNEL_REQUEST_COOLDOWN_MS = 2_000L

    private val mainHandler = Handler(Looper.getMainLooper())

    private var appContext: Context? = null
    private var providerPackage: String? = null
    private var launchMode: Int = TwaProviderPicker.LaunchMode.BROWSER
    private var client: CustomTabsClient? = null
    private var session: CustomTabsSession? = null
    private var binding: Boolean = false

    private var boundOrigin: Uri? = null
    private var relationshipValidated: Boolean = false
    private var channelReady: Boolean = false
    private var channelRequested: Boolean = false
    private var webAcked: Boolean = false
    private var pageLoaded: Boolean = false
    private var lastChannelRequestMs: Long = 0L
    private var channelAttempts: Int = 0
    private var totalChannelRequests: Int = 0

    @Volatile
    private var pttArmed: Boolean = false

    @Volatile
    private var twaVisible: Boolean = false

    private var pendingActivity: WeakReference<Activity>? = null
    private var pendingUrl: Uri? = null
    private var pendingOnLaunched: (() -> Unit)? = null

    private var armListener: ((Boolean) -> Unit)? = null

    fun setArmListener(listener: ((Boolean) -> Unit)?) {
        armListener = listener
    }

    /** True only when the TWA postMessage channel is open AND the web app armed PTT. */
    fun isPttArmed(): Boolean = channelReady && pttArmed

    /** True while the Ratchet TWA tab is visibly foregrounded on screen. */
    fun isTwaVisible(): Boolean = twaVisible

    fun sendPttStart(): Boolean = postJson("""{"type":"ptt-start"}""")

    fun sendPttStop(): Boolean = postJson("""{"type":"ptt-stop"}""")

    fun sendPttCancel(): Boolean = postJson("""{"type":"ptt-cancel"}""")

    fun sendTtsState(speaking: Boolean, botId: String = "", text: String = ""): Boolean {
        val json = JSONObject()
            .put("type", "tts-state")
            .put("speaking", speaking)
            .put("botId", botId)
            .put("text", text)
            .toString()
        return postJson(json)
    }

    private fun bridgeReadyJson(): String {
        val ctx = appContext
        val nativeTts = ctx != null && PushStore.isPaired(ctx)
        return JSONObject()
            .put("type", "bridge-ready")
            .put("nativeTts", nativeTts)
            .toString()
    }

    /**
     * Launches [url] in the verified TWA (or falls back to Custom Tabs / browser
     * if no TWA provider is installed) and invokes [onLaunched] once started.
     */
    fun launch(activity: Activity, url: Uri, onLaunched: () -> Unit) {
        val ctx = activity.applicationContext
        appContext = ctx
        val origin = originUriOf(url)

        val currentSession = session
        if (currentSession != null && launchMode == TwaProviderPicker.LaunchMode.TRUSTED_WEB_ACTIVITY) {
            if (origin != null && origin != boundOrigin) {
                boundOrigin = origin
                relationshipValidated = false
                channelReady = false
                channelRequested = false
                webAcked = false
                pageLoaded = false
                channelAttempts = 0
                setArmed(false)
                currentSession.validateRelationship(
                    CustomTabsService.RELATION_USE_AS_ORIGIN,
                    origin,
                    null,
                )
            }
            launchWithSession(activity, url, currentSession)
            onLaunched()
            return
        }

        val action = TwaProviderPicker.pickProvider(ctx.packageManager)
        launchMode = action.launchMode
        val provider = action.provider
        providerPackage = provider

        if (action.launchMode != TwaProviderPicker.LaunchMode.TRUSTED_WEB_ACTIVITY ||
            provider.isNullOrBlank()
        ) {
            launchFallback(activity, url, provider)
            onLaunched()
            return
        }

        pendingActivity = WeakReference(activity)
        pendingUrl = url
        pendingOnLaunched = onLaunched
        boundOrigin = origin

        if (binding) return
        binding = true

        val ok = try {
            CustomTabsClient.bindCustomTabsServicePreservePriority(
                ctx,
                provider,
                serviceConnection,
            )
        } catch (e: Exception) {
            Log.w(TAG, "bindCustomTabsService failed", e)
            false
        }

        if (!ok) {
            binding = false
            clearPendingAndFallback(activity, url, provider, onLaunched)
        }
    }

    // --- CustomTabs callbacks -----------------------------------------------

    private val customTabsCallback = object : CustomTabsCallback() {
        override fun onRelationshipValidationResult(
            relation: Int,
            requestedOrigin: Uri,
            result: Boolean,
            extras: Bundle?,
        ) {
            Log.d(TAG, "onRelationshipValidationResult relation=$relation origin=$requestedOrigin ok=$result")
            if (relation == CustomTabsService.RELATION_USE_AS_ORIGIN) {
                relationshipValidated = result
                if (result && pageLoaded && !webAcked && !channelRequested) {
                    requestChannel()
                }
            }
        }

        override fun onNavigationEvent(navigationEvent: Int, extras: Bundle?) {
            when (navigationEvent) {
                NAVIGATION_STARTED -> {
                    // A genuine document navigation / reload destroys the old JS
                    // MessagePort, so allow a single fresh channel handshake on
                    // NAVIGATION_FINISHED. SPA pushState/hashchange do NOT fire
                    // NAVIGATION_STARTED.
                    webAcked = false
                    pageLoaded = false
                    channelReady = false
                    channelRequested = false
                    channelAttempts = 0
                }
                NAVIGATION_FINISHED -> {
                    twaVisible = true
                    pageLoaded = true
                    if (!webAcked && !channelRequested && relationshipValidated) {
                        requestChannel()
                    }
                }
                TAB_SHOWN -> {
                    twaVisible = true
                    if (!webAcked && !channelRequested && relationshipValidated && pageLoaded) {
                        requestChannel()
                    } else if (channelReady && webAcked) {
                        // Refresh capabilities (e.g. nativeTts after pairing).
                        postJson(bridgeReadyJson())
                    }
                }
                TAB_HIDDEN -> {
                    twaVisible = false
                    // Belt-and-suspenders: disarm immediately if the TWA is backgrounded
                    // or closed so hardware volume keys are never intercepted elsewhere.
                    setArmed(false)
                }
            }
        }

        override fun onMessageChannelReady(extras: Bundle?) {
            Log.d(TAG, "postMessage channel ready")
            channelReady = true
            channelRequested = false
            channelAttempts = 0
            // First postMessage delivers the MessagePort to the page's window `message` listener.
            postJson(bridgeReadyJson())
        }

        override fun onPostMessage(message: String, extras: Bundle?) {
            try {
                val obj = JSONObject(message)
                when (obj.optString("type")) {
                    "bridge-ack" -> {
                        webAcked = true
                        Log.d(TAG, "web bridge acknowledged (nativeTts=${appContext?.let { PushStore.isPaired(it) } == true})")
                    }
                    "ptt-arm" -> {
                        webAcked = true
                        setArmed(obj.optBoolean("armed", false))
                    }
                    "tts-speak" -> {
                        webAcked = true
                        val ctx = appContext ?: return
                        val text = obj.optString("text").trim()
                        if (text.isNotEmpty()) {
                            BackgroundVoiceService.speakForeground(
                                context = ctx,
                                text = text,
                                voice = obj.optString("voice").trim(),
                                botId = obj.optString("botId").trim(),
                                botName = obj.optString("botName").trim(),
                            )
                        }
                    }
                    "tts-stop" -> {
                        val ctx = appContext ?: return
                        BackgroundVoiceService.stopAll(ctx)
                    }
                }
            } catch (e: Exception) {
                Log.w(TAG, "ignoring malformed web message: $message", e)
            }
        }
    }

    private val serviceConnection = object : CustomTabsServiceConnection() {
        override fun onCustomTabsServiceConnected(
            name: ComponentName,
            customTabsClient: CustomTabsClient,
        ) {
            binding = false
            client = customTabsClient
            customTabsClient.warmup(0L)

            val newSession = customTabsClient.newSession(customTabsCallback, SESSION_ID)
            session = newSession
            relationshipValidated = false
            channelReady = false
            channelRequested = false
            webAcked = false
            pageLoaded = false
            channelAttempts = 0
            totalChannelRequests = 0
            setArmed(false)

            val act = pendingActivity?.get()
            val url = pendingUrl
            val done = pendingOnLaunched
            pendingActivity = null
            pendingUrl = null
            pendingOnLaunched = null

            if (newSession == null) {
                if (act != null && url != null && done != null) {
                    launchFallback(act, url, providerPackage)
                    done()
                }
                return
            }

            boundOrigin?.let { origin ->
                newSession.validateRelationship(
                    CustomTabsService.RELATION_USE_AS_ORIGIN,
                    origin,
                    null,
                )
            }

            if (act != null && url != null && !act.isFinishing && !act.isDestroyed) {
                launchWithSession(act, url, newSession)
            }
            done?.invoke()
        }

        override fun onServiceDisconnected(name: ComponentName) {
            binding = false
            client = null
            session = null
            relationshipValidated = false
            channelReady = false
            channelRequested = false
            webAcked = false
            pageLoaded = false
            channelAttempts = 0
            totalChannelRequests = 0
            twaVisible = false
            setArmed(false)
        }
    }

    // --- internals ----------------------------------------------------------

    private fun requestChannel() {
        val s = session ?: return
        val origin = boundOrigin ?: return
        if (!relationshipValidated || webAcked || channelRequested) return
        val now = System.currentTimeMillis()
        // Never storm Vanadium with repeated bindService(PostMessageService) calls.
        if (channelAttempts >= MAX_CHANNEL_ATTEMPTS_PER_NAV || totalChannelRequests >= 25) return
        if (lastChannelRequestMs > 0L && now - lastChannelRequestMs < CHANNEL_REQUEST_COOLDOWN_MS) return
        channelRequested = true
        lastChannelRequestMs = now
        channelAttempts += 1
        totalChannelRequests += 1
        try {
            val ok = s.requestPostMessageChannel(origin, origin, Bundle())
            Log.d(TAG, "requestPostMessageChannel($origin) = $ok (attempt=$channelAttempts total=$totalChannelRequests)")
            if (!ok) {
                channelRequested = false
            }
        } catch (e: Exception) {
            channelRequested = false
            Log.w(TAG, "requestPostMessageChannel failed", e)
        }
    }

    private fun postJson(json: String): Boolean {
        val s = session ?: return false
        if (!channelReady) return false
        return try {
            val res = s.postMessage(json, null)
            res == CustomTabsService.RESULT_SUCCESS
        } catch (e: Exception) {
            Log.w(TAG, "postMessage failed", e)
            false
        }
    }

    private fun setArmed(armed: Boolean) {
        val changed = pttArmed != armed
        pttArmed = armed
        if (changed) {
            val listener = armListener
            if (listener != null) {
                mainHandler.post { listener(armed) }
            }
        }
    }

    private fun launchWithSession(activity: Activity, url: Uri, activeSession: CustomTabsSession) {
        val barColor = ContextCompat.getColor(activity, R.color.colorPrimaryDark)
        val colorParams = CustomTabColorSchemeParams.Builder()
            .setToolbarColor(barColor)
            .setNavigationBarColor(barColor)
            .build()
        val intent = TrustedWebActivityIntentBuilder(url)
            .setDefaultColorSchemeParams(colorParams)
            .build(activeSession)
        intent.launchTrustedWebActivity(activity)
    }

    private fun launchFallback(activity: Activity, url: Uri, provider: String?) {
        val barColor = ContextCompat.getColor(activity, R.color.colorPrimaryDark)
        val colorParams = CustomTabColorSchemeParams.Builder()
            .setToolbarColor(barColor)
            .setNavigationBarColor(barColor)
            .build()
        try {
            val cct = CustomTabsIntent.Builder()
                .setDefaultColorSchemeParams(colorParams)
                .build()
            if (!provider.isNullOrBlank()) {
                cct.intent.setPackage(provider)
            }
            cct.launchUrl(activity, url)
        } catch (_: Exception) {
            activity.startActivity(Intent(Intent.ACTION_VIEW, url))
        }
    }

    private fun clearPendingAndFallback(
        activity: Activity,
        url: Uri,
        provider: String?,
        onLaunched: () -> Unit,
    ) {
        pendingActivity = null
        pendingUrl = null
        pendingOnLaunched = null
        launchFallback(activity, url, provider)
        onLaunched()
    }

    private fun originUriOf(url: Uri): Uri? {
        val scheme = url.scheme?.lowercase() ?: return null
        val host = url.host?.lowercase() ?: return null
        if (scheme != "https" && scheme != "http") return null
        val port = url.port
        val authority = if (port != -1 && port != 443 && port != 80) "$host:$port" else host
        return Uri.parse("$scheme://$authority")
    }
}
