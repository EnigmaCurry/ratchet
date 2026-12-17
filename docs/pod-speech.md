# Speech from inside a Pod

A Pod can be allowed to use the Ratchet server's text-to-speech voices from
programs running inside it. The avatar video tool (`video/`) is the first user.

It is **off by default** and switched on per Pod: **Pod Settings → Access →
Allow speech from this Pod** (`pods.speech_enabled`, `speech_enabled` in the
Pod API).

## How it works

A Pod has no network route to Ratchet and holds no Ratchet credential, and this
feature gives it neither. Instead, while a Pod that allows speech is running,
Ratchet runs a small relay inside its container:

- The relay listens on the Pod's loopback (port 8890, or any free port when
  that one is taken) and writes its address to
  `/workspace/.ratchet/speech.json` as `{"url": "http://127.0.0.1:8890/v1"}`.
- It carries each HTTP request to the server over its own stdin and stdout
  (a `docker exec` stream), and the answer back the same way.
- It is started when the Pod boots, when the setting is switched on, and again
  if it dies; it stops when the setting is switched off or the Pod sleeps.
  Ratchet never boots a Pod to start it.
- It is Ratchet's plumbing, not the Pod's work: it does not keep an idle Pod
  awake and is not shown among the Pod's processes.

## What the relay offers

| Request | Answer |
|---|---|
| `GET /v1/voices` | `{"default_voice": "...", "voices": [...]}` |
| `POST /v1/audio/speech` with `{"input", "voice", "tone", "response_format": "pcm"}` | 16-bit little-endian mono PCM; the sample rate is in `X-Sample-Rate` |

`voice` defaults to the server's default voice. `tone` applies to the Caramel
voices. Only `pcm` is offered. The text is spoken as written: the Pod owner's
pronunciation guide is not applied here, because it is already in the Pod at
`/workspace/.ratchet/tts-pronunciations.json` for the program to apply.

## Limits and what the permission means

- One request's text is at most 1000 characters, and a Pod has at most two
  requests in flight; more wait their turn.
- **Anything that can run in the Pod can speak**, bots' shell commands
  included, and uses the server's speech capacity. Nothing outside the Pod can
  reach the relay. That is the whole of the grant: the relay reaches no other
  part of Ratchet.
- There is no per-request seed, so a Caramel take asked for twice differs.
