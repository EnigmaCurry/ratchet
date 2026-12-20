#!/usr/bin/env bash
# Rootless podman dev deployment of the Ratchet control plane
# (`just podman-run`):
#   * self-signed TLS (RATCHET_TLS_MODE=selfsigned), HTTPS on :8443
#   * dev auth (RATCHET_AUTH_MODE=dev, user dev@localhost)
#   * Pod sandboxes via the host's rootless podman socket
#     (RATCHET_CONTAINER_RUNTIME=podman)
#   * Gradium Phonon TTS (ptts-openai-server) in a sibling container, like
#     the Compose deployment. Set RATCHET_TTS_BASE_URL (http(s):// or ssh://)
#     to use an external backend instead, or RATCHET_ENABLE_TTS=false to run
#     without TTS.
# Builds the control plane and sandbox images on first run when missing.
# Re-runnable: replaces any existing "ratchet"/"ratchet-phonon" container;
# data persists in .ratchet-data-podman/ (SQLite DB, self-signed cert) and the
# ratchet-phonon volume (downloaded TTS model).
set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
DATA_DIR="${RATCHET_DATA_DIR:-$REPO_ROOT/.ratchet-data-podman}"
IMAGE="${RATCHET_IMAGE:-ratchet:latest}"
SANDBOX_IMAGE="${RATCHET_SANDBOX_IMAGE:-ratchet-sandbox:latest}"
PHONON_IMAGE="${RATCHET_PHONON_IMAGE:-ghcr.io/gradium-ai/ptts-openai-server:latest}"
NET="${RATCHET_NETWORK:-ratchet-net}"
PORT="${RATCHET_PORT:-8443}"
SOCK="/run/user/$(id -u)/podman/podman.sock"

# LLM endpoint: same bifrost instance as the OpenCode config.
LLM_BASE_URL="${RATCHET_LLM_BASE_URL:-https://bifrost.mrfusion-nvidia.rymcg.tech/v1}"
LLM_MODEL="${RATCHET_LLM_DEFAULT_MODEL:-mrfusion-llama-qwen4/qwen4-35b-a3b-abliterated-q8_0}"
if [ -z "${RATCHET_LLM_API_KEY:-}" ] && [ -r "$HOME/.config/opencode/bifrost-key" ]; then
  RATCHET_LLM_API_KEY="$(cat "$HOME/.config/opencode/bifrost-key")"
fi

mkdir -p "$DATA_DIR"

# Rootless podman API socket for the Pod sandboxes.
if [ ! -S "$SOCK" ]; then
  systemctl --user start podman.socket
  for _ in $(seq 25); do [ -S "$SOCK" ] && break; sleep 0.2; done
fi
if [ ! -S "$SOCK" ]; then
  echo "error: podman socket $SOCK did not come up" >&2
  exit 1
fi

# Build the control plane image on first run (same Dockerfile as `just docker-build`).
if ! podman image exists "$IMAGE"; then
  echo "building $IMAGE (podman build -f deploy/Dockerfile)..."
  podman build -f "$REPO_ROOT/deploy/Dockerfile" -t "$IMAGE" "$REPO_ROOT"
fi

# Build the Pod sandbox image on first run (same Dockerfile as `just sandbox-image`).
if ! podman image exists "$SANDBOX_IMAGE"; then
  echo "building $SANDBOX_IMAGE (podman build -f deploy/sandbox/Dockerfile)..."
  podman build -f "$REPO_ROOT/deploy/sandbox/Dockerfile" -t "$SANDBOX_IMAGE" "$REPO_ROOT/deploy/sandbox/"
fi

# Private network for the control plane + TTS containers (the default "podman"
# network has container-name DNS disabled on some hosts).
podman network exists "$NET" >/dev/null 2>&1 || podman network create "$NET" >/dev/null

# TTS backend: a Phonon (ptts-openai-server) container on $NET, the same
# service `just install` deploys via Compose. The downloaded model lives in a
# named volume so restarts do not re-fetch it. RATCHET_TTS_BASE_URL overrides
# with an external backend (http(s):// or ssh://); RATCHET_ENABLE_TTS=false
# disables TTS entirely.
TTS_URL="${RATCHET_TTS_BASE_URL:-}"
if [ "${RATCHET_ENABLE_TTS:-true}" != "false" ] && [ -z "$TTS_URL" ]; then
  podman rm -f ratchet-phonon >/dev/null 2>&1 || true
  podman run -d --name ratchet-phonon \
    --network "$NET" \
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

podman run -d --name ratchet \
  --userns=keep-id \
  --user "$(id -u):$(id -g)" \
  --network "$NET" \
  -p "127.0.0.1:${PORT}:8443" \
  -v "${DATA_DIR}:/data" \
  -v "${SOCK}:/run/podman/podman.sock" \
  --device /dev/fuse \
  -e RATCHET_LISTEN_ADDR=:8443 \
  -e RATCHET_TLS_MODE=selfsigned \
  -e RATCHET_DATA_DIR=/data \
  -e RATCHET_DOCKER_HOST=unix:///run/podman/podman.sock \
  -e RATCHET_CONTAINER_RUNTIME=podman \
  -e RATCHET_SANDBOX_IMAGE="$SANDBOX_IMAGE" \
  -e RATCHET_AUTH_MODE=dev \
  -e RATCHET_DEV_USER=dev@localhost \
  -e RATCHET_LLM_BASE_URL="$LLM_BASE_URL" \
  -e RATCHET_LLM_API_KEY="${RATCHET_LLM_API_KEY:-}" \
  -e RATCHET_LLM_DEFAULT_MODEL="$LLM_MODEL" \
  "${TTS_ARGS[@]}" \
  "$IMAGE"

echo "Ratchet running: https://localhost:${PORT} (dev auth as dev@localhost)"
if [ -n "$TTS_URL" ]; then
  echo "TTS backend: ${TTS_URL}"
else
  echo "TTS: disabled (RATCHET_ENABLE_TTS=false and no RATCHET_TTS_BASE_URL)"
fi
echo "Accept the self-signed certificate warning; data in ${DATA_DIR}"