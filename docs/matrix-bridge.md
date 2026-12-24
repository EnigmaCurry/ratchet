# Matrix Bridge

**Status: implemented.** All phases in §13 are written, and tested against both a
simulated homeserver and a real one (Synapse). Other homeservers are untested.

This document describes an optional bridge between Ratchet and a self-hosted
Matrix homeserver. Each bot in an opted-in Pod gets its own Matrix user and a
private room with the Pod's owner. Messages sent in that room land in the bot's
main chat, and the bot's replies are posted back to the room.

The bridge is off by default at two levels:

1. **Server:** `RATCHET_MATRIX_ENABLED` in the env file, default `false`. While
   it is off, the UI doesn't mention Matrix at all.
2. **Pod:** each Pod's owner opts that Pod in. Enabling the server setting
   bridges nothing by itself.

---

## 1. Goals and non-goals

### Goals

- Talk to any bot in an opted-in Pod from an ordinary Matrix client.
- One room per bot, so a room maps to exactly one Ratchet thread.
- No lost or duplicated prompts when Ratchet or the homeserver restarts.
- No weakening of Ratchet for installations or Pods that don't use the bridge.

### Non-goals for v1

- **Encrypted Pods** (§8.1).
- Matrix end-to-end encryption.
- Rooms with more than one human, or users on other homeservers.
- Task threads, media in either direction, and history backfill.
- Answering `ask_questions` prompts from Matrix. Secrets will *never* be
  accepted from Matrix, in any version.
- Streaming partial replies, reasoning or tool calls.

---

## 2. Mapping

| Ratchet | Matrix | Identifier |
| :--- | :--- | :--- |
| Ratchet itself | Bridge bot | `@<prefix>:<server>` |
| Pod | Private Space, owned by the bridge bot | alias `#<prefix>_pod_<pod id>:<server>` |
| Bot | Ghost user | `@<prefix>_<bot id>:<server>` |
| Bot's main thread | Private room, owned by the ghost | alias `#<prefix>_bot_<bot id>:<server>` |
| Pod owner | Their own Matrix account | linked MXID (§5) |

- `<prefix>` is `RATCHET_MATRIX_PREFIX`, default `ratchet`.
- Identifiers use database IDs, not names. Archiving a bot renames it, and a
  deleted Pod's slug can be used again, but a Matrix user ID is permanent. People see display names,
  which follow the bot's and Pod's names. For the same reason, don't change
  `<prefix>` or the server name once the bridge has been used: Ratchet would
  lose track of the rooms it made.
- The deterministic aliases make provisioning idempotent. If Ratchet stops
  between creating a room and saving its ID, the retry gets `M_ROOM_IN_USE`,
  resolves the alias, verifies that the ghost created it unfederated and
  invite-only with no unexpected members, and adopts it (or clears a stale alias
  if the ghost is no longer joined) instead of creating a duplicate room.
- A bot's room contains only the ghost and the owner, so clients present it as a
  direct chat with the bot.

Rooms are invite-only and created with `m.federate: false`. Power levels let the
owner send messages but not invite others or change room state, including turning
on encryption. The room creator must be left out of the power levels `users` map
in room version 12, where creators have implicit unlimited power.

---

## 3. Server configuration

| Variable | Default | Purpose |
| :--- | :--- | :--- |
| `RATCHET_MATRIX_ENABLED` | `false` | Master switch |
| `RATCHET_MATRIX_HOMESERVER_URL` | empty | Client-server API base URL, as reached from Ratchet |
| `RATCHET_MATRIX_SERVER_NAME` | empty | The part after `:` in the homeserver's MXIDs |
| `RATCHET_MATRIX_AS_TOKEN` | empty | Secret Ratchet presents to the homeserver |
| `RATCHET_MATRIX_HS_TOKEN` | empty | Secret the homeserver presents to Ratchet |
| `RATCHET_MATRIX_PREFIX` | `ratchet` | Appservice ID and user/alias namespace; must differ between Ratchet instances sharing a homeserver |
| `RATCHET_MATRIX_APPSERVICE_URL` | Ratchet's own origin | Ratchet's base URL, as reached from the homeserver |

Settings are read at startup, so changing one needs a restart. They belong in
`internal/config`, `.env.example`, `deploy/docker-compose.yml`,
`deploy/podman/install.sh` and `scripts/config.sh`. The config script asks
whether to enable the bridge, asks the remaining questions only on "yes", and
generates blank tokens.

