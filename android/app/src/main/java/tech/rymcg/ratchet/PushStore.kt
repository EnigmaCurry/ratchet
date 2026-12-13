package tech.rymcg.ratchet

import android.content.Context
import android.security.keystore.KeyGenParameterSpec
import android.security.keystore.KeyProperties
import java.security.KeyStore
import java.time.Instant
import javax.crypto.Cipher
import javax.crypto.KeyGenerator
import javax.crypto.SecretKey
import javax.crypto.spec.GCMParameterSpec

/**
 * Encrypted-at-rest credential store backed by `SharedPreferences` and an
 * Android Keystore `AES/GCM/NoPadding` master key. No deprecated
 * `security-crypto` dependency: every sensitive value is individually sealed
 * with the keystore key and stored as base64.
 */
object PushStore {
    private const val PREFS = "ratchet_push_store"
    private const val KEY_ALIAS = "ratchet_push_master_key"
    private const val TRANSFORM = "AES/GCM/NoPadding"
    private const val IV_LEN = 12

    private const val K_ORIGIN = "origin"
    private const val K_DEVICE_ID = "deviceId"
    private const val K_DEVICE_SECRET = "deviceSecret"
    private const val K_LABEL = "label"
    private const val K_ENDPOINT = "endpoint"
    private const val K_UA_PUB = "uaPublicKeyB64"
    private const val K_UA_PRIV = "uaPrivateKeyB64"
    private const val K_AUTH = "authSecretB64"
    private const val K_PENDING_CODE = "pendingPairCode"
    private const val K_PENDING_ORIGIN = "pendingOrigin"
    private const val K_PENDING_LABEL = "pendingLabel"

    // Not secret; stored in plaintext (used for push backstop deduplication, setup & audio prefs).
    private const val K_LAST_EVENT_ID = "lastSeenEventId"
    private const val K_LAST_EVENT_AT = "lastSeenEventAt"
    private const val K_VOICE_ANNOUNCE_MODE = "voiceAnnounceMode"
    private const val K_SETUP_COMPLETED = "setupCompleted"

    const val VOICE_MODE_HEADPHONES = "headphones"
    const val VOICE_MODE_ALWAYS = "always"
    const val VOICE_MODE_OFF = "off"

    // --- encrypted prefs primitives -----------------------------------------

    private fun prefs(c: Context) =
        c.getSharedPreferences(PREFS, Context.MODE_PRIVATE)

    private fun masterKey(): SecretKey {
        val keyStore = KeyStore.getInstance("AndroidKeyStore").apply { load(null) }
        (keyStore.getKey(KEY_ALIAS, null) as? SecretKey)?.let { return it }

        val generator = KeyGenerator.getInstance(KeyProperties.KEY_ALGORITHM_AES, "AndroidKeyStore")
        generator.init(
            KeyGenParameterSpec.Builder(
                KEY_ALIAS,
                KeyProperties.PURPOSE_ENCRYPT or KeyProperties.PURPOSE_DECRYPT,
            )
                .setBlockModes(KeyProperties.BLOCK_MODE_GCM)
                .setEncryptionPaddings(KeyProperties.ENCRYPTION_PADDING_NONE)
                .build(),
        )
        return generator.generateKey()
    }

    private fun put(c: Context, key: String, value: String) {
        val cipher = Cipher.getInstance(TRANSFORM)
        cipher.init(Cipher.ENCRYPT_MODE, masterKey())
        val iv = cipher.iv
        val ct = cipher.doFinal(value.toByteArray(Charsets.UTF_8))
        val sealed = Base64Url.encode(iv + ct)
        prefs(c).edit().putString(key, sealed).apply()
    }

    private fun get(c: Context, key: String): String? {
        val sealed = prefs(c).getString(key, null) ?: return null
        return try {
            val data = Base64Url.decode(sealed)
            val iv = data.copyOfRange(0, IV_LEN)
            val ct = data.copyOfRange(IV_LEN, data.size)
            val cipher = Cipher.getInstance(TRANSFORM)
            cipher.init(Cipher.DECRYPT_MODE, masterKey(), GCMParameterSpec(128, iv))
            String(cipher.doFinal(ct), Charsets.UTF_8)
        } catch (e: Exception) {
            null
        }
    }

    private fun remove(c: Context, key: String) {
        prefs(c).edit().remove(key).apply()
    }

    private fun putPlain(c: Context, key: String, value: String) {
        prefs(c).edit().putString(key, value).apply()
    }

    private fun getPlain(c: Context, key: String): String? =
        prefs(c).getString(key, null)

    // --- typed accessors -----------------------------------------------------

    fun getOrigin(c: Context): String? = get(c, K_ORIGIN)
    fun setOrigin(c: Context, v: String) = put(c, K_ORIGIN, v)

    fun getDeviceId(c: Context): String? = get(c, K_DEVICE_ID)
    fun setDeviceId(c: Context, v: String) = put(c, K_DEVICE_ID, v)

