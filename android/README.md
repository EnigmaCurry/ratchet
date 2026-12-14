# Ratchet Android App (Kotlin TWA + UnifiedPush)

A thin Kotlin **Trusted Web Activity (TWA)** shell that renders the Ratchet web UI
full-screen in Chrome (sharing your FIDO2 login session cookie, WebAuthn PRF, WebGL2,
microphone, etc.) and adds native push notifications via **UnifiedPush** (default
distributor: **ntfy**). Push bodies are end-to-end encrypted with **RFC 8291
(`aes128gcm`)**, so the relay never sees chat snippets or bot names.

This directory is a self-contained Gradle project. **By default it builds a
universal, shareable APK with no hardcoded server URL**: on first launch it
prompts for your Ratchet instance URL (`https://...`), and you can switch
instances anytime via long-press → **Server & Push**.

---

## Prerequisites

### Nix (`nix develop`, recommended on NixOS / Linux / macOS)

A self-contained Nix flake in `android/flake.nix` provides JDK 17, Android SDK
(API 35 + build-tools 35.0.0 / 34.0.0 + `adb`), `just`, and the NixOS `aapt2`
Gradle override automatically:

```bash
cd android
nix develop
just test
just build          # builds debug APK (or `just build release`)
just deploy         # builds, installs via adb, and launches on your device
just fingerprint    # prints debug SHA-256 fingerprint (or `just fingerprint release`)
just logs           # tails Ratchet logcat tags
```

### Manual setup

* JDK 17 (or newer)
* Android SDK with **compileSdk 35** (Android Studio, or `ANDROID_HOME`/`local.properties`)
* A device/emulator running **Android 8.0 (API 26)** or newer

No FCM / Google Play Services is required.

---

## Configuration (Universal APK vs. Fullscreen TWA)

### Automatic host pickup from root `.env`

When the repo root `../.env` sets `RATCHET_TRAEFIK_HOST` (and/or
`RATCHET_ANDROID_PACKAGE`), `android/app/build.gradle.kts` automatically picks
it up for build-time Digital Asset Links (`asset_statements`) and default
origin—so `just build` / `just deploy` works with zero extra env vars.

### Universal shareable APK

To build a universal APK with no pre-verified host (even when `../.env` has
`RATCHET_TRAEFIK_HOST` set), pass an empty `RATCHET_HOSTS=`:

```bash
RATCHET_HOSTS= just build release
```

Anyone can install the universal APK, enter their own `https://...` Ratchet
server URL on first launch, and pair push notifications via UnifiedPush.

> **Chrome Custom Tab vs. URL-bar-free TWA:** Chrome only hides the top URL bar
> when *both* the server's `/.well-known/assetlinks.json` **and** the signed
> APK's compiled `asset_statements` declare each other. A universal APK works
> with any server in a **Chrome Custom Tab** (same Chrome engine, FIDO2 session
> cookies, WebAuthn PRF hardware-key unlock, WebGL2, `xterm.js`, mic dictation,
> UnifiedPush, and `#/bot/<id>` deep links), showing only Chrome's slim top URL
> bar.

### Optional build-time `RATCHET_HOSTS` (hide Chrome URL bar on known hosts)

If you want true URL-bar-free fullscreen TWA for one or more specific instances,
pass comma-separated `RATCHET_HOSTS` (or a single `RATCHET_HOST`) via env vars
or `android/local.properties`:

```bash
RATCHET_HOSTS=ratchet.example.com,ratchet2.example.com just build
```

The first host also becomes the default initial server URL, while still letting
you switch to any other Ratchet server at runtime.

| Property | Default | Purpose |
| :--- | :--- | :--- |
| `RATCHET_HOSTS` (or `RATCHET_HOST`) | *(empty — universal APK)* | Optional comma-separated hosts pre-declared in `asset_statements` for URL-bar-free fullscreen TWA. |
| `RATCHET_APPLICATION_ID` | `tech.rymcg.ratchet` | Android application id. Must match the server's `RATCHET_ANDROID_PACKAGE`. |
| `RATCHET_KEYSTORE_PATH` | *(empty)* | Release signing keystore (`.jks`/`.keystore`). |
| `RATCHET_KEYSTORE_PASSWORD` | *(empty)* | Keystore password. |
| `RATCHET_KEY_ALIAS` | *(empty)* | Key alias inside the keystore. |
| `RATCHET_KEY_PASSWORD` | *(empty)* | Key password. |

> If you change `RATCHET_APPLICATION_ID`, update the one `targetPackage` in
> `app/src/main/res/xml/shortcuts.xml` to match (it cannot use a Gradle
> placeholder).

---

## Building

```bash
# Debug APK (signed with the debug key, installable immediately)
cd android && ./gradlew assembleDebug
# Output: app/build/outputs/apk/debug/app-debug.apk

# Release APK (signed only when the four RATCHET_KEYSTORE_* values are set;
# otherwise produces app-release-unsigned.apk)
./gradlew assembleRelease
```

Or from the repo root: `just android-build` (builds both).

