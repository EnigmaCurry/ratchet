package tech.rymcg.ratchet

import java.math.BigInteger
import java.security.AlgorithmParameters
import java.security.KeyFactory
import java.security.KeyPairGenerator
import java.security.PrivateKey
import java.security.SecureRandom
import java.security.interfaces.ECPublicKey
import java.security.spec.ECGenParameterSpec
import java.security.spec.ECParameterSpec
import java.security.spec.ECPoint
import java.security.spec.ECPublicKeySpec
import java.security.spec.PKCS8EncodedKeySpec
import javax.crypto.Cipher
import javax.crypto.KeyAgreement
import javax.crypto.Mac
import javax.crypto.spec.GCMParameterSpec
import javax.crypto.spec.SecretKeySpec

/**
 * RFC 8291 (Web Push) + RFC 8188 ("aes128gcm") decryptor and P-256 key
 * generation for the device.
 *
 * Pure JCA so the exact same code runs on Android ART (Conscrypt/BouncyCastle)
 * and the desktop JVM (SunEC) used by `PushCryptoTest`.
 */
object PushCrypto {
    private const val CURVE = "secp256r1"
    private const val SALT_LEN = 16
    private const val KEY_ID_LEN = 65
    private const val HEADER_LEN = 86
    private const val TAG_LEN = 16
    private const val AES_GCM = "AES/GCM/NoPadding"
    private const val HMAC_SHA256 = "HmacSHA256"

    /**
     * Generates a fresh P-256 ECDH key pair.
     *
     * @return `Pair(publicKey65, privateKeyPkcs8)` where `publicKey65` is the
     *         raw 65-byte uncompressed SEC1 point (0x04 || X || Y) and
     *         `privateKeyPkcs8` is the PKCS#8 DER encoding of the private key.
     */
    fun generateKeyPair(): Pair<ByteArray, ByteArray> {
        val generator = KeyPairGenerator.getInstance("EC")
        generator.initialize(ECGenParameterSpec(CURVE))
        val kp = generator.generateKeyPair()
        return Pair(toUncompressed(kp.public as ECPublicKey), kp.private.encoded)
    }

    /** 16 cryptographically random bytes for the WebPush authentication secret. */
    fun generateAuthSecret(): ByteArray {
        val out = ByteArray(16)
        SecureRandom().nextBytes(out)
        return out
    }

    /**
     * Decrypts a WebPush `aes128gcm` body (RFC 8188 + RFC 8291).
     *
     * @param ciphertext          full wire body: header (86 bytes) || ciphertext || tag (16 bytes)
     * @param privateKeyPkcs8     device private key (PKCS#8 DER)
     * @param uaPubUncompressed65 device public key (65-byte uncompressed, 0x04-prefixed)
     * @param authSecret16        device authentication secret (16 bytes)
     * @return decrypted plaintext with trailing 0x00 padding and the 0x02
     *         delimiter stripped.
     */
    fun decrypt(
        ciphertext: ByteArray,
        privateKeyPkcs8: ByteArray,
        uaPubUncompressed65: ByteArray,
        authSecret16: ByteArray,
    ): ByteArray {
        require(ciphertext.size >= HEADER_LEN + TAG_LEN) {
            "ciphertext too short (${ciphertext.size} bytes)"
        }
        require(authSecret16.size == 16) { "auth secret must be 16 bytes" }
        require(uaPubUncompressed65.size == 65) { "ua public key must be 65 bytes" }

        // RFC 8188 header: salt (16) || rs (uint32 BE) || idlen (1) || keyid (65).
        val salt = ciphertext.copyOfRange(0, SALT_LEN)
        val idLen = ciphertext[20].toInt() and 0xFF
        require(idLen == KEY_ID_LEN) { "unsupported keyid length: $idLen" }
        val asPub = ciphertext.copyOfRange(21, HEADER_LEN)

        // ECDH(ua_private, as_public).
        val keyFactory = KeyFactory.getInstance("EC")
        val uaPriv = keyFactory.generatePrivate(PKCS8EncodedKeySpec(privateKeyPkcs8))
        val ecdhSecret = deriveSharedSecret(uaPriv, decodePublicKey(asPub))

        // HKDF (RFC 8291 §3.4), expanded into explicit HMAC-SHA-256 steps.
        val prkKey = hmac(authSecret16, ecdhSecret)
        val keyInfo = concat(
            "WebPush: info".toByteArray(Charsets.US_ASCII),
            byteArrayOf(0),
            uaPubUncompressed65,
            asPub,
        )
        val ikm = hmac(prkKey, concat(keyInfo, byteArrayOf(1)))
        val prk = hmac(salt, ikm)
        val cek = hmac(
            prk,
            concat(
                "Content-Encoding: aes128gcm".toByteArray(Charsets.US_ASCII),
                byteArrayOf(0),
                byteArrayOf(1),
            ),
        ).copyOfRange(0, 16)
        val nonce = hmac(
            prk,
            concat(
                "Content-Encoding: nonce".toByteArray(Charsets.US_ASCII),
                byteArrayOf(0),
                byteArrayOf(1),
            ),
        ).copyOfRange(0, 12)

        // AES-128-GCM; the 16-byte tag is appended to the ciphertext (no AAD).
        val encrypted = ciphertext.copyOfRange(HEADER_LEN, ciphertext.size)
        val cipher = Cipher.getInstance(AES_GCM)
        cipher.init(Cipher.DECRYPT_MODE, SecretKeySpec(cek, "AES"), GCMParameterSpec(128, nonce))
        val padded = cipher.doFinal(encrypted)

        // Strip trailing 0x00 padding, verify the 0x02 delimiter, strip it.
        var end = padded.size - 1
        while (end >= 0 && padded[end] == 0x00.toByte()) end--
        require(end >= 0 && padded[end] == 0x02.toByte()) { "invalid padding delimiter" }
        return padded.copyOfRange(0, end)
    }