**Validation.** When enabled, `Config.Validate` rejects a missing URL, server
name or token, tokens that are equal or shorter than 32 characters, and an
invalid prefix. When disabled, the other
variables are ignored. An unreachable homeserver never prevents startup.

### Installation

1. Set the variables above.
2. Run `ratchet matrix registration > ratchet-registration.yaml` (on a Compose
   or Podman install, `just matrix registration > ratchet-registration.yaml`).
3. Add that file to the homeserver's appservice configuration and restart the
   homeserver.
4. Restart Ratchet and run `ratchet doctor`.

The generated file:

```yaml
id: ratchet
url: https://ratchet.example.com
as_token: "<RATCHET_MATRIX_AS_TOKEN>"
hs_token: "<RATCHET_MATRIX_HS_TOKEN>"
sender_localpart: ratchet
rate_limited: false
namespaces:
  users:
    - exclusive: true
      regex: '^@ratchet_[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}:example\.com$'
  aliases:
    - exclusive: true
      regex: '^#ratchet_(pod|bot)_[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}:example\.com$'
  rooms: []
```

`ratchet doctor` checks the token and server name, checks the homeserver's
HTTP `Date` header for clock skew against Ratchet (warning if they differ by
more than 5 seconds), and uses the appservice ping endpoint to test both
directions. The homeserver must trust Ratchet's TLS certificate, so
`RATCHET_TLS_MODE=selfsigned` fails this check unless that certificate is
explicitly trusted there.

### When disabled

`RATCHET_MATRIX_ENABLED=false` means:

- `GET /api/me` returns `matrix_enabled: false`, and the UI renders no Matrix
  controls, status or help text. They are absent, not greyed out.
- No Matrix routes are registered, neither `/_matrix/app/v1/*` nor the
  management API.
- No bridge goroutines start and no requests go to the homeserver.
- Existing links and Pod opt-ins stay in the database, dormant. Turning the
  setting back on restores them without replaying what was missed (§7.3).

The server enforces all of this. Hiding the UI is not the access control.

---

## 4. Architecture

```mermaid
flowchart LR
    C["Owner's Matrix client"] <--> HS["Homeserver"]
    HS -->|"PUT /_matrix/app/v1/transactions"| IN["Inbound handler"]
    subgraph Ratchet
        IN --> E["Actor engine: deliver()"]
        E --> DB[("SQLite messages")]
        E -->|"event hub: wake-up only"| W["Per-room worker"]
        DB -->|"rows after cursor"| W
    end
    W -->|"client-server API, as the ghost"| HS
```

The bridge is a new package, `internal/matrix`, inside the Ratchet binary. A
separate process would need a new API credential, because the main API is
authenticated by passkey sessions.

**Client library.** v1 uses a small hand-written client on `net/http`. Without
E2EE it needs about a dozen JSON endpoints, and `mautrix-go` would add many
dependencies, including a second SQLite driver, to a deliberately short
`go.mod`. Matrix E2EE should not be hand-written: if it is added, revisit
`mautrix-go` then. Rendering Markdown to HTML does justify one new dependency,
`goldmark`, with raw HTML disabled.

### Changes to existing code

| Area | Change |
| :--- | :--- |
| `actor.Engine` | `SendUserMessageFrom` taking an origin and a request ID (`deliver` deduplicates on `(bot_id, request_id)`) plus `CheckBotLLMReady` for pre-delivery LLM readiness checks |
| `messages` table | New `origin` column, `''` or `matrix` |
| `store` | Tables for links, opt-ins, rooms and cleanup (§9) |
| `server` | Routes, and `matrix_enabled` in `/api/me` |
| `web/app.js` | Account linking, Pod toggle, "via Matrix" label |

`origin` is written in the same insert as the message. That is what prevents
echoes: a separate event-to-message table could be missing its row after a
crash, and the owner's own message would be posted back to them.

**Provisioning.** One reconciler compares the opted-in Pods with the rooms that
exist and fixes the difference: creating, renaming, inviting, leaving. It runs
when something changes and once a minute, so a missed event or a homeserver
outage only delays it. API requests change the database and return at once.

---

## 5. Linking a Matrix account

