package tech.rymcg.ratchet

import android.content.Intent
import android.os.Bundle
import android.widget.Button
import android.widget.EditText
import android.widget.TextView
import androidx.appcompat.app.AppCompatActivity
import org.unifiedpush.android.connector.UnifiedPush

/**
 * Shows pairing status and exposes manual pairing (desktop-to-phone, without a
 * QR scanner), distributor re-registration and unpairing.
 */
class PushSettingsActivity : AppCompatActivity() {

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        setContentView(R.layout.activity_push_settings)

        val origin = findViewById<EditText>(R.id.settings_origin)
        val code = findViewById<EditText>(R.id.settings_code)
        val status = findViewById<TextView>(R.id.settings_status)
        val detail = findViewById<TextView>(R.id.settings_detail)

        origin.setText(PushStore.getOrigin(this) ?: RatchetConfig.origin)

        findViewById<Button>(R.id.settings_pair).setOnClickListener {
            val o = origin.text.toString().trim()
            val c = code.text.toString().trim()
            if (o.isBlank() || c.isBlank()) {
                detail.text = getString(R.string.settings_enter_origin_code)
            } else {
                startActivity(
                    Intent(this, PairActivity::class.java)
                        .putExtra(PairActivity.EXTRA_ORIGIN, o)
                        .putExtra(PairActivity.EXTRA_CODE, c),
                )
            }
        }

        findViewById<Button>(R.id.settings_reregister).setOnClickListener {
            UnifiedPush.registerApp(this)
            detail.text = getString(R.string.settings_reregister_requested)
        }

        findViewById<Button>(R.id.settings_unpair).setOnClickListener {
            unpair()
        }

        refreshStatus(status, detail)
    }

    override fun onResume() {
        super.onResume()
        refreshStatus(findViewById(R.id.settings_status), findViewById(R.id.settings_detail))
    }

    private fun refreshStatus(status: TextView, detail: TextView) {
        val origin = PushStore.getOrigin(this)
        val deviceId = PushStore.getDeviceId(this)
        val distributor = UnifiedPush.getSavedDistributor(this)

        if (PushStore.isPaired(this)) {
            status.text = getString(R.string.settings_status_paired)
            detail.text = buildString {
                append("origin: ").append(origin ?: "(none)").append('\n')
                append("device: ").append(deviceId ?: "(none)").append('\n')
                append("distributor: ").append(distributor ?: "(none)")
            }
        } else {
            status.text = getString(R.string.settings_status_unpaired)
            detail.text = buildString {
                append("origin: ").append(origin ?: "(none)").append('\n')
                append("distributor: ").append(distributor ?: "(none)")
            }
        }
    }

    private fun unpair() {
        val origin = PushStore.getOrigin(this)
        val deviceId = PushStore.getDeviceId(this)
        val secret = PushStore.getDeviceSecret(this)

        if (origin != null && deviceId != null && secret != null) {
            Thread {
                try {
                    PushApiClient.unregister(origin, deviceId, secret)
                } catch (_: Exception) {
                    // best-effort; local state is cleared regardless
                }
            }.start()
        }

        PushStore.clear(this)
        UnifiedPush.unregisterApp(this)
        PushBackstopWorker.cancel(this)
        refreshStatus(findViewById(R.id.settings_status), findViewById(R.id.settings_detail))
    }
}
