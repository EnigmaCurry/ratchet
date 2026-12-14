# Ratchet SSH Access via OpenSSH `ProxyCommand` (`ratchet ssh-proxy`)

This document specifies native remote SSH access to Ratchet Pods for **Emacs TRAMP**, **Zed Remote**, interactive terminals, `sftp`, `scp`, `rsync`, and `sshfs`—tunneled over Ratchet's existing HTTPS/WebSocket ingress (port `443`) with zero exposed SSH ports, unprivileged per-connection `sshd -i` inside each Pod (`1000:1000`), and **headless USB FIDO2 CTAP2 `hmac-secret` unlock** for encrypted Pods.

---

## 1. Goals & Non-Goals

### Goals
- **Native editor ergonomics:** Full `exec`, PTY, SFTP, and local TCP forwarding so **Zed Remote** (`zed ssh://my-pod.ratchet/workspace`) and **Emacs TRAMP** (`/ssh:my-pod.ratchet:/workspace/` with `eglot`, `magit`, `rg`, `compile`, `vterm`) work natively over OpenSSH `ControlMaster`.
- **Port-443-only ingress:** No exposed port `22` on the host or Docker containers. All traffic traverses Ratchet's HTTPS endpoint (`wss://<host>/api/ssh/pods/<slug>/connect`)—either directly on the standalone binary or via Traefik TCP TLS passthrough—using the same self-authenticated public mux pattern as `/api/push/device/*`.
- **Headless FIDO2 unlock for encrypted Pods:** When an encrypted Pod is locked, `ratchet ssh-proxy` catches `423 Locked`, triggers a desktop notification and blinks your already-enrolled USB FIDO2 key over CTAP2 (`hmac-secret`, touch-only), unwraps the Pod DEK via Ratchet's existing WebAuthn PRF vault verifier, wakes the Pod, and transparently upgrades to SSH—no terminal prompt or browser tab required.
- **Zero-root, daemonless Pod SSH:** No background `sshd` daemon and no root privileges inside Pod containers. Each SSH connection executes `sshd -i` (inetd mode) as `ratchet` (`1000:1000`) over a `docker exec` non-TTY multiplexed stream (`Tty: false`), preserving `/workspace/home/.ssh/ratchet_host_ed25519_key` across stateless container reaps.
- **Zero new Go dependencies & `CGO_ENABLED=0` static builds:** Pure-Go RFC 6455 WebSocket client and pure-Go Linux `/dev/hidraw*` CTAP2 `hmac-secret` implementation (with `fido2-assert` and browser `?unlock=<slug>` fallbacks) keep `go.mod` lean and cross-compilation static.
- **Strict security boundaries:**
  - Opt-in per Pod (`pods.ssh_enabled`, default `false`).
  - Scoped, revocable workstation credentials (`ssh_clients`) paired via 5-minute single-use pair codes (`ssh_pair_codes`)—never general admin API tokens and never browser session cookie extraction.
  - Revoking a workstation immediately closes all active SSH tunnels belonging to that workstation.
  - FIDO auto-lockout and manual `Lock Pod` immediately terminate active SSH sessions and unmount `gocryptfs`.
  - SSH activity never silently extends a Pod's FIDO auto-lockout countdown.

### Non-Goals
- Running a public TCP port `22` / `2222` bastion or exposing Pod containers on host ports.
- Supporting WebDAV (lacks remote process execution required by Zed Remote and Emacs TRAMP LSP/git/compile).
- Allowing password SSH authentication, root login, X11 forwarding, or SSH agent forwarding (`AllowAgentForwarding no`).

---

## 2. Architecture & Three-Layer Authentication Flow

