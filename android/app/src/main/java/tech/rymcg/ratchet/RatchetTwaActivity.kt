package tech.rymcg.ratchet

import android.content.Intent
import android.net.Uri
import android.os.Bundle
import com.google.androidbrowserhelper.trusted.LauncherActivity

/**
 * Trusted Web Activity / Chrome Custom Tab shell for the Ratchet web UI.
 *
 * Uses the runtime-configured server origin from [RatchetConfig.currentOrigin]
 * (stored in [PushStore], with optional build-time default). Incoming
 * notification intents deep-link directly to `https://<origin>/#/bot/<id>` when
 * they match the configured origin.
 */
class RatchetTwaActivity : LauncherActivity() {

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        onAppOpened()
    }

    override fun onNewIntent(intent: Intent) {
        super.onNewIntent(intent)
        setIntent(intent)
        onAppOpened()
    }

    override fun getLaunchingUrl(): Uri {
        val configuredOrigin = RatchetConfig.currentOrigin(this)
        val data = intent.data
        if (data != null && data.scheme.equals("https", ignoreCase = true)) {
            if (configuredOrigin == null || RatchetConfig.isSameOrigin(data.toString(), configuredOrigin)) {
                return data
            }
        }
        val origin = configuredOrigin ?: "about:blank"
        return Uri.parse(if (origin == "about:blank") origin else "$origin/")
    }

    /** Opening the app marks prior events as caught up and re-arms the backstop. */
    private fun onAppOpened() {
        if (PushStore.isPaired(this)) {
            PushStore.markOpenedNow(this)
            PushBackstopWorker.schedule(this)
        }
    }
}
