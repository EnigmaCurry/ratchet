#!/usr/bin/env bash
# install.sh — install or update the Ratchet production stack as rootless
# Podman Quadlet units (`just podman-install`):
#
#   * ratchet         — the control plane, binding host :443 directly (it
#                       terminates its own TLS and serves FIDO2 login; no
#                       reverse proxy), with Pod sandboxes over the user's
#                       rootless podman.socket.
#   * ratchet-phonon  — the Gradium Phonon TTS sidecar.
#
# The units live in deploy/podman/quadlet/ and are copied into the user's
# Quadlet directory (~/.config/containers/systemd/). User-facing configuration
# (domain, TLS mode, LLM, auth, TTS backend) lives in a single env file at
# ~/.config/ratchet/ratchet.env; container wiring is fixed in the unit.
#
# Re-runnable: rebuilds missing images, re-copies units, restarts the stack.
# Instance state persists in ~/.local/share/ratchet-podman/data.
#
# Usage:
#   deploy/podman/install.sh [install|uninstall] [flags]
#
# Flags (also settable via the matching environment variables):
#   --domain HOST        Public hostname (required unless --tls-mode selfsigned)
#                        RATCHET_DOMAIN
#   --tls-mode MODE      acme-alpn | acme-dns | files | selfsigned  RATCHET_TLS_MODE
#   --llm-url URL        OpenAI-compatible LLM base URL             RATCHET_LLM_BASE_URL
#   --llm-key KEY        LLM API key                                RATCHET_LLM_API_KEY
#   --llm-model MODEL    Default LLM model                          RATCHET_LLM_DEFAULT_MODEL
#   --acme-email EMAIL   Let's Encrypt contact                      RATCHET_ACME_EMAIL
#   --auth-mode MODE     fido (default)                             RATCHET_AUTH_MODE
#   --port N             Host HTTPS port (default 443)              RATCHET_PODMAN_PORT
#   --data-dir PATH      Instance state directory                   RATCHET_PODMAN_DATA_DIR
#   --force-env          Regenerate the env file even if it exists
set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
QUADLET_SRC="$REPO_ROOT/deploy/podman/quadlet"
QUADLET_DIR="${XDG_CONFIG_HOME:-$HOME/.config}/containers/systemd"
ENV_DIR="${XDG_CONFIG_HOME:-$HOME/.config}/ratchet"
ENV_FILE="$ENV_DIR/ratchet.env"

IMAGE="${RATCHET_IMAGE:-ratchet:latest}"
SANDBOX_IMAGE="${RATCHET_SANDBOX_IMAGE:-ratchet-sandbox:latest}"
PHONON_IMAGE="${RATCHET_PHONON_IMAGE:-ghcr.io/gradium-ai/ptts-openai-server:latest}"

ACTION="install"
[[ "${1:-}" == "install" || "${1:-}" == "uninstall" ]] && { ACTION="$1"; shift; }

DOMAIN="${RATCHET_DOMAIN:-}"
TLS_MODE="${RATCHET_TLS_MODE:-acme-alpn}"
LLM_URL="${RATCHET_LLM_BASE_URL:-}"
LLM_KEY="${RATCHET_LLM_API_KEY:-}"
LLM_MODEL="${RATCHET_LLM_DEFAULT_MODEL:-}"
ACME_EMAIL="${RATCHET_ACME_EMAIL:-}"
# Whether the auth mode was chosen explicitly (--auth-mode or RATCHET_AUTH_MODE);
# when not, a selfsigned install with no domain falls back to dev auth below.
AUTH_MODE_EXPLICIT="false"
[[ -n "${RATCHET_AUTH_MODE:-}" ]] && AUTH_MODE_EXPLICIT="true"
AUTH_MODE="${RATCHET_AUTH_MODE:-fido}"
PORT="${RATCHET_PODMAN_PORT:-443}"
DATA_DIR="${RATCHET_PODMAN_DATA_DIR:-$HOME/.local/share/ratchet-podman/data}"
FORCE_ENV="false"

while [[ $# -gt 0 ]]; do
    case "$1" in
        --domain)      DOMAIN="$2"; shift 2 ;;
        --tls-mode)    TLS_MODE="$2"; shift 2 ;;
        --llm-url)     LLM_URL="$2"; shift 2 ;;
        --llm-key)     LLM_KEY="$2"; shift 2 ;;
        --llm-model)   LLM_MODEL="$2"; shift 2 ;;
        --acme-email)  ACME_EMAIL="$2"; shift 2 ;;
        --auth-mode)   AUTH_MODE="$2"; AUTH_MODE_EXPLICIT="true"; shift 2 ;;
        --port)        PORT="$2"; shift 2 ;;
        --data-dir)    DATA_DIR="$2"; shift 2 ;;
        --force-env)   FORCE_ENV="true"; shift ;;
        -h|--help)     sed -n '2,40p' "$0"; exit 0 ;;
        *) echo "unknown flag: $1" >&2; exit 2 ;;
    esac
