package tech.rymcg.ratchet

import android.content.Intent
import android.net.Uri
import android.os.Bundle
import androidx.appcompat.app.AppCompatActivity

/**
 * Lightweight launcher router.
 *
 * On first install (until [SetupWizardActivity] is completed or skipped), opens
 * [SetupWizardActivity] to guide server URL, notification permission,
 * Unrestricted battery (required on Android 15+ for locked-screen voice), and
 * voice volume setup. Already-configured existing installs (paired +
 * notifications + unrestricted battery) skip straight to [RatchetTwaActivity].
 */
class EntryActivity : AppCompatActivity() {

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)

        val origin = RatchetConfig.currentOrigin(this)
        val alreadyConfigured = origin != null &&
            PushStore.isPaired(this) &&
            SetupWizardActivity.hasNotificationPermission(this) &&
            SetupWizardActivity.isBatteryUnrestricted(this)

        if (!PushStore.isSetupCompleted(this) && alreadyConfigured) {
            PushStore.setSetupCompleted(this, true)
        }

        val next = if (origin == null || !PushStore.isSetupCompleted(this)) {
            Intent(this, SetupWizardActivity::class.java)
        } else {
            Intent(this, RatchetTwaActivity::class.java).apply {
                action = Intent.ACTION_VIEW
                data = Uri.parse("$origin/")
                addFlags(Intent.FLAG_ACTIVITY_NEW_TASK)
            }
        }
        startActivity(next)
        finish()
    }
}
