#!/usr/bin/env bash
# clean.sh — tear down the rootless podman dev stack started by `just podman-dev`
# (`deploy/podman/dev.sh`).
#
# Always removes the `ratchet` / `ratchet-phonon` / `ratchet-pod-*` containers
# and the `ratchet-net` (+ per-pod) networks. By default it also wipes the
# instance data (.ratchet-data-podman/), the Phonon model cache
# (ratchet-phonon-cache volume) and the Pod workspace volumes (ratchet-ws-*);
# pass --keep-data to keep those so `just podman-dev` can resume the same
# instance.
#
# The prod Quadlet stack shares the ratchet/ratchet-phonon container names, the
# ratchet-net network and the ratchet-phonon-cache volume, so a full clean also
# tears those down if they are running (use `just podman-uninstall` for the
# prod units themselves; this never touches ~/.local/share/ratchet-podman).
set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
DATA_DIR="${RATCHET_DATA_DIR:-$REPO_ROOT/.ratchet-data-podman}"
NET="${RATCHET_NETWORK:-ratchet-net}"
PHONON_VOLUME="ratchet-phonon-cache"

KEEP_DATA="false"
ASSUME_YES="false"
for arg in "$@"; do
    case "$arg" in
        --keep-data) KEEP_DATA="true" ;;
        --yes|-y)    ASSUME_YES="true" ;;
        -h|--help)
            cat <<'EOF'
Usage: deploy/podman/clean.sh [--keep-data] [--yes]

Tear down the `just podman-dev` stack: the ratchet / ratchet-phonon /
ratchet-pod-* containers and the ratchet-net (+ per-pod) networks.

  --keep-data   keep the instance data (.ratchet-data-podman/), the Phonon
                model cache (ratchet-phonon-cache) and ratchet-ws-* Pod
                workspaces, so `just podman-dev` resumes the same instance.
  --yes, -y     do not prompt before the destructive full wipe.
EOF
            exit 0 ;;
        *) echo "clean.sh: unknown flag: $arg" >&2; exit 2 ;;
    esac
done

# The full wipe deletes data + workspaces + the model cache; confirm first so a
# cancelled run changes nothing. --keep-data is non-destructive, so it never asks.
if [[ "$KEEP_DATA" == "false" && "$ASSUME_YES" == "false" ]]; then
    printf 'This deletes the dev instance data (%s), the %s model cache and all ratchet-ws-* Pod workspaces.\n' "$DATA_DIR" "$PHONON_VOLUME"
    printf 'Proceed with the full wipe? [y/N]: '
    read -r ans || ans=""
    if [[ "${ans,,}" != "y" && "${ans,,}" != "yes" ]]; then
        echo "Canceled."
        exit 2
    fi
fi

echo "==> Tearing down the podman dev stack..."

# Containers: control plane, phonon, and any pods.
mapfile -t ctrs < <(podman ps -a --format '{{.Names}}' | grep -E '^ratchet(-phonon|-pod-|$)' || true)
if [[ ${#ctrs[@]} -gt 0 ]]; then
    podman rm -f "${ctrs[@]}" >/dev/null
    echo "  removed containers: ${ctrs[*]}"
else
    echo "  no ratchet containers present"
fi

# Networks: the shared one and any per-pod networks (containers are gone, so
# these are free to remove).
mapfile -t nets < <(podman network ls --format '{{.Name}}' | grep -E "^${NET}(-pod-|$)" || true)
if [[ ${#nets[@]} -gt 0 ]]; then
    podman network rm "${nets[@]}" >/dev/null 2>&1 || true
    echo "  removed networks: ${nets[*]}"
else
    echo "  no ratchet networks present"
fi

if [[ "$KEEP_DATA" == "true" ]]; then
    echo "  kept: $DATA_DIR, $PHONON_VOLUME volume, ratchet-ws-* volumes"
else
    mapfile -t vols < <(podman volume ls -q | grep '^ratchet-ws-' || true)
    if [[ ${#vols[@]} -gt 0 ]]; then
        podman volume rm "${vols[@]}" >/dev/null
        echo "  removed volumes: ${vols[*]}"
    fi
    podman volume rm "$PHONON_VOLUME" >/dev/null 2>&1 || true
    rm -rf "$DATA_DIR"
    echo "  removed: $PHONON_VOLUME volume, $DATA_DIR"
fi

echo "==> Done. Run 'just podman-dev' to start fresh."