A user must prove they control an MXID before any Pod can use it.

1. In account settings, the user enters their MXID. It must match the Matrix
   user-ID grammar on `RATCHET_MATRIX_SERVER_NAME`, is canonicalized to
   lowercase for uniqueness, rate limits and bridge-namespace checks, and
   cannot claim the bridge's own prefix.
2. The bridge bot invites that account to a direct room and posts a one-time
   code. The message names the Ratchet server and says to ignore it if
   unexpected.
3. The user enters the code in Ratchet, in their logged-in session.

Codes are stored hashed, expire after 10 minutes and allow five attempts.
Requests are rate-limited per user and per canonical target MXID, so the form
can't be used to spam someone. One MXID links to at most one Ratchet user.

Unlinking stops bridging for all of that user's Pods immediately and removes
any pending DM invitation.

---

## 6. Pod opt-in

**Pod Settings → Access → Matrix bridge.** Only the Pod's owner can change it.

| State | What the UI shows |
| :--- | :--- |
| Server setting off | Nothing |
| No linked MXID | Prompt to link an account first |
| Encrypted Pod | Unavailable, with the reason |
| Available | Toggle, plus a warning that chat text will be stored on the homeserver |
| On | Status, last error, and a re-invite button |

**Turning it on** creates the Space, then a ghost and room for each active,
non-task bot, and invites the owner. Bots added later are provisioned
automatically. Bridging starts from that moment, with no backfill.

**Turning it off** stops both directions immediately. Rooms are kept, and
messages sent in the meantime are skipped rather than replayed later.

**Remove from Matrix** is separate: the ghosts post a notice, remove the owner,
drop their aliases and leave. This does not erase history. Only the homeserver's
administrator can purge that, and the UI says so. Turning the bridge on again
creates new rooms.

| Event | Effect |
| :--- | :--- |
| Bot or Pod renamed | Display name or Space name updated |
| Bot archived | Notice posted; room goes quiet |
| Bot restored | Bridging resumes from that point |
| Bot or Pod deleted | Same as "Remove from Matrix" |
| Pod history reset | Notice posted; Matrix keeps its copy |
| Owner leaves a room | That room pauses until they use re-invite |
| Pod exported or restored | The opt-in is not in the archive; a restored Pod starts off |

---

## 7. Message flow

### 7.1 Matrix to Ratchet

The homeserver sends batches to `PUT /_matrix/app/v1/transactions/{txnId}`,
authenticated with `Authorization: Bearer <hs_token>` and compared in constant
time. This route sits on the root mux, outside session middleware, like webhook
ingress.

An event becomes a prompt only if **all** of these hold:

1. The room is one the bridge created, and is active.
2. The Pod is opted in and not encrypted, and the bot is not archived.
3. The sender is exactly the linked MXID of the Pod's current owner.
4. That Ratchet account is enabled and still has access to the Pod.
5. It is an `m.room.message` of type `m.text`, and not an edit.
6. It was sent after bridging last started for that room (§7.3).

It is then delivered as an ordinary `user_message`, with the owner's Ratchet
identity as sender and `matrix:<event id>` as the request ID. The ghost sends a
read receipt once the message is stored.

| Input | Handling |
| :--- | :--- |
| Edit | Ignored, with a notice. The bot may already have acted on the original |
| Redaction | No effect on Ratchet; documented for users |
| Media, encrypted or other unsupported message | Notice explaining it wasn't delivered |
| Reply | Delivered as text, with the quoted fallback removed |
| Reaction | Ignored |
| Any other sender | Ignored and logged without content |

**Acknowledgement.** Homeservers deliver transactions in order and retry
failures, so one permanently failing event would block every room. Ratchet
persists acknowledged transaction IDs (`matrix_transactions`) and handled event
IDs (`matrix_seen_events`) across restarts, caps each batch (8 MiB, 1,000
events) and bounds concurrent transactions and background tasks. It returns
`200` once each event is stored or deliberately rejected — including
allowlisted permanent refusals (locked Pod, disabled account, quota,
unapproved image, missing or unavailable LLM model including dormant grants),
which post a sanitized room notice rather than retrying —
and `503` for temporary or unknown faults (such as a locked or closing
database, unavailable secrets key, context cancellation or shutdown), never recording undelivered events
as seen while shutting down. A transiently failing event that fails five times
during normal operation is dropped, with a notice asking the owner to send it
again.

