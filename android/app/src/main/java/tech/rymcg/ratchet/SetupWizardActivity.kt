package tech.rymcg.ratchet

import android.Manifest
import android.annotation.SuppressLint
import android.content.Context
import android.content.Intent
import android.content.pm.PackageManager
import android.graphics.Color
import android.net.Uri
import android.os.Build
import android.os.Bundle
import android.os.PowerManager
import android.provider.Settings
import android.view.View
import android.widget.Button
import android.widget.EditText
import android.widget.ProgressBar
import android.widget.RadioGroup
import android.widget.TextView
import androidx.appcompat.app.AppCompatActivity
import androidx.core.app.ActivityCompat
import androidx.core.content.ContextCompat
import androidx.core.view.ViewCompat
import androidx.core.view.WindowInsetsCompat
import org.unifiedpush.android.connector.UnifiedPush

/**
 * First-run setup wizard guiding the user through:
 *   1. Ratchet server URL (auto-filled when built with RATCHET_HOSTS)
 *   2. Android notifications permission & UnifiedPush distributor check
 *   3. Unrestricted battery permission (required on Android 15+ so locked-screen
 *      background voice isn't blocked by FGS restrictions / AudioHardening)
 *   4. Background voice announcement mode, Assistant volume demo, & optional Volume PTT
 *
 * Reachable anytime afterwards via PushSettingsActivity ("Run Setup Wizard").
 */
class SetupWizardActivity : AppCompatActivity() {

    private var currentStep = 1

    private lateinit var stepLabel: TextView
    private lateinit var progressBar: ProgressBar
    private lateinit var stepViews: List<View>
    private lateinit var backBtn: Button
    private lateinit var skipBtn: Button
    private lateinit var nextBtn: Button

    private lateinit var originInput: EditText
    private lateinit var originError: TextView
    private lateinit var notifStatus: TextView
    private lateinit var notifBtn: Button
    private lateinit var distStatus: TextView
    private lateinit var distInstallBtn: Button
    private lateinit var batteryStatus: TextView
    private lateinit var batteryAllowBtn: Button
    private lateinit var batteryManualBtn: Button
    private lateinit var voiceGroup: RadioGroup
    private lateinit var voiceDemoBtn: Button
    private lateinit var voiceDemoStatus: TextView
    private lateinit var pttStatus: TextView
    private lateinit var pttBtn: Button

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        setContentView(R.layout.activity_setup_wizard)

        // Respect Android 15 edge-to-edge system bar / cutout insets so the
        // header and bottom Back/Skip/Next bar never overlap system chrome.
        val root = findViewById<View>(R.id.wizard_root)
        ViewCompat.setOnApplyWindowInsetsListener(root) { v, insets ->
            val bars = insets.getInsets(
                WindowInsetsCompat.Type.systemBars() or WindowInsetsCompat.Type.displayCutout(),
            )
            v.setPadding(bars.left, bars.top, bars.right, bars.bottom)
            insets
        }

        currentStep = savedInstanceState?.getInt(STATE_STEP, 1) ?: 1

        stepLabel = findViewById(R.id.wizard_step_label)
        progressBar = findViewById(R.id.wizard_progress)
        stepViews = listOf(
            findViewById(R.id.wizard_step_1),
            findViewById(R.id.wizard_step_2),
            findViewById(R.id.wizard_step_3),
            findViewById(R.id.wizard_step_4),
        )
        backBtn = findViewById(R.id.wizard_back)
        skipBtn = findViewById(R.id.wizard_skip)
        nextBtn = findViewById(R.id.wizard_next)

        originInput = findViewById(R.id.wizard_origin)
        originError = findViewById(R.id.wizard_origin_error)
        notifStatus = findViewById(R.id.wizard_notif_status)
        notifBtn = findViewById(R.id.wizard_notif_btn)
        distStatus = findViewById(R.id.wizard_dist_status)
        distInstallBtn = findViewById(R.id.wizard_dist_install_btn)
        batteryStatus = findViewById(R.id.wizard_battery_status)
        batteryAllowBtn = findViewById(R.id.wizard_battery_allow_btn)
        batteryManualBtn = findViewById(R.id.wizard_battery_manual_btn)
        voiceGroup = findViewById(R.id.wizard_voice_group)
        voiceDemoBtn = findViewById(R.id.wizard_voice_demo_btn)
        voiceDemoStatus = findViewById(R.id.wizard_voice_demo_status)
        pttStatus = findViewById(R.id.wizard_ptt_status)
        pttBtn = findViewById(R.id.wizard_ptt_btn)

        if (savedInstanceState == null) {
            originInput.setText(RatchetConfig.currentOrigin(this).orEmpty())
        }

        // Step 2 actions
        notifBtn.setOnClickListener {
            if (Build.VERSION.SDK_INT >= 33) {
                ActivityCompat.requestPermissions(
                    this,
                    arrayOf(Manifest.permission.POST_NOTIFICATIONS),
                    REQ_NOTIFICATIONS,
                )
            }
        }
        distInstallBtn.setOnClickListener {
            startActivity(Intent(Intent.ACTION_VIEW, Uri.parse("https://f-droid.org/packages/io.heckel.ntfy/")))
        }

