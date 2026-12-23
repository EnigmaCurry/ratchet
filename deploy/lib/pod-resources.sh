# shellcheck shell=bash
# pod-resources.sh — select one Ratchet instance's Pod resources (containers,
# per-Pod networks, workspace volumes, extra-packages images) on a container
# engine, for the scripts that tear an instance down: deploy/podman/clean.sh
# and scripts/deploy.sh.
# Sourced, not run.
#
# A resource is the instance's when it carries the label
# ratchet.instance=<id> (the id in the instance's data dir, instance-id), or,
# for resources made before that label existed, when it is unlabelled and its
# exact name is derived from a Pod in the instance's database (needs
# sqlite3). Nothing is ever selected by a name prefix alone, nothing labelled
# for another instance is ever taken, and an unlabelled name that a protected
# stack's database also derives (pr_protect_db) is kept. Images are taken by
# the label only (pr_select_images).
#
# The caller sets ENGINE to the engine command (ENGINE=(podman), or
# ENGINE=(docker --context NAME)); the templates used work on both.

# An exported CDPATH could send a relative cd elsewhere, and makes it print.
unset CDPATH

POD_INSTANCE_LABEL="ratchet.instance"
ENGINE=("${ENGINE[@]:-podman}")

PR_CTRS=()        # containers to remove
PR_NETS=()        # networks to remove
PR_VOLS=()        # volumes to remove
PR_LEGACY_VOLS=() # unlabelled volumes matched by name only (see pr_settle_legacy_vols)
PR_IMGS=()        # extra-packages images to remove (see pr_select_images)
PR_ID=""          # the instance id pr_select was given
PR_UNLISTED=()    # kinds of resource the engine failed to list (see pr_lists_ok)
PR_LEFT=()        # "KIND NAME" of what could not be removed (see pr_report_left)
# When true, an unlabelled workspace volume of an ownerless Pod (named after
# the slug alone, which another stack can share) is not taken but listed in
# PR_SKIPPED_OWNERLESS; owned Pods' names carry a hash of the Pod id and stay
# selectable.
PR_SKIP_OWNERLESS_VOLS="false"
PR_SKIPPED_OWNERLESS=()
declare -A PR_PROTECTED=()  # name -> whose database derives it
PR_PROTECTED_OK="true"      # false when a protected database could not be read
PR_PROTECTED_FAIL=""        # whose database that was

# pr_trim S — S without leading and trailing whitespace (Go's strings.TrimSpace).
pr_trim() {
    local s="$1"
    s="${s#"${s%%[![:space:]]*}"}"
    s="${s%"${s##*[![:space:]]}"}"
    printf '%s' "$s"
}

# pr_valid_id ID — the control plane's instance id format: safe in a label
# filter and unquoted in a shell word.
pr_valid_id() { [[ "$1" =~ ^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$ ]]; }

# pr_read_id DIR — print the instance id kept in DIR/instance-id ("" if none);
# fails, saying so, when it is malformed.
pr_read_id() {
    local id=""
    if [[ -r "$1/instance-id" ]]; then
        id="$(pr_trim "$(<"$1/instance-id")")"
    fi
    if [[ -n "$id" ]] && ! pr_valid_id "$id"; then
        echo "malformed instance id '$id' in $1/instance-id; refusing to select by it" >&2
        return 1
    fi
    printf '%s' "$id"
}

# pr_quadlet_data_dirs UNIT — print the host directory a ratchet.container
# Quadlet unit mounts at /data, %h expanded (nothing without such a line).
# systemd ignores spaces around the "=".
pr_quadlet_data_dirs() {
    local line src
    [[ -r "$1" ]] || return 0
    while IFS= read -r line || [[ -n "$line" ]]; do
        [[ "$line" =~ ^[[:space:]]*Volume[[:space:]]*=(.*)$ ]] || continue
        src="$(pr_trim "${BASH_REMATCH[1]}")"
        case "$src" in
            *:/data|*:/data:*)
                src="${src%%:/data*}"
                printf '%s\n' "${src//%h/$HOME}" ;;
        esac
    done < "$1"
}