### 7.2 Ratchet to Matrix

Each active room has one worker and a persistent cursor, `last_bridged_seq`. The
event hub only wakes the worker, which reads what to send from the database. The
hub can't be the source because it evicts slow subscribers.

| Message | Posted as |
| :--- | :--- |
| Final bot reply (assistant message with no tool calls) | `m.text` from the ghost |
| Your message typed in the web UI | `m.notice`, prefixed "You, in Ratchet:" |
| Message with origin `matrix` | Not posted; it is already there |
| User alert | `m.text`, prefixed "Alert:" |
| `ask_questions` prompt | The questions as text, with a link to the bot in Ratchet |
| Secret request | The secret's name and a link. Never a value |
| Error notice | Sanitized generic `m.notice` with a link to Ratchet (never internal URLs, upstream bodies or internal control tags) |
| Everything else | Not posted |

- Final replies are bridged whatever triggered them, including timers, webhooks
  and other bots.
- Stored user messages are wrapped in Ratchet's `<event>` envelope and must be
  unwrapped first. `<voice>` tags are removed from replies.
- Matrix events are limited to 65,536 bytes including metadata. Long replies are
  split at paragraph boundaries, closing and reopening code fences, with a
  target of 24 KiB of Markdown per part to leave room for the HTML copy.
- Each send uses a transaction ID derived from the message sequence and part
  number, so a retry after a crash is normally deduplicated by the homeserver.
- The cursor moves only after every part is accepted.
- Before every outbound send, the worker re-checks that the room is active, the
  Pod bridge is enabled and unencrypted, the bot is not archived, the owner's
  account is active with access to the Pod, and the room's MXID still matches
  the owner's linked MXID; otherwise it drops without queuing.
- While the bot is working, the ghost shows a typing indicator with a bounded
  lifetime, cleared on completion, bot delete/archive, Pod disable, unlink,
  user disable, hub reconnect and shutdown.

### 7.3 Restart, or deliberately off?

These need opposite behaviour. After a **restart or outage**, the bridge catches
up in both directions. After being **switched off**, it must not replay anything.

- Each room stores `bridge_from`, the time bridging last started (or history
  was last reset). Events with `origin_server_ts < bridge_from` (at millisecond
  precision, with no backward skew allowance) are acknowledged and dropped
  before any idle-room reply or leave transition. This matters because a
  homeserver queues events while Ratchet isn't accepting them, and stale
  prompts or delayed leave events must not execute or undo a re-invite.
- Keep the Ratchet host and the Matrix homeserver synchronized with NTP: if the
  homeserver's clock trails Ratchet's, messages sent right after enabling or
  resetting will have `origin_server_ts < bridge_from` and be dropped as stale.
  Every dropped stale owner message is logged (IDs and timestamps only, never
  content), and recent drops in an active room post one rate-limited notice
  asking the owner to resend. `ratchet doctor` also warns when the homeserver's
  clock differs by more than 5 seconds.
- Resetting a Pod's history advances `bridge_from` inside the reset transaction
  and keeps `matrix_seen_events`, so wiping `mailbox_events` never reopens
  replay.
- Turning a Pod on sets `bridge_from` to now and the cursor to the newest message.
- When Ratchet starts with the server setting **off**, it marks all rooms as
  idle. The next start with it **on** treats idle rooms as newly enabled. An
  ordinary restart never sets that mark.

---

## 8. Security

### 8.1 Encrypted Pods are excluded

An encrypted Pod promises that a stolen disk or database reveals nothing without
the owner's hardware key. Bridging would put its conversations on another server
in plaintext. Matrix E2EE alone doesn't fix that: the ghosts' decryption keys
would live in Ratchet's database, outside the Pod's encryption.

The API returns `409` for an encrypted Pod, and the worker and inbound handler
check again on every message. Supporting them later needs Matrix E2EE with the
bridge's keys sealed under the Pod's key, and a bridge that goes offline
whenever the Pod locks.

### 8.2 What enabling the bridge trusts

A Matrix message can drive a bot that runs shell commands. For opted-in Pods:

- Anyone controlling the owner's Matrix account can instruct those bots,
  **without a Ratchet passkey**.
