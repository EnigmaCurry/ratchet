# Ratchet Android App & Push Notifications Design (Kotlin TWA + UnifiedPush)

This document specifies Ratchet's Android client and asynchronous push-notification architecture: a thin **Kotlin Trusted Web Activity (TWA)** shell living in `android/` (monorepo) paired with **UnifiedPush** (using `ntfy` as the default distributor) and **RFC 8291 end-to-end payload encryption**.

---

## 1. Architectural Rationale

| Option | Verdict | Why |
| :--- | :--- | :--- |
| **Full native Android rewrite** | Rejected | Ratchet's Web UI is ~24k lines of fast-moving, zero-dependency vanilla JS (`web/app.js`, `web/avatar.js`, `web/goldeneye.js`) with WebGL2/3D avatars, `xterm.js` tmux terminal, HTML5 canvas annotation studio, WebAudio 16 kHz dictation + 24 kHz PCM TTS, GFM/Mermaid, and `.7z.fido` WebCrypto export—and it already has a responsive phone layout (`640px` drawer + single-pane `chat \| files \| terminal` switcher). Rewriting it natively would double UI maintenance without improving core features. |
| **Bare Android `WebView` / Capacitor** | Rejected | Ratchet requires **WebAuthn + PRF (`hmac-secret`)** for vault enrollment, encrypted-Pod unlock, step-up auth, and `.7z.fido` export, pinned to the web RP ID. Bare Android `WebView` lacks reliable WebAuthn PRF support, isolates cookies from Chrome, and is blocked by many OAuth identity providers behind `oauth2-proxy`. |
| **Kotlin TWA + UnifiedPush (`ntfy`)** | **Chosen (V1)** | Chrome TWA renders the full responsive SPA full-screen (no URL bar) on the real web origin—giving full `oauth2-proxy` cookie sharing, WebAuthn PRF over NFC/USB/passkeys, microphone dictation, file pickers, WebGL2, and `xterm.js` for free—while the thin Kotlin shell owns native Android notification channels, per-bot grouping, deep-link routing, and UnifiedPush reception without any Google FCM dependency. |

### V1 Scope

* **In scope (V1):** Fullscreen Chrome TWA, `/.well-known/assetlinks.json` verification, PWA manifest + pass-through service worker, `#/bot/<id>` deep-link routing, UnifiedPush (`ntfy` distributor), RFC 8291 (`aes128gcm`) end-to-end push encryption, one-tap TWA pairing + QR/manual pairing fallback, focused-tab presence suppression, locked/encrypted-Pod redaction, and native Android notification channels + grouping.
* **Deferred (V1.5+):** Android Share Sheet ("Share to Ratchet Bot"), notification inline quick-reply (would require device-scoped reply auth), and offline message cache (`after_seq` + SSE `Last-Event-ID`).

---

## 2. System Topology

```mermaid
flowchart LR
    subgraph Ingress["d.rymcg.tech Traefik HTTPS"]
        AuthRoute["/ & /api/* (oauth2-proxy ForwardAuth)"]
        PublicRoute["/.well-known/assetlinks.json & /api/push/device/* (priority 1000, no ForwardAuth)"]
    end

    subgraph Control["Ratchet Go Control Plane"]
        API["HTTP API + Dynamic assetlinks.json + Device Pairing"]
        Hub["EventHub + Focused Presence Tracker"]
        Notifier["PushNotifier (RFC 8291 aes128gcm encryptor)"]
        DB["SQLite: push_devices, push_pair_codes, user_settings"]
    end

    subgraph Relay["UnifiedPush Relay (e.g. self-hosted ntfy)"]
        NtfySrv["ntfy Server (relays opaque ciphertext only)"]
    end

    subgraph Phone["Android Device"]
        NtfyApp["ntfy App (UnifiedPush Distributor)"]
        Kotlin["Ratchet Kotlin App (RatchetPushReceiver, PairActivity, PushSettingsActivity)"]
        TWA["Chrome TWA (Fullscreen SPA, WebAuthn PRF, oauth2-proxy cookies)"]
    end

    TWA -->|"HTTPS + proxy cookie"| AuthRoute --> API
    Kotlin -->|"Pair / rotate / unregister (pair code or device_secret)"| PublicRoute --> API
    API --> DB
    Hub --> Notifier
    Notifier --> DB
    Notifier -->|"HTTPS POST (RFC 8291 ciphertext)"| NtfySrv
    NtfySrv --> NtfyApp
    NtfyApp -->|"UnifiedPush Broadcast"| Kotlin
    Kotlin -->|"Notification tap -> https://host/#/bot/<id>"| TWA
```