        // Step 3 actions
        batteryAllowBtn.setOnClickListener {
            requestUnrestrictedBattery(this)
        }
        batteryManualBtn.setOnClickListener {
            openAppDetails(this)
        }

        // Step 4 actions
        when (PushStore.getVoiceAnnounceMode(this)) {
            PushStore.VOICE_MODE_ALWAYS -> voiceGroup.check(R.id.wizard_voice_always)
            PushStore.VOICE_MODE_OFF -> voiceGroup.check(R.id.wizard_voice_off)
            else -> voiceGroup.check(R.id.wizard_voice_headphones)
        }
        voiceGroup.setOnCheckedChangeListener { _, checkedId ->
            val mode = when (checkedId) {
                R.id.wizard_voice_always -> PushStore.VOICE_MODE_ALWAYS
                R.id.wizard_voice_off -> PushStore.VOICE_MODE_OFF
                else -> PushStore.VOICE_MODE_HEADPHONES
            }
            PushStore.setVoiceAnnounceMode(this, mode)
        }
        voiceDemoBtn.setOnClickListener {
            if (BackgroundVoiceService.isDemoRunning()) {
                BackgroundVoiceService.stopDemo(this)
            } else {
                BackgroundVoiceService.startDemo(this)
            }
        }
        pttBtn.setOnClickListener {
            startActivity(Intent(Settings.ACTION_ACCESSIBILITY_SETTINGS))
        }

        // Navigation buttons
        backBtn.setOnClickListener {
            if (currentStep > 1) {
                stopDemoIfRunning()
                currentStep -= 1
                renderStep()
            }
        }
        skipBtn.setOnClickListener {
            if (saveOriginIfValid() || RatchetConfig.currentOrigin(this) != null) {
                completeAndOpenRatchet()
            } else {
                originError.text = getString(R.string.settings_invalid_origin)
                originError.visibility = View.VISIBLE
            }
        }
        nextBtn.setOnClickListener {
            if (currentStep == 1) {
                if (!saveOriginIfValid()) {
                    originError.text = getString(R.string.settings_invalid_origin)
                    originError.visibility = View.VISIBLE
                    return@setOnClickListener
                }
                originError.visibility = View.GONE
            }
            if (currentStep < TOTAL_STEPS) {
                currentStep += 1
                renderStep()
            } else {
                completeAndOpenRatchet()
            }
        }

