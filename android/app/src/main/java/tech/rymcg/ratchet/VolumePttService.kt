package tech.rymcg.ratchet

import android.accessibilityservice.AccessibilityService
import android.content.Context
import android.media.AudioManager
import android.os.Build
import android.os.Handler
import android.os.Looper
import android.os.VibrationEffect
import android.os.Vibrator
import android.os.VibratorManager
import android.provider.Settings
import android.view.KeyEvent
import android.view.accessibility.AccessibilityEvent

/**
 * Minimal key-filtering [AccessibilityService] for hardware Volume-button
 * Push-to-Talk while Ratchet's TWA is visible with Push-to-Talk enabled.
 *
 * - Does NOT retrieve window content (`canRetrieveWindowContent="false"`).
 * - Immediately passes every key untouched (`return false`) whenever Ratchet is
 *   not armed via [TwaPostMessageBridge.isPttArmed].
 * - While armed:
 *   - Quick tap (< [HOLD_THRESHOLD_MS]) adjusts media volume normally with UI.
 *   - Holding Volume Up or Volume Down (>= [HOLD_THRESHOLD_MS]) suppresses
 *     volume changes, gives a short haptic tick, and sends `ptt-start` /
 *     `ptt-stop` over [TwaPostMessageBridge].
 */
class VolumePttService : AccessibilityService() {

    private val handler = Handler(Looper.getMainLooper())
    private var activeKeyCode: Int = 0
    private var pttEngaged: Boolean = false

    private val holdRunnable = Runnable {
        if (activeKeyCode == 0 || !TwaPostMessageBridge.isPttArmed()) {
            resetState(sendStop = false)
            return@Runnable
        }
        pttEngaged = true
        vibrateMs(25L)
        TwaPostMessageBridge.sendPttStart()
    }

    override fun onServiceConnected() {
        super.onServiceConnected()
        TwaPostMessageBridge.setArmListener { armed ->
            if (!armed && (activeKeyCode != 0 || pttEngaged)) {
                resetState(sendStop = pttEngaged)
            }
        }
    }

    override fun onAccessibilityEvent(event: AccessibilityEvent?) {
        // Unused: this service only filters Volume Up/Down key events.
    }

    override fun onInterrupt() {
        resetState(sendStop = pttEngaged)
    }

    override fun onDestroy() {
        TwaPostMessageBridge.setArmListener(null)
        resetState(sendStop = pttEngaged)
        super.onDestroy()
    }

    override fun onKeyEvent(event: KeyEvent): Boolean {
        val code = event.keyCode
        if (code != KeyEvent.KEYCODE_VOLUME_UP && code != KeyEvent.KEYCODE_VOLUME_DOWN) {
            return false
        }

        // Never intercept hardware keys when Ratchet isn't visible + armed,
        // unless we're finishing an already-tracked key press.
        if (activeKeyCode == 0 && !TwaPostMessageBridge.isPttArmed()) {
            return false
        }

        return when (event.action) {
            KeyEvent.ACTION_DOWN -> {
                if (activeKeyCode == 0 && event.repeatCount == 0) {
                    activeKeyCode = code
                    pttEngaged = false
                    handler.removeCallbacks(holdRunnable)
                    handler.postDelayed(holdRunnable, HOLD_THRESHOLD_MS)
                    true
                } else if (code == activeKeyCode) {
                    // Consume auto-repeat downs while deciding or holding PTT.
                    true
                } else {
                    // Ignore the opposite volume button while holding PTT.
                    pttEngaged
                }
            }
            KeyEvent.ACTION_UP -> {
                if (code != activeKeyCode) {
                    return pttEngaged
                }
                handler.removeCallbacks(holdRunnable)
                val wasEngaged = pttEngaged
                activeKeyCode = 0
                pttEngaged = false

                if (wasEngaged) {
                    vibrateMs(15L)
                    TwaPostMessageBridge.sendPttStop()
                } else {
                    adjustMediaVolume(code == KeyEvent.KEYCODE_VOLUME_UP)
                }
                true
            }
            else -> false
        }
    }

    private fun resetState(sendStop: Boolean) {
        handler.removeCallbacks(holdRunnable)
        val wasEngaged = pttEngaged
        activeKeyCode = 0
        pttEngaged = false
        if (sendStop && wasEngaged) {
            TwaPostMessageBridge.sendPttStop()
        }
    }

    private fun adjustMediaVolume(raise: Boolean) {
        val am = getSystemService(Context.AUDIO_SERVICE) as? AudioManager ?: return
        val direction = if (raise) AudioManager.ADJUST_RAISE else AudioManager.ADJUST_LOWER
        am.adjustStreamVolume(AudioManager.STREAM_MUSIC, direction, AudioManager.FLAG_SHOW_UI)
    }

    private fun vibrateMs(ms: Long) {
        try {
            val vibrator = if (Build.VERSION.SDK_INT >= 31) {
                (getSystemService(Context.VIBRATOR_MANAGER_SERVICE) as? VibratorManager)?.defaultVibrator
            } else {
                @Suppress("DEPRECATION")
                getSystemService(Context.VIBRATOR_SERVICE) as? Vibrator
            }
            vibrator?.vibrate(VibrationEffect.createOneShot(ms, VibrationEffect.DEFAULT_AMPLITUDE))
        } catch (_: Exception) {
            // Haptics are strictly optional.
        }
    }

    companion object {
        private const val HOLD_THRESHOLD_MS = 260L

        /** Checks whether this AccessibilityService is currently enabled in Android Settings. */
        fun isEnabled(context: Context): Boolean {
            val enabled = Settings.Secure.getString(
                context.contentResolver,
                Settings.Secure.ENABLED_ACCESSIBILITY_SERVICES,
            ) ?: return false
            val fullName = "${context.packageName}/${VolumePttService::class.java.name}"
            val shortName = "${context.packageName}/.${VolumePttService::class.java.simpleName}"
            return enabled.split(':').any { it.equals(fullName, ignoreCase = true) || it.equals(shortName, ignoreCase = true) }
        }
    }
}
