package tech.rymcg.ratchet

import org.json.JSONObject

/**
 * The plaintext schema of a decrypted push payload (see docs/android-twa.md §5).
 * `kind` is one of: "reply", "interview", "secret", "alert", "test".
 */
data class PushPayload(
    val v: Int,
    val id: String,
    val kind: String,
    val podId: String,
    val podName: String,
    val botId: String,
    val botName: String,
    val messageSeq: Long,
    val title: String,
    val body: String,
    val spokenText: String,
    val ttsVoice: String,
    val deepLink: String,
    val redacted: Boolean,
    val ts: String,
) {
    companion object {
        fun fromJson(text: String): PushPayload = fromJson(JSONObject(text))

        fun fromJson(o: JSONObject): PushPayload = PushPayload(
            v = o.optInt("v", 1),
            id = o.optString("id"),
            kind = o.optString("kind", "reply"),
            podId = o.optString("pod_id"),
            podName = o.optString("pod_name"),
            botId = o.optString("bot_id"),
            botName = o.optString("bot_name"),
            messageSeq = o.optLong("message_seq", 0),
            title = o.optString("title"),
            body = o.optString("body"),
            spokenText = o.optString("spoken_text"),
            ttsVoice = o.optString("tts_voice"),
            deepLink = o.optString("deep_link", "/"),
            redacted = o.optBoolean("redacted", false),
            ts = o.optString("ts"),
        )
    }
}
