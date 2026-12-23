# Workspace Export & Offline FIDO2 Decryption

Every Pod's `/workspace` can be downloaded as a `.7z` archive from the Web UI (or
`GET /api/pods/{podID}/workspace/export`). The sandbox images ship `7zip`
(`7zz`/`7z`), and the export is streamed straight from inside the container so it
never touches the Control Plane disk.

- **Plain Pods** export a normal `application/x-7z-compressed` `.7z` file
  (`<domain>-<pod>-<YYYY-MM-DD>.7z`).
- **Encrypted Pods** require the workspace to be unlocked (the endpoint returns
  `423 Locked` otherwise). The browser fetches the authoritative WebAuthn `rp_id`
  from `GET /api/security/status`, then wraps the `.7z` stream into a
  `<domain>-<pod>-<YYYY-MM-DD>.7z.fido` archive client-side using the `RFIDO7Z\x01` v1 format: a JSON header
  (`rp_id`, `credential_id`, WebAuthn PRF `prf_salt`, HKDF salt, nonce prefix,
  chunk size) followed by chunked AES-256-GCM ciphertext keyed by the hardware
  key's WebAuthn PRF (`hmac-secret`) output. Decryption happens entirely in the
  browser; the server never sees the archive plaintext.
- **What a backup says of its Pod** (settings, approval mode, bots, chats) comes
  from the server, never from a file in the workspace. The archive is staged in
  the Pod, though: a process of a bot that runs during the export can change it,
  so a backup is only as trustworthy as the Pod was while it was made.
- **Offline disaster recovery**: when no Ratchet server or browser domain exists,
  decrypt a `.7z.fido` archive offline with **any enrolled FIDO2 security key** or
  your **256-bit Offline Recovery Key** (`RATCHET-RK-...`):

  ```bash
  pip install fido2 cryptography
  ./scripts/decrypt-fido-archive.py ratchet.example.com-my-pod-2026-12-11.7z.fido

  # Print the parsed public header without any dependencies:
  ./scripts/decrypt-fido-archive.py ratchet.example.com-my-pod-2026-12-11.7z.fido --inspect

  # Decrypt with the Offline Recovery Key (no USB key needed, only `cryptography`):
  ./scripts/decrypt-fido-archive.py ratchet.example.com-my-pod-2026-12-11.7z.fido --recovery-key RATCHET-RK-XXXX-XXXX-XXXX-XXXX-XXXX-XXXX-XXXX-XXXX-XXXX-XXXX-XXXX-XXXX-XXXX

  # Or prompt interactively so the recovery key never appears in shell history:
  ./scripts/decrypt-fido-archive.py ratchet.example.com-my-pod-2026-12-11.7z.fido --recovery
  ```

  Exported archives embed a `vault_envelope` carrying the Vault public key, the
  Offline Recovery Key slot, and every enrolled FIDO2 key's PRF-wrapped slot, so
  the CLI enumerates USB/HID CTAP2 keys and lets whichever enrolled key is plugged
  in (primary **or** backup) respond. It prompts for a FIDO2 PIN only when the
  archive's `uv` flag is set, runs the `hmac-secret` assertion, and atomically
  writes the recovered `.7z` archive. `--prf-output-b64` supplies the 32-byte PRF
  output directly for automated tests (add `--credential-id` to select a slot).

## Restoring a Pod Archive with Nested Bot Tasks

A Pod workspace archive embeds a versioned manifest
(`.ratchet-pod-archive.json`) that restore (`POST /api/pods/{podID}/workspace/import`)
reads back to recreate the Pod's settings, bots, tasks, schedules, checkpoints,
cached memory, Pod Preview bookmarks, and full chat history. The Pod's preview
hostname key is not part of the archive: a restored Pod gets a new one. Restoring a Pod that contains nested bot
tasks is order-sensitive (the bash approval mode is restored first of all, before
the workspace is extracted: design.md §4.3, *Start-Up Files in Mode `all`*). A
second import into the same Pod is refused with `409` while one runs. The order:

- **Task rows travel in their own roster.** The manifest carries `bots[]` (real
  bots) plus a separate `tasks[]` roster; each task bundle preserves its
  `task_seq`, `task_status`, `task_closed_at`, `task_result`, and the frozen
  `task_context_snapshot`.
- **Parent-first restore.** Real bots are recreated first (in `sort_order`),
  building an old→new bot-ID map; tasks are restored second and their
  `parent_bot_id` is remapped through that map (a task whose parent is missing
  is skipped).
- **`-restored-N` dedup cascade.** A bot whose name already exists in the target
  Pod is renamed `<name>-restored-<i>` (starting at `i = 2`); each task's
  internal `<parent>--t<N>` slug is re-derived from the deduplicated parent name.
- **ID remapping stays consistent.** Restored tasks receive fresh UUIDs;
  persisted `task_event` message payloads have their `task_id` rewritten to the
  new ID, and both the `task_chains` rows and every message `chain_id` are
  rewritten to fresh UUIDs so a restored Pod's chain→task routing never collides
  with a still-live source Pod.
- **`next_task_seq` sync.** Restoring tasks bumps each parent's `next_task_seq`
  past its highest restored `task_seq`, so a task created after restore never
  reuses a restored sequence number.
- **Re-encryption under the target Pod's DEK.** Task titles, descriptions,
  results, snapshots, and all message content are sealed with the *target* Pod's
  data-encryption key on restore — restoring into an encrypted Pod yields
  ciphertext (never plaintext), and restoring into a plain Pod yields plaintext.
