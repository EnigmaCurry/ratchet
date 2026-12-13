package tech.rymcg.ratchet

import org.json.JSONObject
import org.junit.Assert.assertEquals
import org.junit.Assert.assertTrue
import org.junit.Test
import java.math.BigInteger
import java.security.AlgorithmParameters
import java.security.KeyFactory
import java.security.spec.ECGenParameterSpec
import java.security.spec.ECParameterSpec
import java.security.spec.ECPrivateKeySpec

/**
 * Cross-language RFC 8291 `aes128gcm` decryptor tests. The first vector is the
 * official RFC 8291 §5 / Appendix A example; the second is a Ratchet push JSON
 * payload encrypted with the identical key derivation.
 */
class PushCryptoTest {

    // RFC 8291 §5 test vector (inputs, and the ciphertext from the RFC body).
    private val rfcUaPrivScalar = "q1dXpw3UpT5VOmu_cf_v6ih07Aems3njxI-JWgLcM94"
    private val rfcUaPub = "BCVxsr7N_eNgVRqvHtD0zTZsEc6-VV-JvLexhqUzORcxaOzi6-AYWXvTBHm4bjyPjs7Vd8pZGH6SRpkNtoIAiw4"
    private val rfcAuth = "BTBZMqHH6r4Tts7J_aSIgg"
    private val rfcCiphertext = "DGv6ra1nlYgDCS1FRnbzlwAAEABBBP4z9KsN6nGRTbVYI_c7VJSPQTBtkgcy27mlmlMoZIIgDll6e3vCYLocInmYWAmS6TlzAC8wEqKK6PBru3jl7A_yl95bQpu6cVPTpK4Mqgkf1CXztLVBSt2Ks3oZwbuwXPXLWyouBWLVWGNWQexSgSxsj_Qulcy4a-fN"

    // Ratchet JSON payload vector (generated with the same RFC 8291 derivation;
    // plaintext is the docs/android-twa.md §5 sample schema with 0x02 || 0x00 0x00).
    private val ratchetUaPrivScalar = "oIZj16SY6g2-Xm-23ohuZH1VGnoh4eXpPPfbztHdYBY"
    private val ratchetUaPub = "BEYTb-9-7ahBBVw60VrI-76UhrpjfxU1rx1mJBIHdbgSAxoT78_P7HWfUAImGRAX5GTw6ALAokwo98pf9Ym6-xA"
    private val ratchetAuth = "vWCq-rFiBTWT3piCjpKPBw"
    private val ratchetCiphertext = "qf9B83_kgOWhu1ivv5BmLAAAEABBBKiJJGCuN1dVtlnjzFExz3uZBzsQlXKv7G8SzUYcCL1A9vJ_kcRS9jyNXOfCZu28wFRQeB16O7RnQBG7hp1MOuPSWRVI1FKLsMGGc9zFihk2k184bMVw-eqzwxhdcFLOVenlM7SQDY92KQ93_gSb0QOQSH7BLLPw_JS0SMLQXZP55RUy_TXgPAxhMzvbvudqfdII-ibzNuMBETduOrfMwuPNkGATaBlPnRB47NImNYAwYgGiMwf8zPw2CIQcwOqew3ZDw3UnJSWiAwIw52AseF4KWTRYm3bKZEOTEAuKUotWfci3pJej2BnF9pUaYtVpfWbh-lU-JKnL0BlDId7ncGGGg8kPPfCMIwTu3X7qoFiyFDjftFTUitYg5j0pSZzybEnW90CWgIJ7HUJABGgEE3SuT8MX7FSJix9FUsx4UHs8Z7ccCpVFKs2ZFNEynrx5PWiXUCWkUrzym-hP3Ykj1YyXop31CcfIT2RRc8t5kj6Rb2Xz8hM3fo-_55xW-pbwZnSiUXaP-QutysmhbSA"

    @Test
    fun decryptsRfc8291Section5TestVector() {
        val plain = PushCrypto.decrypt(
            Base64Url.decode(rfcCiphertext),
            pkcs8FromScalar(rfcUaPrivScalar),
            Base64Url.decode(rfcUaPub),
            Base64Url.decode(rfcAuth),
        )
        assertEquals("When I grow up, I want to be a watermelon", String(plain, Charsets.UTF_8))
    }

    @Test
    fun decryptsRatchetJsonPayload() {
        val plain = PushCrypto.decrypt(
            Base64Url.decode(ratchetCiphertext),
            pkcs8FromScalar(ratchetUaPrivScalar),
            Base64Url.decode(ratchetUaPub),
            Base64Url.decode(ratchetAuth),
        )
        val obj = JSONObject(String(plain, Charsets.UTF_8))
        assertEquals(1, obj.getInt("v"))
        assertEquals("reply", obj.getString("kind"))
        assertEquals("pod-123", obj.getString("pod_id"))
        assertEquals("infra", obj.getString("pod_name"))
        assertEquals("bot-456", obj.getString("bot_id"))
        assertEquals("ops", obj.getString("bot_name"))
        assertEquals(412L, obj.getLong("message_seq"))
        assertEquals("ops · infra", obj.getString("title"))
        assertEquals("/#/bot/bot-456", obj.getString("deep_link"))
        assertEquals(false, obj.getBoolean("redacted"))
        assertEquals("2026-12-13T03:00:00Z", obj.getString("ts"))
    }

    @Test
    fun generatedKeyMaterialHasExpectedShape() {
        val (pub, priv) = PushCrypto.generateKeyPair()
        assertEquals(65, pub.size)
        assertEquals(0x04.toByte(), pub[0])
        assertTrue(priv.isNotEmpty())
        assertEquals(16, PushCrypto.generateAuthSecret().size)
    }

    // --- helpers -------------------------------------------------------------

    /** Rebuilds a PKCS#8 DER private key from a raw 32-byte P-256 scalar. */
    private fun pkcs8FromScalar(scalarB64Url: String): ByteArray {
        val d = BigInteger(1, Base64Url.decode(scalarB64Url))
        val keyFactory = KeyFactory.getInstance("EC")
        val privateKey = keyFactory.generatePrivate(ECPrivateKeySpec(d, p256Params()))
        return privateKey.encoded
    }

    private fun p256Params(): ECParameterSpec {
        val params = AlgorithmParameters.getInstance("EC")
        params.init(ECGenParameterSpec("secp256r1"))
        return params.getParameterSpec(ECParameterSpec::class.java)
    }
}
