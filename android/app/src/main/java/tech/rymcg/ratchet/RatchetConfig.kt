package tech.rymcg.ratchet

import android.net.Uri

/**
 * Build-time application configuration. The host comes from BuildConfig
 * (populated from RATCHET_HOST in gradle.properties / local.properties / env).
 */
object RatchetConfig {
    val host: String
        get() = BuildConfig.RATCHET_HOST

    val origin: String
        get() = "https://$host"

    /** True when [url] is an https URL on the configured host. */
    fun isValidHttpsUrl(url: String): Boolean {
        val uri = Uri.parse(url)
        return uri.scheme == "https" && uri.host == host
    }
}