- So can the homeserver's administrator, or anyone who compromises it.
- Bridged text is stored unencrypted on the homeserver under its own retention
  and backup rules, along with anything sensitive a bot prints.

The Pod toggle states this in plain language. A privileged Pod gets a stronger
warning, because its bots can reach other Pods.

### 8.3 Other controls

- Both tokens stay in the control plane and are never passed to a Pod.
- Matrix can't change settings, unlock Pods, supply secrets or approve anything.
- Logs carry event, room and bot IDs, never message content or tokens.
- Homeserver transport errors are logged server-side and sanitized before
  returning to non-admin users or storing in user-visible status fields, so
  internal URLs and addresses are never disclosed.
- Request bodies and event counts are size-limited, and requests with a bad
  token are rejected before the body is parsed.

---

## 9. Data model

All tables are created whether or not the bridge is enabled.

```sql
CREATE TABLE matrix_links (
    user_id     TEXT PRIMARY KEY,
    mxid        TEXT NOT NULL UNIQUE,            -- plus UNIQUE INDEX on LOWER(mxid)
    dm_room_id  TEXT NOT NULL DEFAULT '',
    verified_at INTEGER NOT NULL
);

CREATE TABLE matrix_link_codes (
    user_id    TEXT PRIMARY KEY,
    mxid       TEXT NOT NULL,
    dm_room_id TEXT NOT NULL DEFAULT '',
    code_hash  TEXT NOT NULL,
    attempts   INTEGER NOT NULL DEFAULT 0,
    expires_at INTEGER NOT NULL
);

CREATE TABLE matrix_pods (
    pod_id        TEXT PRIMARY KEY REFERENCES pods(id) ON DELETE CASCADE,
    enabled       INTEGER NOT NULL DEFAULT 0,
    space_room_id TEXT NOT NULL DEFAULT '',
    mxid          TEXT NOT NULL DEFAULT '',     -- who was invited
    synced_name   TEXT NOT NULL DEFAULT '',     -- last name sent
    last_error    TEXT NOT NULL DEFAULT ''
);

CREATE TABLE matrix_rooms (
    bot_id           TEXT PRIMARY KEY REFERENCES bots(id) ON DELETE CASCADE,
    room_id          TEXT NOT NULL UNIQUE,
    mxid             TEXT NOT NULL DEFAULT '',
    state            TEXT NOT NULL DEFAULT 'idle',
    bridge_from      INTEGER NOT NULL DEFAULT 0,
    last_bridged_seq INTEGER NOT NULL DEFAULT 0,
    synced_name      TEXT NOT NULL DEFAULT '',
    synced_avatar    TEXT NOT NULL DEFAULT '',
    last_error       TEXT NOT NULL DEFAULT ''
);

-- No foreign keys: rows must outlive the Pod or bot being deleted.
CREATE TABLE matrix_cleanup (
    room_id TEXT PRIMARY KEY,
    kind    TEXT NOT NULL,                       -- bot | pod | dm
    ref_id  TEXT NOT NULL,                       -- bot, Pod or user ID
    mxid    TEXT NOT NULL DEFAULT ''
);

-- Persisted inbound deduplication (survives restarts and ResetPodHistory).
CREATE TABLE matrix_seen_events (
    event_id TEXT PRIMARY KEY,
    seen_at  INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE matrix_transactions (
    txn_id  TEXT PRIMARY KEY,
    seen_at INTEGER NOT NULL DEFAULT 0
);

ALTER TABLE messages ADD COLUMN origin TEXT NOT NULL DEFAULT '';
```

Room states:

| State | Meaning |
| :--- | :--- |
| `active` | Messages flow both ways |
| `idle` | Deliberately stopped, or not started yet. Resuming skips what was missed |
| `left` | The owner left. Waits for a new invitation |
| `unusable` | The homeserver encrypted the room |

Delete triggers on `matrix_rooms` and `matrix_pods` fill `matrix_cleanup`. They
also fire on foreign key cascades and while the bridge is off, so deleting a Pod
never waits for the homeserver and never forgets a room. A room that is still
waiting for cleanup can't be saved as a live one again. Update triggers on
`users.disabled`, `pods.owner_user_id` and `bots.archived` immediately mark
affected rooms `idle`.

Resetting a Pod's history is safe for the cursor because `messages.seq` is
`AUTOINCREMENT` and never reused.

