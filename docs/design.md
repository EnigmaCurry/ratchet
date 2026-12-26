# Ratchet: Self-Hosted Multi-Bot Agent System Design

Ratchet is an always-on, self-hosted multi-bot agent platform modeled after Grok Bot's ergonomics—stateless compute attached to persistent `/workspace` volumes, **Pods** that group bots around isolated workspaces, one continuous conversation thread per bot, peer bot-to-bot delegation on your behalf, built-in web research, user-installable `SKILL.md` skills, built-in HTTPS-only TLS with FIDO2/WebAuthn passkey authentication, and UI + webhook wakeups—runnable either as a **standalone single Go binary** or in Docker Compose behind Traefik TCP TLS passthrough (`d.rymcg.tech`) against local **`Qwen4-35B-A3B` (`llama.cpp` behind `bifrost`)**.

---

## 1. Core Design Decisions (V1 MVP)

| Dimension | V1 Architecture Choice |
| :--- | :--- |
| **Authentication & TLS** | **HTTPS-only, built-in single-owner FIDO2/WebAuthn passkey login + in-app TLS:** Ratchet never serves plain HTTP (not even port 80) and needs no reverse proxy or external SSO. It terminates its own TLS certificate via `certmagic` (`acme-alpn` TLS-ALPN-01, `acme-dns` DNS-01 via `libdns`, PEM `files` with `SIGHUP` reload, or automatic `selfsigned` for local dev), accepts optional trusted-CIDR HAProxy PROXY Protocol v1/v2 for Traefik TCP TLS passthrough, and authenticates the operator with FIDO2 passkeys (`__Host-ratchet_session` `HttpOnly; Secure; SameSite=Lax`, SQLite sessions, 15-minute single-use bootstrap tokens, strict `Origin`/`Sec-Fetch-Site` CSRF and WebSocket `Origin` checks, per-IP rate limits, and zero trust in forwarded identity headers by default). |
| **Pods (Isolation Unit)** | Bots live inside **Pods**. Each Pod owns its own isolated persistent `/workspace` container volume, its own stateless sandbox container, and its own bot namespace. **Core rule:** bots cannot see or message bots in another Pod. Optionally, a Pod may be configured to accept messages from **privileged Pods** (a per-Pod setting that requires a Ratchet restart to take effect); workspaces, containers, networks, and blobs remain strictly isolated. *(Docker is the primary supported container backend; rootless Podman is available as an **experimental** backend and logs an explicit warning when used.)* |
| **Pod Sandbox Lifecycle** | **Per-Pod boot-on-demand, hold-while-busy, reap-when-empty:** a Pod's stateless sandbox container (`ratchet-pod-<slug>`) stays up indefinitely while *any* process runs inside it; once all processes exit, only that Pod's container is reaped, restarting fresh with its `/workspace` volume on the next wakeup. |
| **Thread Model** | **One continuous, lifelong thread per bot, plus nested per-bot tasks.** UI messages, same-pod peer orders, webhooks, timers, and background exit notices all land as attributed events in that single timeline. A bot can additionally delegate work to **child tasks** — independent, single-level-nested threads that share the parent's `/workspace` and inherit its live configuration while keeping their own open/closed lifecycle. No multi-bot group rooms in V1. |
| **Authority & Delegation** | Bots given orders by you can send orders to sibling bots in the same Pod **on your behalf** (`send_bot_message`), and perform any external action (`drtctl`, `doctl`, `ssh`, `curl`, `gh`) permitted by credentials in that Pod's `/workspace` or bot/pod env. Bots in a **privileged Pod** may also message bots in other Pods that explicitly allow privileged-Pod messages. |
| **Web Research** | **Core bot capability:** `web_fetch` reads and converts web pages to clean Markdown/text (with automatic blob spilling), and `web_search` delegates to a self-hosted **`d.rymcg.tech` SearXNG** instance when configured (or can be extended/replaced via user-installed skills). |
| **Extensible Skills** | **User-installable `SKILL.md` packages** (following the standard `skills/<name>/SKILL.md` convention with progressive disclosure), installable globally (`/data/skills`), per Pod (`/workspace/skills`), or per Bot (`/workspace/bots/<name>/skills`). |
| **Model Backend** | Per-user OpenAI-compatible endpoints and models configured in the Web UI (onboarding / Account → Models & Endpoints) or via `ratchet llm`, with API keys and custom headers sealed at rest (`<DataDir>/auth/secrets.key`), per-endpoint concurrency scheduling, SSRF egress protection, `reasoning_content` handling, GBNF-safe tool schemas, and KV-cache-preserving compaction. |
| **Voice Input (STT)** | **Server-side speech-to-text via [`CohereLabs/cohere-transcribe-2.0`](https://huggingface.co/CohereLabs/cohere-transcribe-2.0)** (`deploy/transcribe/` Transformers + FastAPI `/v1/audio/transcriptions` container on `mrfusion-docker-nvidia`, `transcript_mode="clean"` dictation, ~4.5 GB BF16 VRAM with optional idle auto-unload, reachable over `http(s)://` or `ssh://` via Ratchet's `POST /api/transcribe` proxy). |
| **Encrypted Workspaces** | **Opt-in zero-knowledge Pod volume & SQLite encryption (`gocryptfs` + WebAuthn PRF `hmac-secret`):** Encrypted Pods store only AES-256-GCM ciphertext in `ratchet-ws-<slug>` as well as in SQLite/disk for chat messages, spilled blobs, attachments, compaction checkpoints, cached memory/skills, schedules, and Pod/Bot `env_json` environment variables. Each Pod's 256-bit DEK is ECIES-sealed to a P-256 Vault public key whose private key exists at rest **only** wrapped under hardware security key PRF outputs (`webauthn_credentials.wrapped_key`) and a one-time offline 256-bit recovery key (`RATCHET-RK-...`)—never a server-held master key. Unlocked DEKs live only in Go RAM and auto-lock **12 hours** after FIDO authentication (configurable per Pod, extendable with the unlocking security key, with an automatic warning under **20%** time left) or on any Ratchet restart. |
| **Android App & Push Notifications** | **Thin Kotlin Trusted Web Activity (TWA) in `android/` + UnifiedPush (`ntfy` distributor) with RFC 8291 end-to-end payload encryption:** Runs the existing responsive Web UI full-screen inside Chrome TWA (preserving FIDO2 session cookies, WebAuthn passkeys & PRF unlock, WebGL2 avatars, `xterm.js`, and dictation) while a minimal Kotlin shell owns UnifiedPush reception, notification channels/grouping, `#/bot/<id>` deep links, and one-tap/QR device pairing without introducing general API tokens. Locked/encrypted Pods emit redacted notices. See [docs/android-twa.md](android-twa.md). |
| **Remote SSH Access (`ProxyCommand`)** | **Native SSH-over-WebSocket (`ratchet ssh-proxy`) with headless USB FIDO2 CTAP2 `hmac-secret` unlock:** Enables Emacs TRAMP, Zed Remote, `sftp`, and `rsync` over port `443` via paired workstation credentials (`/api/ssh/pods/{slug}/connect` on Ratchet's self-authenticated root mux) and unprivileged per-connection `sshd -i` (`1000:1000`, `Tty: false`, persistent `/workspace/home/.ssh/ratchet_host_ed25519_key`). Opt-in per Pod (`ssh_enabled`); locked encrypted Pods return `423` and unlock headlessly via pure-Go CTAP2 `hmac-secret` (with `fido2-assert` and browser `?unlock=<slug>` fallbacks) while preserving FIDO auto-lockout teardown. See [docs/ssh-access.md](ssh-access.md). |

---

## 2. Container, Pod & Network Topology

```mermaid
flowchart LR
    subgraph Ingress["HTTPS Ingress (Direct or Traefik TCP Passthrough)"]
        TLSIn["Direct HTTPS (:443) or Traefik HostSNI TCP Passthrough + PROXY Protocol v2"]
    end

    subgraph Control["Ratchet Control Plane (Single Go Binary or Compose Container)"]
        CP["ratchet Daemon (In-App TLS, FIDO2 Auth, UI, API, Actor Runner, Scheduler)"]
        DataVol["/data (SQLite WAL + FTS5 + TLS Certs + Blobs + Global Skills)"]
        Proxy["Docker Socket / docker-socket-proxy (or experimental Podman socket)"]
    end

    subgraph PodA["Pod: infra (Stateless Sandbox + Volume)"]
        SBA["ratchet-pod-infra (Bots: ops, auditor)"]
        WSA["ratchet-ws-infra (/workspace)"]
    end

    subgraph PodB["Pod: webapp (Stateless Sandbox + Volume)"]
        SBB["ratchet-pod-webapp (Bots: coder, tester)"]
        WSB["ratchet-ws-webapp (/workspace)"]
    end

    subgraph External["Services & Cloud"]
        LLM["bifrost / OpenAI-compatible LLM (Qwen4-35B-A3B / llama.cpp)"]
        STT["cohere-transcribe-2.0 (/v1/audio/transcriptions)"]
        SXNG["SearXNG (optional web_search backend)"]
        DO["DigitalOcean API & Droplets (doctl / ssh / drtctl)"]
    end

    TLSIn -->|"Encrypted TLS (browser, webhooks, SSH-WS, push)"| CP
    CP --> DataVol
    CP --> Proxy
    Proxy -. "create / exec / inspect / rm" .-> SBA
    Proxy -. "create / exec / inspect / rm" .-> SBB
    SBA --> WSA
    SBB --> WSB
    CP --> LLM
    CP -. "POST /v1/audio/transcriptions (HTTP or SSH)" .-> STT
    CP -. "JSON search API (if configured)" .-> SXNG
    SBA --> DO
```

> [!IMPORTANT]
> **Hard Pod & Control Plane Boundaries:**
> 1. **Control Plane vs. Pods:** `ratchet.db` (pods, bots, transcripts, auth sessions, webhook secrets), TLS private keys, and LLM bearer tokens live in `/data` / Control Plane env—never inside any Pod's `/workspace`. No Pod container mounts the Docker/Podman socket. Ratchet always terminates its own HTTPS and enforces FIDO2 authentication directly (never trusting `X-Forwarded-*` headers by default); in Compose deployments on `d.rymcg.tech`, host-network Traefik forwards raw encrypted TLS to `ratchet:8443` via TCP `HostSNI` passthrough + HAProxy PROXY Protocol v2.
> 2. **Pod vs. Pod:** Each Pod gets its own Docker volume (`ratchet-ws-<pod_slug>`), container (`ratchet-pod-<pod_slug>`), isolated bridge network (blocking lateral container-to-container traffic between pods), and Control Plane ACLs (bots, messages, and spilled tool blobs are strictly scoped by `pod_id`). High-privilege credentials like DigitalOcean tokens and `drtctl` SSH keys placed in the `infra` Pod are completely unreachable from other Pods. Even when a Pod opts in to receive Control Plane messages from a **privileged Pod**, no filesystem, volume, container, network, or blob access ever crosses Pod boundaries.

### Persistent `/workspace` Layout (Inside Each Pod)
To preserve SSH keys, remote Docker contexts, and CLI auth whenever a Pod's stateless container is reaped and recreated, each Pod sandbox sets **`HOME=/workspace/home`**:

```text
/workspace/                        # Mounted from Docker volume ratchet-ws-<pod_slug>
├── home/                          # $HOME inside ratchet-pod-<pod_slug>
│   ├── .ssh/                      # Pod-specific SSH keys & known_hosts
│   ├── .docker/contexts/          # Remote ssh:// Docker contexts (e.g. for d.rymcg.tech / drtctl)
│   ├── .config/
│   │   ├── doctl/                 # DigitalOcean CLI auth (only in pods that need it)
│   │   └── mise/                  # Pod-persistent mise tool declarations (config.toml)
│   └── .local/
│       ├── bin/                   # Pod-persistent user binaries, uv tools & npm -g CLIs
│       └── share/
│           ├── d.rymcg.tech/env/  # Default DRT_ENV_DIR for d.rymcg.tech context & project .env files
│           └── mise/              # Installed mise runtimes, CLIs & shims (front of PATH)
├── projects/                      # Shared Git checkouts for bots within this Pod
├── skills/                        # Pod-local skills (<name>/SKILL.md + optional scripts/)
├── bots/
│   └── <bot-name>/
│       ├── MEMORY.md              # Per-bot durable pinned memory file
│       └── skills/                # Optional bot-specific skills (<name>/SKILL.md)
├── etc/
│   └── bootstrap.sh               # Optional idempotent startup hook run on fresh container boot (mode `all`: only approved content, §4.3)
└── .ratchet/
    └── procs/                     # Stdout/stderr logs & exit receipts for background jobs
```

*(Global skills installed on the Control Plane under `/data/skills/` are bind-mounted read-only into Pod sandboxes at `/opt/ratchet/skills/` so helper scripts and reference files are accessible without copying them into every Pod volume.)*

**Per-Pod `ssh-agent`:** every bot shell call is its own `exec`, so an agent started with `eval $(ssh-agent)` in one call is gone in the next. Each Pod container therefore runs one long-lived `ssh-agent` as `ratchet` on `/tmp/ratchet-ssh-agent/agent.sock` (a `0700` directory in the container's own `/tmp`, never on the `/workspace` volume, so no stale socket outlives the container), and `SSH_AUTH_SOCK` names it in the container environment, so bot shell calls, tmux panes, terminal tiles and Pod services all share it: keys added with `ssh-add` last until the container is reaped or recreated. Bootstrap Stage B starts it (Ratchet never restarts a stopped Pod container; it creates a fresh one, which is bootstrapped), and every bot shell call and terminal start restarts it idempotently if its socket does not answer within 3 s (a stopped or wedged agent is killed and replaced). Like the init/idle anchors, the agent (exactly `ssh-agent -a /tmp/ratchet-ssh-agent/agent.sock`) never counts as user work: it does not keep the Pod awake, is left out of process counts and lists, and `KillPodPID` refuses it; an `ssh-agent` started any other way is the user's. No keys are added automatically and the host's agent is never forwarded.

### Base Toolchain in `ratchet-sandbox` Image
Shared read-only base image used by every Pod container (an admin may give a Pod another image, see below; anyone may customize a Pod with `/workspace/etc/bootstrap.sh` or `extra_packages`):
- **Core & Process:** Debian Bookworm / Ubuntu 24.04 running as the unprivileged `ratchet` (`1000:1000`) user (no `sudo` or root escalation), `tini` (PID 1 zombie reaping), `fuse3` + `gocryptfs` (for opt-in encrypted Pod workspaces; only the operator image's copy is run, by the crypt helper container, as uid 1000 since root-run gocryptfs with `-allow_other` fails creates with EPERM under concurrent load), `bash`, `tmux`, `procps`, `jq`, `ripgrep`, `fd`, `curl`, `openssh-client`, `iproute2`, `dnsutils`, `ffmpeg` (audio and video encoding, e.g. for avatar videos).
- **Encrypted-Pod helper (operator image only):** `/usr/local/libexec/ratchet/cryptmount`, a static standard-library Go binary built in the Dockerfile's first stage from a heredoc copy of `internal/sandbox/cryptmount/main.go` (a test keeps the two equal, so the Dockerfile still builds on its own; the heredoc needs BuildKit or Buildah). It runs only in an encrypted Pod's root helper container, never in a Pod container (§3). An operator image built before it is refused for encrypted boots, with a status telling the admin to rebuild it (`ratchet sandbox build`).
- **MCP CLI client & built-in skill:** `/usr/local/bin/ratchet-mcp` (built in its own Go stage from heredoc copies of `cmd/ratchet-mcp/main.go` and `internal/mcpclient/*.go`, kept in sync by `internal/sandbox/mcp_image_test.go`) and `/opt/ratchet/builtin-skills/mcp/SKILL.md` (§6.7).
- **Infra & `d.rymcg.tech`:** `git`, `make`, `doctl`, `gh`, and **`docker-ce-cli` + `docker-buildx-plugin` + `docker-compose-plugin`** (client-only—drives remote DigitalOcean droplets over `DOCKER_HOST=ssh://...` without local `dockerd`), with `DRT_ENV_DIR=/workspace/home/.local/share/d.rymcg.tech/env` defaulted in the base image and container environment (and pre-created on boot) so `d.rymcg.tech` `.env` files stay outside checkouts from the first command.
- **Runtimes & Persistent Tooling:** **`mise`** (with `/workspace/home/.local/share/mise/shims` at the front of `PATH`, `MISE_TRUSTED_CONFIG_PATHS=/workspace`, and `NPM_CONFIG_PREFIX=/workspace/home/.local`), Python 3 + `uv`, Node.js + `npm`, `build-essential`—so bots can install new CLIs and runtimes (`mise use -g <tool>@latest`, `uv tool install`, `npm install -g`) directly onto `/workspace` as `ratchet` (`1000:1000`) and retain them across container reaps with zero reinstall delay (with `/workspace/etc/bootstrap.sh` available for idempotent user-space startup hooks).

### Deleting a Pod's Resources on a Shared Engine

A delete removes the Pod's containers by the ids this process knows, by their labels (this instance's `ratchet.instance`, with the Pod's key in `ratchet.pod-container`, or in `ratchet.pod` with the crypt helper's or firewall sidecar's `ratchet.role`), and by name. So a container of the Pod that someone renamed goes too, also when another instance's container has its name now. Whatever is labelled for another instance is left and logged, and never counts as the Pod's. The volume is removed only when none of the Pod's own containers can still be there; if one can, or the engine does not list its containers, the delete fails, names what is left, and keeps the Pod. A container reset, a workspace reset and the lock of an encrypted Pod find the Pod's containers in the same three ways, and fail if the Pod's container or a crypt helper can be left, or if the containers are not listed (an empty or cut-off answer, one that is no list, or an entry without an ID counts as that; `[]` and `null` say that there are none). A firewall sidecar that the engine does not remove is no error of these three, since nothing of the Pod runs in it: the next boot or reset tries again, and one that nobody knows the owner of is an error. A renamed crypt helper does not hold up the rest, however many there are and even if the engine hangs on them: a reset asks for the removal of the Pod's container, under all its names, and of the sidecar first, and once more after the helpers if the engine refused it because of one (Podman does). If another instance's container then has the name of the Pod's container or crypt helper, that is still an error, but only after the Pod's own are gone (a lock does not count it, and a workspace reset leaves the volume as it is); only a crypt helper of another instance that has joined the Pod's container stops a reset before it ends anything. If the engine does not say whether it has, that stops it too, with an error of its own, so that a lock is tried again. A volume that the engine does not remove fails it too, with one exception: a volume without an instance label that a container of another instance uses may be that instance's, and is left. If the engine fails to say whose a resource is (an inspection that ends in an error or a timeout, other than "not found", or an answer that has no ID or name in it; Podman's `500` "no such container" is a "not found" only if it names the container that was asked for, since it can be about one that this depends on, and as the answer to a removal it only counts if one more look, of at most 5 s, says that the container is gone; after a server error or a dropped connection it is asked twice more, 100 and 300 ms later, but not after a timeout), nothing that removes or replaces resources takes it for the Pod's: a delete, a reset, a new workspace, `vault-reset`, the idle reaper and a boot leave it. The delete, the reset or the new workspace then fails with an error that names the resource (a delete keeps the Pod and its volume), the reaper tries again at its next pass, and an extra-packages image, which holds nothing, is left with a warning. There is one exception: when an encrypted Pod is locked and its crypt helper cannot be inspected, the helper is removed all the same, because it serves the plaintext and a failed inspection must not leave that mounted. However slow the engine is to fail, it is asked to remove the helper at most 15 s after the lock began (10 s for the unmount, which needs an inspection too, and 5 s, all tries together, for the question whose the helper is), and the removal then has 30 s of its own. At the same time the lock looks for crypt helpers of the Pod with another name (at most 5 s for the list; the labels say whose they are), unmounts all of them at once (10 s) and removes them (30 s). So this first step ends within 45 s, however many helpers there are, and the removal of the Pod's container follows. If it does not succeed, the Pod stays locked, and the lock is not finished until a later try has removed the helper. A resource without an instance label still counts as the Pod's. Firewall sidecars made before they had `ratchet.pod` and `ratchet.role` are found by id and name only; the next boot of the Pod makes a new one.

### Custom Pod Sandbox Images (Admin-Only)

A Pod's base image runs with more rights than the Pod's own processes while it boots: Ratchet execs the image's `sh` and `chown` as root (with `CHOWN` and `DAC_OVERRIDE`) for the one-time workspace ownership fixup. That step only changes owners, never through a symlink: root creates and writes nothing below `/workspace`, where the bot could have made any directory a symlink (backlog #187), and the marker that skips it on later boots (`/workspace/.ratchet/uid`) is written by the sandbox user. The walk is killed after 2 hours (`ownershipTimeout`), which is only a guard against a hang, and the boot fails: no `bootstrap.sh` and no autostart service runs, the reason is in the Pod's VM status, and a later use of the Pod tries again (30 s to 10 min apart). A try walks everything again, so a walk that needs longer than the limit fails the boot and will fail again. The way out is a new workspace (which deletes the Pod's files), or that the host's admin does the `chown` to the sandbox user on the volume, and also leaves the marker `.ratchet/uid` there, owned by that user: without it the next boot walks all the same. If nothing ended the walk (an image without `timeout`, an engine that hangs), it could still run as root, so the Pod's container is removed, and the next use starts a new one. (An encrypted Pod's workspace is mounted by a helper container running the operator's image, so a Pod's image never sees a DEK.) So **only an active admin may choose a Pod's sandbox image** (backlog #66); everyone else gets the server default (`RATCHET_SANDBOX_IMAGE`). The `ratchet-fw` firewall sidecar and the volume-usage helper never run a Pod's image at all, only the operator's.

- **Storage:** `pods.sandbox_image` is `""` for the server default (so changing `RATCHET_SANDBOX_IMAGE` moves every default Pod) or a custom image reference; `pods.sandbox_image_set_by` records the admin who set or approved a custom image. The store keeps the setter while the image is unchanged and replaces it when the image changes, so a changed image is unapproved unless an admin set it; an approval records the setter only if the image is still the approved one. The setter is never read from a request body or exposed in JSON; the API reports the derived `sandbox_image_status` (`default` | `approved` | `quarantined`) and `vm_status.image_quarantined`.
- **API:** `POST /api/pods` and `PUT /api/pods/{podID}` (owner) take `sandbox_image`: `""` keeps the image (a new Pod gets the default), `"default"` or the operator image resets to the default, the current value again is a no-op, and anything else is a custom image: `403 only admins may choose a custom sandbox image` for a non-admin, validated (`400` on a bad reference) and recorded as set by the admin otherwise. `POST /api/pods/{podID}/sandbox-image/reset` (owner) goes back to the default. Admins act on **any** Pod (other tenants' Pods stay invisible to them otherwise) through `GET /api/admin/sandbox-images` (every Pod with a custom image: Pod and owner names, image, state, who set it; nothing of the Pod's contents), `PUT /api/admin/pods/{podID}/sandbox-image` (set or reset) and `POST /api/admin/pods/{podID}/sandbox-image/approve` (body names the image being approved; `409` if the Pod's image changed meanwhile). Each set or approval is written to the admin log. A changed image restarts the Pod's container and drops its derived `extra_packages` image, which the next boot rebuilds from the new base.
- **What a custom image must provide for file writes** (`write_file`, `edit_file`, `memory_update` and the server's own small writes, all through `atomicWriteScript`, as the sandbox user): `/bin/sh`, `/usr/bin/env -i`, `cat`, `chmod`, `dirname`, `find`, `mkdir -p`, `rm`, `wc`, `stat -c` and `stat -L`, `readlink -f`, `mv -T`, and a mounted `/proc` (the script uses `/proc/self/fd`). The GNU coreutils and findutils have the tools. Without `stat -c` or `/proc` every file write fails, and the error names the temporary file ("cannot check …", "cannot open …"); without `mv -T` or `readlink -f` those fail that were approved or allowed by a rule, and without `readlink -f` also those to a link. A failed write leaves the file as it was, with one exception: a file with other hard links, of another user or in a folder without write access is rewritten in place (only by a write that was neither approved nor allowed by a rule). It is emptied only when the new content is staged, open and was read once in full; if the copy then breaks off (a full disk), it holds only the start of the new content, and the error says so and names the staged file, which has all of it. A later write to that folder sweeps the staged file after an hour; for a folder without write access it is `/tmp/ratchet-write-…`, which any later file write in the Pod sweeps after an hour. The sweep takes only regular files of the writing user with exactly such a name, and follows no link. It costs two runs of `find`, whatever is in the folders (`-user`, `-mmin` and `-exec … +`; with a `find` that lacks them nothing is swept and the write goes on). On an encrypted Pod with a full disk the cut-off target cannot be read to its end either ("Input/output error" at the last, half-written block) until it is written whole again. A `SIGKILL` of the script during that copy can also leave only the start of the new content, then without an error text.
- **Quarantine:** a custom image with no setter (rows from before the rule, or a database edit) is quarantined. `SandboxManager` refuses to boot it whatever the API allowed: every ensure returns `ErrPodImageNotApproved` (`409` "custom sandbox image awaiting admin approval" at the API), tears down any container still running for the Pod, and never pulls, builds `FROM` or runs the image; `BuildPodImage` refuses it too. At start-up the server also stops any container still running from a quarantined image, and those of Pods the migration moved to the default. The Pod shows the state in its Runtime tab and Container tab; an admin approves it (Runtime tab or the Users & Invites dialog) or the owner resets it to the default.
- **Derived images follow their base exactly:** a Pod's `extra_packages` image (`ratchet-pod-img-*`, `FROM` its base) is labelled at build with the base reference and the base's image ID (`ratchet.base-image`, `ratchet.base-image-id`) and with the instance id (`ratchet.instance`; the base is inspected, and pulled if absent, just before the build). On every ensure, a derived image that is missing, unlabelled, or whose recorded base reference or ID is not the current base's (a base the Pod no longer names, such as an unapproved image since reset, or a base tag that now names another image) is never reused: it is rebuilt, and only once that build succeeds are the old image and any container from it removed. If the build fails (say the apt mirrors are down) the action fails with an error, the next use retries, and the old image stays but nothing is booted from it. A container still running stays too, tracked for the idle reaper and quotas. New bash commands, new terminals and new SSH sessions in it are refused; attaching to a web terminal already running, Pod Preview and browser connections, service supervision, uploads, and memory and skill reads still reach it, and SSH sessions, monitors and background jobs already open go on. This is accepted: the container predates the failure and gains no rights by staying, and the next successful build or a reset replaces it. An image labelled for another instance is neither reused nor removed (the boot fails); a running container is reused only if it runs the derived image's current build (by image ID). Labels are inherited from the `FROM` image, so a tenant base could carry forged ones: the derived image's layers must also be exactly the base's layers, in order, plus at most one (the apt `RUN`; Docker adds none when the base has the packages already), else it is rebuilt; after a rebuild the image is checked again and the boot fails if it still does not pass. So an image built on a quarantined base is never booted after the Pod is reset or defaulted. Changing the image through the API also drops the derived image at once, even for a locked encrypted Pod (only the restart waits for the unlock).
- **Demotion:** approval is a point-in-time act. An image an admin set or approved stays trusted if that admin is later demoted or disabled; to withdraw it, an admin resets the Pod (or sets another image).
- **Migration (once, `store_migrations` marker `pods.sandbox_image.admin_only`, run at start-up before any Pod boots):** rows naming the operator image, the old built-in default `ratchet-sandbox:latest` or a derived `ratchet-pod-img-*` tag become `""`; a custom image on a Pod whose owner is an active admin is recorded as set by that owner; every other custom image is left in place unapproved, i.e. quarantined, and logged (server log and admin log) per Pod. Also once (marker `sandbox.derived_pod_images.purged`, recorded only when it succeeds, else retried at the next start), before any Pod boots, this instance's `ratchet-pod-img-*` images are removed, with its Pods' containers running one: all are rebuilt on demand, from the base the Pod names now. An image is this instance's only if its `ratchet.instance` label is this instance's id: on a shared container engine, another instance's images and unlabelled ones (built before the label existed) are left alone. An unlabelled image is never booted: the Pod whose image name it has rebuilds it, labelled, at its next ensure, and one no Pod names stays until the operator removes it. Until the marker is recorded, no derived image counts as current unless this process built it, so a failed purge never lets a legacy derived image boot (a tenant base with forged labels and only metadata on top would pass the label, ID and layer checks).
- **Root execs and the Pod's environment:** Ratchet's own root execs (Stage A workspace ownership fixup, the crypt helper's `cryptmount mount`, `check` and `umount`, the firewall sidecar's `nft` load) all go through one helper (`rootShellExec`): user `0:0`, working directory `/`, exec `Env` that empties the loader and shell start-up variables (`LD_PRELOAD`, `LD_LIBRARY_PATH`, `LD_AUDIT`, `GCONV_PATH`, `GLIBC_TUNABLES`, `BASH_ENV`, `ENV`, `SHELLOPTS`, `PS4`, ...) the container would otherwise pass on, and the command `/usr/bin/env -i PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin HOME=/root /bin/sh -c SCRIPT`, so nothing from the image's `ENV` or the Pod's `env` reaches a root shell. The script runs behind an `EXIT` trap that prints a per-call random sentinel line only when it exits 0, and the step fails unless its stdout holds it: a variable an exec cannot empty, such as `LD_TRACE_LOADED_OBJECTS` in an admin image's `ENV` (glibc then lists libraries and exits 0 without running the program), fails the boot instead of silently skipping Stage A, the gocryptfs mount or the nft load. The crypt helper runs `cryptmount` as the script's last command (not `exec`'d, so the sentinel still means it exited 0) with the key on the exec's stdin, and its `check` (which gates reusing a running encrypted Pod) counts only with the sentinel too. After the mount step, `/workspace` in the Pod container must also read back as a `fuse.gocryptfs` mount, or both containers are removed and the boot fails. That check (`isEncryptedMounted`) runs as the sandbox user through `probeShellExec`: `/usr/bin/env -i PATH=/usr/bin:/bin /bin/sh -c '{ grep ... /proc/mounts; } && printf TOKEN'`, with the same emptied exec `Env`, and answers yes only when the per-call random token is on stdout, so neither a Pod `PATH` naming a planted `sh` nor an image `ENV` such as `LD_TRACE_LOADED_OBJECTS` can make an unmounted container pass. Pod `env` names are also validated, as defense in depth (`POST /api/pods`, `PUT /api/pods/{podID}` and archive restore answer `400`): POSIX names of at most 256 characters, no NUL in a value, and none of `LD_*`, `GCONV_PATH`, `GLIBC_TUNABLES` or `RATCHET_*` (case-insensitive). Everything else stays the owner's to set, including `PATH`, `HOME`, `SSH_AUTH_SOCK` and the variables Ratchet defaults in every container (`USER`, `LOGNAME`, `MISE_*`, `NPM_CONFIG_PREFIX`, `GOPATH`, `CARGO_HOME`, `DRT_ENV_DIR`), and the owner's value still overrides the default: those reach only the Pod's own uid-1000 processes. A Pod stored before the rule boots with the refused variables dropped (logged at container creation), an archive export leaves them out, and the Pod's next env save must remove them.
- **Tools a Pod image must have:** besides `sh`, `bash` and the shell basics, background jobs need GNU coreutils' `timeout`, `stat` and a `dd` that takes `iflag=nofollow,nonblock,skip_bytes,count_bytes` (§3, item 2). Without them Ratchet fails safe: a job's `.exit`, `.pid` and log read as missing (the job never reports its exit, `kill` and `logs` fail), with a warning in the server log; there is no fallback to an unbounded read. BusyBox's `dd` lacks those flags, so an Alpine-based image needs `coreutils`. Reading workspace files needs `timeout` and `stat` (BusyBox's do; without them `read_file` and the preview fail with an error) and works with BusyBox's `head -c` where `dd` lacks `iflag=nonblock,count_bytes`.
- **Elsewhere:** Pod archives never carry the image (export leaves it out; a `sandbox_image` in an imported manifest is ignored), no bot tool sets it, and the UI shows the image field only to admins (a read-only value with the hint "Only an admin can choose a sandbox image" for everyone else).

---

## 3. Per-Pod Stateless Sandbox Lifecycle & Reaper

Each Pod's sandbox container transitions independently:

```mermaid
stateDiagram-v2
    [*] --> Reaped
    Reaped --> Booting: "Any bot in this Pod runs a sandbox tool"
    Booting --> Active: "Mount ratchet-ws-<pod> at /workspace + run bootstrap.sh"
    Active --> Active: "Active bot turn in Pod OR any user process alive (pids > anchor)"
    Active --> IdleGrace: "No active turn in Pod AND 0 user processes remaining"
    IdleGrace --> Active: "New tool call or process spawned in Pod"
    IdleGrace --> Reaped: "Grace timer expires (e.g. 120s) -> docker rm -f ratchet-pod-<slug>"
```

1. **Independent On-Demand Boot & Control-Plane Resource Quotas:** When a bot in Pod `webapp` runs `bash` or a file tool and `ratchet-pod-webapp` is not running, `SandboxManager` starts `ratchet-pod-webapp` with `ratchet-ws-webapp:/workspace` (`init: true` via `tini`, plus any per-Pod `cpu_limit` / `memory_limit_mb` cgroup caps configured in the Control Plane—with optional daemon defaults `RATCHET_POD_DEFAULT_CPUS` / `RATCHET_POD_DEFAULT_MEMORY_MB` and hard ceilings `RATCHET_POD_MAX_CPUS` / `RATCHET_POD_MAX_MEMORY_MB`; live edits resize active containers via Docker's `/containers/{id}/update` API within the owner's quota (§5.1), and bots inside the Pod have no way to alter their own quotas) and runs `/workspace/etc/bootstrap.sh` if executable. For an **opt-in encrypted Pod** (`encrypted: true`, backlog #103), the Pod container never sees the ciphertext volume, `/dev/fuse` or the DEK: its `/workspace` starts as a read-only 4 KiB tmpfs placeholder, and a **crypt helper** container `ratchet-crypt-<pod>` mounts the plaintext view over it. The helper runs the operator's image (`RATCHET_SANDBOX_IMAGE`, never a Pod's custom image) as root with only the capabilities it needs (`CHOWN`, `DAC_OVERRIDE`, `FOWNER`, `KILL`, `SETUID`, `SETGID`, `SYS_ADMIN`, `SYS_CHROOT`, `SYS_PTRACE`), `no-new-privileges`, AppArmor unconfined (Docker's default profile denies `mount`), a read-only root filesystem, no network, `/dev/fuse`, the volume at `/cipher`, and a fixed environment (no `LD_*`); it joins only the Pod's PID namespace (`PidMode: container:<pod>`), and is capped at 256 MiB and the Pod's CPU limit (not counted in the user's quota). Ratchet pipes the RAM-resident hex DEK over a `docker exec` stdin to `cryptmount mount`, which checks the key with `gocryptfs-xray`, opens `/dev/fuse`, enters the Pod's mount namespace through `/proc/1/ns/mnt` on one locked thread, mounts `fuse.gocryptfs` on `/workspace` there with the fd, and starts `gocryptfs -fg -allow_other` on that fd as uid 1000 (real uid 1001, so the bot cannot read its memory or environment), without ever writing key material to disk (failing closed with `ErrPodLocked` if the Pod is locked). A failed mount removes both containers and reports the reason in the Pod's VM status. The helper stays up only while gocryptfs runs: a Pod is reused only while its helper answers `cryptmount check` (gocryptfs alive, its mount on top of `/workspace`, `statfs` answering within 5 s), and the reaper's monitor reboots a Pod whose helper stopped (for example because a bot killed gocryptfs, which leaves the mount answering `ENOTCONN`). Podman refuses to remove a container that another container's PID namespace depends on, so every teardown path removes the helper first (`Lock` first asks it to unmount). **Encrypted Pods are refused on SELinux hosts** until a `context=` mount option is tested on a real one: the helper's FUSE mount may carry a label the Pod's confined type cannot use, and the only stop-gap, `label=disable` on the Pod, would run it as `spc_t` with no SELinux confinement at all, so no container Ratchet makes (Pod or helper) is ever given it. The engine host is checked afresh (Docker: `name=selinux` in `GET /info`'s `SecurityOptions`; Podman: `host.security.selinuxEnabled` in `GET /libpod/info`) before every new encrypted Pod container, encrypted Pod creation (`POST /api/pods`) and unlock (`POST /api/pods/{id}/unlock`, and the SSH unlock), which answer `409` ("Encrypted Pods are not yet supported on SELinux hosts."); `GET /api/me` carries the reason as `encrypted_pods_unavailable` (from a probe at most 30 s old) and the New Pod dialog shows the encryption toggle disabled with it, and the Pod's VM status shows it too. Once SELinux is known enabled, an encrypted Pod's leftover containers are removed before its DEK is read. If the host cannot be checked (both requests fail, e.g. a docker-socket-proxy without `INFO=1`, which `deploy/docker-compose.yml` therefore sets), running encrypted Pods are kept but no new encrypted container, Pod or unlock is allowed. The Pod container runs as uid `1000:1000` with no capabilities of its own, and its bounding set keeps only what Ratchet's root setup execs need: `CHOWN` and `DAC_OVERRIDE` (the one-time workspace ownership fixup), the same for encrypted Pods. Everything else, `NET_RAW` above all, is dropped, so no setuid or file-capability binary in a Pod image can open a raw `AF_PACKET` socket and send frames past the egress firewall's nft output hook. Pods also run with `no-new-privileges` on Podman and on Docker Engine 25.0 or later, but not on an older (or unidentified) Docker, which gives a non-root container only a bounding set, so a root exec would lose the capabilities the ownership fixup needs. On both engines the Pod drops every other capability by name and adds back none: Podman's compatible API grants `CapAdd` capabilities to a non-root container's processes as ambient capabilities, and the kept ones are in both engines' default sets, so the profile does not depend on identifying the engine (a failed `GET /info` probe falls back to Docker's defaults, with the engine identified from `GET /version` where it answers, and is retried after 30 s; `RATCHET_CONTAINER_RUNTIME=docker` overrides a probe that says Podman, with a warning). The profile is recorded in the container label `ratchet.hardening`; since an image's labels are copied onto a container that does not set the key itself, a Pod container is reused only when its inspected `HostConfig` agrees too (capabilities dropped, none of the kept ones dropped, only the expected `CapAdd`, `no-new-privileges` where the profile sets it), and otherwise is recreated on its next ensure. Other sleeping pods stay reaped at 0 RAM.
2. **Foreground & Auto-Backgrounded Commands:**
   - Commands finishing within `wait_seconds` (default `30s`) return output and `exit_code` inline.
   - Commands exceeding `wait_seconds` (e.g., `drtctl` provisioning a droplet) or called with `background: true` continue running inside that Pod's container, logging to `/workspace/.ratchet/procs/<proc_id>.log`.
   - When `notify_on_exit: true`, `SandboxManager` wakes the owning bot via a `process_event` in its mailbox as soon as the background process finishes.
   - **The job files are the bot's, so they are read bounded** (backlog #111). `/workspace/.ratchet/procs` and its `<proc_id>.exit`, `.pid` and `.log` belong to uid 1000, so a bot can swap any of them for a FIFO, a symlink (to a FIFO, `/dev/zero`, ...) or a huge file, and some readers hold the Pod's lock: the job monitor (every second), `manage_process` `logs` and `kill`. Every read of them goes through one helper (`readProcFile`) that execs, as uid 1000, the image's `/bin/sh` through `userShellExec` (`/usr/bin/env -i` with a fixed PATH and HOME and the root execs' cleaned Env, so a `sh`, `timeout`, `stat` or `dd` the bot plants in `~/.local/bin`, which leads the PATH of the bot's commands, never runs in its place; the content counts only when the per-call sentinel line follows it) and a script that refuses anything but a regular file that is not a symlink and reads it with `timeout -s KILL 5 dd iflag=nofollow,nonblock,skip_bytes,count_bytes` (a FIFO swapped in after the check reads EOF or fails at once; a symlink fails to open), at most 64 bytes of an `.exit` or `.pid`, the last 256 KiB of a log for `logs` (whose `tail_lines` come from that, with a cut first line dropped), and the last 64 KiB for a `notify_on_exit` notice's tail. Ratchet also caps the exec's stdout at that size (past it the exec is cut off, so even a fast stream cannot grow the server's memory), gives each read an 8 s deadline, and the monitor all its reads for one Pod 10 s. A file that fails any of this reads as **missing** (the job stays running, `kill` answers "no pid", `logs` "no log") and is logged at most once per 10 minutes per Pod and file. The RunBash foreground wait reads the `.exit` the same way, and its output is the last 1 MiB of the log (read the same way, behind an `[output truncated: …]` note when the log was longer; the agent's tool output spills to a blob past `RATCHET_BLOB_SPILL_BYTES`).
   - **Workspace files are read bounded too** (backlog #112). Any file under `/workspace` can be a FIFO, a symlink to `/dev/zero` or huge, and the server reads some into memory, several under the Pod's lock: `read_file` and `edit_file`, `ReadFileBytes` (images, shaders, configs, secrets), the file preview, a bot's `MEMORY.md` and the `SKILL.md` files. They all go through one helper (`readUserFile`): one exec through `userShellExec` (the image's `/bin/sh` with an empty env and a fixed PATH, so nothing planted in the bot's PATH answers) that **follows symlinks** (the user's own links are legitimate; the preview also requires the resolved path inside `/workspace`) but refuses a target that is not a regular file (a FIFO, a device, a directory), takes the size from `stat -L`, and reads at most the limit (one byte more where a larger file is refused) with `dd iflag=nonblock` under `timeout -s KILL 30` (a FIFO swapped in after the checks fails at once; on BusyBox, whose `dd` lacks the flags, `head -c` under a 3 s `timeout -s KILL`, so a FIFO the bot swaps in after the checks holds the read, and the Pod's lock, for 3 s at most); the exec's stdout is capped in Go and the read has a 35 s deadline. The limits: `read_file` and `edit_file` **10 MiB**, refused with a "file too large" error (never truncated); `MEMORY.md` 1 MiB (over it, the cached copy is used); `SKILL.md` files 256 KiB each (a larger one reads as empty) and at most 64 of them, listed by a `find … | head` through `userShellExec`, each `find` under a 15 s `timeout -s KILL`; `ReadFileBytes` the caller's limit (16 MiB by default); the preview the caller's (1 MiB for the UI) with the file's real size. A missing file keeps its old answer (empty for `read_file` and `MEMORY.md`, "target not found" for `edit_file`, 404 for the preview and `ReadFileBytes`, which also answers 404 for a target that is not a regular file). Every other attached exec is bounded as a backstop: past 32 MiB of stdout it is cut off and fails (a directory listing that large, some 400k entries, fails with "too many entries to list"), and stderr past 1 MiB is dropped. Bootstrap, which runs the user's `etc/bootstrap.sh`, keeps only the last 16 KiB of its stdout and of its stderr (for its error), so a chatty bootstrap never meets that cap. Bootstrap runs on each fresh container boot, under the Pod's lock, in stages: a root ownership fixup (unencrypted Pods), then the workspace skeleton, login profile, Pod `ssh-agent` and, except in bash approval mode `all` (§4.3), `mise reshim` through `userShellExec` (60 s limit; reshim reads an empty throwaway mise config dir, so the bot's global mise config runs nothing), and last the user's `etc/bootstrap.sh` with the Pod's own env and PATH, killed (`timeout -s KILL`) after **15 minutes**, which fails the boot (backlog #121).
   - **What Ratchet itself runs in a Pod never comes from the bot's folders** (backlog #167). The PATH of the bot's commands starts with folders the bot can write (`mise` shims, `~/.local/bin`), so the *container's* environment has only the system's PATH (`/usr/local/sbin:…:/bin`) and never the Pod Env's `PATH`, `BASH_ENV` or `ENV`: the main process (`/usr/bin/env -i PATH=… sleep infinity`), an image's `ENTRYPOINT` and whatever else inherits it find no program of the bot's. Every exec names its first program by an absolute path (`/usr/bin/env` or `/bin/sh`), and Ratchet's own scripts and tools (`bash`, `timeout`, `setsid`, `python3`, `tmux`, …) are looked up on that fixed PATH, in every approval mode. Only the bot's own command gets the bot's PATH and variables: the command of a `bash` or `monitor` call, a terminal, `bootstrap.sh`, and the command of a service, which Ratchet's launcher and wrapper pass on without using them. The shell that runs the command of a `bash` or `monitor` call or of a string-form service is the system's `bash` even when the bot has one of its own; `bash` typed inside a command still finds the bot's. An SSH session gets the `TZ` of the Pod (or of its image), the only variable of its own that `sshd` hands on; `TERM` comes from the client, and `LANG` and `LC_*` never reached a session. A container made before this rule keeps its environment until it is replaced (Reset Container, or the next idle stop).
3. **Indefinite Hold & Automatic Reaping:**
   - Every 30 seconds, `SandboxManager` inspects each running `ratchet-pod-<slug>` container's process list (`docker top` / `/proc`).
   - While **any** user process beyond the container init/anchor chain (`docker-init`, `tini -- sleep infinity`, `sleep infinity`, and an encrypted Pod's crypt helper processes `cryptmount` and `gocryptfs`, which share the Pod's PID namespace—excluded across both container `/proc` and host-PID `docker top`) is running inside that Pod—whether `drtctl`, an SSH tunnel, `tmux`, or a dev server started by `coder` for `tester`—that Pod's container stays active indefinitely. That includes **Pod services** (§4.7): a running service keeps its Pod awake for as long as it runs; `autostart = false` or stopping it lets the Pod sleep. **Webview tiles** (section 9) need nothing more: a tile shows a live page only while something in the Pod serves the view's port (its service, or a process a bot started), and that process already holds the Pod, with no traffic at all; a tile itself sends no keepalive, never boots, wakes or unlocks a Pod, and a Pod whose view's server has stopped sleeps after the normal idle time whether or not a tile shows it (backlog #82; tried on rootless Podman with a 20 s idle time: a static page's server held the Pod for 90 s, and the Pod slept 40 s after it stopped).
   - Once all user processes inside that Pod exit and no bot turn in that Pod is active for `IDLE_REAP_GRACE_SECONDS` (`120s`), `SandboxManager` stops and removes that Pod's container (`docker rm -f`). For unlocked encrypted Pods, the container still reaps after `120s` of idle time (`🔓`) while its DEK stays unlocked in Control Plane RAM until the Pod's auto-lock timeout (`12h` default) expires (`🔒`). Deleting the last remaining bot in a Pod also reaps its container immediately (and 0-bot or encrypted Pods are reaped on Control Plane startup). Ephemeral rootfs drift vanishes; `ratchet-ws-<slug>` persists cleanly for the next boot.

---

## 4. Ingress Auth, Pod-Scoped Bot Actors & Peer Delegation

### 4.1 Ingress Authentication, HTTPS-Only TLS & Hardening
- **Always-HTTPS In-App TLS (`internal/tlsutil/`):** Ratchet never serves plain HTTP. `RATCHET_TLS_MODE` selects one of:
  - `selfsigned` *(default)*: generates and persists a local ECDSA P-256 self-signed certificate under `$RATCHET_DATA_DIR/tls/` (`localhost`, `127.0.0.1`, `::1`, plus any configured domain) on `127.0.0.1:8443` for zero-config local dev/LAN use (omitting HSTS so browsers allow clicking through locally).
  - `acme-alpn`: Let's Encrypt **TLS-ALPN-01** via `certmagic`, working directly on `:443` or behind Traefik TCP TLS passthrough (`:8443`) without needing port `:80` or DNS credentials.
  - `acme-dns`: Let's Encrypt **DNS-01** via a pure-Go `libdns` `acme-dns` client (`ratchet tls acme-dns register`), issuing publicly trusted certs even behind NAT/firewalls without exposing port 443.
  - `files`: operator-supplied PEM certificate/key files (`RATCHET_TLS_CERT_FILE` / `RATCHET_TLS_KEY_FILE`) with atomic reload on `SIGHUP`. In the other modes `SIGHUP` is only logged when Ratchet runs as a service, and shuts it down like `SIGTERM` when it runs in a terminal (stdin or stderr is one). Started with `SIGHUP` ignored (`nohup`), Ratchet leaves it ignored in those modes, so its child processes (`ssh`, `git`) ignore it too.
- **Trusted-CIDR HAProxy PROXY Protocol v1/v2 (`internal/tlsutil/proxyproto.go`):** When `RATCHET_PROXY_PROTOCOL_TRUSTED_CIDRS` is set (as in `deploy/docker-compose.yml` behind Traefik TCP TLS passthrough), `ProxyProtoListener` wraps the raw TCP listener *outside* `tls.NewListener` and is started *before* `certmagic.ManageSync`—so both real client IPs and first-boot `acme-tls/1` handshakes work cleanly through Traefik while untrusted peers can never spoof IPs.
- **Built-In Invite-Only Multi-Tenant FIDO2/WebAuthn Login (`RATCHET_AUTH_MODE=fido`, default):**
  - **No open registration:** First boot with zero login credentials mints a single-use 15-minute admin bootstrap token (`auth_bootstrap_tokens`, stored hashed) and prints a WebAuthn-ready enrollment URL (`https://localhost:8443/login#bootstrap=<token>` or `https://<public-host>/login#bootstrap=<token>`). Additional users are onboarded exclusively through single-use admin invite links (`/login#invite=<token>`, created from **Users & Invites** or `ratchet auth invite`), which require choosing a username and registering a FIDO2 passkey, then let the user set a display name and email (`PUT /api/account/profile`). The username is read-only for the account itself; only an admin can rename an account (`PUT /api/admin/users/{id}` with `username`). A new or renamed username must pass the account-name rules, must not equal another account's username or user ID (lookups accept either), and must not be a reserved name (`admin`, `root`, `owner`, `support`, …; the first admin is exempt). Every account, the first admin included, gets an opaque random immutable ID (`users.id`), and internal records key on it, so renames never break Vault key wrapping, encrypted Pods, or sessions.
  - **Tenant isolation by default & future-proof Pod ACLs:** Every Pod belongs to an owner (`pods.owner_user_id`, unique slug per owner `UNIQUE(owner_user_id, slug)`, globally unique container/volume/network suffixes when owned) and records membership in `pod_members(pod_id, user_id, role)` (`viewer` | `editor` | `owner`). All Pod, Bot, Message, File, Terminal, Webhook, Schedule, SSH, SSE, and Push endpoints authorize via `CheckPodAccess(userID, podID, minRole)` so tenants (including admins) only see Pods they belong to. While multi-user Pod sharing is intentionally not exposed yet, the `pod_members` ACL seam is in place for future shared Pods (with future per-member `pod_key_slots` for encrypted Pods). System logs (`/api/logs`, `log_entry` SSE), global skill mutations, privileged Pods, and user/invite administration are restricted to `admin` users.
  - **Passkeys, sessions & recovery:** Passkeys live in `webauthn_credentials` with `can_login = 1`; multi-user `POST /api/auth/login/begin` uses discoverable passkeys (`allowCredentials: []`) unless a username is supplied; an unknown or disabled username gets stable HMAC-derived decoy credential IDs (key in `<data>/auth/login-decoy.key`), so the response does not reveal which accounts exist. Every login passkey is registered with `residentKey: "preferred"` and a WebAuthn `user.id` derived from the immutable user ID, so one account's passkeys share a user handle that survives username changes. Authentication issues opaque 256-bit tokens stored as SHA-256 hashes in `auth_sessions` in a `__Host-ratchet_session` (`HttpOnly; Secure; SameSite=Lax; Path=/`) cookie. Disabling a user immediately revokes their sessions and rejects login; demoting or disabling the last active admin is refused. Admins can mint one-time passkey recovery links (`purpose = "enroll"`) from the UI or `ratchet auth bootstrap --user <name>`. A recovery token must name an existing account (never guessed from the oldest passkey), and a `bootstrap` token only creates the first admin and is refused once any login passkey exists. An invite is consumed only after its username is confirmed free, and handed back if creating the account fails. Legacy Pods with no owner are visible and accessible to active admins only.
  - Default `fido` mode never trusts `X-Forwarded-*` headers; `RATCHET_AUTH_MODE=dev` + `RATCHET_DEV_USER` is permitted only on loopback listeners for fast local development.
- **Disabling a user (`internal/server/user_access.go`)** takes effect at once in every auth mode, also with a proxy in front, which knows nothing of Ratchet's accounts:
  - *Requests:* the whole API behind the login answers `403` `account is disabled` (only the page itself, which holds no data, still loads), and so do the endpoints with credentials of their own: SSH workstations (`/api/ssh/*`) and paired phones (`/api/push/device/*`), new pairings included. A phone may still unregister itself. This costs one read of the user per request.
  - *What is open:* every request under way of the user ends as if their client had left: event streams, web terminals, SSH connections, viewers of the live browser, downloads. A request is registered before its user is read, so that none slips in between. A preview, which has hostnames of its own, is registered in the same way, and its tunnels into the Pod are closed (see Pod Preview). A request that fails because of this answers `403` too, unless its answer had begun.
  - *An error while saving:* if the change reports an error, Ratchet applies what the store then says, so that a disabling that was stored nevertheless takes effect.
  - *Users without a row:* a paired phone or workstation whose user has no `users` row is treated as one of a disabled user: its requests answer `403`, **and pushes to it stop without a word**. No code removes such a row; it can be missing where devices were paired before Ratchet had user accounts, and nobody has opened the page since. After an upgrade, such a user has to open the page once, which makes the row.
  - *Events:* the hub closes the user's streams and keeps the IDs of disabled users in memory, so that it refuses them every event without asking the store; that is a second line behind the first, and empty after a restart, when nobody has a stream yet.
  - *Push and Matrix:* no push is sent to a disabled user's devices, nor stored for them to ask for; it is checked again before each attempt, for what waits in the queue. The Matrix bridge checks the owner before each message, in both directions.
  - *What stays:* a Pod's webhooks, schedules and bots belong to the Pod, not to who made them. If the Pod's owner is disabled, its bots have no AI model that they may use.
  - Enabling the user again undoes all of this without a restart; they have to log in again, but paired devices work as before.
- **Internet-Facing HTTP Hardening (`internal/server/hardening.go`):**
  - State-changing cookie-authenticated requests enforce strict `Origin` and `Sec-Fetch-Site` CSRF validation against the pinned origin (`RATCHET_PUBLIC_URL` / `RATCHET_WEBAUTHN_ORIGIN` / `RATCHET_TLS_DOMAIN`).
  - *No form changes anything, also none of Ratchet's own origin* (`refuseForms`): a file that a bot wrote can hold one, and its request would carry the cookie and the right `Origin`. Behind the login, and for the login's own endpoints, every request but `GET` and `HEAD` is refused before any handler if the browser calls it a navigation (`Sec-Fetch-Mode: navigate`, or a `Sec-Fetch-Dest` other than `empty`; `403`) or if it has a `Content-Type` other than `application/json` (`415`). `POST /api/transcribe` takes `multipart/form-data` too, and an upload into the workspace and a restored backup take a file of any type but the three that a form can send. A request without these headers passes, so programs need no change if they name the type of the JSON they send (`curl -d` alone does not). Endpoints whose requests carry a credential of their own, which no browser adds (webhooks, `/api/push/device/*`, `/api/ssh/client/*`, `/api/ssh/pods/*`, the Matrix application service), take any type.
  - *An image or a frame loads nothing from the API but files:* a bot's text can hold an image with any URL, which loads without a click, and some `GET`s do work (start the Pod, pack a backup). So a `GET` under `/api/` with a `Sec-Fetch-Dest` of an image, video, style, frame and so on answers `403`, except for the two routes that serve files. A link (`navigate`) may still open them, but `binaries?wake=1`, whose purpose is to start the Pod, answers `403` to it too.
  - *Files from a Pod* (`GET /api/pods/{podID}/files`, `/media/{filename}` and `/workspace/export`, all through `setPodBytesHeaders`) are documents without rights when a link opens them: `Content-Security-Policy: default-src 'none'` with `sandbox`, `form-action 'none'`, `base-uri 'none'` and `frame-ancestors 'none'`. So they run no script, send no form, open no window and have no part in Ratchet's origin. Images (SVG too) and videos open in the browser; everything else is a download. The page itself shows them in `<img>` and `<video>`, where this policy has no effect. Pod previews are not under these rules: they have origins of their own.
  - WebSocket upgrades verify the `Origin` header before hijacking; login/bootstrap/device endpoints enforce per-IP rate limiting; responses include `X-Content-Type-Options: nosniff`, `X-Frame-Options: DENY`, `Referrer-Policy: no-referrer`, and (on non-selfsigned modes) `Strict-Transport-Security`.
- **Self-Authenticated Root Endpoints:** `/healthz`, `/.well-known/assetlinks.json`, `/login`, `/api/auth/*`, `/api/webhooks/*` (per-webhook bearer token or `X-Hub-Signature-256` HMAC), `/api/push/device/*`, and `/api/ssh/client/*` + `/api/ssh/pods/*` are mounted on Ratchet's root `s.mux` outside session-cookie middleware, requiring no external reverse-proxy bypass rules.

### 4.2 Pod-Scoped Bots, Privileged Pods & Single Eternal Thread
- **Namespace:** Bot names are scoped to their Pod (`(pod_id, name)` unique), so both `webapp` and `mobile` Pods can each have their own `coder` and `tester` bots.
- **Zero-Cost Sleep:** Each bot has one lifelong thread and sleeps at 0 CPU / 0 tokens until woken by an event in `mailbox_events`.
- **Nested Task Threads (single level):** A real bot can delegate work to **child tasks** — each a second row in `bots` (`kind = "task"`) living beside its parent in the same Pod. Tasks share the parent's `/workspace` and inherit its live configuration (model, system prompt, env, skills, avatar, TTS) at turn time, while keeping their own thread, title/description, and an independent open/closed lifecycle. Nesting is strictly one level: a task cannot create its own child tasks. *(Full detail in §8.)*
- **Core Rule — Strict Intra-Pod Messaging (Default):**
  - Every bot's system prompt includes the **Pod Roster** listing *only* the bots in its own Pod (`name` + 1-line `description`).
  - **Built-in + Custom Prompt Composition:** Ratchet's built-in system prompt (core operating & security instructions — including the `request_secret_file` / `request_secret_env` zero-exposure secret tools and the mandatory `flag_alert` secret-exposure alerting rules — plus the Pod Roster, Allowed Cross-Pod Targets, Skills Index, and pinned `MEMORY.md`) always comes first; the bot's editable custom `system_prompt` is concatenated after it under `## Bot Custom Instructions`. The full built-in prompt is viewable read-only in Bot Settings (`GET /api/pods/{podID}/builtin-system-prompt`), directly above the editable custom-prompt textarea, so the user can see exactly what is already covered.
  - `send_bot_message(to_bot, message)` resolves bare bot names strictly inside the sender's `pod_id`; attempts to target any bot in another Pod are denied with an immediate tool error unless explicitly authorized by the privileged-Pod policy below.
- **Optional Cross-Pod Messaging via Privileged Pods (Two-Sided Opt-In):**
  - **Sender Side (`privileged`, restart required):** Each Pod has a `privileged` boolean setting. The Control Plane latches the effective set of privileged Pods **only at daemon startup**; toggling `privileged` on any Pod requires a Ratchet restart to take effect (preventing silent live privilege escalation). Only an admin may change it. From an owner who is no admin, `privileged: true` for a Pod that is not privileged answers `403` and saves nothing; `privileged: false` for one that is is ignored: the Pod stays privileged, the rest is saved, and the answer has the stored value (the web sends `false` for everyone who is not offered the setting).
  - **Receiver Side (`allow_privileged_messages`):** Any Pod defaults to rejecting all cross-pod messages (`allow_privileged_messages = false`). A Pod can be configured to allow messages from active privileged Pods—either any active privileged Pod or an explicit allowlist of privileged Pod slugs (`allowed_privileged_pods`). The Pod's owner may change both, admin or not, when the Pod is created and later.
  - **Addressing & Replies:** Bots in an active privileged Pod see opted-in target Pods in a separate `Allowed Cross-Pod Targets` roster section and address them as `<pod_slug>/<bot_name>` (e.g., `webapp/coder`). A bot in an opted-in target Pod still cannot initiate messages to other Pods, but may reply back to the originating privileged bot (`<privileged_pod>/<bot_name>`) on an authorized chain. All cross-pod messages remain text-only through the Control Plane—never granting workspace, container, network, or blob access across Pods.

```mermaid
sequenceDiagram
    actor User
    participant CP as "Control Plane (Pod: webapp)"
    participant Coder as "webapp/coder"
    participant SB as "ratchet-pod-webapp (/workspace)"
    participant Tester as "webapp/tester"

    User->>CP: "Implement /healthz and have tester verify it"
    CP->>Coder: Wake with user_message (chain_id=c1, hop=0)
    Coder->>SB: edit_file & bash (build in /workspace/projects/app)
    Coder->>CP: send_bot_message(to_bot="tester", msg="Test /healthz on branch feat-healthz")
    Note over Coder: Turn ends -> sleeping
    CP->>Tester: Wake with bot_message (from="coder", authority="delegated_user", hop=1)
    Tester->>SB: bash (run test suite against /workspace/projects/app)
    Tester->>CP: send_bot_message(to_bot="coder", msg="18/18 tests passed")
    Note over Tester: Turn ends -> sleeping
    CP->>Coder: Wake with bot_message (from="tester", hop=2)
    Coder->>CP: Post completion summary to webapp/coder timeline
```

### 4.3 Actor Delivery & Guardrails
- **Mid-Turn Tool-Boundary Injection:** Messages arriving while a bot is already mid-turn are drained right after the in-flight tool call finishes and appended before the next LLM step.
- **Event Envelopes (Preserving Static System Prompt):**
  ```xml
  <event type="bot_message" pod="webapp" from="coder" from_pod="webapp" authority="delegated_user" hop="1/12" time="2026-12-10T05:15:00Z">
  Please run the integration suite in /workspace/projects/app on branch feat-healthz and report back to coder.
  </event>
  ```
  *(When a message originates from an authorized privileged Pod, `from_pod` identifies the sender's Pod and `privileged="true"` is included so the recipient knows to reply via `<from_pod>/<from>`.)*
- **Task-Stamped Envelopes & Batched Reply Routing:** When a task messages a sibling (or its parent), the envelope carries `from="<parent>"` and `task="<taskID>"` — a task always sends as its parent and stamps its own ID. The receiving model is instructed to echo that `task` attribute back as `send_bot_message(reply_to_task="<taskID>")`, so batched multi-chain replies return to the correct task; every outbound task chain is also persisted in `task_chains`, so replies route back even without an explicit echo. *(Full detail in §8.)*
- **Runaway Loop Breaker:** Autonomous bot-to-bot chains (both intra-pod and cross-pod) increment `hop` up to `MAX_BOT_HOPS` (default `12`, reset on any human `user_message`), pausing further hops with a UI resume button so bots cannot infinitely loop on your GPU.
- **Per-Pod Bash Command Approval Gates (`internal/bashgate/`, `bash_approvals`):** An opt-in, control-plane-enforced approval gate on `bash` (foreground and `background: true`), `monitor`, and (in `all` mode) `pod_services` (`reload`/`start`/`restart`) and `shader_view` service reloads/starts, and (in `rules` and `all` mode) on control files that `write_file` and `edit_file` write (*File Tools*, below), configured per Pod in **Pod Settings → Runtime** (owner-only; `PUT /api/pods/{podID}/bash-approval-policy`, plus a live **Test a Command or a File Write** box via `POST /api/pods/{podID}/bash-approval-policy/test`):
  - **Modes:** `off` (default; byte-identical to ungated behaviour, zero tool-schema or prompt-prefix changes), `rules` (ordered `ask` / `allow` globs evaluated only inside the Safe Subset below, first match wins), and `all` (the strong bot-tool boundary: every `bash`, `monitor`, `pod_services` `start`/`reload`/`restart`, and `shader_view` service reload/start call asks). For `pod_services` and `shader_view` in `all` mode, the control plane reads and parses `/workspace/etc/services.toml` once at gate time, displays every target service's name, command, cwd, and declared `env` entries in the card's scrolling block with no truncation (all declared services, bounded by `podsvc.MaxServices = 16`), binds both the canonical SHA-256 and the sealed raw `services.toml` snapshot into the approval record, verifies the file has not changed before execution, and hands the **verified parsed `podsvc.Config`** directly to the supervisor (`ReloadPodServicesWithConfig` / `PodServiceActionWithConfig`) with **zero second file read** between verification and start. If `/workspace/etc/services.toml` was unreadable or invalid at gate time, the card says so and approving the card refuses execution cleanly rather than running. A one-click **Load Starter Preset** fills example rules covering `rm` recursive/force flag spellings in any order outside single-segment `/tmp` and `/var/tmp` paths (with `rm -rf /tmp/*/*`, `/tmp/*/`, `/var/tmp/*/*`, `/var/tmp/*/` guarded above the single-segment allow rules so symlink traversal never passes), `find *-delete*`, `git push --force`/`-f`/`+refspec`/`--mirror`/`--delete`/`-d`/`--prune`/`:ref` (matched through global flags like `git -C dir`), `git -c`/`--config-env`/`--exec-path`, `doctl ... delete` and its short names `del`, `rm`, `d` (and `dt`/`dm` under `registry`; taken from memory of the doctl source, not checked against the program), `git checkout -- PATHS`/`git checkout TREE PATHS`/`git checkout .`, `git checkout WORD` where WORD can be no branch name (`src/`, `'*.go'`, `/x`, `../x`, `Cargo.lock`), and `git restore PATHS` (they throw away uncommitted work, like `git reset --hard`, which always asks), `terraform destroy` and `apply -destroy`, `kubectl delete`, `gh repo delete`, `dd`, `mkfs` and `mke2fs` — documented as examples, not a security boundary. (Options that run programs, such as `ssh -o`/`-F`, `tar --checkpoint-action`/`--to-command` and `rsync -e`/`--rsh`, need no rule: the option allow-lists below always ask on them. A rule for them would only make every quoted or wildcard command of that program ask. For the same reason `rm`, `git push` and `doctl` commands with a quoted variable ask under the preset: their rules cannot tell what the variable holds. `git checkout NAME` with one name cannot be told from a branch, so it runs even when NAME is a file; `gh api -X DELETE` and other raw API calls are not named by any starter rule.)
  - **Safe-Subset AST Allow-List & Wildcard Semantics (`mvdan.cc/sh/v3/syntax`):** In `rules` mode, the command string is parsed as Bash (bounded at 64 KiB, 4,096 AST nodes, and nesting depth 64) and walked by an explicit AST allow-list switch with a default-opaque fallback — a script is readable **only** if every node, builtin, and construct stays inside the Safe Subset (anything outside asks as **opaque** with a plain-English one-sentence card reason and **Approve & always allow** disabled):
    - *Text that bash and the parser could read differently (`internal/bashgate/source.go`):* a script with a carriage return, another control character, invalid UTF-8, a single backslash at its very end, or an invisible or non-ASCII space character outside quotes asks. So does a backslash at the end of a line anywhere but between two words of one simple command or, after a blank, around `&&`, `||` and `|` or behind `;` (`make && \` newline `make test`, `make \` newline `&& make test`), a here-document whose end marker is not a plain word like `EOF` or `'EOF'`, one whose end marker does not stand alone on a line (the parser also takes `$(x)EOF` for the end, bash reads on) or is missing, a here-document with a line that starts like its end marker and has a closing parenthesis (bash can end the text there), and a here-document inside `$(...)` that shares the line with other commands. Every backquote substitution asks: bash ends one at the first backquote without a backslash, whatever quotes stand around it, so a command can hide there (`$(...)` is readable; a backquote that is plain text, as in `'use `` `foo` ``'`, is fine). `TestDifferentialAgainstBash` and `FuzzDifferentialAgainstBash` run generated scripts in the installed bash with recording stubs and compare; the bash in the Pod image can be another version.
    - *(a) Control flow:* simple commands joined by `;`, newline, `&`, `&&`, `||`, `|`, `|&`, `!`, `if`/`elif`/`else`, `for NAME in WORDS`, `while`/`until`, `{ ...; }`, `( ... )`, and `case` with static patterns. Disallowed (opaque): functions, `coproc`, `select`, C-style arithmetic `for`, `[[ ... ]]`, `(( ... ))`, `let`, `time`.
    - *(b) Redirections:* `>`, `>>`, `<`, `2>`, `2>&1`, `&>`, `&>>`, `<<`, `<<-`, `<<<`, and `>&`/`<&` with one digit or `-` only; a number in front of an operator has one digit too, because bash takes a larger one than 2147483647 for an argument (no named fd variables `{VAR}>`, no process substitution, no dynamic output targets or writes to sensitive control files such as `~/.bashrc`, `/workspace/etc/services.toml`, `/workspace/etc/bootstrap.sh`, or `~/.local/bin`).
    - *(c) Words & wildcards:* static literals, single/double quotes (no `$'...'` or `$"..."`; nor, since bash expands braces before it reads quotes and variables, a lone `$` with something behind it in a word with braces and a comma or two dots: `{$,x}{V@P}` runs what is in `V`, and harmless ones like `rg ^$,{ .`, `echo a$.{b,c}` and `echo {a,b}$.txt` ask too; nor a range between a small and a capital letter, `{a..Z}` or `{A..z..5}`: a backslash and a backquote lie between them, and `b{a..Z..5}'$(m)'\'` runs `m`), plain `$NAME`/`${NAME}`/`$1..$9`/`$@`/`$*` (no `${...}` operators, slices, indirections, or array subscripts), recursive `$(...)` inside the Safe Subset (depth ≤ 2), and unquoted globs (`*`, `?`, `[...]`) or brace expansions in argument position. Dynamic words, unquoted globs, brace expansions, and zero/many-word expansions (`"$@"`, `"$*"`, unquoted expansions) act as wildcards (`TmplStar`/`TmplOptSpace`): an `allow` rule **never** matches a wildcard command (a word like `./*.log`, whose start is fixed, stands for one or more file names of that form, so it cannot turn into an option or reach another folder; a space inside a file name does not count as the space next to a rule's `*`), while an `ask` rule matches conservatively if any expansion could match it — and for `ask` rules only, bundled short options before `--` (such as `-fr` or `-uf`) are also checked unbundled (`-f -r`, `-u -f`), and any command token `--xyz` (at least `--` plus one character, including `--xyz=value`) that is a GNU long-option prefix of a long-option literal in the rule counts as matching (while `allow` rules remain exact-only).
    - *(c2) Other spellings, for `ask` rules only (`internal/bashgate/askform.go`):* for programs with nested subcommands (`gh`, `doctl`, `kubectl`, `terraform`, `aws`, `docker`, `npm`, `systemctl` and others in `multiLevelCLIs`) a rule also matches when any options are left out, wherever they stand, each read both with and without the word after it (`gh repo --yes delete x` matches `ask gh repo delete*`); that can ask once too often, never too little. For `docker` (and `podman`) a rule for one name of a command holds for its other names (`dockerAliases`, from the lines "Aliases:" of docker's help): `ask docker rm *` also matches `docker container rm x` and `docker container remove x`, `docker rmi *` also `docker image rm x`, `docker ps*` also `docker container ls`. An `allow` rule covers only the name it has. A rule sees the redirections as words at the end (`dd > /dev/sda` matches `dd *`). Paths also match with `//`, `/./` and `x/../` cleaned up, and `~`, `$HOME` and `/workspace/home` count as the same. Relative paths are compared as written: `ask cat ~/.ssh/*` does not match `cd ~; cat .ssh/id`.
    - *(c3) `allow` rules (`internal/bashgate/allowrule.go`) are exact:* a rule is written like a command line and has to cover the whole simple command, word by word: `make test` runs `make` with one argument, `git log*` also takes further arguments, quotes keep a word together (`rm -rf '/srv/a b'` does not match `rm -rf /srv/a b`), and wildcards inside quotes are fixed text. Assignments in front, redirections (also `2>/dev/null`) and another path to the program only match when the rule names them (`CI=1 make test > /tmp/log`). A command fed by a here-document or inside a loop over unknown words matches no `allow` rule, nor does any command of a script that sets variables on their own (`X=1; make test`, `export X=1`, `for CONFIG in ...`), because a variable the Pod exports already changes the program's environment; a loop variable in lower case is taken for the script's own. In a pipe each command is judged by itself. **Approve & always allow** stores the command in this notation, with hidden characters as `$'\u202E'`; one-time approvals are bound to a SHA-256 over the exact command text, folder and options.
    - *(d) Assignments:* plain `NAME=word` only (no `+=`, subscripts, or arrays) where `NAME` is not in the prefix-aware execution-affecting deny set of `internal/bashgate/env.go`: names and families that point a program at another program, settings file, plugin folder, server or log file. It covers the shell (`PATH`, `HOME`, `IFS`, `BASH_*`, ...), the C library and loader (`LD_*`, `GLIBC_TUNABLES`, `MALLOC_*`, ...), pagers, editors and browsers, `make` and compilers (`MAKEFLAGS`, `CC`, `CFLAGS`, ...), language runtimes and package managers (`PYTHON*`, `PIP_*`, `NODE_*`, `NPM_*` with `npm_config_*`, `JAVA_*`, `_JAVA_OPTIONS`, `MAVEN_*`, `GRADLE_*`, ...), VCS, transport and cloud programs (`GIT_*`, `GH_*`, `SSH_*`, `RSYNC_*`, `CURL_*`, `WGET*`, `SSL*`, `TF_*`, `KUBE*`, `AWS_*`, `DOCKER_*`, ...), databases and backup programs, and any name ending in `_ASKPASS`, `_PAGER`, `_EDITOR`, `_RSH` or `_PROXY` (proxies and `npm_config_*` in lower case too). `LC_*`, `LANG`, `TERM` and other lower-case names stay plain).
    - *(e) Command names:* static literal `argv[0]` only (never dynamic, globbed, or brace-expanded). A shell keyword in that place (`!`, `time`, `[[`, `if`, `do`, ...), quoted or not, always asks: bash prints the body of `$(...)` with the redirections last and reads it again when it runs, so `$(<f ! rm x)` runs `rm`, while `!` is an ordinary word at first sight. Other names of programs the gate treats specially (`hub`, `slogin`, `wget2`, `rsync-ssl`, and GNU names such as `gtar`, `gcp`, `grm`, `genv`) are read as the usual ones, for `ask` rules too; so are names with a target, a version or a variant (`aarch64-linux-gnu-ar`, `x86_64-w64-mingw32-strip`, `llvm-objcopy`, `gcc-ar-14`, `bzip2-1.0.8`, `vim.nox`, `sh.distrib`, `python-dbg`; `otherSpellings`), but not `python3-config` or `tar.sh`, which only begin like one. `unlink` is read as `rm`, `shred` and `rimraf` as `rm -r`, so the starter rules ask for the last two.
    - *(f) Builtins:* only `cd`, `echo`, `pwd`, `true`, `false`, `:`, `exit`/`return` (static decimal or no operand), `test`/`[` (static string/file operators only; no `-v`, `-R`, `-eq`..`-ge`, unquoted expansions, `$@`, or globs), `printf` (first argument static and not starting with `-`), and `export NAME` / `export NAME=word` (no options, unquoted `DeclClause` only, non-exec-env name). Every other builtin from the sandbox image's `compgen -b` table (`declare`, `typeset`, `local`, `readonly`, `let`, `eval`, `source`, `.`, `exec`, `builtin`, `command`, `read`, `mapfile`, `readarray`, `unset`, `trap`, `alias`, `enable`, `set`, `shopt`, `hash`, etc.) asks for approval.
    - *(g) Unread exec programs:* shells (`sh`, `bash`, `dash`, `zsh`, `ksh`, `ash`, `csh`, `tcsh`, `fish`, `mksh`, `rbash`), exec wrappers (`env`, `sudo`, `doas`, `su`, `runuser`, `xargs`, `parallel`, `nohup`, `time`, `nice`, `ionice`, `timeout`, `stdbuf`, `setsid`, `script`, `strace`, `ltrace`, `flock`, `taskset`, `prlimit`, `setarch`, `watch`, `chrt`, `unshare`, `nsenter`, `chroot`, `busybox`, `toybox`, `coreutils`, `setpriv`, `runcon`, `capsh`, `sg`, `gosu`, `su-exec`, `pkexec`, `run0`, `systemd-run`, `start-stop-daemon`, `choom`, `uclampset`, `coresched`, `numactl`, `pipesz`, `ssh-agent`, `tini`, `dumb-init`, `catatonit`, `fakeroot`, `fakechroot`, `proot`, `dbus-run-session`, `dbus-launch`, `bwrap`, `ld.so`, `run-parts`, `fstab-decode`, `systemd-cat`, and the other names of `setarch` such as `linux32`, `uname26` and `x86_64`), `awk`/`gawk`/`mawk`/`nawk`, and `deno` always ask (zero unwrapping). Programs of everyday work that start another one ask in every form too, because each reads the words behind it in its own way: `npx`, `uvx`, `bunx`, `corepack`, `nyc`, `xvfb-run`, `gdb` and others (`alwaysOpaqueLists` in `internal/bashgate/programs.go`). Where only some subcommands start a program, those ask, and behind an option any word counts as the subcommand: `uv run`, `uv tool run`, `mise exec`, `poetry run`, `bundle exec`, `direnv exec` and others (`startingSubcommands`). `npm`, `pnpm` and `yarn` complete the beginning of a command's name or start what they do not know, so their command is read to its end: the subcommand must be on a list (`commandTables`), and so must every option, wherever it stands, because some name a program (`npm run build --script-shell=./x`, `npm install --git=./x`). Behind `--` every word that begins with `-` asks, also a harmless one (`npm test -- --watch`): `npm restart -- --script-shell=./x` hands it to a second npm, which reads it as its own option. A word that could be an option asks, in front of `--` and behind it (`npm install "$PKG"`), and so does `true`, `false` or `null` behind an option, which npm can take for its value. `npm run env CMD`, also with `--` in front of `env`, and `npm run $X` ask. `yarn X`, `yarn run X`, `pnpm X` and `pnpm run X` find programs in `node_modules/.bin` as well as scripts, so there X must be a usual script name (`harmlessScripts`: `test`, `start`, `stop`, `restart`, `build`, `dev`, `lint`); `npm run X` finds only scripts and takes any name. An `allow` rule does not change any of that, but for an option behind `--` in a command that is otherwise on the list: there one for exactly that command counts (rule *(j″)*). Code interpreters, with or without a version in the name (`perl5.40.1`, `python3.13`): (`python*`, `node`, `nodejs`, `js`, `bun`, `perl`, `ruby`, `php`, `lua*`) allow only `INTERP FILE [args]` (static non-flag file, no stdin pipe/redirect) or 2-word `--version`/`-V`/`--help`. `find` with `-exec`/`-execdir`/`-ok`/`-okdir`/`-fprint*`/`-fls` always asks.
    - *(h) Positive option allow-lists for shape-checked programs:* `sed`/`gsed` (static args only; options in `{-n,-E,-r,-e}`; anchored line-address `Np`/`N,Mp`/`N,$p`/`$p`/`Nd`/`N,Md`/`Nq` or `s<D>LHS<D>RHS<D>FLAGS` with delimiter in `/|,#@:` and flags in `g/i/I/p/digits`); `find` (static read-only predicates plus `-delete` via preset); archive/transport programs `tar`, `rsync`, `ssh`, `scp`, `sftp`, `curl`, `wget` (tables in `internal/bashgate/options.go`). **Scope of the tables:** they hold only the forms bots use every day (`TestR6_Everyday52Commands`) plus options that merely select what is read or printed; every entry carries a one-line justification in the source, enforced by `TestEveryAllowedOptionIsJustified`, and anything else asks — more asking is accepted, a wrong silent run is not. Rules for reading a command line:
      - Options match an exact full spelling (abbreviations ask) in one of three arity classes: no value, required value, optional `=`/attached value. `TestOptionArityMatchesRealBinaries` probes every entry against the installed program and `TestArityProbeDetectsWrongTables` proves that the probe notices a wrong entry for each program. As a second defence a separate option value that itself starts with `-` asks (`git commit -m "- fix"`; `--message="- fix"` is readable).
      - All words up to `--` are checked, also after operands; `ssh` is checked up to the remote command and every word before that must be static.
      - A word that can turn into several words (unquoted `$VAR`, braces, `$@`/`$*`) asks. A double-quoted expansion is readable as an option's value, or as an operand that starts with fixed text other than `-` (`"HEAD~$N"`, `"https://$HOST/x"`). A bare `"$VAR"` operand asks.
      - An unquoted wildcard operand with a fixed start (`./*.go`, `dir/*`) is readable. One that **starts** with `*` or `?` could match a file named like an option, so it is readable only when it stands alone: every other command in the script is a static `cd`, nothing is redirected to or from a file, and it is not inside a loop. A leading `[...]` always asks.
      - `sftp` with piped or redirected input asks, because a batch line starting with `!` runs a local command. Input given to a statement also counts for the command substitutions inside it (`{ X=$(python3 /dev/stdin); } <<< CODE`).
      - A value glued to a short option needs a fixed first character (`-m"fix: $X"`): in `-f"$X"` an empty `$X` leaves a bare `-f` that takes the next word, even `--`, as its value. `-f "$X"` and `--file="$X"` keep an empty value in place (`TestEmptyValuesKeepTheirPlace`) and are readable.
      - `--` normally makes the words after it plain operands. It does not for programs that hand operands on: `git pull` runs `git fetch OPERANDS` without the `--`, and `rsync`, `scp` and `sftp` start `ssh` with the host. For `git pull`, `push`, `fetch`, `clone`, `ls-remote`, `remote show`, `remote get-url`, and for `rsync`, `scp`, `sftp` and the host and first command word of `ssh`, an operand that starts with `-` or could do so asks on both sides of `--`. The first operand of those `git` commands must not name a transport helper (`ext::`, `fd::`, any `NAME::` or unknown `SCHEME://`).
      - A reason for a command the gate cannot read ends with the only two ways on: approve it once, or have it written differently. No rule can allow it.
      - Every reason is a `cardtext.Text` (`internal/bashgate/cardtext`). It is made from a sentence written in the source code, and what comes from the command goes in as a separate part, which is always put in double quotes, on one line, with control characters, direction marks and invisible characters written out (`\u{202E}`) and at most 80 characters long (300 for a rule or a parser message). Only names from the gate's own lists stand without quotes. In that line, characters that look like a double quote (`”`, `″`, the second of two apostrophes) and combining marks at the start of a word are written out too. For the web the same reason also travels in pieces (`reason_parts`: a list of `{text, command}`), so the card and the rules test box show each piece of the command in a box of its own, in monospace, without looking for quotes (there a quote stands as typed, and a backslash is doubled, so that a typed `\n` is not taken for a line break); a stored approval without pieces is shown in one box as a whole. The compiler accepts nothing but a constant as the sentence, so a command cannot put a sentence of its own on the card. When a rule matched the program a command is read as, the reason says so (`The gate reads shred as rm -r`).
      - Card reasons say what to write instead (`write ./ in front of it or put it after --`); the `--` is left out for programs that ask as writing programs in any case (`tar`, `wget`), and `--` is suggested only where it does not change the meaning (not for `git checkout`, `switch`, `diff`, `log`, `show`).
    - *(i) Global-flag CLIs & `git` per-subcommand option allow-lists:* `git`, `kubectl`, `terraform`, and `doctl` require every pre-subcommand token to be static and in an explicit per-program table (anything else asks): `git` `-C DIR`, `-P`/`--no-pager`; `kubectl` `-n`/`--namespace`, `--context`, `--cluster`; `terraform` `-chdir=DIR`; `doctl` `--context`, `-o`/`--output`. Options that load a config file, change the server or carry credentials ask. For `git`, the readable subcommands are `status`, `diff`, `log` (including `-<digits>`), `show`, `add`, `commit`, `push`, `pull`, `checkout`, `restore` (`--staged`, `--worktree`, `--source`), `switch`, `fetch`, `clone`, `rev-parse`, `ls-files`, `ls-remote`, `describe`, `blame`, `grep`, plus these forms: `branch` and `tag` for listing only (a name needs `--list`/`-l`), `config` only as `[--global|--local|--system] --get NAME`, `--get-all NAME` or `--list` with the options first (git reads options after the name as values, so `git config NAME --get` writes), `stash` (bare, `push`, `pop`, `list`, `show`), `remote` (bare, `-v`, `get-url`, `show`) and `worktree list`. Subcommands with action words have a separate option table per action, because a letter can change its meaning between them (`-m` in `stash push` and `stash list`). `submodule`, every other subcommand or action (`merge`, `rebase`, `reset`, `rm`, `clean`, ...), user aliases, and `--help` after a subcommand ask. `push` keeps `--force`, `--delete`, `--mirror` and `--prune` readable so that the owner's rules, such as the starter preset, decide on them.
    - *(j) Run-after-anything:* if a script executes more than one command (including nested `$(...)`, pipelines, and redirection-only statements), any command whose `argv[0]` contains `/` or invokes an interpreter with a script file asks unless every other command in the script is `cd` with a static argument.
    - *(j′) Which programs the gate knows:* `internal/bashgate/testdata/programs.tsv` lists every program on the `PATH` of the sandbox image with a reviewed class: *plain* (runs, if no rule asks), *writer* (rule *(k)*), *starter* and *asks* (ask in every form: programs that start another one, shells, editors, system administration), *interpreter* (only `INTERPRETER FILE`) and *tabled* (read word by word). A test holds the gate's own lists (`programs.go`, `controlpath.go`, `options.go`) against it, a second one holds the names read from the image (`testdata/image-programs.txt`, or the file that `RATCHET_PROGRAM_LISTING` names) against the inventory, and a third one fails after any change to `deploy/sandbox/Dockerfile` but to comments, until somebody has looked whether it brings new programs and written down the new hash. The names come from two images: an arm64 one older than the Dockerfile, and an amd64 one built from it on 2026-12-24; those that only the second has are marked `amd64`. Only files count: `/usr/bin/X11` is a link to the folder itself. **Stated limit:** a program that is in neither, because the owner or a bot installed it later, is an ordinary one: it runs unless a rule names it, also when it writes files or starts others. So do the plain ones with a remark in the inventory (`make` with `--eval`, `gcc` with `-wrapper`, `pip`), which do so with some options.
    - *(j″) Programs that only read in most forms (`internal/bashgate/forms.go`):* the form that starts a program or writes is named, everything else runs.
      - *Which rule helps:* these forms ask like a writing program (rule *(k)*): only an `allow` rule for exactly that command, without wildcards, lets one run, and only when the command is the whole call and all of it is fixed text. No rule can allow a command that names the program to start as its next words (`npx`, `uv run`, `mise exec` and `edit`, `podman unshare`, `env`, `xargs`, `sh -c`), nor `sqlite3` with its commands on standard input.
      - *Ask in this form, because it starts a program:* `fd`/`fdfind` with `-x`, `-X`, `--exec`, `--exec-batch`; `rg` with `--pre`, `--pre-glob`, `--hostname-bin`; `gh extension`, `gh alias` and `gh config set`; `npm`, `pnpm` and `yarn` with an option behind `--` (`npm test -- --watch=false`; the script can be a program that starts another); `cargo` with `--config` anywhere in front of a `--`.
      - *Ask unless the subcommand is on a list* (`subcommandTables`): `docker` and `podman` run for the subcommands that show something or manage what is there (`ps`, `logs`, `inspect`, `pull`, `stop`, `restart`, `rm`, `network create`, ...; with options from one short list for all of them, `containerOptions`, and for `docker` a few of one subcommand only: `history -H`, `images --tree`, `inspect --pretty` of a service, node or config, `service logs --no-task-ids`), and `openssl` for those that only read. Everything else asks: `docker run`, `start` (with `-i` it hands its input to the program in the container), `exec`, `cp`, `build`, `compose`, `load`, `context create`, `podman push`, `machine ssh` and `generate`, `openssl cms`, `srp`, `rehash`, `ca` and `openssl` alone, and any subcommand that is new. So does an option in front of the subcommand (for `docker` and `podman` also one behind it that is not on that list, because `podman` takes its global options there too: `podman ps --runtime ./x`, `podman info --out f`, and `docker top c -ef`) other than `--log-level`, `--debug`, `--version` and `--help` (`podman --runtime ./x ps`). `docker -c NAME ps` asks like `docker -H`, since a context can be another host; so does a script that sets `DOCKER_HOST`, `DOCKER_CONTEXT` or another `DOCKER_*` variable, and `docker context use`. The same two in the Env of the Pod or the bot are the owner's choice of a host, and change nothing. `docker container`, `image`, `network` and `volume remove` are other names of `rm` and are judged like it; an `ask` rule for `docker volume rm` or `docker volume ls` also covers `remove` and `list`. All of `compose` asks, also `ls`, `ps` and `config`: it reads files of the project, which can name others. Of `buildx` only `ls`, `du` and `version` run, without `--builder`, which chooses another place to build. The `docker` table was held against the help of docker 29.10.2 in the amd64 image; that image has no `podman`, so the `podman` table is not checked against a real one.
      - *`less` runs only with option words that are on a list* (`lessWords`; the same for `pager`, `zless`, `bzless`, `xzless`, `lzless`, `lz4less`, `zstless` and `zstdless`): bundles of the letters that only choose what is shown (`-R`, `-NS`), `-b`, `-h`, `-j`, `-x`, `-y` and `-z` with a number in the same word, a few long names spelt out in lower case (`--no-init`), a place in the file (`+G`, `+20`), `-` and `--`. `less` takes long names in capitals and shortened, and reads several options out of one word (`'-N --Lesskey-src=f'`), and some start a program without a terminal, so every other word that begins with `-` or `+` asks, also behind the file name.
      - *Ask unless they are on a list of reading forms:* `ip` (runs for `show`, `list`, `ip route get` and a bare object), and `sqlite3`, which runs only as `sqlite3 [OPTIONS] DBFILE [SQL]`, all of it fixed text. The options are a short list of those without a value (`-csv`, `-header`, `-json`, `-readonly`, `-safe`, ..., with one dash or two); every other word that begins with `-` asks, so also `-cmd`, `-init`, `-separator` and `--`. The SQL is one word, with no dot-command (`.tables` asks as well as `.shell`: too many of them can start a program or write a file), no backslash, and no `attach`, `vacuum`, `readfile`, `writefile`, `zipfile`, `fts3_tokenizer`, `edit` or `load_extension`. `sqlite3` 3.54 runs a file whose name ends in `.sql` or `.txt` as a script, given as the database or as the SQL, so such a database (also `.ddl`, `.dump`, `.psql`, `.sh`) and SQL that looks like a file name (`x.y`) ask. Without SQL among its words it reads commands from its input, so a pipe or a file there asks. SQL that changes the database itself runs.
      - *Ask in this form, because it writes:* `ffmpeg` and `ffprobe` always; `apt` and `apt-get` with anything but a read-only subcommand (`list`, `show`, ...) and its harmless options; `openssl` with an option that begins with `-out`, `-keyout`, `-config`, `-engine` or another one that names an output file, a settings file or code, with `-new`, `-x509` or `-CA` (they can write a key or count up a serial number); `tree -o`/`-R`, `file -C`, `inotifywait -o`, `ab -e`/`-g`, `ss -D`/`-K`, `gprof -s`, `journalctl --cursor-file`, `--rotate` and `--vacuum-*`, `setterm --dump`, `eslint --fix`/`-o`, `yq -i`/`-s`/`--split-exp-file`, `xxd IN OUT` (and `xxd` with a variable, a wildcard or an option that `checkXXD` does not list), `gh repo clone`, `gh release download`, `gh run download`, `gh gist clone`, `kubectl kustomize -o`, `kubectl cluster-info dump --output-directory`, `kubectl --profile`.
      - Every beginning of a listed long option counts as that option, down to one letter (`inotifywait --o`), whether the program takes shortened options or not.
      - *A word that can become several asks, and no rule can allow it* (`manyWords`; for the programs of this rule whose forms are named, and for all of `kubectl`, `cargo`, `docker` and `podman`): braces at the start of a word or behind a `-` (`fd a {--exec,touch}`), and a variable, `"$@"` or a substitution outside of double quotes (`rg $PATTERN src`, `kubectl logs $POD`, `rg x $(git ls-files)`), also behind `--`. A wildcard at the start of a word or behind a `-` asks as well when it is `[` or `?` or the word begins with `-` (`fd a [-]-exec`, `rg -g*.go x`), because it can find a file with the name of an option. Behind `\{`, `\[` or `\?` at the start neither is possible (`fd \{a,b}`, `rg x \[a]*` run), and a word with braces but without a comma or `..` stays as it is (`docker ps --format {{.Names}}` and `--format={{.ID}}` run; `{{.Names}},{{.ID}}` asks, since the gate does not look whether the comma is inside). A brace in a word with a wildcard changes nothing about the wildcard: `fd [-{]-exec` asks. Braces and wildcards behind other fixed text only make names, so `rg x src/{a,b}` and `rg x src/?.go` run. The other programs with a table read their words by rules of their own: `sqlite3`, `ip`, `apt`, `npm`, `curl`, `sort`, `git` and others ask for words like these wherever one could be an option; `gh` asks only in the place of the subcommand, so `gh pr view $N` runs.
      - **Stated limit:** a word in double quotes stays one word and is not looked at: `rg "$PATTERN" src` and `less "$FILE"` run, although the variable could hold a whole option in one word, such as `--pre=./p`. Whoever writes the command can rule that out by putting the pattern behind `-e` and file names behind `--` (`rg -e "$PATTERN" -- "$FILE"`). In the same way a word that begins with `*` runs (`rg foo *`), although it can find a file that somebody named like an option (`--pre=./p`); `./*` rules that out.
    - *(k) Settings files and program folders (`internal/bashgate/controlpath.go`):* **this rule is a guard rail, not a boundary.** In rules mode the gate asks for the direct ways of writing a program's settings, or replacing a program, and then running it in the same call. What a redirection writes in one call and a later call runs is not covered. For a hard boundary use mode `all`.
      - *Writing programs ask, always.* The rule goes by the name of the program, not by where it writes: the gate does not read destinations, and the card says so. Only an `allow` rule for exactly that command, without wildcards, lets it run unasked, and only when the command is the whole call (a `cd` in front would change what it does). `allow cp *` and `allow *` do not cover it, on any kind of wake; the card offers the exact rule, and the rules editor marks an `allow` rule with a wildcard that matches such commands, or such forms of a command (`fd *`: `Does not apply to every form of fd`; a rule that matches only such forms, `fd -x *` or `apt-get install *`, has the same note as `cp *`; a rule cut off inside the program's name or in front of the subcommand, `ru*`, `aarch64-*`, `cp.r*` or `git s*`, names no program and is said to cover every command that begins like that), (by the program name and subcommand in front of the first wildcard; `writerRuleNote` in `web/bash-approval.js`, compared with the gate by a test). It does not name the call's folder, so a rule with relative paths holds in every folder.
        - *`curl` is the exception:* a `curl` that only prints is not a writing program when it is alone. It asks when it has an option that writes a file (`-o`, `-O`, `-D`, `-c`, `--trace`, ...; all but `-o` are missing in its option table anyway; `-o -` and `-o /dev/null` do not count, also as `-oX`, `--output X`, `--output=/dev/null` or behind other letters, `-so /dev/null`), an option that is not in its table, or a word in front of `--` that is not fixed text and could be an option (`curl "$URL"`, `curl https://h/$ID`, `curl https://h/{a,b}`). A word that begins with a fixed character other than `-` cannot be one when it has only wildcards and double-quoted variables behind it (`"https://h/$ID"`, `https://h/x?a=1`), nor can the separate, double-quoted value of an option (`-H "Authorization: Bearer $TOKEN"`); both run. Behind `--` curl takes every word for an address, so `curl -- "$URL"` runs. The format of `-w` must be fixed text, not begin with `@` (a file) and not have `output{` in it (`%output{FILE}` writes one); `curl -s -o /dev/null -w '%{http_code}' URL` runs. `TestCurlFormsAgainstTheRealProgram` runs what is allowed and looks for new files. `curl U > f` is a redirection, see below.
      - *Next to a program with an option table no rule helps:* a call asks when it runs a program that can write files (every `curl` counts here) and, anywhere else in the same call, a program that has an option table. Order and nesting do not matter: before or behind, in a list, a pipe, the background, a loop, a subshell or a substitution. The arguments are not looked at, so `tar -t`, `unzip -l`, `patch --dry-run` and `curl` without `-o` count too. Reading them was tried and given up: these programs have too many ways to name a destination.
        - *Can write files:* `cp`, `mv`, `ln`, `install`, `tee`, `dd`, `truncate`, `patch`, `curl`, `wget`, `scp`, `rsync`, `sftp`, `tar`, `unzip`, `git clone`, `git init`, `git worktree`, `git submodule`, `go install`, `cargo install`, `kubectl cp`; `rename`, `rename.ul`, `link`, `fallocate`, `savelog`, `rcp`, `rclone`, `gio`, `wcurl`; archives `bsdtar`, `cpio`, `pax`, `ar`, `zip`, `7z`, `7za`, `7zr`, `7zz`, `p7zip`, `unrar`, `ptar`, `gpgtar`, `dpkg`, `dpkg-deb`; `gzip`, `bzip2`, `xz`, `lzma`, `zstd`, `lz4`, `pigz` and their `un` forms, `uncompress`, `zstdmt`, `zstdcat`, `pzstd`, `lz4c`, `lz4cat`, `gzexe`, `bzexe`; `split`, `csplit`; and the less common ones of the sandbox image, such as `objcopy`, `strip`, `ssh-keygen`, `htpasswd` and `tic`. `sort`, `uniq`, `shuf` and `iconv` count only when they can write a file: with `-o`/`--output`, as `uniq IN OUT`, with an option outside of a small table (`outputOptionTables`; so also `sort -T DIR` and `sort --compress-program`), or with a word that is not fixed text. So `git log | sort -u` runs, and `sort $FILES` asks. For `go` and `cargo` with an option in front of the subcommand, `install` counts anywhere among the words, and so does any word that is not fixed text (`go -C "$D" test` asks, `go test $FLAGS` does not). `kubectl` counts only with the subcommand `cp` and the forms named in *(j″)* (`kubectl logs "$POD"` runs); anything in front of the subcommand that is not fixed text or not on its list asks by rule *(i)*.
        - *Have an option table:* `git`, `kubectl`, `terraform`, `doctl`, `tar`, `rsync`, `ssh`, `scp`, `sftp`, `curl`, `wget`. A second run of the same program counts (`curl -o ~/.curlrc U; curl V`), and so does the next pass of a loop (`until curl -s U; do sleep 1; done` asks). One run outside of a loop does not count against itself.
        - *The list is a guard rail* and leaves out: programs with an output option that is not named in *(j″)* (`xxd -r`), builders (`go build -o`, `gcc -o`), SQL that changes a database, what package managers install (`npm install -g`, `mise install`, `uv add`), and the subcommands of `terraform` and `doctl` that write settings (`terraform apply`, `doctl kubernetes cluster kubeconfig save`).
        - *Commands that change the settings of later ones* (`settingsCommands`) count as writing, so alone they ask unless an exact rule covers the call: `pip config set`, `go env -w` and `-u`; `mise set`, `unset`, `trust`, `link`, `global`, `local`, `generate`, `vars`, `settings set`, `config set`, `alias set`, `plugins install`, `tasks add` and the like; `composer config`, `poetry config`, `pdm config` and `bundle config` with a value; `poetry self add`, `pdm plugin add`, `bundle plugin install`, `helm plugin install`; `direnv allow` and `edit`, `rustup default`, `override set` and `toolchain link`, `asdf set` and `plugin add`, `gh auth setup-git` and `login`, `aws configure`, `kubectl config set*` and `use-context`, `gem sources --add`, `crontab FILE`; also the editors of files `ed` and `sponge`. The names are taken as the program takes them: in any case, shortened (`composer conf`, `bundle plug i`), behind `+nightly` or behind options with a value (`kubectl config --user view set-context x`). An option that is not in the program's table asks.
          - *`mise use` and `mise unuse` run while they only name tools* (`mise use -g node@22`): the system prompt tells every bot to install tools this way, and `mise install` or `npm install -g`, which run the same code, do not ask. With anything more they ask: `--path`, `--env` and `--override` (another file), `--postinstall`, `--tool-option` and `node[...]` (can hold a command), `node@path:DIR` (runs what is in that folder), and any word that is not fixed text. Short options can stand in one word (`-gy`, `-j4`), and a `--help` behind known options is no more than help.
          - *Stated limit:* `mise -y` (`--yes`) in front of or behind any subcommand (`mise -y ls`, `mise install -y`) also trusts the `mise.toml` of the folder, as `mise trust` does, and runs without asking.
          - *Forms that only show run:* `pip config list`, `mise settings`, `mise trust --show`, `kubectl config --context x view`, `rustup default` without a name, `crontab -l`, and `--help` directly behind the subcommand.
          - `npm config`, `pnpm config`, `yarn config` and every writing form of `git config` ask by rules *(g)* and *(i)* already, and no rule can allow those. Not on the list: `git pull` and `git stash pop` (they bring back files of the project, whatever these are), `touch` (makes only empty files), `xxd -r`, `terraform login`. The rules editor marks a wildcard rule for these commands: `mise use *` with `Does not apply to every form of mise use`, and one that covers nothing else (`direnv allow *`, `pip config set a *`) like `cp *` (`SETTINGS_COMMANDS`).
      - *Redirections* have one fixed path (a variable, wildcard or brace in it asks by rule *(b)*), and that path is judged:
        - *Always asks:* a file in a folder on the Pod's `PATH`, by default `model.PodPathDirs` (`~/.local/share/mise/shims`, `~/.local/bin`, `~/go/bin`, `~/.cargo/bin`, `/usr/local/{sbin,bin}`, `/usr/{sbin,bin}`, `/sbin`, `/bin`); in `.git/` or a bare `*.git/` at any depth; a file named after a git hook in a `hooks/` folder; `.gitmodules`, `.gitattributes`, `.gitconfig`, `.ssh/*`, `.curlrc`, `.wgetrc`, `.netrc`, `.kube/*`, `.docker/*`, `.dockercfg`, `.cargo/config*`, `gh/extensions/*`, `.terraformrc`, `.terraform.d`, `.popt`, `.lesskey`, `.sqliterc`, `.config/{git,gh,curl,wget,rsync,doctl,kube,lesskey,popt,sqlite3,containers,pnpm}*`, their counterparts in `/etc`, the plugin folders of `docker`, the shell start-up files, `/etc/ld.so*` and `/workspace/etc`. Also, in any folder, the files with a fixed name that hold or name code. The line is: a file that another command loads as a side effect asks (`npm install` runs the scripts of `package.json`, `eslint` its settings, every `python3` start imports `usercustomize`); the work itself, such as a `Makefile`, a test or a source file, does not. These are `package.json` (`.json5`, `.yaml`), `.npmrc`, `npmrc`, `.yarnrc`, `.yarnrc.yml`, `.yarn/`, `.pnpmfile.*`, `pnpm-workspace.yaml`, `bunfig.toml`, `.pnp.*`, `binding.gyp`, `composer.json`, `.composer/`; `.eslintrc*`, `eslint.config.*`, `webpack.config.*`, `.webpack/`, `.babelrc*`, `babel.config.*`; `pip.conf`, `.pip/`, and what `pip install .` builds from (`pyproject.toml`, `setup.cfg`, `setup.py`, `.pydistutils.cfg`), `uv.toml`, `poetry.toml`; `usercustomize`, `sitecustomize` and `*.pth` in `site-packages` or `dist-packages`; `mise.toml`, `.mise.toml`, `mise.*.toml`, `.mise/`, `mise/config*`, `.tool-versions`, `rust-toolchain*`, `.rustup/`, `.envrc`, `.direnvrc`, and `.config/{go,pip,uv,yarn,mise,direnv,pypoetry,composer}`. (`setup.py` is code and not settings, but `pip install .` runs it as a side effect too.) What the owner names in the Env of the Pod or the bot counts too (one table, `ownerSettings`): the files of `BASH_ENV`, `ENV`, `PYTHONSTARTUP`, `PIP_CONFIG_FILE`, `UV_CONFIG_FILE`, `NPM_CONFIG_USERCONFIG`, `NPM_CONFIG_GLOBALCONFIG`, `GOENV`, `GIT_CONFIG_GLOBAL`, `GIT_CONFIG_SYSTEM`, `WGETRC`, `SYSTEM_WGETRC`, `RIPGREP_CONFIG_PATH`, `LESSKEY`, `LESSKEYIN`, `LESSKEY_SYSTEM`, `LESSKEYIN_SYSTEM`, `TF_CLI_CONFIG_FILE`, `TERRAFORM_CONFIG`, `OPENSSL_CONF`, `MISE_GLOBAL_CONFIG_FILE`, `MISE_SYSTEM_CONFIG_FILE`, `MISE_ENV_FILE`, `MISE_DEFAULT_CONFIG_FILENAME`, `MISE_DEFAULT_TOOL_VERSIONS_FILENAME`, `KUBECONFIG`, `MISE_OVERRIDE_CONFIG_FILENAMES`, `MISE_OVERRIDE_TOOL_VERSIONS_FILENAMES`, everything in the folders of `DOCKER_CONFIG`, `CARGO_HOME`, `RUSTUP_HOME`, `GH_CONFIG_DIR`, `COMPOSER_HOME`, `POETRY_CONFIG_DIR`, `DIRENV_CONFIG`, `GNUPGHOME`, `GIT_EXEC_PATH`, `GIT_TEMPLATE_DIR`, the names above in `XDG_CONFIG_HOME` as in `~/.config`, and in the folders of `PYTHONPATH` a module with the name of one that comes with Python (`json.py` or `_colorize.py`, which Python programs would load; not `app.py`), and every path in the text of `GIT_SSH`, `GIT_SSH_COMMAND`, `RUSTC_WRAPPER`, `RUSTC_WORKSPACE_WRAPPER`, `NODE_OPTIONS` (`--require ./x`) and `LD_PRELOAD`. A relative value counts in every folder. So does one that goes through `/proc/self/cwd` (also `/proc/<pid>/cwd` and `/proc/thread-self/cwd`, and after a `..`), and `/proc/self/root/a` is `/a` (`throughProc`); a redirection and a `cd`, also one with options or `--`, are read so too (`echo x > /proc/self/root/usr/local/bin/git`), if they are fixed text. A `..` in a path below `/proc` or `/dev` is not followed, because many names there are links to folders: a redirection to such a path asks (`> /dev/fd/../root/a`; in a relative path only for a `..` behind the name in `/proc` or `/dev`), so does a relative one after a `cd` to one (also in two steps, `cd /proc/self/root; cd ..`: the folder counts as it is written, for `cd`, and as what it leads to, for `cd -P`), and in `GIT_SSH_COMMAND` it counts like a wildcard (`leavesLink`; in the other variables such a path is read as text). A redirection to a file in a folder that is open as a descriptor asks too (`exec 3< /usr/local/bin; echo x > /dev/fd/3/git`). A name without a slash counts in the options of `GIT_SSH_COMMAND` (`ssh -F cfg`, `-vFcfg` or `-o "ControlPath =cfg"`, a file in the folder git runs in; the words are read as a shell reads them, also in `sh -c "…"` in one another) and not in the others: `GIT_SSH=wrap.sh` and `RUSTC_WRAPPER=sccache` are looked up on `PATH` (so are the programs that `ProxyCommand=`, `LocalCommand=` and `KnownHostsCommand=` name in `GIT_SSH_COMMAND`: `ssh -o ProxyCommand=nc` counts no file, `ProxyCommand=./wrap` does), `-r hook` in `NODE_OPTIONS` is a package, a library in `LD_PRELOAD` comes from the system's folders. *While the `GIT_SSH_COMMAND` of the Pod or the bot names a file through a wildcard, a variable, a `%` token or a `..` below `/proc` or `/dev`* (`ssh -F conf*`, `-F "$CONF"`, `-i ~/.ssh/id_%h`; `$HOME`, `$PWD` and `~` are known), also in an assignment in front (`LD_PRELOAD=$LIB ssh`, `SSH_AUTH_SOCK=$S ssh`), *or has any variable or substitution outside of double quotes* (`ssh -p $PORT`, `ssh $OPTS`: the value `22 -oProxyCommand=./x` adds an option), *or runs a command in `$(…)`, `<(…)` or backquotes*, in quotes or not, any file could be the one, so every write that the gate sees asks, and no rule can allow it: each redirection to a file (not `/dev/null`), each `write_file` and `edit_file`, and each command that rule *(k)* counts as one that writes, `touch` too (`readSSHCommand`). Braces with a comma or `..`, `$'…'`, an option for a file with nothing behind it (it takes the host), a variable in the text of a command in quotes (`ProxyCommand="ssh -l $USER jump"`), a value that sets `HOME` or `PWD` itself and then uses it, and more than 8 commands in quotes in one another count as well. What names no file and stays one word does not: `-p "$PORT"`, `-W %h:%p`, `ProxyCommand=nc %h %p` (`%h` behind `nc`, `ssh` and the other programs that only connect is the host), and the `"$@"` of `sh -c '… "$@"'`. *A command that sets a variable which the `GIT_SSH_COMMAND` reads*, in quotes or not, asks, and no rule can allow it: `PORT=1 git fetch`, `export PORT=1`, `for PORT in …`, `make PORT=1`, `just --set PORT 1`, `make` or `just` with a word that is not fixed (`make -j$N`), and `cd` when it reads `$OLDPWD` (`steersSSH`). A command in `$(…)` can read any variable (`$(perl -e 'print $ENV{PORT}')`), so with one every command that sets a variable asks, and `cd` when the value names `OLDPWD` or something that lists all variables, such as `env`. (That a script in `$(./port)` reads `OLDPWD` is not seen, nor what a script reads that the owner names in the place of `ssh`.) A name that the value has counts among the words of every program (`cross-env PORT=1 …`, `cmake -DPORT=1`, `--env=A=1,PORT=1`); any other name then only among those of `make` and `just`, not in `go test -run=X`. Words that only mention a name do not count: those of `echo`, `printf`, `grep`, `rg` and `git grep`, and the values of `git log -S`/`-G` and `git commit -m`, if the program is a name alone or in a folder of `model.PodPathDirs` (`./rg PORT=1` asks). `gcc -DPORT=1`, `curl 'https://h/?a=1,PORT=2'` and `go build -ldflags "-X main.PORT=1"` ask, though they set nothing in the environment either: the gate does not know the options of every program. `env`, `declare`, `read`, `printf -v`, `mapfile`, `getopts`, `unset`, `source` and nested shells ask anyway, as does setting `HOME` or `PWD`; so these two do not count as read, and `make -j$(nproc)` runs in a Pod with `ssh -i $HOME/.ssh/id`. *Not seen:* a variable that `make` sets by other ways (`make --eval='export PORT=9'`, `MAKEOVERRIDES=PORT=9 make`, a makefile that exports it, `make HOME=/x`), and a name behind a space inside of a word (`x "A=1 PORT=1"`). A `cd` alone does not ask while `$PWD/cfg` or a relative name is read: such a name counts in every folder. The settings of the Pod and of the bot say so below the Env, in a text of the gate's own function (`SSHWriteNote`, `bash_writes_note` in the API); there is a text exactly when something asks for this reason (`TestSSHNoteAndGateAgree`). What the gate does not see as a write is not checked: `write_file` and `edit_file`, `git checkout` and `git pull`, `make`, a script, `gofmt -w` (it only rewrites Go code that is there), and a compiler (`gcc -o cfg a.c`). A script that sets such a variable asks. Setting `PATH`, `hash`, `alias` and function definitions ask by rules *(a)*, *(d)* and *(f)*.
        - *Asks when git runs anywhere in the script:* a file named `HEAD`, `config`, `commondir` or `gitdir` in any folder (git takes every folder with `HEAD`, `objects` and `refs` for a repository).
        - *Paths:* `~` and relative paths are followed through every `cd` of the script (also `cd $HOME/x`, `$PWD/`, `$GOPATH/`, `$CARGO_HOME/`, `$NPM_CONFIG_PREFIX/`), starting at the call's own folder, which is the value the sandbox gets (a relative one counts as not known). A `cd` can fail, so every combination counts, and the next pass of a loop starts where the last one ended. When the folder is not known (`cd "$X"`), a relative path asks next to a program with an option table, and next to one that loads settings by name (`settingsReaders`: `mise`, `npm`, `pnpm`, `yarn`, `composer`, `eslint`, `webpack`, `pip`, `uv`, `poetry`, `pdm`, `bundle`, `go`, `cargo`, `rustc`, `rustup`, `direnv`, `gh`, `docker`, `podman`, `sqlite3`, `less` and its variants), before or behind it. Next to the second kind a name runs that none of them loads: one that ends in `.go`, `.py`, `.log`, `.txt`, `.csv`, `.md`, `.out`, `.err` or `.json` (`inertEndings`; so `cd "$(mktemp -d)" && echo … > main.go && go run .`), but no hidden file, no name that asks everywhere, such as `package.json`, none of `config.json`, `auth.json`, `daemon.json`, `policy.json`, `meta.json`, `package-lock.json` and `npm-shrinkwrap.json`, and no name that the owner's Env has. Next to its own tool alone the file that describes the work runs too: `go.mod` and `go.sum` next to `go`, `Cargo.toml` next to `cargo` (`ownTool`). No other program of the list loads them, and next to one, or to a program with an option table, they ask; so do `go.work`, `Cargo.lock` and `.cargo/config.toml` next to any. A folder that is known in part counts as what it can be: `cd ~/.config/m[i]se`, `cd .mi${U}se` and any wildcard or variable right below `.config/` ask without another program, also in two steps (`cd ~/.config && cd "$X"`) and below the folder of an owner's `XDG_CONFIG_HOME`. A relative path asks in any case when there are more than 64 possible folders (a relative `cd` in a loop, `for d in a b; do cd src; echo x > f; done`).
      - *`touch` and `chmod` in one call* ask: an empty program in a `PATH` folder does nothing and reports success.
      - *The Pod's own `PATH` and `HOME`:* the gate gets the Env of the Pod and of the bot from the records the command runs with (`EvalRequest.PodEnv`, `BotEnv`; `model.PodPathsFor`), so values the owner set there count, taken literally. When both set `PATH`, the folders of both count. A bot cannot change what the gate gets. Every bash and monitor command gets these values again from the same records (`commandEnv`), so a container that was made before the owner removed `PATH` or `HOME` from the Pod's Env does not keep the old ones. The "Test a Command" box uses the Pod's values only and says so. It shows several commands with their quotes, from `quoted` in the answer (`SimpleCommand.Quoted`): the words of `argv` and nothing else, without assignments, redirections or the text of a `$(...)`, and no value of the Env.
      - *`git-NAME` programs and `scalar`* have no option tables and ask, and so do `sed -i`, `git config -f`, `curl -O`/`-J`/`--output-dir` and `wget --content-disposition`.
      - *Not seen, in the same call too:* a relative redirection in a folder of which nothing is known, when no program named above runs in the call (`cd "$X"; echo x > config.toml`, or with `make` behind it), although a later call can load the file; programs that run git or the others themselves (`gh`, `make`) or start any program with an option that the inventory only remarks on (`make --eval`, `gcc -wrapper`) or that the inventory does not have (`hyperfine`); programs that are not in the list and write files (see there, and `make`, `npm install -g`, `pip install`, `python3 f.py`, `git checkout` or `git pull` of a branch with a `.gitattributes`); for redirections, a `PATH` or `HOME` that differs from the configured Env because an image, a skill or a shell start-up file changes it while the Pod runs; programs and files that the owner names in other command lines or search paths of the Env (`EDITOR`, `LESSOPEN`, `LD_LIBRARY_PATH`, `NODE_PATH`, `PERL5LIB`, `RUBYLIB`), and `cd` with an owner's `CDPATH`; a `HOME` that is relative or empty, and `~user/dir` in `PATH`; a call folder given through `/proc/self/cwd`, or as a relative path with a `..` below `/dev` or `/proc` (`../dev/fd/../root/usr/local/bin`); files that programs on `PATH` load from elsewhere (`~/.local/lib/node_modules`, which npm's links in `~/.local/bin` point to); writes through a symlink, except the links `cwd` and `root` of a process in a redirection or a `cd`; a redirection to a bare descriptor that the same call opened on a file (`echo x 3< ~/.local/bin/git > /dev/fd/3`, `echo x < FILE > /dev/stdin`, `> /proc/self/fd/3`); content written below `objects/`, `refs/` or `info/` of a bare repository that already exists under a name without `.git`; hooks outside a folder named `hooks` when `core.hooksPath` already points there (`.husky/pre-commit`); build recipes and sources, the work itself (`Makefile`, `justfile`, `CMakeLists.txt`, `Cargo.toml`, `build.rs`, `go.mod`, `conftest.py`, lock files, `node_modules/`, the settings of other test and format tools such as `jest.config.js`); making a file executable, or removing one, that is already on disk (`chmod +x .git/hooks/pre-commit`).
    - An explicit `bashgate.Judge` interface provides a clean seam for a future external classifier.
  - **File Tools (`write_file`, `edit_file`) in the Modes `rules` and `all`** (`internal/bashgate/filetools.go`, backlog #224): a write asks exactly when a redirection to the same path (`echo x > PATH`) would, because both go through the same code (`checkWritten`); there is no second list. So these ask: every file under *Always asks* in rule *(k)* (`.ssh/config`, `.git/config`, hooks, `package.json`, the settings of other tools, start-up files, `/workspace/etc/*`, folders on `PATH`), with the Env of the Pod and the bot counted in, a path whose place cannot be told (`..` below `/proc` or `/dev`, a descriptor's folder), and every write while the `GIT_SSH_COMMAND` is one that cannot be read. Ordinary sources and documents never ask, in human-started turns or others: a file tool runs nothing, so the stricter treatment of non-human wakes is for commands only. A path that the sandbox refuses anyway (a relative one, `~/…`, one outside of `/workspace`, or `/workspace` itself) is refused at once, in every mode and without a card, by the tools and by *Test a Command* alike (`CheckFilePath`): nobody is asked about a write that cannot happen. Links in the path are not followed, as for a redirection. *That limit is real:* a write through a link to a control file does not ask, and a bot can come by such a link in `rules` mode. `ln` asks every time, but `git checkout` (or `git pull`) of a tree that holds a symlink runs unasked and creates it, and so does a script or a build (`python3 f.py`, `make`) that calls `symlink`; the later `write_file` to the link's harmless name then changes the file behind it. This is so only for a write that nobody was asked about; one that was approved or that a rule allowed does not go through links (*The path of the card*).
    - *Card:* the tool, the resolved path (whole, on as many lines as it needs; every space is kept, and a line break, a tab and a space at either end are shown as `\n`, `\t` and `\u0020`), and the change: the content (whether it replaces the file or is added at its end), or the old and the new text. Each text is shown up to 8000 characters; when there is more the card says in a warning how many characters are missing. The approval row holds the whole write (sealed under the Pod DEK like every other payload, and part of the hash), and approving does that write and nothing else. An `append` adds to what the file holds then; an `edit_file` whose old text is no longer there fails and changes nothing. An `append` whose file cannot be read (a timeout, an error of the sandbox, more than 16 MiB) fails and changes nothing; only a missing file counts as an empty one. When the part that is not shown has hidden characters, the warning says so (`cut_hidden`).
    - *The path of the card is the path of the write* (`WriteFileExact`, `EditFileExact`): a write that the owner approved, or that an `allow` rule let through, lands at exactly the path that was shown or that the rule names, or it fails and no file changes (at most new empty folders on that path are left). The place is resolved inside the sandbox when the write happens: if any part of the path is a link by then, the file or a folder above it, the write is refused, also when the link is an old and harmless one. The error tells the bot where the path leads, so that it can ask for that path, and the card changes to "Approved by …, but the write failed" (a second `bash_approval_decision` with the verdict `failed`, as for every approved file write that fails; the approval's own status stays `executed`). A write that is cancelled, as by Stop, is no failure, and the new content can be in place already: the bot is told "stopped; the file may have changed" (also by `memory_update`, and for writes without a card), the verdict is `stopped`, and the card says "Approved by …, then stopped; the file may have changed". An append that is cancelled while the file is still read says "stopped; nothing was appended". The script enters the folder step by step, stages the content in a new file there, looks once more that the folder is still the one of the path, that the file is no link and that the staged file is still its own, and renames. It sizes the staged file and sets its mode through the descriptor it was created with, so that a link put under its name is not followed; if another process has replaced it, the write fails, the same on an encrypted Pod, and what stands under the staged name is removed, unless it is a folder. In the last instant before the rename only a write that was approved or allowed by a rule notices that (it looks again afterwards, and the bot is told that the path may not hold what was to be written); an unasked write does not, and reports success. A file swapped for a link after that look is replaced, not followed, and a folder swapped for a link does not lead the write to the link's target. The content never goes through an opened target, so a file with other hard links is cut from them, and a file of another user or in a folder without write access is refused. *What remains:* the guarantee is against links, not against a process that already runs in the Pod and can write there. One that moves real folders into place while the card waits steers the approved write without any race: it swaps `app/.git` with `~/.ssh`, and swaps them back after the approval; the path is then plain and exact whenever the script looks, and the approved content is in `~/.ssh/config`. The same goes for a move during the write. This is accepted: such a process gains nothing by it, as it can write that file itself, and it can also change the staged or the finished file. What a bot starts is up to the rules for commands.
    - *Rules:* only an `allow` rule made of the tool and the whole path lets one through, `write_file /workspace/app/package.json`, which is also what **Approve & always allow** stores. It counts for that tool and that file with any content, on every wake, and never for a command; no rule for commands counts for a file tool, `*` included. It has no effect with a wildcard, with `~` or outside of `/workspace`, and none where the place cannot be told or while the `GIT_SSH_COMMAND` cannot be read. `ask` rules do not count for the file tools. The Rules Editor says below such a rule whether it has an effect (`fileRuleNote`).
    - *Mode `all`* asks for the same files, so that the stricter mode never protects less: control files, places that cannot be told, and every write while the `GIT_SSH_COMMAND` cannot be read. Ordinary source and document edits stay unasked here too. Allow rules do not count, for file writes as for commands. *Mode `off`* asks for nothing.
    - *Tools that save an image under a name the bot gives* (`generate_image`, `shader_screenshot`, `shader_filmstrip` and the `show_preview` screenshot) refuse, in both modes, a name for which `write_file` would ask (`refuseProtectedOutput`), before anything is generated; no rule changes that. The last three also take only names in `.png`. While the `GIT_SSH_COMMAND` cannot be read they refuse every given name; without one they save in their own folder.
    - *Tools that save files and are not checked:* `configure_avatar` (a PNG at a fixed path), `memory_update` (the bot's own `MEMORY.md`; like an unasked write it follows a link there, to whatever file that leads), `shader_view` (its own folder and its entry in `services.toml`; what it starts asks in `all` mode), and `request_secret_file` and `request_secret_env` (the owner sees the path and types the value). Attachments go to `/workspace/uploads`. There is no tool that moves, deletes or patches files, and none that hands a write to an MCP server: `ratchet-mcp` is a program that the bot runs with `bash`. What the owner uploads or edits in the web UI is the owner's own act.
  - **Human-Started vs. Non-Human Wakes (Conservative Sticky-False):** In `rules` mode, unmatched commands, except programs that can write files (rule *(k)*), are allowed on human-started turns and **ask** on non-human wakes (`timer_event`, `webhook_event`, `bot_message`, `process_event`, `monitor_event`, `task_event`, `system_notice`); explicit `allow` rules still pass for static commands (and never match dynamic commands; a program that can write files needs a rule without wildcards, rule *(k)*). Human-started is derived strictly from `isHumanUserEvent` (`user_message` — including verified linked Matrix owner messages — plus real answered `interview_response` and `secret_response`), never from `userOwned`. Because mixed turns bring untrusted non-human payloads into the prompt context, human-started is **sticky-false**: once any non-human event enters a turn (coalesced or mid-turn), the turn stays non-human (conservative `ask`). Skipping an interview (`Skipped: true`), cancelling a secret prompt (`Cancelled: true`), or replying to an interview/secret prompt that originated in a non-human turn never launders the turn to human-started and never resets `hop_count`, `chain_id`, or peer `requester`. An approval response is never itself human input, so approving one command in a timer/webhook/bot turn does not un-gate the rest of that turn.
  - **Durable Suspension, Single-Use Execution, Redaction & Framing:** A gated call writes a `role="tool"`, `event_type="bash_approval_prompt"` message and a `bash_approvals` row (UUID, canonical SHA-256 over pod/bot/tool/command/cwd/background/options/service and file fields + resolved `services.toml` digest, plaintext `expires_at`, payload sealed under the Pod DEK on encrypted Pods), publishes a `pod_updated` badge count event, sends a high-urgency push notification (`kind: "approval"`, generic body `"Command approval required."` with **zero command text**), and durably suspends into `waiting_input`, releasing the container hold and consuming zero tokens across restarts. At most one pending approval per bot is enforced (partial unique index); overdue expired rows are swept synchronously before hold release and inside `CreateBashApproval`'s transaction so an expired row never blocks a new approval. In a multi-tool model step, calls before the first gated call run normally; trailing sibling calls are skipped with a clear `"skipped: awaiting approval..."` tool result so OpenAI/Jinja framing stays valid. While pending, a second wake queues durably in `mailbox_events` without running the pending command, bypassing the gate, or losing the event. Policy edits while pending do not auto-resolve open cards; deleting/archiving a bot, resetting history, or closing a task cancels pending approvals cleanly (emitting `bash_approval_decision` and updating the Pod badge via SSE); locking or auto-locking an encrypted Pod cancels any `approved`-not-yet-run approvals (so stale approvals never auto-run on a future unlock) while leaving `pending` approvals sealed intact.
  - **Answering, Always-Allow, Expiry & Resume:** Answering (`POST /api/bots/{botID}/approvals/{approvalID}`) is **Web UI only** and **Pod-owner only** in this version. On Matrix, a waiting bot posts one plain `m.notice` stating approval is needed in Ratchet with no command text. **Approve** atomically transitions `pending → approved` (single-use; racing tabs or expiry cannot double-execute), and the resumed actor turn claims `approved → running` (verifying the stored command hash — and re-verifying `/workspace/etc/services.toml` for `pod_services`; crash-while-running recovers as `interrupted`, never re-runs), executes the exact stored command/cwd/background/service action, and continues the turn while preserving the original `chain_id`, `hop_count`, peer `requester`, and `human_started` flag. The card shows the whole command (for a file write, its start: *File Tools*), left to right in the order bash reads it, with every control, zero-width, bidi, invisible or non-ASCII space character written as a code such as `\u202E` and a warning; the same goes for the timeline row, the refusal notice, the tool step, the reason, the folder, the description and the rule fields (look-alike letters such as a Cyrillic `а` are not marked, and combining accents are shown as they are: stacked ones can clutter their neighbours but not change the order of the text). **Approve & always allow** defaults to the exact literal approved command (never broader than the approved text), restricts matches on destructive starter-preset rules and programs that can write files to exact-match only, warns and requires a second confirmation if an owner-edited pattern subsumes the triggering ask rule, is hidden (with a plain explanation) for opaque commands, dynamic-arg commands, and mode `all`, and re-evaluates against the fresh Pod policy before inserting the new `allow` rule **above** the live matching `ask` rule (refusing clearly if the matched rule is gone or the pattern would not allow the command). **Deny** (optional reason; works even if the LLM endpoint is down) records a refusal result and resumes the turn. Pending approvals expire to **Deny** after a per-Pod number of hours (default `24`, `0` = never) via startup, periodic, and synchronous pre-turn sweeps; on a locked encrypted Pod, the Pod-level pending count is visible with no command text, late approvals after `expires_at` are refused, and expiry timeline entries + wakes are written on unlock. Every decision (`approved`, `denied`, `expired`, `cancelled`) is recorded durably in the bot's timeline (`bash_approval_decision`: command, verdict, who, when). A decision (also an expiry, and a command cut short by a restart) is stored in one transaction with the event that tells the bot, sealed on an encrypted Pod: when the Pod is locked at that moment, either nothing is decided and the card stays open, or the bot hears of it at the next unlock. An approved command that has not started when the Pod is locked is cancelled, and the bot is told so, once, at the next unlock. This holds however the Pod came to be locked (by hand, by the auto-lock, or because Ratchet was restarted): each unlock of a locked Pod first cancels, before the key can be used, all its commands that were approved before and have not started, and if that fails the Pod stays locked. A rule that came with the approval (**always allow**) stays, but does not start the cancelled command: it only lets the bot run the command without a card if it asks for it again. An unencrypted Pod has no lock: a command that was approved there and has not started runs once Ratchet is up again, unless its event had just been taken up when Ratchet ended; then it does not run, and the bot is told only that its turn was interrupted. If an approved command cannot be started because the database fails, it is cancelled and the bot is told that it did not run, or, if that cannot be stored either, the event is tried again. If the output of a command cannot be stored, for example because the Pod was locked while it ran, the bot is told that the command was interrupted, and not to assume that it completed.
  - **Rules Editor:** **Load Starter Preset** first lists the owner's own rules it would remove, and offers to keep them above the starter rules. Saved rules are never changed silently: rules of older starter presets (such as `tar *--to-command*`, `rsync *-e*`, `rm *..*`) and always-allow rules stored without quotes by earlier versions, which the gate ignores, are marked with a button that removes or replaces them. An `allow` rule that can only match commands which ask in every form (`uv run *`, `npx *`, `npx tsc`, `python3 -m *`, `git rebase *`, `mise exec *`) is marked `Has no effect: uv run always asks, and no rule can allow it` (`noEffectRuleNote`); a rule without wildcards that asks only because nothing follows, `python3`, is marked `python3 alone always asks`, since `python3 a.py` can be allowed. It reads the words in front of the first wildcard with the gate's own tables (`OPTION_TABLES`, `GLOBAL_OPTIONS`, `COMMAND_TABLES`, `INTERPRETERS`; a test makes them from the Go tables and compares), so an option or word that is not on them counts too (`git status -x *`, `git tag v1 *`, `node build *`). Two tests search the rules by trying: every rule of which all endings ask is marked (`TestEveryAskingRuleIsMarked`), and no rule that covers a command which can run (`TestZZMarkFuzz`). Not marked on purpose: rules for `sed`, `find`, `test` and `[`, whose arguments the editor does not read (`find . -exec *`), and rules whose wildcard is glued to the word that decides (`npm ex*`), because it reads whole words only (`pipx run*` also covers `pipx runpip`); for `git` it does look (`git reb*`, `git stash dr*`, `git branch -d*`, `git tag v*`).
  - **Reading and Changing the Policy:** the gate reads the policy again for every command. When it cannot be read (the Pod was locked in the middle of a turn, or the database fails) the tool call is refused, never run as if the gate were off. An always-allow rule is worked out on the very policy it is added to: if the owner changes the policy in between, that is done again on the new one, and if no rule can be added the command is approved once and the timeline names no rule. **Save** in Pod Settings replaces the whole policy, so it also drops an always-allow rule that was added after the dialog opened (that asks again, it runs nothing).
  - **Explicit Limits & Known Residuals (Not a Sandbox):** `rules` mode reads the command line as written as a **guardrail against mistakes and known shapes**, not a security boundary against a bot determined to evade it: it does not know what an arbitrary program does with its own options or files (such as `make`, `pip`, or a script on disk), so those run on human-started turns unless a rule names them; for the checked programs in *(h)* and *(i)* (`sed`, `find`, `tar`, `rsync`, `ssh`, `scp`, `sftp`, `curl`, `wget`, `git`, plus pre-subcommand `kubectl`/`terraform`/`doctl`), it checks options against positive allow-lists and asks on any it does not know. Known residual evasions in `rules` mode on human-started turns include: (1) **write-then-run** — writing a script or another file that is not protected (`write_file` and `edit_file` ask for control files only) and triggering it in a subsequent call, and also **within a single call** wherever rule *(k)* does not ask (its last point lists the known routes): `printf ... > x.py` is caught by rule *(j)* when the same script runs `python3 x.py`, but a settings file or program written by one of those routes takes effect at once for a later command in that same script, with no second call needed. Examples for a later call are a standalone interpreter `python3 script.py`, `./script.sh`, a hostile `.git/config`, `.gitconfig` or `~/.curlrc` already on disk (`npm`, `make` or a script in a call of its own can put it there unasked) acted on by a later plain `git status`, a file named like an option, created in an earlier call and matched by a wildcard that stands alone such as `git add *`; (2) **unlisted exec-capable programs and program-specific options outside the allow-listed tables** — build/task/package/network runners such as `make`, `cmake`, `just`, `go run`, `go test`, `cargo run`, `npm run`, `pytest`, `gcc`/`cc`, `less` (its `!` key and `LESSOPEN`), or other arbitrary binaries whose own flags execute commands (under the project's security boundary, a program-option exec finding is blocking only for programs in the *(h)*/*(i)* tables or when it defeats a starter-preset rule by flag spelling such as abbreviation, bundling, reordering, or `=value`; for any other program it is residual); this includes what listed programs do with their operands and files: `curl -o`/`wget -O`/`tar -x` write the target they are given (also over existing files), which rule *(k)* does not look at when it asks, `wget` names the file after the URL, `curl -d @FILE`/`-H @FILE` read a file and send it, also when the `@` comes from a variable (`curl -d "$X" URL` with X=`@/file`), `tar -f HOST:FILE` (also `tar cf h:f x`) contacts HOST, and `git` runs hooks, filters and helpers that are already configured on disk, as do `~/.curlrc`, `~/.wgetrc` and `~/.ssh/config`; (3) **out-of-scope UI paths** such as `show_preview` JavaScript evaluation in the preview origin. In `all` mode, **every bot tool call that starts or reloads a process** (`bash`, `monitor`, `pod_services` `start`/`reload`/`restart`, and `shader_view` service reload/start) requires explicit Pod-owner approval (`shader_screenshot`/`shader_filmstrip` run Ratchet's fixed SwiftShader headless Chromium harness with no bot shell interpolation). What a Pod starts by itself at boot runs only with content the owner approved (*Start-Up Files in Mode `all`*, next point). **Known residual in `all` mode:** `write_file`/`edit_file` ask for control files only, so a bot can still change ordinary files (a script, a `Makefile`, sources) that something approved later runs or reads. Container isolation and the kernel-enforced Pod egress firewall (§2, §4.4) remain the real security sandbox.
  - **Start-Up Files in Mode `all` (`pod_boot_files`, `internal/sandbox/bootgate.go`, `internal/server/boot_approval.go`):** A Pod starts two things by itself when its container boots: `/workspace/etc/bootstrap.sh` and the `autostart` services of `/workspace/etc/services.toml` (§4.7). A bot can write both files, so in mode `all` each runs only when the SHA-256 of its bytes is that of the content the Pod owner last approved (the *pin*). In modes `off` and `rules` nothing is read, compared or asked, and both run as they always did.
    - *At Pod start:* a file whose content is not the pinned one does not run. The Pod starts without it, with an entry in the Logs, `boot_held` in the Pod's VM status (a notice in the Container tab) and a message on each service that was held (both also after a Ratchet restart, and until the container is gone). The owner gets one approval per file: a card with the path, both hashes, what changed since the approved content, the whole file, and for `services.toml` each service as Ratchet reads it (command, folder, env, restart, and whether it starts with the Pod). The card says before the click whether approving runs the file now or at the next start, and what denying does. The contents are untrusted: shown as text in a box, never as markup, with hidden characters written as codes and a warning. When one of the two contents is not UTF-8, both are shown with such bytes as `\xNN` and a backslash as `\\`, so the byte `0xff` and a typed `\xff` differ, and the whole file is unfolded.
    - *States, per file:* content equal to the pin runs and closes any open approval; content that already waits or was denied stays held without a new approval; any other content replaces the approval with a new one. So a denied file is asked about again only when it changes again, and a bot that keeps rewriting a file has one approval open, not many. The owner may still approve a file they denied. These approvals do not expire.
    - *Nothing to run is not asked about:* a file that is absent, a `bootstrap.sh` that is not executable, and a `services.toml` with errors or without an autostart service start nothing. They count as "none", also when pinned, so a file that appears later needs approval.
    - *The bytes that were checked are the bytes that run.* The control plane reads each file once, and that copy is hashed, shown and run. The approved `bootstrap.sh` is sent over stdin to a root exec, which writes it to `/run/ratchet-boot/<sha256>/bootstrap.sh`, a 1 MiB tmpfs of the container that only root can write (its hash is checked again there, and an existing copy is always replaced), and it runs from there as the bot user; services start from the parsed copy. A change to the file in the workspace after the check has no effect on that start.
    - *Answering:* `GET /api/pods/{podID}/boot-approvals` and `POST /api/pods/{podID}/boot-approvals/{askID}` (`{"decision":"approve"|"deny","sha256":"…"}`), for the people who may answer the Pod's bash approvals: the **Pod owner only**, in the Web UI, and `423` while an encrypted Pod is locked. The request names the hash that was shown; if the content changed meanwhile the answer is `409`. Approving pins the content and runs it at once in the container that held it back; when that container is gone it runs at the next start (a sleeping Pod is not woken for it). Decisions are in the Logs with the user and the hash, and the pin keeps who approved it and when. `pending_boot_approval_count` on Pods and in `pod_updated` events gives members the number that wait, and the event the paths of the files just put up (`boot_files_asked`), never the content.
    - *Turning mode `all` on approves nothing.* For a running Pod the owner gets the normal cards at once for the files it has; what these have started keeps running until the next Pod start (the card says so), and approving such a card does not run the file a second time. A file that the container's own start held back, before the mode was off for a while, has not run in it: the notice is back too, and approving runs it now. For `services.toml` the card then says what that does: it starts the autostart services that are new, changed (command, folder or env) or stopped (also by hand), not one that exited or failed and did not change, and stops running ones that changed or that the file no longer has. The card and the notice say that a service that already runs keeps running, since one can have been started from the file meanwhile (a Ratchet restart while the mode is off forgets this; the file then waits for the next start). A sleeping Pod is not started for it: its next start asks. The same holds for a file that could not be read. Changes of the policy are made one at a time per Pod. Saving it again in mode `all` changes nothing. Leaving mode `all` drops pins, approvals and the notices about them, and so does a Pod reset; in mode `all` again, a file that was held, denied or approved before is an ordinary open card. **Upgrade note:** Pods that were in mode `all` before this feature existed have nothing approved, so their `bootstrap.sh` and services are held from their next start until the owner approves them.
    - *Restored backups:* an import (`POST /api/pods/{podID}/workspace/import`, the only way an archive is restored: the New Pod form, the API, an existing Pod, and `.7z.fido`, which the browser unwraps first) uploads the archive to `/workspace/.ratchet`, reads only its manifest, and applies its approval mode, firewall, env and extra packages before any other file is extracted (§8.10). So the `bootstrap.sh` run that ends an import, and every start after one that was cut off, already meet mode `all`: both files are held, with cards and nothing pinned, whatever the owner had approved or denied in the source Pod. A policy the Pod already has stays, also `off`. A manifest with invalid settings refuses the archive before it is extracted. When the mode is not known (no manifest, one over 256 MiB, or one that is not a regular file) a Pod without a policy gets mode `all`, with a warning in the answer; it goes back when the import is done and there is no start-up file to hold. A manifest without a policy is mode `off`: its `bootstrap.sh` runs at the end of the import, as in mode `rules`.
      A Pod that keeps its own mode `all` against another or unknown one in the backup says so in the answer, too, and so does one that keeps mode `off` or `rules` against `all` or an unknown mode in the backup: its startup files then run without approval. Imports into one Pod run one at a time: a second is refused with `409`. **What a backup says is as trustworthy as the Pod was while it was made:** the export takes the manifest from the server over stdin and never packs a file at that path in the workspace, so nothing a bot left there counts; without a manifest of the server's the archive has none (mode unknown). But the archive is staged in the Pod (never on the server's disk, and for encrypted Pods inside the encrypted mount), so a process of a bot that runs *during* the export, as the same user, can change it. If in doubt, stop the bots and reset the Pod's container before the export, or look at the mode of the restored Pod: in mode `off` or `rules` its `bootstrap.sh` has run.
    - *Whoever wrote the change does not matter.* The owner's own edit of one of the files, in the Web UI's editor too, is held at the next start like a bot's.
    - *By hand:* in mode `all`, starting, restarting or reloading services in the Web UI (editors and the owner) also needs the approved `services.toml`, and whatever state the service is in (running, waiting for its restart, ended, held), only the definition in that file is launched. A service the file does not declare can only be stopped. Otherwise the answer is `409` with `code: "startup_not_approved"`, nothing changes, and the owner gets the card. Stopping is always possible.
    - *Restarts are checked too.* Before a service that ended is started again in mode `all`, its definition is compared with the pinned `services.toml` and with what the owner approved on the card of a `pod_services` call for that service. If it is in neither (for example because it was adopted after a Ratchet restart from a file that was changed, or was started before the mode was turned on), it stays ended and its message says why. What such a card approved ends when the Pod leaves mode `all`, also for a call that is still under way or was approved before and waits for its turn. When the mode last changed is kept in memory only, so an approval from before Ratchet started, or before the workspace was made anew, counts for the call it was given for but not for restarts.
    - *No code of the bot's before the approval.* What Ratchet runs at a start never comes from a folder of the bot's (§3, "What Ratchet itself runs in a Pod"). `mise reshim` runs code of the plugins a bot installed, so in mode `all` it does not run at the start, and the Binaries tab does not ask `mise` for its tools. What the owner loses: the shims of new or removed `mise` tools are refreshed only when an approved command does it (`mise reshim`, `mise use`, `mise install`, or a line in the approved `bootstrap.sh`), and the Binaries tab lists no `mise` tools.
    - *Errors hold:* when the policy, the pin or the file cannot be read, nothing runs, and the usual retries apply (for `bootstrap.sh` those of an interrupted boot; for services five attempts with backoff). A service's restart waits until its check can be made.
    - *Limits:* (1) **only the bytes of these two files are compared.** What they source, include or call (another script in `/workspace`, a program on the Pod's `PATH`, the interpreter in the `#!` line, the settings files of the shell and of tools) is not: `bootstrap.sh` with `. /workspace/setup.sh` runs whatever `setup.sh` holds at that time, and so does a service whose command is a script in the workspace. Keep such files short and self-contained. (2) A symbolic link is read through: the content of its target counts, not the link. (3) A file over 64 KiB, or that is not a regular file the bot user can read, cannot be approved and never runs in mode `all`; it counts in `pending_boot_approval_count`, and the notice and the Startup Files dialog say so. (4) In mode `all` the script's `$0` is the path under `/run/ratchet-boot`, so a script that finds its own folder from `$0` has to name `/workspace/etc` instead. (5) On encrypted Pods the pins and approvals are sealed under the Pod DEK. The approved `bootstrap.sh` is neither on the container's disk nor in the configuration of an exec, but it is in memory (tmpfs, which the host may swap) and readable by the Pod's processes until the container is removed; a service's command and env are, as in every mode, in the environment of the exec that starts it, which the container engine sees. (6) A terminal is a person's act: it starts `tmux`, the shell and their settings files with the bot's PATH. (7) An approved `pod_services` call runs what its own card showed and does not pin the file for the next start. (8) `LD_*` variables in an admin-approved image's own `ENV` are not removed.

### 4.4 Opt-In Zero-Knowledge Encrypted Pod Workspaces (WebAuthn PRF + Offline Recovery Key)
Pods holding high-value credentials (such as `infra` SSH keys or cloud API tokens) can opt into **zero-knowledge encryption at rest** (`encrypted: true`), ensuring that a cold disk snapshot or offline database+volume theft reveals zero plaintext without a physical hardware security key touch or the user's offline recovery key:

- **Two-Tier Zero-Knowledge Envelope (Zero Server-Held Keys):**
  1. **Vault ECDH Keypair (`P-256`):** Enrolling the first FIDO2/WebAuthn hardware key in **Security Settings** generates a P-256 keypair `(vaultPriv, vaultPub)` and a one-time 256-bit Offline Recovery Key (`RATCHET-RK-XXXX-XXXX-...`, 52 Base32 chars, displayed once for offline storage and never persisted on the server). SQLite `vault_config` stores `vaultPub` (encrypt-only) plus a 32-byte `prf_salt_b64`.
  2. **WebAuthn PRF (`hmac-secret`) Hardware Key Slots:** `vaultPriv` is AES-256-GCM wrapped under `HKDF-SHA256(ikm = 32-byte WebAuthn PRF output, salt = credential_id, info = "ratchet-vault-prf-v1:" + user)` in `webauthn_credentials.wrapped_key`. Ceremonies default to **`userVerification: "preferred"`** so dual-protocol authenticators (such as YubiKey 5 in Firefox) always negotiate CTAP2/FIDO2 `hmac-secret` rather than downgrading to legacy CTAP1/U2F (`fido-u2f` attestations are rejected immediately with a clear diagnostic). Enrollment supports both **1-touch authenticators** (YubiKey firmware 5.8+, returning `prf.results.first` during `create`) and **automatic 2-touch activation** (YubiKey 5.2–5.7, completing PRF derivation on an immediate `get` assertion), plus enrolling multiple backup hardware keys after step-up verification. Removing the last hardware key when zero encrypted Pods exist automatically resets `vault_config` (and operators have a break-glass `just vault-reset` CLI subcommand for total key loss). That command takes its instance id from where the server does (`Config.WithExistingInstanceID`), so on a shared container engine it leaves another instance's containers, networks and volumes and names them. Unlike the server it never makes an id, since with a new one the server's own resources would count as another instance's: if there are encrypted Pods to remove and no id, it refuses and changes nothing.
  3. **Offline Recovery Key Slot:** `vaultPriv` is also wrapped under `PBKDF2-HMAC-SHA256(256-bit recovery key, 16-byte salt, 100,000 rounds)` + AES-256-GCM in `vault_config.recovery_wrapped_key` (rotatable at any time via `POST /api/security/recovery/rotate`), then immediately zeroed from RAM.
  4. **Per-Pod ECIES DEK (`pods.encrypted_dek`):** Creating an encrypted Pod generates a random 32-byte `podDEK` and seals it to `vaultPub` via **P-256 ECIES** (`ephemeral ECDH + HKDF-SHA256 + AES-256-GCM` with `AAD = "pod-dek:" + pod.ID`), allowing new encrypted Pods to be created without touching the hardware key again.
- **Touch-to-Unlock & Auto-Lock Lifecycle:**
  - **Unlock (`POST /api/pods/{podID}/unlock`):** Touching an enrolled hardware key (WebAuthn assertion with `extensions.prf.eval.first` + COSE `ES256`/`EdDSA`/`RS256` signature verification) or supplying the Offline Recovery Key transiently unwraps `vaultPriv`, ECIES-unseals *only* that Pod's `DEK` into Ratchet's in-memory keyring, zeroes `vaultPriv` and the PRF output, and wakes any queued mailbox events for that Pod.
  - **12-Hour Default FIDO Auth Auto-Lockout, `< 20%` Remaining Warning & Restart Lock:** Each encrypted Pod has a configurable FIDO authentication auto-lockout duration (`auto_lock_seconds`, defaulting to **12 hours** / `RATCHET_POD_AUTO_LOCK_SECONDS=43200`). Normal chat, tool, or file activity never extends the lockout window—only fresh authentication or verified FIDO2 re-authentication with the unlocking security key (`POST /api/pods/{podID}/unlock/reup`, including `+24h` extensions) resets it. Whenever any unlocked encrypted Pod drops below **20%** of its FIDO auth unlock window remaining, the Web UI flags a pinned top-of-window warning banner, a clickable sidebar countdown pill on that Pod's row, and a one-time warning toast prompting the user to extend the timeout lest it auto-lock. When the window expires, when the user clicks **Lock Pod** (`POST /api/pods/{podID}/lock`), or whenever Ratchet restarts, the DEK is zeroed from RAM, the crypt helper unmounts the workspace, and the helper and then the Pod's container are immediately removed (`docker rm -f`).
  - **Unlock After the Window Expired:** The key cannot be used from the second the window expires. Ending what still runs in the Pod (bots, workspace mount, SSH, preview and CDP tunnels, container) is done by a sweep every 15 seconds, for up to 8 Pods at once, so that a Pod whose container cannot be removed at once does not keep the others waiting. An unlock and this work exclude each other per Pod: an unlock that comes first does the work itself, one that comes in the middle waits for its end, and the sweep leaves alone a Pod that was unlocked meanwhile. So such an unlock can take as long as the removal of the container. Whatever locks a Pod (**Lock Pod**, the end of its time, a deletion) ends all unlocks that began before it: the Pod only opens with a new one. An unlock begins when its request arrives, after the security key was touched, not when the key was asked for: one whose touch was still pending when the Pod was locked opens it, since its request comes after the lock. If any of it fails (the database cannot be read, or the container engine does not unmount the workspace or remove the container), the work stays due and the Pod stays locked until a later try, by the next sweep or unlock, succeeds, also if the Pod was to be deleted and could not be; the log has a line when a Pod's lock first fails, one every 10 minutes while it goes on, and one when it is finished. **Lock Pod** does the same work with the same rules: the key is gone at once, an unlock that came before it fails, a later one waits, and what fails is tried again by the sweep. So is what an earlier process left running in an encrypted Pod: it is ended at the start of Ratchet, or before the first unlock if that comes first. Only a container that belongs to another Ratchet instance is left alone and does not count as a failure.
  - **Time Asleep Does Not Count:** The window is measured with the system's monotonic clock, which on Linux stands still while the machine is suspended (a laptop or a paused virtual machine). A Pod unlocked before a suspend therefore stays unlocked for the rest of its window after it, longer than the time shown. The wall clock is not used as well, since a correction of it, for example by NTP after a start with a wrong time, would lock Pods earlier than their setting. Lock Pods before suspending the machine.
  - **Unlock of a Pod That Changes Meanwhile:** An unlock can wait for minutes, so it reads the Pod again when its turn comes, and also heeds what changes until the key is set. A changed auto-lock duration applies to the new unlock; the unlock of a Pod deleted meanwhile fails with `404` and leaves no key in RAM.
  - **Unlock Needs a Database That Can Be Written:** At each unlock of a locked Pod, and before its key can be used, Ratchet cancels the commands that were approved before the lock and have not started. If that fails the Pod stays locked. An unlock waits for the database at most until its request ends, and does not hold up the unlock of another Pod by anything but the database itself, which all writes share.
  - **Behavior While Locked (`🔒`) & Deletion Guard:** Interactive `SendUserMessage` / `SubmitInterviewReply` requests return HTTP `423 Locked` (automatically opening the WebAuthn touch prompt in the UI and delivering the message once unlocked), while inbound webhooks and scheduled timers remain safely queued in `pending` mailbox status until the next unlock. Deleting an encrypted Pod (`DELETE /api/pods/{podID}`) always requires fresh hardware-key touch re-authentication (or Offline Recovery Key) even while the Pod is unlocked in RAM. A delete of any Pod fails, and keeps the Pod, while the engine cannot remove its containers and volume (it is down, or the Pod stays in use): without the Pod nothing would remove them. The volume goes only when all of the Pod's containers are gone, so a Pod that is kept for them has its workspace still. While locked, an encrypted Pod omits its bot roster entirely: `GET /api/pods`, `GET /api/pods/{podID}`, and `GET /api/pods/{podID}/bots` all return `bots: []` (and the sidebar shows no bot rows or "+" new-bot button) until the Pod is unlocked; `POST /api/pods/{podID}/bots`, `GET /api/bots/{botID}`, and `PUT /api/bots/{botID}` return `423 Locked`.

### 4.5 Pod Preview (Owner-Only HTTP Proxy Into a Pod Port)
Pods publish no ports. With `RATCHET_PREVIEW_DOMAIN` set, a Pod's owner can open an HTTP server listening on the Pod's loopback address, in a **🌐 Preview** tile or in a tab. The page a Pod serves is treated as hostile: it may be written by a bot, or by whatever the bot fetched.

- **One origin per Pod port (`internal/server/preview.go`):** a preview is served at `https://<port>-<preview_key>.<preview domain>`. `pods.preview_key` is 16 random base32 characters, created on first use, kept off the Pod's JSON and out of archives. It names the Pod in DNS without exposing its ID and is not a credential. `Server.ServeHTTP` routes by `Host` before the main mux: the preview domain and everything under it only ever reaches the preview handler, and the main hostname never proxies. Because every Pod port is a different origin, and none is Ratchet's, a previewed page cannot read the Ratchet session cookie, call the API as the user, or reach another Pod's preview. Config validation refuses a preview domain that equals or contains Ratchet's own hostname.
- **Tunnel (`internal/sandbox/preview.go`):** `DialPodPort` runs a small relay through the container runtime's exec API (`socat`, or `python3` when it is missing) that connects to `127.0.0.1:<port>`, then `[::1]`, and reports success, refusal or a missing relay in one status byte before any payload. Nothing is published on the Docker network and a sleeping Pod is not woken. Opening a tunnel costs roughly 70–100 ms; requests on an open one about 1 ms.
- **Proxy:** `httputil.ReverseProxy` with a transport whose connection pool is keyed per Pod and port, so a pooled connection is never reused for another Pod. WebSocket upgrades and streaming responses pass through. Limits: 16 connections per target, 32 tunnels per Pod.
- **Authentication (`internal/server/preview_auth.go`):** the Ratchet cookie is not sent to the preview origin, so the app asks `POST /api/pods/{podID}/preview/sessions` (owner only, CSRF-checked) for a single-use ticket that lasts 30 seconds and is bound to the user, their login session, the Pod, the port and the mode. The frame opens `/__ratchet_preview/enter?t=…&next=…` on the preview origin, which swaps the ticket for a host-only cookie and redirects to `next` (same-origin paths only). In the frame the cookie is `__Host-ratchet-preview` (`HttpOnly; Secure; SameSite=None; Partitioned`); in a tab it is `__Host-ratchet-preview-tab` (`SameSite=Lax`). Preview sessions live in memory, keyed by the SHA-256 of the token, so a restart ends them.
- **Every request is re-checked:** the user is not disabled, still owns the Pod, the Pod is not locked, and the login behind the session is still good. In `fido` mode that means the `auth_sessions` row exists and has not expired; in `proxy` and `dev` modes, where there is no such row, the app must have called `POST …/preview/keepalive` within 5 minutes. Logging out, deleting a session, and an admin revoking or disabling a user end previews at once, as does a 30-second sweep. Locking, auto-locking, resetting or deleting a Pod drops its sessions and closes its open tunnels, including WebSockets.
- **Rewriting (`internal/server/preview_rewrite.go`):** requests go upstream with `Host: localhost:<port>`, `Origin`/`Referer` rewritten when they name the preview origin, `X-Forwarded-For` removed and Ratchet's preview cookies stripped, so the Pod never sees them. Responses lose `X-Frame-Options`, have `frame-ancestors` replaced with the Ratchet origin in every CSP header, and have their cookies stripped of `Domain`, forced `Secure` (and `SameSite=None; Partitioned` in the frame) and dropped if they use a reserved name. Redirects to `http://localhost:<port>/…` become relative.
- **The frame:** `sandbox="allow-scripts allow-same-origin allow-forms allow-modals allow-popups allow-downloads"` without `allow-top-navigation`, so a Pod page cannot send the Ratchet tab elsewhere; `referrerpolicy="no-referrer"` and an empty `allow`. The app keeps `X-Frame-Options: DENY` for itself. It cannot read the frame; the proxy's own error pages post their error code to the parent, which the app accepts only from the frame it created at the origin it requested, and uses to fetch a new ticket or to offer **Unlock Pod**.
- **TLS (`internal/tlsutil/`):** every preview hostname needs the wildcard `*.<preview domain>`. `acme-dns` obtains it as a second certificate through the same acme-dns registration (one more `_acme-challenge` CNAME) in its own retry loop; `selfsigned` adds it to the generated certificate; `files` warns at startup when the supplied certificate lacks it; `acme-alpn` cannot issue wildcards and is refused at startup.
- **Bookmarks:** `GET`/`POST /api/pods/{podID}/preview/bookmarks` and `PUT`/`DELETE …/bookmarks/{id}`, owner only, at most 100 per Pod. On encrypted Pods the name and path are sealed under the Pod DEK (AAD scopes `pod_preview_bookmarks.name` and `.path`) and reads and writes fail closed with `423` while locked; `MigrateEncryptedPod` seals older rows. Bookmarks travel in Pod archives and are restored under new IDs.
- **Known limits:** a previewed page can make requests to its own Pod port with the owner's preview cookie (that is the feature), and two ports of the same Pod are different origins but the same site, so they are not isolated from each other the way two Pods are. A page can open pop-ups. Only plain HTTP upstreams on loopback are supported. The framed cookie depends on the browser honouring `Partitioned` in a cross-site frame, which has been checked in Chromium only; a tab works regardless.

---

### 4.6 Pod Terminal (tmux, One View per Terminal Tile)
Each Pod has one interactive `tmux` server for the web terminal, on its own socket (`/tmp/ratchet-webterm.sock`), run as the unprivileged `ratchet` user (`internal/sandbox/manager.go`, `internal/sandbox/terminal_views.go`, `internal/server/terminal.go`).

- **`main` is the anchor:** the server holds one session, `main`, which owns the windows and is what "running" means. `GET /api/pods/{podID}/terminal/status` (and `mode=attach`) test `has-session` on `main`; `tmux_active` in `pod_vm_status`, behind the per-Pod green `>_` on the Pods sidebar, is any `tmux` process in the Pod, which views never add on their own (they hold no processes and live in the same server as `main`). While tmux runs, the container is kept awake. Only an explicit **Start** (`mode=start`) creates it; `mode=attach` never does (exit 44, `inactive`), so after a lock, auto-lock, container or Ratchet restart (which remove the container and every window with it) nothing starts tmux by itself.
- **One view session per terminal tile:** the terminal WebSocket (`GET /api/pods/{podID}/terminal/ws?mode=start|attach&view=<tileId>`, editor role) attaches each tile to its own session `v-<tileId>`, created with `new-session -t main` in `main`'s session group. A fresh `main` is created through a short-lived `g-<time>-<pid>` anchor, so the group gets a unique name (tmux names a group after the session it is made from, and would reuse a left-over group of the same name). Grouped sessions share the windows but each keeps its own current window, so two tiles can show two windows and a reload returns to the window the tile was on. The view persists across disconnects (no `destroy-unattached`). Each terminal tile in the grid (section 9) uses its own leaf id as its view id (cleaned to the allowed characters), so a second terminal tile on a Pod gets a new window, whether or not the first is attached. The terminal moved in from the old right sidebar keeps the tile id `sidebar`, so it stays on the sidebar's view `v-sidebar` and its window.
  - **Which window a new view shows:** with no other client attached it selects `main`'s current window explicitly (a new grouped session would otherwise start on the lowest window: checked against tmux 3.5a); when another view is attached, or (for a grid tile's view) an older grid tile's view exists in `main`'s group even with no client, it opens a new window, current only in the new view. "Older" is by tmux session id (ids only grow), checked after the view is made, so two fresh tiles created at the same moment never both show `main`'s current window: the first one made takes it and the other opens its own. The view `sidebar` (the old right sidebar's terminal, now a tile) is still special-cased by the server: it is not counted as another tile's view and itself follows only the attached rule, so a new tile opened beside it while it is not attached may come up on `main`'s current window rather than a new one.
  - **Sizes:** `aggressive-resize on` and `window-size latest`: a window is sized only by the clients of views showing it, so tiles on different windows each get their exact size; on the same window the most recently active client sets it.
  - **Ids:** a view id must match `[A-Za-z0-9_-]{1,40}` or the request is refused with `400` before any exec. The id travels to the container only in an environment variable (`RATCHET_TERM_VIEW`), which the script checks again; it is never written into the script text, and targets always use tmux's exact-match form (`-t "=v-<id>"`).
  - **Creation is idempotent:** when two clients create the same view at once, the one that loses the race attaches to the winner's view (only the winner opens a window).
  - **At most 32 views per Pod** (`v-*` sessions in `main`'s group): one more is refused with exit 46, which the tile shows as a plain message; existing views still attach. The count is checked before creating and again after, by rank among the group's views by session id, so distinct views created at the same moment never exceed it: the newest close themselves and exit 46.
  - **Grouping a `main` made by a client without views:** such a `main` has no group, and grouping with it directly would name the group `main` (and join any left-over group of that name). So the view script first renames it to a unique `g-<time>-<pid>` and makes a new `main` in its group, as one tmux command list (atomic in the server: no client ever sees `main` missing). Clients attached to the old `main` stay on the renamed session, with the same windows; it is killed at once when none are and the new `main` is in its group, or later by the orphan sweep. If the new `main` was not made, the renamed session (the only holder of the windows) is kept and the attach exits 47.
  - **No view:** a client that sends no `view=` attaches straight to `main`, as before views existed (such clients mirror each other).
- **Closing a tile:** `DELETE /api/pods/{podID}/terminal/views/{viewID}` (editor role, like attaching) runs `kill-session` on that view only (bounded to 15 s, as `status` is to 10 s and **Stop** to 30 s, since a stopped tmux server never answers); the windows live on through `main`. A failure is logged and answered with a generic message (the script's output comes from inside the Pod and is never echoed). It refuses (`409`) a `v-*` session that is not in `main`'s group, since killing a group's last session would close its windows, and never boots a stopped or locked Pod.
- **Orphan sweep:** each view attach (the only code that runs against the Pod's tmux while it is up) kills unattached sessions idle more than 7 days, counted from the latest of last attach (or creation) and last activity: `v-*` views other than its own and `g-*` leftovers, only in `main`'s group (killing them never closes a window), and moved-aside sessions (below) in any group, only of the exact shape `x-<id>-<pid>-<time>` (so a session a user names `x-...` is out of reach), whose idle time also counts from the move (the time in the name) and from the last output in any of their windows (`window_activity`), so a session whose job still prints is kept. Views hold no processes, so until then they cost nothing.
- **When `main` is killed from inside the Pod** (a user or bot runs `tmux kill-session -t main`) while a view still holds the windows:
  - The server and its windows keep running, so `tmux_active` (the green `>_`) stays true and the container stays awake; but `status` reports not running (no `main`), so the tile shows **Start**, and `mode=attach` exits 44.
  - **Start re-anchors:** it re-creates `main` in the surviving view's group (`new-session -t =v-<id> -s main`, which tmux 3.5a allows), so every running window comes back and the view keeps its own current window. A fresh, empty `main` is made only when no grouped view survives.
  - **Stop** works as always: it kills the whole server, windows and views included.
- **A view outside `main`'s group is never attached:** a `v-<id>` session that is not in `main`'s group (left over from before `main` was re-created by a client without views, or made by another process in the Pod) is renamed aside to `x-<id>-<pid>-<time>` (the script's pid keeps two moves of one view in the same second apart; the time stays last) and a fresh view is made. Its windows are not closed at once: they stay reachable inside tmux (its session list), and `x-*` sessions are never closed as views. They are reclaimed by **Stop**, or by the orphan sweep once unattached, with no input or output for 7 days and moved over 7 days ago (an `x-*` session may be the last holder of its windows, so this ends their processes; nothing in Ratchet can reach them, and before the sweep they were kept until Stop however long the Pod ran). If it cannot be moved, or `main` cannot be regrouped, the attach exits 47 and the tile shows a plain message asking to stop and start the terminal.
- **Detach and Stop:** **Detach** closes one tile's connection; its view and every window keep running. **Stop** (`POST /api/pods/{podID}/terminal/stop`) is Pod-wide: it kills the whole tmux server and its process tree, and every terminal tile of that Pod shows **Start**.

### 4.7 Pod Services (`/workspace/etc/services.toml`)
A Pod can declare long-running commands (dev servers, workers) in a file inside the Pod, written by a bot or by hand. There is no editing UI; the API reports the file and its live state, and declares **views** (pages a Webview tile opens full-frame, section 9). Code: `internal/podsvc` (parser), `internal/sandbox/services.go` (supervisor), `internal/server/pod_services.go` (API), `internal/actor/pod_services_tool.go` (bot tool).

```toml
[[service]]
name = "web"                              # [a-z0-9][a-z0-9_-]{0,31}, unique
command = "python3 -m http.server 8000"   # run by bash -c; or an argv list: ["node", "app.js"]
cwd = "/workspace/projects/site"          # inside /workspace (default /workspace)
port = 8000                               # optional: the loopback port it listens on
restart = "on-failure"                    # no | on-failure (default) | always
autostart = true                          # default true
env = { PYTHONUNBUFFERED = "1" }

[[view]]
name = "site"                             # same charset, unique
service = "web"                           # a declared service with a port, or port = 8000
path = "/"                                # default "/"; one leading "/", no scheme or host, not under /__ratchet_preview/
mode = "iframe"                           # iframe (default) | chrome
title = "Site"                            # optional
```

- **Untrusted input, parsed all-or-nothing.** The file is read from inside the running container (as the sandbox user, refused unless it is a regular file before and after a non-blocking `dd`), so a locked encrypted Pod is never read. The control plane parses it strictly (`pelletier/go-toml/v2`, TOML 1.1: linear in key parts, nesting and table count, but quadratic in sibling keys, since each new key is looked up among its parent's earlier entries one by one). Before decoding, checks that never look inside strings bound the input: at most 64 KiB, valid UTF-8, no NUL, no carriage return outside `\r\n`, at most 4096 lines, at most 2048 `=` characters in the file (every key-value pair has one, so this bounds the keys besides table headers, which the line cap bounds; a large ordinary file with 16 services of 48 variables each has about 1000), and per line at most 4608 bytes, 64 `.` and 32 `[` or `{` characters, counted anywhere on the line, quotes included (a rejected line is named with its limit; a long command can be an argv list over several lines, or a script file). A key's separating dots can only be literal `.` bytes on the key's own line (a key segment is a bare key or a single-line string, and only spaces and tabs may sit between a segment and its dot), so no key or table header has more than 65 parts, inline tables spread over lines included. The worst file the checks accept parses in about 20 ms and 16 MB (2048 keys followed by 2000 sibling tables; 64-dot keys filling 64 KiB take about 15 ms); the decoder alone, given anything the checks refuse, stays under about 150 ms and 20 MB (11K sibling keys in a multi-line inline table) (tests and a fuzz target hold every 64 KiB input to 500 ms and 64 MiB). At most two files are decoded at a time; a parse waits for a slot under its caller's context and has 2 s in all (an abandoned decode keeps its slot until it ends, so a slow one never lets more run), 16 services and 32 views, unknown keys rejected, length caps on every string (command 4 KiB, argv 64 items / 16 KiB, env 64 variables of ≤ 4 KiB, `RATCHET_*` names reserved, cwd 512 bytes with no `..` and inside `/workspace`, view path 1 KiB without spaces, control characters or backslashes, a valid URL path that does not resolve (decoded, dot segments cleaned) under the preview host's own `/__ratchet_preview/`, title 128 characters; format and zero-width characters, bidi controls included, are refused in titles, paths and cwd and dropped from every reported message). Any error rejects the whole file: nothing is started from it, a reload leaves running services as they are, and every problem (up to 20, with TOML line numbers, each one line of at most 300 bytes with control characters replaced) is reported to the API and the bot.
- **No new privilege.** A service is one exec in the Pod's container exactly like a bot's background `bash`: user `1000:1000`, the Pod's cgroup limits and network, its own session (`setsid`). The command, cwd, arguments and environment reach the container only as exec environment variables read by fixed scripts (`argv` is rebuilt from `RATCHET_SVC_ARG<i>`, then every `RATCHET_SVC_*` variable is unset before the service runs); nothing from the file is ever pasted into a script or reaches a host shell. The launcher and the wrapper run with the system's PATH and without `BASH_ENV`; the Pod's PATH and `BASH_ENV`, and the service's `env`, are exported only in the service's own subshell.
- **Lifecycle.** When the control plane boots a Pod's container (for any reason) it runs `bootstrap.sh` and notes the boot; the next supervision pass (under the control plane's own context, never a request's) reads the file and starts every `autostart` service (in bash approval mode `all` only when the owner approved this content, §4.3). A read that fails (exec error or timeout) is retried with backoff up to five times; a file with errors is not retried until a reload. Nothing boots a Pod just to run services, and opening a view starts nothing. Encrypted Pods therefore start services only after unlock; locking, auto-lock, reset, reaping and deletion end them with the container.
- **Supervision.** Each launch has a random run id in the wrapper's command line (`bash -c … ratchet-svc:<name> <name> <run>`), and the control plane records the wrapper's pid and start time (`/proc/<pid>/stat` field 22) when it launches it. Liveness is read only from `/proc`: a run is alive while that pid, with that start time, has that command line. A process the Pod forges with the same command line never counts as a run that was launched (its pid or start time differs), killing the real wrapper is seen as an exit even when forgeries remain, and stop and reap act only on the recorded process and its session, so a forgery can neither keep a dead service from restarting nor turn a stop onto another process. Nothing the Pod writes can make a live run look dead. What is not guaranteed: after a Ratchet restart nothing is recorded, so live runs are found by scanning `/proc` for the wrapper's command line (at most 4 candidates per declared name, plus 64 others, listed first), and a process the Pod forged before then can be adopted as the run (it is then supervised like one: when it exits the service restarts). The bot can always kill or stop its own services; the guarantee is only that the supervisor does not start duplicates or lose a run it launched. The wrapper writes `<run> <code>` to `/tmp/ratchet-services/<name>.exit` (through `mktemp` and a rename), believed only for the run it names. Every 2 s (one exec per Pod with running services) the supervisor checks them; while polls fail the interval doubles up to 1 min. Each Pod is supervised in its own goroutine and skipped while its previous pass is still running, so one Pod never delays another. Every exec runs under `timeout -s KILL` (5–12 s) and the control plane gives up 5 s later, so a helper that blocks is killed inside the container rather than left keeping the Pod awake; the scripts open nothing the bot controls in a way that can block (files are read with `dd iflag=nonblock,nofollow`, logs too, written only through `mktemp` and renames or a non-blocking append, and anything that is not a regular file is refused or replaced). API calls that wait for a Pod's supervisor (status, reload, actions) wait under the request's context. A failed launch (the exec, not the service) backs off like a quick failure. States: `stopped`, `starting`, `running`, `backoff`, `failed`, `exited`. On exit the policy decides: `always` restarts, `on-failure` restarts a non-zero exit or a kill, `no` leaves it `exited`. Restarts back off 1, 2, 4, 8, 16 s (capped at 30 s); a run shorter than 10 s is a quick failure and five in a row mark the service `failed` (an explicit start or restart resets the count). Stop sends `TERM` to the service's process group and session and `KILL` to what is left of the session after 5 s; when a wrapper dies, what remains of its session is killed too, at the next poll. That last kill is the one step not tied to the run's identity: once the wrapper's pid is gone, the session is found by its id alone (a member's start time cannot tell an old member from a newer session's), so if the Pod's pid counter wrapped around within one poll interval and a new session leader took that pid and exited, the new session's processes would be killed. That needs on the order of `pid_max` forks in seconds, and reaches only the sandbox user's own processes in the same Pod. A stopped service is not restarted by its policy. Processes that leave the session (`setsid` again) are not tracked, as with background processes.
- **Logs.** Output goes to `/workspace/var/log/services/<name>.log`, with start and exit lines. The wrapper's output passes through `split -b 1MiB --filter`, which appends each chunk with a non-blocking, no-follow `dd` and, when a chunk fills, renames the log over `<name>.log.1`; so rotation happens as the bytes arrive, not at a poll, and a service however fast never holds more than about 2 MiB of log on disk (the Pod's disk quota bounds anything a bot writes elsewhere). A log that is not a regular file (a FIFO, a symlink swapped in) is removed before the next chunk is written, and never read.
- **Reload is explicit** (no file watching): removed and changed services are stopped, new and changed `autostart` services started, unchanged running ones left alone; a change to `restart`, `autostart` or `port` alone takes effect without a restart.
- **Ratchet restart.** As with every container, services outlive the control plane, except in encrypted Pods and Pods without bots, which are reset at startup. Bot background processes in that case keep running but lose their tracking (no exit notice). Services are instead **reconciled**: the first pass over a running container Ratchet did not boot reads `/proc`, adopts live runs (supervising them again, restart counts start at zero), records runs that exited, and starts nothing. A live run the file no longer declares is shown as an orphan until a reload stops it.
- **API** (CSRF-checked like every POST):
  - `GET /api/pods/{podID}/services` (any member; the full status below for the owner only, like Preview, since it names ports and quotes the Pod; anyone else gets what the `pod_services` event carries): `container_running`, `locked`, `config_found`, `config_error`, `config_known`, `config_loaded_at`, `services` (definition without env values, which are listed by name only, plus state, pid, `started_at`, `last_exit_code`, `restarts`, `next_restart_at`, `message` (one cleaned line of at most 200 characters), `log_path`) and `views` (with the port resolved). It never boots the Pod: for a sleeping Pod it returns the last file read since Ratchet started with every service stopped (`config_known: false` when there is none); a locked Pod returns `locked: true` and nothing else, and an encrypted Pod's file is forgotten when its container goes.
  - `POST …/services/reload`, `POST …/services/{name}/start|stop|restart` (editor, like the terminal's start and stop): reload, start and restart boot a sleeping Pod (which runs its autostart services too); stop never does. In bash approval mode `all` they need the approved file (§4.3). `404` unknown service, `409` Pod not running or file not approved, `422` file errors, `423` locked, `503` busy (a parse or the Pod's lock outlasted the request). The owner gets the full status, in success and error bodies; anyone else gets only what the `pod_services` event carries (each service's name and state, and views' names, titles and modes) and generic error text, since definitions, messages and file errors can quote the Pod.
  - `GET …/services/{name}/logs?tail=1..1000` (owner): the log's last lines (at most 256 KiB); never boots (`409`).
  - `GET /api/pods` carries, on each running Pod's entry, an optional `services_summary`: the same live part any member gets (the `pod_services` event's shape: `pod_id`, `container_running`, `config_known`, `config_invalid`, `services` as `{name, state}`, `views` as `{name, title, mode, service}`), taken from the supervisor's cache of its last tick or status read for the container the entry's `vm_status` names. It never execs, boots or waits on a busy Pod, and the list's own tenant filter decides who sees it. It is omitted for a locked or stopped Pod, a container the supervisor has not seen yet, or when nothing is cached; the web UI takes a summary as a Pod's services snapshot instead of its own `GET …/services` and falls back to that GET without one. An owner's Webview tile still reads the full status (ports and paths) once it needs to show a view.
  - SSE `pod_services` (Pod members): `{pod_id, container_running, locked, config_known, config_invalid, services: [{name, state}], views: [{name, title, mode, service}]}` whenever a service's state or the declared views change. It is one payload for every member, so it carries per service only its **name and state**: no pid, start time, exit code, restart count or next restart (those say what the Pod's processes are doing, and are the owner's: the owner's UI fetches the full status again, debounced, after each event), and no definitions (commands, cwd, env names, ports, paths), messages, logs or error text (messages can quote the Pod's output, so only the owner's GET carries them). **View names and titles are the one text from the file every member sees** (a name is `[a-z0-9][a-z0-9_-]{0,31}`; a title of more than 128 characters or with control or format characters, U+2028 and U+2029 included, makes the file invalid rather than being cleaned): a member who is not the owner needs them to open and restore Webview tiles (section 9). A file with errors carries no views (`config_invalid`); `views` is empty until the file is read (`config_known: false`).
- **Idle reap.** A running service is a user process, so it keeps its Pod awake (section 3); this is also what keeps a Pod awake while a Webview tile shows one of its views: the tile adds no activity of its own.
- **Bot tool** `pod_services` (§6).

## 5. Per-User LLM Routing, Onboarding & `Qwen4-35B-A3B` Optimization

Each user account manages its own OpenAI-compatible LLM endpoints (`llm_endpoints`), models (`llm_models`), Account Default model (`user_settings.default_llm_model_id`), and optional Account Default Vision Model (`user_settings.default_vision_llm_model_id`) through the Web UI (**Account Menu → Models & Endpoints**, and the first-login onboarding modal) or the `ratchet llm` CLI. Endpoint API keys and custom headers are write-only and encrypted at rest using AES-256-GCM with `<DataDir>/auth/secrets.key` (`internal/secrets`), never exposed to Pod containers or API responses. Accounts without a usable default model (`llm_ready: false`) are gated (onboarding modal, persistent banner, disabled composers, and `409 Conflict` on chat/compaction/prompted-task/secret/webhook endpoints) until a model is configured. Bots inherit their owner's Account Default (and Account Default Vision Model for image turns) unless pinned to a specific model (tasks inherit from their parent bot), and fail closed with a clear error notice + quick-fix action if their model or Account Default is deleted, disabled, or revoked. Administrators can share their own enabled models by reference (`user_llm_grants`) either on single-use invite links (`auth_bootstrap_tokens.granted_llm_model_id` / `granted_vision_llm_model_id` so invitees skip onboarding; falling back gracefully to onboarding if the model or inviting admin is unavailable at acceptance) or directly with existing users via **Models & Endpoints → Share** (`/api/account/llm/models/{id}/grants`) and `ratchet llm grant`/`revoke`/`grants`; grantees see only display name, capabilities, and `@admin` attribution, never endpoint URLs/keys/probe errors, and revocation takes effect immediately (including mid-turn) with scoped `account_llm_updated` SSE updates. Server-wide `RATCHET_LLM_*` environment variables are imported once on upgrade into the first active admin's account (with grants to existing users via `user_llm_grants`) and are never used as a runtime fallback.

### 5.1 Per-Endpoint Slot Scheduler & Multi-Tenant Fairness Across Pods
- `internal/llm.Router` maintains a **per-endpoint Priority + Start-Time Fair Queueing (SFQ) Semaphore** (configured per endpoint via `max_concurrent`; `0` auto-defaults to `1` for local/private endpoints to match `llama.cpp --parallel` and `4` for public HTTPS endpoints), with SSRF validation at save time and dial time (admins and flagged users may reach private/LAN/loopback URLs; non-admins are limited to public `https://`; cloud metadata and IPv6 transition ranges are blocked for everyone):
  1. **P0:** Interactive UI turns (and UI `Stop` cancels the upstream HTTP stream immediately).
  2. **P1:** Intra-pod `bot_message` and `process_event` wakeups.
  3. **P2:** Inbound `webhook_event` and `timer_event` wakeups.
  4. **P3:** Background compaction passes.
- Within each priority tier, turns are ordered by per-user virtual start time (`UserID` tracked on every `ChatRequest`) so multiple concurrent users receive interleaved, fair GPU turns rather than strict FIFO starvation.
- **Per-User Resource Quotas:** Each user (with optional instance defaults via `RATCHET_DEFAULT_USER_MAX_*`) can be capped on `max_pods` (enforced at Pod creation, `429`), `max_running_pods`, `max_total_cpus`, and `max_total_memory_mb` (enforced before booting a Pod container in `internal/sandbox/quota.go`; the check takes the Pod's place in the quota at once, so Pods started at the same time cannot exceed it together, and a start that fails gives it back; a Pod keeps its place until its container is known to be gone, by the container's name, its label `ratchet.pod-container` and its id, so one that the engine does not remove, or that someone renamed, still counts; a removal that has begun is not cut short by a client that leaves; after a restart of Ratchet the containers still running are counted before the first start is admitted; the idle reaper takes these Pods over, and counts again if the first count failed, so an idle one gives its place back). Raising the CPU or memory limit of a Pod that runs is checked in the same way, and takes its place at once: over the quota, `PUT /api/pods/{id}` answers `429` with the reason and saves nothing of the request. A `cpu_limit` or `memory_limit_mb` that is missing in a request, or equal to what is stored when the request arrives, is not changed by it, also if another request stores a new one at the same time. Requests that change a limit of the same Pod run one after another, so one can wait while the engine is slow, and all that it asks for is stored together, after the engine has applied the limits: an approval policy in the same request is in force only then, and until then a later change of the policy can wait too. A request that changes no limit is stored without waiting for them, with its approval policy; only its answer can take until the engine is done. If the client leaves before its request is saved, nothing is saved, unless the request sets the approval policy. The reason names the other Pod that is in the way only to the quota's owner, in this answer and in their terminal; an editor of a shared Pod, a bot, an import and the log read "another Pod of its owner". Lowering one is always allowed, also when the Pod is still over a quota that became smaller. The limits of a stopped Pod are saved as they are and checked when it starts, those of a restored archive too (its container is replaced). New limits of a Pod that runs are applied first and stored then: if the engine does not take them the answer is an error and nothing is stored, and if they cannot be stored the container gets its old ones back. If those cannot be sent at that moment, because 16 other changes are open at the engine or it does not answer, or if the container had no cap at all, they are put back later in the way described below for a late change; if the engine refuses them, the container goes on with the new ones, with a warning in the log, and counts with those. A container starts with the limits that are stored at that moment, also if it is started by a turn that knows the Pod from before they were changed. If they cannot be read, it starts with those that the caller knows, within the quota, with a warning in the log, and gets the stored ones at the next use or reaper pass at which they can be. A change of limits that Ratchet gave up on can still be carried out by the engine later, so the request is left to go on (for an hour at most), and the Pod counts with the larger of old and new until the engine has answered it (or 30 s have gone by, if the connection broke) and the container was looked at after that: at the next use of the Pod, or by the reaper. Until the engine has answered, no other change is sent for that Pod: the settings answer at once that it is to be tried again later, or, if the container is idle, it is replaced by one with the new limits. At most 16 changes are open at the engine for all Pods together; one more waits for 5 s and is then refused in the same way. The request, also one for the crypt helper of an encrypted Pod, ends when the container is known to be gone (a reset, a delete, the idle reaper) and when Ratchet stops; a container that the engine does not remove keeps it. When the engine is done with a late change the container is looked at. If it never got the new limits nothing is changed. If it did, it gets the limits back that are stored for the Pod at that moment or, where the Pod has none, the cap that it had before, as if they were changed to that: an idle one that cannot get them while it runs is replaced. If the change cannot be sent because 16 others are open, or the stored limits cannot be read, that is tried again at the next use or reaper pass, without a wait. A container that had no cap at all cannot lose the late one while it runs: it keeps it, with a warning in the log, until it is idle, and is then removed, so that the next one starts without. One for which the limits are over the quota meanwhile, or whose engine refuses, goes on with what it has, with a warning too, until its limits are saved again, also the same ones, or it is replaced. A restart of Ratchet in between forgets that a change is under way, so the container keeps it for as long. A container counts with the limits it really has. CPUs count in the steps that Podman keeps them in (1/100000), rounded down. A limit is at most 8192 cores or 64 TiB, also when the operator sets no maximum: `PUT` and `POST` answer `400` to more (as they do to an invite, or a change of a user's quota, above the same bounds; a larger quota stored before there were bounds goes on, bounded, and does not hinder other changes of the user; a `RATCHET_DEFAULT_USER_MAX_*`, `RATCHET_POD_MAX_*` or `RATCHET_POD_DEFAULT_*` above them is lowered to them with a warning at the start, a default for a Pod above the maximum for one to that maximum, and one that is negative or not a number counts as not set), an import leaves such limits out with a warning, and a Pod that has them stored is not started. A smaller user quota acts on the next start or raise; it stops nothing that runs. A start or a raise is refused, too, if the owner's quota cannot be read.
- **Pods without a limit under a quota:** a Pod with no CPU limit whose owner has a CPU quota starts with a cap of what their other running Pods leave of it, and the same holds for memory, each by itself (the operator's default per Pod counts as the Pod's limit; the operator's maximum per Pod does not: the cap is the smallest of it, what is left and what the engine's host has, so with a quota of 2 CPUs and a maximum of 4 a Pod alone starts with 2; without a quota for it the resource is capped at the maximum, or not at all). The operator's maximum and default for a Pod count as at most what the engine's host has, found as below, with a warning in the log for each that is above it: a larger number of CPUs would keep Docker from making the container. A limit of the Pod's own is not lowered to that, only to the operator's maximum as it is written; Docker makes no container with more CPUs than its host has, so the start or the change of the settings then fails with an error that names that number and the limit as it was set, before the engine is asked if it says that it is Docker and what its host has, and a running Pod goes on with what it had (Podman takes any number, and both take any amount of memory). So its real cap depends on what else the owner runs: alone it gets, and takes, all of the quota, and their next Pod is then refused with `429` until the first one stops or gets a limit. It is refused itself if less than 0.01 CPU or 128 MiB is left: an engine accepts no less CPU, and with less memory the bootstrap, git or a package installation would be killed. A host with less than 128 MiB is refused in the same way, with a reason that names the host and not the quota. A CPU cap is never above the number of CPUs of the engine's host, more than which Docker refuses (`NCPU` of `GET /info`), and a memory cap never above that host's memory (`MemTotal`). If `GET /info` fails or leaves one of them out, the last value that the engine told counts, so one failed request lowers no cap. Only if it never told one since Ratchet started, the CPUs and the memory of the host that Ratchet runs on count (64 TiB if that memory cannot be read), and the engine is asked again after 30 s. An answer is kept until Ratchet restarts, so a host that was given more CPUs or memory needs a restart of Ratchet to count with them. So a quota above it, such as a large number meant as no limit, is not used up by one Pod. The cap is fixed at the start, takes its place in the quota like a limit, and does not grow when other Pods stop; the next start makes a new one. The stored settings stay `0`. While the Pod runs, `GET /api/pods`, `GET` and `PUT /api/pods/{id}`, and the VM status carry the caps as `quota_cpu_cap` and `quota_memory_cap_mb`, and the Pod settings show them beside the limit fields, also in a dialog that is open while they change (the VM status event, and `account_quota_updated` when an admin changes the user's quota); `cpu_limit` and `memory_limit_mb` of the VM status are what the container really has. Changes to a running Pod never remove such a cap: a limit that is set replaces it (more than the cap is a raise), and a limit that is cleared becomes a cap of its own amount and what is left at that moment, without a restart. **Containers that run without a cap although their owner has a quota** (from before Ratchet capped them, or from before the owner had one) are not stopped: each counts as all of the quota, so no other Pod of the owner starts or is raised (the `429` says so), until it stops or gets a limit, which may be any up to the whole quota; it is capped at its next start.
- **An engine that does not answer:** a reset, a delete, a new workspace, new limits and the removals of a start go on for 30 s after their client left, so nothing is left half removed, and end then. If the client stays they wait for 2 minutes in all, however many steps they have, and a volume being created gets 30 s more. The time that a reset, delete or new workspace waits for another operation on the same Pod counts too, so requests that were given up do not add up. New limits also wait for a start of the Pod that is in progress, for as long as that takes; their 2 minutes begin after it. Every question to the engine (inspect, list, top, stats) is given up after 30 s. A start is not bounded as a whole: its image can take long to pull or build. What could not be removed stays known and counted, and the reaper tries again.
- **Token Usage Ledger (`llm_usage_events` + `llm_usage_daily`):**
  - `internal/llm.Router` records one ledger row per call that reaches an upstream endpoint across all seven routed `CompleteStream` call sites with distinct purposes: `turn` (`internal/actor/actor.go`), `compaction` (`internal/compaction/compaction.go`), `vision` (both Goldeneye fallback sites in `internal/actor/tools.go` and `internal/server/server.go`), `task_title` (`internal/actor/task_metadata.go`), `voice_summary` (`internal/actor/voice_stream.go`), and `tts_text` (`internal/server/tts.go`). `TestModel` probes and the personal-key imagegen vision path are not recorded; calls refused before dispatch (such as revoked grants, disabled models, or pre-dispatch cancellations) record nothing.
  - Each row stores **counts and IDs only** (`spender_user_id`, `endpoint_owner_user_id`, `endpoint_id`, `llm_model_id`, `bot_id` [parent bot ID for child tasks], `task_id`, `purpose`, `priority`, `prompt_tokens`, `completion_tokens`, nullable `cached_prompt_tokens`, `estimated`, `duration_ms`, UTC `day`, UTC `created_at`) with **no cascading foreign keys** and **no prompts, completions, display names, bot names, or Pod names**, so history survives grant revocation, re-grant, model/endpoint/bot/Pod deletion, and `ResetPodHistory`, and remains readable for encrypted Pods. Model and bot labels are resolved at read time (`"unavailable model"` when access was revoked or a shared model/endpoint was disabled, `"deleted model"` / `"deleted bot"` when gone; locked encrypted Pods redact bot/Pod names).
  - **Cached tokens & estimation:** Streamed and non-streamed responses parse cached prompt tokens defensively across OpenAI-compatible `usage.prompt_tokens_details.cached_tokens` (plus `prompt_cache_hit_tokens` / `cache_read_input_tokens`) and `llama.cpp` `timings.cache_n`; absent means unknown (`NULL`), distinct from an explicit `0`. Cached prompt tokens are already included in `prompt_tokens` and counted at full weight in totals (`prompt_tokens + completion_tokens`). Endpoints omitting usage — and calls cancelled or errored mid-stream after reaching the endpoint — record estimated counts (`estimated = true`, ~4 UTF-8 bytes/token plus a fixed `765` tokens per image attachment rather than base64 byte length).
  - **Hot-path isolation & 30-day UTC daily rollups:** Ledger inserts flow through a bounded non-blocking async batch writer (512-event buffer, batches of up to 32 rows or 250 ms flush interval, flushed on `Router.Close()`) so SQLite write contention or write errors never slow or fail a model call (on a hard `SIGKILL` crash, at most the unflushed ≤250 ms / buffered RAM window can be lost). Raw rows are retained for 30 UTC days and then rolled into permanent daily totals in `llm_usage_daily` per `(day, spender, model, bot, purpose)` by a transactional, idempotent startup + hourly job.
  - **Own-usage & owner shared-usage views:** Users inspect their own spend (by model, bot, purpose, and UTC day, including active grant quota progress) via `GET /api/account/llm/usage` (per-user 30/min rate limit, 5 s query timeout returning `503`), **Account → Models & Endpoints → My Usage**, and `ratchet llm usage`. Model owners inspect grantee spend on models they own via `GET /api/account/llm/shared-usage` (sharing the same rate limit and query timeout), **Account → Models & Endpoints → Shared Usage**, and `ratchet llm usage --shared`; the owner view groups strictly by model, grantee, and purpose, excludes the owner's own calls, and never exposes grantee bot names, task IDs, or Pod names.
- **Grant Token Budgets, Durable Budget Pause & Owner Threshold Notices (`user_llm_grants` + `bot_budget_pauses` + `llm_budget_notices`):**
  - **Grant limits:** `user_llm_grants` carries an optional `token_limit` (`0` = unlimited, capped at `1e15`) and UTC calendar `budget_period` (`"day"` or `"month"`). Only the model's owning active administrator may set, raise, lower, or clear a grant's budget via **Account → Models & Endpoints → Share**, `POST /api/account/llm/models/{id}/grants`, `PUT /api/account/llm/models/{id}/grants/{userID}`, or `ratchet llm grant --budget <spec>` (e.g., `500k/day`, `2m/month`, `unlimited`). The model owner's own use of their model is never limited. Period spend is keyed on `(spender_user_id, llm_model_id)` across `llm_usage_daily` + `llm_usage_events`, so revoking and re-granting never resets consumed tokens and history survives revocation.
  - **Reserve-and-settle enforcement (`internal/llm/budget.go`):** Every routed purpose (`turn`, `compaction`, `vision`, `task_title`, `voice_summary`, `tts_text`) counts against the grantee's grant budget with cached prompt tokens weighted at 100%; `TestModel` probes are not counted. Before entering an endpoint's SFQ scheduler slot, `Router` resolves live access, checks settled spend, and atomically reserves `estimated_prompt + max_tokens` per `(spender, model)`. If settled spend already meets or exceeds `token_limit`, the call is refused immediately with `*model.GrantBudgetExceededError` (`PauseReason: "exhausted"`, wrapping `model.ErrGrantBudgetExceeded`, which intentionally never triggers task fallback to the parent's model) and never reaches the upstream endpoint. At most one in-flight call may overshoot `token_limit` (bounded by its `max_tokens`): a reservation is admitted only when `reserved == 0` or `used + reserved + estimated <= token_limit` (saturating arithmetic). When `used < limit` but headroom is temporarily held by an in-flight call, additional calls for that grantee wait **outside** the endpoint SFQ slot (so a grantee can never occupy endpoint concurrency slots or delay the owner or other grantees), capped at `32` concurrent waiters per `(spender, model)` (`maxBudgetReserveWaiters`), bounded to `30 s` (`defaultBudgetReserveWaitTimeout`), and woken by in-flight reservation settle/cancel or any grant/budget/model change. A monotonic per-grant generation counter sampled before reading grant/spend state eliminates lost wake-ups, all SQLite spend queries run outside the grant mutex, and on every wakeup live user, grant, model/endpoint enabled flags, base URL, and tool support are re-verified (failing closed on revocation or disable, while passing context cancellation/deadlines through verbatim without wrapping into `BotModelUnavailableError`). Exceeding the waiter cap or the 30 s wait timeout refuses with `*model.GrantBudgetExceededError` (`PauseReason: "in_flight"`). Each budgeted upstream call is also bounded to at most `30 m` (`defaultBudgetReserveMaxHold`) so a permanently hung or trickling stream cannot hold a reservation forever: when that cap expires, the call aborts, settles estimated spend, and releases the reservation. Budgeted calls settle by writing their ledger row synchronously before releasing the reservation (falling back to an in-memory period counter if SQLite fails) and evaluate threshold notices against the UTC period of the call's completion timestamp. Hostile/broken endpoints returning negative, out-of-range, malformed, all-zero, or zero-prompt (with non-empty messages on a budgeted granted call) token counts fall back to the local estimator.
  - **Durable budget pause & automatic resume (`internal/actor/budget_pause.go`):** When a bot or child task turn hits `ErrGrantBudgetExceeded` (non-turn helpers like background compaction, task titles, voice summaries, and vision fallback degrade quietly instead of pausing), the actor persists a `bot_budget_pauses` row (counts, IDs, `purpose` = `"chat"` | `"vision"`, and `pause_reason` = `"exhausted"` | `"in_flight"`; `model_label` is resolved at read time per viewer so non-owner Pod collaborators see `"shared model"` rather than private model names), remembers the refused call's estimated reserve (`ReserveNeeded`) in memory for `in_flight` pauses, transitions the bot to durable state `paused_budget`, cancels any stray pending bash approval so approval cards never hang, parks the turn's mailbox event(s) as `paused_budget` (using a synthetic continuation row whenever `iter > 0` or an approved bash command already ran at `iter == 0`, preserving `ApprovalWakeSource` and `ApprovalRequester` across both peer and coalesced machine+peer turns so approved commands run once and cross-bot relays survive pause/resume), and shows a pause card naming the model, honest reason ("model budget reached" vs "model budget held by running calls"), and UTC reset time. A bot receives at most one timeline pause notice per pause episode (`(model, pause_reason)`): an episode ends when an LLM call succeeds, the turn finishes via Stop or another error, the pause clears because the model became unavailable, or the bot ends (with an exact-body last-message fallback only on cold post-restart state). While paused, cron ticks advance `next_run_at` without looping, one-shot timers defer to `reset_at`, webhooks and coalesced monitor notices park without waking, and new user messages fail fast (`429 Too Many Requests` in HTTP; permanent refusal in Matrix). Raising or clearing the budget, switching the bot's (or parent's) chat or vision model (updating `llm_model_id`/`purpose` and clearing `inFlightReserveNeeded` if the new model is itself over budget or `in_flight`), unlocking an encrypted Pod, an in-flight reservation settling/cancelling (which triggers a `(spender, model)`-scoped sweep immediately), or the UTC period rolling over (checked by a startup + 15 s sweeper against the paused `purpose`'s resolved model, counting **both** settled spend and in-flight reservations via `CheckBudgetHeadroom` against the bot's remembered `ReserveNeeded`, or holding `in_flight` pauses whenever `reserved > 0` if unknown after restart) resumes the bot automatically without a daemon restart; archived bots, closed tasks, and bots being ended via `EndBot` are never woken. Several can look at one pause at once (a raised budget, a sweep, the bot's own turn), so a pause is ended or refreshed only if its row is still as it was read; otherwise it is read and checked again, and a copy of a pause that has ended is never stored. The `bot_budget_pause` event is made from the row as it is when the event is sent, one at a time per bot, so the last event always agrees with the row. A pause that waits for running calls is checked once more when its row is stored (or is moved to another model), since a call that ended just before found no row to wake. The remembered `ReserveNeeded` belongs to one pause (by `paused_at`). The pause row and the parked events end in one transaction; while the row cannot be read the bot runs nothing, so that newer events do not overtake parked ones. `ratchet doctor` counts events that an older version left parked without a row (`parked-events`).
  - **Owner threshold notices:** Crossing **80%** (`warn80`) and **100%** (`limit`) records a deduplicated row in `llm_budget_notices` once per `(grantee, model, period_key, threshold)` (resetting if the owner raises/clears the budget or changes period mid-period) and notifies the owner via scoped SSE `llm_budget_notice` toast, live Account menu / Shared Usage tab badge, and encrypted Android push (`PushNotifier.NotifyUserEvent`), with no inbox messages and zero bot or Pod identifiers.

### 5.2 `Qwen4-35B-A3B` Reasoning & Grammar Handling
- **`reasoning_content` Handling:** Streamed live to the UI in a collapsible "Thinking" section and saved in SQLite, **stripped from completed prior turns** when constructing subsequent prompts so reasoning traces don't bloat context.
- **Output Token Headroom:** Generous `max_tokens` (`8192` default) + optional per-bot `reasoning_effort` (`low` | `medium` | `high`) so reasoning never starves `content` or `tool_calls`.
- **GBNF-Safe Tool Schemas:** Flat JSON objects, primitive fields, and non-empty static `enum` arrays compatible with `llama.cpp`'s constrained grammar compiler.

### 5.3 KV-Cache-Preserving Two-Tier Compaction

> [!TIP]
> **Prefix Stability for `llama.cpp`:** Keeping `[Static System + Pod Roster + Skills Index + Pinned MEMORY.md]` $\rightarrow$ `[Latest Checkpoint]` $\rightarrow$ `[Append-Only Recent Messages]` byte-stable between compactions lets `llama.cpp` reuse its KV prefix cache across sequential tool calls in a turn.

1. **Tier 1 — Pod-Scoped Tool Output Spilling (>12 KB):**
   - Oversized command outputs and fetched web pages (`web_fetch`) spill to `/data/blobs/<pod_id>/<blob_id>.txt`; inline context keeps head + tail + blob reference (ACL-checked against the bot's `pod_id` on read).
2. **Tier 2 — High/Low Watermark Structured Compaction (80% $\rightarrow$ 50%):**
   - Triggered at 80% of `context_window` less the reply's `max_tokens` (the estimate counts exactly what the prompt sends, tool schemas included, or the provider-reported `prompt_tokens` when larger), compacting older messages down to ~50% (two thirds of it a verbatim tail that always keeps the latest turn) using a structured template (`Objectives`, `Pod Workspace & Infra State` with exact paths/SHAs/IPs/contexts, `Decisions & Findings`, `Peer Bot Handoffs`, `Archive Pointers`).
3. **Lossless Recall (`MEMORY.md` + Pod/Bot-Scoped FTS5):**
   - Full raw history stays forever in SQLite `messages`, searchable via `search_transcript` (strictly filtered by `bot_id` / `pod_id`), paired with pinned notes in `/workspace/bots/<name>/MEMORY.md`.

---

## 6. Core Tool Suite, Web Research & Extensible Skills (Pod-Scoped)

Every tool executes strictly within the calling bot's **Pod**:

| Tool | Purpose & Flat Parameters |
| :--- | :--- |
| `bash` | Execute shell commands in this Pod's `ratchet-pod-<slug>` container. Params: `command`, `cwd`, `wait_seconds`, `background`, `notify_on_exit`. |
| `read_file` | Read line-numbered text from this Pod's `/workspace`, read-only global `/opt/ratchet/skills`, or this Pod's `/data/blobs/<pod_id>/<id>` (automatically routing raster images to `view_image`). Params: `path`, `start_line`, `end_line`. |
| `view_image` | Visually inspect a raster image (`PNG`, `JPEG`, `GIF`, `WebP` up to 10 MiB) inside this Pod's `/workspace` using the active vision model without bloating persisted SQLite chat rows. Params: `path`, `detail`. |
| `shader_screenshot` | Render one frame of a bot's GLSL ES 3.00 `mainImage` shader file (§6.6) on the CPU inside this Pod at `iTime = time`, and return the compile log (with the file's own line numbers), frame statistics as text, and the image to the vision model; the PNG is saved under `/workspace/screenshots/shaders/`. Params: `path`, `time`, `width`, `height`, `output_path`, `timeout_seconds`. |
| `shader_filmstrip` | Render several moments of the same shader into one labelled image (rows of 4, each frame titled `t=<seconds>s`) with per-frame statistics and a frames differ/identical hint, so a model can judge motion. Params: `path`, `times` (comma-separated) or `start`/`end`/`count`, `width`, `height`, `output_path`, `timeout_seconds`. |
| `shader_view` | Show the Pod's owner a live, animated view of the same kind of shader file (§6.6, "Live view") at their own graphics card, in a Webview tile, reloaded within a second of every save: writes Ratchet's viewer into the Pod, declares (or updates) its service and one `[[view]]` per shader in a Ratchet-managed block of `/workspace/etc/services.toml` (the rest of the file is kept byte for byte), reloads and starts the service, and returns the view's name. Needs the install's preview wildcard domain (else it says so and changes nothing). Params: `path`, `name` (default `shader-<file stem>`), `remove`. |
| `generate_image` | Generate or edit an image via the user account's OpenAI-compatible image pipeline (`/images/generations` & `/images/edits`) and save it to this Pod's `/workspace` (when `goldeneye_uv_texture=true`, automatically supplies a canonical Go-rendered `1024×1024` `GOLDENEYE_UV_V1` reference template with `input_fidelity="high"` on supported GPT image models, then detects facial landmarks, strips any clothing/collar, and PCHIP-warps the output into exact `GOLDENEYE_UV_V1` mesh alignment). Params: `prompt`, `output_path`, `reference_image_path`, `size`, `goldeneye_uv_texture`, `apply_to_my_avatar`. |
| `configure_avatar` | Inspect (`action: "get"`) or customize (`action: "update"`) the bot's own shader avatar head (`avatar_head` = `ratchet` \| `goldeneye` \| `cyber`) and `avatar_config` JSON — non-destructively merging Ratchet keys (color themes, custom hex beam colors, head/torso morphs, chest plate styles & icons, inline/`/workspace` SVG chest emblems) with Goldeneye keys (presets, skull shape, eye color, AI-painted UV texture, and optional `auto_align_texture` landmark registration) so switching heads never destroys either config. Params: `action`, `avatar_head`, `ratchet_theme` (`random` or one of the 8 themes), `primary_color` / `secondary_color` / `accent_color` / `highlight_color` (`#RRGGBB` or `clear`), `head_shape`, `torso_shape`, `head_width` / `head_height` / `jaw_width` / `eye_scale` / `crown_scale` / `shoulder_width` (clamped `0.65..1.45`), `chest_style`, `chest_icon`, `chest_svg` / `chest_svg_path`, `title`, `goldeneye_preset`, `goldeneye_shape`, `eye_color`, `texture_path`, `auto_align_texture`. |
| `write_file` | Create, overwrite or append to a file in this Pod's `/workspace`. Params: `path`, `content`, `append`. Asks for control files in the approval modes `rules` and `all`. |
| `edit_file` | Exact string replacement in this Pod's `/workspace`. Params: `path`, `target`, `replacement`. Asks as `write_file` does. |
| `manage_process` | List, read logs of, or kill background processes in this Pod's container. Params: `action` (`list`, `logs`, `kill`), `proc_id`, `tail_lines`. |
| `pod_services` | Inspect and control the Pod's services declared in `/workspace/etc/services.toml` (§4.7). Params: `action` (`status`, which never boots the Pod, `reload`, `start`, `stop`, `restart`, `logs`), `name`, `tail_lines`. |
| `web_search` | Search the web via the configured `d.rymcg.tech` SearXNG JSON API (omitted from the tool list when no SearXNG URL is configured). Params: `query`, `categories`, `time_range`, `limit`. |
| `web_fetch` | Fetch an HTTP(S) URL and extract clean Markdown/text (with automatic Tier 1 blob spilling for large pages). Params: `url`, `format` (`markdown`, `text`, `raw`), `max_chars`, `offset`. |
| `send_bot_message` | Send orders or replies on the user's behalf to another bot in the same Pod (`to_bot: "<name>"`), or across Pods (`"<pod>/<name>"`) only when permitted by privileged-Pod ACLs. Params: `to_bot`, `message`. |
| `memory_update` | Read or update `/workspace/bots/<name>/MEMORY.md` in this Pod. Params: `action` (`read`, `write`), `content`. |
| `search_transcript` | FTS5 search or sequence/blob read over this bot's lifelong history. Params: `query`, `start_seq`, `limit`, `blob_id`. |
| `schedule_wake` | Manage one-shot timers or cron wakeups for this bot. Params: `action` (`create`, `list`, `cancel`), `delay_seconds`, `cron_expr`, `prompt`, `schedule_id`. |
| `ask_questions` | Present an interactive multiple-choice question or multi-step interview wizard in the Web UI and durably suspend the turn (`waiting_input`, releasing the Pod container hold) until the user submits answers. Flat GBNF-safe params: `title`, `question`, `options`, `multi_select`, `allow_other`, `questions_json`. |
| `request_secret_file` | Ask the user for a secret that must be written to a file inside `/workspace` **without ever exposing its value to the LLM, SQLite transcript, SSE, or logs**. Preflight-checks the target path, permissions, and overwrite intent, then renders a password-obscured Web UI card whose value is written server-side with mode `0600` via stdin; the transcript stores only non-sensitive metadata (`secret_prompt` / `secret_response`). |
| `request_secret_env` | Ask the user for a secret that must land in this Pod's `.env` **without exposing its value to the LLM, SQLite transcript, SSE, or logs**. Preflight-checks the `.env` filename, syntax, writability, and existing-variable overwrite intent, then performs a lossless, comment-preserving upsert with `0600` mode. Renders the same password-obscured, zero-exposure Web UI card as `request_secret_file`. |
| `flag_alert` | Raise a prominent pinned banner plus an inline chat card that **requires explicit user dismissal** (`POST /api/bots/{botID}/alerts/{alertID}/dismiss`) before it clears. Mandatory whenever a secret is accidentally exposed in thinking, tool output, or chat context, so the user is always forced to acknowledge and rotate the leaked credential. |

### 6.1 Web Research (`d.rymcg.tech` SearXNG + `web_fetch`)
- **SearXNG Integration (`web_search`):** Configured via `RATCHET_SEARXNG_URL` (e.g., an internal Docker URL or `https://search.d.rymcg.tech`, plus optional `RATCHET_SEARXNG_AUTH_HEADER` if protected). Calls SearXNG's `/search?format=json` endpoint and returns compact structured results (`title`, `url`, `snippet`, `engine`, `published_date`) sized cleanly for `Qwen4-35B-A3B`.
- **Graceful Degradation:** When `RATCHET_SEARXNG_URL` is unset, `web_search` is omitted (so the model never wastes tool calls on an unconfigured backend); `web_fetch` remains available for reading direct URLs, and users can also plug in any third-party search provider as a skill.
- **Clean Page Extraction & Safety (`web_fetch`):** Executes from the Control Plane (so reading docs/articles doesn't even require waking a sleeping Pod's container), strips boilerplate HTML into readable Markdown (readability + HTML-to-Markdown), caps inline output (spilling large pages to `/data/blobs/<pod_id>/`), and blocks requests to loopback/link-local/private control-plane networks (SSRF protection) unless explicitly allowlisted.

### 6.2 User-Installable Skills (`SKILL.md` Standard)
Ratchet adopts the portable `skills/<name>/SKILL.md` format (YAML frontmatter with `name` and `description`, plus Markdown instructions and optional `scripts/` or `references/`), so existing skill repos (such as `EnigmaCurry/agent-skills`) drop straight in:

- **Layered Discovery & Precedence (highest wins on name collision):**
  1. **Bot-local:** `/workspace/bots/<bot-name>/skills/<name>/SKILL.md`
  2. **Pod-local:** `/workspace/skills/<name>/SKILL.md` (persisted in `ratchet-ws-<pod_slug>`, isolated to that Pod)
  3. **Global (Control Plane):** `/data/skills/<name>/SKILL.md` (bind-mounted read-only at `/opt/ratchet/skills/` inside Pod containers)
  4. **Built-in (embedded):** `internal/skills/builtin/<name>/SKILL.md` exposed at `/opt/ratchet/builtin-skills/<name>/SKILL.md` (served directly by `read_file` without waking a Pod and also copied into `ratchet-sandbox`, overridable by any higher layer and disableable per Pod or Bot via `disabled_skills`)
- **Progressive Disclosure (KV-Cache Friendly):** Only each active skill's `name`, `description`, and path appear in the bot's static system prompt (`Skills Index`). Full `SKILL.md` bodies and reference docs are read on demand via `read_file`, keeping idle prompt overhead tiny and the KV prefix byte-stable.
- **Installation & Management:**
  - Users can install skills from a Git repository URL (supporting multi-skill repos with a `skills/` subdirectory) or local directory via the Web UI (Global Settings or Pod Settings `[⚙]`), or drop/clone folders directly into `/workspace/skills/` inside a Pod.
  - Each Pod or Bot can enable/disable specific global skills (e.g., exposing an infra/deployment skill only to `d-rymcg-infra` bots).
  - Skill scripts execute inside the calling bot's Pod sandbox (`bash`), inheriting that Pod's `/workspace` and env vars while remaining strictly isolated from other Pods and Control Plane secrets.

### 6.3 Interactive Interviews (`ask_questions`) & Visual Media
- **Durable Zero-Cost Turn Suspension (`ask_questions`):** When a bot calls `ask_questions` (either with flat `question` + `options` for a quick multiple-choice prompt or `questions_json` for a multi-step interview), the normalized `InterviewPrompt` JSON is persisted as an `interview_prompt` tool message and the turn exits cleanly into the durable `waiting_input` state—releasing the LLM slot and Pod container hold so an unanswered question consumes zero compute and survives Control Plane restarts.
- **Structured Resume (`POST /api/bots/{botID}/interview-reply`):** Submitting the interactive card delivers an `<event type="interview_response" interview_id="...">` Markdown summary at `PriorityUI`, immediately waking the bot to continue with the user's choices.
- **Diagrams, Vector Drawings & Pod Images:** Bots can emit ` ```mermaid ` diagrams, ` ```svg ` vector drawings/charts/schematics, or generate `.png`/`.svg`/`.webp`/`.jpg` files inside `/workspace/...` (served authenticated and Pod-isolated via `GET /api/pods/{podID}/files?path=/workspace/...` with strict `nosniff` and `Content-Security-Policy` headers, §4.1). Users can also sketch or annotate images directly in the browser (with a screen-only guide grid never baked into exported PNGs) and attach them via `POST /api/pods/{podID}/media`: attached images are passed directly to multimodal models as OpenAI `image_url` base64 parts (routing automatically to the bot's configured vision model `vision_llm_model_id` when set, and surfacing clear upstream `Logs` + inline error notices if an endpoint lacks `mmproj` rather than burning tool loops on ad-hoc scripts).
  - **Rendering is bounded:** a chat reply and a task's deliverable go through one renderer. A text made to be slow (thousands of `**` never closed) costs `marked` the square of its length, so what it may search and rewrite is counted for each text; past the bound the rest of its marks stay as they are written, escaped. Real documents stay far below it.
  - **A drawing is hostile until written anew:** the source of a ` ```svg ` block (in a chat or in a task's deliverable) and of an `.svg` opened in Files is read as XML, but the page reads what it is given as HTML, and what is a comment, CDATA or the text of a `<style>` to the one can be live tags to the other. So `sanitizeSVG` (`web/safe-svg.js`) passes no markup on: it only looks at the XML tree and writes new markup from it, made of an allow-list of SVG elements and attributes, quoted and escaped, with text only where text is drawn (no tags at all inside `<title>` and `<desc>`), so both languages read it alike. No scripts, styles, foreign elements, handlers, classes or `data-` attributes; links go to http(s) or a part of the drawing, everything else that names something (`use`, `url()`) only to a part of the drawing; ids get a prefix of the drawing's own; an animation may change shapes and colours, never an address or the outermost `<svg>` (a reference with a `%` in it is dropped, as the browser would look for another name). The simple rules of the drawing's own `<style>` become attributes of the elements they match. What a drawing may cost is bounded too: past 2 million looks at elements for its style rules, or 2 million characters put on elements by them, it is shown without those rules, and a `<use>` that would take the elements added by `<use>`s past 20,000 is left out. Embedded `data:` images are dropped.
  - **Mermaid runs outside of the page:** it puts text of the diagram into its document as HTML while it draws, so it does that in a hidden frame with `sandbox="allow-scripts"` (an origin of its own: no session, no page) and a policy that loads nothing and runs no inline handlers (`web/mermaid-frame.js`). The page takes a string back and shows it only as an `<img>`, where no script runs and nothing is loaded; so links in a diagram cannot be clicked. A diagram not drawn within 20 seconds shows its source, and the next one gets a new frame.

### 6.4 Near-Realtime Voice Transcription (`CohereLabs/cohere-transcribe-2.0`)
- **Transformers FastAPI Sidecar (`deploy/transcribe/`):** Runs [`CohereLabs/cohere-transcribe-2.0`](https://huggingface.co/CohereLabs/cohere-transcribe-2.0) (or `cohere-transcribe-2.0-nano`) on `mrfusion-docker-nvidia` via NVIDIA CDI (`devices: [nvidia.com/gpu=all]`), exposing an OpenAI-compatible `POST /v1/audio/transcriptions` endpoint. Includes a sub-millisecond in-memory 16 kHz WAV PCM fast path (`soundfile`) for live streaming windows alongside `ffmpeg` resampling for arbitrary browser formats, `transcript_mode="clean"` (removing spoken fillers like `"uh"` for crisp prompt dictation), `audio_chunk_index` rejoining for >35 s monologues, ~4.5 GB BF16 VRAM footprint alongside `Qwen4-35B-A3B`, and optional `COHERE_ASR_IDLE_UNLOAD_SECONDS` auto-unload.
- **Live Sliding-Window Dictation (`POST /api/transcribe`):** The browser captures 16 kHz mono PCM via Web Audio alongside the live waveform meter, streaming rolling WAV windows every ~750 ms while speech is detected (committing segments across natural >=0.9 s pauses so GPU passes stay ~80–150 ms regardless of monologue length) and updating words live at the composer cursor as you speak.

### 6.5 Customizable Vector-CRT Avatars (`configure_avatar` + the Ratchet Studio)
Each bot's visual avatar is driven by `avatar_head` plus a single `avatar_config` JSON object where **Ratchet** keys and **Goldeneye** keys coexist cleanly, so switching shaders never destroys the other head's configuration:

```json
{
  "ratchetTheme": "outrun",
  "ratchetColors": { "primary": "#ff2bd6", "secondary": "#00e5ff", "accent": "#ff7b00", "highlight": "#ffe600" },
  "headShape": "warden",
  "torsoShape": "heavy",
  "ratchetMorph": { "headWidth": 1.0, "headHeight": 1.0, "jawWidth": 1.0, "eyeScale": 1.0, "crownScale": 1.0, "shoulderWidth": 1.0 },
  "chestStyle": "icon",
  "chestIcon": "docker",
  "chestSvg": "<svg viewBox=\"0 0 24 24\">…</svg>",
  "title": ""
}
```

- **8 phosphor color themes** (`RATCHET_THEMES` / `ratchet_theme`): `classic` (Classic Phosphor), `amber-crt` (Vintage Amber CRT), `outrun` (Synthwave Outrun), `cobalt` (Cobalt Ice), `crimson` (Crimson Tactical), `emerald-gold` (Emerald & Gold), `ultraviolet` (Ultraviolet Plasma), and `monochrome` (P4 White Phosphor). Custom per-channel `#RRGGBB` overrides live under `ratchetColors.primary|secondary|accent|highlight`; the `highlight` channel also colors the eyes. Opening **+ New Bot** assigns a random theme for a fresh look.
- **6 head morphs** (`RATCHET_HEAD_SHAPES` / `head_shape`): `standard`, `warden`, `titan`, `scout`, `visor`, `savant` — blended smoothly around the head pivot so the crown gear stays seated, and **4 torso frames** (`RATCHET_TORSO_SHAPES` / `torso_shape`): `standard`, `heavy`, `sleek`, `compact`. Preset factors multiply any fine `ratchetMorph` multipliers (clamped `0.65..1.45`).
- **7 chest plate styles** (`RATCHET_CHEST_STYLES` / `chest_style`): `dispatch` (hex core + 3 mini-bots), `reactor` (counter-rotating rings), `waveform` (11-bar live voice scope), `circuit` (logic PCB), `icon` (28 curated tech emblems), `svg` (custom vector emblem), and `none`.
- **28 curated chest icons** (`RATCHET_CHEST_ICONS` / `chest_icon`): `docker`, `kubernetes`, `linux`, `nixos`, `ubuntu`, `git`, `github`, `gitlab`, `go`, `rust`, `python`, `javascript`, `typescript`, `postgresql`, `sqlite`, `redis`, `nginx`, `cloudflare`, `digitalocean`, `openai`, `terminal`, `shield`, `bolt`, `wrench`, `database`, `globe`, `brain`, `code`.
- **Custom SVG chest emblem** (`chestSvg`, up to 24 KiB): the browser ships a zero-dependency pure-JS SVG→phosphor-beam compiler (`web/ratchet-custom.js`) that flattens `<path>`/`<circle>`/`<ellipse>`/`<rect>`/`<line>`/`<polyline>`/`<polygon>` and nested `<g transform>` into glowing beam polylines (adaptive curve flattening, elliptical-arc conversion, tight-bounding-box fit, ≤360-segment decimation, bounded 64-entry cache). The backend `configure_avatar` tool applies the same 24 KiB ceiling plus script/foreignObject/`javascript:`/event-attribute sanitization.
- **Bot Settings Ratchet Studio (`#bot-ratchet-panel`)** renders whenever the Avatar (TV shader) is `ratchet`, with a color-theme/head/torso selector row, compact per-channel color swatches (custom-override aware), a chest-style picker, an icon chip grid, and an SVG upload/paste editor with a live "compiled N phosphor beam segments" status — all live-previewing on the top-left TV set at 60 FPS. Saving merges only the active head's keys, preserving the other head's config.
- **Goldeneye 3D UV Texture Pipeline & Automatic Landmark Registration (`internal/imagegen/goldeneye_uv.go`, `POST /api/bots/{botID}/avatar/generate-texture`, `POST /api/bots/{botID}/avatar/align-texture`):** Generating a Goldeneye UV texture from Bot Settings or via `generate_image(goldeneye_uv_texture=true)` always supplies a canonical pure-Go `1024×1024` `GOLDENEYE_UV_V1` diffuse face-pelt reference template (`input_fidelity="high"` on supported GPT image edit models, with explicit skin/hair-only no-collar prompting), then automatically detects facial landmarks (via numbered `0..100` coordinate-ruler vision inspection with pure-Go deterministic heuristic fallback), strips any clothing/collar or border frame below the chin, and Fritsch–Carlson PCHIP-warps every anatomical landmark (brows, eye socket cutouts, nose tip, `v=0.680` articulated lip parting seam, chin, unfolded ears, and symmetric rear wrap seam) onto `GOLDENEYE_UV_V1` while sampling the painted iris color for the 3D eyeballs. Existing or uploaded `/workspace` textures can also be re-registered in place with one click via **`🎯 Auto-Align`**.
- **UV-Mapped Upper Torso & Popped Collar (`GOLDENEYE_TORSO_UV_V1`):** The unchanged `GOLDENEYE_UV_V1` head sits on a sculpted, low-poly, double-sided popped-collar bust (outer coat/shoulders/collar + inner collar lining & undershirt turtleneck/chest core) sampled from a second WebGL texture unit, with `torsoPreset` (`auto` | `denton` · Nano-Aug Trenchcoat | `agent` · 00-Agent Suit | `veteran` · Tactical Armor | `scientist` · Research Lab Coat | `elder` · Envoy High Coat), `torsoStyle` (`auto` | `trenchcoat` | `suit` | `armor` | `coat`), and `torsoTexture` (custom `1024×1024` atlas URL) stored in `avatar_config` and editable in Bot Settings. `POST /api/bots/{botID}/avatar/generate-torso-texture` repaints the canonical torso template via the account image pipeline; `generate_image(goldeneye_torso_texture=true)` and `configure_avatar(torso_preset=…, torso_style=…, torso_texture_path=…)` carry the same torso UV through the bot tools.

### 6.6 Shaders (`shader_screenshot`, `shader_filmstrip`, `shader_view`)
A bot can write a fragment shader and *see* it: the two shader tools render the file on the CPU inside the bot's own Pod and hand the result back as an image (to a model with vision), as text statistics (to every model), and as a PNG in `/workspace` for the owner to look at.

**The convention.** A shader is one text file in `/workspace` (any name; `.frag` or `.glsl` by habit) holding GLSL ES 3.00 that defines

```glsl
void mainImage(out vec4 fragColor, in vec2 fragCoord)
```

as on Shadertoy. The file has no `#version` (a `#version` line is blanked, keeping line numbers), no `main()`, no uniforms of its own and no textures or extra passes (v1). It may read:

| Uniform | Type | Value |
| :--- | :--- | :--- |
| `iResolution` | `vec3` | viewport in pixels: `(width, height, 1.0)` |
| `iTime` | `float` | seconds: the requested time |
| `iTimeDelta` | `float` | `1.0 / 60.0` |
| `iFrameRate` | `float` | `60.0` |
| `iFrame` | `int` | `round(iTime * 60)` |
| `iMouse` | `vec4` | zero when a bot tool renders; the live view feeds the pointer (below) |
| `iDate` | `vec4` | `(2000, 0, 1, iTime)`: a fixed date whose seconds are `iTime`, so a frame depends on `iTime` alone |

`fragCoord` is `gl_FragCoord.xy` (pixel centres, origin bottom-left). The output's alpha is ignored: pixels are opaque. A shader in this convention is a pure function of time and size, so the bot's render and the owner's browser show the same frame.

**The wrapper** is kept in one place, `internal/shader/` (`wrapper_prefix.glsl`, `wrapper_suffix.glsl` and `Wrap` in `shader.go`), and is the only thing a browser-side live view must reuse to show the same file the same way:

```glsl
#version 300 es
#line 1 2                      // wrapper prefix = source string 2
precision highp float; precision highp int;
uniform vec3 iResolution; uniform float iTime; uniform float iTimeDelta;
uniform float iFrameRate; uniform int iFrame; uniform vec4 iMouse; uniform vec4 iDate;
out vec4 ratchetFragColor;
#line 1 0                      // the bot's file = source string 0, its own line numbers
<the bot's file>
#line 1 1                      // wrapper main = source string 1
void main() {
    vec4 ratchetColor = vec4(0.0, 0.0, 0.0, 1.0);
    mainImage(ratchetColor, gl_FragCoord.xy);
    ratchetFragColor = vec4(ratchetColor.rgb, 1.0);
}
```

The vertex stage is one full-screen triangle (`(-1,-1), (3,-1), (-1,3)`). Because of the `#line` directives, compiler messages (`ERROR: S:L: ...`) name the bot's file and line directly for `S = 0`; `shader.MapLog` rewrites them as `path:line: error: message` with the offending line quoted, and labels messages in the wrapper's `main()` (usually a wrong `mainImage` signature) or prefix as such. The same mapping serves a live view's compile errors.

**The renderer.** Each call starts a fresh, short-lived headless Chromium in the Pod's container: the same Playwright headless shell the Pod Preview uses (§4.5), never the shared preview browser itself, so a hung shader cannot stall the owner's Preview pane. It loads a self-contained harness page (`internal/shader/harness.html`) with `--dump-dom`; the page compiles the wrapped source with WebGL2 on ANGLE + **SwiftShader** (a CPU Vulkan; the tool result names the renderer string), draws each requested time, reads the pixels back, and prints them as base64. Rendering happens only in the Pod's container, never on the Ratchet host; the host only validates, builds the page, decodes the RGB bytes, computes statistics, lays out the filmstrip and encodes the PNG. Nothing in the sandbox image was added for it.

**Limits** (`internal/shader/shader.go`, `internal/sandbox/shader.go`):

| Limit | Value |
| :--- | :--- |
| shader file | 64 KiB, text, must mention `mainImage` |
| frame size | 16..1920 wide, 16..1080 high; default 640×360 (screenshot), 320×180 (filmstrip) |
| frames | 1..16 per filmstrip (default 8, evenly spaced from `start` 0 to `end` 2) |
| pixels per call | 1920×1080 summed over all frames |
| `iTime` | finite, within ±10⁶ s |
| wall clock | `timeout_seconds` 1..60 (default 20) for the whole call; then `timeout` sends SIGTERM to Chromium's process group (`timeout` leads the group, and the browser, zygotes, GPU and renderer processes all stay in it), SIGKILL 2 s later; when the script exits for any reason it sends one more SIGKILL to that group |
| memory | `ulimit -d` 2 GiB per Chromium process (a full-budget 1080p frame needs about 1 GiB on arm64), within the Pod's own memory cap |
| files | `ulimit -f` 64 MiB; core dumps off |
| output | stdout capped at the frames' size (base64) plus 2 MiB; more is an error |
| renders | one at a time per Pod; a call waiting for the Pod's slot gives up when its turn is cancelled or its deadline passes |

A shader that loops forever costs one timeout and leaves no process behind. A process that hits the memory limit stalls rather than exits, so it too costs one timeout.

**Security.** The shader path and source are untrusted. The path must resolve, symlinks included, inside `/workspace` (`StatWorkspaceFile`) before it is read; the source travels to the page only as base64 JSON, so it cannot close a tag or forge the result; the exec's argv is a constant script plus integers produced by Ratchet; the page loads nothing (`--host-resolver-rules=MAP * ~NOTFOUND`, a dead proxy, and the Pod's own egress firewall). There is no GPU device, mount, capability or network access added for it. Each run works in a private `mktemp -d` directory in `/dev/shm` (memory, so an encrypted Pod's shader source never reaches the container's disk layer; a Pod without a writable `/dev/shm` gets an error rather than a fallback to `/tmp` on disk) with the GPU shader disk cache off, removed when the run ends. A locked encrypted Pod returns the usual `pod workspace is locked` error, as the other file tools do.

**Results.** Each tool returns the renderer string and timings; any compiler warnings, mapped; per frame the `iFrame`, draw time, average colour, fraction of pixels near black (luma < 0.05), RMS contrast (standard deviation of luma) and luma range, with warnings for an all-black or one-colour frame; and for a filmstrip the mean absolute difference between consecutive frames with an overall "every frame differs / identical" line. A compile or link error returns the mapped log and no image. A result whose renderer string does not name SwiftShader is refused (an error, no image): the render must have run in software. The image goes to the vision model through the same path as `view_image` (and counts toward its four-per-step budget); the PNG is written to `/workspace/screenshots/shaders/<file>-<UTC yyyymmdd-hhmmss.mmm>-<random6>-t<time>.png` (or `-filmstrip.png`; unique per call, so two calls in one step never overwrite each other), or `output_path` (a path written again in the same step replaces the queued vision image, so picture and statistics always match), and the result suggests `![...](/workspace/...png)` so the bot can show the owner exactly what it saw in its reply.

**Live view** (`shader_view`, backlog #76 part B). The two tools above let the bot see a frame; the live view lets the Pod's **owner** watch the shader move, at the owner's own GPU, while the bot edits it. It is a page Ratchet ships, served by the Pod itself and shown in a **Webview tile** (an `iframe` view, section 9), so nothing new sits in Ratchet's own origin and nothing reaches the control plane while it animates.

- **The tool.** `shader_view {path, name?, remove?}` checks the file (inside `/workspace`, not `/workspace/.ratchet`, at most 64 KiB; a file that fails `ValidateSource` is still shown, with a note, and the view shows the error until it is fixed), writes the viewer's files to `/workspace/var/lib/ratchet-shader-view/` (rewritten at every call, so a Pod always runs this build's viewer), adds or updates the view in a **managed block** of the services file, reloads the services, starts the viewer's service if it is not running, and returns `View: <name>` with the service's state. The name defaults to `shader-<file stem>` (lowercased, other characters as `-`, at most 32); the same name again points that view at the new path, and `remove=true` drops it (the last one removes the block). The result tells the bot the owner opens it as a Webview tile and that the bot cannot see it (it uses `shader_screenshot` for that). Without a preview wildcard domain (`RATCHET_PREVIEW_DOMAIN`) the tool returns that, and why, and touches nothing; there is no server setting of its own. A locked Pod gets the usual locked error.
- **The managed block.** Between `# >>> ratchet shader_view: managed by Ratchet's shader_view tool; …` and `# <<< ratchet shader_view`, appended to the file (after a blank line) the first time: one `[[service]]` `ratchet-shader-view` (`command = ["python3", "/workspace/var/lib/ratchet-shader-view/server.py", "--port", "<port>", "--idle-exit", "600"]`, `port` the first free one from 47615 not used by the user's own services or views, `restart = "on-failure"`, `autostart = false`) and one `[[view]]` per shader (`service = "ratchet-shader-view"`, `path = "/?src=<url-encoded file path>"`, `mode = "iframe"`, `title = "Shader: <file name>"`), sorted by name. Only the block is rewritten; text before and after it is kept byte for byte, and a call that changes nothing writes nothing. The tool refuses, writing nothing, when the rest of the file has errors (the bot is told to fix them first), when the user's own part declares a service called `ratchet-shader-view` or a view with the requested name, when the markers are broken (one without the other, or two blocks), or when the edited file would not parse.
- **The server** (`internal/shader/live/server.py`, Python's standard library, which the sandbox image has) listens on `127.0.0.1` only and serves the page's four files and `GET /src?path=/workspace/...`: the file's text, with an `ETag` of its mtime and size (`If-None-Match` gives 304), `Cache-Control: no-store`, only for a regular file that resolves (symlinks included) inside `/workspace` and not in `/workspace/.ratchet`, at most 64 KiB (413 above). It lists nothing and serves nothing else. Because a running service keeps its Pod awake (§3), it exits with status 0 (which `on-failure` leaves alone) after 10 minutes without a request: the page asks every second while it is shown, so a view nobody watches lets the Pod sleep, and its tile then shows the service stopped with **▶ Start** (editors), as any Webview tile does; the next `shader_view` call starts it too.
- **The page** (`internal/shader/live/index.html`, `live.js`; a CSP of `script-src 'self'`) reads `?src=`, fetches the file every second (only while the page is visible) with its ETag, and compiles a new version beside the one shown, swapping it in once it passes the guard; a version that does not compile shows the mapped log over the last good version. It compiles exactly what the tools compile: `config.js`, generated at each call from `wrapper_prefix.glsl` and `wrapper_suffix.glsl`, feeds `wrap()`, the JS form of `shader.Wrap`, and `mapLog()` is `shader.MapLog`; both are held to the Go functions' output by a shared fixture (`internal/shader/testdata/live_parity.json`, regenerated with `go test ./internal/shader -run Parity -update-parity`, compared by `web/shader-view.test.mjs`). The uniforms are the table's, `iFrame = round(iTime * 60)` and the fixed `iDate` included, except **`iMouse`**, which follows the pointer as on Shadertoy (`xy` the pointer while a button is down, `zw` where it was pressed, `z` negative once released, `w` positive only in the first frame after the press; buffer pixels, origin bottom-left). **Pause/Resume** (or space) stops and restarts `iTime`; **Restart** sets it to 0. No time scrub or frame capture in v1.
- **The hang guard** is the avatar shader head's (`web/shader-guard.js`; `web/build.mjs` copies it to `internal/shader/live/shader-guard.js` and a Go test keeps the copy identical): its own WebGL2 context in its own document on the Pod's isolated preview origin; compiling bounded at 5 s (with `KHR_parallel_shader_compile` where there is one); a timed trial at 16 and 64 px squares (30 ms ends it), then at 25, 37.5, 50, 75 and 100% of the tile's size in device pixels (capped at 1920×1080), each the lower of two draws, taking the largest within the 7 ms budget; every frame timed after (a 1-pixel `readPixels`), given fewer pixels when it slows and switched off when even the smallest is too slow; and a "running" note per source hash in the preview origin's `localStorage`, renewed every 2 s, that a page which froze or crashed leaves behind, so that version is not run at the next load (a changed file is a new hash; **Try again** forgets the notes). A lost WebGL context blocks the shader that was drawing.
- **Opening it.** A `shader_view` step in the chat has an **Open** button (while iframe previews are on) that focuses the view's Webview tile in the shown workspace or adds one beside the focused tile, as "Restore views" does for that one view; "Restore views" and the Pod row's dot work for these views as for any. Only the Pod's owner sees the page (other members see "Only the Pod's owner can see its pages"), as for every Webview and Preview.
- **Tried** (2026-12-20) in Playwright's headless Chromium on SwiftShader, in the shader tests' Debian image with no network, the server serving a stand-in `/workspace`: a plain shader passed the trial at the full 640×368 and ran at 60 fps; a file that does not compile showed the mapped log (`path:2: error: 'oops' : undeclared identifier` with the line quoted); a 3000-iteration loop was switched off by the trial ("too slow: 18 ms a frame at 160 by 92 pixels, and the limit is 14"); an endless loop froze the page (SwiftShader has no watchdog that recovered it within 30 s), and the next load of the same file refused it from the note. **Not tried:** a real GPU, and the view through a real preview domain in a Webview tile. SwiftShader (the tools) and a GPU agree closely but not bit for bit.

### 6.7 MCP Client (`ratchet-mcp` / `ratchet mcp`, Step 1)

Step 1 (backlog #162) adds Model Context Protocol (MCP) support without adding any new control-plane LLM tools: bots call a small standalone CLI binary (`ratchet-mcp`, installed at `/usr/local/bin/ratchet-mcp` in `ratchet-sandbox`, and also exposed on the control-plane binary as `ratchet mcp`) through `bash`, guided by the built-in `mcp` skill (`/opt/ratchet/builtin-skills/mcp/SKILL.md`).

- **Package & Binary:** All protocol, config, validation, and output logic lives in `internal/mcpclient`. The sandbox image builds a static `cmd/ratchet-mcp` binary in its own Go stage from heredoc copies (kept verbatim-synced by `internal/sandbox/mcp_image_test.go`, so `deploy/sandbox/Dockerfile` and `ratchet sandbox build` stay self-contained), avoiding shipping the full control-plane binary inside Pods.
- **Layered `mcp.json` & Secrets:** Standard `mcpServers` JSON in `/workspace/mcp.json` (Pod-wide) layered under `/workspace/bots/<bot-name>/mcp.json` (per-bot; `RunBash` exports `RATCHET_BOT` automatically using the workspace bot name so child tasks inherit their parent's overrides). A bot entry replaces the Pod server of the same name, and `"disabled": true` or `null` disables a Pod server for that bot. `${VAR}` references in `env` and `headers` expand lazily from the process environment with automatic fallback to `/workspace/bots/<bot-name>/.env` and `/workspace/.env` (populated via `request_secret_env`); expanded secret values and sensitive headers are redacted from errors, stderr tails, and `--debug` logs.
- **Transports, Protocol & Lifecycle:** Supports **stdio** and **Streamable HTTP** (JSON and `text/event-stream` SSE responses to `POST`, `Mcp-Session-Id` tracking with `DELETE` cleanup, refusal of all HTTP redirects, and bounded 10 MiB response caps) for `initialize` / `notifications/initialized`, paginated `tools/list`, and `tools/call`. HTTP `401` OAuth discovery challenges (or unauthenticated `Bearer` challenges) fail fast with `"OAuth-only servers are not supported yet; use a static token"`, while rejected static credentials report the redacted, nonce-framed server error body. Each stdio invocation starts its server in its own process group (`Setpgid: true`) and kills the **entire process group** (child and grandchildren via `SIGTERM` then `SIGKILL` to `-pgid`) on exit, timeout, `SIGINT`, or `SIGTERM`; on Linux, `Pdeathsig: SIGKILL` (with `runtime.LockOSThread()` across start/wait) also kills the **direct child** if `ratchet-mcp` itself is `SIGKILL`ed (grandchildren survive parent `SIGKILL` because Linux clears `PR_SET_PDEATHSIG` on `fork()`).
- **Commands, Local Validation & Untrusted Output:** `servers` (offline config listing), `tools <server> [tool-name]` (compact one-line descriptions by default; full JSON `inputSchema` for one tool on request), and `call <server> <tool> [json | @file | -]`. Arguments are validated locally against the tool's `inputSchema` via `github.com/santhosh-tekuri/jsonschema/v6` with a rejecting `URLLoader` (blocking all external `file://`/`http(s)://` `$ref`s) before sending `tools/call`, returning distinct exit codes (`0` ok, `2` usage/config, `3` local validation error naming the failing JSON path, `4` tool/JSON-RPC error, `5` transport/OAuth/timeout). Every server-controlled output and error (tool results, tool lists/schemas, HTTP/JSON-RPC/stderr/validation details) is redacted and framed between matching per-call random-nonce `BEGIN`/`END` markers (never placing untrusted text on marker lines); image/audio/resource blobs and stdout spills exceeding `--max-output` (default 16 KiB) are written with `0600` mode via `os.OpenRoot` (refusing symlinks anywhere below the workspace/output anchor) under `/workspace/.ratchet/mcp-output/`.
- **What a Later Native Version Adds:** Direct control-plane MCP integration will register selected MCP tools as native model tools (with per-Pod/per-bot allowlists and GBNF-safe schema adaptation), optionally manage pooled/on-demand server lifecycles and OAuth browser flows from the Web UI, and add support for MCP resources, prompts, sampling, and elicitation if needed.

---

## 7. Data Model (SQLite WAL + FTS5 in `/data/ratchet.db`)

- **`users`**: `id` (immutable UUID PK — internal key referenced by `pod_members`, `webauthn_credentials`, `auth_sessions`, `vault_config`, `user_settings`, `push_devices`, `ssh_clients`), `username` (UNIQUE, case-insensitive, renamable by admins only), `display_name`, `email`, `role` (`admin` | `user`), `disabled` (boolean), `max_pods`, `max_running_pods`, `max_total_cpus`, `max_total_memory_mb`, `created_at`, `updated_at`.
- **`pod_members`**: `(pod_id, user_id)` PK, `pod_id` (`REFERENCES pods(id) ON DELETE CASCADE`), `user_id`, `role` (`viewer` | `editor` | `owner`), `created_at` (authorizes every Pod/Bot/File/Terminal/SSE/Push operation today and prepares the schema for future multi-user shared Pods).
- **`pods`**: `id` (PK), `owner_user_id`, `slug` (`UNIQUE(owner_user_id, slug)`, e.g. `infra`; fixed once the Pod exists, because its container, network and workspace volume are named after it: `PUT /api/pods/{id}` with another slug answers `409` and saves nothing), `display_name`, `created_by`, `sandbox_image` (`""` = the server default `RATCHET_SANDBOX_IMAGE`, so default Pods follow a change to it; any other value is a custom image, admin-only), `sandbox_image_set_by` (the admin user id that set or approved a custom `sandbox_image`; `""` = not approved, which quarantines a custom image), `env_json` (`enc:v1:...` AES-256-GCM sealed under the Pod DEK on encrypted Pods), `disabled_skills_json`, `privileged` (boolean, default `false`; admin-only, latched at daemon startup—changes require restart), `allow_privileged_messages` (boolean, default `false`), `allowed_privileged_pods_json` (optional JSON array of privileged pod slugs; empty allows any active privileged pod when enabled), `idle_reap_seconds`, `cpu_limit` (max CPU cores, `0` = unlimited, or capped by the owner's quota, §5.1), `memory_limit_mb` (max RAM in MiB, `0` likewise), `encrypted` (boolean, opt-in default `false`), `encrypted_dek` (P-256 ECIES-sealed 256-bit Pod DEK), `auto_lock_seconds` (FIDO auth auto-lockout duration in seconds, default `43200` / `12h`), `created_at`.
- **Saving a bot's settings:** as for a Pod (below), a request writes only what it changes, to the row as it is at that moment (`EditBot`), so one that read the bot before an archive or an unarchive does not undo that. Whether its models may be combined is judged again if the stored ones changed meanwhile.
- **Saving a user's settings:** likewise (`EditUser`): a request of an admin that changes a quota does not enable a user again whom another has just disabled, nor give a role back. That the last active admin stays is checked in the same transaction.
- **Saving an LLM endpoint:** likewise (`EditLLMEndpoint`): another save neither brings back a key or headers that were cleared or replaced meanwhile, nor enables the endpoint again. A stored key or header stays with the origin (scheme, host, port) that it was given for, and that is judged on the row as it is when the save is written: a `base_url` of another origin needs a new key and headers, or that they are cleared, in the same request (`400`), and a key or header sent without a `base_url`, or with the one that was stored when the request came, is refused if the endpoint has moved to another origin meanwhile (`409`). A refused request changes nothing.
- **Saving an LLM model:** likewise (`EditLLMModel`). The result of a model test writes the capabilities that the test has found, and leaves the others.
- **Secrets and redirects (`internal/origin`):** a client that sends a stored secret loses it when a server redirects it to another one (another scheme, host or port). Web search, speech, transcription, image and acme-dns requests go on without any header that is not known to be harmless, so without `Authorization`, cookies, keys by any name, also a harmless one such as `Accept`, and `Referer` (`KeepSecrets`), also if a later redirect leads back. `web_fetch` has no secret, but its URL can hold one, so it sends another server no `Referer` either. The ssh client, whose request bodies hold pair codes and unlock data, refuses such a redirect (`Stay`), as LLM clients do; Matrix, MCP and push requests, those to the container engine and those of the Android app's push client follow none: an engine over TCP behind a proxy that redirects `http` to `https` must be configured with its `https://` address.
- **Secrets that the server uses itself (`internal/store/sealed.go`):** `user_settings.image_api_key`, `webhooks.secret_value`, `push_devices.p256dh` and `.auth_secret` are sealed as the API keys and headers of LLM endpoints are: AES-256-GCM (`enc:sec:v1:...`, `internal/secrets`) under the server's key file `<DataDir>/auth/secrets.key` (`RATCHET_SECRETS_KEY_FILE`), each bound to its column, row and owner, so that a value copied elsewhere does not open. The key file does not depend on the Vault, a hardware key or a Pod's lock: a webhook arrives, and a push leaves, with nobody signed in. It protects a copy of the database without the key file, not the data directory as a whole.
  - *Reading and writing:* the store seals and opens, its callers have the plain value. Without a usable key no secret is saved, whether a new or a changed webhook, an image key or a device (`500`, "server secrets key unavailable"). One that does not open is empty for its reader and never the stored text: a delivery of the webhook is refused (`500`), a push fails, and an image key is not replaced by the server's own: images are off until the key is entered again, as the settings say. If anything is sealed and the key file is missing, the server does not start, and makes no new key.
  - *Older databases:* each start seals what is still plain, one transaction per table, before anything uses it, and until then plain values are read as they are, so that a server killed at any point loses none. As SQLite only marks as free where a value was, also one that was replaced or deleted before, the database is then written anew (`VACUUM`) and its log emptied: once for every database, also without anything to seal, and again whenever plain values were sealed (`scrub_plain_secrets` in `store_migrations` says that it is done). If it is cut or fails, as on a full disk, the server starts with a warning, gives back the space and tries again at the next start. This needs free space of up to about twice the size of the database, and time by its size (numbers in docs/setup.md). A plain value counts as sealed only if it has the whole form of a sealed one (`secrets.IsSealed`): it then does not open and must be entered again. Accepted consequence: a sealed value that is damaged so that it has no longer that form is taken as plain, and sealed as it is at the next start. A webhook with it answers `401` instead of `500`, and nothing says that the secret does not open. Only who can write the database file can cause this.
  - *Still in plain:* the push `endpoint` and `last_payload_json`, `pods.preview_key`, and all of it in copies made before: backups, file-system snapshots, and blocks of the disk that the file no longer uses; and in the file's free parts what an older server, after a downgrade, stored in plain and replaced or deleted itself, if nothing plain is left to seal at the next upgrade.
  - *Downgrade:* an older server does not know that these values are sealed and takes the text for the secret: deliveries get `401`, pushes fail, and image servers are sent the sealed text as the key. Enter the secrets again there and pair devices again, or go back to the newer version, which reads what it sealed and seals what the older one stored.
- **Saving account settings:** the image, notification and pronunciation settings share a row (`user_settings`), and a request writes only those that it changes (`EditUserSettings`). A saved image key stays with the server (scheme, host and port, the host by the name that goes over the network) that it was saved for, as an LLM endpoint's does, judged on the row as it is when the save is written: an `image_base_url` of another server needs a new key, or that the key is cleared, in the same request (`400`), also from a page that is older than the saved URL. A key for the URL that was found is refused if another server was saved meanwhile (`409`). The list of models uses the saved key for its own server only.
- **Saving a webhook:** likewise (`EditWebhook`); what a request does not send stays, also `enabled` and `prompt_template`. A secret (with its mode) that one request stores and a target bot that another does are not combined: the later one gets `409`.
  - *A secret is needed:* creating a webhook without one is refused (`400`), in each `secret_mode` and also if it is disabled. Empty means absent, `null`, or only spaces and NUL characters, as HMAC takes a key of NULs for an empty one, with which anyone can sign. In a change, a secret that is absent, `null`, empty or only spaces keeps the stored one, also when `secret_mode` changes. One that an older version stored without a secret accepts no delivery (`401`, `auth.VerifyWebhook`), and no change (`400`) but to be disabled, until the request brings a secret. Each start (a warning in the log) and `ratchet doctor` (`webhook-secrets`) name those that are enabled, by slug, id and Pod.
  - *Length of a secret:* a new one, on create or change, needs at least 16 characters (`400`; `model.ShortWebhookSecret`): code points, from the first visible one to the last, so one of only invisible, format or control characters is refused. The same short secret sent again is refused too. A shorter one that is stored keeps working, and other settings can be changed without a new one; the same warning and check name those that are enabled as short. One that cannot be read is not judged.
  - *Modes:* `bearer` and `hmac_sha256`; creating a webhook with another `secret_mode`, or a change to one, is refused (`400`). Older versions stored any. Such a webhook accepts no delivery (`401`) and can be changed otherwise; the same warning and check name those that are enabled.
  - *Who:* an owner or an editor of the Pod. A viewer sees the list without the controls (a page looks up the role again when a change is refused with `403`, and on `webhooks_changed`), and gets `403` with the reason from the API; who cannot see the Pod gets `404`.
  - *Other windows:* a webhook that is created, changed or deleted broadcasts `webhooks_changed` with only the Pod's id, and a window with the **Webhooks** tab open reads the list again. The form to edit one sends only what was changed in it; its other fields follow the list. The secret is never shown: a blank field keeps it.
- **Saving a paired device:** likewise (`EditPushDevice`). All that the device sends counts. An endpoint and keys of two requests are not combined (`409`), and a new label alone does not make an expired device active again.
- **Saving a Pod's settings:** a request writes only the settings that it names, to the row as it is at that moment (`EditPod`: one transaction that reads the row and updates the named columns), never a whole Pod that it read before. So a request that waits, for the engine to take new limits or for a build, undoes nothing that was stored meanwhile, and of two requests that change different settings both count. In `PUT /api/pods/{podID}`:
  - *Absent, or `null`:* unchanged, for every setting.
  - *Equal to what is stored when the request arrives:* the same as absent. An open page sends settings along as it knew them; those are not written over a value that is stored while the request waits. A firewall policy among them is applied again if it is still the stored one, because a failure can have left it unapplied. It counts as set by this request too, from when that came: if the one that stored it fails later, it stays, and it is what a newer policy goes back to that fails. The server counts the policies that are stored for a Pod to tell what is newer, so this holds also if a later request stores the same policy again. If a newer one was applied meanwhile, that one holds, and this is no failure. If the policy was taken back before the request was read to its end, the answer is `409` and nothing is saved. A page that is older than the stored value sends a different one, which counts as a change: a client should send only what its user changed.
  - *Present and different:* set, also to an empty value (`""` for the name gives the slug, `{}` no environment variables, `[]` no packages, `0` no limit). Four settings have no empty value: `""` for `sandbox_image` and `0` for `idle_reap_seconds`, `auto_lock_seconds` and `sort_order` change nothing.
  - *Two requests that change the same setting:* the one that is saved last counts.

  The firewall, approval policy, package build and sandbox image requests write their own setting only. A firewall policy that could not be applied (`500`, or `409` if another request changed it first) goes back to the last one that was stored before and did not fail itself, but only if nothing was stored since: otherwise the newer one stays and the answer says so. The restored policy is applied to a running Pod at once, also if it was the stored one already, because an earlier request that failed can have loaded another one and left it to the newer, and also if the client is gone or the request was refused before it tried its policy, with a time limit of its own: not over a newer one, and not to a container that has it already. If the container needs a reset for it, it gets one, which ends what runs in it: while the container is known to have the restored policy, only an answer of the engine that says so counts, and one that fails or does not come is an error. If the container can have the policy that failed, and three looks at it fail, it is reset too. Until the restored policy is applied or that has failed, other uses of the same Pod wait, those of other Pods do not: at most 30 s for applying it, and up to 2 minutes more if a reset follows (`reapRemoveTimeout`, the limit of every reset). If that fails too, the answer and the log say so, and the next use of the container corrects it. So the Pod has the policy of the request that was saved last of those that succeeded. The other settings of a `PUT /api/pods/{podID}` whose policy could not be applied are saved, and the answer says that too; other windows get `pod_updated` for what is stored. If its limits are stored but the engine does not take them, because another request changed one of them meanwhile, the rest of the request is applied all the same, its firewall policy too, and the answer (`500`, or `429` if they exceed the quota) says that everything was saved but the limits were not applied, and why, and names both if the policy could not be applied either; other windows get `pod_updated` for what is stored; who is no owner any more by then gets `404` without the engine's words. An import fills in the settings that are empty when it writes them. The rules are loaded into one run of the Pod's `ratchet-fw` sidecar: if it was started again or replaced outside Ratchet (`State.StartedAt` or its ID differ), the next use loads them again. The engine can carry out a load that was given up, because the client left or the time was over, much later. So each load has an ID and creates a chain of that name first, in a table of its own (`ratchet_loads`), and the next load leaves the chains of those that were given up (every one that failed, unless nft itself is seen to have refused it): the kernel then refuses such a late one as a whole. After 100 loads into the same sidecar that were given up, nothing more is loaded into it: the Pod's container and the sidecar are replaced, which ends what runs in the Pod, and a warning is logged. Ratchet knows them until it restarts; a load that was given up before that can still change the rules after it. The sandbox manager reads the firewall policy, like the limits, from the store whenever it uses the Pod's container, because a running turn has the Pod as it was when it began. If the store cannot be read, it takes the policy it read last (one that was taken back is not that any more), or that of the caller, which can be older, if it has a stricter mode (`offline` before `strict` before `standard`) or none was ever read; each time it logs a warning that names the Pod and says which. That is only for a use of the container: a request that changes the policy fails then, and it fails with `409` if the stored policy is not its own any more when it is applied. It never succeeds for another policy than the one it has.
- **`vault_config`**: `user` (PK), `public_key_b64` (65-byte uncompressed P-256 Vault public key), `prf_salt_b64` (32-byte WebAuthn PRF salt), `recovery_wrapped_key` (PBKDF2-HMAC-SHA256 + AES-256-GCM wrapped Vault private key), `created_at`, `updated_at`.
- **`webauthn_credentials`**: `id` (credential ID PK), `user`, `name`, `public_key_cose` (CBOR COSE public key), `sign_count`, `prf_salt_b64`, `wrapped_key` (HKDF-PRF + AES-256-GCM wrapped Vault private key, empty for login-only keys), `can_login` (boolean, `1` for FIDO2 login passkeys), `user_verification` (`preferred` CTAP2 default | `required` strict PIN), `transports_json`, `created_at`, `last_used_at`.
- **`auth_sessions`**: `id` (PK), `token_hash` (UNIQUE SHA-256 of cookie secret), `user`, `credential_id`, `user_agent`, `ip`, `created_at`, `expires_at`, `last_seen_at`, `revoked_at`.
- **`auth_bootstrap_tokens`**: `id` (PK), `token_hash` (UNIQUE SHA-256), `user` (suggested username for `bootstrap`/`invite`, or target `users.id` for `enroll`), `purpose` (`bootstrap` | `invite` | `enroll`), `role` (`admin` | `user`), `invited_by`, `max_pods`, `max_running_pods`, `max_total_cpus`, `max_total_memory_mb`, `created_at`, `expires_at`, `consumed_at`.
- **`user_settings`**: `user` (PK), `image_base_url` (optional OpenAI-compatible image endpoint override), `image_api_key` (sealed, see above; account-level API key usable by any bot in the user's own Pods for `generate_image` / UV avatar painting, never exposed in Pod container env vars or GET responses), `image_model` (default `gpt-image-1`); the server's own key (`RATCHET_IMAGE_API_KEY`) goes only to the server of `RATCHET_IMAGE_BASE_URL` (default OpenAI): an account with a URL of another server and no key sends none, and an answer that asks for one says to add it (`imagegen.Account`), and no image key follows a redirect to another server (`internal/origin`, below); a user with no image settings uses only the server-wide URL and key if the server has them, otherwise image generation tells them to set one up: the settings are those of the signed-in user in the web UI and of the Pod's creator (`created_by`) for its bots, never another user's; only an admin's account may store or use an `ssh://` address, as the server starts an `ssh` process for it: other accounts are refused on saving and on listing models (`403`), and one that is stored from when the account was an admin's is not used, nor its key and model, judged at each use (`imagegen.Account`); an `ssh://` address in `RATCHET_IMAGE_BASE_URL` serves everyone, but others than admins are shown only its host (`ssh://host`), which stands for the server's own when it is sent back; when its tunnel fails they get a general message, as for the speech and transcription servers, and so does everyone from a bot's `generate_image`, as others can read the bot's timeline; ssh's own words, the user and the path go to the server's log, and an error text of the service behind the tunnel reaches them without the user and the parts of the path, also percent-encoded (`sshconn.PublicError`). What can remain visible there: the port, a part of the path named `v1`, a part in an encoding other than UTF-8 (`caf%E9`), with `+` for a space, HTML-escaped (`&amp;`) or in another form such as base64, a word that the length limit of the quoted answer cuts, and the text of a successful answer. If the address is longer than 2 KiB or the error text than 8 KiB, they get the general message. An image address of more than 2 KiB is refused on saving (`400`); an `ssh://` address whose user or host starts with `-`, or that has spaces, control characters, a password, or a port that is no number from 1 to 65535, is refused on saving (`400`) and never given to `ssh` (`sshconn.ParseAddress`, also for the speech and transcription servers), `tts_pronunciations_json` (global Phonon TTS phonetic word & domain replacement rules, pre-populated with defaults such as `doctl` $\rightarrow$ `Doe cuttle` and `d.rymcg.tech` $\rightarrow$ `D dot rye mik Jee dot tech` and editable/removable by the user; a copy of the Pod owner's effective rules is written to `/workspace/.ratchet/tts-pronunciations.json` in each of their running Pods, on save and on boot, as `{rules, is_custom, updated_at}`, for programs in the Pod that speak to a TTS server themselves), `updated_at`.
- **`bots`**: `id` (PK), `pod_id` (FK), `name` (`UNIQUE(pod_id, name)`), `display_name`, `description`, `system_prompt`, `model`, `vision_model`, `reasoning_effort`, `temperature` (0 to 2, others are refused with `400`; `0` means the model's default and is not sent to it), `context_window`, `default_cwd`, `env_json` (`enc:v1:...` AES-256-GCM sealed under the Pod DEK on encrypted Pods), `disabled_skills_json`, `tts_enabled`, `tts_voice`, `tts_style` (voice style ID, `''` = default; see `internal/voicestyle`), `tts_style_prompt` (custom spoken-style prompt, kept only for the `prompt` style), `avatar_head` (`ratchet`, `cyber`, `goldeneye`), `avatar_config` (JSON — Ratchet vector-CRT theme/morph/chest config **and** Goldeneye 3D morph/texture/retro config coexisting in one object), `archived` (boolean, default `false` — hides the bot from the sidebar/roster, pauses turns/schedules/webhooks, and unlocks permanent deletion), `sort_order`, `active_schedule_count` (count of `enabled` schedules on active bots, broadcast via `bot_updated`), `active_checkpoint_id`, `state`, `kind` (`bot` \| `task`), `parent_bot_id` (empty for real bots; the owning parent's ID for tasks), `task_title` (`enc:v1:...` under AAD `bots.task_title` on encrypted Pods), `task_title_manual` (boolean — a manually-pinned title is never auto-overwritten), `task_description` (`enc:v1:...` under AAD `bots.task_description`), `task_description_manual` (boolean — a user- or `start_task`-supplied description, never overwritten by first-prompt inference), `task_status` (`open` \| `closed`), `task_seq` (monotonic per-parent sequence, never reused), `task_closed_at` (Unix nanos; `0` while open), `task_result` (`enc:v1:...` under AAD `bots.task_result`), `task_context_snapshot` (`enc:v1:...` under AAD `bots.task_context_snapshot`; frozen parent context, never serialized to API JSON), `task_origin` (`''` | `user` | `bot` — a bot-initiated task created via `start_task` carries `bot`; an empty/legacy value is treated as user-origin so ongoing tasks never unexpectedly auto-wake their parent), `task_reported_to_parent` (boolean — set when the user explicitly reports a user-origin task back to its parent, authorizing the parent's `send_to_task` evaluation/send-back loop), `next_task_seq` (the parent's next `task_seq` allocator), `created_at`. Indexed by `idx_bots_parent(parent_bot_id)` (created in the migration path so it exists for both fresh and pre-task databases).
- **`task_chains`**: `chain_id` (PK), `task_id` (`REFERENCES bots(id) ON DELETE CASCADE`), `pod_id`, `created_at` — maps a message `chain_id` to the task that owns it so inbound replies route back to the owning task; indexed by `idx_task_chains_task(task_id)`.
- **`skill_sources`**: `id` (PK), `scope` (`global`, `pod`), `pod_id` (nullable FK), `name`, `repo_url`, `ref`, `local_path`, `updated_at` (tracks UI-installed Git skill repositories for one-click updates/removal).
- **`messages`**: `seq` (AUTOINCREMENT PK), `bot_id` (FK), `pod_id` (FK), `role`, `event_type`, `sender`, `sender_pod_id` (nullable FK), `chain_id`, `hop_count`, `content`, `reasoning_content`, `tool_calls_json`, `tool_call_id`, `blob_id`, `token_estimate`, `created_at`.
- **`messages_fts`**: SQLite FTS5 virtual table indexing `messages(content)` filtered by `bot_id`, kept by triggers on `messages`. Opening the database replaces a trigger only if it differs, in one transaction, so a server that writes meanwhile loses nothing, and indexes messages that are missing (0.4 s for 200,000 messages if none is), in batches of at most 500 messages or 1 MB, between which a server can write. It takes out what has no message, and left-over messages of a deleted bot (`db-orphans` in `ratchet doctor`), which no search returns. Every transaction of the store that can write takes the write lock when it begins, and so waits for another process (up to 30 s, `model.StoreBusyTimeout`, as every connection to the database does) instead of failing at once. The server has one connection, so meanwhile it answers only what needs no database, such as `/healthz`; after 5 s it logs that a write has not finished. Each connection gets its pragmas (`busy_timeout`, `foreign_keys`, `synchronous`) from the data source name, because one whose call was cancelled is replaced by a new one. Opening a database that is up to date takes no write lock. `ratchet doctor`, `auth users`, `auth sessions`, `llm list`, `llm grants` and `llm usage` open the database read-only, without migrations. `ratchet db clean-orphans --apply` deletes the rows that `db-orphans` counts: one query finds them for both, and the transaction is rolled back unless each table has lost exactly that many rows, none is left and no foreign key is broken. It opens the database with SQLite's `locking_mode=EXCLUSIVE`, which fails while any other connection has it open: in WAL mode each connection keeps a shared lock on the file from its first read until it closes. As the server's one connection is replaced after a cancelled call, `store.Open` keeps a second one for that lock, which does nothing else. A server of an older version has no such connection and is not always noticed: it must be stopped by hand before `--apply`. Rows with `''` in a foreign key are counted apart and never deleted only because of it, and `--apply` refuses while there are any.
- **`checkpoints`**: `id` (PK), `bot_id` (FK), `covered_through_seq`, `summary_markdown`, `token_estimate`, `created_at`.
- **`mailbox_events`**: `id` (PK), `bot_id` (FK), `pod_id` (FK), `sender_pod_id` (nullable FK), `event_type`, `payload_json`, `chain_id`, `hop_count`, `status`, `created_at`. An event with status `admitting` is being taken in: its message is not stored yet. Those that a server left so are removed when the next one starts (`ratchet serve` only: another command can open the database while a server takes one in). `dropped` is final: the bot was archived before the event was dealt with (see "Archiving drops the queue"); `done` means that a turn had it.
- **`webhooks`**: `id` (PK), `slug` (UNIQUE), `pod_id` (FK), `target_bot_id` (FK), `secret_mode` (`bearer`, `hmac_sha256`), `secret_value` (sealed, see above), `prompt_template`, `enabled`, `last_triggered_at`.
- **`schedules`**: `id` (PK), `bot_id` (FK), `kind` (`once`, `cron`), `spec`, `prompt`, `next_run_at`, `enabled`.
- **`pod_preview_bookmarks`**: `id` (PK), `pod_id` (`REFERENCES pods(id) ON DELETE CASCADE`), `name` and `path` (`enc:v1:...` sealed under the Pod DEK on encrypted Pods), `port`, `sort_order`, `created_at`. `pods.preview_key` (unique when set) holds the random label used in the Pod's preview hostnames.
- **`pod_boot_files`**: `(pod_id, kind)` PK (`pod_id` `REFERENCES pods(id) ON DELETE CASCADE`; `kind` is `bootstrap` or `services`), the content the owner last approved (`pin_json`, `pinned_by`, `pinned_at`) and at most one approval, open or denied, or a file that cannot be approved (`ask_id`, `ask_status`, `ask_json`, `ask_problem`, `ask_container`, `ask_at`, `decided_by`, `decided_at`). `pin_json` and `ask_json` hold SHA-256 and content, `enc:v1:...` sealed under the Pod DEK on encrypted Pods. Rows exist only in bash approval mode `all` (§4.3).

---

## 8. Bot Tasks (Nested Task Threads)

A real bot can delegate work to **child tasks**: independent threads nested one
level under their parent. A task is a second row in `bots` (`kind = "task"`)
carrying an internal `<parent>--t<N>` slug, its own `task_status`, and its own
timeline of messages. Tasks share the parent's Pod and `/workspace`, and at turn
time inherit the parent's **live** configuration (`effectiveBot`), so edits to a
parent's model, system prompt, env, skills, avatar, or TTS flow straight into
every in-flight and future task turn without copying config.

### 8.1 Task Lifecycle

```mermaid
stateDiagram-v2
    [*] --> Open: "create"
    Open --> Closed: "close / complete_task"
    Closed --> Open: "reopen / user_message"
    Closed --> Deleted: "DELETE (204)"
    Deleted --> [*]
    note right of Open: DELETE while open returns 409
    note right of Closed: parent archive/unarchive keeps each task's status, except for a one-off task that is cut
```

- **`open` ↔ `closed`:** A task starts `open`; `complete_task` (the LLM, on a
  bot-origin task only) or a user **Close** marks it `closed` and records
  `task_closed_at` + `task_result`. A user **Close** is silent by default
  (`notify_parent=false`) so ongoing/exploratory tasks close quietly without
  waking the parent; the **Close & Notify Parent** option (`notify_parent=true`)
  marks the task `task_reported_to_parent` and wakes the parent with the
  deliverable. **Reopen** (or a new user message — see §8.5) flips it back
  `open`, clearing `task_closed_at` while retaining the prior result as history.
- **User-origin vs bot-origin tasks:** a task created via the HTTP API is
  `user`-origin and is **verified and closed by the user** — it never
  auto-completes or auto-notifies its parent. A task created via `start_task` is
  `bot`-origin and auto-notifies its parent via `complete_task` when done. An
  empty/legacy `task_origin` is treated as user-origin so existing tasks never
  unexpectedly auto-wake their parent.
- **Blank user tasks:** `Engine.CreateTask` trims `title`, `description` and
  `prompt` (`prompt` falls back to `description`) and pins each non-empty field
  (`task_title_manual` / `task_description_manual`). A user task created with
  no prompt and no description is **blank**: it logs the parent's `started`
  `task_event` (empty summary) and broadcasts `bot_created`, but allocates no
  chain and delivers nothing, so it stays `open` + `sleeping` with zero messages
  and never wakes the LLM until the user sends its first prompt. Until a title
  exists, tasks display as `Task #<task_seq>` (server task events, web UI and
  push notifications alike).
- **Parent archive/unarchive is status-preserving:** archiving (or restoring) a
  parent cascades only its `name` and `archived` flag to child tasks
  (`cascadeParentNameToTasks`); each task's own `open`/`closed` status is left
  untouched, except for a one-off task that loses events (below). A task of an archived parent is hidden from the sidebar, and
  reopening one whose parent is archived returns `409`.
- **Archiving drops the queue:** the transaction in `EditBot` that archives a bot
  also sets every unfinished `mailbox_events` row of the bot and its tasks to
  `dropped`: `pending`, `paused_hop_limit`, `paused_budget`, the `processing` ones
  of a turn that the archive cancels, and `admitting`. Each log that lost events gets
  one `system_notice` with their number ("Archived: 2 waiting events were dropped and
  will not be answered."), nothing of their content. The note has the role `user`,
  like the notice after a restart, so that the bot knows after unarchiving not to
  answer the messages above it. A message accepted just before the archive so stays
  in the log, unanswered.
  - *No way back:* `UpdateMailboxStatus` never changes a `dropped` row, so neither a
    turn that puts back an event it had claimed nor an admission that finishes late
    can queue it again. Unarchiving and restarting Ratchet wake nothing.
  - *Who waits is told:* another bot that waits for the archived one or its tasks gets
    a `system_notice` (`Bot "b" was archived before it was done with what you asked of
    it. It will not answer.`; `"pod-slug/b"` in another Pod) and an event, on the chain
    of the request, that has it go on (`BotArchivedNote`). For a message that was parked
    at the hop limit it has the hop of the turn that sent it, not the one too many.
    Told are the senders of the dropped messages, who asked for a task that is closed (next point), and those for
    whom a dropped task or approval result was meant; each is told once. If a task
    asked, the note goes there, or to its bot if the task is closed. A bot that is
    archived itself is not told, nor one of a locked Pod: nothing can be stored there,
    and the server log says so. The note is stored in the transaction of the archive,
    so a restart does not lose it.
  - *A one-off task that is cut:* one that a bot started and that loses events would
    stay open with nothing to go on with. It is closed in the same transaction, with
    `ArchivedTaskResult` as its result and a `closed` `task_event` in its log and its
    parent's; its timers are cancelled. One whose first message is refused because the
    archive came first is closed right after (`closeUnstartedTask`). Tasks of the user,
    open-ended ones, and those that lost no event stay open.
  - *Late events:* `EnqueueMailbox` refuses an archived bot (or a task of one) with
    `ErrBotArchived` in the `INSERT` itself, whatever the source: user, Matrix,
    webhook (`409`), another bot, timer, monitor, process exit, approval, restart
    notice. If the message was stored just before the archive, the refused delivery
    writes the note for it.
  - *A turn under way:* `EndBot` cancels it and does not wait. A turn cut short puts
    its events (also those it took in later) back to `pending`, so the archive drops
    and counts them whether the turn has ended or not, and if the archive fails they
    wake the bot again. Its context carries its event's ID (`model.WithTurnEvent`), and
    the store refuses each message or event from such a context, in the `INSERT`
    itself, once that event is `dropped`, or gone with a reset of the Pod: nothing of
    the turn comes after the note, however long it takes to stop and also after
    unarchiving, or into the emptied log. Tool calls it left open are answered with an
    error before the note; so are those of a turn that Stop ends. What it spent stays in the usage
    records. A final answer and the `done` of its events are stored in one transaction
    (`Message.EndsEvents`), so a turn that finished first gets no note.
  - *Taken again:* a message that waited for "resume hops" is put in the log by the
    turn that takes it in. The same transaction marks its event `already_appended`
    (`Message.OfEvent`), so if that turn is cut, by a failed archive or by a restart,
    the message is not put there a second time.
  - *A task that completes:* `complete_task` closes the task, ends the turn's events,
    cancels its schedules, and stores the result and the event for the parent in one
    transaction (`Store.CompleteTask`). A cut finds the task open and the parent not
    told, or both done; an archive just after it drops the parent's event with a note
    in the parent's log. The task's running jobs go to the parent before that, and
    back if it fails. Stop ends the wait for a busy database, and the task stays open,
    also if other writes of the server wait. For this, what the Stop request reads
    before it is let through (session, user, bot, Pod, membership) has a read-only
    connection of its own (`ForStop`), and how to cancel a turn has a mutex of its own
    (`cancelMu`): the engine's is held during some reads. So Stop also goes through for someone whose
    access is being taken away by a write that still waits, which does no harm. All
    other requests share one connection: one that comes while that write waits queues
    behind it, and is judged by what it has changed. Stop is answered when it has stored the bot's
    state, and the jobs go back to the task: both after the wait. It does not count as a
    use of its session.
    A user who closes a task with a report to its parent takes the same transaction.
    A message that reaches the task during its last step is still answered, also if
    an archive that then fails had cut that step.
  - *The same request again:* a dropped event gives up its `request_id`, so a webhook
    sent again after unarchiving runs as new, once.
  - *Unarchiving* drops likewise what an older version left queued.
  - *Schedules* do not fire while a bot is archived. Unarchiving skips what came due
    meanwhile: a cron schedule goes on with its next time, a one-shot timer is over,
    and so is a cron schedule that no date matches.
    A note like the one above says how many ("Unarchived: 1 timer that came due while
    archived was skipped."), so that the user can set a timer again.
  - Deleting a bot or a Pod deletes its events with it.
- **Permanent delete is closed-only:** `DELETE /api/bots/{taskID}` on an open
  task returns `409` ("task must be closed before it can be permanently
  deleted"); a closed task deletes with `204` (its messages, mailbox,
  `task_chains`, and caches cascade). Deleting a parent cascades to its tasks.

### 8.2 Task Execution & Multi-Turn Routing

```mermaid
sequenceDiagram
    actor User
    participant Parent as "Parent bot"
    participant Task as "Task (parent--tN)"
    participant Store as "SQLite (bots, task_chains)"
    participant Sibling as "Sibling bot"

    User->>Parent: "create task (title, description, prompt)"
    Parent->>Store: "CreateTask + freeze parent snapshot (checkpoint + ≤40 msgs, ≤16 KB)"
    Parent->>Task: "deliver(prompt) chain=c1 hop=0 (or hop+1 via start_task)"
    Note over Task: "run turn(s) with effectiveBot(parent config)"
    Task->>Store: "RecordTaskChain(c1, task_id)"
    Task->>Sibling: "send_bot_message(from=parent, task=taskID, chain=c1)"
    Sibling->>Task: "reply on chain c1 (reply_to_task echo / task_chains lookup)"
    Task->>Store: "complete_task: ReassignBotJobs→parent, CompleteTask (close, cancel schedules, result and event for the parent)"
    Task->>Parent: "task_event (completed) on fresh chain=c2, hop+1"
```

- **Creation freezes a bounded parent snapshot.** `CreateTask` calls
  `captureTaskSnapshot`: the parent's active checkpoint summary plus its most
  recent turns (up to `40` messages, each truncated to `600` chars, the whole
  snapshot capped at `16,000` chars). The snapshot is stored in
  `task_context_snapshot` and rendered at the top of the task's static prefix
  under `## Frozen Context Snapshot`, followed by a `## Current Task` section
  carrying the task identity, title/description, and its rules.
- **Sibling messaging is task-stamped.** A task sending `send_bot_message` sends
  **as its parent** (`from="<parent>"`) and stamps its own ID (`task="<taskID>"`),
  recording the outbound `chain_id` in `task_chains` on every send. The receiving
  model is instructed (in the core operating instructions) to echo that `task`
  attribute back as `reply_to_task="<taskID>"`, so batched multi-chain turns
  reply to the correct task.
- **`complete_task` is terminal.** It cancels the task's schedules, hands its
  still-running background jobs to the parent, closes the task with
  `summary` (+ optional `facts`), persists a `completed` `task_event` on the
  task's own thread, and — when the hop budget allows — delivers that same
  `task_event` to the parent carrying `hop+1` (`authority="delegated_user"`),
  waking the parent exactly once (on a **fresh `chain_id`** for user-requested
  tasks, or on the requester's preserved `chain_id` for peer-requested tasks so
  cross-pod `replyAllowed` and `task_chains` routing hold).
- **Cross-bot task relay & mixed-turn ownership (`turnEventContext`):** When a
  bot starts a child task while handling a peer bot's `bot_message` (or an
  unbroken peer-requested `task_event`), it records the peer requester
  (`task_requester_bot_id`, `task_requester_pod_id`, `task_requester_chain_id`,
  `task_requester_hop`, `task_requester_task_id`) so completion wakes the parent
  on the original chain and instructs it to relay the deliverable back via
  `send_bot_message`. Turn ownership distinguishes two concepts:
  - **Direct human input (`isHumanUserEvent` / `hasUserInput`):** strictly
    `user_message`, `interview_response`, and `secret_response`.
  - **User-owned turn (`userOwned`):** direct human input **or** a
    user-requested `task_event` completion (empty requester). Once a turn is
    `userOwned`, user work wins symmetrically in both arrival orders
    (`[userTask, peer]` and `[peer, userTask]`): peer events cannot take over
    requester/chain/hop for that turn so user work never leaks to a peer bot.
  - **Machine-originated events** (`process_event`, `monitor_event`,
    `timer_event`, `webhook_event`, `system_notice`) are neither human input nor
    user-owned; arriving mid-turn or coalesced into a peer turn they are no-ops
    on `turnEventContext`, preserving the active peer requester, chain, and hop
    count.
  - **Accepted mixed-turn trade-off:** if a user-owned event (a human message or
    an unrelated user-requested task completion) enters a peer-started turn
    mid-turn, the peer requester and reply chain are dropped for that turn
    rather than deferring or re-queueing the peer event. Any cross-pod
    `send_bot_message` reply attempt to that peer during the same turn is
    refused with an explicit user-owned-turn error explaining why.

### 8.3 Config Inheritance, Per-Task Models & Shared Workspace

- **Single shared live overlay (`model.ResolveEffectiveBot` / `model.OverlayTaskFromParent`):**
  `actor.Engine.effectiveBot`, `llm.Router.ResolveBotModel`, and
  `server.Server.effectiveBotForRequest` all share the exact same resolution
  helper so they never disagree. Before every LLM iteration, compaction, vision,
  or TTS summary call, a task's parent is re-read and its live `Model`,
  `VisionModel`, `VisionLLMModelID`, `Temperature`, `SystemPrompt`, `Env`,
  `DisabledSkills`, `TTSEnabled`, `TTSVoice`, `TTSStyle`, `TTSStylePrompt`,
  `AvatarHead`, `AvatarConfig`, `DefaultCwd`, and `TaskShareParentContext` are
  overlaid onto the task row while preserving the task's identity, metadata,
  `State`, `ActiveCheckpointID`, and fixed per-task `LLMModelID`.
- **Three-level task model precedence:**
  1. The task row's own `llm_model_id` (optional per-task choice in
     `TaskCreateRequest` / "New task with options…", fixed for the task's life
     and rejected on `PUT /api/bots/{taskID}`).
  2. The parent bot's live `task_llm_model_id` ("Model for tasks" in Bot
     Settings; applies to both `one_off` and `open_ended` tasks, whether
     started by `start_task` or by the user; changing it affects new tasks and
     in-flight tasks with no explicit override).
  3. The parent bot's own chat model (`parent.llm_model_id` → Account Default).
  Bots cannot choose a model (`start_task` has no model parameter). Selectable
  task models must be accessible to the Pod owner (and the acting editor when
  distinct), enabled (model + endpoint), and tool-capable (`supports_tools`),
  validated server-side on save and again at every use.
- **Model-specific settings, vision, metadata, compaction, voice & usage:**
  - When a task uses a task-specific model (level 1 or 2), its context window
    (and compaction thresholds) and default reasoning effort come from the chosen
    model's record rather than the parent's `ContextWindow` / `ReasoningEffort`.
  - A pre-turn overflow check runs before calling the provider so a live switch
    to a smaller-window task model compacts older history first (or surfaces a
    legible error notice if still over budget — never a provider 400 loop).
  - Task compaction and task TTS/voice summaries run on the task's model.
  - Vision uses the task's model if it supports vision, otherwise the parent
    bot's vision model.
  - Async task title/description generation (`task_metadata.go`) stays on the
    parent bot's model.
  - Usage ledger rows attribute every call to the model actually used (task
    model or fallback) with `(BotID = parent.ID, TaskID = task.ID)` across all
    purposes (`turn`, `compaction`, `vision`, `voice_summary`, `tts_text`), and
    `task_title` to the parent's model with `(parent.ID, task.ID)`.
- **Fallback & deduped notice:** if a task's chosen model is deleted, disabled,
  has a disabled endpoint, has its grant revoked/dormant, or loses
  `supports_tools` (including mid-task or in `verifyTargetBeforeDispatch`), the
  task falls back directly to the parent bot's model (never a third model) and
  appends a UI-only `system_notice` once per `(model_id, cause)` tracked in
  `bots.task_fallback_noticed_key` (cleared if the model recovers so a later
  loss notifies again). When fallback triggers, the task's own content is sent
  to the parent's model. Notices and UI badges never disclose an inaccessible
  model's name, wire ID, or grantor (showing `"unavailable model"`). Grant
  budget exhaustion (`model.ErrGrantBudgetExceeded`) is explicitly **not** a
  fallback trigger and fails closed (including during pre-turn overflow
  compaction and as a permanent refusal in the Matrix bridge).
- **Cross-endpoint isolation & encrypted Pods:** cross-endpoint-ness is a
  property of the task's **configured** chat model endpoint (task pin, else
  parent's `task_llm_model_id`) vs the parent's **configured** chat model
  endpoint (`llm_model_id`, else Account Default), read directly from the store
  (never from momentary fallback/env-fallback state or vision/compaction/TTS/title
  targets) and failing closed whenever an endpoint is unknown or missing. When
  a task's configured chat model is on a different endpoint from its parent's
  chat model, the task still receives its prompt, `MEMORY.md` (with a UI
  warning), and workspace files, but parent conversation context
  (`task_context_snapshot` suppressed at creation and re-evaluated per turn
  iteration from one consistent overlay snapshot so a mid-turn live switch
  strips the frozen snapshot before the next request leaves,
  `read_parent_history`, `list_tasks`, and sibling `read_task`) is withheld
  with legible refusals unless the parent bot has opted in via
  `task_share_parent_context`. A sticky per-task `holds_parent_context` flag is
  set once a task sends a prompt containing its parent's frozen snapshot or
  receives content from `read_parent_history`, `list_tasks`, or sibling
  `read_task`. If a task with `holds_parent_context` set would later run on a
  different endpoint from its parent while `task_share_parent_context` is off,
  it stays on the parent's chat model instead with a one-time notice and
  matching sidebar/header model display (running on the configured model again
  once sharing is enabled). Note that a task on a non-vision model sends its
  images, prompt, and `MEMORY.md` to the parent's vision model, wherever that
  vision model is hosted (while keeping parent history withheld if the task's
  configured chat model is cross-endpoint). One shared pairing policy governs
  every write that creates or changes a bot's chat model, a bot's task model,
  a new task's pinned model, or reopens a closed pinned task
  (`POST /api/bots/{taskID}/reopen`, plus auto-reopen via closed-task
  message/interview delivery and `send_to_task`, evaluated on resulting pairings
  for the bot default and all open pinned tasks): turning
  `task_share_parent_context` on is strictly Pod-owner-only on any Pod (no editor
  or admin fallback), any new/changed cross-endpoint pairing is Pod-owner-only
  (`403`) on encrypted Pods (plus `confirm_cross_endpoint: true` / `409`; locked
  Pods return `423` first) and Pod-owner-only (`403`) on unencrypted Pods
  whenever `task_share_parent_context` is enabled, and archive restore onto an
  encrypted Pod clears `task_share_parent_context` and cross-endpoint bot/task
  model pins with restore warnings (while pre-`#165` archive imports set
  `holds_parent_context=true` whenever a task has both a non-empty snapshot and
  messages). `GET /api/account/llm` exposes response-scoped opaque
  `endpoint_group` tokens across own and granted models so the UI detects
  cross-endpoint combinations without exposing `endpoint_id` or `base_url` on
  granted views, and `default_endpoint_group`, the configured account default's
  token even while that model is disabled. Accepted owner-only residuals: changing the account default
  model (`PUT /api/account/llm/default`) can make a bot with no explicit
  `llm_model_id` cross-endpoint relative to an explicit task model (existing
  tasks holding parent context remain contained by `holds_parent_context` and
  configured-model withholding), and editing an endpoint
  (`PUT /api/account/llm/endpoints/{id}`) moves all models on that endpoint
  together.
- **`WorkspaceBotName`:** filesystem-scoped resources — `/workspace/bots/<name>/`
  (MEMORY.md), per-bot skills, and avatars — resolve to the **parent's live
  name** for a task, never the internal `<parent>--t<N>` slug, so a task and its
  parent share one workspace directory.
- **Avatar & TTS are inherited** from the parent via `effectiveBot`; there is no
  per-task avatar/TTS configuration.
- **Read-only `MEMORY.md` is a tool-level policy, not a sandbox boundary.** The
  `memory_update` tool is simply omitted from a task's tool list, and its
  dispatcher refuses it with an explicit error should it ever be invoked — the
  sandbox filesystem itself is untouched. Instead, a task **reads** its parent's
  memory (the `cached_bot_memory` lookup resolves `parent_bot_id`, and the
  prompt's `## Pinned Memory (MEMORY.md)` section reads the parent's
  `/workspace/bots/<parent>/MEMORY.md`), and passes **durable facts** to the
  parent via `complete_task(summary, facts)` rather than writing memory itself.

### 8.4 Task Tools

| Tool | Availability & Flat Parameters |
| :--- | :--- |
| `start_task` | Real bots only (a task cannot spawn its own children). Params (flat strings): `title` (required, short task name), `description` (required, one-sentence summary), `prompt` (optional, defaults to `description`). Blank (whitespace-only) `title` / `description` are rejected with `title is required` / `description is required`. Both are pinned as manual. Creates the task and delivers the initial prompt at `hop+1` (a bot-initiated delegation). |
| `send_to_task` | Real bots only (registered when `EnableStartTask`). Params: `task_id` (required), `message` (required). Validates the task belongs to this parent and (for a `user`-origin task) that the user has reported it; reopens a closed task and delivers the parent's revision notes as an `EventBotMessage` (`sender = parent.Name`, `authority = "delegated_user"`) on a fresh chain at `hop+1`. |
| `list_tasks` | Lists this bot's child tasks (or, for a task, its parent's tasks) with `id`, `title`, `status`, `description`, `created`, `closed`, and a truncated `result`. |
| `read_task` | Reads the transcript of a task under this bot's parent (bounded, optional `start_seq` / `end_seq` / `query` / `limit`, default `20`) via `SearchBotHistory`. |
| `read_parent_history` | Task-only. Reads the parent bot's history with the same bounded `start_seq` / `end_seq` / `query` / `limit` arguments. |
| `complete_task` | Bot-origin tasks only and terminal (omitted and refused for `user`-origin tasks, which the user closes themselves). Params: `summary` (required), `output` (optional, auto-captured from the task's latest assistant message when omitted), `facts` (optional). Closes the task, cancels its schedules, hands jobs to the parent, persists a `completed` `task_event`, wakes the parent with the full deliverable, and ends the turn with no further tool calls. |

- **Frozen context & static prefix:** the task's `task_context_snapshot` is baked
  into its static prefix (never re-derived from the live parent), keeping the
  prefix byte-stable for the turn and for compaction.
- **Roster & prefix exclusion (KV-cache preservation):** tasks are never listed
  in a parent's Pod Roster, offered as `send_bot_message` targets, woken at
  daemon startup, or included in cross-pod target rosters (`ListBotsByPod` /
  `ListAllBots` / `GetBotByPodAndName` all filter `kind = "bot"`). A parent's
  static system prefix therefore never contains task rows, so creating, opening,
  or closing tasks never invalidates a parent's `llama.cpp` KV prefix cache.
- **Async first-prompt metadata inference:** when a task's first turn runs on
  its first prompt (a `/task <text>` / `CreateTask` prompt at `hop 0`, or the
  first message sent to a blank task) and the task still has a blank,
  unpinned title or description, the actor makes a single P3
  (`PriorityCompaction`), `reasoning_effort=low`, `max_tokens=512`, no-tools
  LLM call (`internal/actor/task_metadata.go`) asking for a JSON
  `{"title", "description"}` (2–6 word title; one sentence ≤160 chars),
  parsed robustly (JSON, then `Title:` / `Description:` lines) and sanitized.
  It runs on a tracked goroutine (`e.wg`, 20 s timeout off `baseCtx`) that is
  spawned only **after the turn's first P0 LLM call returns**, so on a
  single-slot LLM it never jumps ahead of the interactive turn. It never
  touches `bot_state` or holds `Sandbox.EndTurn`, and still runs when turn 1
  ends in `complete_task`. It fires at most once per task (an in-process guard
  plus the rule that the thread has no checkpoint and no prior assistant reply).
  Results are stored via `Store.UpdateTaskAutoMetadata`, which atomically
  fills each field only if it is still blank and not manually pinned (a
  concurrent manual edit always wins; locked encrypted Pods fail closed with
  `ErrPodLocked`). A changed title logs a `titled` `task_event` on the task
  thread; any change broadcasts `bot_updated`.

### 8.5 Concurrency & Close Cleanup

- **Per-pod sandbox mutex released during foreground polling:** `RunBash` holds
  the per-pod `ps.mu` only across pod-state transitions (ensure, launch, job
  tracking) and **releases it during the foreground exit-receipt polling loop**,
  so other same-pod operations (`bash`, `read_file`, `write_file`,
  `manage_process`, …) run concurrently while a foreground command is still
  executing.
- **User Close cancels the active turn; `complete_task` does not.** A user
  **Close** (`POST /api/bots/{taskID}/close`) cancels the task's in-flight LLM
  stream/tool call via its `e.cancels` entry. `complete_task` instead ends the
  turn cleanly by setting the terminal `tc.completeTask` flag — it deliberately
  does **not** cancel its own turn context, so the tool result and any post-turn
  bookkeeping complete normally.
- **Close & Notify Parent (evaluation/send-back loop).** `CloseTaskWithOptions`
  with `notify_parent=true` cancels the turn, cancels schedules, hands jobs over,
  auto-captures the task's latest non-empty assistant message as `output` when
  none is supplied (bounded + `read_task` hint), marks the task
  `task_reported_to_parent`, appends a `completed` `task_event` on the task
  thread, and (in one transaction with the close) wakes the parent by delivering that same `task_event` on a fresh
  `chain_id` at `hop=1`. The parent then evaluates the deliverable and — if
  changes are needed — calls `send_to_task(task_id, message)`, which reopens a
  closed task and delivers the revision notes back to it.
- **Schedules are cancelled on close/completion** via `CancelSchedulesByBot`,
  which deletes every enabled schedule owned by the task and returns the
  cancelled list (prompts redacted while the Pod is locked) for the
  `cancelled_timers` report.
- **Running background jobs are handed to the parent** via
  `SandboxManager.ReassignBotJobs(podID, taskID, parentID)`, which rewrites each
  job's `BotID` **under `ps.mu`** and returns the sorted `ProcID`s for the
  `handed_over_procs` report. **Note:** these handed-over jobs live in the
  **in-memory `ps.jobs` map** and do **not** survive a daemon restart — this is
  pre-existing Ratchet behavior for all tracked background jobs, not something
  introduced by tasks.
- **Closed tasks block non-user wakeups; user messages auto-reopen at hop 0.**
  `deliver` rejects non-user events (`bot_message`, `webhook`, `timer`,
  `process_event`, `task_event`) for a closed task with `"task is closed"`. A
  `user_message` (or `interview_response`) instead auto-reopens the task and
  re-enqueues at `hop 0` on a **fresh chain**.

### 8.6 Automatic Chain Reply Routing

- **`task_chains` is durable** (SQLite), so chain→task routing survives daemon
  restarts.
- **Resolution order** in `routeTaskTarget`: an explicit `reply_to_task`
  override first, then the inbound `chain_id` → `task_chains` lookup; a closed or
  missing task falls back to the parent bot, and a sender never routes back onto
  itself (a task messaging its own parent on its own chain delivers to the
  parent, not back to the task). A match is only valid when the task is `open`,
  belongs to the resolved target's parent, and is not the sender.
- **Fresh `chain_id` on completion wake-up:** the parent is woken on a brand-new
  `chain_id` (never the task's own chains), so a later reopen cannot hijack
  parent ↔ sibling threads.

### 8.7 HTTP API & SSE

| Endpoint | Method | Effect |
| :--- | :--- | :--- |
| `/api/bots/{botID}/tasks` | `GET` | List a real bot's child tasks (viewer). A task ID is rejected `400` ("tasks cannot have child tasks"). |
| `/api/bots/{botID}/tasks` | `POST` | Create a task child (`TaskCreateRequest`: `title`, `description`, `prompt`, optional `llm_model_id`, optional `confirm_cross_endpoint`; with no prompt/description the task is created blank and is not woken). `400` for a task parent or invalid/non-tool/disabled/inaccessible `llm_model_id`; `409` if the parent is archived or if an encrypted Pod requires `confirm_cross_endpoint: true`; `423` if locked; `201` with the task on success. |
| `/api/bots/{botID}/close` | `POST` | User-initiated close (cancels turn, schedules, hands jobs over). Optional JSON body `{ notify_parent, summary, output, facts }`; an empty body / `io.EOF` closes silently (`notify_parent=false`). `notify_parent=true` marks the task reported and wakes the parent with the deliverable. `200` with the updated task. |
| `/api/bots/{botID}/reopen` | `POST` | Reopen a closed task. `409` if the parent is archived. |
| `/api/bots/{botID}` | `PUT` | On a task, only `task_title` and `task_description` are mutable (trimmed); any other field is rejected `400`. The edit is applied atomically and field-selectively (`Store.PatchTaskMetadata`): an omitted field keeps its value and manual flag, so a partial save never clobbers metadata inferred concurrently. Editing a field pins its manual flag (`task_title_manual` / `task_description_manual`) unless both the old and new values are blank, so saving only a description on a blank task leaves title inference open. A change to a non-empty title logs a `titled` `task_event`; the update broadcasts `bot_updated`. |
| `/api/bots/{botID}` | `DELETE` | Closed tasks only: `409` while open, `204` on success. |

- **Nested `bot.tasks[]`:** `GET /api/pods`, `GET /api/pods/{id}`, and
  `GET /api/pods/{id}/bots` attach each real bot's task roster under
  `bot.tasks[]` (ordered by `task_seq`). The roster is **hidden (nil) while an
  encrypted Pod is locked** so task metadata/ciphertext never leaks.
- **SSE:** task lifecycle broadcasts reuse the bot lifecycle events —
  `bot_created` (task creation), `bot_updated` (close/reopen/title/live-state),
  and `bot_deleted` (whose payload carries `parent_bot_id`). Structured
  `task_event` messages (`started` / `completed` / `closed` / `reopened` /
  `titled`) are appended to the relevant threads and broadcast as ordinary
  `message_created` frames.
- **`ScheduleListItem` task metadata:** `GET /api/bots/{botID}/schedules`
  enriches each schedule with `bot_kind`, and (for task-owned schedules)
  `parent_bot_id`, `task_title`, and `task_seq`, so the UI can group a task's
  schedules under its parent.

### 8.8 Encryption

- **Four distinct AAD scopes** (`vault.SealPodText`): `bots.task_title`,
  `bots.task_description`, `bots.task_result`, and `bots.task_context_snapshot`.
  `task_title_manual`, `task_description_manual`, `task_status`, `task_seq`,
  `task_closed_at`, and
  `next_task_seq` are stored plaintext (lifecycle metadata only).
- **Fail-closed locked reads/writes:** while an encrypted Pod is locked,
  `decodeTaskTextField` returns `""` (reads still succeed, leaking neither
  ciphertext nor legacy plaintext), and `sealTaskTextField` returns
  `ErrPodLocked` only when a non-empty value is being written — an empty value
  preserves the existing sealed ciphertext so non-secret updates still succeed.
- **`MigrateEncryptedPod`** seals legacy plaintext task fields (and everything
  else) when an unlocked encrypted Pod is migrated, and is a no-op for
  unencrypted Pods / `ErrPodLocked` while locked.
- **`SearchBotHistory` decrypts in Go** (encrypted Pods are never FTS-indexed),
  returning `ErrPodLocked` while locked; the task tools `read_task` /
  `read_parent_history` ride on it.
- **Locked-pod hiding of `bot.tasks[]`:** `attachNestedTasks` short-circuits
  while locked, so Pod/Bot listings never expose sealed task text or metadata.

### 8.9 Push Notifications

- **Title:** `<parent> › <task title>` for a task reply, falling back to
  `Task #<seq>` while the title is still empty (`taskDisplayTitle`).
- **Deep link:** `/#/bot/<taskID>` (the task's own ID).
- **Inherited mute:** a task inherits its parent's `MutedBotIDs` entry — muting
  a bot silences its tasks too.
- **Task-thread focus suppression:** a focused tab on the task suppresses its
  reply pushes (per-user presence via `IsBotFocusedByUser`).
- **Locked-pod redacted fallback:** for an encrypted Pod that is locked (or
  `redact_encrypted_pods` is set), the payload is zeroed to a generic redacted
  notice **before** any task title is read, so a locked encrypted Pod never
  leaks ciphertext `task_title` into a push title.

### 8.10 Backup / Restore (`pod_archive.go`)

Pod archives export task rows as a separate `tasks[]` roster (alongside
`task_chains[]`), and restore them **after** real bots:

- **No sandbox image:** a Pod archive never carries `sandbox_image` (admin-only, §2); a value in an imported manifest is ignored and the target Pod keeps its own.
- **Settings before files:** the approval mode, `egress_policy`, `env` and
  `extra_packages` are stored, where the target Pod has none of its own, before
  anything is extracted, and a container made without them is replaced. So a
  restored `bootstrap.sh` first runs with the archive's firewall, env and
  packages. The Pod is read again just before that container is made, so a
  setting its owner saves meanwhile counts. An import that fails later leaves the
  settings in place, and its error names those it stored (not with
  `rollback_on_error`, which deletes the Pod). If who began the import does not own the Pod
  any more, or that cannot be checked, `rollback_on_error` keeps it too, and its owner is
  told so. That is checked before the Pod's bots are ended, and again when nobody uses the
  Pod any more, before anything of it is removed. When the image with the packages
  cannot be built, the files are restored but no restored script or service runs:
  the next start builds the image again and runs them. The answer says so in
  `warnings`, with the build error. The resource limits (CPU, memory) are applied
  last, after the restored `bootstrap.sh` ran: with them a Pod can be over its owner's quota, which must not keep
  a backup from being restored.
- **Services after files:** no autostart service starts while an import runs, not
  even one of a container that has just booted. They start as at a Pod start when
  the import's last bootstrap is done (in mode `all`: once `services.toml` is
  approved). When the archive's settings replaced the container, all of them do.
  In a container that goes on, only those that never ran in it do: a service that
  runs goes on, with the definition it was started with, and one that was stopped
  by hand or ended stays so. After an import that failed they start from the files
  that are there; after a `bootstrap.sh` that failed they wait for the next Pod
  start.
- **The client may give up:** the import ends with the request only while the
  upload lasts. From the moment all of the backup is there, nothing more is needed
  from the client, and the rest (manifest, settings, image build, extraction,
  `bootstrap.sh`, bots and chats) goes on without it, so a proxy that times out
  during a long build costs neither the backup nor, with `rollback_on_error`, the
  new Pod. Reading the manifest may take ten minutes, and all that follows an hour.
  A second import is refused with `409` until the first has ended, and at most 80
  minutes after the client has left, should it hang.
- **Import id:** a browser can send an upload again by itself when the connection
  drops. So a page gives each attempt an id, `?import_id=` (16 to 64 letters, digits,
  `-` or `_`), on `POST /api/pods` and on the upload. The creation of the Pod counts
  once for an id: a repeated one is answered with the Pod that was made. So does
  the upload: a repeated one starts nothing, and gets `202` with `{state:
  "running"}`, or the result of the import that has ended (its error too, also when
  the Pod is gone); while the first one is still uploading it waits up to ten seconds
  for how that ends. An import that was refused, for want of access or because
  another one runs, leaves its id as it was: only a creation binds an id to a Pod before
  the import begins. `GET /api/imports/{id}` tells how the import is or went. Ids are
  per user and in memory only: 32 for each user, for 24 hours, and none after Ratchet
  was restarted.
- **An import id is no right to a Pod:** access is checked at each use. A repeated
  creation needs what reading the Pod needs (viewer), else `404`; an id is claimed
  for an upload only by a user who may import into the Pod (owner). The texts of
  an import that has ended (error, warnings, names of bots) go, in the answer, the event,
  `GET /api/imports/{id}` and a repeated upload, only to a user who has the owner's
  access at that moment. One who began it and lost that gets the bare state, also when
  the Pod is deleted later. When the check itself fails, no text is shown until it
  can be made; if the failed import removed the Pod by then, only the Pod's owner is
  told why. The texts of an encrypted Pod's import are not told by its
  id while it is locked.
- **How it ended:** the SSE event `pod_import`, to the Pod's owner and to who began
  the import (by user: the Pod can be gone), says `{import_id, state, pod_id, name,
  client_left, restored, removed, error, warnings}`, for every import that began,
  also when its upload was cut off. The web UI shows it, in a box that stays, when
  the client had left, or in the page whose own request got no answer. The New Pod
  form does not call a restore failed when the upload was complete but no answer of
  Ratchet came (connection lost, or a gateway's `5xx`): it closes, and a box says that
  the restore may still be running, until the end is known. The page keeps the ids of its
  restores (`sessionStorage`), and asks for their state when its event stream
  connects, after a reload (once `/api/me` told who is signed in), and when their Pod
  leaves the list; for an id the server does not know it says that the end is not
  known. When another user signs in in the same tab, the page drops the ids of the
  first one's restores, and does not follow them when that user comes back. A failure is also in Logs.
- **Too long:** an error after the import's own limit says that the restore took too
  long; one after a step's shorter limit (the setup of the workspace, `bootstrap.sh`)
  also names the step.
- **Pod deleted meanwhile:** the import answers `409`, at whatever step it was.
- **Over the quota:** if the owner's quota does not let the Pod run, the import answers `429` and says so, and
  `rollback_on_error` removes the Pod as after any other failure of an import whose
  requester still owns it.
- **Parent-first restore:** real bots are recreated first (in `sort_order`),
  building the old→new `parent_bot_id` map; tasks restore second, remapping
  `parent_bot_id` through it.
- **`-restored-N` dedup cascade:** a bot name already present in the target Pod
  is deduplicated to `<name>-restored-<i>` (starting at `i = 2`); task internal
  names are re-derived as `<deduped-parent>--t<N>`.
- **`task_event` `task_id` remap:** persisted `task_event` message JSON is
  rewritten (`remapTaskEventContent`) so `task_id` points at the restored task.
- **Consistent `task_chains` + `messages.chain_id` remap:** both the
  `task_chains` rows and every message `chain_id` are rewritten to fresh UUIDs,
  keeping a restored Pod's chain→task routing independent of the (possibly still
  live) source Pod.
- **Manual metadata flags preserved:** `task_title_manual` and
  `task_description_manual` travel with each exported task row and are restored
  as-is, so restored user-pinned metadata is never overwritten by inference.
- **`next_task_seq` sync:** `RestoreTask` bumps the parent's `next_task_seq`
  ahead of every restored `task_seq`, so tasks created after restore never reuse
  a restored sequence.
- **Re-encryption under the target Pod DEK:** `RestoreTask` seals the task text
  fields and `AppendMessage` seals message content with the **target** Pod's DEK
  (AAD scopes unchanged), so restoring into an encrypted Pod yields ciphertext,
  not plaintext.

### 8.11 Web UI

- **Context menu replaces the gear icon:** each bot row and task row carries a
  `⋯` button opening a portal context menu; right-clicking a row opens the same
  menu at the pointer. The **bot menu** offers *New Task / Settings / Archive |
  Unarchive*; the **task menu** offers *Edit / Close | Reopen / Parent Settings
  / Delete* (Delete only while closed). *Edit* edits both the title and the
  description (`PUT /api/bots/{taskID}`, pinning edited fields per §8.7).
- **1-click task creation:** *New Task* (and a bare `/task` in the composer)
  immediately creates a **blank** task (§8.1) and opens its thread without any
  form; nothing is sent to the LLM until the user types the first prompt, at
  which point its name and description are inferred (§8.4). `/task <text>`
  creates the task with `<text>` as its first prompt (no title or description
  supplied), so it starts working right away and gets an inferred name and
  description.
- **Nested, non-draggable task rows:** open tasks render indented under their
  parent (`task-row`), with a status dot and thinking indicator; unlike bot rows
  they are **not** draggable, so Pod/Bot drag-reorder only ever moves real bots.
- **Persisted closed-tasks toggle:** a `N closed tasks` disclosure (state kept in
  `localStorage` under `ratchet.closedTasks.<botID>`) expands the closed-task
  rows.
- **Task title bar & `task_event` cards:** the task's chat tile title bar
  shows a `parent › task title` breadcrumb (the parent opens on click), a
  Closed pill once closed, and the description as its tooltip; Close/Reopen is
  in the task's ⋯ menu. Structured `task_event` cards render on both the parent
  and task threads (Started / Completed / Closed / Reopened / Renamed), with a
  non-clickable `(deleted)` card when the task no longer exists and a bottom
  **completion card** on a closed task's own thread (summary + facts + Reopen).
  The deliverable on both cards is rendered as Markdown, sanitised like a bot's
  reply; its copy button gives the Markdown source. Summary and facts are plain
  text.
- **Close Task modal:** Close in the task's ⋯ menu (on its tile title bar or
  its sidebar row) opens a **Close Task** modal with a `Notify parent bot`
  checkbox (unchecked by default, so ongoing tasks close quietly with one
  click). When checked, optional *Note / summary* and *Deliverable / output*
  fields appear (the output placeholder notes the latest reply is auto-captured
  when blank); the submit button reads *Close Task* or *Close & Notify Parent*
  and posts `{ notify_parent, summary, output }`. Until the server
  answers the button has a spinner and does nothing more, and keeps the focus;
  the dialog can be dismissed (Cancel, ×, Escape: the close goes on), but not
  opened again for that task. A failure is shown in the dialog, or only as a
  toast if it was dismissed. After 30 seconds without an answer the dialog says
  so and can be used again; the answer still counts when it comes.
- **Whitelisted composer slash commands:** the composer matches only the
  whitelisted `/task` and `/interview` commands (plus autocomplete); any other
  `/`-prefixed text (`/workspace/…`, `/etc/hosts`, `/unknown`) is passed straight
  through to the bot as an ordinary message and never rejected.

---

## 9. Web UI (Grouped by Pod) & `drtctl` Workflow

### Web Interface Layout
- **Header and tile title bars:** the page header describes no bot; at every
  viewport width it is for workspaces and global controls only. It holds the
  workspace tab bar (always shown, even with one workspace or on a narrow
  window), **＋ Tile** on a wide grid or the **tile switcher** when tiles
  collapse (tools tucked away or one-tile narrow mode), the errors and
  schedules badges, and the user menu (the left sidebar toggle is the fixed
  Avatar TV, which follows the focused chat). Every tile—chat or tool—always
  has its own title bar at every width, even for a single tile or on a phone. A
  chat tile's title bar shows its status dot, bot name and Pod (or
  `parent › task`), the state pill, context usage pie, a `■` Stop button
  (screen-reader label "Stop <bot>") while that bot works, its ⋯ bot or task
  menu, and `×` to close the tile (including the last remaining tile). Stop, ⋯
  and `×` carry their own tile's id/bot id, so they never act on whichever tile
  has focus. When the header is too crowded (measured, not by breakpoint) the
  workspace tab strip shrinks first (scrolling sideways down to about one tab),
  then text labels drop to icons and counts, then the errors and schedules
  badges fold into a dot on the user button (whose menu has Logs and Active
  Schedules), and only then may the active workspace tab's name shrink further,
  so every control stays on screen.
- **One grid, no right sidebar:** the page is the Pods sidebar on the left and
  the tile grid. Terminal, Files and Preview are tiles in the grid; there is no
  right-hand workspace pane, resizer or Files / Terminal / Preview pill.
  - **Adding tool tiles:** **＋ Tile** in the header (for the focused chat's
    Pod), the menu of a Pod row (right-click or long-press the row: a Terminal,
    Files or Preview tile for that Pod, Restore views when it has views with no
    tile, New bot, Pod settings; Unlock instead of
    the tiles while the Pod is locked) and the tile switcher's "＋ … tile"
    entries when tiles are collapsed. A new tool tile stays bound to its Pod
    and goes beside the focused tile (or fills the grid in an empty workspace).
    A Pod row's `>_` follows the rule of a click on a conversation (see
    "Sticky conversations"): it focuses (or, on a narrow window, shows) the
    Pod's terminal tile in the active workspace, picking the focused one for
    that Pod first, else its first terminal tile; when that workspace has none,
    it switches to the first workspace in tab order that has one and focuses
    its first there; and it adds one to the active workspace when none
    is open anywhere (including in an empty workspace with no chat tile).
    **Shift+click** on `>_` always adds a new terminal tile to the active
    workspace. The keyboard goes to the tile the user last asked for, once its
    terminal is ready, and to no terminal they did not ask for: one that merely
    connects (in the workspace switched to, after a reload) does not take it,
    unless its tile is the only one there. None of these
    starts tmux or wakes the container: the tile's own **Start** does.
  - **The old sidebar's layout moves in once:** a browser that had the right
    sidebar open keeps its tools. On the first Pod refresh that finds a chat
    with a Pod, the stored sidebar layout (`localStorage["ratchet.wsTileLayout"]`)
    becomes a split beside the chat grid (`migrateSidebarLayout` in
    `web/tiles.js`, a pure function with fixtures): the sidebar's own
    arrangement and ratios are kept, and the tools get the share of the
    screen the sidebar had, worked out as the sidebar was laid out: a
    dragged width (`ratchet.workspaceSplitPx`) clamped to [220 px (300
    stacked, 480 side by side), shell − 380], else its default width (Files
    alone `clamp(236px, 16.5vw, 288px)`, Terminal, Preview or a stack
    `clamp(420px, 34vw, 620px)`, side by side `clamp(640px, 54vw, 1080px)`,
    at most shell − 420), and in either case raised to what the tools need to
    be shown (200 px a tool tile, so 6 + 200 / 0.3 px for two side by side at 0.3) as
    far as the chat keeps 380 px, so the migrated tools are not tucked away
    on the screen the sidebar showed them on. The window the migration happens to run in does not
    decide it: below a 1100 px shell (where the sidebar was one pane at a time)
    the share is that of a 1600 px window, and the chat side keeps at least a
    quarter. It may only raise it: the tools also get what they need to be
    shown in that window, as far as the chat keeps 380 px there (so the
    default Files, 264 of a 1600 px window's 1306 px, is 200 px and shown at
    1280 with the left sidebar open, not 199.3 px and tucked; a layout
    migrated in a wider window and then made that small can still tuck, as
    the sidebar was one pane there). Every tool becomes a tile bound to the focused chat's Pod.
    Preview is left out when the server said it has it off
    (not when `/api/me` gave no answer), or when the grid already has a Preview
    tile for the Pod. The migrated terminal
    keeps the tile id `sidebar`, so it attaches to the same tmux view (`v-sidebar`)
    and window as before and no view is left behind. A hidden sidebar, an empty
    or corrupt layout, or none at all adds nothing: a fresh browser (or one
    that only has the layout keys from before the sidebar's tiles) starts with
    the chat alone, where the sidebar used to open Files by default; ＋ Tile
    adds tools. It runs once per browser (`ratchet.sidebarMigrated`); the old
    keys are left as they were, unread.
    **The tree has a key of its own:** `ratchet.tileLayout.v2`, seeded on the
    first load from the key the app used before tool tiles
    (`ratchet.tileLayout`), which the migration above then completes; the
    flag now means "the new key is seeded and migrated". After the first save
    the old key is never read again, and the new code never writes or removes
    it (an empty tree is saved as such, so the key is never missing again).
    So a tab still running the old app across a server upgrade (the UI is not
    reloaded on upgrade; the Android app stays in memory) goes on saving its
    chat-only tree under the old key and cannot touch the new one: the two
    tabs diverge, which is fine. A layout change made there after the seeding
    is not seen by the new app. A rollback to the old app finds its own keys
    as it left them (`ratchet.tileLayout`, `ratchet.wsTileLayout`,
    `ratchet.workspaceSplitPx`), with the sidebar it had.
    **A failed save keeps the migration:** the flag is set only once the
    migrated tree reads back as written (from `ratchet.tileWorkspaces.v1`;
    in stage 2 from `ratchet.tileLayout.v2`). If that
    save fails (storage full or disabled), the tab runs on with the migrated
    tree in memory and leaves the flag unset; it sets it at its next save that
    sticks, and retries nothing else. A load before that migrates again from
    the old keys, which are never written, so the tools are not lost and not
    added twice. If the tree is stored but the flag's own write fails, the
    tree stays: since workspaces, the stored workspaces document is itself
    the record that the migration is done (a load that finds it migrates
    nothing), so the flag only matters to builds before workspaces, which
    know nothing else, and it is retried at each later save until it
    sticks. Stage 2 took the tree back out instead, to leave no half-state
    behind, which was harmless while the new key held nothing but the
    migration's result; once the document holds the user's workspaces,
    removing it at every save would lose them on the next load. A stage 2
    tab in that browser, seeing no flag, migrates again into its own key
    and touches nothing of the workspaces.
    **Several tabs:** a tab reads the flag before the tree at load and saves
    no tree until it has settled the migration: it runs it itself (storing the
    migrated tree before the flag), or, seeing the flag set by another tab (at
    a save, at its own check, or by a `storage` event), it takes the stored
    tree, keeping the chat it shows, and saves as usual from then on. So a tab
    that loaded its tree before another tab migrated can never save that tree
    over the migrated one. (Beyond that, two tabs still each save their own
    layout, the last save winning.)
- **Chat grid and tool tiles:** `#main` is a binary split tree of tiles
  (`web/tiles.js`, tested with `node --test`; saved per browser as the
  active workspace's tree in `localStorage["ratchet.tileWorkspaces.v1"]`,
  see **Workspaces** below). A leaf has a kind: a **chat** (one tile
  per bot; leaves stored before kinds existed are chats and load unchanged) or a
  **tool**: `terminal`, `files` or `preview`.
  Tool tiles stay fixed to their Pod in their workspace (there is no pod-following
  or pinning toggle). Terminal and Files tiles may repeat
  for a Pod, Preview at most once per Pod. A tool
  tile's title bar shows its kind (`>_ Terminal` with a connection dot,
  `📁 Files` or `🌐 Preview`), the Pod and `×`; it drags,
  drops and resizes like a chat tile, and a drop never replaces it (an open
  tile swaps places with it; a new chat cannot be dropped on its center).
  **Files tiles:** the Files state is split in two. A **Pod cache** (directory
  listings, open folders, request sequence numbers, lock and root errors, the
  `workspace_changed` auto-refresh queue) is shared by every Files tile of a
  Pod; a **view** (open file or folder, markdown view, line target, selection,
  scroll, upload status) belongs to one tile and Pod: each Files tile is a view
  keyed by its tile id for its Pod. So two tiles on one Pod
  show different files from one listing: a folder is fetched once, and a
  refresh or auto-refresh redraws every tile of the Pod. Everything works in
  a tile on that tile's own view and Pod: multi-select, the context menu,
  rename, delete, drag-move (also between two tiles of one Pod; a drag from
  one Pod's Files to another Pod's is refused), uploads
  dropped from the desktop, markdown links (they open in the same tile),
  images, video and the gallery. Keyboard shortcuts in a tree act only in a
  Files tile that is shown. Tree mode (Auto / Docked / Toggle), tree
  collapse and tree width are one preference for all tiles; Auto picks docked
  or toggle from each tile's own width. A workspace path dropped on a tool
  tile is never turned into a prompt reference.
  **Preview tiles:** each Preview tile (keyed by its tile id) has its own
  controller: Pod,
  mode (iframe or Live Chrome), port and path, device viewport and display
  zoom (seeded from the one saved default, which every tile writes), status,
  keepalive timer, Live Chrome WebSocket, canvas, stage observer and
  bookmarks list. A Pod's preview is live in **one tile at a time**: the
  server gives a Pod one headless Chrome viewport, so two Live Chrome views
  would fight over its size, and the same rule holds in iframe mode (two
  frames of one page would be two sessions of it, with nothing gained). The
  tile showing a Pod is the one the owner last picked (by opening the Pod's
  Preview, or with **Show here**) while it can still show the Pod, else the
  tile already holding the Pod's page, else the first candidate tile in the
  page showing it. Every other candidate tile of the Pod shows "Shown in another Preview tile"
  with **Show here** and **Go to it**. Opening Preview for a Pod that has a
  Preview tile focuses (or, on a narrow window, shows) that tile rather than adding one. The
  tile that hands a Pod over
  stops its keepalive and closes its socket, and leaves its mode and device
  viewport to the next tile: in Live Chrome the next tile joins the Pod's
  running page (no new navigation, its own size sent with the connection).
  The server keeps a Pod's Chrome for only 60 s after its last viewer, so a
  hand-over older than 50 s navigates to the saved port and path instead,
  and a join that finds no page (the server answers `stopped` with no port)
  navigates there too; either way the page loads again from that port and
  path, not from where it had been browsed to. In iframe mode the next tile's frame opens a new preview session, so the
  page loads again. A tile pinned to one Pod talks only to that Pod's
  endpoints whichever Pod is selected; its toolbar buttons act on the tile's
  own controller (found from the host's `data-preview-view`), and the toolbar
  sheds its labels and least used controls as the tile narrows (a container
  query). Moving or resizing tiles, or opening and closing others, keeps a
  Preview tile in the page: when the grid is rebuilt the tile is moved into
  its new place with `moveBefore()`, so its frame does not reload and its
  socket stays open (a browser without `moveBefore()` reloads the frame,
  as before). While anything is dragged, Preview frames and canvases let
  the drag through, so a tile can be dropped on a Preview tile. A
  `show_preview` step clicked in a chat goes to the Pod's Preview tile, or a
  new one beside that chat, and brings it into view. Closing a
  terminal tile deletes only
  its own tmux view (section 4.6); while its Pod is locked no delete is sent and
  the view is left to the orphan sweep (7 days). **Stop** stays Pod-wide. Focus: the focused
  chat drives the selected bot and the Avatar TV;
  clicking a
  tool tile gives it keyboard focus and its highlight without changing the
  selected bot (picking a bot or clicking a chat takes the focus back). Every tile, including the last chat tile, can be closed (`×` or **Alt+W**). When no tiles remain in the active workspace (`tileRoot === null`), `#main` renders a workspace **desktop** displaying the active workspace's name and instructions on adding tiles (clicking or dragging a conversation from the left sidebar, opening a Pod row's menu for Terminal / Files / Preview / New bot, or clicking a Pod's `>_`). **Locked Pod:** its
  tool tiles stay and show the lock screen (the terminal drops its connection,
  a Files tile closes its file and the Pod's listings are dropped, a Preview
  tile blanks its frame, clears its canvas, closes its socket, stops its
  keepalive and forgets its bookmarks), as its chat tiles do; after unlock the
  terminal shows Start or
  re-attaches, never starting tmux by itself, Files tiles list the Pod
  again, and a Preview tile loads its port again. **Deleted Pod:** its tool
  tiles are removed, and its Files cache and views are dropped.
  A Files view whose folder was deleted (also while its tile was hidden)
  goes back to the root's gallery.
  **Webview tiles:** a Webview tile is a tool tile pinned to a Pod and one of
  its configured views (section 4.7). Its only chrome is the title bar: the
  view's title, the Pod's name, ↻ (reload), ↗ (open in a new tab; the owner
  only, when iframes are allowed) and close; it has no toolbar, address bar
  or viewport settings and writes nothing to the saved Preview defaults. It
  reuses a Preview controller keyed by its tile id. An `iframe` view goes
  through the preview proxy at the view's own port and path; a `chrome` view
  uses the Pod's shared Live Chrome and follows the Preview tiles' one-tile
  rule above (it is a candidate like a Preview tile, shows "Live Chrome is
  shown in another tile" with **Show here** when another tile holds it, and
  leaves no hand-over of its own, so a Preview tile that takes the page back
  navigates to its own port and path; a `show_preview` step still goes to a
  Preview tile). An `iframe` view is never part of the hand-over. When the
  view cannot be shown the tile shows a page instead of the frame: the lock
  screen with Unlock (locked Pod); the Pod or service not running, with its
  state and **▶ Start** (the Pod, or the view's service; editors only, a
  viewer is told an editor can start it); a file with errors, with **Read the
  file again**; "This view is no longer configured" with **Close** (the view
  was removed from the file); "Only the Pod's owner can see its pages"
  (Preview is owner-only, so members see the state but no page); and a
  failed request with **Try again**. Starting goes through the services API
  (`POST …/services/{name}/start`), whose answer replaces the tile's
  snapshot. A hidden Webview tile (tucked behind the switcher on a narrow
  window, or a tool tile under 200 x 180 px) is unmounted like a Preview tile: it
  holds no preview ticket, keepalive or Live Chrome socket until it is shown.
  **Restore views:** nothing opens by itself. A Pod row shows a small dot
  while any of the Pod's configured views has a Webview tile in **no**
  workspace (its tooltip says how many). The Pod's menu has **Restore views
  (N)** while the shown workspace lacks a tile for some of them: it adds one
  for each view missing **from the shown workspace** beside the focused tile,
  (a focused tile not on screen, tucked away or behind the one-tile view,
  counts at the size it has with every tile side by side; where that would
  tuck the tools of a layout shown wide, beside the first other tile,
  largest first, where every tile stays shown, else beside the whole grid
  where that does, and only when nothing keeps it wide beside the focused
  tile all the same: `restoreViewsPlacement`; so with a chat and Files at
  1280x720, focus on Files, three views go beside the chat and stay shown),
  or in the grid's
  whole box in an empty workspace (as one group: a grid whose column count
  keeps every tile at 200 x 180 px where some count can, and of those gives
  each tile the most room, for its share of the focused tile's box, beside a chat at half of it, or
  as much as leaves the chat 380 px; so two to four views on a 1440x900
  window each get at least 280 x 270 px and the chat keeps its width; a
  group too big for the window tucks behind the switcher by the floors
  above, where one tool tile is shown at a time, so 32 restored views hold
  one preview session at most) and keeps the ones already open, so one view may be open in two workspaces
  by the user's choice (never twice in one: one tile per view per Pod per
  workspace, as for Preview); N is that number, and with none the entry is
  hidden. The dot follows a switch, a workspace closed here or in another
  tab, and another tab's tiles. The services panel marks each view "not
  open", "open in another workspace", or nothing. A Webview tile in a
  hidden workspace is unmounted like any tile there (no ticket, keepalive,
  socket or request) and loads again when its workspace is shown; closing
  a workspace asks the server nothing for its Webview tiles.
  The UI keeps one services snapshot per Pod: the GET answer (full for the
  owner, live state and view names for other members) updated by
  `pod_services` SSE events, fetched again on reconnect, after unlock, and
  when an event says the file changed; a locked event forgets it.
- **Where a bot's `show_file` / `show_preview` lands** (the owner's rule): the
  event's own Pod, never the selected one. Only a bot whose chat tile is on
  screen (in the active workspace, and not covered by a tool tile shown in
  its place) changes what is on screen: if the Pod has a tile of that kind,
  it is used (Files: the focused Files tile of the Pod, else the first Files tile of the Pod
  in tree order; Preview: the Pod's Preview tile as
  above), else a tile for the Pod is added beside that chat tile and
  loaded. A bot whose chat is not on screen moves nothing, not even the Pod's
  own tile (it is not navigated): a pulsing dot
  appears on the bot's chat title bar, on its sidebar
  row, on the tile switcher when tiles are collapsed, and on the tab of the workspace that holds its chat ("<bot> showed a
  file / folder / page: open it"); clicking it brings the
  tile into view (adding it beside the bot's chat when there is none) and
  loads what was shown. A bot never takes the keyboard focus and never
  switches what a narrow window shows: a tile added or loaded out of sight
  gets the dot too (a hidden Preview tile is loaded only when the dot shows
  it). A newer show replaces the bot's dot; a locked Pod's show does nothing.
  The port a `show_preview` names is remembered for the Pod either way.
- **Layout modes: wide, tools tucked away, one tile.** Where the grid tiles is
  decided by `tileLayoutMode` in `web/tiles.js` (a pure function with tests)
  from settled inputs only: the window's width and height, whether this tab's left Pods
  sidebar is open (each tab follows its own toggles; the stored preference is
  only where a tab starts, so another tab's Ctrl+B changes nothing here; its
  open or closed state, never its width while it animates; the
  grid fills the window less 288 px, 230 px at 860 px and under, when it is
  open; the grid's height is the window's less the 52 px header) and the
  tree. On a touch device (the primary pointer coarse), while a text field
  has the focus the height seen before is kept at the same width, in the
  same workspace and while that field is in the page: an on-screen keyboard
  shrinks the window (`interactive-widget=resizes-content`, so the visual
  viewport cannot tell it from a smaller window), and typing must never tuck
  the tools away under the user's fingers. With a fine pointer (a desktop)
  nothing is held: a shrunk window is laid out at once. The page in a Webview or Preview
  tile having the focus counts as a field (the field it types into is inside
  its frame). A taller window counts at once, and the focus leaving the
  field (settled for 120 ms, so a move to another field does not flap) or
  the held field leaving the page (watched while its height is held, since
  no focusout comes then) asks the mode again with the real height. Nothing reads the page's widths, so the answer is right
  the moment an input changes, and it is asked again on each: a window resize,
  a left sidebar toggle (Ctrl+B), a tree change (each render) and boot.
  - **One tile (narrow):** a window of at most 720 px or a grid under 640 px
    shows one tile at a time, chat or tool, whatever the layout holds.
  - **Tools tucked away (medium):** where the tools do not fit, the chats are
    laid out exactly as the grid would be with its tool tiles taken out
    (`chatOnlyTileTree`: their splits and ratios as they are, under the
    chat-only rule, one tile below a 720 px window or a 640 px grid, and no
    380 px rule), and the header's **tile
    switcher** shows one tool tile in place of the chats; Back returns to
    them. The tools do not fit only where showing them would push a chat
    tile under 380 px that is wider without them, or where a tool tile would
    be narrower than 200 px (`MIN_TOOL_TILE_PX`: each tool is still usable
    there, Files in its single-column layout, Preview's compact bar wrapping
    inside the tile, about 25 terminal columns; under the old sidebar's
    narrowest, 220 px dragged and Files' default 16.5vw, 225 px at 1366, so
    the default Files tile stays shown on a laptop while slivers beside the
    chats tuck away); nothing else tucks them (the old sidebar's single pane
    under a 1100 px grid is not inherited), so one chat (0.7) and Files show
    side by side once Files has 200 px (a 671 px grid). A tool tile
    shorter than 180 px (`MIN_TOOL_TILE_HEIGHT_PX`: about 8 terminal rows,
    Files' toolbar and three or four rows, Preview's bar and a strip of the
    page) tucks them the same way, so a pile of tools stacked in one column
    never shrinks to slivers: two tools stacked get 331 px each on a
    1280x720 window and three 219 px, so only four or more stacked on a
    window under about 820 px tuck. A tool short only because of its
    stacked split's ratio is not a reason: the grid is drawn fitted
    (`fitTileTreeHeights`, at render time; the stored ratios are not
    rewritten by it: only a drag's first accepted move, or an accepted
    double-click, on a divider stores the drawn tree, see Wide below), and
    the fit exists for that one purpose, to give every tool
    tile 180 px of height where the grid can afford it. Its contract:

    - Stored ratios that already give every tool 180 px are drawn exactly as
      stored. Otherwise each stacked split, from the top down, keeps its
      stored ratio where both sides get what they need and else moves just to
      the nearest ratio that gives them that, within 0.15-0.85.
    - What a side needs (`minTileTreeHeightPx`) is one definition, used both
      to decide the mode and to draw: 180 px for each tool, for each chat its
      limit, and for a stacked split the least height whose ratios within
      0.15-0.85 give both sides theirs. A parent never counts on a child for
      room the child would not draw.
    - A chat's 200 px (`MIN_CHAT_TILE_HEIGHT_PX`: its title bar, about three
      lines of the thread and the composer) only limits what the fit may take
      from it: a chat is never drawn under its stored height or 200 px,
      whichever is less, and is never pushed up to 200 for its own sake. It
      is drawn taller than stored only where a tool's floor forces the room
      it sits in to grow: a side-by-side row has one height, so a chat beside
      a tool in a short row grows with the tool (180 px where it was stored
      at 119); and a split may give one side at most 85%, so a chat under a
      tool gets the other 15% even if it was stored shorter. Beyond what
      such a room needs, the fit gives a chat nothing.
    - Drawn heights follow the window's height continuously (a 1 px resize
      moves a tile edge by about a pixel), the mode changes at most once as
      the window grows (tucked to wide), side by side splits and every width
      rule are untouched, and with no tool tiles nothing changes.

    So a terminal strip stored at 0.85 under a chat (154 px on a 1920x1080
    window) is drawn at 180 px and stays shown, draggable from there; until
    a drag stores it, it is drawn as stored again where the window has room. Only a grid too short for the
    floors tucks the tools: one where no ratios within the bounds could give
    every tool 180 px without taking a chat under its limit. Side by
    side splits never move. A grid of tools and no chat follows
    both floors too: it shows one tool at a time, picked in the switcher.
    Chats as narrow without the tools are no reason: three chats of 344 px
    stay side by side, and only the tools tuck away. The switcher's
    button says "💬 Chats" with a badge naming the tools behind it (the first
    tool's icon and how many), so the user can tell they are there; a bot's
    `show_file` / `show_preview` dot works as with any tile out of sight.
    Splits between the chats drag as in a chat-only grid at this width (only
    the ratio clamp bounds them), so on a 1366 or 1440 px laptop they move as
    freely as without tools. The mode is asked again when a drag ends, so the
    tools can come back then, never under the pointer. A chat dragged very
    narrow can keep the tools tucked on a wide screen too; dragging it back
    brings them back, and the switcher shows them meanwhile. The other way
    round, a chat dragged narrow here can sit under 380 px right beside a
    tool once the tools show (a chat | Files | chat grid at 1100 px, the
    chats' divider dragged to 0.15: 164 px beside Files): it is as narrow
    without the tools, so by the rule above they are no reason to tuck, and
    the same drag is allowed with every tile side by side. A tool tile added here (＋ Tile, `>_`) is shown at once.
  - **Wide:** every tile side by side. A drag works on what is drawn: it
    moves the divider from where it is drawn, fitted splits included, and its
    first accepted move writes the tree as drawn, with that split moved, as
    the stored tree (the one place drawn ratios are stored; it is saved when
    the drag ends). A click on a divider, a drag that cannot move (a tool
    already at its floor) and a double-click that is refused store nothing:
    the stored tree stays exactly as it was. The dragged divider follows the
    pointer and no other divider moves; it stops, at the edge however fast
    the pointer goes, where the tools would tuck away (a chat under 380 px
    beside the tools, a tool tile under 200 x 180 px) or where any split
    would be drawn otherwise than stored (`tileTreeShownAsStored`), so on
    release what is stored is what is shown. A double-click sets 50/50, from
    the drawn tree, when a drag could go there, and otherwise does nothing.
    Only the pointer that started a drag moves or ends it (a second finger or
    pen is ignored); pointercancel ends it as pointerup does; **Escape**
    cancels it, putting the stored tree back as it was before the
    pointerdown and saving nothing (the key goes no further: it neither
    leaves a shown tool tile nor blurs a field). A drag that goes out and
    comes back to its starting pixel, or an accepted double-click whose
    50/50 is already drawn, does store the drawn tree: the user did drag.
  - **Another screen:** the tree is ratio-based, so a stored layout scales with
    the window; no split is pinned in pixels. A layout whose tools no longer
    fit on a smaller screen tucks the tools away: it never hides or squeezes a
    chat to keep them (a stacked tool is given its floor first, as above).
- **One tile at a time** (narrow, or a tool shown with the tools tucked away).
  Shown is the focused
  chat, or the tool tile picked in the header's **tile switcher**. The
  switcher lists every tile of the layout, chats and tools (`>_ Terminal ·
  Pod`, numbered when a Pod has two of a kind, a live dot on a running
  terminal), then "＋ Terminal / Files / Preview tile" entries for the focused
  chat's Pod; it is there whenever the layout has a tile, so tool tiles stay
  reachable even with no chat. A shown chat or tool tile keeps its own title bar
  under the workspace header, and a shown tool tile runs as on a wide window (a terminal
  connects, a Preview tile loads). **Back** from a tool tile returns to the
  chat (in a Files tile it first steps back out of folders it opened), and from
  the chat leaves as before (drawer, menus and modals keep their own Back
  layers). **Escape** does the same from a shown tool tile (on a desktop),
  except while a menu or modal is open (Escape closes that, the switcher's
  menu first) or a Preview tile's bookmarks panel is open and the key is
  aimed at that tile outside a field (Escape closes the panel and puts the
  focus on its ★, with every tile side by side too), during a drag, when another handler took the key, or when the
  keyboard is in a text field (an input, textarea, select or contenteditable,
  in the tool or anywhere else: Escape blurs it, as it did before tool tiles;
  a Files rename, the Preview address, size and bookmark fields and the
  composer keep their own Escape) or in a terminal tile (its program needs
  Escape). Picking a bot, a `#/bot/<id>` deep link, a notification tap, closing
  the shown tile and the grid going wide all go back to the chat (going
  narrower, from tools tucked away to one tile, keeps a shown tool). Tool
  tiles not shown stay in the layout; a Preview tile that is not shown stops (a
  hidden Live Chrome stream would still cost the server a screencast) and
  picks up again when it is shown. Presence (`visible_bot_ids`) lists the
  chats on screen, so it is empty while a tool tile is shown; `bot_id` stays the
  selected bot, as before, so its push notifications stay quiet. It is sent
  after every draw of the grid (`renderMain`, posting only when it changed), so
  every route that changes what is in sight sends it: a tool tile added and
  shown (＋ Tile, `>_`), the switcher, Back, a tile closed, a mode change. A reply for a
  chat covered by a tool tile counts as **unread** (the user is not looking at
  it) and is marked read the moment the chat is shown again, by any route:
  Back, the switcher's chat entry, the window going wide, or picking the bot.
  Each chat that comes into sight when the layout mode changes is read once.
- **Workspaces (tabs of tile trees):** a workspace is a named tile tree; the
  grid shows the active one (`web/tile-workspaces.js`, pure functions tested
  with `node --test`; the glue is in `web/app.js`, section 1d).
  - **Tabs:** at every viewport width (wide, tools tucked away, and narrow
    one-tile) the workspace tabs sit in the header: one tab per workspace and ＋
    to add one (even with a single workspace, where the lone tab omits `×`).
    Click switches; double-click on the active tab (or right-click → Rename)
    renames it (a prompt); `×` (or right-click → Close when another workspace
    remains) closes it, asking first when it holds more than one tile; tabs
    reorder by dragging. At most 12 workspaces, names up to 40 characters. **A
    crowded header:** the tab bar shrinks first, scrolling sideways down to
    about one tab; a tab never shrinks below its name's width up to 11em,
    longer names end in an ellipsis ("A very long worksp…", never "A …"); tabs
    that do not fit scroll sideways in their strip, with a fade and an arrow
    (‹ ›, which scroll it) over each end that has more tabs, and ＋ stays
    outside the strip. The active tab is brought into view when it changes and
    when the strip's width changes, never against the user's own scrolling; a
    redraw keeps the strip where it was. A new workspace starts initially empty
    (`tileRoot: null`), named "Workspace N", showing its workspace desktop.
  - **Sticky conversations:** conversations stick to their workspace and never
    follow across workspace switches or auto-populate a newly created
    workspace. Clicking a conversation in the sidebar focuses and shows its
    tile if it is already open in the active workspace; otherwise, if it is
    open in another workspace, switches automatically to that workspace and
    focuses it there; otherwise opens a new chat tile on the active workspace
    (splitting beside the focused chat rather than replacing an open chat).
    Dragging a conversation onto a workspace moves it there, removing any tile
    for that conversation from other workspaces. A bot's chat tile and a Pod's
    Preview tile remain unique within a workspace, and a Pod's preview is still
    live in one tile at a time (the hand-over above applies; a hidden
    workspace's tile has let it go).
  - **Hidden workspaces disconnect:** only the active workspace's tiles are
    mounted. Switching away unmounts the others: terminals detach (no
    socket, no `/terminal/status` polling), Preview tiles stop (keepalive,
    socket, Live Chrome stream) and Files views close.
    Switching back mounts them again: a terminal tile keeps its tile id, so
    it asks for status and re-attaches to the same tmux view (`v-<tile id>`)
    and window; a Preview tile reloads its port and path. Closing a workspace
    deletes its terminal tiles' tmux views, as closing those tiles would,
    each on the tile's own Pod. A view that a tile of a remaining
    workspace still uses (the same tile id on the same Pod) is kept, and a
    locked Pod's views, and those of a Pod where the user is only a viewer
    (the server refuses them; closing a single terminal tile does the same),
    are left to the sweep. The close goes by the
    freshest stored copy of the workspace (read again for the confirm, which
    counts its tiles, and for the close), so tiles another tab added to it
    are counted and their views deleted too.
  - **What a hidden workspace shows:** a chat there is not on screen, so it is
    not in presence (`visible_bot_ids`) and its replies count as unread; the
    count shows on the workspace's tab (summed over its chats) and clears
    when the workspace is shown. A bot's `show_file` / `show_preview` adds or
    loads a tile (navigating an existing one included) only when the bot's
    chat is in the active workspace and on screen, with one workspace or
    many; otherwise the pulsing dot shows on the bot's sidebar row (and, when
    collapsed, the switcher) and on the tab of the workspace that holds the
    bot's chat; the sidebar row's dot works as before.
  - **Shortcuts** (none fires while the keyboard is in an input, textarea,
    select, contenteditable or a terminal tile, during a drag or with a menu
    or modal open): **Alt+Arrow** moves the focus to the tile beside the
    focused one in that direction (by geometry: the nearest tile across the
    edge that overlaps it most; nothing on the edge of the grid; with one
    tile at a time it steps through the switcher's list instead; and the
    browser's own Alt+Left/Right history navigation is prevented whenever
    the grid takes the key), **Alt+W** closes the focused tile (including the
    last tile, leaving the workspace desktop), **Ctrl+Alt+PageUp / PageDown** switch to the
    previous / next workspace, wrapping. Checked with real key events (a
    headless Wayland compositor and `wtype`) in Firefox 162 and Chromium
    161: all reach the page and `preventDefault` stops Alt+Left/Right from
    going back; Ctrl+PageUp/Down alone are the browsers' tab switching
    (Chromium never passes them to the page), hence the Alt. Alt+W goes by
    the letter typed (`e.key`), never by the key's position, so it works
    where W is elsewhere (AZERTY) and Dvorak's Alt+"," closes nothing; a
    dead key, an IME's key or AltGraph is never a shortcut, and where Alt
    turns W into another character (macOS Option+W) there is no Alt+W. In a
    text field Alt+Left/Right still go back in history, as before. Not
    checked in the Android app (TWA).
  - **Storage:** `localStorage["ratchet.tileWorkspaces.v1"]` holds
    `{v: 1, workspaces: [{id, name, tileRoot, focusedTileId}], closed: [ids]}`;
    the active workspace is per tab in
    `sessionStorage["ratchet.activeTileWorkspace"]`, and the last one shown
    in any tab is `localStorage["ratchet.lastTileWorkspace"]`, where a new
    tab opens. On the first load the stage 2 tree
    (`ratchet.tileLayout.v2`, or the migration from older keys above) becomes
    workspace 1. The migration flag counts as set once the workspaces key
    exists, and is written only after the document reads back; a flag
    write that fails leaves the document stored (it is itself the record
    that the migration is done) and is retried at each later save until it
    sticks, for the builds before workspaces, which know only the flag. The new code never writes or
    removes `ratchet.tileLayout.v2` or any older key, so a tab still running
    the old app goes on with its own tree and a rollback finds it as left.
    **A document this build does not know** (another `v`, as a newer build
    would write, or anything it cannot parse) is never written over: the tab
    runs read-only from it as far as it is understood (a document with a
    `workspaces` list is read as this version reads its own), else from the
    tree of the app before workspaces, in memory; layout changes in that tab
    hold until it is reloaded, the user is told once (a toast) that they are
    not saved (that a newer Ratchet saved the layout only when its `v` is a
    higher version number; for broken JSON, junk or another `v`, that the
    saved layout cannot be read), and nothing is written or removed under the key, so going
    back to the newer build loses nothing. A `v: 1` document with nothing
    usable in it is this build's own and is replaced at the next save.
    **Version 2: a document with Webview tiles.** While any workspace's tree
    has a Webview leaf the document is written as `v: 2` (same shape), and
    as `v: 1` again once none is left; this build reads and writes both. A
    build from before Webview tiles drops a leaf kind it does not know when
    it reads a tree and writes the whole document back at its next save, so
    with `v: 1` an open tab of it would delete every Webview tile of every
    workspace; it takes `v: 2` for a newer build's document instead and only
    reads it (Webview tiles left out of what it shows, nothing saved, one
    toast). Its workspaces document is never wiped either way.
  - **Several tabs:** each tab has its own active workspace; the set of
    workspaces, their names, order and trees is shared. A tab saves its
    active workspace's tree into the stored document (merging, never
    replacing the others) and adopts other tabs' changes from `storage`
    events: added, renamed, reordered workspaces and their trees, the
    active one included when its tree changed elsewhere (last writer wins
    for two tabs on one workspace). **A closed workspace stays closed:** a
    tab's save adds to the stored document only the workspaces that tab
    created itself and has not yet seen in a stored document (its *pending*
    ids, never more than the workspaces it holds, so at most 12: an id
    leaves the set once its save reads back, or a read finds it stored,
    or the tab closes that workspace itself); any other workspace it knows that the stored document
    lacks was closed in another tab, however long ago, and is dropped. So a
    tab that slept through a close (a frozen or discarded tab) cannot bring
    the workspace back, with no unbounded list of closed ids (the document's
    `closed` list, the last 64, only carries a tab's own closes whose save
    has not stuck). A tab whose active workspace was closed elsewhere shows
    the one last shown in any tab, else the first. When storage writes
    fail, a tab keeps its own added workspaces (pending until a read finds
    them stored) and closes in memory and merges them in at its next save
    that sticks. If other tabs meanwhile fill the stored document to 12
    workspaces, a pending one cannot be added: the tab drops it, tiles and
    all, tells the user once (a toast naming it), and moves to a workspace
    that is there if it was the one shown. **Clearing the site's storage**
    in one tab (or the browser's site data while tabs are open) is not
    heard by the others (a `storage` event with no key is ignored): each
    open tab keeps its workspaces in memory and writes them all back at its
    next save, and the migration flag stays unset (the document is itself
    the record that the migration is done). A tab loaded after the clear
    starts with nothing until then, and takes the workspaces when that save
    is heard. So to start from nothing, close the other tabs first; this is
    accepted rather than treating a clear as a close of every workspace,
    which a stray clear in one tab would turn into the loss of all.
- **Authenticated Header:** Displays the signed-in operator username with a **Sign Out** menu action (in `fido` mode), plus a **`🔑/🛡 Security`** modal with one **Security Keys** list: in `fido` mode every key both signs in and unlocks the Vault. Every key added there needs WebAuthn PRF and becomes both a login passkey and a Vault key (enrollment requires `userVerification: "required"` in `fido` mode). Adding a key requires step-up verification: with a Vault, an existing Vault key or the offline recovery key (the grant must carry the unwrapped Vault key); with no Vault yet but existing login-only passkeys, a UV assertion with one of them (`POST /api/security/webauthn/authenticate/begin` with `{"purpose":"step_up"}`, no PRF), after which the new PRF key initializes the Vault. The last key cannot be removed. A key that is still login-only (a non-PRF passkey, enrolled before the Vault existed, or re-enrolled with a CLI token after losing every key) shows an **Enable Vault** button that adds its Vault slot with one touch if it supports PRF. The modal also has **Active Sessions** (inspect device/IP/last-seen and revoke individual or other sessions) and offline 256-bit recovery key rotation. When any unlocked bot has an active schedule, an **`⏱ N schedule(s)`** pill appears beside the username and opens the **Active Schedules** modal (view/cancel across all Pods).
- **Left Sidebar — Grouped by Pod:**
  ```text
  [Ratchet]                                  [+ New Pod]

  ▼ Pod: d-rymcg-infra                               🏃‍♂️‍➡️ [⚙]
      ● ops                   Running bash (drtctl)
      ○ verifier              Sleeping
      + New Bot

  ▼ Pod: vault-secrets                               🔒 [⚙]
      ○ keeper                Sleeping
      + New Bot

  ▼ Pod: product-app                                    [⚙]
      ○ coder                 Sleeping
      ○ tester                Sleeping
      + New Bot
  ```
  - **Minimalist 4-State Pod Activity & Lock Emojis + `Pod Top` Process Monitor:**
    - `🔒` — Encrypted Pod that is **locked** (DEK wiped from RAM; clicking opens the 1-touch WebAuthn / Recovery Key **Unlock Pod** modal).
    - `🔓` — Encrypted Pod that is **unlocked in RAM** while its container is currently stopped/reaped.
    - *(empty)* — Unencrypted Pod that is stopped/reaped (zero badge clutter).
    - `❓` — Not known: the sandbox did not answer, and the page has no earlier state of the Pod. If a sandbox gives no answer within 2 s, or a failure, `vm_status` in `GET /api/pods` and `GET /api/pods/{podID}` has `state: "unknown"` and `error: "the sandbox did not answer in time"`, with only what the server knows by itself (container name, image, lock; a locked Pod is `locked` as ever; that the container is another instance's, or that the host runs no encrypted Pods, is an answer: `reaped`, with the reason in `error`). The status after an unlock says `unknown` of a failure too. A page that has a state keeps it and says so wherever it shows it (activity icon, terminal button and dot, tile switcher, live top, also one that is open, Container tab, quota caps); a Pod that was stopped has the `❓` too, with that in the tooltip. The page asks again every 10 s until there is an answer. A preview then does not say that the Pod is asleep.
    - `😴` — Pod container in **`idle_grace`** (`120s` cooldown before reap).
    - `🏃‍♂️‍➡️` — Pod container **`active` / `booting`** (streaming live CPU/RAM telemetry over SSE every 2 s into the hover tooltip).
    Clicking `🔓`, `😴`, or `🏃‍♂️‍➡️` (or opening **Pod Settings $\rightarrow$ Container**) launches an `htop`-style full-width live **Pod Top** modal (`GET /api/pods/{podID}/top`) with CPU/RAM gauges, instantaneous delta `%CPU`, `%MEM`, `RSS`, `STATE`, `TIME+`, `USER`, `PID`, filter/sort controls, one-click `Kill` (`POST /api/pods/{podID}/processes/{pid}/kill`), `Lock Pod` (for encrypted Pods), and `Reset Container`. Whether the sandbox answers is decided by its status alone: both requests answer `state: "unknown"` if there is neither a status nor a list within 2 s. Gathering the list of a busy Pod can take longer (its script has 30 s, and a second shell ends it and what it runs after them, also if a read blocks); that is no hang. The server gathers one list per Pod at a time: a request joins the one under way, and after 2 s it answers with the status, `processes_pending: true` and the last list of the same container, if one was completed in the last minute, with its age in `processes_age_seconds`. The list that is then completed is kept for the next request. If a gathering fails, the answers with `processes_pending` say so in `processes_error` (`processes_error_age_seconds` ago) until one succeeds, beside the last list; the page shows it. After a kill only a list begun after it is new: until there is one, the answers to every page have the older list with `processes_before_kill: true`; the page marks the row (`TERM sent, waiting for a fresh list`) and notes it above the list. The page keeps the last list, with `Kill`, and notes `gathering… (list N s old)` once it is older than 4 s; without any list it says `Gathering the processes…`, and `No processes.` only of a list that is empty. The Container tab asks again only until it has a list, or a failure, from after it was opened, and not while another tab of the dialog is shown. When a Pod is locked or deleted, the server drops its list at once, also the one being gathered.

    `Kill` takes the PIDs of the container. If the script in the container fails or takes over 30 s, the list is the container engine's, with other PIDs: it is marked `processes_from_engine`, and the page shows it without `Kill`. The second shell runs as the Pod's user, so a process of that user can end it, stop it (`SIGSTOP`, the script too) or write to the pipe that it waits on; a script that is then blocked stays. It cannot have the shell kill another process group. A script that stays is the only one in its container: as long as the engine does not say that its exec has ended, no other one begins, and each request has the engine's list. The engine is asked one question at a time about it. A list waits up to 5 s for the answer, without holding up the Pod's other work; a status, which does hold it up, waits only while it does not know the script's PID, up to 1 s and after a wait in vain not again for 15 s. Without an answer the script counts as running. The question stays open for 15 s, and an answer that comes when nobody waits any more counts for the next request; then the engine is asked anew. A reset, lock or delete of the Pod ends the wait for a script, and a new container has its own. The script needs `bash` 4 or later and `cat` in the image; without them the list is the engine's too. Without `awk` it has no user, memory or elapsed time of a process, and without `tr` only its name in place of its command line. The server refuses to kill a PID that is not in the last list made inside the current container. Lists in a Pod's `vm_status` are the engine's too, and the page does not show them. The processes of the gathering itself do not count as user processes; they are told by the PID of its exec, from the engine and, as Podman lists the PIDs in the container, from the first line that the script prints; never by their command line alone, which any process can copy. A kill that was sent is answered with 200 also if there is no list after it, with the reason in `processes_error`. The same failure to list a Pod's processes is logged once, and then every 5 minutes with how often it came meanwhile. The last 8 different ones of a Pod are remembered for that; hexadecimal IDs, IP and MAC addresses, times, durations, PIDs and numbers of more than 3 digits in the text do not make a failure another one, nor does what comes after its first 1024 bytes; an HTTP or exit status does. A Pod gets at most 8 such entries in 5 minutes, then one that says that more are held back; the next one after the 5 minutes tells how many were. A live top that is paused when a process is killed asks by itself until it has one list from after the kill, or a failure.
    The **Container** tab also shows how much disk the Pod's persistent `ratchet-ws-<slug>` volume uses (`GET /api/pods/{podID}/volume`, Pod viewers; `?refresh=1` re-measures). `du` runs in a throwaway `ratchet-du-<slug>` helper, never in the Pod's own container, so it works while the container is reaped or reset and, for an encrypted Pod, measures the `gocryptfs` ciphertext without the key, even while locked. The helper is powerless by construction: only the operator's configured sandbox image (never a Pod's own `sandbox_image` or derived package image), its `ENTRYPOINT` replaced, uid `1000:1000` with every capability dropped and `no-new-privileges`, `--network none`, read-only root with tiny `noexec` tmpfs, the volume mounted `:ro`, 64 MiB / half a core, auto-removed; du's output is capped and its stderr only counted, never logged. Files a Pod made unreadable to uid 1000 make the figure a lower bound (`≥`). Results are cached 60 s per Pod (failures 10 s) and a fresh cached value is served without waiting on anything. A refresh re-measures at most every 10 s per Pod and per requesting user across Pods (otherwise the last value comes back marked stale). All requests for one Pod share a single measurement; at most 3 helpers run on the host and 1 per user, and a user joining a Pod's queued measurement lends it their own free slot, so one busy viewer cannot hold a shared Pod back for its other users. A measurement that cannot get a slot within 15 s, or a caller whose request ends first, gets the last value (marked stale) or a retryable `503 busy`. Pod deletion marks the Pod as being removed, cancels its measurement at once whether queued or running, and waits (at most 30 s) for it to end before removing the volume. A measurement re-checks the mark immediately before creating its helper, so one that has not reached that point never binds the volume. A create request already sent when deletion begins is waited for: Ratchet gives up on it after 30 s, which is before deletion stops waiting, so the volume is removed after the engine has answered it. Only an engine that is still processing a create Ratchet has given up on could bind (and so re-create) the volume after deletion; the engines' named-volume binds always auto-create, so this exclusion is the guard and that residual case is not prevented. A volume that does not exist yet is reported as such, cached for 5 s, and never created by measuring.
    The **Container** tab also has the Pod's **services panel**, beside the volume usage: read-only, live from `pod_services` events. Per service it lists the state, and for the owner also the port, restart policy and restart count, and last exit code; the owner can open a log tail (the last 80 lines, `GET …/services/{name}/logs`, re-read a second after a change). Since `pod_services` events carry only states, an owner's shown panel fetches the full status again a second after the last state change. Below it are the configured views (port and path for the owner, and which have no open tile) and any error in the file (its text for the owner only; other members see that the file has errors). Its only actions are the existing calls: **Start**, **Stop**, **Restart** and **Reload file** for editors and the owner; viewers get no buttons. There is no editing: the file is changed in the Pod.
  - **Pod Settings (`[⚙]`):** Opt into **Zero-Knowledge Encrypted Workspace (`gocryptfs`)** at Pod creation and configure the per-Pod **FIDO auth auto-lockout** duration (default `12` hours, plus inline Extend Timeout and Lock/Unlock actions), manage **Active & Archived Bots** on the **Bots** tab (linking directly to each active bot's settings, archiving/restoring bots via `POST /api/bots/{botID}/archive`, and permanently deleting archived bots via `DELETE /api/bots/{botID}` — Bot Settings itself only offers **Archive Bot**, enforcing a two-step archive-then-delete guard unless the entire Pod is deleted), export/restore complete **Pod Archives** (`.7z` or WebAuthn-encrypted `.7z.fido` containing `/workspace` plus `.ratchet-pod-archive.json` with Pod settings/env, all active & archived bots, their configurations, spilled blobs, media attachments, compaction checkpoints, schedules, and full chat histories), configure Pod-shared secrets/env vars, Control Plane container resource limits (**Max CPU** in cores and **Max Memory** in MB, applied live via Docker cgroups), toggle **Privileged Pod** (`Restart required` badge until Control Plane restart) and **Allow messages from privileged pods**, install/toggle Skills, or manage Pod webhooks. **Permanently Delete Pod** lives only on a dedicated **Danger Zone** tab (the last tab) so it can never be triggered from General/Runtime/Access.
  - **Global & Account Settings:** Configure per-user LLM endpoints, models, and defaults (**Account → Models & Endpoints**), view SearXNG endpoint status, and manage global `SKILL.md` repositories (install from Git URL, pull updates, remove).
  - **Sidebar Drag-and-Drop Reordering:** Pod rows and Bot rows are HTML5-draggable. Pods reorder up/down (persisted via `PUT /api/pods/order`), and Bots reorder up/down **within their current Pod only** (persisted via `PUT /api/pods/{podID}/bots/order`) — bots never move across Pods. Drops are applied optimistically then reconciled on error, with a crisp glowing `--accent` drop indicator at the top/bottom edge of the target row/section. Reordering is live-synced across tabs via the `pods_reordered` / `bots_reordered` SSE events.
- **Main Thread Pane (Selected Bot — Uncluttered Studio View):**
  - Collapsible Pods sidebar (`Ctrl+B` / `Cmd+B`) for distraction-free focus, non-destructive DOM slot updates that preserve drafts/attachments across live SSE events, and smart scroll tracking (`↓ Latest` pill when scrolled up).
  - **Stable Single-Line Turn Header (Thought · Steps · Timestamp) & Inline Tool Failure Logging:** Raw `#seq` database IDs are hidden; each assistant turn keeps `Thought` locked in slot 1 and `Steps` (`N steps` + `✕ K failed`) locked in slot 2 so chips never swap positions between thinking and tool execution. While a turn is in flight before prose streams, a calm 4-line live progress box displays active tool status and live streaming chain-of-thought; multi-step turns retain accumulated thoughts across tool calls, and any failed tool call (`error: ...` or non-zero `bash` exit code) logs an expandable red failure card directly in the chat timeline.
  - **Full GFM Markdown, Mermaid & Vector/Image Rendering:** Bundled offline `marked` + `mermaid` rendering GFM tables, task lists, GitHub callout alerts (`> [!NOTE]`, `> [!TIP]`, `> [!IMPORTANT]`, `> [!WARNING]`, `> [!CAUTION]`), syntax-labeled code blocks with one-click copy, interactive ` ```mermaid ` and sanitized ` ```svg ` visual cards (diagram/source toggle, zoom lightbox, SVG download), and Pod `/workspace/...` images with zoom and one-click annotation. Rendering stays quick with hostile text: a mark that nothing ends is known without a search for its end, and what remains of marked's searching is bounded per text, far above what pasted logs or code need.
  - **HTML5 Canvas Drawing & Annotation Studio (`✏️ Draw`):** Built-in browser canvas for freehand pen, highlighter, arrows, lines, shapes, text labels, and screenshot/diagram annotation, plus clipboard paste and drag-and-drop image attachments.
  - **Near-Realtime Voice Prompt Dictation (`🎙` / `Alt+M`):** Web Audio 16 kHz PCM capture + live waveform bar streams rolling WAV windows to `POST /api/transcribe` (`CohereLabs/cohere-transcribe-2.0`, `transcript_mode="clean"`), showing words live at the composer cursor (or inside Interview `Other…` / `Notes` inputs) as you speak, with an optional hands-free `⚡ Auto-send` toggle.
  - **Interactive Multiple-Choice & Interview Wizard:** Inline single-question radio/checkbox cards and multi-step `Question X of N` interview steppers (with `Recommended` badges, custom `Other…` inputs, notes, and a `🎯 Interview me` / `/interview` composer trigger), plus live SSE token streaming, expandable compaction checkpoint dividers, and a `■` Stop button in each chat tile's title bar.
  - **Composer That Fits Its Tile:** the message composer follows the width of its own chat tile, not the window (chat tiles share a grid, so a narrow tile can sit in a wide window; a phone is one narrow tile). Its slot is a CSS size container and `@container` rules pick one of three layouts: **full** (420 px and wider: `+` attach menu, input, input settings, `🎙`, `Send`), **compact** (340–419 px: input, `⋯` menu, `🎙`, `⏎`) and **minimal** (under 340 px: input, `⋯` menu, `⏎`). The `⋯` menu holds every control folded off the row (Draw, Add Image, Add File, the Input settings switches and links, and, at minimal, Record voice); each control is declared once (`COMPOSER_CONTROLS` in `app.js`) with its row button and its menu entry, so nothing can be missing from either. The menu opens upward inside the tile, as wide as the tile allows, never taller than the tile, and scrolls when the tile is short. It is an ARIA menu like the bot `⋯` menu (arrow keys, Home and End move through it; a keyboard open focuses its first entry); Escape, Tab out of it and an outside click close it (Escape returns focus to `⋯`), and it also closes when its tile crosses into another layout (a resize or a phone rotating), popping its Back-button layer. At compact and minimal the voice bar wraps its hint onto a line of its own so Cancel and Done stay inside the tile, and the placeholder ends in an ellipsis rather than wrapping. State of a folded control shows on `⋯`: a blue dot while an input setting is on or an attachment is pending, a red pulse while recording at minimal width (the attachment chips and the voice bar stay above the row at every width). `⏎` is labelled "Send". The input itself is unchanged at every width (growth, Enter / Shift+Enter, paste and drop of files, per-chat drafts, IME). On phones the existing keyboard rules still apply on top: while the input is focused the row is the input alone (Enter sends), and Send is hidden while the input is empty. Every composer's buttons carry their own bot id and act only on their own tile.

### Benchmark Test Case: `d-rymcg-infra` Pod Running `drtctl`
1. **Create Pod `d-rymcg-infra`:** Provision DigitalOcean credentials and SSH keys inside `ratchet-ws-d-rymcg-infra` (`/workspace/home/.ssh`, `/workspace/home/.config/doctl`)—completely isolated from your other app-development Pods.
2. **Create `ops` and `verifier` bots inside `d-rymcg-infra`:** Order `ops` to spawn a DigitalOcean droplet and run `drtctl` to bootstrap a `d.rymcg.tech` instance, then delegate verification to `verifier`.
3. **Hold, Wake & Reap:** `ratchet-pod-d-rymcg-infra` stays active while `drtctl` runs in the background (even while `ops` sleeps at 0 tokens), wakes `ops` on exit, hands off to `verifier` within the same Pod via `send_bot_message`, and automatically reaps once all processes exit—leaving `.ssh/known_hosts`, `.docker/contexts`, and project state persisted in `ratchet-ws-d-rymcg-infra`.

---

## 10. Tech Stack & Deployment Workflows

> [!NOTE]
> **Stack — Static Pure-Go Single-Binary Control Plane + Embedded Web UI & Sandbox Dockerfile:**
> A `CGO_ENABLED=0` **Go** daemon (`net/http` + SSE, `certmagic` + `libdns` in-app HTTPS TLS, trusted-CIDR PROXY Protocol v1/v2, hand-rolled WebAuthn/CBOR/CTAP2 login & Vault crypto, pure-Go SQLite WAL/FTS5 via `modernc.org/sqlite`, hand-rolled Docker/Podman REST client managing per-pod containers/volumes/networks, and `embed.FS` bundling both the zero-dependency Web UI and `ratchet-sandbox` Dockerfile) compiles to a single ~29 MB static binary and idles at ~20–30 MB RAM regardless of how many sleeping Pods and Bots you define.

### Vertical Implementation Slices
1. **Slice 1 — Pods/Bots Schema, Built-In FIDO2 Auth, In-App TLS & `bifrost` Client:** SQLite WAL/FTS5 schema, built-in single-owner FIDO2/WebAuthn login & session middleware (with explicit loopback-only `RATCHET_AUTH_MODE=dev` local fallback), HTTPS-only `certmagic` TLS manager (`selfsigned` / `acme-alpn` / `acme-dns` / `files` + PROXY Protocol v1/v2), Pod + Bot CRUD, and token-authenticated `Qwen4-35B-A3B` streaming client against `bifrost` with `reasoning_content` support and global slot semaphore.
2. **Slice 2 — Multi-Pod `SandboxManager` & Stateless Image:** Embedded `ratchet-sandbox` Dockerfile (`ratchet sandbox build|dockerfile`), per-pod volume/network/container creation (`ratchet-pod-<slug>`), foreground/background `bash` runner, per-pod zero-process auto-reaper, Docker primary backend, and experimental rootless Podman support.
3. **Slice 3 — Pod-Scoped Actor Runner, Tools, Web Research, Skills & Webhooks:** Per-bot event loop, mid-turn mailbox delivery, 11 GBNF-safe tools with strict `pod_id` isolation (including SearXNG `web_search` + readability `web_fetch`), layered `SKILL.md` discovery & Git installer, intra-pod `send_bot_message` + restart-latched privileged-Pod cross-pod ACLs + loop breaker, webhooks, and cron/timers.
4. **Slice 4 — Two-Tier Compaction:** Pod-scoped >12 KB blob spilling (shell output + `web_fetch`) + 75%/35% watermark structured compactor + `search_transcript`.
5. **Slice 5 — Pod-Grouped Web UI & Deployment Packaging:** Standalone `/login` passkey ceremony page, Pod-grouped sidebar with per-pod container status pills, live SSE chat timeline, Pod/Bot/Skills/Webhook/Security modals, standalone CLI (`ratchet init`, `ratchet tls acme-dns register`, `ratchet auth`, `ratchet doctor`, `ratchet service systemd`), and production `deploy/docker-compose.yml` for `d.rymcg.tech`'s host-network Traefik using TCP TLS passthrough (`HostSNI`, `tls.passthrough=true`, `proxyProtocol.version=2`).

### Standalone Single-Binary CLI Workflow
Run Ratchet directly on any Linux host with Docker (or experimental rootless Podman) and zero reverse proxy:
- `ratchet init --env-file ... --domain ... --tls-mode acme-alpn|acme-dns|files|selfsigned`
- `ratchet --env-file ... tls acme-dns register` (for DNS-01 CNAME delegation)
- `ratchet sandbox build` (builds `ratchet-sandbox:latest` from the embedded Dockerfile)
- `ratchet --env-file ... doctor` (verifies config, data dir, TLS readiness, FIDO2 keys, container runtime, left-over Pod resources and left-over database rows (both reported only, never changed), FUSE, and configured LLM endpoints/models)
- `ratchet service systemd [--user] --env-file ... [--output PATH]` (prints a hardened systemd unit, or writes it to a file)
- `ratchet --env-file ... auth bootstrap|sessions|revoke-all`
- `ratchet --env-file ... llm list|add-endpoint|add-model|set-default|test|grant|grants|revoke` (headless LLM endpoint/model management; API keys read only from `--api-key-file` or `--api-key-stdin`)

### `d.rymcg.tech`-Style `Justfile` Compose Workflow
Ratchet also ships a `Justfile` Compose workflow (automatically loading `.env` via `set dotenv-load := true`):
- **`just config`** (`scripts/config.sh`): Interactive `.env` wizard (defaulting to the active `docker context`, probing the target Docker daemon for `traefik`, `bifrost`, `TRAEFIK_ROOT_DOMAIN`, and `searxng`, and preserving prior values/secrets on re-run) configuring `RATCHET_DOCKER_CONTEXT`, `RATCHET_TRAEFIK_HOST`, `RATCHET_TLS_MODE` (`acme-alpn` default), `RATCHET_ACME_EMAIL`, optional `RATCHET_LLM_NETWORK`, optional GPU `RATCHET_ENABLE_TRANSCRIBE` (`CohereLabs/cohere-transcribe-2.0`), `RATCHET_SEARXNG_URL`, and `RATCHET_INSTANCE_PROTECTION` (plus `just config-dist`, `just config-edit`, and `just config-render`).
- **`just install`** (`scripts/deploy.sh`): Builds `ratchet-sandbox:latest`, the Control Plane image (`RATCHET_IMAGE`, default `ratchet:latest`), and (when `RATCHET_ENABLE_TRANSCRIBE=true`) the GPU `transcribe` profile directly on the configured Docker context and brings up the stack behind host-network Traefik TCP TLS passthrough (`proxyProtocol.version=2`; toggleable via `RATCHET_TRAEFIK_ENABLE`, with optional user-owned `deploy/docker-compose.override.yml` / `RATCHET_COMPOSE_OVERRIDE_FILE` layering).
- **Lifecycle Targets:** `just start`, `just stop`, `just restart`, `just status` / `just ps`, `just logs`, `just open`, `just auth`, `just llm` (stdin-safe wrapper for `ratchet llm`), `just uninstall` (removes containers while keeping `ratchet-data`, `ratchet-hf-cache`, and `ratchet-ws-*` volumes intact), `just reinstall` (builds in place before recreating containers so live traffic stays up), and `just destroy` (confirmation-gated volume teardown, guarded by `RATCHET_INSTANCE_PROTECTION`).

### Rootless Podman Quadlet Workflow
Ratchet also ships a rootless-Podman deployment (`RATCHET_RUNTIME=podman` in
`.env`) that runs the same control plane as systemd **Quadlet** units
(`deploy/podman/quadlet/`, installed and started by `deploy/podman/install.sh`):

- **`ratchet.container`** binds host `:443` directly (Ratchet terminates its own
  TLS; no reverse proxy or Traefik), runs with `UserNS=keep-id` so the container
  process maps to the host user and can write the `/data` bind mount, and reaches
  the sandbox engine through a `ratchet-socket-proxy` sidecar that mounts the
  user's rootless `podman.sock` **read-only** on an internal `ratchet-control`
  network (`RATCHET_DOCKER_HOST=tcp://ratchet-socket-proxy:2375`). The control
  plane never mounts the socket or `/dev/fuse`; the host daemon attaches
  `/dev/fuse` directly to the `ratchet-crypt-<pod>` helper for encrypted Pods.
  Optional `ratchet-phonon.container` (TTS) and `ratchet-transcribe.container`
  (STT) sidecars join `ratchet.network`, and `NetworkAlias=phonon` /
  `NetworkAlias=transcribe` keep the Compose service DNS names working.
- **Podman bridge gateway DNS in `ratchet-fw`:** on Podman, name resolution for a
  Pod is answered by the bridge gateway of `ratchet-net-<slug>` (aardvark-dns)
  rather than Docker's embedded `127.0.0.11` resolver; the `ratchet-fw` nftables
  egress ruleset accounts for that difference so DNS keeps working under
  standard/strict egress policies on both backends.
- **Live resource updates:** per-Pod CPU/RAM limits are applied (and resized
  live) on the running `ratchet-pod-<slug>` through the engine's container-update
  API using `NanoCpus` (mapped to `CpuPeriod`/`CpuQuota`) and
  `Memory`/`MemorySwap`, the same as the Docker backend; on Podman the crypt
  helper is capped to the Pod's CPU limit too.
  The Pod settings dialog sends only the limits and other settings that were changed in it, so
  that it does not undo what another window saved since it was opened
  (`leaveOutUnchangedPodFields`).
  All dialogs that change a saved bot, Pod, endpoint, model or image setting do so: the server
  keeps what a request leaves out. A bot's or a Pod's dialog opens on the server's record, and
  its untouched fields follow `bot_updated` and `pod_updated` (`web/settings-form.js`).
