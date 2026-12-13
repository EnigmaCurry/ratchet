package tech.rymcg.ratchet

import java.util.Base64

/**
 * Base64url (RFC 4648 §5) helpers used everywhere for key material, matching
 * the Go backend's base64.RawURLEncoding. `java.util.Base64` is available on
 * API 26+ (our minSdk) and on the desktop JVM for unit tests.
 */
object Base64Url {
    fun encode(bytes: ByteArray): String =
        Base64.getUrlEncoder().withoutPadding().encodeToString(bytes)

    fun decode(value: String): ByteArray =
        Base64.getUrlDecoder().decode(value)
}