---

## 10. HTTP API

Registered only when the bridge is enabled.

| Endpoint | Auth | Purpose |
| :--- | :--- | :--- |
| `PUT /_matrix/app/v1/transactions/{txnId}` | `hs_token` | Receive events |
| `POST /_matrix/app/v1/ping` | `hs_token` | Connectivity check |
| `GET /_matrix/app/v1/users/{userId}` | `hs_token` | Always `404`; ghosts are created in advance |
| `GET /_matrix/app/v1/rooms/{roomAlias}` | `hs_token` | Always `404`, for the same reason |
| `GET /api/account/matrix` | session | Link status |
| `POST /api/account/matrix/link` | session | Start linking |
| `POST /api/account/matrix/verify` | session | Submit the code |
| `DELETE /api/account/matrix` | session | Unlink |
| `GET /api/pods/{podID}/matrix` | Pod owner | Status and errors |
| `PUT /api/pods/{podID}/matrix` | Pod owner | Turn on or off |
| `POST /api/pods/{podID}/matrix/invite` | Pod owner | Re-send invitations |
| `DELETE /api/pods/{podID}/matrix` | Pod owner | Remove from Matrix |

The Pod setting has its own endpoint, like the firewall, so an ordinary Pod
update can't change it by accident.

---

## 11. Failure cases

| Failure | Behaviour |
| :--- | :--- |
| Homeserver down | Workers back off and retry; the cursor holds; bots are unaffected |
| Homeserver rate limit | Honour `retry_after_ms` |
| Ratchet down | Homeserver queues events; Ratchet catches up after restart |
| Crash after sending, before saving the cursor | Resend with the same transaction ID. A duplicate is possible if the homeserver has forgotten that ID |
| Wrong token or missing registration | Bridging stops, status shows the error, and retries are slow |
| Homeserver forces encryption on new rooms | Detected after creation; provisioning fails with instructions and the room stays unused |
| Message permanently rejected | Replaced by a short notice linking to Ratchet; the cursor advances |
| Pod ownership changes or account relinked | The old owner loses inbound and outbound access immediately (rooms go `idle`). The old MXID is kicked and confirmed removed from the Space and every bot room *before* the new MXID is invited or recorded; if kicking fails, outbound stays blocked and the error surfaces until removal succeeds |

---

## 12. Testing

- A fake homeserver (`httptest`) covering provisioning, retries and rate limits.
- **Disabled mode:** no routes, no outbound requests, `matrix_enabled: false`,
  and no Matrix text in the rendered UI.
- **Authorization:** one test for each condition in §7.1, plus bad tokens.
- **Delivery:** replayed batches, crashes at each step, no echo, no backfill.
- **Off versus restart:** both paths in §7.3, in both directions.
- **Encrypted Pods:** refused by the API, the worker and the inbound handler.
- **Real homeserver:** `scripts/matrix-test.sh` starts a disposable Synapse
  container and runs linking, provisioning, messages both ways, leaving,
  re-inviting and removal against it. Run it after changing the bridge.

---

## 13. Implementation phases

1. **Configuration:** env settings, validation, the `ratchet matrix registration`
   command, doctor checks, `matrix_enabled`.
2. **Linking and provisioning:** account linking, Pod toggle, Spaces, ghosts,
   rooms and lifecycle events.
3. **Messages:** text both ways, deduplication, catch-up. *First usable release.*
4. **Polish:** typing, alerts, question and secret links, ghost avatars.

Bot avatars are drawn in the browser, so the server has no image to upload.
Ghosts use the Ratchet icon on a color that depends on the avatar style.

Possible later work, each needing its own design: media, answering questions
from Matrix, a stop command, tasks as Matrix threads, posting web UI messages as
the owner's own Matrix user (double puppeting), and encrypted Pods.

---

## 14. Decisions and open questions

**Decided**

1. **Final replies are bridged whatever triggered them**, including timers,
   webhooks and other bots. If a busy bot proves noisy, a per-Pod "only replies
   to me" option can be added later.
2. **Messages typed in the web UI are copied to Matrix**, so the room reads as a
   complete conversation.

**Open**

1. **Duplicate notifications.** Someone using both Matrix and the Android app is
   notified twice. *Recommendation: leave it to the existing per-bot mute.*