```mermaid
sequenceDiagram
    participant Ed as "Emacs TRAMP / Zed + OpenSSH"
    participant Proxy as "ratchet ssh-proxy (local)"
    participant Key as "USB FIDO2 Key (CTAP2)"
    participant CP as "Ratchet Control Plane"
    participant Pod as "Pod Container (1000:1000)"

    Ed->>Proxy: "ProxyCommand ratchet ssh-proxy my-pod.ratchet"
    Proxy->>CP: "WSS /api/ssh/pods/my-pod/connect (Bearer client_id.secret)"

    alt "Pod is encrypted & locked"
        CP-->>Proxy: "423 Pod Locked"
        Proxy->>CP: "POST /api/ssh/pods/my-pod/unlock/begin"
        CP-->>Proxy: "challenge, rp_id, origin, credentials + ctap_salt"
        Proxy->>Key: "CTAP2 GetAssertion + hmac-secret (touch-only)"
        Note over Proxy,Key: "Desktop notification + blinking key -> user touches key"
        Key-->>Proxy: "WebAuthn assertion + 32-byte PRF output"
        Proxy->>CP: "POST /api/ssh/pods/my-pod/unlock/finish"
        CP->>CP: "Verify assertion -> HKDF(PRF) -> unwrap DEK -> mount gocryptfs"
        CP-->>Proxy: "200 Unlocked"
        Proxy->>CP: "Retry WSS /api/ssh/pods/my-pod/connect"
    end

    CP->>Pod: "EnsurePodRunning + docker exec (Tty:false) sshd -i"
    CP-->>Proxy: "101 Switching Protocols (binary WS stream)"
    Ed<<->>Pod: "End-to-end OpenSSH handshake (persistent host key + user SSH pubkey)"
    Ed<<->>Pod: "SFTP / exec / PTY / local forward (multiplexed via ControlMaster)"
```

### Layer 0 — One-Time Workstation Pairing
1. In the browser UI (**User Menu → SSH Access**, authenticated by your FIDO2 login session), the operator clicks **Generate Pair Code**. Ratchet creates a 128-bit random URL-safe code, stores only its SHA-256 digest in `ssh_pair_codes` with a 5-minute TTL, and displays the code along with a copyable `ratchet ssh-login` command.
2. On the workstation, the operator runs:
   ```bash
   ratchet ssh-login https://ratchet.d.rymcg.tech --code <pair-code>
   ```
   `ratchet ssh-login` optionally reads `~/.ssh/id_ed25519.pub` (unless `--no-pubkey` is passed) and sends `POST /api/ssh/client/register`.
3. Ratchet rate-limits registration by IP (`5 / 15 min`), validates inputs before consuming the pair code, atomically deletes the pair code, creates a row in `ssh_clients` storing `SHA-256(client_secret)`, optionally registers the workstation's SSH public key in `ssh_authorized_keys`, and returns `{client_id, client_secret, user, server_url, rp_id, origin}` once.
4. `ratchet ssh-login` writes `~/.config/ratchet/ssh.json` (`0700` dir, `0600` file).

### Layer 1 — Control-Plane Transport Auth
- Every request to `/api/ssh/pods/*` authenticates with:
  ```http
  Authorization: Bearer <client_id>.<client_secret>
  ```
- Ratchet splits on `.`, looks up `ssh_clients.id`, verifies `status == "active"`, and compares `SHA-256(client_secret)` with `subtle.ConstantTimeCompare`.
- Possession of the workstation credential alone **cannot** decrypt a locked encrypted Pod (still requires physical FIDO2 key touch) and **cannot** complete SSH authentication without the user's SSH private key.

### Layer 2 — Zero-Knowledge FIDO2 CTAP2 Unlock (Encrypted Pods Only)
When `GET /api/ssh/pods/{podRef}/connect` hits a locked encrypted Pod, Ratchet responds `423 Locked` with JSON `{code: "pod_locked", pod_id, slug, unlock_url}`.

`ratchet ssh-proxy` resolves the unlock using a 3-tier provider cascade (`--unlock auto|hid|fido2-assert|browser|none`):