---

## 3. Edge Routing & Digital Asset Links (Traefik + Go)

### 3.1 Traefik Bypass Routers (`deploy/docker-compose.yml`)

Android's Digital Asset Links (DAL) verifier fetches `https://<host>/.well-known/assetlinks.json` with `Accept: */*` and no cookies or `Sec-Fetch-*` headers. Today that falls through to the primary `forward-auth@docker` router and returns `401`. Similarly, the Kotlin background layer has no `oauth2-proxy` cookie jar and must reach its self-authenticated device endpoints directly.

Add two priority-`1000` routers alongside the existing `-webhooks` router in `deploy/docker-compose.yml`:

```yaml
# Public Android Digital Asset Links (priority 1000; fetched unauthenticated by Android/Chrome)
- "traefik.http.routers.${RATCHET_PROJECT_NAME:-ratchet}-assetlinks.rule=Host(`${RATCHET_TRAEFIK_HOST:-ratchet.d.rymcg.tech}`) && Path(`/.well-known/assetlinks.json`)"
- "traefik.http.routers.${RATCHET_PROJECT_NAME:-ratchet}-assetlinks.priority=1000"
- "traefik.http.routers.${RATCHET_PROJECT_NAME:-ratchet}-assetlinks.entrypoints=${RATCHET_TRAEFIK_ENTRYPOINT:-websecure}"
- "traefik.http.routers.${RATCHET_PROJECT_NAME:-ratchet}-assetlinks.service=${RATCHET_PROJECT_NAME:-ratchet}"

# Public push device registration/rotation router (priority 1000; self-authenticated via one-time pair code or device_secret)
- "traefik.http.routers.${RATCHET_PROJECT_NAME:-ratchet}-push-device.rule=Host(`${RATCHET_TRAEFIK_HOST:-ratchet.d.rymcg.tech}`) && PathPrefix(`/api/push/device/`)"
- "traefik.http.routers.${RATCHET_PROJECT_NAME:-ratchet}-push-device.priority=1000"
- "traefik.http.routers.${RATCHET_PROJECT_NAME:-ratchet}-push-device.entrypoints=${RATCHET_TRAEFIK_ENTRYPOINT:-websecure}"
- "traefik.http.routers.${RATCHET_PROJECT_NAME:-ratchet}-push-device.service=${RATCHET_PROJECT_NAME:-ratchet}"
```

> [!IMPORTANT]
> **Invariant Preserved:** General `/api/*` routes remain strictly behind `forward-auth@docker`. No general API bearer tokens are introduced; `/api/push/device/*` accepts only single-use pairing codes (for initial registration) or a device-scoped `device_secret` that can only update or delete that single `push_devices` row.

### 3.2 Dynamic `/.well-known/assetlinks.json` Handler (`internal/server/`)

`internal/ui/ui.go` uses `//go:embed dist` (which excludes dot-directories) and SPA-falls back unknown paths to `index.html`. Instead of committing signing fingerprints into static files, register `GET /.well-known/assetlinks.json` directly on Ratchet's unauthenticated `s.mux` (beside `/healthz` and `/api/webhooks/`):

* **Environment variables (`internal/config/config.go`):**
  * `RATCHET_ANDROID_PACKAGE` — Android application ID (default `tech.rymcg.ratchet`).
  * `RATCHET_ANDROID_SHA256_CERT_FINGERPRINTS` — comma-separated uppercase colon-delimited SHA-256 certificate fingerprints (e.g., `AA:BB:...:FF`, supporting both debug and release signing keys simultaneously).
* **Response:**
  * Returns `404 Not Found` when `RATCHET_ANDROID_SHA256_CERT_FINGERPRINTS` is empty.
  * Otherwise returns `200 OK` with `Content-Type: application/json` and `Cache-Control: public, max-age=300`:

```json
[
  {
    "relation": ["delegate_permission/common.handle_all_urls"],
    "target": {
      "namespace": "android_app",
      "package_name": "tech.rymcg.ratchet",
      "sha256_cert_fingerprints": [
        "AA:BB:CC:..."
      ]
    }
  }
]
```

---

## 4. Auth Bridge: Pairing Kotlin to Ratchet

