package tech.rymcg.ratchet

import android.content.Intent
import android.net.Uri
import android.os.Bundle
import android.provider.Settings
import android.view.View
import android.widget.Button
import android.widget.EditText
import android.widget.RadioGroup
import android.widget.TextView
import androidx.appcompat.app.AppCompatActivity
import org.unifiedpush.android.connector.UnifiedPush

/**
 * Server URL configuration & UnifiedPush settings.
 *
 * Shown automatically on first launch when no server URL is configured, and
 * reachable anytime via the launcher shortcut ("Server & Push") or Android's
 * app notification settings.
 */
class PushSettingsActivity : AppCompatActivity() {

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        setContentView(R.layout.activity_push_settings)

        val originInput = findViewById<EditText>(R.id.settings_origin)
        val codeInput = findViewById<EditText>(R.id.settings_code)
        val status = findViewById<TextView>(R.id.settings_status)
        val detail = findViewById<TextView>(R.id.settings_detail)

        originInput.setText(RatchetConfig.currentOrigin(this).orEmpty())

        findViewById<Button>(R.id.settings_open).setOnClickListener {
            val normalized = RatchetConfig.normalizeOrigin(originInput.text.toString())
            if (normalized == null) {
                detail.text = getString(R.string.settings_invalid_origin)
                return@setOnClickListener
            }

            // If switching to a different Ratchet instance while paired to an old one,
            // unregister the old device cleanly so notifications don't mix instances.
            val previousOrigin = PushStore.getOrigin(this)
            if (previousOrigin != null && previousOrigin != normalized && PushStore.isPaired(this)) {
                unpairCurrentServerOnly()
            }

            PushStore.setOrigin(this, normalized)
            originInput.setText(normalized)
            startActivity(
                Intent(this, RatchetTwaActivity::class.java).apply {
                    action = Intent.ACTION_VIEW
                    data = Uri.parse("$normalized/")
                    addFlags(Intent.FLAG_ACTIVITY_NEW_TASK)
                },
            )
            finish()
        }

        findViewById<Button>(R.id.settings_pair).setOnClickListener {
            val normalized = RatchetConfig.normalizeOrigin(originInput.text.toString())
            val c = codeInput.text.toString().trim()
            if (normalized == null || c.isBlank()) {
                detail.text = getString(R.string.settings_enter_origin_code)
            } else {
                PushStore.setOrigin(this, normalized)
                startActivity(
                    Intent(this, PairActivity::class.java)
                        .putExtra(PairActivity.EXTRA_ORIGIN, normalized)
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

        findViewById<Button>(R.id.settings_volume_ptt_open).setOnClickListener {
            startActivity(Intent(Settings.ACTION_ACCESSIBILITY_SETTINGS))
        }

        val voiceGroup = findViewById<RadioGroup>(R.id.settings_bg_voice_group)
        when (PushStore.getVoiceAnnounceMode(this)) {
            PushStore.VOICE_MODE_ALWAYS -> voiceGroup.check(R.id.settings_bg_voice_always)
            PushStore.VOICE_MODE_OFF -> voiceGroup.check(R.id.settings_bg_voice_off)
            else -> voiceGroup.check(R.id.settings_bg_voice_headphones)
        }
        voiceGroup.setOnCheckedChangeListener { _, checkedId ->
            val mode = when (checkedId) {
                R.id.settings_bg_voice_always -> PushStore.VOICE_MODE_ALWAYS
                R.id.settings_bg_voice_off -> PushStore.VOICE_MODE_OFF
                else -> PushStore.VOICE_MODE_HEADPHONES
            }
            PushStore.setVoiceAnnounceMode(this, mode)
        }

        findViewById<Button>(R.id.settings_bg_voice_test).setOnClickListener {
            if (BackgroundVoiceService.isDemoRunning()) {
                BackgroundVoiceService.stopDemo(this)
            } else {
                BackgroundVoiceService.startDemo(this)
            }
        }

        findViewById<Button>(R.id.settings_battery_open).setOnClickListener {
            if (SetupWizardActivity.isBatteryUnrestricted(this)) {
                SetupWizardActivity.openAppDetails(this)
            } else {
                SetupWizardActivity.requestUnrestrictedBattery(this)
            }
        }

        findViewById<Button>(R.id.settings_run_wizard).setOnClickListener {
            startActivity(Intent(this, SetupWizardActivity::class.java))
        }

        refreshStatus(status, detail)
    }

    override fun onStart() {
        super.onStart()
        BackgroundVoiceService.setDemoListener { running, line ->
            updateDemoUi(running, line)
        }
    }

    override fun onStop() {
        BackgroundVoiceService.setDemoListener(null)
        if (BackgroundVoiceService.isDemoRunning()) {
            BackgroundVoiceService.stopDemo(this)
        }
        super.onStop()
    }

    override fun onResume() {
        super.onResume()
        refreshStatus(findViewById(R.id.settings_status), findViewById(R.id.settings_detail))
        updateDemoUi(BackgroundVoiceService.isDemoRunning(), BackgroundVoiceService.currentDemoSentence())
    }

    private fun updateDemoUi(running: Boolean, currentSentence: String) {
        val btn = findViewById<Button>(R.id.settings_bg_voice_test)
        val status = findViewById<TextView>(R.id.settings_bg_voice_demo_status)
        if (running) {
            btn.setText(R.string.settings_bg_voice_demo_stop)
            status.visibility = View.VISIBLE
            status.text = buildString {
                append(getString(R.string.settings_bg_voice_demo_hint))
                if (currentSentence.isNotBlank()) {
                    append("\n\n“").append(currentSentence).append("”")
                }
            }
        } else {
            btn.setText(R.string.settings_bg_voice_demo_start)
            status.visibility = View.GONE
            status.text = ""
        }
    }

    private fun refreshStatus(status: TextView, detail: TextView) {
        val origin = RatchetConfig.currentOrigin(this)
        val deviceId = PushStore.getDeviceId(this)
        val distributor = UnifiedPush.getSavedDistributor(this)
        val pttStatus = findViewById<TextView>(R.id.settings_volume_ptt_status)
        pttStatus.text = if (VolumePttService.isEnabled(this)) {
            getString(R.string.settings_volume_ptt_enabled)
        } else {
            getString(R.string.settings_volume_ptt_disabled)
        }
        val unrestricted = SetupWizardActivity.isBatteryUnrestricted(this)
        findViewById<TextView>(R.id.settings_battery_status).text = if (unrestricted) {
            getString(R.string.settings_battery_unrestricted)
        } else {
            getString(R.string.settings_battery_restricted)
        }
        findViewById<Button>(R.id.settings_battery_open).setText(
            if (unrestricted) R.string.settings_battery_btn_manage else R.string.settings_battery_btn,
        )

        if (PushStore.isPaired(this)) {
            status.text = getString(R.string.settings_status_paired)
            detail.text = buildString {
                append("server: ").append(origin ?: "(not set)").append('\n')
                append("device: ").append(deviceId ?: "(none)").append('\n')
                append("distributor: ").append(distributor ?: "(none)")
            }
        } else {
            status.text = if (origin == null) {
                getString(R.string.settings_status_setup)
            } else {
                getString(R.string.settings_status_unpaired)
            }
            detail.text = buildString {
                append("server: ").append(origin ?: "(not set)").append('\n')
                append("distributor: ").append(distributor ?: "(none)")
            }
        }
    }

    private fun unpairCurrentServerOnly() {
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
    }

    private fun unpair() {
        unpairCurrentServerOnly()
        refreshStatus(findViewById(R.id.settings_status), findViewById(R.id.settings_detail))
    }
}
