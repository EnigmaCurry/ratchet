#!/usr/bin/env bash
# Rootless podman dev deployment of the Ratchet control plane
# (`just podman-dev`):
#   * self-signed TLS (RATCHET_TLS_MODE=selfsigned), HTTPS on :8443
#   * dev auth (RATCHET_AUTH_MODE=dev, user dev@localhost)
#   * Pod sandboxes via the host's rootless podman socket, filtered through a
#     ratchet-socket-proxy sidecar on an internal ratchet-control network
#     (RATCHET_CONTAINER_RUNTIME=podman)
#   * Gradium Phonon TTS (ptts-openai-server) in a sibling container, like
#     the Compose deployment. Set RATCHET_TTS_BASE_URL (http(s):// or ssh://)
#     to use an external backend instead, or RATCHET_ENABLE_TTS=false to run
#     without TTS.
# Builds the control plane and sandbox images on first run when missing; pass
# --build (or RATCHET_BUILD=true) to force a rebuild. Re-runnable: replaces any
# existing containers; data persists in .ratchet-data-podman/ (SQLite DB,
# self-signed cert) and the ratchet-phonon volume (downloaded TTS model).
set -euo pipefail
unset CDPATH # it could send a relative cd elsewhere

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
ENGINE=(podman)
# shellcheck source=deploy/lib/pod-resources.sh
source "$REPO_ROOT/deploy/lib/pod-resources.sh"
DATA_DIR="${RATCHET_DATA_DIR:-$REPO_ROOT/.ratchet-data-podman}"
IMAGE="${RATCHET_IMAGE:-ratchet:latest}"
SANDBOX_IMAGE="${RATCHET_SANDBOX_IMAGE:-ratchet-sandbox:latest}"
PHONON_IMAGE="${RATCHET_PHONON_IMAGE:-ghcr.io/gradium-ai/ptts-openai-server:latest}"
SOCKET_PROXY_IMAGE="${RATCHET_SOCKET_PROXY_IMAGE:-docker.io/tecnativa/docker-socket-proxy:latest}"
NET="${RATCHET_NETWORK:-ratchet-net}"
CONTROL_NET="${RATCHET_CONTROL_NETWORK:-ratchet-control}"
PORT="${RATCHET_PORT:-8443}"
SOCK="/run/user/$(id -u)/podman/podman.sock"

FORCE_BUILD="false"
case "${RATCHET_BUILD:-}" in
    true|1|yes|on) FORCE_BUILD="true" ;;
esac
for arg in "$@"; do
    case "$arg" in
        --build) FORCE_BUILD="true" ;;
        -h|--help)
            cat <<'EOF'
Usage: deploy/podman/dev.sh [--build]

Run the rootless podman dev stack: ratchet (self-signed TLS on :8443, dev
auth), the ratchet-socket-proxy sidecar (filtered podman.socket on an internal
ratchet-control network) and the Gradium Phonon TTS sidecar.

  --build   force-rebuild the ratchet and ratchet-sandbox images (default is
            build only when missing, for a fast dev inner loop)
EOF
            exit 0 ;;
        *) echo "dev.sh: unknown flag: $arg" >&2; exit 2 ;;
    esac
done

# The production Quadlet stack uses the same container names. Replacing them
# (podman rm -f below) would stop prod's control plane, so refuse while a
# Quadlet-managed one (PODMAN_SYSTEMD_UNIT label) exists: dev and prod cannot
# run side by side on one rootless podman.
for name in ratchet ratchet-phonon ratchet-socket-proxy; do
  if ! unit="$(pr_unit_of "$name")"; then
    echo "dev.sh: cannot read the labels of container $name, so it could be the production Quadlet stack's; refusing to replace it." >&2
    exit 1
  fi
  if [[ -n "$unit" ]]; then
    echo "dev.sh: container $name belongs to the production Quadlet stack ($unit); refusing to replace it." >&2
    echo "dev.sh: the dev and production stacks share container names; stop production first (systemctl --user stop ratchet.service ratchet-phonon.service ratchet-socket-proxy.service)." >&2
    exit 1
  fi
done

# Every checkout's dev stack uses these names, so starting one replaces the one
# running (its data stays in its own directory). Say so when it is another's, or
# could be.
if pr_exists container ratchet; then
  if ! replaced="$(pr_data_mount ratchet)" || [[ -z "$replaced" ]]; then
    echo "dev.sh: replacing the existing ratchet container; could not tell which data directory it uses, so it may be another checkout's dev stack (its data is kept)" >&2
  elif ! pr_same_dir "$replaced" "$DATA_DIR"; then
    echo "dev.sh: replacing another dev stack, with its data in $replaced (that data is kept)" >&2
  fi
fi

selinux_enabled() {
    if command -v getenforce >/dev/null 2>&1; then
        local mode
        mode="$(getenforce 2>/dev/null || true)"
        [[ -n "$mode" && "$mode" != "Disabled" ]] && return 0
        [[ "$mode" == "Disabled" ]] && return 1
    fi
    [[ -e /sys/fs/selinux/enforce ]]
}