1. **Tier 1 — Native Pure-Go CTAP2 over Linux `/dev/hidraw*` (`hid`, default on Linux):**
   - Calls `POST /api/ssh/pods/{podRef}/unlock/begin` to obtain a fresh 3-minute single-use WebAuthn challenge (`purpose: "authenticate"`), `rp_id`, `origin`, and each enrolled credential's `credential_id`, `prf_salt`, `ctap_salt` (`SHA-256("WebAuthn PRF\x00" || prf_salt)`), and `user_verification` mode.
   - Enumerates FIDO HID devices via `/sys/class/hidraw/hidraw*/device/report_descriptor` (usage page `0xF1D0`, usage `0x01`).
   - Performs `CTAPHID_INIT`, `authenticatorGetInfo` (selecting `pinUvAuthProtocol` `1` or `2`), `authenticatorClientPin` (`getKeyAgreement`) with ephemeral P-256 ECDH, and `authenticatorGetAssertion` with the `hmac-secret` extension (`salt1 = ctap_salt`, `up: true`, `uv: false` for touch-only credentials).
   - On `CTAPHID_KEEPALIVE` (`UP_NEEDED`) or immediately prior to `GetAssertion`, sends a best-effort desktop notification (`notify-send`) and writes a concise prompt to `stderr` (never `stdout`, which belongs to OpenSSH).
   - Constructs standard `clientDataJSON` (`{"type":"webauthn.get","challenge":"...","origin":"<server-origin>","crossOrigin":false}`), decrypts `authData.extensions["hmac-secret"]` into the 32-byte PRF output, and posts `{challenge_id, assertion, prf_output}` to `POST /api/ssh/pods/{podRef}/unlock/finish`.
   - Ratchet verifies the assertion with the **exact same** `VerifyAssertionWithFlags` + `UnwrapVaultKeyWithPRF` path used by the Web UI (`HKDF-SHA256(prf, credID, "ratchet-vault-prf-v1:" + user)`), mounts `gocryptfs`, and starts the normal FIDO auto-lockout countdown.
2. **Tier 2 — `fido2-assert` CLI fallback (`fido2-assert`):**
   - If native `/dev/hidraw*` is unavailable (e.g., macOS/BSD) and `fido2-assert` + `fido2-token` are on `PATH`, runs `fido2-assert -G -h` to produce the assertion and 32-byte `hmac-secret` output.
3. **Tier 3 — Browser Unlock fallback (`browser`):**
   - If no USB FIDO2 device is attached (e.g., browser-bound passkey or phone NFC unlock), opens `https://<host>/?unlock=<slug>` via `xdg-open`/`open` (and prints the URL on `stderr` + desktop notification), then polls `GET /api/ssh/pods/{podRef}/status` until `locked == false` or timeout.

Once unlocked, `ratchet ssh-proxy` immediately retries the WebSocket connect.

