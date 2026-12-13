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
