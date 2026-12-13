package tech.rymcg.ratchet

import android.net.Uri
import android.os.Bundle
import androidx.appcompat.app.AppCompatActivity

/**
 * Trusted Web Activity / Chrome Custom Tab trampoline for the Ratchet web UI.
 *
 * Delegates to [TwaPostMessageBridge] so every launch (app icon, pairing, and
 * notification deep links) reuses a single verified Custom Tabs session with an
 * active `postMessage` channel for hardware Volume-button Push-to-Talk.
 */
class RatchetTwaActivity : AppCompatActivity() {

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        onAppOpened()

        val targetUrl = resolveLaunchingUrl()
        TwaPostMessageBridge.launch(this, targetUrl) {
            if (!isFinishing && !isDestroyed) {
                finish()
            }
        }
    }

    private fun resolveLaunchingUrl(): Uri {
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