Chrome TWA intentionally exposes **no JavaScript bridge** to the host Kotlin app, and Chrome keeps same-origin `https://` navigations inside the TWA instead of dispatching them back to a native Activity. To pair cleanly without a WebView or general API tokens, Ratchet uses a **short-lived, single-use pairing code** handed off via a **custom URI scheme** (`ratchet-push://pair?...`)—with a **QR code and copyable code** in the same modal for desktop-to-phone pairing.

```mermaid
sequenceDiagram
    participant TWA as "Ratchet Web UI (authed via oauth2-proxy)"
    participant Go as "Ratchet Go Control Plane"
    participant App as "Ratchet Kotlin App (PairActivity)"
    participant UP as "ntfy (UnifiedPush Distributor)"

    TWA->>Go: POST /api/push/pair-code { label? }
    Go-->>TWA: 201 { code, expires_at, pair_uri }
    TWA->>App: Tap "Open in Ratchet App" -> ratchet-push://pair?origin=...&code=...
    Note over TWA,App: Desktop fallback: scan QR or paste code in PushSettingsActivity
    App->>UP: UnifiedPush.register(context)
    UP-->>App: onNewEndpoint(endpointUrl)
    App->>App: Generate P-256 ECDH keypair + 16-byte auth secret (Android Keystore)
    App->>Go: POST /api/push/device/register { code, label, endpoint, p256dh, auth }
    Go->>Go: Rate-limit check, verify & consume code, SSRF-check endpoint, store push_devices
    Go-->>App: 201 { device_id, device_secret }
    App-->>TWA: Store credentials in Keystore-encrypted prefs, relaunch TWA
```

### 4.1 Authenticated Control-Plane Endpoints (behind `oauth2-proxy`)

| Method & Path | Purpose |
| :--- | :--- |
| `POST /api/push/pair-code` | Mints a single-use 128-bit pairing code (`TTL = 5m`) bound to the authenticated `user`. Returns `{ code, expires_at, pair_uri }` where `pair_uri` is `ratchet-push://pair?origin=<url-encoded>&code=<code>`. |
| `GET /api/push/devices` | Lists paired devices for `user`: `{ id, label, status, last_sent_at, last_error, created_at }`. **Never** returns `endpoint`, `auth_secret`, or `device_secret_hash`. |
| `DELETE /api/push/devices/{id}` | Revokes a paired device immediately. |
| `POST /api/push/devices/{id}/test` | Sends an immediate encrypted `"test"` push notification to verify end-to-end delivery. |
| `GET /api/account/notifications` | Returns `user_settings.push_prefs_json` normalized with defaults. |
| `PUT /api/account/notifications` | Updates `user_settings.push_prefs_json` (reply policy, encrypted-pod redaction, per-bot mutes). |
| `POST /api/presence` | Updates the active focused view `{ client_id, bot_id, visible }` for an existing SSE connection (see §6.2). |

### 4.2 Unauthenticated Device Endpoints (`/api/push/device/*`, self-authenticated)

Registered directly on `s.mux` (no `oauth2-proxy` middleware) with per-IP rate limiting (matching `Vault.CheckRateLimit` in `internal/vault/vault.go`):

| Method & Path | Auth | Behavior |
| :--- | :--- | :--- |
| `POST /api/push/device/register` | Single-use `code` (rate-limited, e.g. 5 failures / 15m per IP) | Validates and atomically consumes `code`; validates `endpoint` (SSRF check), `p256dh` (65-byte uncompressed P-256 point), and `auth` (16 bytes); inserts `push_devices` row with `SHA256(device_secret)`; returns `201 { device_id, device_secret }`. |
| `PUT /api/push/device/{id}` | `Authorization: Bearer <device_secret>` (constant-time SHA-256 compare) | Rotates `endpoint`, `p256dh`, `auth`, or `label` when the UnifiedPush distributor invokes `onNewEndpoint`, resetting `status = "active"` and clearing `last_error`. |
| `DELETE /api/push/device/{id}` | `Authorization: Bearer <device_secret>` | Self-unregisters the device when the user unpairs in Kotlin settings or UnifiedPush invokes `onUnregistered`. |
| `GET /api/push/device/{id}/check` | `Authorization: Bearer <device_secret>` | Low-frequency hourly backstop check (`?last_event_id=...&since=...`). Returns `{ has_event: false }` or `{ has_event: true, event_id, event_at, payload }` for the device's latest already-redacted notification payload if UnifiedPush missed it. |

