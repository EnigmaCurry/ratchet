# Setup

How to configure and deploy Ratchet. For what Ratchet is, see the
[README](../README.md); for how it works, [design.md](design.md).

Ratchet is always **HTTPS-only** and handles its own TLS certificates and
FIDO2/WebAuthn passkey authentication. You can run it as a **standalone single
Go binary** (no reverse proxy required), in **Docker Compose** behind Traefik
TCP TLS passthrough, or as **rootless Podman Quadlet** units with Ratchet bound
directly to `:443`. For the two containerized options, `just config` asks which
runtime to use (Docker or Podman) and walks every setting; `just install` then
deploys to the runtime you picked.

## Requirements

- A Docker host for Pod sandboxes (rootless Podman is also available as an
  **experimental** backend; Docker is the primary supported backend).
- An OpenAI-compatible LLM endpoint (local `llama.cpp`/Bifrost, Ollama, OpenAI,
  OpenRouter, etc.) with tool calling, configured per user account on first
  sign-in (**Account Menu → Models & Endpoints**) or headlessly via
  `ratchet llm` (API keys are encrypted at rest in `<DataDir>/auth/secrets.key`).
- A FIDO2 security key or passkey that supports WebAuthn PRF (`hmac-secret`),
  such as a YubiKey 5 or a PRF-capable platform/synced passkey. Login and Vault
  keys are bundled: each key both signs you in and unlocks encrypted Pods (see
  [First-boot passkey enrollment](#first-boot-passkey-enrollment--inviting-users)).
- Optional: an NVIDIA GPU for speech-to-text, a SearXNG instance for
  `web_search`, and an `acme-dns` server if you use DNS-01 certificates without
  exposing ports 80/443 publicly.

## Option A: Standalone single binary (no reverse proxy)

The static Go binary embeds the entire Web UI and the `ratchet-sandbox`
Dockerfile:

```bash
# Run these as root, with the binary installed as /usr/local/bin/ratchet.

# 1. Create the service's user and its data directory. Membership of the docker
#    group lets it manage Pods (and is equivalent to root on this host).
useradd --system --user-group --home-dir /var/lib/ratchet --shell /usr/sbin/nologin ratchet
usermod -aG docker ratchet
install -d -o ratchet -g ratchet -m 750 /var/lib/ratchet

# 2. Generate the environment file (interactive; add --non-interactive to use only flags)
ratchet init --env-file /etc/ratchet/ratchet.env --domain ratchet.example.com --tls-mode acme-alpn

#    Only with --tls-mode acme-dns: init also registers with acme-dns and prints a
#    CNAME record. Add it to your DNS, hand the credentials to the service, and check:
chown -R ratchet:ratchet /var/lib/ratchet
ratchet --env-file /etc/ratchet/ratchet.env tls acme-dns check

# 3. Build the Pod sandbox image locally without cloning the repo
ratchet sandbox build

# 4. Verify configuration, TLS setup, and container runtime, as the service's user
systemd-run --collect --pipe --wait --uid=ratchet \
  -p EnvironmentFile=/etc/ratchet/ratchet.env /usr/local/bin/ratchet doctor

# 5. Install and start the systemd unit
ratchet service systemd --env-file /etc/ratchet/ratchet.env --output /etc/systemd/system/ratchet.service
systemctl daemon-reload
systemctl enable --now ratchet
```

Run `ratchet doctor` as the service's user: root can also read and write what the
service cannot. `systemd-run` reads the env file as root, which `sudo -u ratchet`
could not: `ratchet init` makes it readable only by the user who ran it. A
command that writes, such as `ratchet auth bootstrap`, run as root while there is no
database yet, creates one that belongs to root and that the service cannot write:
repeat the `chown` of step 2 then.

You can run such commands beside the server. Both write to the same database, and one
waits for the other, up to 30 seconds. If it takes longer than 5, the log says `a database
write has not finished`; the web UI can stand still until then.

Never start a second `ratchet serve` on the same database: that is not supported, and
nothing refuses it before it does harm. Each server takes itself for the only one. When
it starts, it removes the events that the other is taking in at that moment, so that a
message is in the chat but its bot is not woken, and both would run the same bots.

For a rootless `systemd --user` service, run these as yourself instead.
The unit runs `/usr/local/bin/ratchet`, so install the binary there, or add
`--bin PATH` with its absolute path to `ratchet service systemd`:

```bash
# Without --env-file, init writes ~/.local/share/ratchet/ratchet.env
ratchet init --domain ratchet.example.com --tls-mode acme-alpn
ratchet sandbox build
ratchet --env-file ~/.local/share/ratchet/ratchet.env doctor

mkdir -p ~/.config/systemd/user
ratchet service systemd --user --env-file ~/.local/share/ratchet/ratchet.env \
  --output ~/.config/systemd/user/ratchet.service
systemctl --user daemon-reload
systemctl --user enable --now ratchet
```

The comments at the top of that unit say how to keep it running after you log out
and how to bind `:443` without root.

Supported `RATCHET_TLS_MODE` values:

| Mode | How it gets a certificate | Ports needed |
| :--- | :--- | :--- |
| `selfsigned` *(default)* | Auto-generated persistent self-signed ECDSA cert (local dev/LAN) | `127.0.0.1:8443` |
| `acme-alpn` *(recommended)* | Let's Encrypt TLS-ALPN-01 (works directly or through Traefik TCP TLS passthrough) | `:443` (or `:8443` behind passthrough) |
| `acme-dns` *(recommended)* | Let's Encrypt DNS-01 via `acme-dns` CNAME delegation (no public port 443 required) | `:443` (or any port) |
| `files` | Your own PEM certificate and key files, when ACME is not possible (see [Using your own certificate](#using-your-own-certificate-tls-mode-files)) | `:443` (or any port) |

### Using your own certificate (TLS mode `files`)

Use `acme-alpn` or `acme-dns` if you can: Ratchet then gets a certificate for
its own name and renews it by itself. `acme-dns` needs no inbound port. `files`
is the fallback for a private CA, or for a host that cannot use ACME. Renewing
the certificate is then up to you.

Ratchet loads one certificate and key and uses them for every name it serves. So
that one certificate must cover Ratchet's hostname and, if you use
[Pod Preview](#pod-preview), the preview wildcard too: for example both
`ratchet.example.com` and `*.ratchet-preview.example.com`.

**Do not copy a private key that other services share, such as your site-wide
wildcard key, onto the Ratchet host.** Anyone who gets that key can impersonate
every name its certificate covers, not only Ratchet. Issue a certificate for this
host, with exactly the names above and a key used nowhere else.

`files` mode needs both paths, and Ratchet refuses to start if either is empty:

```
RATCHET_TLS_MODE=files
RATCHET_TLS_CERT_FILE=/data/tls/fullchain.pem
RATCHET_TLS_KEY_FILE=/data/tls/privkey.pem
```

`just config` asks for them. For the standalone binary, pass `--tls-cert-file`
and `--tls-key-file` to `ratchet init --tls-mode files`. The certificate file
holds the server certificate followed by any intermediates.

- **Where to put the files.** With Docker Compose and Podman the paths are the
  ones *inside the container*. Use `/data/tls`: it is in the persistent data
  volume, and `just reset` keeps it. The standalone binary takes an
  absolute path on the host, but not under `/tmp`: the generated system service
  has a private one.
- **They must exist before the first start in `files` mode.** Ratchet loads the
  pair at startup and exits if a file is missing or unreadable, or if the key
  does not match. The container (or systemd unit) then restarts in a loop. With
  Podman or the standalone binary, put the files in place and the next restart
  picks them up; for Docker see below.
- **The key must be readable by the user Ratchet runs as**, which is not root.
  In the Docker image that is `ratchet`; with Podman it is your own user on the
  host; for the standalone system service it is the unit's `User=`. Make the key
  mode `0600` and owned by that user. A key that `docker cp` left owned by root
  with mode `0600` will not load.
- **Renewal needs no restart.** Replace both files. Ratchet looks for changes
  when a new TLS connection arrives, at most every 5 seconds, so the new
  certificate is in use within about 5 seconds. `SIGHUP` reloads at once
  (`systemctl reload ratchet` for the standalone unit, `systemctl --user reload
  ratchet` with Podman). If the new pair does not load, Ratchet keeps serving
  the old one until it restarts. In the other TLS modes a service only logs
  `SIGHUP`, while a server started in a terminal shuts down when that terminal
  is closed. A container with a TTY (`docker run -t`, or `tty: true` in Compose)
  counts as a terminal, so there `docker kill -s HUP` stops Ratchet in those
  modes. No mode re-reads the environment file on `SIGHUP`; restart Ratchet for
  that.

**Docker Compose.** The files live in the `ratchet-data` volume, which the first
install creates. So install once with `RATCHET_TLS_MODE=selfsigned`, then copy the
files in as the container's own user, which gives them the right owner:

```bash
# On the Docker host or context you deploy to; the container name is
# <RATCHET_PROJECT_NAME>-ratchet-1.
docker exec -i ratchet-ratchet-1 sh -c 'cat > /data/tls/fullchain.pem' < fullchain.pem
docker exec -i ratchet-ratchet-1 sh -c 'umask 077 && cat > /data/tls/privkey.pem' < privkey.pem
```

Then set `RATCHET_TLS_MODE=files` and the two paths (`just config`), and run
`just install` again.

If the container is already restarting because the files are missing or wrong,
`docker exec` cannot get in. Go back to `RATCHET_TLS_MODE=selfsigned` and run
`just install`: the new container starts with a self-signed certificate, on the
same data volume. Then copy the files in and switch to `files` as above.

**Podman.** `/data` is a directory on the host, so put the files there before you
install:

```bash
mkdir -p ~/.local/share/ratchet-podman/data/tls   # or your --data-dir
install -m 644 fullchain.pem ~/.local/share/ratchet-podman/data/tls/
install -m 600 privkey.pem ~/.local/share/ratchet-podman/data/tls/
```

Then set the mode and the two `/data/tls/...` paths with `just config` and run
`just install`. The installer refuses `files` mode if either path is empty.

**Standalone.** `ratchet doctor` checks that the pair loads and when it expires.
Run it as the service's user, as in step 4 above, so that it also proves this user
can read the key. The `tls-files` line shows `[PASS]`, or `[WARN]` when the pair
loaded but the certificate has less than 14 days left. `[FAIL]` means it did not
load or has expired. The files' directory must be open to that user too:
do not put them under `/etc/ratchet` if `ratchet init` created it, because it
makes that directory mode `0700`.

### First-boot passkey enrollment & inviting users

When starting with an empty database in `fido` mode, Ratchet prints a single-use
15-minute admin bootstrap URL to the log (`https://<host>/login#bootstrap=<token>`).
Open it in your browser and enroll your first FIDO2 security key or passkey.
That first key becomes your login passkey and also creates the zero-knowledge
Vault used by encrypted Pods, so one key does both. This needs WebAuthn PRF
(`hmac-secret`) support: a YubiKey 5, or a passkey provider that supports PRF
(for example iCloud Keychain on recent macOS/iOS, Google Password Manager, or a
password manager with PRF enabled). Some keys (such as YubiKeys on firmware
older than 5.8) ask to be used a second time; if the browser rejects that
second prompt, Ratchet shows a button to verify again. Ratchet then shows a
one-time offline recovery key: save it, because no copy is kept.

Every key added later from **Security** is likewise both a login passkey and a
Vault key, so it must support PRF. If a passkey without PRF (for example
Windows Hello) was enrolled from a setup, invite or recovery link, it can still
sign in but cannot unlock the Vault. Sign in with it, open **Security**, and add
a PRF-capable security key or passkey: Ratchet asks you to verify with the
existing passkey first, then the new key sets up the Vault and shows the
recovery key.

There is **no open registration**. To add another user, an administrator mints a
single-use invite link from **Account Menu → Users & Invites** or via CLI:

```bash
ratchet --env-file /etc/ratchet/ratchet.env auth bootstrap
ratchet --env-file /etc/ratchet/ratchet.env auth invite --username alice --role user --max-pods 4 --max-running-pods 2 --max-cpus 4 --max-memory-mb 4096
ratchet --env-file /etc/ratchet/ratchet.env auth users
ratchet --env-file /etc/ratchet/ratchet.env auth sessions
ratchet --env-file /etc/ratchet/ratchet.env auth revoke-all
```

`auth bootstrap` (`just bootstrap` for Docker) creates the first admin on an
empty instance. After that it prints a **recovery link** that adds a passkey to
an existing account: the first active admin by default, or the account named by
`--user NAME` (username or user ID). An unknown or disabled `--user` is an
error, never a fallback to another account, and the output names the target
account so you can check it before sharing the link. Bootstrap tokens (including
the ones the server logs at startup) stop working once the first passkey exists.

### Configuring LLM endpoints & models (Web UI or headless CLI)

LLM endpoints and models are owned per user account rather than set in daemon
environment variables. On first sign-in, any account without a usable default
model sees an onboarding modal to add an OpenAI-compatible endpoint, test
streaming completion and tool calling, and set an Account Default model before
chatting with bots. Administrators may use private/LAN/loopback endpoints (e.g.
`http://bifrost:8080/v1` or `http://127.0.0.1:8080/v1`); non-admin users may
use only public `https://` endpoints unless an administrator enables **Allow
private LLM endpoints** on their account.

For headless or automated installs, seed endpoints and models via `ratchet llm`
(API keys are accepted only via `--api-key-file` or `--api-key-stdin`, never as
command-line arguments):

```bash
# Add an endpoint (reading the API key from stdin or --api-key-file)
ratchet --env-file /etc/ratchet/ratchet.env llm add-endpoint \
  --name "Local Bifrost" --base-url http://127.0.0.1:8080/v1 --api-key-stdin < /path/to/key

# Add a model and make it the account default
ratchet --env-file /etc/ratchet/ratchet.env llm add-model \
  --endpoint "Local Bifrost" --model-id Qwen4-35B-A3B --set-default

# Verify streaming completion + tool calling against the saved model
ratchet --env-file /etc/ratchet/ratchet.env llm test

# Inspect configured endpoints, models, and default
ratchet --env-file /etc/ratchet/ratchet.env llm list

# Share an admin-owned model with an existing user (or --all-users), inspect grants, or revoke
ratchet --env-file /etc/ratchet/ratchet.env llm grant --model Qwen4-35B-A3B --to alice --set-default
ratchet --env-file /etc/ratchet/ratchet.env llm grants
ratchet --env-file /etc/ratchet/ratchet.env llm revoke --model Qwen4-35B-A3B --from alice

# Mint a single-use invite link with an optional shared starter model (reference grant; key stays private)
ratchet --env-file /etc/ratchet/ratchet.env auth invite --username alice --default-model Qwen4-35B-A3B
```

In a **Docker Compose** deployment, run the same commands inside the running control-plane container via `just llm` (or `docker compose exec -T`, passing API keys only via stdin or a file readable inside the container — never as a CLI flag):

```bash
# Using the Just wrapper (pipes stdin cleanly into the container)
just llm add-endpoint --name "Local Bifrost" --base-url http://bifrost:8080/v1 --api-key-stdin < /path/to/key
just llm add-model --endpoint "Local Bifrost" --model-id Qwen4-35B-A3B --set-default
just llm test
just llm list

# Or directly with Docker Compose (-T disables TTY allocation so stdin piping works)
docker compose -f deploy/docker-compose.yml exec -T ratchet /usr/local/bin/ratchet llm \
  add-endpoint --name "Local Bifrost" --base-url http://bifrost:8080/v1 --api-key-stdin < /path/to/key
```

**Sharing models & inviting users with a starter model:** Administrators can attach one of their own enabled models (and optionally a vision model) when creating an invite in **Users & Invites** or via `ratchet auth invite --default-model`, and can share or revoke any of their models with existing users from **Account → Models & Endpoints → Share** (or `ratchet llm grant` / `revoke`). Sharing works strictly by reference (`user_llm_grants`): the invitee/grantee can run bots on the shared model (including an admin's private/LAN endpoint) without ever seeing the endpoint URL, custom headers, or API key, and cannot edit, probe, or re-share it. If a referenced invite model/endpoint or the inviting admin is disabled or deleted before acceptance, registration still succeeds and the new user lands in normal onboarding. Revoking a grant takes effect immediately (including mid-turn before the next LLM request) and notifies affected tabs live via SSE.

**Upgrading from earlier versions:** If legacy `RATCHET_LLM_*` environment
variables are still set on first startup after upgrade, Ratchet imports them
once into the first active admin's account (sealing the API key at rest),
grants the imported model to existing users so their bots keep working, maps
matching legacy per-bot model overrides, and logs a deprecation warning naming
the legacy variables to remove. Subsequent startups never use `RATCHET_LLM_*`
as an LLM runtime fallback. For voice upgrades, if `RATCHET_STT_BASE_URL` or
`RATCHET_TTS_BASE_URL` matches the legacy LLM URL and no explicit STT/TTS key
is set, Ratchet keeps inheriting `RATCHET_LLM_API_KEY` /
`RATCHET_LLM_API_KEY_FILE` as deprecated compatibility while logging a startup
warning; set `RATCHET_STT_API_KEY` / `RATCHET_STT_API_KEY_FILE` and
`RATCHET_TTS_API_KEY` / `RATCHET_TTS_API_KEY_FILE` explicitly before removing
the legacy `RATCHET_LLM_*` variables. On Docker Compose installs reaching a
co-hosted LLM container on another Docker network (e.g. `bifrost_default`),
`scripts/deploy.sh` continues auto-attaching from legacy `RATCHET_LLM_BASE_URL`
while it is set; set `RATCHET_LLM_NETWORK=bifrost_default` in `.env` before
removing `RATCHET_LLM_BASE_URL` so Ratchet stays attached to that network.

Opening the invite URL (`/login#invite=<token>`) asks the new user to choose a
username and register a FIDO2 passkey, then lets them set a display name and
email. The username is fixed after sign-up; an admin can rename an account from
**Users & Invites → Edit**. Usernames must not match another account's
username or user ID, and names such as `admin`, `root`, `owner` and `support`
are reserved (the first admin may still pick one). Each user's Pods, bots, files, terminals,
webhooks, SSE events, push notifications, and Vault keys are isolated by default.

Global default per-user quotas (when a user's individual quota is `0`) can be
set with `RATCHET_DEFAULT_USER_MAX_PODS`, `RATCHET_DEFAULT_USER_MAX_RUNNING_PODS`,
`RATCHET_DEFAULT_USER_MAX_CPUS`, and `RATCHET_DEFAULT_USER_MAX_MEMORY_MB`.
Under a CPU or memory quota, a Pod without a limit of its own may use all that the
user's other running Pods leave, but at most what the container host has, so give Pods limits (or set
`RATCHET_POD_DEFAULT_CPUS` and `RATCHET_POD_DEFAULT_MEMORY_MB`) if a user is to
run several at once.
A CPU or memory value above 8192 cores or 67108864 MiB (64 TiB) is lowered to
that, and Ratchet starts with a warning that names the variable; write `0` for
no quota. Both kinds take `1000`, `1_000` and `1e3`. A negative value, one that
is not a number (`abc`, `4GB`, `1,000`, `0x10`), or a part of a MiB (`0.5`)
counts as not set, without a warning.

## Option B: Docker Compose (`d.rymcg.tech` Traefik TCP TLS passthrough)

On the machine you deploy from, ensure `just` and a Docker context for the
target host are available:

```bash
# Configure the target Docker context, domain, TLS mode, and integration secrets
just config

# Deploy the stack to the configured Docker context
just install
```

`just config` is an interactive wizard that writes `.env`. It defaults to
the active Docker context, probes the target for Traefik, Bifrost, and SearXNG,
and keeps earlier values when run again. `.env.example` lists every setting with
comments. `just config-edit` opens `.env` in your editor and `just config-render`
prints the rendered Compose configuration.

`just install` builds the sandbox image, the control plane image, and any
enabled sidecars on the target Docker context, and brings up the stack in
[deploy/docker-compose.yml](../deploy/docker-compose.yml): the `ratchet`
control plane (`:8443`, `RATCHET_AUTH_MODE=fido`, `RATCHET_TLS_MODE=acme-alpn`),
`docker-socket-proxy`, and a Traefik **TCP TLS passthrough** router
(`HostSNI(...)`, `tls.passthrough=true`, `proxyProtocol.version=2`). Traefik
forwards encrypted TLS directly to Ratchet without terminating TLS or external
SSO, so Ratchet manages its own dedicated-CN certificate and FIDO2
authentication.

With `RATCHET_TLS_MODE=acme-dns`, `just install` first registers acme-dns
credentials into the `ratchet-data` volume (an existing registration is kept)
and prints the `_acme-challenge` CNAME record. Ratchet places no ACME order
until that record resolves. Until then it checks DNS every 30 seconds and logs
the record it needs. If issuance fails, Ratchet keeps running and retries after
5 minutes, doubling the wait each time up to 6 hours, so it stays inside Let's
Encrypt's rate limits. `just acme-dns` prints the record again, and
`just acme-dns check` checks that DNS resolves it.

After first install, run `just bootstrap` to print a one-time enrollment URL
(valid for 15 minutes) and open it to register your first login passkey. The
URL is also in `just logs` from first boot.

For parallel or non-Traefik Compose deployments on a shared host, `.env`
supports `RATCHET_PROJECT_NAME`, `RATCHET_IMAGE`, `RATCHET_SANDBOX_IMAGE`,
`RATCHET_TRANSCRIBE_IMAGE`, `RATCHET_TRAEFIK_ENABLE=false`, and a user-owned
Compose override file at `deploy/docker-compose.override.yml` (or
`RATCHET_COMPOSE_OVERRIDE_FILE`), which `scripts/deploy.sh` layers in
automatically and never overwrites or deletes. `RATCHET_AUTH_MODE=dev` is
refused for Docker Compose deployments (use `just run` or `just podman-dev` for
local dev). For safety, the `.env` loader (`deploy/lib/dotenv.sh`) used by
`scripts/deploy.sh` and `deploy/podman/install.sh` parses values without shell
execution and only exports allowlisted keys (`RATCHET_*`, `BIFROST_*`,
`COHERE_ASR_*`, `PTTS_*`, `SYNC_*`, `HF_TOKEN`, `LLM_MAX_CONCURRENT`,
`TRANSCRIBE_BIND`/`PORT`, `PHONON_BIND`/`PORT`, `DOCKER_HOST`,
`DOCKER_CONTEXT`, `CONTAINER_HOST`, `COMPOSE_PROFILES`, `DOCKER_BUILDKIT`,
`BUILDKIT_PROGRESS`, `TZ`, `HTTP_PROXY`/`HTTPS_PROXY`/`NO_PROXY` and lowercase
equivalents, `IDLE_REAP_GRACE_SECONDS`, `MAX_BOT_HOPS`); disallowed keys (such
as `PATH`, `COMPOSE_FILE`, or `COMPOSE_PROJECT_NAME`) are skipped with a warning.

## Option C: Rootless Podman (Quadlet)

On hosts that run Podman instead of Docker, picking **podman** as the runtime in
`just config` makes `just install` deploy the production stack as rootless Podman
**Quadlet** units — systemd services generated from `.container`/`.network` files
(`deploy/podman/quadlet/`, driven by `deploy/podman/install.sh`): the `ratchet`
control plane, a `ratchet-socket-proxy` sidecar (an allowlist-filtered view of the
user's rootless `podman.socket` on an internal `ratchet-control` network, matching
the Compose `docker-socket-proxy` topology), and the optional `ratchet-phonon` TTS
and `ratchet-transcribe` STT sidecars. Ratchet binds host `:443` **directly** and
terminates its own TLS with the built-in FIDO2 login, so no reverse proxy or
Traefik is involved. Pod sandboxes run through the socket proxy; encrypted Pod
workspaces use `/dev/fuse`, which the host daemon attaches to the
`ratchet-crypt-<pod>` helper (Ratchet itself never mounts the socket or
`/dev/fuse`).

```bash
# `just config` asks which runtime to deploy (pick "podman") and walks every
# setting; `just install` then deploys the Quadlet stack. Both re-runnable.
just config
just install

# Or skip the wizard and pass flags directly — rebuilds the images, writes
# ~/.config/ratchet/ratchet.env, installs the units, starts the stack:
just podman-install --domain ratchet.example.com --tls-mode acme-alpn
# Configure your LLM endpoint & default model on first sign-in (Web UI) or via
# `podman exec -i ratchet /usr/local/bin/ratchet llm ...`.
```

- **TLS & auth**: `--tls-mode selfsigned` is a valid production mode for
  self-hosted use, but **without `--domain` it pins FIDO2/WebAuthn to
  `https://localhost:<port>`**, which only works from a browser on the same
  machine. To reach Ratchet from other devices on your LAN you must pass
  `--domain <lan-hostname>` — a hostname, **not** a raw IP, because WebAuthn RP
  IDs require a domain name. For a public hostname use `--domain` with
  `--tls-mode acme-alpn` (or `acme-dns`). Dev auth is opt-in via
  `--auth-mode dev`; it needs no passkey, so it is never the default on the
  `0.0.0.0` bind.
- **Topology**: only `ratchet-socket-proxy` mounts `podman.sock` (read-only);
  Ratchet reaches it over the internal `ratchet-control` network via
  `tcp://ratchet-socket-proxy:2375`, so Pod sandboxes never see the socket
  directly.
- **Prerequisites** (rootless): your user needs a `subuid`/`subgid` range
  (`sudo usermod --add-subuids 100000-165535 --add-subgids 100000-165535
  "$USER" && podman system migrate`); on cgroup v2 hosts the `cpu` and `memory`
  controllers must be delegated to the user session for per-Pod CPU/RAM limits.
  The installer checks both and warns (or exits with the remediation command).
  On SELinux hosts the installer relabels the `/data` bind mount with `:Z`
  (never the socket); encrypted Pods (gocryptfs over `/dev/fuse`) are not
  supported under SELinux.
- **Config** lives in `~/.config/ratchet/ratchet.env` (domain, TLS mode,
  auth, TTS/STT backends; LLM endpoints and models are stored per user account
  in SQLite with keys sealed via `/data/auth/secrets.key`). Legacy
  `RATCHET_LLM_*` entries removed from the repo `.env` are dropped from
  `ratchet.env` on the next install, while pre-existing legacy entries that
  exist *only* in `ratchet.env` are preserved across upgrades for one-time
  import until edited out or cleared with `deploy/podman/install.sh install --force-env`.
  Container wiring — data dir, socket proxy, sandbox
  image, listen port — is fixed in the units and overrides the env file. Podman
  takes values in this file literally, so do not quote them. Edit the env
  file, then `systemctl --user restart ratchet.service`.
- **Upgrade notes**: older installers put quotes around values with commas,
  spaces or other special characters in `ratchet.env`, and Podman passed the
  quotes on to Ratchet. The next `just install` rewrites the file without them.
  Three things can change: comma-separated lists, such as
  `RATCHET_PROXY_PROTOCOL_TRUSTED_CIDRS`, start working; the transcription sidecar
  no longer demands the API key `""` when you set none; and with
  `RATCHET_AUTH_MODE=dev`, a `RATCHET_DEV_USER` with such characters becomes a
  different user name (the old one included the quotes), so it no longer sees that
  account's Pods. Pods that were already in bash approval mode `all` hold back
  `/workspace/etc/bootstrap.sh` and their autostart services after this upgrade,
  until the Pod owner approves them (the shield on the Pod, or **Startup files**
  in its Container tab). In mode `all` the Binaries tab lists no `mise` tools.
  Restoring a backup of a Pod in mode `all` puts the new Pod in that mode before
  anything is extracted, and its start-up files wait for approval there too, also
  those you had approved in the old Pod. A backup that does not say its mode (a
  `.7z` you packed yourself, or one with more than 256 MiB of chats and media) and has
  such a file puts a Pod whose mode was never set in mode `all`, and says so.
- **Upgrade notes, stored secrets**: the first start encrypts image API keys, webhook
  secrets and the push keys of devices with `<DataDir>/auth/secrets.key`, as the keys of
  LLM endpoints are already, and then writes the database anew, once, to remove plain
  copies, also those of secrets that you replaced or deleted before.
  - Ratchet cannot be reached meanwhile. With 200,000 messages of about 1 KB (a database of
    541 MiB) the first start took 7.8 seconds, about 6 of them for this.
  - It needs free space of up to about twice the size of `ratchet.db`, in that example
    952 MiB (1.8 times) at the peak: 474 MiB in SQLite's folder for temporary files
    (`SQLITE_TMPDIR`, `TMPDIR`, or else `/var/tmp`) and 478 MiB beside the database. It took
    45 MiB of memory. Without the space the server starts all the same, with a warning in the
    log, and the next start tries again.
  - **Back up `auth/secrets.key` together with the database:** without it the server does not
    start (see [Lost secrets key](#lost-secrets-key)).

  Older backups still hold the
  plain secrets. An older version cannot read the encrypted ones: after a downgrade, enter
  them again and pair devices again.
- **Upgrade notes, paired phones and workstations**: a device whose user has no account row
  in Ratchet is refused with `403`, and pushes to it stop without a message. That can only
  be so where it was paired before Ratchet had user accounts and its user has not opened
  the page since: they have to open it once after the upgrade.
- **Upgrade notes, webhooks**: a webhook now needs a secret. Those that were created
  without one stop working: see [Webhooks without a secret](#webhooks-without-a-secret). Also, a `secret_mode` other
  than `bearer` and `hmac_sha256` is refused: see
  [Webhooks with an unknown mode](#webhooks-with-an-unknown-mode). A new secret needs at
  least 16 characters. Shorter ones that are stored keep working, and are named at each
  start: see [Webhooks with a short secret](#webhooks-with-a-short-secret).
- **Upgrade notes, what runs in a Pod** (in every approval mode): Ratchet's own
  programs in a Pod no longer come from folders a bot can write.
  - A Pod container's own environment has only the system folders in `PATH`, and
    not the `PATH`, `BASH_ENV` or `ENV` of the Pod's environment settings. The
    commands of bots, terminals, `bootstrap.sh` and services still get them. An
    image's `ENTRYPOINT` and your own `podman exec` (or `docker exec`) do not:
    name such a program by its full path, or pass a `PATH` with `--env`.
  - The shell around a bot's command, a monitor and a service whose `command` is
    a string is always the system's `bash`. `bash` typed inside a command still
    finds the bot's own, if it has one.
  - A custom image whose only `bash` is outside `/usr/local/sbin`,
    `/usr/local/bin`, `/usr/sbin`, `/usr/bin`, `/sbin` and `/bin` no
    longer works: a bot's commands and monitors fail with "bash not found in the
    image's system folders", and services with "failed to run command 'bash'". Add a link in the image, for example
    `RUN ln -s /opt/tools/bin/bash /usr/local/bin/bash`, rebuild it, and reset
    the Pod's container.
  - Every Pod container has a 1 MiB tmpfs at `/run/ratchet-boot`, which only root
    can write. It holds the approved `bootstrap.sh` in mode `all` and is empty
    otherwise.
  - A container made before the upgrade keeps its old environment, and has no
    such tmpfs, until it is replaced: at the next idle stop, or with **Reset
    Container**. In mode `all`, `bootstrap.sh` cannot run in it before that.
- **Instance state** persists in `~/.local/share/ratchet-podman/data` (SQLite
  DB, TLS cert, blobs); the Phonon model caches in the `ratchet-phonon-cache`
  volume and STT weights in `ratchet-hf-cache`. `--data-dir` moves the state
  directory.
- **Boot**: Quadlet services are systemd-generated, so the generator applies
  each unit's `[Install]` section automatically — there is no
  `systemctl enable`, and `is-enabled` shows `generated`. The installer turns
  on `loginctl enable-linger` so the stack survives logout and returns at boot.
- **Binding `:443` rootless** needs
  `sudo sysctl -w net.ipv4.ip_unprivileged_port_start=443` (persist it in
  `/etc/sysctl.d/`); the installer now **fails fast** when it is not set. Pass
  `--port` to run on a higher port instead.
- **Image updates**: `just install` and `just reinstall` rebuild `ratchet` and
  `ratchet-sandbox` (and the transcribe image when enabled) on every run, so
  `just sync-reinstall` picks up new code automatically; `just podman-build`
  rebuilds the two main images on their own, and `--no-build` skips rebuilds
  when the images already exist. Custom `RATCHET_IMAGE`, `RATCHET_SANDBOX_IMAGE`,
  `RATCHET_PHONON_IMAGE`, `RATCHET_SOCKET_PROXY_IMAGE`, and
  `RATCHET_TRANSCRIBE_IMAGE` values in `.env` are written into the installed
  Quadlet `.container` units.
- **Optional sidecars**: `RATCHET_ENABLE_TTS=false` skips `ratchet-phonon`
  (removing a stale unit); `RATCHET_ENABLE_TRANSCRIBE=true` (or `cuda`/`gpu`)
  installs `ratchet-transcribe` with NVIDIA CDI (`nvidia.com/gpu=all`), and
  `cpu` runs it without a GPU. When transcribe is disabled, a leftover
  `RATCHET_STT_BASE_URL` of `http://transcribe:8000/v1` is not emitted (it
  would be a broken URL).
- **Lifecycle**: the generic `just start` / `stop` / `restart` / `status` /
  `logs` / `uninstall` / `reinstall` / `reset` / `destroy` / `open` /
  `bootstrap` / `auth` / `llm` / `acme-dns` / `vault-reset` recipes follow the runtime
  chosen in `config` (dispatching to Podman here). `just podman-status` /
  `podman-logs` / `podman-stop` / `podman-uninstall` are Podman-only
  equivalents; `podman-uninstall` keeps the data and volumes.
- **Lingering `conmon` processes are expected**: for an exec made via the
  API (as Ratchet makes them), Podman's Docker-compatible API keeps the exec's
  `conmon` for `exit_command_delay` (default 300 s) after the exec ends, as
  Docker keeps a finished exec for 5 minutes; a local `podman exec` does not
  wait. They stay even after the Pod is deleted or the podman service exits,
  and then go by themselves; they are not a leak.
- **acme-dns**: after the stack is up, run `just acme-dns` (or
  `podman exec ratchet /usr/local/bin/ratchet tls acme-dns register
  --if-missing`) and publish the printed CNAME (same flow as the Compose
  option).

The rootless-Podman *development* stack (`just podman-dev`, dev auth +
self-signed TLS on `:8443`) is described in
[development.md](development.md#run-with-podman-rootless-containers).

## Operating (Compose)

| Command | What it does |
| :--- | :--- |
| `just start`, `stop`, `restart` | Start, stop or restart the stack |
| `just status`, `just ps` | Show the stack's containers |
| `just logs` | Follow the logs |
| `just open` | Open the web UI |
| `just reinstall` | Build updated images and recreate containers in place (keeping live traffic up during build and keeping all volumes) |
| `just sync-reinstall` | Watch upstream GitHub pushes via `gh`; pull and reinstall on each |
| `just uninstall` | Remove the containers, keeping the data, cache and `ratchet-ws-*` volumes |
| `just reset` | Start over with an empty instance: delete the database, passkeys, pods, their `ratchet-ws-*` workspaces and extra-packages images, but keep `/data/tls` (certificate and acme-dns registration) and model caches. Asks first; refused when `RATCHET_INSTANCE_PROTECTION=true` |
| `just destroy` | Remove every volume including the TLS certificate, plus this instance's pod containers, workspaces, networks and extra-packages images (asks first; refused when `RATCHET_INSTANCE_PROTECTION=true`) |
| `just bootstrap` | Print a one-time passkey enrollment URL |
| `just llm` | Run `ratchet llm` inside the control-plane container (stdin-safe for `--api-key-stdin`) |
| `just vault-reset` | Break-glass reset of the encryption vault after total key loss |

`just reset` and `just destroy` remove only this instance's pod resources: those
labelled `ratchet.instance=<id>` with the id in its data (the `ratchet-data`
volume, or the Podman data dir), plus older unlabelled ones named after the
pods in its database (read with a local `sqlite3`; without it they are left
and the command says so). Other instances' and test runs' resources on the
same container host are left alone. An older unlabelled workspace volume of a
pod with no owner is named after its slug alone, which another stack on the
host can share, so it is kept and listed unless you pass `--legacy`
(`just destroy --legacy`). With Compose, the id and database are read from the
`ratchet-data` volume with the already-built `$RATCHET_IMAGE` image (default
`ratchet:latest`); if that fails, both commands refuse rather than delete the volume and orphan the
pods (`--force` goes ahead without removing any pod resources). On rootless
Podman, the dev stack's resources are protected too: both commands refuse
when the dev stack shares the instance id or data directory, and destroy
removes the `ratchet`/`ratchet-phonon`/`ratchet-transcribe`/`ratchet-socket-proxy`
containers only when Quadlet manages them (else it also keeps the
`ratchet-net` and `ratchet-control` networks and the Phonon model cache, which
the other stack shares). Both also refuse when the installed Quadlet units use
another data directory than the one being destroyed or reset, or when it
cannot be told which one a Quadlet-managed stack uses. The model caches have
fixed names, so `just destroy` keeps them while the default data directory
(`~/.local/share/ratchet-podman/data`) holds another instance, even an
uninstalled one. If the data directory is a symlink, the directory it leads to
is what gets checked and wiped, and the confirmation names it. That is settled
once, at the start: if the link or the directory is changed while the command
runs, or a link that led nowhere is made to lead somewhere, what is there then
is left alone and named at the end, and the command exits with an error, even
if it deleted all of the data it had shown.

Both also remove the extra-packages images (`ratchet-pod-img-*`) labelled with
this instance's id. They never remove another instance's, nor
unlabelled ones built before the label existed: they name those, with the
command to remove them once no instance on the host needs them. If the
instance id cannot be read (no data directory or `ratchet-data` volume, or no
`instance-id` in it), nothing is removed by label, and the command says how to
find and remove the resources by hand. `RATCHET_INSTANCE_ID` is never used to
select, since stacks can share one `.env`: if you set it, remove what carries
that label by hand.

With Compose, a stack is known only by its project name: give every instance on
a Docker host its own `RATCHET_PROJECT_NAME` (default `ratchet`), or `just
destroy`, `reset` and `uninstall` act on whichever stack has that name. `destroy`
and `reset` look at every container of that stack, and refuse when any of them
was deployed from another directory or serves another host than `.env` says,
naming each with its directory: a second checkout with the same project name
may have replaced only some of them. If all of it is this instance's after all
(after you moved the checkout, its containers still name the old directory; or
you changed the host), pass `--force`. They refuse as well when the engine fails
to list or inspect those containers, or when one carries no label to tell by
(though if none names a directory, the right host is enough). If the stack has no containers, for
example after `just uninstall`, they only warn, or name it among the reasons
when they refuse for another one. The confirmation of `destroy` lists every
volume with the project's Compose label, plus the data volume if it has none;
that of `reset` names only the data volume, which it empties. Pod workspace
volumes are listed before it, with the other Pod resources to delete.

On Compose, `--force` waives these reasons to refuse: a stack that is or could
be another instance's, an unreadable or ambiguous `ratchet-data` volume,
resources that cannot be listed. A refusal names all of them that apply, whose
stack it is at the top: read them all before passing `--force`, which goes on to
the confirmation with the same list as warnings. It does not get past
`RATCHET_INSTANCE_PROTECTION` or a malformed instance id. On Podman it waives
only resources that cannot be listed.

Both print the instance id. If the container engine cannot list some of the
instance's resources, they stop before removing anything, since the id those
are found by would be lost (`--force` goes ahead, printing the commands to find
them). If a resource cannot be removed, say an image another container uses,
or the engine cannot say whose it is, or the data cannot be deleted, they finish the rest, then name what is left, with the command to remove it, and
exit with an error.

`just uninstall` on Podman and `just podman-uninstall` remove the installed
Quadlet units whatever data directory `.env` names; the data is kept.

`just help` lists every recipe.

## Left-over Pod resources

Since 2026-12-14 (commit `6b76ed1`) the container, network and workspace volume
of a Pod that has an owner are named `ratchet-{pod,net,ws}-<slug>-<hash>`, where
the hash is the first 8 hex digits of the SHA-256 of the Pod's id. Before, they
were named `ratchet-{pod,net,ws}-<slug>`. A Pod created before the upgrade got a
new, empty workspace volume by it if its creator was on record. The old volume
was kept, but Ratchet does not list, use or delete it, and an old container that
was running then keeps running, uncounted by any quota. (A Pod without an owner
still uses the old name: that one is not left over.)

`ratchet doctor` reports these as `pod-orphans` lines. It only lists and
inspects, and never fails for it. With Compose:

```bash
docker compose -f deploy/docker-compose.yml exec -T ratchet /usr/local/bin/ratchet doctor
```

It reports:

- What has the old name of a Pod in the database and looks as Ratchet made it
  then: a volume without Ratchet's labels, a network labelled
  `ratchet.pod=<slug>`, a container in the network `ratchet-net-<slug>`.
  **This does not prove that it is yours:** another Ratchet on the same engine
  can have a Pod of that slug, and be using it now.
- What has a Pod's hash in its name, but another slug: the Pod may have had that
  earlier.
- What is labelled with this instance's id, but has no Pod in the database.

A running container is a `WARN`, everything else `INFO`. So is a running
container with an old name if the Pod's slug itself ends in `-` and 8 hex digits,
since that is as likely the present name of some other Pod.

It leaves out what is labelled for another instance; an unlabelled resource, if
another one of the same slug is labelled for another instance; an unlabelled volume
that someone else's container has; and an unlabelled volume of a Pod that has since
been deleted, as nothing tells whose that was. An `ssh://` engine is not checked.

**Look first.** These commands change nothing (use `podman` for `docker` on
Podman, as the user that runs Ratchet). The example is a Pod `infra` whose hash is
`f64551fc`:

```bash
docker ps -a --filter name=ratchet-pod-
docker network ls --filter name=ratchet-net-
docker volume ls --filter name=ratchet-ws-
printf %s '<pod id>' | sha256sum | cut -c1-8     # the hash of a Pod

docker volume inspect ratchet-ws-infra           # labels, creation date
docker ps -a --filter volume=ratchet-ws-infra    # which containers have it
docker inspect ratchet-pod-infra                 # labels, creation date, mounts
```

A resource with a `ratchet.instance` label other than your `<data dir>/instance-id`,
made after your upgrade, or used by a container that you do not know is not yours:
leave it alone. That no container has a volume does not prove that it is unused: an
idle Pod has no container, and its files are only in its volume.

If `volume inspect` finds the volume, list its files, in a container that is removed
again and can only read it (without that check, `-v` would create an empty volume):

```bash
docker run --rm --pull=never --network none --user 0:0 --entrypoint ls \
  -v ratchet-ws-infra:/old:ro ratchet-sandbox:latest -la /old
```

**There is no automatic migration.** A Pod used since the upgrade has newer files
in its new volume, so neither volume can simply replace the other, and Ratchet
cannot tell which files you want. To get files back from an old volume that is
yours, run these commands yourself (Ratchet runs none of them). The copy can hold
secrets, so only you may read it, and it is deleted at the end:

```bash
# Only if the old container still runs, and you are sure that it is yours:
docker stop ratchet-pod-infra

(umask 077; docker run --rm --pull=never --network none --user 0:0 --entrypoint tar \
  -v ratchet-ws-infra:/old:ro ratchet-sandbox:latest -C /old -cf - . > infra-old.tar)
tar -tvf infra-old.tar | less

# With the Pod running, unpack beside its present files, in a new directory:
docker exec -i -u 1000:1000 ratchet-pod-infra-f64551fc \
  sh -c 'mkdir /workspace/old-files && tar -C /workspace/old-files -xf -' < infra-old.tar \
  && rm infra-old.tar
```

If unpacking fails, the copy stays: delete it yourself when you are done. Then move
what you need inside the Pod. The old volume of an encrypted Pod holds only
ciphertext, which this copies but does not decrypt.

**Optional: remove the old ones.** Nothing needs this, except to free the disk
space. It cannot be undone, and if you were wrong about whose they are, it deletes
someone's workspace. Only once you have checked the files you copied, remove them
one at a time by their exact names, with `docker rm`, `docker network rm` and
`docker volume rm`, without `-f`: the engine then refuses what a container has. That
does not protect the volume of an idle Pod, which has no container.

`just destroy` and `just reset` do not remove them: they
(`deploy/lib/pod-resources.sh`) find unlabelled resources by the present names of
the Pods only, so those with an old name stay on the host. Run `ratchet doctor`
before them, as they delete the database it compares with.

## Left-over database rows

Until 2026-12-24 (commit `56eb5cf`), one request that was cancelled at the wrong moment could switch
off the database's foreign keys until Ratchet was restarted. A Pod or bot deleted
in that time left its rows behind: bots, messages, schedules and others. Newer
versions no longer do this, but do not remove what is there already.

`ratchet doctor` counts such rows, per table, in a `db-orphans` line:

```text
[WARN] db-orphans             bots: 1 row of 1 deleted Pod; messages: 12 rows of 1 deleted Pod. ...
```

It prints numbers and table names only, reads the database without changing it,
also beside a running server, and gives up after 10 seconds. It never fails for
what it finds. An `INFO` line
counts messages that a deleted Pod sent to one that exists: those are in use.
Another one names tables that a newer schema links in a way the check does not
know, so that it could not check them in full.

To delete the rows, look at the counts first, then stop the server, copy the database
and delete:

```bash
ratchet db clean-orphans           # lists the same counts, changes nothing
# stop the server, whatever its version; copy ratchet.db, and ratchet.db-wal if there is one
ratchet db clean-orphans --apply   # asks before it deletes
```

- It deletes exactly the rows it lists, all or none of them: it checks the result before
  it keeps it. Rows of Pods and bots that exist stay as they are, and so do messages that
  a deleted Pod sent to one that exists. It does not need the key of an encrypted Pod.
- Stop the server yourself before `--apply`, whatever its version. `--apply` refuses if it
  sees that another program has the database open, but it does not always notice a server
  of a version older than this command. Run it on the machine (or in the container) where the server
  runs: it cannot see that a server on another machine or in a virtual machine has the
  file open. No server can start on the database until it is done.
- It refuses a database whose schema is not that of the version you run: start and stop
  the server of that version once, or run the command of the server's version.
- It never removes a row only because of an empty key (such as `messages.pod_id`), as nothing
  says that its Pod was deleted. It and `ratchet doctor` count these in a line of their own. Ratchet
  has no command for them, and `--apply` refuses while there are any.
- Without a terminal to ask on, it deletes only with `--yes`.
- **Matrix:** the rooms of the deleted Pods and bots stay on the homeserver, with what was
  written there. When Ratchet next runs with the Matrix bridge on, its bots leave these
  rooms and remove the owner from them, as after every delete of a Pod.
- It does not touch files of the deleted Pods in the data directory, their containers,
  networks and volumes (see "Left-over Pod resources" above), or backups. The database
  file does not get smaller, and deleted text can stay in its unused parts until
  something overwrites it.
- 300,000 left-over messages among 600,000 took about 13 seconds.

No left-over row makes a bot run: a left-over webhook answers 404, a schedule does
not run, and a bot's message search does not return left-over messages. If the Pod
of a deleted bot still exists, the bot's webhooks stay in the Pod's webhook list and
keep their names, so that a new webhook cannot have one of them, and its open command
approvals are still counted there. Deleting such a webhook from the Pod's webhook
list removes it.

Until they are deleted, the text of left-over rows is still in the database file and its backups, that of
messages also in its search index, and some of it can be read by whoever has the
file:

- **of a plain Pod:** everything, such as messages, system prompts and the
  environment values of its bots;
- **of an encrypted Pod:** what Ratchet does not encrypt there either, such as
  webhook prompt templates and the system prompts of its bots.
  Messages and environment values stay encrypted.

Webhook secrets are encrypted with the server's `auth/secrets.key` once a version that
does so has started, but plain in backups from before.

If doctor reports left-over rows, replace the webhook secrets that deleted Pods and
bots shared with other services, and the keys and passwords that were in the
environment of the bots of deleted plain Pods.

## Webhooks without a secret

In older versions a webhook could be created without a secret. The form in the web UI said
that one would be generated if the field was empty, but none was. In mode HMAC-SHA256 anyone
who knew the address could then sign a request and give the bot a prompt; in mode bearer
token no delivery was accepted.

Now every delivery to such a webhook gets `401`, and no new one can be made. The log of each
start and `ratchet doctor` name them if they are enabled:

```text
[WARN] webhook-secrets        1 webhook without a secret, so every delivery is refused: "github" (id 6f1c..., Pod 0b7e...). ...
```

For each of them:

- Look at what the bot did after its webhook messages, if others could know the address.
- Enter a secret: **Edit** in the **Webhooks** tab of the Pod, or `PUT /api/webhooks/<id>` with
  `{"secret_value": "..."}`. A good one is the output of `openssl rand -hex 32`.
- Enter the same secret at the service that sends the deliveries.

## Webhooks with an unknown mode

In older versions the API stored any `secret_mode`. A webhook with another one than `bearer` or
`hmac_sha256` never accepted a delivery, and still answers `401` to each. Now such a mode is
refused with `400`, and the log of each start and `ratchet doctor` name the enabled webhooks
that have one. Choose the mode that the sender uses: **Edit** in the **Webhooks** tab of the
Pod, or `PUT /api/webhooks/<id>` with `{"secret_mode": "hmac_sha256"}`.

## Webhooks with a short secret

In older versions a secret could have any length. Now a new or changed one needs at least 16
characters, or it is refused with `400`. Each letter, digit or sign counts as one, also one
such as `é` (Unicode code points, not bytes). Spaces and invisible characters at the start
and the end do not count, so a secret of only those is refused too.

A shorter secret that is stored keeps working, and the other settings of its webhook can be
changed without a new one. The log of each start and `ratchet doctor` name the enabled
webhooks that have one, but not the secret. One that cannot be read is not judged;
`ratchet doctor` says how many these are.

```text
[WARN] webhook-secrets        1 webhook with a short secret (under 16 characters), which still works but is easier to guess: "github" (id 6f1c..., Pod 0b7e...). ...
```

Enter a longer one, such as the output of `openssl rand -hex 32`, with **Edit** in the
**Webhooks** tab of the Pod, or with `PUT /api/webhooks/<id>` and `{"secret_value": "..."}`,
and the same one at the service that sends the deliveries. Deliveries in between get `401`.

## Lost secrets key

Ratchet seals the API keys of LLM endpoints and of image generation, webhook secrets and
the push keys of devices with one key file, `auth/secrets.key` in the data directory (or the
file that `RATCHET_SECRETS_KEY_FILE` names). If there are such secrets and the file is
missing or cannot be used, the server and `ratchet llm` stop with a message that names the
file and what is wrong with it.

- **You have a backup:** put back the file that was saved with this database, with mode
  `0600`. Any other key file does not open the secrets.
- **The file is gone for good:** the secrets that it sealed are lost. With the server
  stopped, make a new file, as the user that the server runs as:

  ```bash
  (umask 077; set -C; mkdir -p <DataDir>/auth && head -c 32 /dev/urandom > <DataDir>/auth/secrets.key)
  ```

  This also makes the folder, with mode `0700`, if that is gone too, and `set -C` keeps it
  from overwriting a file that is still there. Then start the server, enter
  the API keys and webhook secrets again and pair push devices again. Everything else,
  encrypted Pods too, does not depend on this file.

If a sealed value in the database file itself was damaged, Ratchet can take what is left for
the secret: the webhook then answers `401` to every delivery, without a warning in the log.
Enter the secret again.

## Encrypted Pods cannot be unlocked

At each unlock Ratchet first cancels, in the database, the commands that were approved before
the Pod was locked, so that none of them runs afterwards. If the database cannot be written
(disk full, file or file system read-only, wrong owner, damaged), **no encrypted Pod can be
unlocked until it can be written again**, not with a security key and not with the recovery
key. This is on purpose: the Pod stays locked rather than being unlocked without this step.
The key and the recovery key are fine, and no data is lost.

- The unlock is answered with status `500` and the reason, and **Logs** in the menu of the
  web UI has a `Database error` with it.
- If another process is writing to the database, an unlock waits for it up to 30 seconds
  before it fails. Try again when that process is done.
- Otherwise repair the cause (free disk space, the owner and mode of the data directory, the
  mount), and unlock again. A restart is only needed if the errors go on.

The same holds for a Pod that was locked when its time was over while the container engine
(Docker, Podman) did not answer: what ran in the Pod must be ended first, so it can only be
unlocked once the engine works again. Ratchet tries again every 15 seconds and logs
`the auto-lock of pod ... is not finished` with the reason, at first and then every 10
minutes, and `... is finished now` in the end; there is nothing else to do.

## Lock and unlock at the same time

A lock ends every unlock whose request reached Ratchet before it: that unlock is answered
with status `423`, and has to be repeated. What counts is when the request arrives, after the
security key was touched. So if a browser or `ssh` still waits for the touch while somebody
locks the Pod, a touch after that unlocks it again. Cancel the request for the key if the Pod
is to stay locked.

## Auto-lock and suspend

The auto-lock time of an encrypted Pod does not go on while the machine that Ratchet runs on
is suspended: a Pod with 2 hours left before the suspend has 2 hours left after it, whatever
time the web UI shows. If the machine can be suspended, use **Lock Pod** before, or
restart Ratchet: that locks all Pods.

## After a Vault reset

`just vault-reset` deletes the encrypted Pods and then restarts Ratchet. If you run
`ratchet vault-reset` yourself, restart a running server afterwards: it is not told of the
reset, so the key of a deleted Pod that was unlocked stays in its memory until the Pod's
auto-lock time is over or the server is restarted.

A Pod whose containers or volume cannot be removed, as when the container engine is down or
does not say whose they are, is kept with its workspace, files and chats: the volume is not touched while a container of the
Pod is left. If only its record in the database cannot be deleted, its data is gone, but it is
still listed. The command names such Pods with the reason and ends with status `3`, and no Vault is
reset: the old security keys are still enrolled and still work until a later run succeeds.
Run it again when the cause is repaired.

The command goes by the same instance id as the server (`RATCHET_INSTANCE_ID`, else
`<data dir>/instance-id`), so run it with the server's settings. What another Ratchet has on the
same container engine under the name of one of the Pods, as when the database is a copy of
that one's, is left there and named in the output.

The command makes no id. If there are encrypted Pods to delete and the data directory has no
id, or one that cannot be read, it changes nothing and ends with status `1`: no server has run
with that data directory, or it is the wrong one, so the command cannot tell the resources of
this Ratchet from another's. Start the server once with these settings, or set
`RATCHET_DATA_DIR` to the server's data directory, and run it again. With no encrypted Pods, it
resets the keys without an id.

## Events left by a budget pause

A bot whose shared model is out of budget is paused, and what comes in meanwhile
waits until the pause ends. Until 2026-12-24, an event that came in just as the pause
ended could be left waiting: the bot shows as sleeping, and does not answer it. Newer
versions resume it (one is still left if the database fails at that moment and Ratchet
stops before it has tried again), but do not run those that are left by themselves: a
message or a timer from weeks ago may no longer be wanted.

`ratchet doctor` counts them in a `parked-events` line:

```text
[WARN] parked-events          3 events of 2 bots: waiting for the end of a budget pause that is over, so not answered. ...
```

It prints numbers only and reads the database without changing it. To deal with them:

- **To have a message answered:** send the bot a new one. Messages that you and other
  bots sent are in its chat, so it reads the old ones with the new one.
- **To discard the events:** archive the bot and unarchive it. An archive drops
  everything that waits for the bot and its tasks, and notes the number in the chat.
  A schedule that would have run while the bot is archived is skipped.

If you do neither, they are run after all when the bot is paused for its budget again
and that pause ends.

## Optional services

- **Speech-to-text:** set `RATCHET_ENABLE_TRANSCRIBE=true` to deploy the GPU
  `transcribe` sidecar, or point `RATCHET_STT_BASE_URL` at an existing one
  (`http(s)://` or `ssh://`), with `RATCHET_STT_API_KEY` or
  `RATCHET_STT_API_KEY_FILE` (in Compose/Podman, a path readable inside the
  container such as `/data/...` or bind-mounted via
  `deploy/docker-compose.override.yml`) if it requires bearer authentication.
  (Inheriting legacy `RATCHET_LLM_API_KEY` on matching URLs is deprecated
  compatibility only.)
- **Text-to-speech:** the lightweight CPU `phonon` sidecar is deployed by
  default (`RATCHET_ENABLE_TTS=true`); `RATCHET_TTS_BASE_URL` points at one
  elsewhere, with `RATCHET_TTS_API_KEY` or `RATCHET_TTS_API_KEY_FILE` (a path
  readable inside the container when containerized) if it requires bearer
  authentication. (Inheriting legacy `RATCHET_LLM_API_KEY` on matching URLs is
  deprecated compatibility only.)
- **Web search:** set `RATCHET_SEARXNG_URL` (and
  `RATCHET_SEARXNG_AUTH_HEADER` if it is protected). Without it bots have
  `web_fetch` only.
- **Android app and push:** `RATCHET_ANDROID_PACKAGE` and
  `RATCHET_ANDROID_SHA256_CERT_FINGERPRINTS`; see
  [android-twa.md](android-twa.md) and [android/README.md](../android/README.md).
- **Bot-written avatar shaders:** set `RATCHET_AVATAR_SHADERS=true` to let a
  bot draw its own avatar with a GLSL fragment shader (`configure_avatar`'s
  `shader_source`). It is off by default because the shader is code a bot
  wrote, and it runs in the browser of everyone who looks at that bot. A
  shader cannot read the page or reach the network; what it can do is draw
  slowly. So the browser runs it in a WebGL context of its own, times it
  before and while it is shown, gives a slow one fewer pixels and then
  switches it off, and will not run again one that froze the page. The bot
  is told the compile error or the size its shader runs at. Choosing another
  head in Bot Settings always works, whatever the shader does.
- **Per-Pod resource limits:** `RATCHET_POD_DEFAULT_CPUS`,
  `RATCHET_POD_DEFAULT_MEMORY_MB`, and the ceilings `RATCHET_POD_MAX_CPUS`,
  `RATCHET_POD_MAX_MEMORY_MB`. `0` is none. Like the default user quotas, a
  value above 8192 cores or 67108864 MiB is lowered to that with a warning at
  the start, and so is a default above the maximum to the maximum; a value that
  is negative or not a number counts as not set. A maximum or default above
  the CPUs or the memory of the container host counts as what the host has,
  also with a warning; write `0` for none. A Pod whose own CPU limit is above
  the host's CPUs does not start on Docker, and the error says how many there
  are.
- **Pod Preview:** set `RATCHET_PREVIEW_DOMAIN` to view HTTP servers running
  inside your Pods; see [Pod Preview](#pod-preview) below.
- **Matrix bridge:** set `RATCHET_MATRIX_ENABLED=true` to chat with bots from
  a Matrix client through your own homeserver; see
  [matrix-bridge.md](matrix-bridge.md).
- **Instance id:** every Pod container, workspace volume, network and
  extra-packages image (`ratchet-pod-img-*`) Ratchet creates carries the label
  `ratchet.instance=<id>`, so tools can tell one instance's resources from
  another's on a shared container host (`deploy/podman/clean.sh` removes only
  its own). Each stack generates its own id once and keeps it in its data
  directory, `$RATCHET_DATA_DIR/instance-id`; nothing needs configuring.
  Advanced, per-stack override only: `RATCHET_INSTANCE_ID` (1-64 characters of
  `A-Z a-z 0-9 . _ -`, starting with a letter or digit) chooses it instead.
  Never set it in the shared repo `.env`: the dev stack, `just run` and the
  production install all read that file, so they would share one label, and
  cleaning one would remove the others' Pods and workspaces.
  A Pod container, network, volume or extra-packages image found under a Pod's
  name but labelled for another instance is never reused, removed or exec'd
  into: the action fails with an error naming it and both ids. Unlabelled
  containers, networks and volumes are still used; an unlabelled
  extra-packages image is not, and is rebuilt. Workspace volumes made before
  the label existed are among those still used: volumes are never relabelled,
  so such a volume stays unlabelled and either instance sharing the host can
  use or remove it. Containers are recreated, and the first instance to boot a
  Pod labels its new containers with its own id; another instance with the
  same Pod then gets that error until the first one stops the Pod.
  Deleting a Pod leaves the other instance's resources, and removes the Pod's
  own by their labels, also containers that were renamed. If one of its
  containers or its volume cannot be removed, for example because the other
  instance's container uses the volume, the Pod stays and the error names what
  is in the way. The same goes if the engine does not answer whose a resource
  is, for example because it is overloaded: Ratchet leaves it, and deleting or
  resetting the Pod fails with the name of the resource. Try again when the
  engine answers.
  After an upgrade from a version that did not label images, each Pod with
  extra packages rebuilds its image once, at its first use; this needs the
  package mirrors, and if it fails it is retried at the next use. Upgrade
  every other Ratchet instance on the same container engine (trial installs)
  too: an older version that has not yet recorded its one-time image purge
  still removes every instance's extra-packages images at its next start.

## Pod Preview

Pods cannot publish ports. Pod Preview lets a Pod's owner open an HTTP server
that is listening on `127.0.0.1` inside the Pod, in a **🌐 Preview** tile or in
a browser tab. It is off until you set a preview
domain.

What a Pod serves is untrusted, so it is never served from Ratchet's own
hostname. Each Pod port gets a hostname of its own,
`<port>-<key>.<preview domain>`, and that takes three things:

1. **A preview domain** that is not Ratchet's hostname and does not contain
   it. Use a sibling such as `ratchet-preview.example.com` next to
   `ratchet.example.com`. A name under a different registrable domain
   isolates best, because then no cookie can be shared between the two.

   ```
   RATCHET_PREVIEW_DOMAIN=ratchet-preview.example.com
   ```

2. **Wildcard DNS.** `*.ratchet-preview.example.com` must resolve to the same
   address as Ratchet itself.

3. **A wildcard certificate** for `*.ratchet-preview.example.com`:

   | `RATCHET_TLS_MODE` | What to do |
   | --- | --- |
   | `acme-dns` | Publish a second CNAME, `_acme-challenge.ratchet-preview.example.com`, pointing at the same acme-dns target as the first. `ratchet tls acme-dns register` (or `just acme-dns`) prints both records and `ratchet tls acme-dns check` (or `just acme-dns check`) verifies both. The main certificate does not wait for the preview one. |
   | `files` | Supply one certificate that covers both names: Ratchet loads only one. Ratchet logs a warning at startup if it does not. |
   | `selfsigned` | Nothing: the wildcard is added to the generated certificate. Browsers ask you to accept it once per preview hostname; the Preview view links to the address when it cannot connect. |
   | `acme-alpn` | Not possible: TLS-ALPN-01 cannot issue wildcards, and Ratchet refuses to start. Switch to `acme-dns`. |

With Docker Compose, `just config` asks for the preview domain and
`just install` prints the DNS records. The Compose file already carries the
Traefik router that passes preview hostnames through to Ratchet (it needs
Traefik v3). Standalone, add `RATCHET_PREVIEW_DOMAIN` to `ratchet.env` and
restart.

Using it: start a server in the Pod on `127.0.0.1` (for example
`python3 -m http.server 3000` in the Terminal view), open **🌐 Preview**,
enter the port and press **Go**. **★** keeps bookmarks per Pod, and **↗**
opens the page in a tab of its own.

Things to know:

- Only the Pod's owner can open a preview, and only while signed in to
  Ratchet. It ends when you sign out, when your session is revoked, or when
  the Pod is locked, reset or deleted.
- A sleeping Pod is not woken by a preview. Start its container from the
  Terminal first.
- The server must listen on the Pod's loopback address and speak plain HTTP.
  WebSockets and streaming responses work.
- The Pod image needs `socat` or `python3` for the connection into the Pod.
  The stock sandbox image has both; rebuild it (`just sandbox-image`, or
  `just install`) if yours predates Pod Preview.
- The path field shows what you asked for, not where the page has navigated
  since: Ratchet cannot see inside the frame.
- Preview pages run in a sandboxed frame that cannot navigate the Ratchet
  tab. Camera, microphone and location are not available to them.
- Safari and Firefox have not been tested with the framed view. If the frame
  keeps asking you to sign in, use **↗** to open the page in its own tab.

## Related

- [SSH access](ssh-access.md): reaching Pods from an editor or terminal
- [Speech from inside a Pod](pod-speech.md): letting a Pod's programs use the server's voices
- [Workspace export](workspace-export.md): backups and offline decryption
