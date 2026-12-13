package tech.rymcg.ratchet

import android.Manifest
import android.app.AlertDialog
import android.content.BroadcastReceiver
import android.content.Context
import android.content.Intent
import android.content.IntentFilter
import android.content.pm.PackageManager
import android.net.Uri
import android.os.Build
import android.os.Bundle
import android.widget.Button
import android.widget.TextView
import android.widget.Toast
import androidx.appcompat.app.AppCompatActivity
import androidx.core.app.ActivityCompat
import androidx.core.content.ContextCompat
import org.unifiedpush.android.connector.UnifiedPush

/**
 * Handles the `ratchet-push://pair?origin=...&code=...` deep link and manual
 * pairing requests. Stores the pending pair code, registers with a UnifiedPush
 * distributor (auto-selecting ntfy when available), and finishes back into the
 * TWA once `RatchetPushReceiver.onNewEndpoint` completes registration.
 */
class PairActivity : AppCompatActivity() {

    private val pairingReceiver = object : BroadcastReceiver() {
        override fun onReceive(context: Context, intent: Intent) {
            when (intent.action) {
                ACTION_PAIRING_COMPLETE -> onPaired()
                ACTION_PAIRING_FAILED -> onPairFailed(intent.getStringExtra(EXTRA_ERROR))
            }
        }
    }

    private var receiverRegistered = false

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        setContentView(R.layout.activity_pair)

        findViewById<Button>(R.id.pair_cancel).setOnClickListener { finish() }

        val uri = intent.data
        val origin: String?
        val code: String?
        val label = intent.getStringExtra(EXTRA_LABEL)?.takeIf { it.isNotBlank() }
            ?: Build.MODEL.ifBlank { "Android" }

        if (uri != null && uri.scheme == "ratchet-push" && uri.host == "pair") {
            origin = uri.getQueryParameter("origin")
            code = uri.getQueryParameter("code")
        } else {
            origin = intent.getStringExtra(EXTRA_ORIGIN)
            code = intent.getStringExtra(EXTRA_CODE)
        }

        if (origin.isNullOrBlank() || code.isNullOrBlank()) {
            setStatus(getString(R.string.pair_failed, "missing origin or code"))
            return
        }
        val normalizedOrigin = RatchetConfig.normalizeOrigin(origin)
        if (normalizedOrigin == null) {
            setStatus(getString(R.string.pair_failed, "origin must be https://<host>"))
            return
        }

        PushStore.setPendingOrigin(this, normalizedOrigin)
        PushStore.setPendingPairCode(this, code)
        PushStore.setPendingLabel(this, label)

