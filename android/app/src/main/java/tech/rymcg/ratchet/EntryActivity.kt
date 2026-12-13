package tech.rymcg.ratchet

import android.content.Intent
import android.net.Uri
import android.os.Bundle
import androidx.appcompat.app.AppCompatActivity

/**
 * Lightweight launcher router.
 *
 * When a Ratchet server origin is configured (saved in [PushStore] or supplied
 * at build time via `RATCHET_HOSTS`), immediately hands off to
 * [RatchetTwaActivity]. Otherwise opens [PushSettingsActivity] so the user can
 * enter their Ratchet server URL on first run.
 */
class EntryActivity : AppCompatActivity() {

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)

        val origin = RatchetConfig.currentOrigin(this)
        val next = if (origin != null) {
            Intent(this, RatchetTwaActivity::class.java).apply {
                action = Intent.ACTION_VIEW
                data = Uri.parse("$origin/")
                addFlags(Intent.FLAG_ACTIVITY_CLEAR_TOP)
            }
        } else {
            Intent(this, PushSettingsActivity::class.java)
        }
        startActivity(next)
        finish()
    }
}
