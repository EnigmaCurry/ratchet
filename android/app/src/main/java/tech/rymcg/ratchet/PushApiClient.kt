package tech.rymcg.ratchet

import okhttp3.HttpUrl
import okhttp3.HttpUrl.Companion.toHttpUrlOrNull
import okhttp3.MediaType.Companion.toMediaType
import okhttp3.OkHttpClient
import okhttp3.Request
import okhttp3.RequestBody.Companion.toRequestBody
import okhttp3.Response
import org.json.JSONObject
import java.io.Closeable
import java.io.InputStream
import java.util.concurrent.TimeUnit

class PushApiException(val statusCode: Int, message: String) :
    Exception("push API error $statusCode: $message")

data class RegisterResult(val deviceId: String, val deviceSecret: String)

data class BackstopCheck(
    val hasEvent: Boolean,
    val eventId: String?,
    val eventAt: String?,
    val payload: PushPayload?,
)

class TtsStream(
    val sampleRateHz: Int,
    val body: InputStream,
    private val response: Response,
) : Closeable {
    override fun close() {
        response.close()
    }
}

/**
 * OkHttp client for the unauthenticated, self-authenticated device endpoints
 * (`POST /api/push/device/register`, `PUT`/`DELETE /api/push/device/{id}`).
 * Performs strict URL validation (https only) before any request is sent.
 * No redirect is followed: 307 and 308 would hand the pair code and the push
 * auth secret in the body to another server. It fails like any other status.
 */
object PushApiClient {
    private val JSON = "application/json; charset=utf-8".toMediaType()

    private val client = OkHttpClient.Builder()
        .connectTimeout(10, TimeUnit.SECONDS)
        .readTimeout(15, TimeUnit.SECONDS)
        .writeTimeout(15, TimeUnit.SECONDS)
        .followRedirects(false)
        .followSslRedirects(false)
        .build()

    /** Tighter timeouts for background TTS streaming so local fallback triggers quickly offline. */
    private val ttsClient = OkHttpClient.Builder()
        .connectTimeout(5, TimeUnit.SECONDS)
        .readTimeout(12, TimeUnit.SECONDS)
        .writeTimeout(5, TimeUnit.SECONDS)
        .followRedirects(false)
        .followSslRedirects(false)
        .build()

    fun register(
        origin: String,
        code: String,
        label: String,
        endpoint: String,
        p256dhB64: String,
        authB64: String,
    ): RegisterResult {
        requireHttps(endpoint, "endpoint")
        val url = base(origin).newBuilder()
            .addPathSegments("api/push/device/register")
            .build()
        val body = JSONObject()
            .put("code", code)
            .put("label", label)
            .put("endpoint", endpoint)
            .put("p256dh", p256dhB64)
            .put("auth", authB64)
            .toString()

        val request = Request.Builder().url(url).post(body.toRequestBody(JSON)).build()
        client.newCall(request).execute().use { response ->
            val text = response.body?.string().orEmpty()
            if (response.code != 201) throw PushApiException(response.code, parseError(text))
            val obj = JSONObject(text)
            return RegisterResult(obj.getString("device_id"), obj.getString("device_secret"))
        }
    }

    fun updateEndpoint(
        origin: String,
        deviceId: String,
        deviceSecret: String,
        endpoint: String,
        label: String,
        p256dhB64: String,
        authB64: String,
    ): Boolean {
        requireHttps(endpoint, "endpoint")
        val url = base(origin).newBuilder()
            .addPathSegments("api/push/device")
            .addPathSegment(deviceId)
            .build()
        val body = JSONObject()
            .put("endpoint", endpoint)
            .put("label", label)
            .put("p256dh", p256dhB64)
            .put("auth", authB64)
            .toString()

        val request = Request.Builder().url(url)
            .header("Authorization", "Bearer $deviceSecret")
            .put(body.toRequestBody(JSON))
            .build()
        client.newCall(request).execute().use { response ->
            val text = response.body?.string().orEmpty()
            if (response.code != 200) throw PushApiException(response.code, parseError(text))
            return JSONObject(text).optBoolean("ok", false)
        }
    }