    fun getDeviceSecret(c: Context): String? = get(c, K_DEVICE_SECRET)
    fun setDeviceSecret(c: Context, v: String) = put(c, K_DEVICE_SECRET, v)

    fun getLabel(c: Context): String? = get(c, K_LABEL)
    fun setLabel(c: Context, v: String) = put(c, K_LABEL, v)

    fun getEndpoint(c: Context): String? = get(c, K_ENDPOINT)
    fun setEndpoint(c: Context, v: String) = put(c, K_ENDPOINT, v)

    fun getUaPublicKeyB64(c: Context): String? = get(c, K_UA_PUB)
    fun setUaPublicKeyB64(c: Context, v: String) = put(c, K_UA_PUB, v)

    fun getUaPrivateKeyB64(c: Context): String? = get(c, K_UA_PRIV)
    fun setUaPrivateKeyB64(c: Context, v: String) = put(c, K_UA_PRIV, v)

    fun getAuthSecretB64(c: Context): String? = get(c, K_AUTH)
    fun setAuthSecretB64(c: Context, v: String) = put(c, K_AUTH, v)

    fun getPendingPairCode(c: Context): String? = get(c, K_PENDING_CODE)
    fun setPendingPairCode(c: Context, v: String) = put(c, K_PENDING_CODE, v)

    fun getPendingOrigin(c: Context): String? = get(c, K_PENDING_ORIGIN)
    fun setPendingOrigin(c: Context, v: String) = put(c, K_PENDING_ORIGIN, v)

    fun getPendingLabel(c: Context): String? = get(c, K_PENDING_LABEL)
    fun setPendingLabel(c: Context, v: String) = put(c, K_PENDING_LABEL, v)

    fun getLastSeenEventId(c: Context): String? = getPlain(c, K_LAST_EVENT_ID)
    fun setLastSeenEventId(c: Context, v: String) = putPlain(c, K_LAST_EVENT_ID, v)

    fun getLastSeenEventAt(c: Context): String? = getPlain(c, K_LAST_EVENT_AT)
    fun setLastSeenEventAt(c: Context, v: String) = putPlain(c, K_LAST_EVENT_AT, v)

    /** Background voice announcement policy ("headphones" default, "always", or "off"). */
    fun getVoiceAnnounceMode(c: Context): String =
        when (getPlain(c, K_VOICE_ANNOUNCE_MODE)) {
            VOICE_MODE_ALWAYS -> VOICE_MODE_ALWAYS
            VOICE_MODE_OFF -> VOICE_MODE_OFF
            else -> VOICE_MODE_HEADPHONES
        }

    fun setVoiceAnnounceMode(c: Context, mode: String) {
        val normalized = when (mode) {
            VOICE_MODE_ALWAYS -> VOICE_MODE_ALWAYS
            VOICE_MODE_OFF -> VOICE_MODE_OFF
            else -> VOICE_MODE_HEADPHONES
        }
        putPlain(c, K_VOICE_ANNOUNCE_MODE, normalized)
    }

    /** True once the user has completed or dismissed the first-run setup wizard. */
    fun isSetupCompleted(c: Context): Boolean =
        prefs(c).getBoolean(K_SETUP_COMPLETED, false)

    fun setSetupCompleted(c: Context, completed: Boolean) {
        prefs(c).edit().putBoolean(K_SETUP_COMPLETED, completed).apply()
    }

    /** Records a seen event id/timestamp (no-ops on blank values). */
    fun markEventSeen(c: Context, eventId: String?, eventAt: String?) {
        if (!eventId.isNullOrBlank()) setLastSeenEventId(c, eventId)
        if (!eventAt.isNullOrBlank()) setLastSeenEventAt(c, eventAt)
    }

    /** Marks "now" as the last-seen instant (called when the app is opened). */
    fun markOpenedNow(c: Context) {
        setLastSeenEventAt(c, Instant.now().toString())
    }

    fun isPaired(c: Context): Boolean =
        getDeviceId(c) != null && getDeviceSecret(c) != null && getEndpoint(c) != null

    fun clearPendingPair(c: Context) {
        remove(c, K_PENDING_CODE)
        remove(c, K_PENDING_ORIGIN)
        remove(c, K_PENDING_LABEL)
    }

    /**
     * Removes paired push credentials and pending state while preserving the
     * configured Ratchet server URL (`K_ORIGIN`) so the app still opens your
     * server after unpairing push notifications.
     */
    fun clear(c: Context) {
        val editor = prefs(c).edit()
        for (key in listOf(
            K_DEVICE_ID, K_DEVICE_SECRET, K_LABEL, K_ENDPOINT,
            K_UA_PUB, K_UA_PRIV, K_AUTH,
            K_PENDING_CODE, K_PENDING_ORIGIN, K_PENDING_LABEL,
            K_LAST_EVENT_ID, K_LAST_EVENT_AT,
        )) {
            editor.remove(key)
        }
        editor.apply()
    }
}