# pr_nested A B — true when physical paths A and B are equal or one contains
# the other (compared on a path-component boundary).
pr_nested() { [[ "${1%/}/" == "${2%/}/"* || "${2%/}/" == "${1%/}/"* ]]; }

# pr_real DIR — DIR's physical path, or "" when it is not a directory. (pwd
# keeps the second slash of a path that starts with exactly two.)
pr_real() {
    local p
    [[ -d "$1" ]] || return 0
    p="$1"
    [[ "$p" == /* ]] || p="./$p"
    p="$(cd -P -- "$p" && pwd -P)" || return 1
    while [[ "$p" == //* ]]; do p="${p#/}"; done
    printf '%s' "$p"
}

# pr_same_dir A B — true when A and B are one directory, however spelled; the
# plain paths are compared when one does not exist.
pr_same_dir() {
    local a b
    a="$(pr_real "$1")"
    b="$(pr_real "$2")"
    [[ "${a:-${1%/}}" == "${b:-${2%/}}" ]]
}

# pr_resolve_data — for a script that may wipe $DATA_DIR: settle once, before
# any check, which directory that is, so that the one checked, shown and
# deleted are the same even if a symlink on the way to it changes meanwhile.
# DATA_DIR becomes the physical path. DATA_GIVEN keeps the path as spelled
# (never a trailing slash), DATA_REAL is DATA_DIR or "" when there is no such
# directory, DATA_INODE tells that directory from another put in its place, and
# DATA_LABEL is both paths, for messages.
pr_resolve_data() {
    DATA_GIVEN="$DATA_DIR"
    while [[ "$DATA_GIVEN" == ?*/ ]]; do DATA_GIVEN="${DATA_GIVEN%/}"; done
    DATA_REAL="$(pr_real "$DATA_GIVEN")"
    DATA_DIR="${DATA_REAL:-$DATA_GIVEN}"
    DATA_INODE=""
    if [[ -n "$DATA_REAL" ]]; then DATA_INODE="$(stat -c %d:%i -- "$DATA_REAL/.")"; fi
    DATA_LABEL="$DATA_GIVEN"
    if [[ "$DATA_DIR" != "$DATA_GIVEN" ]]; then DATA_LABEL+=" ($DATA_DIR)"; fi
}