    fun unregister(origin: String, deviceId: String, deviceSecret: String): Boolean {
        val url = base(origin).newBuilder()
            .addPathSegments("api/push/device")
            .addPathSegment(deviceId)
            .build()

        val request = Request.Builder().url(url)
            .header("Authorization", "Bearer $deviceSecret")
            .delete()
            .build()
        client.newCall(request).execute().use { response ->
            val text = response.body?.string().orEmpty()
            if (response.code != 200) throw PushApiException(response.code, parseError(text))
            return JSONObject(text).optBoolean("ok", false)
        }
    }

    /**
     * Backstop check: asks the server whether a push event arrived after the
     * last-seen event. `lastSeenEventId` / `lastSeenEventAt` are omitted when
     * blank. Non-200 responses throw [PushApiException] so the worker can
     * distinguish 401/404 (device gone) from transient errors.
     */
    fun checkLatestEvent(
        origin: String,
        deviceId: String,
        deviceSecret: String,
        lastSeenEventId: String?,
        lastSeenEventAt: String?,
    ): BackstopCheck {
        val builder = base(origin).newBuilder()
            .addPathSegments("api/push/device")
            .addPathSegment(deviceId)
            .addPathSegment("check")
        if (!lastSeenEventId.isNullOrBlank()) {
            builder.addQueryParameter("last_event_id", lastSeenEventId)
        }
        if (!lastSeenEventAt.isNullOrBlank()) {
            builder.addQueryParameter("since", lastSeenEventAt)
        }

        val request = Request.Builder().url(builder.build())
            .header("Authorization", "Bearer $deviceSecret")
            .get()
            .build()
        client.newCall(request).execute().use { response ->
            val text = response.body?.string().orEmpty()
            if (response.code != 200) throw PushApiException(response.code, parseError(text))
            val obj = JSONObject(text)
            val hasEvent = obj.optBoolean("has_event", false)
            val eventId = obj.optString("event_id").takeIf { it.isNotBlank() }
            val eventAt = obj.optString("event_at").takeIf { it.isNotBlank() }
            val payload = obj.optJSONObject("payload")?.let { PushPayload.fromJson(it) }
            return BackstopCheck(hasEvent, eventId, eventAt, payload)
        }
    }

    /**
     * Opens a streaming 16-bit signed mono PCM response from the generic
     * device-authenticated `POST /api/push/device/{id}/tts` endpoint. Caller
     * MUST close the returned [TtsStream].
     */
    fun streamTts(
        origin: String,
        deviceId: String,
        deviceSecret: String,
        text: String,
        voice: String,
    ): TtsStream {
        val url = base(origin).newBuilder()
            .addPathSegments("api/push/device")
            .addPathSegment(deviceId)
            .addPathSegment("tts")
            .build()
        val body = JSONObject()
            .put("text", text)
            .apply { if (voice.isNotBlank()) put("voice", voice) }
            .toString()

        val request = Request.Builder().url(url)
            .header("Authorization", "Bearer $deviceSecret")
            .post(body.toRequestBody(JSON))
            .build()
        val response = ttsClient.newCall(request).execute()
        if (response.code != 200) {
            val errText = response.use { it.body?.string().orEmpty() }
            throw PushApiException(response.code, parseError(errText))
        }
        val responseBody = response.body ?: run {
            response.close()
            throw PushApiException(0, "empty TTS response body")
        }
        val sampleRate = response.header("X-TTS-Sample-Rate")?.trim()?.toIntOrNull()
            ?.takeIf { it in 8000..48000 } ?: 24000
        return TtsStream(sampleRate, responseBody.byteStream(), response)
    }

    // --- validation / helpers ------------------------------------------------

    private fun base(origin: String): HttpUrl {
        val url = origin.trim().trimEnd('/').toHttpUrlOrNull()
            ?: throw PushApiException(0, "invalid origin: $origin")
        if (url.scheme != "https") throw PushApiException(0, "origin must use https")
        return url
    }

    private fun requireHttps(url: String, what: String) {
        val parsed = url.trim().toHttpUrlOrNull()
            ?: throw PushApiException(0, "invalid $what: $url")
        if (parsed.scheme != "https") throw PushApiException(0, "$what must use https")
    }

    private fun parseError(text: String): String = try {
        JSONObject(text).optString("error", text)
    } catch (e: Exception) {
        text
    }
}