    // --- internals ----------------------------------------------------------

    private fun deriveSharedSecret(privateKey: PrivateKey, publicKey: ECPublicKey): ByteArray {
        val agreement = KeyAgreement.getInstance("ECDH")
        agreement.init(privateKey)
        agreement.doPhase(publicKey, true)
        return agreement.generateSecret()
    }

    private fun decodePublicKey(uncompressed65: ByteArray): ECPublicKey {
        require(uncompressed65.size == 65 && uncompressed65[0] == 0x04.toByte()) {
            "public key must be a 65-byte uncompressed SEC1 point"
        }
        val x = BigInteger(1, uncompressed65, 1, 32)
        val y = BigInteger(1, uncompressed65, 33, 32)
        val spec = ECPublicKeySpec(ECPoint(x, y), p256Params())
        return KeyFactory.getInstance("EC").generatePublic(spec) as ECPublicKey
    }

    /** P-256 domain parameters via AlgorithmParameters (works on SunEC and Conscrypt). */
    private fun p256Params(): ECParameterSpec {
        val params = AlgorithmParameters.getInstance("EC")
        params.init(ECGenParameterSpec(CURVE))
        return params.getParameterSpec(ECParameterSpec::class.java)
    }

    private fun toUncompressed(pub: ECPublicKey): ByteArray {
        val w = pub.w
        val out = ByteArray(65)
        out[0] = 0x04
        copyPadded(w.affineX, out, 1)
        copyPadded(w.affineY, out, 33)
        return out
    }

    /** Copies a BigInteger coordinate into a fixed 32-byte big-endian slot. */
    private fun copyPadded(value: BigInteger, dst: ByteArray, offset: Int) {
        val raw = value.toByteArray()
        val len = raw.size
        when {
            len == 32 -> System.arraycopy(raw, 0, dst, offset, 32)
            len == 33 -> System.arraycopy(raw, 1, dst, offset, 32) // drop 0x00 sign byte
            len < 32 -> System.arraycopy(raw, 0, dst, offset + (32 - len), len) // left-pad
            else -> throw IllegalArgumentException("unexpected coordinate length $len")
        }
    }

    private fun hmac(key: ByteArray, data: ByteArray): ByteArray {
        val mac = Mac.getInstance(HMAC_SHA256)
        mac.init(SecretKeySpec(key, HMAC_SHA256))
        return mac.doFinal(data)
    }

    private fun concat(vararg parts: ByteArray): ByteArray {
        val out = ByteArray(parts.sumOf { it.size })
        var pos = 0
        for (part in parts) {
            System.arraycopy(part, 0, out, pos, part.size)
            pos += part.size
        }
        return out
    }
}