        if (!requestNotificationPermissionIfNeeded()) {
            startDistributorFlow()
        }
    }

    override fun onRequestPermissionsResult(
        requestCode: Int,
        permissions: Array<out String>,
        grantResults: IntArray,
    ) {
        super.onRequestPermissionsResult(requestCode, permissions, grantResults)
        if (requestCode == REQ_NOTIFICATIONS) {
            startDistributorFlow()
        }
    }

    override fun onResume() {
        super.onResume()
        val filter = IntentFilter().apply {
            addAction(ACTION_PAIRING_COMPLETE)
            addAction(ACTION_PAIRING_FAILED)
        }
        ContextCompat.registerReceiver(this, pairingReceiver, filter, ContextCompat.RECEIVER_NOT_EXPORTED)
        receiverRegistered = true

        // Registration may have completed while we were paused/backgrounded.
        if (PushStore.getPendingPairCode(this) == null && PushStore.isPaired(this)) onPaired()
    }

    override fun onPause() {
        super.onPause()
        if (receiverRegistered) {
            unregisterReceiver(pairingReceiver)
            receiverRegistered = false
        }
    }

    private fun startDistributorFlow() {
        val distributors = UnifiedPush.getDistributors(this)
        if (distributors.isEmpty()) {
            showNoDistributor()
            return
        }
        val ntfy = distributors.firstOrNull { it == NTFY_PACKAGE }
        val chosen = ntfy ?: if (distributors.size == 1) distributors.first() else null
        if (chosen != null) {
            UnifiedPush.saveDistributor(this, chosen)
            UnifiedPush.registerApp(this)
            setStatus(getString(R.string.pair_working))
        } else {
            showDistributorPicker(distributors)
        }
    }

    private fun showDistributorPicker(distributors: List<String>) {
        val names = distributors.map { pkg ->
            try {
                packageManager.getApplicationLabel(packageManager.getApplicationInfo(pkg, 0)).toString()
            } catch (e: Exception) {
                pkg
            }
        }.toTypedArray()

        AlertDialog.Builder(this)
            .setTitle(R.string.pair_choose_distributor)
            .setItems(names) { _, which ->
                UnifiedPush.saveDistributor(this, distributors[which])
                UnifiedPush.registerApp(this)
                setStatus(getString(R.string.pair_working))
            }
            .setOnCancelListener { finish() }
            .show()
    }

    private fun showNoDistributor() {
        AlertDialog.Builder(this)
            .setTitle(R.string.pair_choose_distributor)
            .setMessage(R.string.pair_no_distributor)
            .setPositiveButton(R.string.pair_install_fdroid) { _, _ ->
                openUrl("https://f-droid.org/packages/io.heckel.ntfy/")
            }
            .setNeutralButton(R.string.pair_install_play) { _, _ ->
                openUrl("https://play.google.com/store/apps/details?id=io.heckel.ntfy")
            }
            .setNegativeButton(R.string.pair_cancel) { _, _ -> finish() }
            .show()
    }

    private fun openUrl(url: String) {
        startActivity(Intent(Intent.ACTION_VIEW, Uri.parse(url)))
    }

    /** Returns true if a runtime permission dialog was launched and we should wait for its result. */
    private fun requestNotificationPermissionIfNeeded(): Boolean {
        if (Build.VERSION.SDK_INT >= 33 &&
            ContextCompat.checkSelfPermission(this, Manifest.permission.POST_NOTIFICATIONS) !=
            PackageManager.PERMISSION_GRANTED
        ) {
            ActivityCompat.requestPermissions(
                this,
                arrayOf(Manifest.permission.POST_NOTIFICATIONS),
                REQ_NOTIFICATIONS,
            )
            return true
        }
        return false
    }

    private fun onPaired() {
        Toast.makeText(this, R.string.pair_success, Toast.LENGTH_SHORT).show()
        launchTwa()
        finish()
    }

    private fun onPairFailed(error: String?) {
        setStatus(getString(R.string.pair_failed, error ?: "unknown error"))
    }

    private fun launchTwa() {
        val origin = RatchetConfig.currentOrigin(this) ?: return
        val intent = Intent(this, RatchetTwaActivity::class.java).apply {
            action = Intent.ACTION_VIEW
            data = Uri.parse("$origin/")
            addFlags(Intent.FLAG_ACTIVITY_NEW_TASK)
        }
        startActivity(intent)
    }

    private fun setStatus(text: String) {
        findViewById<TextView>(R.id.pair_status).text = text
    }

    companion object {
        private const val NTFY_PACKAGE = "io.heckel.ntfy"
        private const val REQ_NOTIFICATIONS = 1001

        const val EXTRA_ORIGIN = "tech.rymcg.ratchet.extra.ORIGIN"
        const val EXTRA_CODE = "tech.rymcg.ratchet.extra.CODE"
        const val EXTRA_LABEL = "tech.rymcg.ratchet.extra.LABEL"

        const val ACTION_PAIRING_COMPLETE = "tech.rymcg.ratchet.action.PAIRING_COMPLETE"
        const val ACTION_PAIRING_FAILED = "tech.rymcg.ratchet.action.PAIRING_FAILED"
        const val EXTRA_ERROR = "tech.rymcg.ratchet.extra.ERROR"

        fun broadcastPairingComplete(context: Context, origin: String) {
            context.sendBroadcast(
                Intent(ACTION_PAIRING_COMPLETE)
                    .setPackage(context.packageName)
                    .putExtra(EXTRA_ORIGIN, origin),
            )
        }

        fun broadcastPairingFailed(context: Context, error: String) {
            context.sendBroadcast(
                Intent(ACTION_PAIRING_FAILED)
                    .setPackage(context.packageName)
                    .putExtra(EXTRA_ERROR, error),
            )
        }
    }
}