done

# Absolutize the data dir so Quadlet/podman get a concrete host path.
mkdir -p "$DATA_DIR"
DATA_DIR="$(cd "$DATA_DIR" && pwd)"

log() { printf '==> %s\n' "$*"; }

# ---------------------------------------------------------------------------
# uninstall
# ---------------------------------------------------------------------------
if [[ "$ACTION" == "uninstall" ]]; then
    log "Stopping the Ratchet Quadlet stack (data + volumes kept)..."
    # Quadlet services are generated, so `systemctl disable` does not apply;
    # removing the unit files and reloading makes the generator drop them.
    systemctl --user stop ratchet.service ratchet-phonon.service 2>/dev/null || true
    rm -f "$QUADLET_DIR/ratchet.container" "$QUADLET_DIR/ratchet-phonon.container" "$QUADLET_DIR/ratchet.network"
    systemctl --user daemon-reload
    log "Removed the Quadlet units. Instance state is kept in $DATA_DIR."
    log "Remove it manually (and the ratchet-phonon-cache volume) to fully clean up."
    exit 0
fi

# ---------------------------------------------------------------------------
# install
# ---------------------------------------------------------------------------
command -v podman >/dev/null 2>&1 || { echo "error: podman not found in PATH" >&2; exit 1; }

# 1. Build the control plane + sandbox images on first run.
if ! podman image exists "$IMAGE"; then
    log "Building $IMAGE (podman build -f deploy/Dockerfile)..."
    podman build -f "$REPO_ROOT/deploy/Dockerfile" -t "$IMAGE" "$REPO_ROOT"
fi
if ! podman image exists "$SANDBOX_IMAGE"; then
    log "Building $SANDBOX_IMAGE (podman build -f deploy/sandbox/Dockerfile)..."
    podman build -f "$REPO_ROOT/deploy/sandbox/Dockerfile" -t "$SANDBOX_IMAGE" "$REPO_ROOT/deploy/sandbox/"
fi

# 2. Make sure the rootless podman socket is up and the user services survive
#    logout / come back at boot.
if ! systemctl --user is-active --quiet podman.socket; then
    log "Starting podman.socket..."
    systemctl --user enable --now podman.socket
fi
if ! loginctl show-user "$USER" --property=Linger 2>/dev/null | grep -q 'yes'; then
    log "Enabling linger for $USER so the stack starts at boot (may prompt)..."
    loginctl enable-linger "$USER" 2>/dev/null || \
        echo "    note: could not enable linger; run 'loginctl enable-linger $USER' if needed."
fi

# 3. Generate the user config env file on first run (never clobber an existing
#    one unless --force-env).
mkdir -p "$ENV_DIR"
if [[ ! -f "$ENV_FILE" || "$FORCE_ENV" == "true" ]]; then
    if [[ "$TLS_MODE" != "selfsigned" && -z "$DOMAIN" ]]; then
        echo "error: --tls-mode $TLS_MODE needs --domain HOST (or use --tls-mode selfsigned)" >&2
        exit 1
    fi
    # A selfsigned install with no domain is a local/self-hosted instance. Pin
    # FIDO2 auth to localhost by default: selfsigned is a fine production TLS
    # mode, but dev auth needs no passkey, so it does not belong on the 0.0.0.0
    # bind the Quadlet unit uses. Pass --auth-mode dev to use it anyway.
    if [[ "$TLS_MODE" == "selfsigned" && -z "$DOMAIN" && "$AUTH_MODE_EXPLICIT" == "false" ]]; then
        AUTH_MODE="fido"
        RATCHET_PUBLIC_URL="${RATCHET_PUBLIC_URL:-https://localhost:${PORT}}"
        log "selfsigned install without --domain: defaulting to FIDO2 auth pinned to ${RATCHET_PUBLIC_URL}."
        log "  Enroll your first passkey at the bootstrap URL printed by: journalctl -u ratchet.service"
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
    log "Writing $ENV_FILE ..."
    {
        echo "# Ratchet production configuration (rootless Podman Quadlet)."
        echo "# Container wiring (data dir, podman socket, sandbox image, listen port)"
        echo "# is fixed in ~/.config/containers/systemd/ratchet.container and wins over"
        echo "# anything set here. Edit this file, then: systemctl --user restart ratchet.service"
        echo "RATCHET_AUTH_MODE=${AUTH_MODE}"
        if [[ "$AUTH_MODE" == "dev" ]]; then
            echo "RATCHET_DEV_USER=${RATCHET_DEV_USER:-dev@localhost}"
        fi
        echo "RATCHET_TLS_MODE=${TLS_MODE}"
        if [[ -n "$DOMAIN" ]]; then
            echo "RATCHET_TLS_DOMAIN=${DOMAIN}"
            echo "RATCHET_PUBLIC_URL=https://${DOMAIN}"
        elif [[ -n "${RATCHET_PUBLIC_URL:-}" ]]; then
            echo "RATCHET_PUBLIC_URL=${RATCHET_PUBLIC_URL}"
        fi
        if [[ "$TLS_MODE" == "acme-dns" ]]; then
            echo "RATCHET_ACME_DNS_SERVER=${RATCHET_ACME_DNS_SERVER:-https://auth.acme-dns.io}"
        fi
        [[ -n "$ACME_EMAIL" ]] && echo "RATCHET_ACME_EMAIL=${ACME_EMAIL}"
        [[ -n "$LLM_URL" ]]   && echo "RATCHET_LLM_BASE_URL=${LLM_URL}"
        [[ -n "$LLM_KEY" ]]   && echo "RATCHET_LLM_API_KEY=${LLM_KEY}"
        [[ -n "$LLM_MODEL" ]] && echo "RATCHET_LLM_DEFAULT_MODEL=${LLM_MODEL}"
        # TTS backend: the bundled Phonon sidecar (override to point elsewhere
        # or set empty to disable).
        echo "RATCHET_TTS_BASE_URL=${RATCHET_TTS_BASE_URL:-http://ratchet-phonon:8880/v1}"
    } > "$ENV_FILE"
    chmod 600 "$ENV_FILE"
