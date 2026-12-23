#!/usr/bin/env bash
# install.sh — install or update the Ratchet production stack as rootless
# Podman Quadlet units (`just podman-install`):
#
#   * ratchet              — the control plane, binding host :443 directly (it
#                            terminates its own TLS and serves FIDO2 login; no
#                            reverse proxy), with Pod sandboxes over the
#                            user's rootless podman.socket via the socket proxy.
#   * ratchet-socket-proxy — allowlist-filtered podman API proxy on the internal
#                            ratchet-control network (Compose parity).
#   * ratchet-phonon       — the Gradium Phonon TTS sidecar (optional).
#   * ratchet-transcribe   — the Cohere Transcribe 2.0 STT sidecar (optional).
#
# The units live in deploy/podman/quadlet/ and are copied into the user's
# Quadlet directory (~/.config/containers/systemd/). User-facing configuration
# (domain, TLS mode, LLM, auth, TTS/STT backends) lives in a single env file at
# ~/.config/ratchet/ratchet.env; container wiring is fixed in the units.
#
# Re-runnable: rebuilds images (pass --no-build to skip), re-copies units,
# restarts the stack. Instance state persists in ~/.local/share/ratchet-podman/data.
#
# Usage:
#   deploy/podman/install.sh [install|uninstall] [flags]
set -euo pipefail
unset CDPATH # it could send a relative cd elsewhere

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
QUADLET_SRC="$REPO_ROOT/deploy/podman/quadlet"
QUADLET_DIR="${XDG_CONFIG_HOME:-$HOME/.config}/containers/systemd"
ENV_DIR="${XDG_CONFIG_HOME:-$HOME/.config}/ratchet"
RUNTIME_ENV_FILE="$ENV_DIR/ratchet.env"

# Unified deploy config: the repo-root .env (or explicit ENV_FILE) written by
# `just config`. Loaded with the same safe parser scripts/deploy.sh uses (never
# `source`). Flags below still override whatever .env sets.
REPO_ENV="${ENV_FILE:-$REPO_ROOT/.env}"
readonly REPO_ROOT QUADLET_SRC QUADLET_DIR ENV_DIR RUNTIME_ENV_FILE REPO_ENV

# shellcheck source=deploy/lib/dotenv.sh
source "$REPO_ROOT/deploy/lib/dotenv.sh"

if [[ -n "${ENV_FILE:-}" && ! -f "$REPO_ENV" ]]; then
    echo "error: ENV_FILE=${REPO_ENV} not found" >&2
    exit 1
fi
if [[ -f "$REPO_ENV" ]]; then
    dotenv_load "$REPO_ENV"
fi

IMAGE="${RATCHET_IMAGE:-ratchet:latest}"
SANDBOX_IMAGE="${RATCHET_SANDBOX_IMAGE:-ratchet-sandbox:latest}"
PHONON_IMAGE="${RATCHET_PHONON_IMAGE:-ghcr.io/gradium-ai/ptts-openai-server:latest}"
SOCKET_PROXY_IMAGE="${RATCHET_SOCKET_PROXY_IMAGE:-docker.io/tecnativa/docker-socket-proxy:latest}"
TRANSCRIBE_IMAGE="${RATCHET_TRANSCRIBE_IMAGE:-localhost/ratchet-cohere-transcribe:latest}"

ACTION="install"
[[ "${1:-}" == "install" || "${1:-}" == "uninstall" ]] && { ACTION="$1"; shift; }

# Domain: --domain flag wins; then RATCHET_DOMAIN; then the .env/compose key
# RATCHET_TRAEFIK_HOST (the public hostname, Traefik or not).
DOMAIN="${RATCHET_DOMAIN:-${RATCHET_TRAEFIK_HOST:-}}"
TLS_MODE="${RATCHET_TLS_MODE:-acme-alpn}"
ACME_EMAIL="${RATCHET_ACME_EMAIL:-}"
# Whether the auth mode was chosen explicitly (--auth-mode or RATCHET_AUTH_MODE);
# when not, a selfsigned install with no domain falls back to dev auth below.
AUTH_MODE_EXPLICIT="false"
[[ -n "${RATCHET_AUTH_MODE:-}" ]] && AUTH_MODE_EXPLICIT="true"
AUTH_MODE="${RATCHET_AUTH_MODE:-fido}"
PORT="${RATCHET_PODMAN_PORT:-443}"
DATA_DIR="${RATCHET_PODMAN_DATA_DIR:-$HOME/.local/share/ratchet-podman/data}"
FORCE_ENV="false"
NO_BUILD="false"

while [[ $# -gt 0 ]]; do
    case "$1" in
        --domain)      DOMAIN="$2"; shift 2 ;;
        --tls-mode)    TLS_MODE="$2"; shift 2 ;;
        --acme-email)  ACME_EMAIL="$2"; shift 2 ;;
        --auth-mode)   AUTH_MODE="$2"; AUTH_MODE_EXPLICIT="true"; shift 2 ;;
        --port)        PORT="$2"; shift 2 ;;
        --data-dir)    DATA_DIR="$2"; shift 2 ;;
        --no-build)    NO_BUILD="true"; shift ;;
        --force-env)   FORCE_ENV="true"; shift ;;
        -h|--help)
            cat <<'EOF'