# Optional headless dev LLM seeding (passed into the DB via `ratchet llm`, never
# as container environment variables or argv). Leave unset to use the Web UI
# onboarding flow on first open.
DEV_LLM_URL="${RATCHET_DEV_LLM_URL:-}"
DEV_LLM_MODEL="${RATCHET_DEV_LLM_MODEL:-mrfusion-llama-qwen4/qwen4-35b-a3b-abliterated-q8_0}"
DEV_LLM_KEY_FILE="${RATCHET_DEV_LLM_KEY_FILE:-}"
if [ -z "$DEV_LLM_URL" ] && [ -r "$HOME/.config/opencode/bifrost-key" ]; then
  DEV_LLM_URL="https://bifrost.mrfusion-nvidia.rymcg.tech/v1"
  DEV_LLM_KEY_FILE="$HOME/.config/opencode/bifrost-key"
fi

mkdir -p "$DATA_DIR"

# SELinux relabel for the host /data bind mount (never the podman socket, which
# stays :ro and is attached by the socket-proxy sidecar instead of ratchet).
DATA_MOUNT_OPT=""
selinux_enabled && DATA_MOUNT_OPT=":Z"

# Rootless podman API socket for the Pod sandboxes (via the socket proxy).
if [ ! -S "$SOCK" ]; then
  systemctl --user start podman.socket
  for _ in $(seq 25); do [ -S "$SOCK" ] && break; sleep 0.2; done
fi
if [ ! -S "$SOCK" ]; then
  echo "error: podman socket $SOCK did not come up" >&2
  exit 1
fi

# Build the control plane image on first run (same Dockerfile as `just docker-build`).
if [[ "$FORCE_BUILD" == "true" ]] || ! podman image exists "$IMAGE"; then
  echo "building $IMAGE (podman build -f deploy/Dockerfile)..."
  podman build -f "$REPO_ROOT/deploy/Dockerfile" -t "$IMAGE" "$REPO_ROOT"
fi

# Build the Pod sandbox image on first run (same Dockerfile as `just sandbox-image`).
if [[ "$FORCE_BUILD" == "true" ]] || ! podman image exists "$SANDBOX_IMAGE"; then
  echo "building $SANDBOX_IMAGE (podman build -f deploy/sandbox/Dockerfile)..."
  podman build -f "$REPO_ROOT/deploy/sandbox/Dockerfile" -t "$SANDBOX_IMAGE" "$REPO_ROOT/deploy/sandbox/"
fi

# Private network for the control plane + TTS containers (the default "podman"
# network has container-name DNS disabled on some hosts).
podman network exists "$NET" >/dev/null 2>&1 || podman network create "$NET" >/dev/null
# Internal network shared only by the control plane and the socket proxy (the
# proxy alone mounts the podman socket, matching the Compose topology).
podman network exists "$CONTROL_NET" >/dev/null 2>&1 || podman network create --internal "$CONTROL_NET" >/dev/null

# socket proxy: allowlist-filtered podman API on the internal control net.
podman rm -f ratchet-socket-proxy >/dev/null 2>&1 || true
podman run -d --name ratchet-socket-proxy \
  --network "$CONTROL_NET" \
  -v "${SOCK}:/var/run/docker.sock:ro" \
  -e LOG_LEVEL=warning \
  -e CONTAINERS=1 -e EXEC=1 -e INFO=1 -e VOLUMES=1 \
  -e NETWORKS=1 -e IMAGES=1 -e BUILD=1 -e POST=1 \
  "$SOCKET_PROXY_IMAGE" >/dev/null

# TTS backend: a Phonon (ptts-openai-server) container on $NET, the same
# service `just install` deploys via Compose. The downloaded model lives in a
# named volume so restarts do not re-fetch it. RATCHET_TTS_BASE_URL overrides
# with an external backend (http(s):// or ssh://); RATCHET_ENABLE_TTS=false
# disables TTS entirely. The phonon alias matches Compose's service name.
TTS_URL="${RATCHET_TTS_BASE_URL:-}"
if [ "${RATCHET_ENABLE_TTS:-true}" != "false" ] && [ -z "$TTS_URL" ]; then
  podman rm -f ratchet-phonon >/dev/null 2>&1 || true
  podman run -d --name ratchet-phonon \
    --network "$NET" \
    --network-alias phonon \
    -v ratchet-phonon-cache:/home/phonon/.cache/huggingface \
    -e PTTS_LANG="${PTTS_LANG:-en}" \
    -e PTTS_QUANT="${PTTS_QUANT:-q8}" \
    "$PHONON_IMAGE" >/dev/null
  TTS_URL="http://ratchet-phonon:8880/v1"
fi

podman rm -f ratchet >/dev/null 2>&1 || true

