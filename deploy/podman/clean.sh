#!/usr/bin/env bash
# clean.sh — tear down the rootless podman dev stack started by `just podman-dev`
# (`deploy/podman/dev.sh`).
#
# Always removes the `ratchet` / `ratchet-phonon` containers, the `ratchet-net`
# network, and this instance's Pod containers (ratchet-pod/-fw/-crypt/-du) and
# per-Pod networks. By default it also wipes the instance data
# (.ratchet-data-podman/), the Phonon model cache (ratchet-phonon-cache volume)
# and this instance's Pod workspace volumes and extra-packages images
# (ratchet-pod-img-*, by label only); pass --keep-data to keep those so
# `just podman-dev` can resume the same instance.
#
# "This instance's" is decided by the label ratchet.instance=<id> that the
# control plane puts on every Pod container, volume and network it creates
# (<id> is the one this stack keeps in $DATA_DIR/instance-id; the environment
# is not consulted, so a RATCHET_INSTANCE_ID shared through the repo .env can
# never point it at another stack). Resources made before that label existed
# are found by their exact names, computed from the Pods in the instance's
# database (needs sqlite3); an unlabelled workspace volume still used by a
# container this run does not remove is kept. Nothing is ever selected by a
# name prefix alone, so other instances' and test runs' resources on the same
# host are left alone; neither is an unlabelled name the production Quadlet
# stack's own database also derives. It refuses to run when its id is the
# production stack's, when its data dir and prod's contain one another, and
# (for the full wipe) when the data dir is /, $HOME or a parent of it, or
# does not look like a Ratchet data dir.
#
# The prod Quadlet stack shares the ratchet/ratchet-phonon container names, the
# ratchet-net network and the ratchet-phonon-cache volume. A fixed-name
# container that Quadlet manages (it carries the PODMAN_SYSTEMD_UNIT label) is
# never removed, and when a prod stack is installed (its data dir or Quadlet
# units exist) the ratchet-net network and the Phonon model cache are kept
# too; use `just podman-uninstall` for the prod units themselves. The dev
# stacks of all checkouts share those names as well: when the ratchet container
# mounts another data directory than $DATA_DIR at /data, it, the Phonon
# container, the network and the model cache are that stack's and are kept.
# The ratchet-socket-proxy container and the ratchet-control network are removed
# only together with a ratchet container that is this checkout's. While the
# ratchet container's labels or mounts cannot be read, the full wipe refuses: it
# could be running on the data to be deleted. This never
# touches ~/.local/share/ratchet-podman.
set -euo pipefail
unset CDPATH # it could send a relative cd elsewhere

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
ENGINE=(podman)
# shellcheck source=deploy/lib/pod-resources.sh
source "$REPO_ROOT/deploy/lib/pod-resources.sh"
DATA_DIR="${RATCHET_DATA_DIR:-$REPO_ROOT/.ratchet-data-podman}"
pr_resolve_data
DB_PATH="$DATA_DIR/ratchet.db"
NET="${RATCHET_NETWORK:-ratchet-net}"
CONTROL_NET="${RATCHET_CONTROL_NETWORK:-ratchet-control}"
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

Tear down the `just podman-dev` stack: the ratchet / ratchet-phonon
containers, the ratchet-net network, and this instance's Pod containers
(ratchet-pod/-fw/-crypt/-du) and per-Pod networks. A ratchet / ratchet-phonon
container managed by the production Quadlet stack is never removed, and while
a production stack is installed the ratchet-net network and the
ratchet-phonon-cache volume are kept. So are all of these when the ratchet container is another checkout's dev
stack (it mounts another data directory). The ratchet-socket-proxy container
and the ratchet-control network go only with this checkout's own ratchet
container; without one they are kept, and named. When the ratchet container
cannot be read, the full wipe refuses: it could be running on that data.

  --keep-data   keep the instance data (.ratchet-data-podman/), the Phonon
                model cache (ratchet-phonon-cache) and this instance's Pod
                workspace volumes and extra-packages images, so `just podman-dev` resumes the same
                instance.
  --yes, -y     do not prompt before the destructive full wipe.