# pr_unsafe_wipe REAL — print why REAL, a physical path, must not be wiped (/,
# $HOME or one of its parents, or a non-empty dir with neither an instance-id
# nor a ratchet.db), or nothing when it looks like a Ratchet data dir (or is
# ""). It does not resolve REAL again: see pr_resolve_data.
pr_unsafe_wipe() {
    local home_real entries
    [[ -n "$1" ]] || return 0
    home_real="$(pr_real "$HOME")"
    home_real="${home_real:-$HOME}"
    if [[ "$1" == "/" || "${home_real%/}/" == "${1%/}/"* ]]; then
        printf 'it is / or your home directory or one of its parents'
        return 0
    fi
    shopt -s nullglob dotglob
    entries=("$1"/*)
    shopt -u nullglob dotglob
    if [[ ! -e "$1/instance-id" && ! -e "$1/ratchet.db" && ${#entries[@]} -gt 0 ]]; then
        printf 'it has neither an instance-id nor a ratchet.db, so it does not look like a Ratchet data dir'
    fi
}

# Only rows whose fields are all plain [A-Za-z0-9._-] reach the shell, so a
# newline or separator inside a slug cannot forge a record (older sqlite3
# prints control characters raw). \x1f separates the fields: a tab is IFS
# whitespace, so read would merge the two tabs around an empty owner and
# shift the slug.
PR_PLAIN_SQL="id NOT GLOB '*[^A-Za-z0-9._-]*' AND owner_user_id NOT GLOB '*[^A-Za-z0-9._-]*' AND slug NOT GLOB '*[^A-Za-z0-9._-]*'"

# pr_pod_keys DB — print podResourceKey of each plain Pod in DB, one a line
# (the slug, plus "-" and the first 8 hex of sha256(id) when the Pod has an
# owner), after "O " for an owned Pod or "- " for an ownerless one; fails
# when the database cannot be read.
pr_pod_keys() {
    local rows pod_id owner slug key
    rows="$(sqlite3 -readonly -separator $'\x1f' "$1" "SELECT id, owner_user_id, slug FROM pods WHERE $PR_PLAIN_SQL;")" || return 1
    while IFS=$'\x1f' read -r pod_id owner slug; do
        [[ -n "$pod_id$owner$slug" ]] || continue
        if [[ ! "$slug" =~ ^[A-Za-z0-9][A-Za-z0-9._-]*$ ]]; then
            echo "  skipping a Pod with an unexpected slug in $1" >&2
            continue
        fi
        if [[ -n "$owner" && -n "$pod_id" ]]; then
            printf 'O %s\n' "$slug-$(printf '%s' "$pod_id" | sha256sum | cut -c1-8)"
        else
            printf -- '- %s\n' "$slug"
        fi
    done <<< "$rows"
}

# pr_protected_pod_keys DB — pr_pod_keys for a protected stack's database,
# filtered on the slug only: an owned Pod's id is hashed, so any id is safe
# and an odd one must not hide a twin. sqlite3 decides whether the Pod is
# owned (owner and id non-blank, as podResourceKey trims them) and hands over
# the id as hex, so no raw id or owner reaches the shell; the hash is over the
# untrimmed id.
pr_protected_pod_keys() {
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

# pr_protect_db DB WHO — never take an unlabelled name that the stack WHO
# ("the production stack") derives from DB: an ownerless Pod's key is just its
# slug, so two stacks can derive the same names. When DB exists but cannot be
# read, name-only selection is skipped altogether (pr_select says so).
pr_protect_db() {
    local keys k part
    [[ -f "$1" ]] || return 0
    command -v sqlite3 >/dev/null 2>&1 || return 0 # no sqlite3: no name-only selection anyway
    if ! keys="$(pr_protected_pod_keys "$1" 2>/dev/null)"; then
        PR_PROTECTED_OK="false"
        PR_PROTECTED_FAIL="$2"
        return 0
    fi
    while IFS= read -r k; do
        [[ -n "$k" ]] || continue
        for part in crypt du fw pod net ws; do PR_PROTECTED["ratchet-$part-$k"]="$2"; done
    done <<< "$keys"
}

# pr_exists KIND NAME — KIND is container, network, volume or image.
pr_exists() { "${ENGINE[@]}" "$1" inspect "$2" >/dev/null 2>&1; }

# pr_inspect KIND NAME TEMPLATE — what TEMPLATE gives for a resource; fails
# when the engine does not say. The value is asked for between markers, so an
# empty or cut-off answer from an inspect that "succeeded" does not pass for
# an empty value.
pr_inspect() {
    local v
    v="$("${ENGINE[@]}" "$1" inspect --format "value<$3>" "$2" 2>/dev/null)" || return 1
    [[ "$v" == "value<"*">" ]] || return 1
    v="${v#"value<"}"
    printf '%s' "${v%">"}"
}

# pr_label_of KIND NAME [KEY] — the value of label KEY (default the instance
# label) on a resource, or "" if it has none; fails when it cannot be read.
pr_label_of() {
    local key="${3:-$POD_INSTANCE_LABEL}" field=".Labels" v
    [[ "$1" == container || "$1" == image ]] && field=".Config.Labels"
    v="$(pr_inspect "$1" "$2" "{{index $field \"$key\"}}")" || return 1
    [[ "$v" == "<no value>" ]] && v=""
    printf '%s' "$v"
}

# pr_data_mount NAME — the host directory a container has mounted at /data ("" if
# none); fails when it cannot be read.
pr_data_mount() {
    pr_inspect container "$1" '{{range .Mounts}}{{if eq .Destination "/data"}}{{.Source}}{{end}}{{end}}'
}

# pr_absent NAME — true when there is certainly no container NAME: the engine
# says so, or lists its containers without it. pr_exists fails for one that
# cannot be inspected too.
pr_absent() {
    local err names
    err="$("${ENGINE[@]}" container inspect "$1" 2>&1 >/dev/null)" && return 1
    [[ "${err,,}" != *"no such container"* ]] || return 0
    names="$("${ENGINE[@]}" ps -a --filter "name=^$1\$" --format '{{.Names}}' 2>/dev/null)" || return 1
    [[ $'\n'"$names"$'\n' != *$'\n'"$1"$'\n'* ]]
}

# pr_unit_of NAME — the Quadlet unit managing a container, or "" when it has
# none or there is no such container; fails when that cannot be told.
pr_unit_of() { pr_label_of container "$1" PODMAN_SYSTEMD_UNIT || pr_absent "$1"; }

# pr_unreadable KIND NAME — keep a resource whose labels cannot be read, and
# report it as left: it must not pass for an unlabelled one, as it could be
# another instance's, nor go unnamed, as it could be this one's.
pr_unreadable() {
    echo "  keeping $1 $2: cannot read its labels"
    PR_LEFT+=("unsure $1 $2")
}

# pr_protected NAME LABEL — true, saying so, when NAME is unlabelled and a
# protected stack's database derives it too.
pr_protected() {
    [[ -z "$2" ]] || return 1
    [[ -n "${PR_PROTECTED[$1]:-}" ]] || return 1
    echo "  keeping unlabelled $1: ${PR_PROTECTED[$1]}'s database derives the same name"
}

# pr_listed NAME LIST... — true when NAME is in LIST.
pr_listed() {
    local want="$1" n
    shift
    for n in "$@"; do [[ "$n" != "$want" ]] || return 0; done
    return 1
}

# pr_select ID DB — add the instance's resources to PR_CTRS, PR_NETS, PR_VOLS
# and PR_LEGACY_VOLS: those labelled ratchet.instance=ID (skipped when ID is
# empty), and unlabelled ones named after a Pod in DB.
pr_select() {
    local id="$1" db="$2" filter out odd keys key owned name label
    PR_ID="$id"
    if [[ -n "$id" ]]; then
        filter="label=${POD_INSTANCE_LABEL}=${id}"
        # A failed listing must not pass for "none": see pr_lists_ok.
        if out="$("${ENGINE[@]}" ps -a --filter "$filter" --format '{{.Names}}')"; then
            mapfile -t -O "${#PR_CTRS[@]}" PR_CTRS < <(printf '%s' "$out")
        else
            PR_UNLISTED+=(containers)
        fi
        if out="$("${ENGINE[@]}" network ls --filter "$filter" --format '{{.Name}}')"; then
            mapfile -t -O "${#PR_NETS[@]}" PR_NETS < <(printf '%s' "$out")
        else
            PR_UNLISTED+=(networks)
        fi
        if out="$("${ENGINE[@]}" volume ls --filter "$filter" --format '{{.Name}}')"; then
            mapfile -t -O "${#PR_VOLS[@]}" PR_VOLS < <(printf '%s' "$out")
        else
            PR_UNLISTED+=(volumes)
        fi
    else
        echo "  no instance id: skipping labelled Pod resources"
        pr_by_hand_hint
    fi
    if [[ -z "$db" || ! -f "$db" ]]; then
        echo "  no instance database${db:+ ($db)}: skipping unlabelled Pod resources"
        return 0
    elif ! command -v sqlite3 >/dev/null 2>&1; then
        echo "  sqlite3 not found: skipping unlabelled Pod resources made before the ${POD_INSTANCE_LABEL} label (install sqlite3 to remove those too)"
        return 0
    elif [[ "$PR_PROTECTED_OK" != "true" ]]; then
        echo "  ${PR_PROTECTED_FAIL}'s database cannot be read: skipping unlabelled Pod resources (they could be ${PR_PROTECTED_FAIL}'s)"
        return 0
    fi
    if ! odd="$(sqlite3 -readonly "$db" "SELECT count(*) FROM pods WHERE NOT ($PR_PLAIN_SQL);" 2>&1)" ||
        ! keys="$(pr_pod_keys "$db")"; then
        echo "  cannot read $db: skipping unlabelled Pod resources"
        return 0
    fi
    if [[ "$odd" != "0" ]]; then
        echo "  skipping $odd Pod(s) in $db whose id, owner or slug has characters outside A-Z a-z 0-9 . _ -"
    fi
    # Take a resource not yet found by its label that is labelled ours, or unlabelled and not a protected name;
    # never one labelled for another instance.
    while read -r owned key; do
        [[ -n "$key" ]] || continue
        for name in "ratchet-crypt-$key" "ratchet-du-$key" "ratchet-fw-$key" "ratchet-pod-$key"; do
            pr_listed "$name" "${PR_CTRS[@]}" && continue
            pr_exists container "$name" || continue
            if ! label="$(pr_label_of container "$name")"; then
                pr_unreadable container "$name"
            elif [[ -n "$id" && "$label" == "$id" ]] || { [[ -z "$label" ]] && ! pr_protected "$name" "$label"; }; then
                PR_CTRS+=("$name")
            fi
        done
        name="ratchet-net-$key"
        if ! pr_listed "$name" "${PR_NETS[@]}" && pr_exists network "$name"; then
            if ! label="$(pr_label_of network "$name")"; then
                pr_unreadable network "$name"
            elif [[ -n "$id" && "$label" == "$id" ]] || { [[ -z "$label" ]] && ! pr_protected "$name" "$label"; }; then
                PR_NETS+=("$name")
            fi
        fi
        name="ratchet-ws-$key"
        if ! pr_listed "$name" "${PR_VOLS[@]}" && pr_exists volume "$name"; then
            if ! label="$(pr_label_of volume "$name")"; then
                pr_unreadable volume "$name"
            elif [[ -n "$id" && "$label" == "$id" ]]; then
                PR_VOLS+=("$name")
            elif [[ -z "$label" ]] && ! pr_protected "$name" "$label"; then
                if [[ "$PR_SKIP_OWNERLESS_VOLS" == "true" && "$owned" != "O" ]]; then
                    PR_SKIPPED_OWNERLESS+=("$name")
                else
                    PR_LEGACY_VOLS+=("$name")
                fi
            fi
        fi
    done <<< "$keys"
    if [[ ${#PR_SKIPPED_OWNERLESS[@]} -gt 0 ]]; then
        echo "  keeping unlabelled workspace volumes of ownerless Pods (named after the slug alone, which another stack on this host can share): ${PR_SKIPPED_OWNERLESS[*]}; pass --legacy to remove them too"
    fi
}

# pr_by_hand_cmds ID — print the commands that list the resources labelled
# with ID, for removing them by hand.
pr_by_hand_cmds() {
    local e="${ENGINE[*]}" f="--filter label=${POD_INSTANCE_LABEL}=$1"
    echo "    ${e} ps -a $f"
    echo "    ${e} network ls $f"
    echo "    ${e} volume ls $f"
    echo "    ${e} image ls $f"
    echo "    then remove with: ${e} rm -f, network rm, volume rm, image rm"
}

# pr_by_hand_hint — say how to remove an instance's labelled resources by hand
# when a script could not learn its id. RATCHET_INSTANCE_ID is only mentioned,
# never used: every stack started from one checkout reads the same .env.
pr_by_hand_hint() {
    local id
    id="$(pr_trim "${RATCHET_INSTANCE_ID:-}")"
    echo "  to remove them by hand, list them with the instance's id (the ${POD_INSTANCE_LABEL} label of one of its ratchet-pod-* containers${id:+, or RATCHET_INSTANCE_ID, $id, if only this instance uses it}):"
    pr_by_hand_cmds ID
}

# pr_lists_ok ACTION FORCE — fail, saying so, when the engine could not list
# some of the instance's resources: ACTION would delete the instance id and
# leave them with nothing to tell whose they are. FORCE "true" goes ahead,
# printing the id and the commands to find them. Without an id there is none
# to lose.
pr_lists_ok() {
    [[ ${#PR_UNLISTED[@]} -gt 0 && -n "$PR_ID" ]] || return 0
    if [[ "$2" == "true" ]]; then
        echo "  warning: cannot list this instance's ${PR_UNLISTED[*]}; --force: going ahead and leaving them. By hand:"
        pr_by_hand_cmds "$PR_ID"
        return 0
    fi
    echo "Error: cannot list this instance's ${PR_UNLISTED[*]}; refusing to $1, which would delete the instance id ($PR_ID) they are found by. Nothing was removed. By hand:" >&2
    pr_by_hand_cmds "$PR_ID" >&2
    return 1
}

# pr_print_id — the instance id, for the summaries.
pr_print_id() { echo "Instance id: ${PR_ID:-unknown}"; }

# pr_note_env_id — say so when RATCHET_INSTANCE_ID is set to another id than
# the one selected by: resources labelled with it are left.
pr_note_env_id() {
    local id
    id="$(pr_trim "${RATCHET_INSTANCE_ID:-}")"
    if [[ -n "$PR_ID" && -n "$id" && "$id" != "$PR_ID" ]]; then
        echo "  RATCHET_INSTANCE_ID ($id) is not the id in this instance's data ($PR_ID): leaving resources labelled ${POD_INSTANCE_LABEL}=$id"
    fi
}

# pr_select_images ID — set PR_IMGS to the extra-packages images labelled
# ratchet.instance=ID; none when ID is empty. They are named
# ratchet-pod-img-* under whatever registry or path the engine lists (Docker
# the bare name, Podman docker.io/library/ for a build through its Docker API
# and localhost/ for one of its own), so only the last path component counts,
# as in the control plane's isDerivedPodImageTag. Both the name and the label
# must match: an image built FROM one of these inherits the label. Unlabelled
# ones (built before the label, by any instance) are left, and named in a
# one-line hint.
pr_select_images() {
    local id="$1" refs ref repo label unlabelled=()
    PR_IMGS=()
    if ! refs="$("${ENGINE[@]}" image ls --format '{{.Repository}}:{{.Tag}}')"; then
        echo "  cannot list images: leaving any ratchet-pod-img-* images"
        PR_UNLISTED+=(images)
        return 0
    fi
    while IFS= read -r ref; do
        repo="${ref%:*}"
        [[ "${repo##*/}" == ratchet-pod-img-?* && "$ref" != *"<none>" ]] || continue
        if ! label="$(pr_label_of image "$ref")"; then
            pr_unreadable image "$ref"
        elif [[ -z "$label" ]]; then
            unlabelled+=("$ref")
        elif [[ -n "$id" && "$label" == "$id" ]]; then
            PR_IMGS+=("$ref")
        fi
    done < <(printf '%s\n' "$refs" | pr_dedup)
    if [[ ${#unlabelled[@]} -gt 0 ]]; then
        echo "  keeping unlabelled images (built before the ${POD_INSTANCE_LABEL} label, by any instance on this host); if no instance needs them: ${ENGINE[*]} image rm ${unlabelled[*]}"
    fi
}

# pr_rm KIND NAME... — remove containers (forced), networks, volumes or images
# (all unforced: the engine refuses one still in use). What cannot be removed
# goes to PR_LEFT, and never ends the script: see pr_report_left.
pr_rm() {
    local kind="$1" n cmd
    shift
    [[ $# -gt 0 ]] || return 0
    cmd=("$kind" rm)
    [[ "$kind" == container ]] && cmd=(rm -f)
    "${ENGINE[@]}" "${cmd[@]}" "$@" >/dev/null && return 0
    # Gone already is fine, but only believe that of an engine that answers.
    for n in "$@"; do
        if pr_exists "$kind" "$n" || ! "${ENGINE[@]}" version >/dev/null 2>&1; then
            PR_LEFT+=("$kind $n")
        fi
    done
    return 0
}

# pr_data_there — true when $DATA_REAL is still the directory pr_resolve_data
# found, and not another one, a link or nothing.
pr_data_there() { [[ "$(stat -c %d:%i -- "$DATA_REAL" 2>/dev/null)" == "$DATA_INODE" ]]; }

# pr_left_data — report that the data directory could not all be deleted. When
# something else is at its path by now, that is not where to look for the rest.
pr_left_data() {
    if pr_data_there; then
        PR_LEFT+=("data $DATA_REAL")
    else
        PR_LEFT+=("data the directory that was at $DATA_REAL" "moved $DATA_REAL")
    fi
}

# pr_empty_data [FIND_TEST...] — delete what is in the directory
# pr_resolve_data found (what FIND_TEST picks of it). It enters the directory,
# makes sure that it is the one that was checked, and deletes relative to it: a
# path swapped for a link or another directory, before or during the deletion,
# leads nowhere else. What stays goes to PR_LEFT, and it fails.
pr_empty_data() {
    local rc=0
    (
        cd -P -- "$DATA_REAL" || exit 3
        [[ "$(pwd -P)" == "$DATA_REAL" && "$(stat -c %d:%i .)" == "$DATA_INODE" ]] || exit 3
        find . -mindepth 1 -maxdepth 1 "$@" -exec rm -rf {} + || exit 1
    ) || rc=$?
    case "$rc" in
        0) return 0 ;;
        3) PR_LEFT+=("moved $DATA_REAL") ;;
        *) pr_left_data ;;
    esac
    return 1
}

# pr_note_changed — after the wipe, report what is at the path by now, or where
# the path as given leads, when that is not the directory pr_resolve_data found:
# it was changed meanwhile and is left alone.
pr_note_changed() {
    if [[ -e "$DATA_REAL" || -L "$DATA_REAL" ]] && ! pr_data_there; then
        pr_listed "moved $DATA_REAL" "${PR_LEFT[@]}" || PR_LEFT+=("moved $DATA_REAL")
    fi
    [[ "$DATA_GIVEN" != "$DATA_REAL" && ( -e "$DATA_GIVEN" || -L "$DATA_GIVEN" ) ]] || return 0
    if [[ "$(pr_real "$DATA_GIVEN")" != "$DATA_REAL" ]]; then PR_LEFT+=("relinked $DATA_GIVEN"); fi
}

# pr_wipe_data — delete the data directory pr_resolve_data found and, when it
# was given as a symlink, the link, unless that leads elsewhere by now. What
# stays goes to PR_LEFT, so a failure cannot end the script before the
# summary. A directory that was not there then has not been checked: only an
# empty one goes (install.sh makes it).
pr_wipe_data() {
    local link=""
    if [[ -z "$DATA_REAL" ]]; then
        if [[ -L "$DATA_GIVEN" && ! -d "$DATA_GIVEN" ]]; then
            rm -f -- "$DATA_GIVEN" || PR_LEFT+=("data $DATA_GIVEN")
        elif [[ -e "$DATA_GIVEN" ]] && ! rmdir -- "$DATA_GIVEN"; then
            PR_LEFT+=("moved $DATA_GIVEN")
        fi
        return 0
    fi
    if [[ -L "$DATA_GIVEN" && "$(pr_real "$DATA_GIVEN")" == "$DATA_REAL" ]]; then link="true"; fi
    # rmdir: only ever an empty directory, whatever is at that path now.
    if pr_empty_data; then
        if ! rmdir -- "$DATA_REAL"; then
            if pr_data_there; then PR_LEFT+=("data $DATA_REAL"); else PR_LEFT+=("moved $DATA_REAL"); fi
        # With the data gone the link leads nowhere, unless it was changed.
        elif [[ "$link" == "true" && -L "$DATA_GIVEN" && ! -e "$DATA_GIVEN" ]] && ! rm -f -- "$DATA_GIVEN"; then
            PR_LEFT+=("data $DATA_GIVEN")
            return 0
        fi
    fi
    pr_note_changed
}

# pr_report_left — print the instance id and each thing in PR_LEFT, with the
# command to remove it by hand; fails when there is one.
pr_report_left() {
    local l
    pr_print_id
    for l in "${PR_LEFT[@]}"; do
        case "$l" in
            "container "*) echo "  could not remove $l; by hand: ${ENGINE[*]} rm -f ${l#* }" ;;
            "unsure "*)
                l="${l#* }"
                echo "  left $l: could not tell whose it is; if it is this instance's: ${ENGINE[*]} ${l%% *} rm ${l#* }" ;;
            "data "*) echo "  could not delete all of ${l#* }; see the error above" ;;
            "moved "*) echo "  left ${l#* } alone: it changed while this ran, so it was not checked; look at it" ;;
            "relinked "*) echo "  left ${l#* } alone: it changed while this ran and no longer leads to $DATA_REAL; look at where it leads" ;;
            "stack "*) echo "  could not remove all of the compose ${l}'s containers and volumes; see the error above and run destroy again" ;;
            *) echo "  could not remove $l; by hand: ${ENGINE[*]} ${l%% *} rm ${l#* }" ;;
        esac
    done
    [[ ${#PR_LEFT[@]} -eq 0 ]]
}

# pr_join — the stdin lines as one, separated by ", ".
pr_join() { awk 'NR > 1 { printf ", " } { printf "%s", $0 }'; }

# pr_dedup — de-duplicate stdin lines, keeping order and dropping blanks.
pr_dedup() { awk 'NF && !seen[$0]++'; }

# pr_settle_legacy_vols — move each unlabelled volume matched by name only
# into PR_VOLS unless a container outside PR_CTRS still uses it (it then
# belongs to someone else), or the engine cannot say. Call once PR_CTRS is
# complete.
pr_settle_legacy_vols() {
    local v user users foreign
    for v in "${PR_LEGACY_VOLS[@]}"; do
        foreign=""
        if ! users="$("${ENGINE[@]}" ps -a --filter "volume=$v" --format '{{.Names}}')"; then
            echo "  keeping unlabelled volume $v: cannot tell whether another instance's container uses it"
            PR_LEFT+=("unsure volume $v")
            continue
        fi
        while IFS= read -r user; do
            [[ -n "$user" ]] || continue
            if ! printf '%s\n' "${PR_CTRS[@]}" | awk -v u="$user" '$0 == u { f = 1 } END { exit !f }'; then
                foreign="$user"
                break
            fi
        done <<< "$users"
        if [[ -n "$foreign" ]]; then
            echo "  keeping unlabelled volume $v: still used by container $foreign, which is not this instance's"
        else
            PR_VOLS+=("$v")
        fi
    done
    PR_LEGACY_VOLS=()
}

# pr_rm_containers NAME... — remove containers with the control plane
# (ratchet) first, so it cannot recreate a helper or restart a Pod
# mid-teardown, then in the control plane's own teardown order: crypt and
# volume-usage helpers, then Pods and the rest, then firewall sidecars. The
# engine refuses to remove a container another depends on: a crypt helper
# shares its Pod's PID namespace, and a Pod its firewall sidecar's network
# namespace.
pr_rm_containers() {
    local c control=() first=() middle=() last=()
    for c in "$@"; do
        case "$c" in
            ratchet) control+=("$c") ;;
            ratchet-crypt-*|ratchet-du-*) first+=("$c") ;;
            ratchet-fw-*) last+=("$c") ;;
            *) middle+=("$c") ;;
        esac
    done
    pr_rm container "${control[@]}"
    pr_rm container "${first[@]}"
    pr_rm container "${middle[@]}"
    pr_rm container "${last[@]}"
    return 0
}