TTS_ARGS=()
if [ -n "$TTS_URL" ]; then
  TTS_ARGS=(-e "RATCHET_TTS_BASE_URL=$TTS_URL")
fi

# ratchet reaches podman through the socket proxy (no direct socket mount and no
# /dev/fuse: the host daemon attaches /dev/fuse to ratchet-crypt-<pod> itself).
podman run -d --name ratchet \
  --userns=keep-id \
  --user "$(id -u):$(id -g)" \
  --network "$NET" \
  --network "$CONTROL_NET" \
  -p "127.0.0.1:${PORT}:8443" \
  -v "${DATA_DIR}:/data${DATA_MOUNT_OPT}" \
  -e RATCHET_LISTEN_ADDR=:8443 \
  -e RATCHET_TLS_MODE=selfsigned \
  -e RATCHET_DATA_DIR=/data \
  -e RATCHET_DOCKER_HOST=tcp://ratchet-socket-proxy:2375 \
  -e RATCHET_CONTAINER_RUNTIME=podman \
  -e RATCHET_SANDBOX_IMAGE="$SANDBOX_IMAGE" \
  -e RATCHET_AUTH_MODE=dev \
  -e RATCHET_DEV_USER=dev@localhost \
  "${TTS_ARGS[@]}" \
  "$IMAGE"

# Seed the dev@localhost account's default LLM via `ratchet llm` if a dev
# endpoint was provided (idempotent; recovers cleanly from partial seeds).
if [ -n "$DEV_LLM_URL" ]; then
  DEV_LLM_EP_NAME="Dev LLM"
  DEV_LLM_KEY_OK=false
  if [ -n "$DEV_LLM_KEY_FILE" ]; then
    if [ -r "$DEV_LLM_KEY_FILE" ]; then
      DEV_LLM_KEY_OK=true
    else
      echo "warning: DEV_LLM_KEY_FILE (${DEV_LLM_KEY_FILE}) is not readable; seeding endpoint without an API key" >&2
    fi
  fi

  # Wait (bounded) for the ratchet container to initialize /data/ratchet.db.
  SEED_READY=false
  for _ in $(seq 1 30); do
    if ! podman ps -q --filter name='^ratchet$' | grep -q .; then
      echo "error: ratchet container exited before dev LLM seeding could run (check: podman logs ratchet)" >&2
      exit 1
    fi
    if podman exec ratchet test -f /data/ratchet.db 2>/dev/null; then
      SEED_READY=true
      break
    fi
    sleep 0.5
  done
  if [ "$SEED_READY" != "true" ]; then
    echo "error: timed out waiting for ratchet to initialize /data/ratchet.db before seeding dev LLM" >&2
    exit 1
  fi

  LLM_LIST_JSON="$(podman exec ratchet /usr/local/bin/ratchet llm list --user dev@localhost --json 2>/dev/null || true)"
  if ! printf '%s\n' "$LLM_LIST_JSON" | grep -Fq "\"name\": \"${DEV_LLM_EP_NAME}\""; then
    if [ "$DEV_LLM_KEY_OK" = "true" ]; then
      podman exec -i ratchet /usr/local/bin/ratchet llm add-endpoint \
        --user dev@localhost --ensure-admin \
        --name "$DEV_LLM_EP_NAME" --base-url "$DEV_LLM_URL" --api-key-stdin < "$DEV_LLM_KEY_FILE" >/dev/null
    else
      podman exec ratchet /usr/local/bin/ratchet llm add-endpoint \
        --user dev@localhost --ensure-admin \
        --name "$DEV_LLM_EP_NAME" --base-url "$DEV_LLM_URL" >/dev/null
    fi
    LLM_LIST_JSON="$(podman exec ratchet /usr/local/bin/ratchet llm list --user dev@localhost --json 2>/dev/null || true)"
  fi
  if ! printf '%s\n' "$LLM_LIST_JSON" | grep -Fq "\"model_id\": \"${DEV_LLM_MODEL}\""; then
    podman exec ratchet /usr/local/bin/ratchet llm add-model \
      --user dev@localhost --endpoint "$DEV_LLM_EP_NAME" \
      --model-id "$DEV_LLM_MODEL" --set-default >/dev/null
    echo "Seeded dev@localhost LLM model: ${DEV_LLM_MODEL} (${DEV_LLM_URL})"
  fi
fi

echo "Ratchet running: https://localhost:${PORT} (dev auth as dev@localhost)"
if [ -n "$TTS_URL" ]; then
  echo "TTS backend: ${TTS_URL}"
else
  echo "TTS: disabled (RATCHET_ENABLE_TTS=false and no RATCHET_TTS_BASE_URL)"
fi
echo "Accept the self-signed certificate warning; data in ${DATA_DIR}"
if [[ "$FORCE_BUILD" != "true" ]]; then
  echo "tip: pass --build to rebuild the ratchet/ratchet-sandbox images"
fi