Pod resources are selected by the label ratchet.instance=<id>, where <id> is
the contents of $DATA_DIR/instance-id (RATCHET_INSTANCE_ID is ignored here).
Resources made before that label existed are found by their exact names from
the Pods in the instance database (needs sqlite3); an unlabelled workspace
volume that a container outside this run still uses is kept. Resources
leaked by Pods that were deleted before the label existed are not found;
remove those by hand. Other instances' resources on this host are never
touched, nor are unlabelled names the production Quadlet stack's database
also derives. It refuses to run against the production stack's instance id
or a data directory that contains or sits inside prod's, and refuses to wipe
/, $HOME (or a parent of it) or a directory with neither an instance-id nor a
ratchet.db.
EOF
            exit 0 ;;
        *) echo "clean.sh: unknown flag: $arg" >&2; exit 2 ;;
    esac
done

# The instance id: this stack's own $DATA_DIR/instance-id, with the control
# plane's format check, so it is safe in a label filter. RATCHET_INSTANCE_ID is
# deliberately not used: the Justfile loads the repo .env, which every stack
# started from this checkout reads, so an id there would be shared.
if ! INSTANCE_ID="$(pr_read_id "$DATA_DIR" 2>&1)"; then
    echo "clean.sh: $INSTANCE_ID" >&2
    exit 1
fi
env_id="$(pr_trim "${RATCHET_INSTANCE_ID:-}")"
if [[ -n "$env_id" && "$env_id" != "$INSTANCE_ID" ]]; then
    echo "  ignoring RATCHET_INSTANCE_ID ($env_id): clean.sh uses this stack's own $DATA_DIR/instance-id"
fi

# The production Quadlet stack (deploy/podman/install.sh): its data directory
# is the /data bind mount in its ratchet.container unit, else
# RATCHET_PODMAN_DATA_DIR, else install.sh's default. Refuse to clean with its
# instance id (which would select its Pods and workspaces) or its data dir.
QUADLET_UNIT="${XDG_CONFIG_HOME:-$HOME/.config}/containers/systemd/ratchet.container"
PROD_ENV_FILE="${XDG_CONFIG_HOME:-$HOME/.config}/ratchet/ratchet.env"
prod_data_dirs() {
    pr_quadlet_data_dirs "$QUADLET_UNIT"
    if [[ -n "${RATCHET_PODMAN_DATA_DIR:-}" ]]; then
        printf '%s\n' "$RATCHET_PODMAN_DATA_DIR"
    fi
    printf '%s\n' "$HOME/.local/share/ratchet-podman/data"
}
refuse_prod() {
    echo "clean.sh: $1; refusing to touch the production stack (use 'just podman-uninstall' for that)" >&2
    exit 1
}
prod_reals=()
while IFS= read -r pdir; do
    [[ -n "$pdir" && -d "$pdir" ]] || continue
    prod_real="$(pr_real "$pdir")"
    prod_reals+=("$prod_real")
    if [[ -n "$DATA_REAL" ]] && pr_nested "$prod_real" "$DATA_REAL"; then
        refuse_prod "$DATA_LABEL and the production stack's data directory $pdir contain one another"
    fi
    if [[ -n "$INSTANCE_ID" && -r "$pdir/instance-id" && "$(pr_trim "$(<"$pdir/instance-id")")" == "$INSTANCE_ID" ]]; then
        refuse_prod "instance id $INSTANCE_ID is the production stack's ($pdir/instance-id)"
    fi