Usage: deploy/podman/install.sh [install|uninstall] [flags]

Install or update the Ratchet production stack as rootless Podman Quadlet
units: ratchet (control plane on :443), ratchet-socket-proxy (filtered
podman.socket on an internal ratchet-control network), ratchet-phonon (TTS)
and optionally ratchet-transcribe (STT).

Flags (also settable via the matching environment variables):
  --domain HOST        Public hostname (required unless --tls-mode selfsigned)  RATCHET_DOMAIN
  --tls-mode MODE      acme-alpn | acme-dns | files | selfsigned  RATCHET_TLS_MODE
  --acme-email EMAIL   Let's Encrypt contact                      RATCHET_ACME_EMAIL
  --auth-mode MODE     fido (default)                             RATCHET_AUTH_MODE
  --port N             Host HTTPS port (default 443)              RATCHET_PODMAN_PORT
  --data-dir PATH      Instance state directory                   RATCHET_PODMAN_DATA_DIR
  --no-build           skip rebuilding images that already exist
  --force-env          regenerate ratchet.env strictly from repo .env (drop any
                       legacy RATCHET_LLM_* preserved only in ratchet.env)

--tls-mode files also needs RATCHET_TLS_CERT_FILE and RATCHET_TLS_KEY_FILE (in
.env or the environment): PEM paths as seen inside the container, where the
data directory is /data, e.g. /data/tls/fullchain.pem and /data/tls/privkey.pem.
EOF
            exit 0 ;;
        *) echo "unknown flag: $1" >&2; exit 2 ;;
    esac
done

# Absolutize the data dir so Quadlet/podman get a concrete host path.
mkdir -p "$DATA_DIR"
DATA_DIR="$(cd "$DATA_DIR" && pwd)"

log() { printf '==> %s\n' "$*"; }

# The containers get ratchet.env through podman, not systemd: Quadlet turns
# EnvironmentFile= in ratchet.container and ratchet-transcribe.container into
# `podman run --env-file`. Unlike systemd's own EnvironmentFile=, that takes everything
# after the first "=" literally, up to the end of the line: quotes would become
# part of the value. So values are written bare. ENV_LITERAL_MARK in the header
# tells such a file from one an older install.sh wrote, with quoted values.
ENV_LITERAL_MARK="# Values are literal, up to the end of the line: do not quote or escape them."

# write_env KEY VALUE — print KEY=VALUE, refusing a value that cannot be
# written on one line. Not for use in a nested $(): exit must end ENV_CONTENT.
write_env() {
    if [[ "$2" == *[$'\n\r']* ]]; then
        echo "error: $1 contains a line break, which ratchet.env cannot hold; nothing was written." >&2
        exit 1
    fi
    printf '%s=%s\n' "$1" "$2"
}

