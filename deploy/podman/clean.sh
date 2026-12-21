#!/usr/bin/env bash
# clean.sh — tear down the rootless podman dev stack started by `just podman-dev`
# (`deploy/podman/dev.sh`).
#
# Always removes the `ratchet` / `ratchet-phonon` containers, the `ratchet-net`
# network, and this instance's Pod containers (ratchet-pod/-fw/-crypt/-du) and
# per-Pod networks. By default it also wipes the instance data
# (.ratchet-data-podman/), the Phonon model cache (ratchet-phonon-cache volume)
# and this instance's Pod workspace volumes; pass --keep-data to keep those so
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
# ratchet-net network and the ratchet-phonon-cache volume, so a full clean also
# tears those down if they are running (use `just podman-uninstall` for the
# prod units themselves; this never touches ~/.local/share/ratchet-podman).
set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
DATA_DIR="${RATCHET_DATA_DIR:-$REPO_ROOT/.ratchet-data-podman}"
DB_PATH="$DATA_DIR/ratchet.db"
NET="${RATCHET_NETWORK:-ratchet-net}"
PHONON_VOLUME="ratchet-phonon-cache"
INSTANCE_LABEL="ratchet.instance"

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
(ratchet-pod/-fw/-crypt/-du) and per-Pod networks.

  --keep-data   keep the instance data (.ratchet-data-podman/), the Phonon
                model cache (ratchet-phonon-cache) and this instance's Pod
                workspace volumes, so `just podman-dev` resumes the same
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

# trim S — S without leading and trailing whitespace (Go's strings.TrimSpace).
trim() {
    local s="$1"
    s="${s#"${s%%[![:space:]]*}"}"
    s="${s%"${s##*[![:space:]]}"}"
    printf '%s' "$s"
}

# The instance id: this stack's own $DATA_DIR/instance-id, with the control
# plane's format check, so it is safe in a label filter. RATCHET_INSTANCE_ID is
# deliberately not used: the Justfile loads the repo .env, which every stack
# started from this checkout reads, so an id there would be shared.
INSTANCE_ID=""
if [[ -r "$DATA_DIR/instance-id" ]]; then
    INSTANCE_ID="$(trim "$(<"$DATA_DIR/instance-id")")"
fi
if [[ -n "$INSTANCE_ID" && ! "$INSTANCE_ID" =~ ^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$ ]]; then
    echo "clean.sh: malformed instance id '$INSTANCE_ID' in $DATA_DIR/instance-id; refusing to select by it" >&2
    exit 1
fi
env_id="$(trim "${RATCHET_INSTANCE_ID:-}")"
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
    local line src
    if [[ -r "$QUADLET_UNIT" ]]; then
        while IFS= read -r line || [[ -n "$line" ]]; do
            case "$line" in
                Volume=*:/data|Volume=*:/data:*)
                    src="${line#Volume=}"
                    src="${src%%:/data*}"
                    printf '%s\n' "${src//%h/$HOME}" ;;
            esac
        done < "$QUADLET_UNIT"
    fi
    if [[ -n "${RATCHET_PODMAN_DATA_DIR:-}" ]]; then
        printf '%s\n' "$RATCHET_PODMAN_DATA_DIR"
    fi
    printf '%s\n' "$HOME/.local/share/ratchet-podman/data"
}
refuse_prod() {
    echo "clean.sh: $1; refusing to touch the production stack (use 'just podman-uninstall' for that)" >&2
    exit 1
}
# nested A B — true when physical paths A and B are equal or one contains the
# other (compared on a path-component boundary).
nested() { [[ "${1%/}/" == "${2%/}/"* || "${2%/}/" == "${1%/}/"* ]]; }
data_real=""
if [[ -d "$DATA_DIR" ]]; then data_real="$(cd "$DATA_DIR" && pwd -P)"; fi
prod_reals=()
while IFS= read -r pdir; do
    [[ -n "$pdir" && -d "$pdir" ]] || continue
    prod_real="$(cd "$pdir" && pwd -P)"
    prod_reals+=("$prod_real")
    if [[ -n "$data_real" ]] && nested "$prod_real" "$data_real"; then
        refuse_prod "$DATA_DIR and the production stack's data directory $pdir contain one another"
    fi
    if [[ -n "$INSTANCE_ID" && -r "$pdir/instance-id" && "$(trim "$(<"$pdir/instance-id")")" == "$INSTANCE_ID" ]]; then
        refuse_prod "instance id $INSTANCE_ID is the production stack's ($pdir/instance-id)"
    fi
