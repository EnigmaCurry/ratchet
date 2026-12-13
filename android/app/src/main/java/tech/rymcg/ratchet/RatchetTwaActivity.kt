package tech.rymcg.ratchet

import android.content.Intent
import android.net.Uri
import android.os.Bundle
import com.google.androidbrowserhelper.trusted.LauncherActivity

/**
 * Fullscreen Trusted Web Activity shell for the Ratchet web UI.
 *
 * Overrides [getLaunchingUrl] so that incoming notification / App-Link intents
 * launch the TWA directly to their deep link (e.g. `https://<host>/#/bot/<id>`)
 * only when the URL is on the configured host; otherwise it falls back to the
 * configured `https://<host>/` home page.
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
        val data = intent.data
        if (data != null && data.scheme == "https" && data.host == RatchetConfig.host) {
            return data
        }
        return Uri.parse("https://${RatchetConfig.host}/")
    }

    /** Opening the app marks prior events as caught up and re-arms the backstop. */
    private fun onAppOpened() {
        if (PushStore.isPaired(this)) {
            PushStore.markOpenedNow(this)
            PushBackstopWorker.schedule(this)
        }
    }
}
