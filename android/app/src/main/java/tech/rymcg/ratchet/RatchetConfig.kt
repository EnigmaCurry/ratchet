package tech.rymcg.ratchet

import android.content.Context
import android.net.Uri

/**
 * Runtime-first server origin configuration.
 *
 * A universal APK leaves `BuildConfig.DEFAULT_ORIGIN` blank and reads the
 * user's saved Ratchet server URL from [PushStore]. If `RATCHET_HOSTS` (or
 * `RATCHET_HOST`) was optionally provided at build time, its first host serves
 * as the initial default origin until overridden at runtime.
 */
object RatchetConfig {

    fun defaultOrigin(): String? =
        BuildConfig.DEFAULT_ORIGIN.takeIf { it.isNotBlank() }

    /** Active Ratchet origin (`https://host[:port]`), or null if not yet configured. */
    fun currentOrigin(context: Context): String? =
        PushStore.getOrigin(context)
            ?.let { normalizeOrigin(it) }
            ?: defaultOrigin()

    /**
     * Normalizes user-entered or link-supplied server URLs to `https://host[:port]`.
     * Accepts bare hostnames (`ratchet.example.com`) by prepending `https://`.
     * Rejects non-https schemes, credentials, missing hosts, or whitespace.
     */
    fun normalizeOrigin(raw: String): String? {
        val trimmed = raw.trim()
        if (trimmed.isEmpty() || trimmed.any { it.isWhitespace() }) return null
        val candidate = if ("://" in trimmed) trimmed else "https://$trimmed"
        val uri = Uri.parse(candidate)
        if (!uri.scheme.equals("https", ignoreCase = true)) return null
        if (!uri.userInfo.isNullOrEmpty()) return null
        val host = uri.host?.trim()?.lowercase()
        if (host.isNullOrBlank()) return null
        val port = uri.port
        return if (port != -1 && port != 443) {
            "https://$host:$port"
        } else {
            "https://$host"
        }
    }

    /** True when [url] is an https URL sharing scheme, host, and port with [origin]. */
    fun isSameOrigin(url: String, origin: String): Boolean {
        val u = Uri.parse(url)
        val o = Uri.parse(origin)
        if (!u.scheme.equals("https", ignoreCase = true)) return false
        if (!o.scheme.equals("https", ignoreCase = true)) return false
        val uHost = u.host?.lowercase() ?: return false
        val oHost = o.host?.lowercase() ?: return false
        val uPort = if (u.port == -1) 443 else u.port
        val oPort = if (o.port == -1) 443 else o.port
        return uHost == oHost && uPort == oPort
    }
}