done < <(prod_data_dirs)
if [[ -n "$INSTANCE_ID" && -r "$PROD_ENV_FILE" ]]; then
    while IFS= read -r line || [[ -n "$line" ]]; do
        [[ "$line" == RATCHET_INSTANCE_ID=* ]] || continue
        v="$(trim "${line#RATCHET_INSTANCE_ID=}")"
        v="${v#[\"\']}"
        v="${v%[\"\']}"
        if [[ "$v" == "$INSTANCE_ID" ]]; then
            refuse_prod "instance id $INSTANCE_ID is the production stack's ($PROD_ENV_FILE)"
        fi
    done < "$PROD_ENV_FILE"
fi

# The full wipe ends in rm -rf "$DATA_DIR": refuse a target that is not
# plainly a Ratchet data dir (/, $HOME or one of its ancestors, or a non-empty
# dir with neither an instance-id nor a ratchet.db), so a stray
# RATCHET_DATA_DIR in the repo .env cannot delete something else.
if [[ "$KEEP_DATA" == "false" && -n "$data_real" ]]; then
    home_real="$(cd "$HOME" 2>/dev/null && pwd -P || printf '%s' "$HOME")"
    if [[ "$data_real" == "/" || "${home_real%/}/" == "${data_real%/}/"* ]]; then
        echo "clean.sh: refusing to wipe $DATA_DIR: it is / or your home directory or one of its parents" >&2
        exit 1
    fi
    shopt -s nullglob dotglob
    entries=("$DATA_DIR"/*)
    shopt -u nullglob dotglob
    if [[ ! -e "$DATA_DIR/instance-id" && ! -e "$DATA_DIR/ratchet.db" && ${#entries[@]} -gt 0 ]]; then
        echo "clean.sh: refusing to wipe $DATA_DIR: it has neither an instance-id nor a ratchet.db, so it does not look like a Ratchet data dir" >&2
        exit 1
    fi
fi

# The full wipe deletes data + workspaces + the model cache; confirm first so a
# cancelled run changes nothing. --keep-data is non-destructive, so it never asks.
if [[ "$KEEP_DATA" == "false" && "$ASSUME_YES" == "false" ]]; then
    printf "This deletes the dev instance data (%s), the %s model cache and this instance's Pod workspaces.\n" "$DATA_DIR" "$PHONON_VOLUME"
    printf 'Proceed with the full wipe? [y/N]: '
    read -r ans || ans=""
    if [[ "${ans,,}" != "y" && "${ans,,}" != "yes" ]]; then
        echo "Canceled."
        exit 2
    fi
fi

echo "==> Tearing down the podman dev stack..."

ctrs=()
nets=()
vols=()
legacy_vols=() # unlabelled workspace volumes matched by name only

# Labelled resources (made since the control plane labels them).
if [[ -n "$INSTANCE_ID" ]]; then
    filter="label=${INSTANCE_LABEL}=${INSTANCE_ID}"
    mapfile -t -O "${#ctrs[@]}" ctrs < <(podman ps -a --filter "$filter" --format '{{.Names}}')
    mapfile -t -O "${#nets[@]}" nets < <(podman network ls --filter "$filter" --format '{{.Name}}')
    mapfile -t -O "${#vols[@]}" vols < <(podman volume ls --filter "$filter" --format '{{.Name}}')
else
    echo "  no instance id ($DATA_DIR/instance-id): skipping labelled Pod resources"
fi

# The instance label a network or volume carries, or "" if none.
instance_label_of() { # network|volume NAME
    podman "$1" inspect --format "{{index .Labels \"${INSTANCE_LABEL}\"}}" "$2" 2>/dev/null || true
}
container_instance_label() { # NAME
    podman container inspect --format "{{index .Config.Labels \"${INSTANCE_LABEL}\"}}" "$1" 2>/dev/null || true
}
# Take a legacy resource only if it carries no instance label or ours.
ours_or_unlabelled() { [[ -z "$1" || "$1" == "<no value>" || "$1" == "$INSTANCE_ID" ]]; }

# Only rows whose fields are all plain [A-Za-z0-9._-] reach the shell, so a
# newline or separator inside a slug cannot forge a record (older sqlite3
# prints control characters raw). \x1f separates the fields: a tab is IFS
# whitespace, so read would merge the two tabs around an empty owner and
# shift the slug.
PLAIN_SQL="id NOT GLOB '*[^A-Za-z0-9._-]*' AND owner_user_id NOT GLOB '*[^A-Za-z0-9._-]*' AND slug NOT GLOB '*[^A-Za-z0-9._-]*'"
# pod_keys DB — print podResourceKey of each plain Pod in DB, one a line (the
# slug, plus "-" and the first 8 hex of sha256(id) when the Pod has an owner);
# fails when the database cannot be read.
pod_keys() {
    local rows pod_id owner slug key
    rows="$(sqlite3 -readonly -separator $'\x1f' "$1" "SELECT id, owner_user_id, slug FROM pods WHERE $PLAIN_SQL;")" || return 1
    while IFS=$'\x1f' read -r pod_id owner slug; do
        [[ -n "$pod_id$owner$slug" ]] || continue
        if [[ ! "$slug" =~ ^[A-Za-z0-9][A-Za-z0-9._-]*$ ]]; then
            echo "  skipping a Pod with an unexpected slug in $1" >&2
            continue
        fi
        key="$slug"
        if [[ -n "$owner" && -n "$pod_id" ]]; then
            key="$slug-$(printf '%s' "$pod_id" | sha256sum | cut -c1-8)"
        fi
        printf '%s\n' "$key"
    done <<< "$rows"
}

# prod_pod_keys DB — pod_keys for the production database, filtered on the
# slug only: an owned Pod's id is hashed, so any id is safe and an odd one must
# not hide a twin. sqlite3 decides whether the Pod is owned (owner and id
# non-blank, as podResourceKey trims them) and hands over the id as hex, so
# no raw id or owner reaches the shell; the hash is over the untrimmed id.
prod_pod_keys() {
    local ws rows slug idhex esc i key
    ws="' '||char(9)||char(10)||char(11)||char(12)||char(13)"
    rows="$(sqlite3 -readonly -separator $'\x1f' "$1" "SELECT slug, CASE WHEN trim(owner_user_id, $ws) <> '' AND trim(id, $ws) <> '' THEN hex(id) ELSE '' END FROM pods WHERE slug NOT GLOB '*[^A-Za-z0-9._-]*';")" || return 1
    while IFS=$'\x1f' read -r slug idhex; do
        [[ "$slug" =~ ^[A-Za-z0-9][A-Za-z0-9._-]*$ && "$idhex" =~ ^([0-9A-F]{2})*$ ]] || continue
        key="$slug"
        if [[ -n "$idhex" ]]; then
            esc=""
            for ((i = 0; i < ${#idhex}; i += 2)); do esc+="\\x${idhex:i:2}"; done
            # shellcheck disable=SC2059 # esc is \xHH escapes built from hex digits only
            key="$slug-$(printf "$esc" | sha256sum | cut -c1-8)"
        fi
        printf '%s\n' "$key"
    done <<< "$rows"
}

# The production stack's own legacy names: an ownerless Pod's key is just its
# slug, so prod and this instance can derive the same unlabelled names.
# Those are never taken by name here. When a production database exists but
# cannot be read, name-only selection is skipped altogether.
declare -A prod_legacy=()
prod_legacy_ok="true"
for prod_real in "${prod_reals[@]}"; do
    [[ -f "$prod_real/ratchet.db" ]] || continue
    if ! command -v sqlite3 >/dev/null 2>&1; then
        continue # no sqlite3: the name-only step below is skipped anyway
    fi
    if ! prod_keys="$(prod_pod_keys "$prod_real/ratchet.db" 2>/dev/null)"; then
        prod_legacy_ok="false"
        continue
    fi
    while IFS= read -r k; do
        [[ -n "$k" ]] || continue
        for part in crypt du fw pod net ws; do prod_legacy["ratchet-$part-$k"]=1; done
    done <<< "$prod_keys"
done
# prod_twin NAME LABEL — true, saying so, when NAME is unlabelled and also a
# name the production stack's database derives.
prod_twin() {
    [[ -z "$2" || "$2" == "<no value>" ]] || return 1
    [[ -n "${prod_legacy[$1]:-}" ]] || return 1
    echo "  keeping unlabelled $1: the production stack's database derives the same name"
}

# Unlabelled resources made before the label existed: exact names computed
# from this instance's Pods (podResourceKey: the slug, plus "-" and the first
# 8 hex of sha256(id) when the Pod has an owner). A resource that carries
# another instance's label is never taken.
if [[ ! -f "$DB_PATH" ]]; then
    echo "  no instance database ($DB_PATH): skipping unlabelled Pod resources"
elif ! command -v sqlite3 >/dev/null 2>&1; then
    echo "  sqlite3 not found: skipping unlabelled Pod resources made before the ${INSTANCE_LABEL} label (install sqlite3 to remove those too)"
elif [[ "$prod_legacy_ok" != "true" ]]; then
    echo "  the production stack's database cannot be read: skipping unlabelled Pod resources (they could be the production stack's)"
else
    odd="$(sqlite3 -readonly "$DB_PATH" "SELECT count(*) FROM pods WHERE NOT ($PLAIN_SQL);")"
    if [[ "$odd" != "0" ]]; then
        echo "  skipping $odd Pod(s) in $DB_PATH whose id, owner or slug has characters outside A-Z a-z 0-9 . _ -"
    fi
    my_keys="$(pod_keys "$DB_PATH")"
    while IFS= read -r key; do
        [[ -n "$key" ]] || continue
        for name in "ratchet-crypt-$key" "ratchet-du-$key" "ratchet-fw-$key" "ratchet-pod-$key"; do
            if podman container exists "$name" 2>/dev/null; then
                label="$(container_instance_label "$name")"
                if ours_or_unlabelled "$label" && ! prod_twin "$name" "$label"; then
                    ctrs+=("$name")
                fi
            fi
        done
        name="ratchet-net-$key"
        if podman network exists "$name" 2>/dev/null; then
            label="$(instance_label_of network "$name")"
            if ours_or_unlabelled "$label" && ! prod_twin "$name" "$label"; then
                nets+=("$name")
            fi
        fi
        name="ratchet-ws-$key"
        if podman volume exists "$name" 2>/dev/null; then
            label="$(instance_label_of volume "$name")"
            if [[ "$label" == "$INSTANCE_ID" && -n "$label" ]]; then
                vols+=("$name")
            elif ours_or_unlabelled "$label" && ! prod_twin "$name" "$label"; then
                legacy_vols+=("$name")
            fi
        fi
    done <<< "$my_keys"
fi

# The fixed-name stack pieces, as before.
for name in ratchet ratchet-phonon; do
    if podman container exists "$name" 2>/dev/null; then ctrs+=("$name"); fi
done
if podman network exists "$NET" 2>/dev/null; then nets+=("$NET"); fi

# De-duplicate, keeping order.
dedup() { awk 'NF && !seen[$0]++'; }
mapfile -t ctrs < <(printf '%s\n' "${ctrs[@]}" | dedup)
mapfile -t nets < <(printf '%s\n' "${nets[@]}" | dedup)
mapfile -t vols < <(printf '%s\n' "${vols[@]}" | dedup)

# An unlabelled volume is matched by name only, and two instances can compute
# the same name (an ownerless Pod's key is just its slug). Keep one that a
# container this run does not remove still uses: it belongs to someone else.
if [[ "$KEEP_DATA" == "false" ]]; then
    for v in "${legacy_vols[@]}"; do
        foreign=""
        while IFS= read -r user; do
            [[ -n "$user" ]] || continue
            if ! printf '%s\n' "${ctrs[@]}" | awk -v u="$user" '$0 == u { f = 1 } END { exit !f }'; then
                foreign="$user"
                break
            fi
        done < <(podman ps -a --filter "volume=$v" --format '{{.Names}}')
        if [[ -n "$foreign" ]]; then
            echo "  keeping unlabelled volume $v: still used by container $foreign, which is not this instance's"
        else
            vols+=("$v")
        fi
    done
    mapfile -t vols < <(printf '%s\n' "${vols[@]}" | dedup)
fi

# Containers first: the ratchet control plane before anything else, so it
# cannot recreate a helper or restart a Pod mid-teardown; then the control
# plane's own teardown order: the crypt and volume-usage helpers, then the
# Pods and the rest, then the firewall sidecars. Podman refuses to remove a container another one depends on: a
# crypt helper shares its Pod's PID namespace, and a Pod shares its firewall
# sidecar's network namespace.
if [[ ${#ctrs[@]} -gt 0 ]]; then
    control=()
    first=()
    middle=()
    last=()
    for c in "${ctrs[@]}"; do
        case "$c" in
            ratchet) control+=("$c") ;;
            ratchet-crypt-*|ratchet-du-*) first+=("$c") ;;
            ratchet-fw-*) last+=("$c") ;;
            *) middle+=("$c") ;;
        esac
    done
    if [[ ${#control[@]} -gt 0 ]]; then podman rm -f "${control[@]}" >/dev/null; fi
    if [[ ${#first[@]} -gt 0 ]]; then podman rm -f "${first[@]}" >/dev/null; fi
    if [[ ${#middle[@]} -gt 0 ]]; then podman rm -f "${middle[@]}" >/dev/null; fi
    if [[ ${#last[@]} -gt 0 ]]; then podman rm -f "${last[@]}" >/dev/null; fi
    echo "  removed containers: ${ctrs[*]}"
else
    echo "  no ratchet containers present"
fi

# Networks: the shared one and this instance's per-Pod networks (containers
# are gone, so these are free to remove).
if [[ ${#nets[@]} -gt 0 ]]; then
    podman network rm "${nets[@]}" >/dev/null 2>&1 || true
    echo "  removed networks: ${nets[*]}"
else
    echo "  no ratchet networks present"
fi

if [[ "$KEEP_DATA" == "true" ]]; then
    echo "  kept: $DATA_DIR, $PHONON_VOLUME volume, this instance's Pod workspace volumes"
else
    if [[ ${#vols[@]} -gt 0 ]]; then
        podman volume rm "${vols[@]}" >/dev/null
        echo "  removed volumes: ${vols[*]}"
    fi
    podman volume rm "$PHONON_VOLUME" >/dev/null 2>&1 || true
    rm -rf "$DATA_DIR"
    echo "  removed: $PHONON_VOLUME volume, $DATA_DIR"
fi

echo "==> Done. Run 'just podman-dev' to start fresh."