---

## 5. End-to-End Push Encryption (RFC 8291) & Wire Format

UnifiedPush relays (whether self-hosted `ntfy`, `ntfy.sh`, or a Play Store `ntfy` app bridging through FCM) forward HTTP `POST` bodies from the application server to the device. To guarantee that push relays never observe chat snippets or bot names in plaintext, Ratchet encrypts every push body end-to-end using standard **WebPush `aes128gcm` (RFC 8291 + RFC 8188)**:

* **Zero-dependency Go encryptor (`internal/push/webpush.go`):** Implemented directly with Go stdlib `crypto/ecdh` (`ecdh.P256()`), `crypto/aes`, `crypto/cipher`, `crypto/sha256`, and `crypto/hmac`:
  1. Generate an ephemeral P-256 keypair `(asPriv, asPub)` and a random 16-byte `salt`.
  2. Compute `ecdh_secret = ECDH(asPriv, ua_pub)` where `ua_pub` is the device's stored `p256dh`.
  3. Derive `PRK_key = HKDF-Extract(salt = auth_secret, ikm = ecdh_secret)` and `IKM = HKDF-Expand(PRK_key, "WebPush: info\x00" || ua_pub || asPub, 32)`.
  4. Derive `PRK = HKDF-Extract(salt, IKM)`, `CEK = HKDF-Expand(PRK, "Content-Encoding: aes128gcm\x00", 16)`, and `NONCE = HKDF-Expand(PRK, "Content-Encoding: nonce\x00", 12)`.
  5. Encrypt `plaintext || 0x02` with AES-128-GCM and prepend the 86-byte RFC 8188 header (`salt || rs(4096) || idlen(65) || asPub`).
* **Kotlin decryptor (`PushCrypto.kt`):** Uses standard Android JCA (`EC` / `secp256r1` `KeyAgreement("ECDH")`, `Mac("HmacSHA256")`, `Cipher("AES/GCM/NoPadding")`), with the device P-256 private key, `auth_secret`, and `device_secret` stored encrypted at rest using an Android Keystore `AES/GCM/NoPadding` master key (avoiding deprecated `security-crypto` libraries).
* **Outbound HTTP request to the UnifiedPush endpoint:**
  * `POST <endpoint>`
  * `Content-Type: application/octet-stream`
  * `Content-Encoding: aes128gcm`
  * `TTL: 86400`
  * `Urgency: high` (`alert`, `interview`, `secret`) or `normal` (`reply`, `test`)