else
    log "Keeping existing $ENV_FILE (use --force-env to regenerate)."
fi

# 4. Install the Quadlet units, applying the optional port / data-dir overrides.
mkdir -p "$QUADLET_DIR"
install -m 644 "$QUADLET_SRC/ratchet.network"         "$QUADLET_DIR/ratchet.network"
install -m 644 "$QUADLET_SRC/ratchet-phonon.container" "$QUADLET_DIR/ratchet-phonon.container"
install -m 644 "$QUADLET_SRC/ratchet.container"       "$QUADLET_DIR/ratchet.container"
if [[ "$PORT" != "443" ]]; then
    sed -i "s|PublishPort=443:8443|PublishPort=${PORT}:8443|" "$QUADLET_DIR/ratchet.container"
fi
if [[ "$DATA_DIR" != "$HOME/.local/share/ratchet-podman/data" ]]; then
    sed -i "s|Volume=%h/.local/share/ratchet-podman/data:/data|Volume=${DATA_DIR}:/data|" "$QUADLET_DIR/ratchet.container"
fi

# 5. Warn early if a rootless :443 bind will fail.
if [[ "$PORT" -lt 1024 ]]; then
    start="$(cat /proc/sys/net/ipv4/ip_unprivileged_port_start 2>/dev/null || echo 1024)"
    if [[ "$start" -gt "$PORT" ]]; then
        echo "warning: binding host :${PORT} rootless needs net.ipv4.ip_unprivileged_port_start<=${PORT} (current ${start})." >&2
        echo "         run: sudo sysctl -w net.ipv4.ip_unprivileged_port_start=${PORT}" >&2
        echo "         (add it to /etc/sysctl.d/ to make it persist), or install with --port <high>." >&2
    fi
fi

# 6. Load the units and start the stack. Quadlet services are generated by
#    systemd, so they are NOT `systemctl enable`d; the generator applies each
#    unit's [Install] section (WantedBy=default.target) automatically, which is
#    what makes them come back at boot. `start` brings them up now.
log "Reloading systemd and starting ratchet + ratchet-phonon..."
systemctl --user daemon-reload
# The network unit is a RemainAfterExit oneshot, so it can sit stale-"active"
# after ratchet-net was removed out-of-band (e.g. `just podman-dev-clean`).
# Re-run it — `podman network create --ignore` is idempotent — so the containers
# always find the network.
systemctl --user restart ratchet-network.service
systemctl --user start ratchet.service ratchet-phonon.service

log "Installed. Ratchet: https://${DOMAIN:-localhost}:${PORT}"
echo ""
echo "Next steps:"
echo "  * Watch logs:        journalctl --user -u ratchet.service -u ratchet-phonon.service -f"
echo "  * First passkey:     the one-time bootstrap URL is printed by ratchet.service at first boot"
if [[ "$TLS_MODE" == "acme-dns" ]]; then
    echo "  * acme-dns record:   podman exec ratchet /usr/local/bin/ratchet tls acme-dns register --if-missing"
fi
echo "  * Config:            ${ENV_FILE}"
echo "  * Instance state:    ${DATA_DIR}"