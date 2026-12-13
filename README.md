# Ratchet

Self-hosted, always-on multi-bot agent platform built for Docker and the [d.rymcg.tech](https://github.com/EnigmaCurry/d.rymcg.tech) ecosystem.

See [docs/design.md](docs/design.md) for the complete V1 system architecture.

## Highlights

- **Pod Isolation:** Each Pod owns an isolated persistent `/workspace` Docker volume (`ratchet-ws-<slug>`), an isolated bridge network (`ratchet-net-<slug>`), a stateless container (`ratchet-pod-<slug>`), and its own bot namespace.
- **On-Demand Boot, Hold-While-Busy, Reap-When-Empty:** Pod containers boot on demand, stay up indefinitely while any user process (e.g. `drtctl`, SSH tunnels, `tmux`) or bot turn is active, and reap automatically after an idle grace period while preserving `/workspace` (`HOME=/workspace/home`).
- **One Eternal Thread per Bot + Intra-Pod & Privileged Cross-Pod Messaging:** Bots sleep at 0 CPU/0 tokens until woken by UI messages, peer orders (`send_bot_message`), webhooks, timers/cron, or background process exit notices. Cross-pod messaging is denied by default and permitted only via restart-latched **Privileged Pods** when the target Pod explicitly opts in.
- **Core Web Research & `SKILL.md` Skills:** Built-in `web_fetch` (SSRF-safe readability HTML-to-Markdown with blob spilling) and optional `d.rymcg.tech` **SearXNG** `web_search`, plus user-installable `skills/<name>/SKILL.md` skills at global (`/data/skills`), pod (`/workspace/skills`), and bot (`/workspace/bots/<name>/skills`) scopes.
- **`Qwen4-35B-A3B` via `bifrost` & Two-Tier Compaction:** Token-authenticated OpenAI-compatible client (`RATCHET_LLM_BASE_URL` + `RATCHET_LLM_API_KEY` / `RATCHET_LLM_API_KEY_FILE`), global priority slot scheduler (`P0` UI -> `P3` compaction), `reasoning_content` streaming & prior-turn stripping, GBNF-safe flat tool schemas, Tier 1 >12 KB Pod-scoped blob spilling, and Tier 2 75% -> 35% structured watermark compaction + FTS5 `search_transcript`.
- **`d.rymcg.tech` `oauth2-proxy` Ingress:** Protected at the Traefik edge via `oauth2-proxy` ForwardAuth (`X-Forwarded-User`), with `/api/webhooks/*` routed directly for per-webhook bearer or `X-Hub-Signature-256` HMAC authentication.
- **Server-Side Voice I/O:** Optional `transcribe` (STT) and lightweight `phonon` (TTS, `--profile tts`) sidecars. `POST /api/tts/speak` and `POST /api/bots/{id}/messages/{seq}/speech` stream 24 kHz PCM with an LLM-generated spoken summary, each bot has a per-bot `tts_voice`, and the left sidebar surfaces each bot's `latest_reply_seq` for unread notifications.

## Quick Start (Local Development)

```bash
# Optional on Nix / NixOS: enter the dev shell (Go 1.26, Node, Just, SQLite)
nix develop

# Configure local environment (loaded automatically by Just)
cp .env.example .env
$EDITOR .env

# Build embedded Web UI assets + static Go binary and launch Ratchet
just run

# Or watch upstream GitHub pushes via `gh` and auto-pull, rebuild & restart
just sync-dev
```

`RATCHET_DOCKER_HOST` supports `unix:///var/run/docker.sock`, `tcp://docker-socket-proxy:2375`, and `ssh://[user@]host[:port]` (via `docker system dial-stdio`).

## Building the `ratchet-sandbox` Image

```bash
just sandbox-image
```

## Production Deployment (`d.rymcg.tech`)

```bash
# Configure the target Docker context, Traefik host, and integration secrets
just config

# Deploy the stack to the configured Docker context
just install

# Re-deploy (uninstall + install) without touching persistent volumes
just reinstall

# Or watch upstream GitHub pushes via `gh` and auto-pull & reinstall
just sync-reinstall
```

See [deploy/docker-compose.yml](deploy/docker-compose.yml) for the full stack (`ratchet` Control Plane + `docker-socket-proxy` + Traefik `oauth2-proxy` ForwardAuth router + `/api/webhooks/*` bypass router).

## Testing

```bash
just test
```

## Workspace Export & Offline FIDO2 Decryption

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

## License

[MIT](LICENSE) © 2026 EnigmaCurry