# unquote_env_value — read a value from a $RUNTIME_ENV_FILE that an older
# install.sh wrote, without eval/source (handles double-quoted \" and \\
# escapes as well as single-quoted and plain values).
unquote_env_value() {
    local raw="$1"
    if [[ ${#raw} -ge 2 && "${raw:0:1}" == '"' && "${raw: -1}" == '"' ]]; then
        local inner="${raw:1:${#raw}-2}"
        local out="" i=0 n=${#inner} ch next
        while (( i < n )); do
            ch="${inner:i:1}"
            if [[ "$ch" == '\' && $((i + 1)) -lt n ]]; then
                next="${inner:i+1:1}"
                if [[ "$next" == '"' || "$next" == '\' ]]; then
                    out+="$next"
                    i=$((i + 2))
                    continue
                fi
            fi
            out+="$ch"
            i=$((i + 1))
        done
        printf '%s' "$out"
    elif [[ ${#raw} -ge 2 && "${raw:0:1}" == "'" && "${raw: -1}" == "'" ]]; then
        printf '%s' "${raw:1:${#raw}-2}"
    else
        printf '%s' "$raw"
    fi
}

# emit_env KEY — append KEY=<value> when the variable (from the sourced .env) is
# set and non-empty. Always returns 0.
emit_env() {
    local val="${!1:-}"
    if [[ -n "$val" ]]; then
        write_env "$1" "$val"
    fi
}

# emit_env_default KEY DEFAULT — append KEY=<value>, falling back to DEFAULT when
# unset/empty (used for the transcribe sidecar env, which Compose always sets).
emit_env_default() {
    local key="$1" default="${2:-}"
    local val="${!key:-}"
    [[ -n "$val" ]] || val="$default"
    write_env "$key" "$val"
}

# emit_kv KEY VALUE — append an explicit KEY=<value> line.
emit_kv() {
    write_env "$1" "$2"
}

# quadlet_image_ref — ensure unqualified local build tags carry a localhost/
# prefix in Quadlet Image= while keeping explicit registries (ghcr.io/...,
# docker.io/..., localhost/...) intact.
quadlet_image_ref() {
    local img="$1"
    if [[ "$img" == */* ]]; then
        local first="${img%%/*}"
        if [[ "$first" == "localhost" || "$first" == *.* || "$first" == *:* ]]; then
            printf '%s' "$img"
            return 0
        fi
    fi
    printf 'localhost/%s' "$img"
}

# reject_control_chars LABEL VALUE — fail loudly if VALUE contains CR, LF,
# NUL, or any other ASCII control character (prevents Quadlet directive
# injection via substituted unit fields).
reject_control_chars() {
    local label="$1" val="$2"
    if [[ "$val" == *$'\n'* || "$val" == *$'\r'* ]] || LC_ALL=C grep -q '[[:cntrl:]]' <<<"$val"; then
        echo "error: ${label} contains disallowed control characters or newlines; refusing to write Quadlet unit." >&2
        exit 1
    fi
}

# replace_quadlet_line FILE PREFIX VALUE — replace any line starting with PREFIX.
replace_quadlet_line() {
    local file="$1" prefix="$2" value="$3" tmp
    reject_control_chars "${prefix%=}" "$value"
    tmp="$(mktemp "${file}.XXXXXX")"
    if ! PREFIX="$prefix" VALUE="$value" awk '
        BEGIN { p = ENVIRON["PREFIX"]; v = ENVIRON["VALUE"]; n = length(p) }
        substr($0, 1, n) == p { print p v; next }
        { print }
    ' "$file" >"$tmp"; then
        rm -f "$tmp"
        return 1
    fi
    if ! chmod 644 "$tmp" || ! mv "$tmp" "$file"; then
        rm -f "$tmp"
        return 1
    fi
}

selinux_enabled() {
    if command -v getenforce >/dev/null 2>&1; then
        local mode
        mode="$(getenforce 2>/dev/null || true)"
        [[ -n "$mode" && "$mode" != "Disabled" ]] && return 0
        [[ "$mode" == "Disabled" ]] && return 1
    fi
    [[ -e /sys/fs/selinux/enforce ]]
}

# Optional sidecar toggles (case-insensitive), reused by env generation and
# unit installation.
TTS_DISABLED="false"
case "${RATCHET_ENABLE_TTS:-true}" in
    false|FALSE|0|no|NO|off|OFF) TTS_DISABLED="true" ;;
esac
TRANSCRIBE_MODE="off"
case "${RATCHET_ENABLE_TRANSCRIBE:-false}" in
    true|TRUE|1|yes|YES|on|ON|cuda|CUDA|gpu|GPU) TRANSCRIBE_MODE="gpu" ;;
    cpu|CPU) TRANSCRIBE_MODE="cpu" ;;
esac

# ---------------------------------------------------------------------------
# uninstall
# ---------------------------------------------------------------------------
if [[ "$ACTION" == "uninstall" ]]; then
    log "Stopping the Ratchet Quadlet stack (data + volumes kept)..."
    # Quadlet services are generated, so `systemctl disable` does not apply;
    # removing the unit files and reloading makes the generator drop them.
    systemctl --user stop ratchet.service ratchet-phonon.service ratchet-transcribe.service ratchet-socket-proxy.service 2>/dev/null || true
    rm -f \
        "$QUADLET_DIR/ratchet.container" \
        "$QUADLET_DIR/ratchet-phonon.container" \
        "$QUADLET_DIR/ratchet-transcribe.container" \
        "$QUADLET_DIR/ratchet-socket-proxy.container" \
        "$QUADLET_DIR/ratchet.network" \
        "$QUADLET_DIR/ratchet-control.network"
    systemctl --user daemon-reload
    log "Removed the Quadlet units. Instance state is kept in $DATA_DIR."
    log "Remove it manually (and the ratchet-phonon-cache / ratchet-hf-cache volumes) to fully clean up."
    exit 0
fi

# ---------------------------------------------------------------------------
# install
# ---------------------------------------------------------------------------
command -v podman >/dev/null 2>&1 || { echo "error: podman not found in PATH" >&2; exit 1; }

# 1. Rootless preflight checks, so failures are clear before any build/start.
SUBUID_FILE="${RATCHET_SUBUID_FILE:-/etc/subuid}"
SUBGID_FILE="${RATCHET_SUBGID_FILE:-/etc/subgid}"
subuid_user="$(id -un)"
if [[ ! -r "$SUBUID_FILE" ]] || ! grep -qE "^${subuid_user}:" "$SUBUID_FILE"; then
    echo "error: user '$subuid_user' has no entry in ${SUBUID_FILE} (rootless podman needs a subuid range)." >&2
    echo "       run: sudo usermod --add-subuids 100000-165535 --add-subgids 100000-165535 '$subuid_user' && podman system migrate" >&2
    exit 1
fi
if [[ ! -r "$SUBGID_FILE" ]] || ! grep -qE "^${subuid_user}:" "$SUBGID_FILE"; then
    echo "error: user '$subuid_user' has no entry in ${SUBGID_FILE} (rootless podman needs a subgid range)." >&2
    echo "       run: sudo usermod --add-subuids 100000-165535 --add-subgids 100000-165535 '$subuid_user' && podman system migrate" >&2
    exit 1
fi

CGROUP_V2_FILE="${RATCHET_CGROUP_V2_FILE:-/sys/fs/cgroup/cgroup.controllers}"
USER_CGROUP_FILE="${RATCHET_USER_CGROUP_FILE:-/sys/fs/cgroup/user.slice/user-$(id -u).slice/user@$(id -u).service/cgroup.controllers}"
if [[ -f "$CGROUP_V2_FILE" ]]; then
    if [[ ! -f "$USER_CGROUP_FILE" ]]; then
        echo "warning: cgroup v2 detected but no per-user delegation file at ${USER_CGROUP_FILE};" >&2
        echo "         per-Pod CPU/RAM limits require systemd user delegation." >&2
    else
        for ctrl in cpu memory; do
            if ! grep -qw "$ctrl" "$USER_CGROUP_FILE"; then
                echo "warning: cgroup v2 '${ctrl}' controller is not delegated to the user session;" >&2
                echo "         per-Pod CPU/RAM limits require systemd user delegation." >&2
            fi
        done
    fi
fi

if [[ "$PORT" =~ ^[0-9]+$ ]] && [[ "$PORT" -lt 1024 ]]; then
    start="$(cat /proc/sys/net/ipv4/ip_unprivileged_port_start 2>/dev/null || echo 1024)"
    if [[ "$start" =~ ^[0-9]+$ ]] && [[ "$start" -gt "$PORT" ]]; then
        echo "error: binding host :${PORT} rootless needs net.ipv4.ip_unprivileged_port_start<=${PORT} (current ${start})." >&2
        echo "       run: sudo sysctl -w net.ipv4.ip_unprivileged_port_start=${PORT}" >&2
        echo "       (add it to /etc/sysctl.d/ to make it persist), or install with --port <high>." >&2
        exit 1
    fi
fi

# 2. Validate substituted unit values early and build the images (rebuild by
#    default so `just install`/`reinstall`/`sync-reinstall` deploy updated code;
#    --no-build skips when they exist).
reject_control_chars "RATCHET_IMAGE" "$IMAGE"
reject_control_chars "RATCHET_SANDBOX_IMAGE" "$SANDBOX_IMAGE"
reject_control_chars "RATCHET_SOCKET_PROXY_IMAGE" "$SOCKET_PROXY_IMAGE"
reject_control_chars "RATCHET_PHONON_IMAGE" "$PHONON_IMAGE"
reject_control_chars "RATCHET_TRANSCRIBE_IMAGE" "$TRANSCRIBE_IMAGE"
reject_control_chars "RATCHET_PODMAN_PORT" "$PORT"
reject_control_chars "RATCHET_PODMAN_DATA_DIR" "$DATA_DIR"

# files mode cannot start without both paths, so refuse before building anything.
if [[ "${TLS_MODE,,}" == "files" ]]; then
    for tls_key in RATCHET_TLS_CERT_FILE RATCHET_TLS_KEY_FILE; do
        if [[ "${!tls_key:-}" != *[![:space:]]* ]]; then
            echo "error: --tls-mode files needs ${tls_key}, which is empty." >&2
            echo "       Set RATCHET_TLS_CERT_FILE and RATCHET_TLS_KEY_FILE in .env (or run 'just config') to" >&2
            echo "       PEM paths as seen inside the container, e.g. /data/tls/fullchain.pem and" >&2
            echo "       /data/tls/privkey.pem for files in ${DATA_DIR}/tls." >&2
            exit 1
        fi
    done
fi

build_image() {
    local img="$1" dockerfile="$2" context="$3"
    if [[ "$NO_BUILD" == "true" ]] && podman image exists "$img"; then
        log "Skipping $img build (--no-build)"
        return 0
    fi
    log "Building $img ..."
    podman build -f "$dockerfile" -t "$img" "$context"
}

build_image "$IMAGE" "$REPO_ROOT/deploy/Dockerfile" "$REPO_ROOT"
build_image "$SANDBOX_IMAGE" "$REPO_ROOT/deploy/sandbox/Dockerfile" "$REPO_ROOT/deploy/sandbox/"
if [[ "$TRANSCRIBE_MODE" != "off" ]]; then
    build_image "$TRANSCRIBE_IMAGE" "$REPO_ROOT/deploy/transcribe/Dockerfile" "$REPO_ROOT/deploy/transcribe"
fi

# 3. Make sure the rootless podman socket is up and the user services survive
#    logout / come back at boot.
if ! systemctl --user is-active --quiet podman.socket; then
    log "Starting podman.socket..."
    systemctl --user enable --now podman.socket
fi
if [[ "$(loginctl show-user "$USER" --property=Linger 2>/dev/null || true)" != *yes* ]]; then
    log "Enabling linger for $USER so the stack starts at boot (may prompt)..."
    loginctl enable-linger "$USER" 2>/dev/null || \
        echo "    note: could not enable linger; run 'loginctl enable-linger $USER' if needed."
fi

# 4. Validate TLS/auth, then generate the runtime env file from the repo .env —
#    the single source of truth written by `just config`. Regenerated on every
#    install so config changes propagate; the Quadlet unit's Environment= lines
#    still override the container wiring (data dir, socket proxy, sandbox image,
#    listen port).
if [[ "$TLS_MODE" != "selfsigned" && -z "$DOMAIN" ]]; then
    echo "error: --tls-mode $TLS_MODE needs --domain HOST (or use --tls-mode selfsigned)" >&2
    exit 1
fi
# A selfsigned install with no domain is a local/self-hosted instance: pin
# the WebAuthn origin to localhost. Default to FIDO2 (dev auth needs no
# passkey, so it does not belong on the 0.0.0.0 bind the Quadlet unit uses)
# unless an auth mode was chosen explicitly.
if [[ "$TLS_MODE" == "selfsigned" && -z "$DOMAIN" ]]; then
    if [[ "$AUTH_MODE_EXPLICIT" == "false" ]]; then
        AUTH_MODE="fido"
    fi
    RATCHET_PUBLIC_URL="${RATCHET_PUBLIC_URL:-https://localhost:${PORT}}"
    log "selfsigned install without a domain: pinning the FIDO2 origin to ${RATCHET_PUBLIC_URL}."
    log "  Enroll your first passkey at the bootstrap URL printed by: journalctl --user -u ratchet.service"
fi
if [[ "$AUTH_MODE" == "dev" ]]; then
    echo "warning: RATCHET_AUTH_MODE=dev needs no passkey and the Quadlet unit binds 0.0.0.0 —" >&2
    echo "         anyone reachable on the network can sign in. Prefer fido for anything shared." >&2
fi
# FIDO2 pins the WebAuthn origin/RP ID. The container listens on :8443 (not
# loopback), so fido needs a public URL — derived from --domain or supplied
# via RATCHET_PUBLIC_URL. Without one ratchet refuses to start.
if [[ "$AUTH_MODE" == "fido" && -z "$DOMAIN" && -z "${RATCHET_PUBLIC_URL:-}" ]]; then
    echo "error: RATCHET_AUTH_MODE=fido needs --domain HOST (to derive" >&2
    echo "       RATCHET_PUBLIC_URL) or RATCHET_PUBLIC_URL set in the environment;" >&2
    echo "       or use --auth-mode dev for a local selfsigned instance." >&2
    exit 1
fi

mkdir -p "$ENV_DIR"

# Preserve any existing legacy RATCHET_LLM_* / RATCHET_BIFROST_* entries that
# exist ONLY in $RUNTIME_ENV_FILE (e.g. from pre-#149 `--llm-*` flags or direct
# edits) so one-time DB import and legacy STT/TTS key inheritance still see them
# on upgrade. Keys that originated from repo .env (tracked via the
# `# legacy-llm-from-repo:` header) are NOT resurrected once removed from repo
# .env, and `--force-env` drops all runtime-only legacy entries. Fresh installs
# never emit legacy keys.
LEGACY_LLM_KEYS=(
    RATCHET_LLM_BASE_URL
    RATCHET_LLM_API_KEY
    RATCHET_LLM_API_KEY_FILE
    RATCHET_LLM_DEFAULT_MODEL
    RATCHET_LLM_VISION_MODEL
    RATCHET_LLM_MAX_CONCURRENT
    RATCHET_LLM_MAX_TOKENS
    RATCHET_BIFROST_URL
    RATCHET_BIFROST_TOKEN
    RATCHET_BIFROST_TOKEN_FILE
    BIFROST_API_KEY
    LLM_MAX_CONCURRENT
)
LEGACY_FROM_REPO=()
for lk in "${LEGACY_LLM_KEYS[@]}"; do
    if [[ -n "${!lk:-}" ]]; then
        LEGACY_FROM_REPO+=("$lk")
    fi
done

PRESERVED_ONLY_IN_RUNTIME=()
if [[ "$FORCE_ENV" != "true" && -f "$RUNTIME_ENV_FILE" ]]; then
    PREV_FROM_REPO=" "
    old_env_literal=false
    if grep -qxF -- "$ENV_LITERAL_MARK" "$RUNTIME_ENV_FILE"; then
        old_env_literal=true
    fi
    while IFS= read -r line || [[ -n "$line" ]]; do
        line="${line%$'\r'}"
        if [[ "$line" =~ ^#[[:space:]]*legacy-llm-from-repo:(.*)$ ]]; then
            marker_rest="${BASH_REMATCH[1]}"
            marker_rest="${marker_rest//$'\t'/ }"
            PREV_FROM_REPO+=" ${marker_rest} "
        fi
    done < "$RUNTIME_ENV_FILE"

    while IFS= read -r line || [[ -n "$line" ]]; do
        line="${line%$'\r'}"
        [[ -n "$line" && "$line" != \#* && "$line" == *=* ]] || continue
        k="${line%%=*}"
        v="${line#*=}"
        [[ "$old_env_literal" == "true" ]] || v="$(unquote_env_value "$v")"
        for lk in "${LEGACY_LLM_KEYS[@]}"; do
            if [[ "$k" == "$lk" && -z "${!lk:-}" && -n "$v" ]]; then
                if [[ "$PREV_FROM_REPO" != *" ${lk} "* ]]; then
                    printf -v "$lk" '%s' "$v"
                    PRESERVED_ONLY_IN_RUNTIME+=("$lk")
                fi
                break
            fi
        done
    done < "$RUNTIME_ENV_FILE"
fi
if [[ ${#PRESERVED_ONLY_IN_RUNTIME[@]} -gt 0 ]]; then
    log "preserving legacy LLM variable(s) found only in ${RUNTIME_ENV_FILE} (${PRESERVED_ONLY_IN_RUNTIME[*]}); edit that file or re-run with --force-env to drop them after upgrade"
fi

log "Writing $RUNTIME_ENV_FILE ..."
# Collected first, so that a refused value leaves the existing file alone.
ENV_CONTENT="$(
    echo "# Ratchet production configuration (rootless Podman Quadlet)."
    echo "# Generated from the repo .env by deploy/podman/install.sh. Container"
    echo "# wiring (data dir, socket proxy, sandbox image, listen port) is fixed"
    echo "# in ~/.config/containers/systemd/ratchet.container and wins over anything"
    echo "# set here. Edit this file, then: systemctl --user restart ratchet.service"
    echo "$ENV_LITERAL_MARK"
    emit_kv RATCHET_AUTH_MODE "$AUTH_MODE"
    [[ "$AUTH_MODE" == "dev" ]] && emit_kv RATCHET_DEV_USER "${RATCHET_DEV_USER:-dev@localhost}"
    emit_kv RATCHET_TLS_MODE "$TLS_MODE"
    if [[ -n "$DOMAIN" ]]; then
        emit_kv RATCHET_TLS_DOMAIN "$DOMAIN"
        emit_kv RATCHET_PUBLIC_URL "${RATCHET_PUBLIC_URL:-https://${DOMAIN}}"
    elif [[ -n "${RATCHET_PUBLIC_URL:-}" ]]; then
        emit_kv RATCHET_PUBLIC_URL "$RATCHET_PUBLIC_URL"
    fi
    [[ "$TLS_MODE" == "acme-dns" ]] && emit_kv RATCHET_ACME_DNS_SERVER "${RATCHET_ACME_DNS_SERVER:-https://auth.acme-dns.io}"
    [[ -n "$ACME_EMAIL" ]] && emit_kv RATCHET_ACME_EMAIL "$ACME_EMAIL"
    emit_env RATCHET_ACME_STAGING
    emit_env RATCHET_TLS_CERT_FILE
    emit_env RATCHET_TLS_KEY_FILE
    # Ingress/auth hardening
    emit_env RATCHET_PROXY_PROTOCOL_TRUSTED_CIDRS
    emit_env RATCHET_MAX_BOT_HOPS
    emit_env RATCHET_GLOBAL_SKILLS_HOST_PATH
    # WebAuthn origin/RP overrides
    emit_env RATCHET_WEBAUTHN_RP_ID
    emit_env RATCHET_WEBAUTHN_ORIGIN
    # Pod lifecycle
    emit_env RATCHET_IDLE_REAP_SECONDS
    # LLM endpoints and models are configured per account in the Web UI or via `ratchet llm`.
    has_legacy_llm=false
    for lk in "${LEGACY_LLM_KEYS[@]}"; do
        if [[ -n "${!lk:-}" ]]; then
            if [[ "$has_legacy_llm" == "false" ]]; then
                echo "# Deprecated legacy LLM pass-through (upgrade compatibility only; safe to remove after one-time import and explicit STT/TTS keys)"
                if [[ ${#LEGACY_FROM_REPO[@]} -gt 0 ]]; then
                    echo "# legacy-llm-from-repo: ${LEGACY_FROM_REPO[*]}"
                fi
                has_legacy_llm=true
            fi
            emit_kv "$lk" "${!lk}"
        fi
    done
    # Context window & compaction
    emit_env RATCHET_DEFAULT_CONTEXT_WINDOW
    emit_env RATCHET_COMPACT_HIGH_PCT
    emit_env RATCHET_COMPACT_LOW_PCT
    emit_env RATCHET_BLOB_SPILL_BYTES
    # Speech-to-text: the bundled transcribe sidecar unless .env points elsewhere.
    if [[ "$TRANSCRIBE_MODE" != "off" ]]; then
        emit_kv RATCHET_STT_BASE_URL "${RATCHET_STT_BASE_URL:-http://transcribe:8000/v1}"
    elif [[ -n "${RATCHET_STT_BASE_URL:-}" ]]; then
        if [[ "$RATCHET_STT_BASE_URL" == "http://transcribe:8000/v1" ]]; then
            echo "warning: RATCHET_ENABLE_TRANSCRIBE is disabled but RATCHET_STT_BASE_URL is still" >&2
            echo "         http://transcribe:8000/v1 — not emitting that broken URL; set a real" >&2
            echo "         STT endpoint or enable transcribe." >&2
        else
            emit_kv RATCHET_STT_BASE_URL "$RATCHET_STT_BASE_URL"
        fi
    fi
    emit_env RATCHET_STT_API_KEY
    emit_env RATCHET_STT_API_KEY_FILE
    emit_env RATCHET_STT_MODEL
    emit_env RATCHET_STT_LANGUAGE
    emit_env RATCHET_STT_TRANSCRIPT_MODE
    # transcribe sidecar env (COHERE_ASR_*), also picked up by ratchet-transcribe
    # via the shared ratchet.env EnvironmentFile.
    if [[ "$TRANSCRIBE_MODE" != "off" ]]; then
        emit_env_default COHERE_ASR_MODEL "CohereLabs/cohere-transcribe-2.0"
        emit_env_default COHERE_ASR_TRANSCRIPT_MODE "clean"
        emit_env_default COHERE_ASR_DEFAULT_LANGUAGE ""
        if [[ "$TRANSCRIBE_MODE" == "cpu" ]]; then
            emit_env_default COHERE_ASR_DTYPE "float32"
        else
            emit_env_default COHERE_ASR_DTYPE "auto"
        fi
        emit_env_default COHERE_ASR_PRELOAD "1"
        emit_env_default COHERE_ASR_IDLE_UNLOAD_SECONDS "0"
        emit_env_default COHERE_ASR_API_KEY ""
    fi
    # Text-to-speech: the bundled Phonon sidecar unless .env points elsewhere.
    if [[ "$TTS_DISABLED" == "true" ]]; then
        if [[ -n "${RATCHET_TTS_BASE_URL:-}" && "$RATCHET_TTS_BASE_URL" != "http://ratchet-phonon:8880/v1" && "$RATCHET_TTS_BASE_URL" != "http://phonon:8880/v1" ]]; then
            emit_kv RATCHET_TTS_BASE_URL "$RATCHET_TTS_BASE_URL"
        fi
    else
        emit_kv RATCHET_TTS_BASE_URL "${RATCHET_TTS_BASE_URL:-http://ratchet-phonon:8880/v1}"
    fi
    emit_env RATCHET_TTS_API_KEY
    emit_env RATCHET_TTS_API_KEY_FILE
    emit_env RATCHET_TTS_DEFAULT_VOICE
    # Caramel-2 streaming TTS
    emit_env RATCHET_CARAMEL_BASE_URL
    emit_env RATCHET_CARAMEL_API_KEY
    emit_env RATCHET_CARAMEL_API_KEY_FILE
    emit_env RATCHET_CARAMEL_TONE
    emit_env RATCHET_CARAMEL_GAIN
    emit_env RATCHET_CARAMEL_STEPS
    emit_env RATCHET_CARAMEL_STREAM
    # Web research
    emit_env RATCHET_SEARXNG_URL
    emit_env RATCHET_SEARXNG_AUTH_HEADER
    # Pod preview
    emit_env RATCHET_PREVIEW_DOMAIN
    # Per-pod resource limits & quotas
    emit_env RATCHET_POD_DEFAULT_CPUS
    emit_env RATCHET_POD_DEFAULT_MEMORY_MB
    emit_env RATCHET_POD_MAX_CPUS
    emit_env RATCHET_POD_MAX_MEMORY_MB
    emit_env RATCHET_POD_AUTO_LOCK_SECONDS
    emit_env RATCHET_DEFAULT_USER_MAX_PODS
    emit_env RATCHET_DEFAULT_USER_MAX_RUNNING_PODS
    emit_env RATCHET_DEFAULT_USER_MAX_CPUS
    emit_env RATCHET_DEFAULT_USER_MAX_MEMORY_MB
    # Android TWA / push / avatar shaders
    emit_env RATCHET_ANDROID_PACKAGE
    emit_env RATCHET_ANDROID_SHA256_CERT_FINGERPRINTS
    emit_env RATCHET_PUSH_ALLOW_PRIVATE_URLS
    emit_env RATCHET_AVATAR_SHADERS
    # Matrix bridge
    emit_env RATCHET_MATRIX_ENABLED
    emit_env RATCHET_MATRIX_HOMESERVER_URL
    emit_env RATCHET_MATRIX_SERVER_NAME
    emit_env RATCHET_MATRIX_AS_TOKEN
    emit_env RATCHET_MATRIX_HS_TOKEN
    emit_env RATCHET_MATRIX_PREFIX
    emit_env RATCHET_MATRIX_APPSERVICE_URL
    # Hugging Face token (transcribe weight downloads)
    emit_env HF_TOKEN
)"
printf '%s\n' "$ENV_CONTENT" > "$RUNTIME_ENV_FILE"
chmod 600 "$RUNTIME_ENV_FILE"

# 5. Install the Quadlet units, applying image, port, and data-dir overrides.
mkdir -p "$QUADLET_DIR"
install -m 644 "$QUADLET_SRC/ratchet.network"                "$QUADLET_DIR/ratchet.network"
install -m 644 "$QUADLET_SRC/ratchet-control.network"        "$QUADLET_DIR/ratchet-control.network"
install -m 644 "$QUADLET_SRC/ratchet-socket-proxy.container" "$QUADLET_DIR/ratchet-socket-proxy.container"
install -m 644 "$QUADLET_SRC/ratchet.container"              "$QUADLET_DIR/ratchet.container"

replace_quadlet_line "$QUADLET_DIR/ratchet.container" "Image=" "$(quadlet_image_ref "$IMAGE")"
replace_quadlet_line "$QUADLET_DIR/ratchet.container" "Environment=RATCHET_SANDBOX_IMAGE=" "$SANDBOX_IMAGE"
replace_quadlet_line "$QUADLET_DIR/ratchet-socket-proxy.container" "Image=" "$SOCKET_PROXY_IMAGE"

# Optional TTS sidecar: remove a previously-installed unit when now disabled.
if [[ "$TTS_DISABLED" == "true" ]]; then
    if [[ -f "$QUADLET_DIR/ratchet-phonon.container" ]]; then
        log "RATCHET_ENABLE_TTS is false: stopping and removing ratchet-phonon..."
        systemctl --user stop ratchet-phonon.service 2>/dev/null || true
        rm -f "$QUADLET_DIR/ratchet-phonon.container"
    fi
else
    install -m 644 "$QUADLET_SRC/ratchet-phonon.container" "$QUADLET_DIR/ratchet-phonon.container"
    replace_quadlet_line "$QUADLET_DIR/ratchet-phonon.container" "Image=" "$PHONON_IMAGE"
fi

# Optional STT sidecar: remove a previously-installed unit when now disabled.
if [[ "$TRANSCRIBE_MODE" == "off" ]]; then
    if [[ -f "$QUADLET_DIR/ratchet-transcribe.container" ]]; then
        log "RATCHET_ENABLE_TRANSCRIBE is off: stopping and removing ratchet-transcribe..."
        systemctl --user stop ratchet-transcribe.service 2>/dev/null || true
        rm -f "$QUADLET_DIR/ratchet-transcribe.container"
    fi
else
    install -m 644 "$QUADLET_SRC/ratchet-transcribe.container" "$QUADLET_DIR/ratchet-transcribe.container"
    replace_quadlet_line "$QUADLET_DIR/ratchet-transcribe.container" "Image=" "$(quadlet_image_ref "$TRANSCRIBE_IMAGE")"
    if [[ "$TRANSCRIBE_MODE" == "gpu" ]]; then
        sed -i 's|^# AddDevice=nvidia.com/gpu=all|AddDevice=nvidia.com/gpu=all|' "$QUADLET_DIR/ratchet-transcribe.container"
    fi
fi

if [[ "$PORT" != "443" ]]; then
    replace_quadlet_line "$QUADLET_DIR/ratchet.container" "PublishPort=" "${PORT}:8443"
fi
if [[ "$DATA_DIR" != "$HOME/.local/share/ratchet-podman/data" ]]; then
    replace_quadlet_line "$QUADLET_DIR/ratchet.container" "Volume=" "${DATA_DIR}:/data"
fi
# SELinux relabel for the /data host bind mount (never the socket, which the
# socket-proxy mounts :ro).
if selinux_enabled; then
    sed -i 's|:/data$|:/data:Z|' "$QUADLET_DIR/ratchet.container"
fi

# 6. Load the units and start the stack. Quadlet services are generated by
#    systemd, so they are NOT `systemctl enable`d; the generator applies each
#    unit's [Install] section (WantedBy=default.target) automatically. The
#    network units are RemainAfterExit oneshots, so re-run them (podman network
#    create --ignore is idempotent) after a network was removed out-of-band.
log "Reloading systemd and starting the Ratchet Quadlet stack..."
systemctl --user daemon-reload
systemctl --user restart ratchet-network.service ratchet-control-network.service

START_UNITS=(ratchet-socket-proxy.service ratchet.service)
[[ "$TTS_DISABLED" != "true" ]] && START_UNITS+=(ratchet-phonon.service)
[[ "$TRANSCRIBE_MODE" != "off" ]] && START_UNITS+=(ratchet-transcribe.service)
# `restart` (not `start`) so an already-running unit is recreated with the fresh
# image and regenerated ratchet.env — `start` would be a no-op for active units.
systemctl --user restart "${START_UNITS[@]}"

log "Installed. Ratchet: https://${DOMAIN:-localhost}:${PORT}"
echo ""
echo "Next steps:"
echo "  * Watch logs:        journalctl --user -u ratchet.service -u ratchet-phonon.service -f"
echo "  * First passkey:     the one-time bootstrap URL is printed by ratchet.service at first boot"
if [[ "$TLS_MODE" == "acme-dns" ]]; then
    echo "  * acme-dns record:   podman exec ratchet /usr/local/bin/ratchet tls acme-dns register --if-missing"
fi
echo "  * Config:            ${RUNTIME_ENV_FILE}"
echo "  * Instance state:    ${DATA_DIR}"