done < <(prod_data_dirs)
if [[ -n "$INSTANCE_ID" && -r "$PROD_ENV_FILE" ]]; then
    while IFS= read -r line || [[ -n "$line" ]]; do
        [[ "$line" == RATCHET_INSTANCE_ID=* ]] || continue
        v="$(pr_trim "${line#RATCHET_INSTANCE_ID=}")"
        v="${v#[\"\']}"
        v="${v%[\"\']}"
        if [[ "$v" == "$INSTANCE_ID" ]]; then
            refuse_prod "instance id $INSTANCE_ID is the production stack's ($PROD_ENV_FILE)"
        fi
    done < "$PROD_ENV_FILE"
fi

# The full wipe ends in deleting $DATA_DIR: refuse a target that is not
# plainly a Ratchet data dir (/, $HOME or one of its ancestors, or a non-empty
# dir with neither an instance-id nor a ratchet.db), so a stray
# RATCHET_DATA_DIR in the repo .env cannot delete something else.
if [[ "$KEEP_DATA" == "false" ]]; then
    why="$(pr_unsafe_wipe "$DATA_REAL")"
    if [[ -n "$why" ]]; then
        echo "clean.sh: refusing to wipe $DATA_LABEL: $why" >&2
        exit 1
    fi
fi

# The full wipe deletes data + workspaces + the model cache; confirm first so a
# cancelled run changes nothing. --keep-data is non-destructive, so it never asks.
if [[ "$KEEP_DATA" == "false" && "$ASSUME_YES" == "false" ]]; then
    printf "This deletes the dev instance data (%s), the %s model cache and this instance's Pod workspaces and images.\n" "$DATA_LABEL" "$PHONON_VOLUME"
    printf 'Proceed with the full wipe? [y/N]: '
    read -r ans || ans=""
    if [[ "${ans,,}" != "y" && "${ans,,}" != "yes" ]]; then
        echo "Canceled."
        exit 2
    fi
fi

echo "==> Tearing down the podman dev stack..."

# The production stack's own legacy names are never taken by name.
for prod_real in "${prod_reals[@]}"; do
    pr_protect_db "$prod_real/ratchet.db" "the production stack"
done
pr_select "$INSTANCE_ID" "$DB_PATH"
# The full wipe takes the instance id, which is all that tells the images'
# owner, so select them now and stop if anything could not be listed.
if [[ "$KEEP_DATA" == "false" ]]; then
    pr_select_images "$INSTANCE_ID"
    if ! pr_lists_ok clean false; then exit 1; fi
else
    # --keep-data keeps the volumes anyway: one whose labels cannot be read is
    # not a leftover.
    left=("${PR_LEFT[@]}")
    PR_LEFT=()
    for l in "${left[@]}"; do [[ "$l" == "unsure volume "* ]] || PR_LEFT+=("$l"); done
fi

# The fixed-name stack pieces, which the prod Quadlet stack uses too: never a
# container Quadlet manages, and not prod's network while prod is installed.
QUADLET_DIR="$(dirname "$QUADLET_UNIT")"
PROD_INSTALLED="false"
if [[ ${#prod_reals[@]} -gt 0 || -e "$QUADLET_UNIT" || -e "$QUADLET_DIR/ratchet-phonon.container" || -e "$QUADLET_DIR/ratchet.network" ]]; then
    PROD_INSTALLED="true"
fi
# The dev stacks of all checkouts share these names too: the control plane's
# /data mount tells whose it is, and the rest go with it.
OTHER_DEV="false"
OWN_DEV="false" # the ratchet container is this checkout's
for name in ratchet ratchet-phonon; do
    pr_exists container "$name" || continue
    dev_dir=""
    if ! unit="$(pr_label_of container "$name" PODMAN_SYSTEMD_UNIT)" ||
        { [[ -z "$unit" && "$name" == ratchet ]] && ! dev_dir="$(pr_data_mount ratchet)"; }; then
        if [[ "$name" == ratchet && "$KEEP_DATA" == "false" ]]; then
            echo "clean.sh: cannot read the labels or mounts of container ratchet, so it could be running on $DATA_LABEL; refusing the full wipe. Nothing was removed. Try again, remove that container first if it is this checkout's (podman rm -f ratchet), or keep the data with --keep-data." >&2
            exit 1
        fi
        pr_unreadable container "$name"
        OTHER_DEV="true"
    elif [[ -n "$unit" ]]; then
        echo "  keeping container $name: it is the production stack's (Quadlet unit $unit)"
    elif [[ "$name" == ratchet ]] && ! pr_same_dir "$dev_dir" "$DATA_DIR"; then
        echo "  keeping container $name: another dev stack's, with its data in ${dev_dir:-an unknown place}, not $DATA_DIR (clean that one from its own checkout, or with RATCHET_DATA_DIR)"
        OTHER_DEV="true"
    elif [[ "$OTHER_DEV" == "true" ]]; then
        echo "  keeping container $name: it goes with that ratchet container"
    else
        PR_CTRS+=("$name")
        if [[ "$name" == ratchet ]]; then OWN_DEV="true"; fi
    fi
done
# The socket proxy and its network carry nothing that tells whose they are:
# they go only with this checkout's own ratchet container, which dev.sh starts
# together with them.
if pr_exists container ratchet-socket-proxy; then
    if ! unit="$(pr_label_of container ratchet-socket-proxy PODMAN_SYSTEMD_UNIT)"; then
        pr_unreadable container ratchet-socket-proxy
        OWN_DEV="false"
    elif [[ -n "$unit" ]]; then
        echo "  keeping container ratchet-socket-proxy: it is the production stack's (Quadlet unit $unit)"
        OWN_DEV="false"
    elif [[ "$OWN_DEV" == "true" ]]; then
        PR_CTRS+=(ratchet-socket-proxy)
    else
        echo "  keeping container ratchet-socket-proxy: without this checkout's ratchet container nothing tells whose it is; by hand: podman rm -f ratchet-socket-proxy"
    fi
fi
if pr_exists network "$CONTROL_NET"; then
    if [[ "$PROD_INSTALLED" == "true" && "$CONTROL_NET" == "ratchet-control" ]]; then
        echo "  keeping network $CONTROL_NET: the production Quadlet stack uses it"
    elif [[ "$OWN_DEV" == "true" ]]; then
        PR_NETS+=("$CONTROL_NET")
    else
        echo "  keeping network $CONTROL_NET: it goes with the ratchet-socket-proxy and ratchet containers"
    fi
fi
if pr_exists network "$NET"; then
    if [[ "$PROD_INSTALLED" == "true" && "$NET" == "ratchet-net" ]]; then
        echo "  keeping network $NET: the production Quadlet stack uses it"
    elif [[ "$OTHER_DEV" == "true" ]]; then
        echo "  keeping network $NET: the stack kept above uses it"
    else
        PR_NETS+=("$NET")
    fi
fi

# An unlabelled volume still used by a container this run does not remove
# belongs to someone else (only matters when volumes are removed).
if [[ "$KEEP_DATA" == "false" ]]; then pr_settle_legacy_vols; fi
mapfile -t ctrs < <(printf '%s\n' "${PR_CTRS[@]}" | pr_dedup)
mapfile -t nets < <(printf '%s\n' "${PR_NETS[@]}" | pr_dedup)
mapfile -t vols < <(printf '%s\n' "${PR_VOLS[@]}" | pr_dedup)

# Containers first (pr_rm_containers: the control plane, then the Pods'
# helpers, Pods and firewall sidecars in dependency order).
if [[ ${#ctrs[@]} -gt 0 ]]; then
    pr_rm_containers "${ctrs[@]}"
    echo "  removing containers: ${ctrs[*]}"
else
    echo "  no ratchet containers present"
fi

# Networks: the shared one and this instance's per-Pod networks (containers
# are gone, so these are free to remove).
if [[ ${#nets[@]} -gt 0 ]]; then
    pr_rm network "${nets[@]}"
    echo "  removing networks: ${nets[*]}"
else
    echo "  no ratchet networks present"
fi

if [[ "$KEEP_DATA" == "true" ]]; then
    echo "  kept: $DATA_DIR, $PHONON_VOLUME volume, this instance's Pod workspace volumes and images"
else
    if [[ ${#vols[@]} -gt 0 ]]; then
        pr_rm volume "${vols[@]}"
        echo "  removing volumes: ${vols[*]}"
    fi
    pr_rm image "${PR_IMGS[@]}"
    if [[ ${#PR_IMGS[@]} -gt 0 ]]; then echo "  removing images: ${PR_IMGS[*]}"; fi
    if [[ "$PROD_INSTALLED" == "true" ]]; then
        echo "  keeping the $PHONON_VOLUME volume: the production Quadlet stack uses it"
    elif [[ "$OTHER_DEV" == "true" ]]; then
        echo "  keeping the $PHONON_VOLUME volume: the stack kept above uses it"
    else
        podman volume rm "$PHONON_VOLUME" >/dev/null 2>&1 || true
        echo "  removing: $PHONON_VOLUME volume"
    fi
    echo "  removing: $DATA_LABEL"
    pr_wipe_data
fi

if ! pr_report_left; then
    echo "==> Done, except for the resources above." >&2
    exit 1
fi
echo "==> Done. Run 'just podman-dev' to start fresh."