### Layer 3 — End-to-End OpenSSH Inside the Pod (`1000:1000`)
Once upgraded (`101 Switching Protocols`):
- `ratchet ssh-proxy` bridges `stdin`/`stdout` ↔ RFC 6455 binary WebSocket frames (32 KiB chunks, well within Ratchet's 512 KiB frame limit), replying to server pings and propagating clean close frames.
- On the server side, `sandbox.ServePodSSH` wakes the Pod via `EnsurePodRunning` and runs `docker exec` with **`Tty: false`** as `ratchet` (`1000:1000`), `HOME=/workspace/home`:
  1. Verifies `/usr/sbin/sshd` exists in the sandbox image.
  2. Ensures a persistent Ed25519 host key exists at `/workspace/home/.ssh/ratchet_host_ed25519_key` (created atomically on first connection with `ssh-keygen -t ed25519 -N ''`, surviving stateless container reaps).
  3. Atomically writes the user's Control-Plane `ssh_authorized_keys` to `/tmp/ratchet-ssh-authkeys` (`0600`).
  4. Replaces the shell with unprivileged inetd-mode OpenSSH:
     ```sh
     exec /usr/sbin/sshd -i -e -f /dev/null \
       -h /workspace/home/.ssh/ratchet_host_ed25519_key \
       -o "AuthorizedKeysFile=/tmp/ratchet-ssh-authkeys /workspace/home/.ssh/authorized_keys" \
       -o PasswordAuthentication=no \
       -o KbdInteractiveAuthentication=no \
       -o PubkeyAuthentication=yes \
       -o UsePAM=no \
       -o StrictModes=no \
       -o PidFile=none \
       -o PrintMotd=no \
       -o PrintLastLog=no \
       -o AllowAgentForwarding=no \
       -o AllowTcpForwarding=local \
       -o X11Forwarding=no \
       -o "Subsystem=sftp internal-sftp"
     ```
- Ratchet demultiplexes Docker's 8-byte attach stream headers (`stream=1` stdout → WebSocket binary frames; `stream=2` stderr → server debug logs so `sshd -e` diagnostics never corrupt the SSH binary stream).
- While `sshd` (or any child `sftp-server` / `zed-remote-server` / shell) runs as `1000:1000`, Ratchet's idle reaper (`countUserProcs > 0`) keeps the Pod container awake automatically.

---

## 3. Data Model & SQLite Schema

Migrations follow Ratchet's idempotent `schemaStatements` + `ALTER TABLE` pattern in `internal/store/schema.go` and `internal/store/store.go`:

1. **`pods` table addition:**
   - `ssh_enabled INTEGER NOT NULL DEFAULT 0` (also added to the `ALTER TABLE pods ADD COLUMN` migration list).
   - Exposed on `model.Pod`, `model.CreatePodRequest`, and `model.UpdatePodRequest` as `ssh_enabled`.
2. **`ssh_clients` table (paired workstations):**
   ```sql
   CREATE TABLE IF NOT EXISTS ssh_clients (
       id           TEXT PRIMARY KEY,
       user_id      TEXT NOT NULL,
       name         TEXT NOT NULL,
       secret_hash  TEXT NOT NULL,
       status       TEXT NOT NULL DEFAULT 'active',
       last_used_at TEXT NOT NULL DEFAULT '',
       created_at   TEXT NOT NULL,
       updated_at   TEXT NOT NULL
   );
   CREATE INDEX IF NOT EXISTS idx_ssh_clients_user ON ssh_clients(user_id, created_at DESC);
   ```
3. **`ssh_pair_codes` table (5-minute single-use workstation pairing):**
   ```sql
   CREATE TABLE IF NOT EXISTS ssh_pair_codes (
       code_hash  TEXT PRIMARY KEY,
       user_id    TEXT NOT NULL,
       label      TEXT NOT NULL DEFAULT '',
       expires_at TEXT NOT NULL,
       created_at TEXT NOT NULL
   );
   ```
4. **`ssh_authorized_keys` table (user SSH public keys synced to Pods):**
   ```sql
   CREATE TABLE IF NOT EXISTS ssh_authorized_keys (
       id          TEXT PRIMARY KEY,
       user_id     TEXT NOT NULL,
       name        TEXT NOT NULL,
       public_key  TEXT NOT NULL,
       fingerprint TEXT NOT NULL,
       created_at  TEXT NOT NULL
   );
   CREATE INDEX IF NOT EXISTS idx_ssh_authorized_keys_user ON ssh_authorized_keys(user_id, created_at DESC);
   ```
   - Public key validation accepts single-line standard OpenSSH key types (`ssh-ed25519`, `ssh-rsa`, `ecdsa-sha2-nistp256`, `ecdsa-sha2-nistp384`, `ecdsa-sha2-nistp521`, `sk-ssh-ed25519@openssh.com`, `sk-ecdsa-sha2-nistp256@openssh.com`), verifies valid base64 key material, rejects control characters/newlines, and computes `SHA256:<raw-base64(sha256(blob))>`.

---

## 4. HTTP & WebSocket API Reference

### 4.1 Browser-Authenticated Endpoints (behind FIDO2 session auth)
| Method & Path | Purpose |
| :--- | :--- |
| `POST /api/ssh/pair-code` | Mint a 5-minute single-use workstation pair code `{code, expires_at, server_url}`. |
| `GET /api/ssh/clients` | List the current user's paired workstations (metadata only; secrets never returned). |
| `DELETE /api/ssh/clients/{id}` | Revoke & delete a paired workstation and immediately terminate its active SSH sessions. |
| `GET /api/ssh/keys` | List the current user's enrolled SSH public keys. |
| `POST /api/ssh/keys` | Enroll a validated OpenSSH public key (`{name, public_key}`). |
| `DELETE /api/ssh/keys/{id}` | Delete an enrolled SSH public key. |

### 4.2 Self-Authenticated Workstation Endpoints (root mux)
Ratchet registers `/api/ssh/client/*` and `/api/ssh/pods/*` directly on its root `s.mux` (outside browser session-cookie middleware) so `ratchet ssh-login` and `ratchet ssh-proxy` authenticate with pairing codes or `Bearer <client_id>.<client_secret>` directly over HTTPS (standalone or via Traefik TCP TLS passthrough).

| Method & Path | Auth | Purpose |
| :--- | :--- | :--- |
| `POST /api/ssh/client/register` | One-time `pair_code` + IP rate limit (`5/15m`) | Exchange pair code for `{client_id, client_secret, user, server_url, rp_id, origin}`; optionally enroll `ssh_public_key`. |
| `GET /api/ssh/pods` | `Bearer <client_id>.<client_secret>` | List Pods with `{id, slug, name, ssh_enabled, encrypted, locked}`. |
| `GET /api/ssh/pods/{podRef}/status` | `Bearer <client_id>.<client_secret>` | Check Pod SSH/lock state (`podRef` = slug or ID); returns `unlock_url` when locked. |
| `POST /api/ssh/pods/{podRef}/unlock/begin` | `Bearer <client_id>.<client_secret>` + vault rate limit | Issue a single-use WebAuthn/CTAP2 challenge + per-credential `prf_salt` & `ctap_salt` + `origin`. |
| `POST /api/ssh/pods/{podRef}/unlock/finish` | `Bearer <client_id>.<client_secret>` + vault rate limit | Verify WebAuthn assertion + PRF output, unwrap DEK into RAM, mount `gocryptfs`. |
| `GET /api/ssh/pods/{podRef}/connect` | `Bearer <client_id>.<client_secret>` | Upgrade to binary WebSocket bridged to in-Pod `sshd -i`. Returns `403` if `ssh_enabled == false`, `423` if encrypted Pod is locked. |

---

## 5. Workstation Setup (Emacs TRAMP, Zed, `ssh`, `sftp`, `rsync`)

### One-time pairing & `~/.ssh/config`
```bash
# 1. Pair this workstation with a code from Settings -> SSH Access
ratchet ssh-login https://ratchet.d.rymcg.tech --code <pair-code>

# 2. Append the generated config to ~/.ssh/config
ratchet ssh-config >> ~/.ssh/config
```

Generated `~/.ssh/config` stanza:
```sshconfig
Host *.ratchet
  User ratchet
  ProxyCommand ratchet ssh-proxy %h
  ControlMaster auto
  ControlPath ~/.ssh/cm-ratchet-%r@%h:%p
  ControlPersist 5m
  ServerAliveInterval 30
```

### Usage
- **Zed Remote:** `zed ssh://my-pod.ratchet/workspace`
- **Emacs TRAMP:** `C-x C-f /ssh:my-pod.ratchet:/workspace/` (supports `eglot`, `magit`, `project-find-regexp`, `compile`, `vterm`)
- **Shell / SFTP / rsync:** `ssh my-pod.ratchet`, `sftp my-pod.ratchet`, `rsync -av ./dir/ my-pod.ratchet:/workspace/dir/`
- **Generic `websocat` (zero Ratchet CLI install, for already-unlocked Pods):**
  ```sshconfig
  Host my-pod.ratchet
    User ratchet
    ProxyCommand websocat --binary -H "Authorization: Bearer <client_id>.<client_secret>" wss://ratchet.d.rymcg.tech/api/ssh/pods/my-pod/connect
  ```

---

## 6. Security & Lockout Guarantees

1. **Per-Pod opt-in:** SSH access is disabled by default (`ssh_enabled = false`) and must be enabled explicitly per Pod in **Pod Settings**.
2. **Defense in depth:** Connecting to a locked encrypted Pod requires (a) a paired workstation credential, (b) physical FIDO2 hardware key presence + `hmac-secret` PRF derivation, and (c) an enrolled OpenSSH private key.
3. **Strict FIDO auto-lockout:** Active SSH connections are tracked in `podSSHManager` with a 2-second lock-state poller plus immediate cancellation hooks on `LockPod`, `ResetPodVM`, and `DELETE /api/ssh/clients/{id}`. SSH traffic never extends a Pod's FIDO auto-lockout countdown.
4. **No privileged container escalation:** `sshd -i` runs strictly as `ratchet` (`1000:1000`) with `UsePAM=no`, `PasswordAuthentication=no`, `AllowAgentForwarding=no`, and `X11Forwarding=no`, over `docker exec` with no listening port inside the container.
5. **Revocation:** Deleting a workstation in **Settings → SSH Access** deletes its `ssh_clients` row and immediately tears down all live WebSocket SSH streams owned by that client.