        renderStep()
        refreshDynamicStatus()
    }

    override fun onSaveInstanceState(outState: Bundle) {
        super.onSaveInstanceState(outState)
        outState.putInt(STATE_STEP, currentStep)
    }

    override fun onStart() {
        super.onStart()
        BackgroundVoiceService.setDemoListener { running, line ->
            updateDemoUi(running, line)
        }
    }

    override fun onStop() {
        BackgroundVoiceService.setDemoListener(null)
        stopDemoIfRunning()
        super.onStop()
    }

    override fun onResume() {
        super.onResume()
        refreshDynamicStatus()
        updateDemoUi(BackgroundVoiceService.isDemoRunning(), BackgroundVoiceService.currentDemoSentence())
    }

    override fun onRequestPermissionsResult(
        requestCode: Int,
        permissions: Array<out String>,
        grantResults: IntArray,
    ) {
        super.onRequestPermissionsResult(requestCode, permissions, grantResults)
        if (requestCode == REQ_NOTIFICATIONS) {
            refreshDynamicStatus()
        }
    }

    private fun renderStep() {
        stepLabel.text = getString(R.string.wizard_step_counter, currentStep, TOTAL_STEPS)
        progressBar.progress = currentStep
        stepViews.forEachIndexed { idx, view ->
            view.visibility = if (idx + 1 == currentStep) View.VISIBLE else View.GONE
        }
        backBtn.visibility = if (currentStep > 1) View.VISIBLE else View.INVISIBLE

        val hasOrigin = RatchetConfig.normalizeOrigin(originInput.text.toString()) != null ||
            RatchetConfig.currentOrigin(this) != null
        skipBtn.visibility = if (currentStep < TOTAL_STEPS && hasOrigin) View.VISIBLE else View.GONE
        nextBtn.setText(if (currentStep == TOTAL_STEPS) R.string.wizard_finish else R.string.wizard_next)
    }

    private fun refreshDynamicStatus() {
        // Step 2: Notifications & UnifiedPush distributor
        val hasNotif = hasNotificationPermission(this)
        notifStatus.text = getString(
            if (hasNotif) R.string.wizard_notif_granted else R.string.wizard_notif_needed,
        )
        notifStatus.setTextColor(if (hasNotif) COLOR_OK else defaultTextColor())
        notifBtn.visibility = if (hasNotif) View.GONE else View.VISIBLE

        val distributors = UnifiedPush.getDistributors(this)
        if (distributors.isNotEmpty()) {
            val label = distributors.firstOrNull { it == NTFY_PACKAGE }?.let { "ntfy" }
                ?: runCatching {
                    packageManager.getApplicationLabel(
                        packageManager.getApplicationInfo(distributors.first(), 0),
                    ).toString()
                }.getOrDefault(distributors.first())
            distStatus.text = getString(R.string.wizard_dist_found, label)
            distStatus.setTextColor(COLOR_OK)
            distInstallBtn.visibility = View.GONE
        } else {
            distStatus.text = getString(R.string.wizard_dist_missing)
            distStatus.setTextColor(defaultTextColor())
            distInstallBtn.visibility = View.VISIBLE
        }

        // Step 3: Battery optimization
        val unrestricted = isBatteryUnrestricted(this)
        batteryStatus.text = getString(
            if (unrestricted) R.string.wizard_battery_granted else R.string.wizard_battery_needed,
        )
        batteryStatus.setTextColor(if (unrestricted) COLOR_OK else defaultTextColor())
        batteryAllowBtn.visibility = if (unrestricted) View.GONE else View.VISIBLE

        // Step 4: Optional Volume PTT
        val pttEnabled = VolumePttService.isEnabled(this)
        pttStatus.text = getString(
            if (pttEnabled) R.string.wizard_ptt_enabled else R.string.wizard_ptt_optional,
        )
        pttStatus.setTextColor(if (pttEnabled) COLOR_OK else defaultTextColor())
    }

    private fun updateDemoUi(running: Boolean, currentSentence: String) {
        if (running) {
            voiceDemoBtn.setText(R.string.settings_bg_voice_demo_stop)
            voiceDemoStatus.visibility = View.VISIBLE
            voiceDemoStatus.text = buildString {
                append(getString(R.string.settings_bg_voice_demo_hint))
                if (currentSentence.isNotBlank()) {
                    append("\n\n“").append(currentSentence).append("”")
                }
            }
        } else {
            voiceDemoBtn.setText(R.string.settings_bg_voice_demo_start)
            voiceDemoStatus.visibility = View.GONE
            voiceDemoStatus.text = ""
        }
    }

    private fun saveOriginIfValid(): Boolean {
        val normalized = RatchetConfig.normalizeOrigin(originInput.text.toString()) ?: return false
        PushStore.setOrigin(this, normalized)
        originInput.setText(normalized)
        return true
    }

    private fun stopDemoIfRunning() {
        if (BackgroundVoiceService.isDemoRunning()) {
            BackgroundVoiceService.stopDemo(this)
        }
    }

    private fun completeAndOpenRatchet() {
        stopDemoIfRunning()
        PushStore.setSetupCompleted(this, true)
        val origin = RatchetConfig.currentOrigin(this)
        if (origin != null) {
            startActivity(
                Intent(this, RatchetTwaActivity::class.java).apply {
                    action = Intent.ACTION_VIEW
                    data = Uri.parse("$origin/")
                    addFlags(Intent.FLAG_ACTIVITY_NEW_TASK)
                },
            )
        }
        finish()
    }

    private fun defaultTextColor(): Int {
        val ta = obtainStyledAttributes(intArrayOf(android.R.attr.textColorPrimary))
        return try {
            ta.getColor(0, Color.WHITE)
        } finally {
            ta.recycle()
        }
    }

    companion object {
        private const val TOTAL_STEPS = 4
        private const val STATE_STEP = "wizard_step"
        private const val REQ_NOTIFICATIONS = 2001
        private const val NTFY_PACKAGE = "io.heckel.ntfy"
        private val COLOR_OK = Color.parseColor("#10B981")

        fun hasNotificationPermission(context: Context): Boolean =
            Build.VERSION.SDK_INT < 33 ||
                ContextCompat.checkSelfPermission(context, Manifest.permission.POST_NOTIFICATIONS) ==
                PackageManager.PERMISSION_GRANTED

        fun isBatteryUnrestricted(context: Context): Boolean {
            val pm = context.getSystemService(Context.POWER_SERVICE) as? PowerManager
            return pm?.isIgnoringBatteryOptimizations(context.packageName) == true
        }

        /**
         * Triggers Android's native 1-tap "Allow unrestricted battery" dialog,
         * falling back to App Info if the ROM blocks or omits the direct intent.
         */
        @SuppressLint("BatteryLife")
        fun requestUnrestrictedBattery(context: Context) {
            try {
                context.startActivity(
                    Intent(Settings.ACTION_REQUEST_IGNORE_BATTERY_OPTIMIZATIONS).apply {
                        data = Uri.parse("package:${context.packageName}")
                    },
                )
            } catch (_: Exception) {
                openAppDetails(context)
            }
        }

        fun openAppDetails(context: Context) {
            context.startActivity(
                Intent(Settings.ACTION_APPLICATION_DETAILS_SETTINGS).apply {
                    data = Uri.fromParts("package", context.packageName, null)
                },
            )
        }
    }
}