* **Plaintext JSON schema (before RFC 8291 encryption, kept well under UnifiedPush's 4096-byte ceiling):**

```json
{
  "v": 1,
  "id": "0195f7a2-...",
  "kind": "reply",
  "pod_id": "pod-123",
  "pod_name": "infra",
  "bot_id": "bot-456",
  "bot_name": "ops",
  "message_seq": 412,
  "title": "ops · infra",
  "body": "Deployment finished cleanly. 18/18 checks passed.",
  "deep_link": "/#/bot/bot-456",
  "redacted": false,
  "ts": "2026-12-13T03:00:00Z"
}
```

* `kind` is one of: `"reply"`, `"interview"`, `"secret"`, `"alert"`, `"test"`.
* `body` is plain-text stripped (Markdown collapsed) and truncated to 240 UTF-8 runes.

### SSRF Protection & Failure Handling

* **URL validation:** UnifiedPush endpoints are validated on register, rotate, and send: must be `https://` and must not resolve to loopback, link-local, metadata (`169.254.169.254`), or private RFC1918/ULA addresses unless `RATCHET_PUSH_ALLOW_PRIVATE_URLS=true` is explicitly configured (for LAN/Tailscale self-hosted `ntfy`).
* **Secret hygiene:** Endpoints are capability URLs—never written to `recordLog` (`internal/actor/engine.go`), stdout logs, or `GET /api/push/devices` responses (logs include only `device_id`, HTTP status, and target host).
* **Non-blocking delivery, transient retries & expiry:** Outbound push dispatch runs asynchronously on a bounded worker queue with a 10 s HTTP timeout so slow or unreachable push relays never stall `actor.go`. Transient network errors, HTTP `5xx`, and HTTP `429` (respecting `Retry-After`, capped at 30 s) retry up to 3 times with short exponential backoff (`2 s`, `5 s`, `15 s`). HTTP `404` or `410` immediately marks the device `status = "expired"` without retrying until the Kotlin app rotates the endpoint.
* **Hourly WorkManager backstop:** Each `push_devices` row records only its latest already-filtered, encrypted-Pod-redacted notification (`last_event_id`, `last_event_at`, `last_payload_json`)—no full outbox table. A periodic 1-hour Android `WorkManager` job (`PushBackstopWorker`, network-connected) calls `GET /api/push/device/{id}/check?last_event_id=...&since=...`; if `ntfy` silently missed an event, it posts the notification locally and marks it seen, while staying a silent no-op whenever `ntfy` or foreground app opens already delivered it.

---

## 6. Triggers, Focused Presence & Locked-Pod Privacy

### 6.1 Notification Triggers (`internal/actor/actor.go`)

All four notification-worthy events converge on two existing publish sites in `internal/actor/actor.go`:

| Trigger | Source Site | Push `kind` | Android Channel |
| :--- | :--- | :--- | :--- |
| Final assistant reply (`len(ToolCalls) == 0`) | `actor.go:409-430` | `reply` | `ratchet_replies` (`IMPORTANCE_DEFAULT`, grouped per bot) |
| `ask_questions` (`interview_prompt`) | `actor.go:480-502` | `interview` | `ratchet_action` (`IMPORTANCE_HIGH`) |
| `request_secret_file` / `request_secret_env` (`secret_prompt`) | `actor.go:485-502` | `secret` | `ratchet_action` (`IMPORTANCE_HIGH`) |
| `flag_alert` (`user_alert`) | `actor.go:488-502` | `alert` | `ratchet_alerts` (`IMPORTANCE_HIGH`) |

### 6.2 Focused-Tab Presence Suppression (`internal/actor/hub.go`)

Today `EventHub` (`internal/actor/hub.go`) tracks only a `map[chan model.SSEEvent]struct{}` with no per-tab focus metadata.

* **Connection-bound presence:** When `GET /api/events` opens an SSE stream, the server assigns a random `client_id`, registers a presence slot `{ user, bot_id, visible }` on `EventHub`, and emits an initial `connected` SSE event (`{"client_id": "..."}`).
* **Browser updates:** `web/app.js` sends `POST /api/presence` with `{ client_id, bot_id, visible: !document.hidden }` on `connected`, on `selectBot()`, and on `visibilitychange`. When the SSE stream disconnects, `EventHub.Unsubscribe` automatically removes that client's presence slot—eliminating stale presence after crashes or phone sleep.
* **Default notification policy (configurable in `user_settings.push_prefs_json`):**
  * **`reply`:** Send whenever **no** active SSE client has `visible == true && bot_id == targetBotID` (covers both async wakes—webhooks, cron, peer bots, background process exits—and long-running user prompts where the user locked their phone or switched tabs). Users can optionally narrow this to `async_only` (suppressing `ev.EventType == "user_message"`) or `off`, and mute specific `bot_id`s.
  * **`alert`, `interview`, `secret`:** Send whenever no visible SSE client is viewing `targetBotID` (with `always_push_alerts: true` default so critical `flag_alert` secret-exposure banners still alert even if another tab is open).

### 6.3 Locked / Encrypted Pod Privacy Guard

> [!CAUTION]
> `Store.GetBot` does **not** enforce Pod lock state (`internal/server/server.go:724` enforces it in HTTP handlers). `PushNotifier` must explicitly call `vault.PodLockState(pod)` (`internal/vault/vault.go:321`) before building any notification payload.

* If `pod.Encrypted` is true and **either** the Pod is currently locked **or** `redact_encrypted_pods` is enabled (default `true`):
  * Do not include `pod_name`, `bot_name`, `bot_id`, or message text in the notification payload.
  * Emit `title: "Ratchet"`, `body: "New activity in an encrypted Pod"`, `deep_link: "/"`, `redacted: true`.
* Because Ratchet's encrypted Pods also omit their bot roster when locked (`docs/design.md` §4.4), tapping a redacted notification opens Ratchet's main view where the user can touch their hardware security key (via WebAuthn PRF inside Chrome TWA) to unlock the Pod.

---

## 7. SQLite Schema Additions (`internal/store/`)

Following Ratchet's existing idempotent `schemaStatements` (`internal/store/schema.go`) and `ALTER TABLE` startup list (`internal/store/store.go`), add:

```sql
CREATE TABLE IF NOT EXISTS push_devices (
    id                 TEXT PRIMARY KEY,
    user               TEXT NOT NULL,
    label              TEXT NOT NULL DEFAULT '',
    endpoint           TEXT NOT NULL,
    p256dh             TEXT NOT NULL,
    auth_secret        TEXT NOT NULL,
    device_secret_hash TEXT NOT NULL,
    status             TEXT NOT NULL DEFAULT 'active', -- active | expired
    last_error         TEXT NOT NULL DEFAULT '',
    last_sent_at       TEXT,
    created_at         TEXT NOT NULL,
    updated_at         TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_push_devices_user ON push_devices(user);

CREATE TABLE IF NOT EXISTS push_pair_codes (
    code_hash   TEXT PRIMARY KEY,
    user        TEXT NOT NULL,
    label       TEXT NOT NULL DEFAULT '',
    expires_at  TEXT NOT NULL,
    created_at  TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_push_pair_codes_expires ON push_pair_codes(expires_at);
```

And one column added to `user_settings` via the startup `ALTER TABLE` list:

```sql
ALTER TABLE user_settings ADD COLUMN push_prefs_json TEXT NOT NULL DEFAULT '{}';
```

Default `push_prefs_json`:

```json
{
  "enabled": true,
  "replies_mode": "unfocused",
  "always_push_alerts": true,
  "redact_encrypted_pods": true,
  "muted_bot_ids": []
}
```

---

## 8. Web UI & PWA Prerequisites (`web/`, `internal/ui/`)

1. **Web App Manifest & Icons:**
   * Add `web/manifest.webmanifest` (`display: "standalone"`, `start_url: "/"`, `scope: "/"`, theme/background colors, `192x192` + `512x512` + maskable PNG icons).
   * Add `<link rel="manifest" href="/manifest.webmanifest">` to `web/index.html`.
   * Add `"manifest.webmanifest"` and the icon PNGs to the explicit asset list in `web/build.mjs`, and add `".webmanifest": "application/manifest+json"` in `internal/ui/ui.go`.
2. **Minimal Service Worker (`web/sw.js`):**
   * Registered from `web/app.js` on startup.
   * Pass-through fetch handler (never caches `/api/*` or SSE streams) so Chrome satisfies TWA/PWA installability without risking stale state or caching decrypted Pod content.
3. **Hash Deep-Link Router (`web/app.js`):**
   * Parse `#/bot/<bot_id>` during `init()` after `refreshPods()` (taking precedence over `localStorage["ratchet.selectedBotId"]`) and attach a `window.addEventListener("hashchange", ...)` handler so repeat notification taps switch bots live inside an already-open TWA.
   * Keep `location.hash` in sync (via `history.replaceState`) when the user switches bots, and gracefully fall back to the Pod list / unlock modal if the target bot belongs to a locked encrypted Pod.
4. **Presence Heartbeat (`web/app.js`):**
   * Capture `client_id` from the `connected` SSE event and `POST /api/presence` whenever `selectBot()` runs or `document.visibilityState` changes.
5. **User Menu → Notifications & Android App Modal (`web/app.js`):**
   * Add one new action to the user-menu popover (`web/app.js:1131-1185`) opening a modal modeled on `openAccountImageSettingsModal`:
     * **Pair Android Device:** calls `POST /api/push/pair-code`, renders a one-tap `ratchet-push://pair?...` button (for pairing directly inside the Android TWA), an inline SVG QR code (for desktop-to-phone pairing), a copyable pairing code, and a 5-minute countdown.
     * **Paired Devices:** lists devices with status (`Active` / `Expired`), last delivered timestamp, **Send Test**, and **Remove**.
     * **Notification Preferences:** toggle push enabled, reply mode (`When unfocused` / `Async wakes only` / `Off`), `Redact encrypted Pods`, `Always push alerts`, and per-bot mute toggles.

---

## 9. Kotlin Android App (`android/` Monorepo)

### 9.1 Directory Layout

```text
android/
├── settings.gradle.kts
├── build.gradle.kts
├── gradle.properties              # Default RATCHET_HOST, RATCHET_APPLICATION_ID
├── app/
│   ├── build.gradle.kts           # androidbrowserhelper + unifiedpush connector + okhttp
│   └── src/
│       ├── main/
│       │   ├── AndroidManifest.xml
│       │   ├── res/
│       │   │   ├── xml/shortcuts.xml           # Long-press shortcut -> PushSettingsActivity
│       │   │   └── mipmap-*/                   # Adaptive launcher + monochrome notification icons
│       │   └── java/tech/rymcg/ratchet/
│       │       ├── RatchetTwaActivity.kt       # LauncherActivity subclass (fullscreen TWA + deep links)
│       │       ├── PairActivity.kt             # Handles ratchet-push://pair + manual/QR entry
│       │       ├── PushSettingsActivity.kt     # Distributor status, re-pair/unpair, diagnostics
│       │       ├── RatchetPushReceiver.kt      # UnifiedPush MessagingReceiver
│       │       ├── PushCrypto.kt               # RFC 8291 aes128gcm decryptor + P-256 keygen
│       │       ├── PushStore.kt                # Android Keystore-encrypted local credential store
│       │       ├── PushApiClient.kt            # OkHttp client for /api/push/device/*
│       │       └── NotificationHelper.kt       # Channels, per-bot grouping, PendingIntent builder
│       └── test/java/tech/rymcg/ratchet/
│           └── PushCryptoTest.kt               # Cross-language RFC 8291 test vectors matching Go
```

### 9.2 Dependencies & SDK Targets

* `minSdk = 26` (Android 8.0 — native `NotificationChannel` + Android Keystore `EC`/`AES-GCM`), `targetSdk = 35`.
* `com.google.androidbrowserhelper:androidbrowserhelper` — Google's official TWA helper (`LauncherActivity`).
* `org.unifiedpush.android:connector` — UnifiedPush Android connector (binds automatically to `ntfy` or any other installed UnifiedPush distributor).
* `com.squareup.okhttp3:okhttp` — HTTPS calls to `/api/push/device/*`.
* `androidx.core:core-ktx` + `androidx.appcompat:appcompat` — `NotificationCompat` and lightweight pairing/settings UI (no Jetpack Compose needed for two tiny native screens).

### 9.3 Native Behavior Details

* **`RatchetTwaActivity`:**
  * Subclasses `com.google.androidbrowserhelper.trusted.LauncherActivity`.
  * Configures `default_url = https://${ratchetHost}/` via `manifestPlaceholders`.
  * Accepts `ACTION_VIEW` intents carrying `https://${ratchetHost}/#/bot/<id>` from notification `PendingIntent`s and launches Chrome TWA directly to that URL.
* **`PairActivity`:**
  * Registered with `<intent-filter>` for `ratchet-push://pair`.
  * Requests `POST_NOTIFICATIONS` permission on Android 13+ (`API 33+`) if not yet granted.
  * Calls `UnifiedPush.getDistributors(context)` — if `ntfy` (or another distributor) is present, registers with it via `UnifiedPush.register(context)`; if none is installed, displays a clear prompt directing the user to install `ntfy` (F-Droid or Play Store).
  * Once `onNewEndpoint` delivers the endpoint URL, generates a fresh P-256 keypair + 16-byte `auth` secret, calls `POST https://<origin>/api/push/device/register`, saves `{origin, deviceId, deviceSecret, privateKey, authSecret}` in `PushStore`, and finishes back into `RatchetTwaActivity`.
* **`RatchetPushReceiver` (`MessagingReceiver`):**
  * **`onMessage(context, message, instance)`:** Decrypts `message.content` with `PushCrypto`, parses JSON payload, and posts a notification via `NotificationHelper`:
    * `ratchet_alerts` (`IMPORTANCE_HIGH`) — `flag_alert`
    * `ratchet_action` (`IMPORTANCE_HIGH`) — `ask_questions`, `request_secret_*`
    * `ratchet_replies` (`IMPORTANCE_DEFAULT`) — assistant replies, grouped per `bot_id` (`setGroup("ratchet-bot:" + botId)`) with a group summary notification and `BigTextStyle` for readable previews.
    * `PendingIntent` targets `RatchetTwaActivity` with `https://<origin><deep_link>` and `FLAG_UPDATE_CURRENT | FLAG_IMMUTABLE`.
  * **`onNewEndpoint(context, endpoint, instance)`:** If a pairing flow is pending, completes registration; if already paired, calls `PUT https://<origin>/api/push/device/{deviceId}` with `Bearer <deviceSecret>` to rotate the endpoint seamlessly in the background.
  * **`onUnregistered(context, instance)`:** Best-effort `DELETE https://<origin>/api/push/device/{deviceId}` and marks local state unpaired.
* **`PushSettingsActivity`:**
  * Exposed via app long-press launcher shortcut (`Push Settings`) and `ACTION_APP_NOTIFICATION_SETTINGS`.
  * Shows current server origin, pairing state, active UnifiedPush distributor, manual pairing code input (for desktop-to-phone pairing), and **Unpair Device**.

---

## 10. Configuration & Operator Workflow

### Environment Variables

| Variable | Default | Purpose |
| :--- | :--- | :--- |
| `RATCHET_ANDROID_PACKAGE` | `tech.rymcg.ratchet` | Package name published in `/.well-known/assetlinks.json`. |
| `RATCHET_ANDROID_SHA256_CERT_FINGERPRINTS` | *(empty — returns 404)* | Comma-separated SHA-256 cert fingerprints for TWA / App Links verification. |
| `RATCHET_PUSH_ALLOW_PRIVATE_URLS` | `false` | Allow UnifiedPush endpoints resolving to private/LAN/Tailscale IPs (for internal self-hosted `ntfy`). |

### `Justfile` Additions

* `just android-build` — builds the release/debug APK in `android/` (`./gradlew assembleRelease`).
* `just android-fingerprint` — prints the colon-delimited SHA-256 fingerprint of the configured Android keystore ready to paste into `RATCHET_ANDROID_SHA256_CERT_FINGERPRINTS`.

---

## 11. Vertical Implementation Plan & Verification

1. **Slice 1 — Backend Push Core, RFC 8291 & Traefik/DAL:**
   * `internal/config`: Android DAL + push SSRF config fields.
   * `internal/store`: `push_devices`, `push_pair_codes`, `user_settings.push_prefs_json`.
   * `internal/push`: zero-dependency RFC 8291 `aes128gcm` encryptor, SSRF-checked async dispatcher, `404`/`410` expiry handling.
   * `internal/server`: `/.well-known/assetlinks.json`, `/api/push/pair-code`, `/api/push/devices*`, `/api/push/device/*`, `/api/account/notifications`.
   * `deploy/docker-compose.yml`: priority-1000 `-assetlinks` and `-push-device` Traefik routers.
2. **Slice 2 — Focused Presence & Actor Notification Hooks:**
   * `internal/actor/hub.go`: SSE `client_id` + per-connection `{bot_id, visible}` presence map + `POST /api/presence`.
   * `internal/actor/actor.go`: hook `PushNotifier` at final reply (`:430`) and `interview_prompt` / `secret_prompt` / `user_alert` (`:501`), with explicit `vault.PodLockState` redaction.
3. **Slice 3 — Web PWA, Deep Links & Notifications Modal:**
   * `web/manifest.webmanifest`, PNG icons, `web/sw.js`, `web/build.mjs`, `internal/ui/ui.go` MIME type.
   * `web/app.js`: `#/bot/<id>` router + `hashchange`, presence updates, and User Menu → **Notifications & Android App** modal (one-tap link + inline SVG QR + device list + test push + preferences).
4. **Slice 4 — Kotlin Android App (`android/`):**
   * Gradle project scaffold, `RatchetTwaActivity`, `PairActivity`, `RatchetPushReceiver`, `PushCrypto`, `PushStore`, `PushApiClient`, `NotificationHelper`, `PushSettingsActivity`.
   * Cross-language RFC 8291 test vector verified between Go (`go test ./internal/push/...`) and Kotlin (`./gradlew test`).

### End-to-End Verification Checklist

* `curl -i https://<host>/.well-known/assetlinks.json` without cookies returns `200 application/json` (never `401` or `text/html`).
* Installing the APK on Android launches Ratchet fullscreen with **no Chrome URL bar**, sharing Chrome's `oauth2-proxy` session and supporting WebAuthn PRF hardware-key unlock of an encrypted Pod.
* Tapping **Pair Android App** inside the TWA jumps to `PairActivity`, registers via `ntfy`, and shows the device as `Active` in the modal; **Send Test** delivers a decrypted notification.
* Backgrounding the app and triggering a webhook / cron / `ask_questions` / `flag_alert` delivers the notification on the matching channel; tapping it opens the TWA directly to `#/bot/<bot_id>`.
* Activity in a locked encrypted Pod delivers only the redacted generic notification (`title: "Ratchet"`, no pod/bot name or snippet).