Install the debug APK:

```bash
adb install -r app/build/outputs/apk/debug/app-debug.apk
```

---

## Release signing

1. Generate a keystore (once):

   ```bash
   keytool -genkeypair -v -keystore ratchet-release.jks \
     -alias ratchet -keyalg RSA -keysize 2048 -validity 10000
   ```

2. Point the build at it in `android/local.properties`:

   ```properties
   RATCHET_KEYSTORE_PATH=/absolute/path/to/ratchet-release.jks
   RATCHET_KEYSTORE_PASSWORD=changeit
   RATCHET_KEY_ALIAS=ratchet
   RATCHET_KEY_PASSWORD=changeit
   ```

---

## SHA-256 certificate fingerprint (Digital Asset Links)

Chrome's TWA / App Links verification requires the signing certificate's
SHA-256 fingerprint to be published by the server in
`/.well-known/assetlinks.json`.

```bash
# For the release keystore configured above (or set the RATCHET_KEYSTORE_* env vars)
just android-fingerprint

# For the debug keystore (development only), use the debug keystore path:
keytool -list -v -keystore ~/.android/debug.keystore -alias androiddebugkey \
  -storepass android | awk '/SHA256:/{sub(/^[[:space:]]*SHA256:[[:space:]]*/, ""); print; exit}'
```

Copy the colon-delimited, uppercase fingerprint(s) into the server's
`RATCHET_ANDROID_SHA256_CERT_FINGERPRINTS` (comma-separated, supporting both
debug and release keys simultaneously) and ensure `RATCHET_ANDROID_PACKAGE`
matches `RATCHET_APPLICATION_ID`. The server then serves the matching
`assetlinks.json` (see `docs/android-twa.md` §3).

---

## Installing ntfy (UnifiedPush distributor)

UnifiedPush needs a distributor app; Ratchet auto-selects **ntfy**.

* F-Droid: <https://f-droid.org/packages/io.heckel.ntfy/>
* Play Store: <https://play.google.com/store/apps/details?id=io.heckel.ntfy>

Any UnifiedPush distributor works; if `ntfy` is absent `PairActivity` shows a
picker (or install guidance when none are installed). The distributor is only a
relay — it sees opaque RFC 8291 ciphertext.

---

## Pairing

**One-tap (inside the TWA):** open Ratchet in Chrome/TWA → User menu →
**Notifications & Android App** → **Pair Android Device**. Tapping the
`ratchet-push://pair?...` link opens `PairActivity`, which:

1. Requests `POST_NOTIFICATIONS` (Android 13+),
2. registers with the distributor and waits for its endpoint,
3. generates a P-256 ECDH keypair + 16-byte auth secret (Android Keystore),
4. calls `POST /api/push/device/register` with the one-time pairing code,
5. stores `{origin, deviceId, deviceSecret, privateKey, authSecret}` encrypted
   at rest, and relaunches the TWA.

**Desktop-to-phone (no QR scanner):** long-press the Ratchet launcher icon →
**Push Settings** → enter the server origin and pairing code → **Pair**.

**Unpair / re-register:** long-press → **Push Settings**.

---

## Notifications & channels

| Channel | Importance | `kind` |
| :--- | :--- | :--- |
| `ratchet_alerts` | High | `alert` |
| `ratchet_action` | High | `interview`, `secret` |
| `ratchet_replies` | Default (grouped per bot) | `reply`, `test` |

Tapping a notification opens the TWA directly to `https://<host>/#/bot/<id>`.

---

## Hourly backstop

In addition to UnifiedPush broadcasts, the app schedules a
**`PushBackstopWorker`** (WorkManager, hourly, network-required) that polls
`GET /api/push/device/{id}/check` so a silently-dead distributor never leaves
you missing bot messages all day. It is scheduled on pairing and app launch
(when paired), and cancelled on unpair. It only posts an event whose `event_id`
differs from the last-seen id, and records seen events via `PushStore`.

---

## Unit tests

`PushCryptoTest` verifies the RFC 8291 decryptor against the official
**RFC 8291 §5** test vector and a Ratchet JSON payload vector:

```bash
cd android && ./gradlew test
```

---

## Directory layout

```text
android/
├── settings.gradle.kts
├── build.gradle.kts
├── gradle.properties
├── local.properties.example
└── app/
    ├── build.gradle.kts
    └── src/
        ├── main/
        │   ├── AndroidManifest.xml
        │   ├── res/
        │   └── java/tech/rymcg/ratchet/
        │       ├── RatchetTwaActivity.kt
        │       ├── PairActivity.kt
        │       ├── PushSettingsActivity.kt
        │       ├── RatchetPushReceiver.kt
        │       ├── PushBackstopWorker.kt
        │       ├── PushCrypto.kt
        │       ├── PushStore.kt
        │       ├── PushApiClient.kt
        │       ├── NotificationHelper.kt
        │       ├── PushPayload.kt
        │       └── Base64Url.kt
        └── test/java/tech/rymcg/ratchet/PushCryptoTest.kt
```
