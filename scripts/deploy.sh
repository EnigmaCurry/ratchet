#!/usr/bin/env bash
# deploy.sh — d.rymcg.tech-style Docker Compose lifecycle runner for Ratchet.
# Targets the Docker context configured in `.env` (`RATCHET_DOCKER_CONTEXT` or
# `RATCHET_DOCKER_HOST`, falling back to `DOCKER_CONTEXT` / active context).
# Uses host-network Traefik (`default` project bridge) with TCP TLS passthrough
# (PROXY protocol v2) and Ratchet's built-in FIDO2/WebAuthn authentication.

set -euo pipefail
unset CDPATH # it could send a relative cd elsewhere

ACTION="${1:-status}"
shift || true

ENV_FILE="${ENV_FILE:-.env}"
export ENV_FILE
COMPOSE_FILE="deploy/docker-compose.yml"
OVERRIDE_FILE="deploy/.compose.override.yml"

if [[ ! -f "$ENV_FILE" ]]; then
    echo "Error: ${ENV_FILE} is missing. Run 'just config' first." >&2
    exit 1
fi

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
readonly ACTION ENV_FILE COMPOSE_FILE OVERRIDE_FILE REPO_ROOT
# shellcheck source=deploy/lib/dotenv.sh
source "$REPO_ROOT/deploy/lib/dotenv.sh"
dotenv_load "$ENV_FILE"

# Pod resource selection for reset/destroy (by the ratchet.instance label and
# exact legacy names, never by name prefix); ENGINE is set per runtime below.
ENGINE=(podman)
# shellcheck source=deploy/lib/pod-resources.sh
source "$REPO_ROOT/deploy/lib/pod-resources.sh"

# reset/destroy flags (taken out of the arguments passed on to compose):
#   --legacy  also remove unlabelled workspace volumes of ownerless Pods, whose
#             names are the slug alone and could be another stack's
#   --force   go ahead when the engine cannot list this instance's resources,
#             or (Compose) when the instance id and database cannot be read
#             from the ratchet-data volume, or the deployed stack came from
#             another directory or serves another host than .env says, or the
#             engine fails to tell
LEGACY="false"
FORCE="false"
if [[ "$ACTION" == "reset" || "$ACTION" == "destroy" ]]; then
    pass_args=()
    for a in "$@"; do
        case "$a" in
            --legacy) LEGACY="true" ;;
            --force)  FORCE="true" ;;
            *)        pass_args+=("$a") ;;
        esac
    done
    set -- "${pass_args[@]}"
    [[ "$LEGACY" == "true" ]] || PR_SKIP_OWNERLESS_VOLS="true"
fi

# --- Runtime dispatch -------------------------------------------------------
# check_protection/confirm are defined here (before the Podman branch) so the
# Podman lifecycle actions can reuse them.
check_protection() {
    case "${RATCHET_INSTANCE_PROTECTION:-false}" in
        true|TRUE|1|yes|YES)
            echo "## Error: refusing to modify protected instance — RATCHET_INSTANCE_PROTECTION=${RATCHET_INSTANCE_PROTECTION} in ${ENV_FILE}." >&2
            exit 1
            ;;
    esac
}

confirm() {
    printf '%s [y/N]: ' "$1"
    read -r ans
    if [[ "${ans,,}" != "y" && "${ans,,}" != "yes" ]]; then
        echo "Canceled."
        exit 2
    fi
}

# RATCHET_RUNTIME=podman (set by `just config`) routes the stack lifecycle to the
# rootless Podman Quadlet backend; the default (docker/unset) keeps the Docker
# Compose path below. `just config` chooses the runtime; these targets follow it.
if [[ "${RATCHET_RUNTIME:-docker}" == "podman" ]]; then
    QUADLET_DIR="${XDG_CONFIG_HOME:-$HOME/.config}/containers/systemd"
    DATA_DIR="${RATCHET_PODMAN_DATA_DIR:-$HOME/.local/share/ratchet-podman/data}"

    # The socket proxy is always part of the Quadlet stack; phonon/transcribe are
    # optional sidecars (installed only when their unit files are present).
    podman_units=(ratchet.service ratchet-socket-proxy.service)
    [[ -f "$QUADLET_DIR/ratchet-phonon.container" ]] && podman_units+=(ratchet-phonon.service)
    [[ -f "$QUADLET_DIR/ratchet-transcribe.container" ]] && podman_units+=(ratchet-transcribe.service)

    # podman_select_pods — select this stack's Pod resources into PR_CTRS,
    # PR_NETS and PR_VOLS (pod-resources.sh): labelled with the id in
    # $DATA_DIR/instance-id, or unlabelled and named after a Pod in its
    # database. The dev stacks on this host (deploy/podman/dev.sh's data dir,
    # and RATCHET_DATA_DIR) are protected: refuse when one shares this
    # stack's id or nests with its data dir, and never take an unlabelled
    # name their databases derive.
    podman_select_pods() {
        local id dev dev_real
        if ! id="$(pr_read_id "$DATA_DIR" 2>&1)"; then
            echo "Error: $id" >&2
            exit 1
        fi
        for dev in "$REPO_ROOT/.ratchet-data-podman" "${RATCHET_DATA_DIR:-}"; do
            [[ -n "$dev" ]] || continue
            dev_real="$(pr_real "$dev")"
            [[ -n "$dev_real" ]] || continue
            if [[ -n "$DATA_REAL" ]] && pr_nested "$dev_real" "$DATA_REAL"; then
                echo "Error: ${DATA_LABEL} and the dev stack's data directory ${dev} contain one another; refusing." >&2
                exit 1
            fi
            if [[ -n "$id" && "$(pr_read_id "$dev_real" 2>/dev/null || true)" == "$id" ]]; then
                echo "Error: instance id ${id} is also the dev stack's (${dev}/instance-id); refusing to select by it." >&2
                exit 1
            fi
            pr_protect_db "$dev_real/ratchet.db" "the dev stack"
        done
        pr_select "$id" "$DATA_DIR/ratchet.db"
        pr_note_env_id
    }
    # podman_refuse_other_stack — refuse when the installed Quadlet units (whose
    # names are fixed, so there is one stack per user) run another data
    # directory, or one that cannot be told: stopping and removing them would
    # take down that instance.
    podman_refuse_other_stack() {
        local unit_dir n by found="false" unit="$QUADLET_DIR/ratchet.container"
        while IFS= read -r unit_dir; do
            found="true"
            if ! pr_same_dir "$unit_dir" "$DATA_DIR"; then
                echo "Error: the installed Quadlet stack keeps its data in ${unit_dir}, not ${DATA_LABEL}: it is another instance's; refusing to ${ACTION}." >&2
                echo "       Set RATCHET_PODMAN_DATA_DIR=${unit_dir} to ${ACTION} that instance." >&2
                exit 1
            fi
        done < <(pr_quadlet_data_dirs "$unit")
        [[ "$found" == "false" ]] || return 0
        if [[ -e "$unit" ]]; then
            echo "Error: cannot tell which data directory the installed Quadlet stack uses (no Volume=DIR:/data in ${unit}); refusing to ${ACTION}: it could be another instance's." >&2
            exit 1
        fi
        for n in ratchet ratchet-phonon ratchet-transcribe ratchet-socket-proxy; do
            by="$(pr_unit_of "$n")" || podman_refuse_unreadable "$n"
            [[ -n "$by" ]] || continue
            echo "Error: container ${n} is managed by Quadlet but ${unit} is missing, so its data directory cannot be told; refusing to ${ACTION}: it could be another instance's." >&2
            echo "       If it is this instance's, remove it first: podman rm -f ${n}" >&2
            exit 1
        done
    }
    podman_refuse_unreadable() {
        echo "Error: cannot read the labels of container $1, so it could be another instance's; refusing to ${ACTION}. Nothing was removed." >&2
        exit 1
    }
    podman_list_pods() {
        local n
        for n in "${PR_CTRS[@]}"; do echo "  container $n"; done
        for n in "${PR_NETS[@]}"; do echo "  network   $n"; done
        for n in "${PR_VOLS[@]}"; do echo "  volume    $n"; done
        for n in "${PR_IMGS[@]}"; do echo "  image     $n"; done
    }
    podman_remove_selected() {
        pr_rm_containers "${PR_CTRS[@]}"
        pr_rm network "${PR_NETS[@]}"
        pr_rm volume "${PR_VOLS[@]}"
        pr_rm image "${PR_IMGS[@]}"
    }
    podman_refuse_unsafe_wipe() {
        local why
        why="$(pr_unsafe_wipe "$DATA_REAL")"
        if [[ -n "$why" ]]; then
            echo "Error: refusing to wipe ${DATA_LABEL}: ${why}" >&2
            exit 1
        fi
    }

    # App units only (no socket-proxy HAProxy chatter) for `logs` unless `all`.
    podman_app_units=(ratchet.service)
    [[ -f "$QUADLET_DIR/ratchet-phonon.container" ]] && podman_app_units+=(ratchet-phonon.service)
    [[ -f "$QUADLET_DIR/ratchet-transcribe.container" ]] && podman_app_units+=(ratchet-transcribe.service)

    case "$ACTION" in
        install|reinstall) exec bash ./deploy/podman/install.sh install "$@" ;;
        uninstall|down)    exec bash ./deploy/podman/install.sh uninstall "$@" ;;
        start)             exec systemctl --user start "${podman_units[@]}" ;;
        stop)              exec systemctl --user stop "${podman_units[@]}" ;;
        restart)           exec systemctl --user restart "${podman_units[@]}" ;;
        status|ps)
            systemctl --user status "${podman_units[@]}" --no-pager || true
            exec podman ps --filter name=ratchet --format 'table {{.Names}}\t{{.Status}}\t{{.Ports}}' ;;
        logs)
            tail_lines="${RATCHET_LOG_TAIL:-200}"
            units=("${podman_app_units[@]}")
            if [[ $# -gt 0 && "$1" == "all" ]]; then
                units=("${podman_units[@]}")
            fi
            args=()
            for u in "${units[@]}"; do args+=(-u "$u"); done
            exec journalctl --user "${args[@]}" -n "$tail_lines" -f ;;
        acme-dns)
            sub="${1:-register}"; [[ $# -gt 0 ]] && shift
            case "$sub" in
                register) exec podman exec ratchet /usr/local/bin/ratchet tls acme-dns register --if-missing "$@" ;;
                check)    exec podman exec ratchet /usr/local/bin/ratchet tls acme-dns check "$@" ;;
                *) echo "usage: just acme-dns [register|check]" >&2; exit 2 ;;
            esac ;;
        auth)
            exec podman exec ratchet /usr/local/bin/ratchet auth "$@" ;;
        llm)
            exec podman exec -i ratchet /usr/local/bin/ratchet llm "$@" ;;
        matrix)
            exec podman exec ratchet /usr/local/bin/ratchet matrix "$@" ;;
        vault-reset)
            check_protection
            rc=0
            podman exec ratchet /usr/local/bin/ratchet vault-reset "$@" || rc=$?
            # 3: it could not remove some of the Pods, but perhaps did others
            [[ $rc == 0 || $rc == 3 ]] || exit "$rc"
            systemctl --user restart ratchet.service
            exit "$rc" ;;
        open)
            port_suffix=""
            [[ "${RATCHET_PODMAN_PORT:-443}" != "443" ]] && port_suffix=":${RATCHET_PODMAN_PORT}"
            url="https://${RATCHET_DOMAIN:-${RATCHET_TRAEFIK_HOST:-localhost}}${port_suffix}"
            echo "Opening ${url} ..."
            if [[ -n "${BROWSER:-}" ]]; then
                "$BROWSER" "$url"
            elif command -v xdg-open >/dev/null 2>&1; then
                xdg-open "$url"
            elif command -v open >/dev/null 2>&1; then
                open "$url"
            else
                echo "$url"
            fi
            exit 0 ;;
        config-render)
            env_file="${XDG_CONFIG_HOME:-$HOME/.config}/ratchet/ratchet.env"
            if [[ -f "$env_file" ]]; then
                sed -E 's/^((RATCHET_LLM_API_KEY|RATCHET_STT_API_KEY|RATCHET_TTS_API_KEY|RATCHET_CARAMEL_API_KEY|RATCHET_SEARXNG_AUTH_HEADER|HF_TOKEN|COHERE_ASR_API_KEY)=).*/\1<redacted>/' "$env_file"
            else
                echo "# no ${env_file}"
            fi
            echo ""
            echo "Installed Quadlet unit files:"
            ls -1 "$QUADLET_DIR"/ratchet*.container "$QUADLET_DIR"/ratchet.network "$QUADLET_DIR"/ratchet-control.network 2>/dev/null || true
            exit 0 ;;
        reset)
            check_protection
            echo "Reset ${RATCHET_PROJECT_NAME:-ratchet} on rootless Podman: delete the database,"
            echo "all users/passkeys, bots, pods, their workspaces and images. Keeps the data dir's tls/"
            echo "(certificate + acme-dns registration)."
            pr_resolve_data
            podman_refuse_unsafe_wipe
            podman_refuse_other_stack
            # This stack's Pod containers, networks, workspace volumes and images
            # only; the images now, as the wipe below takes the instance id.
            podman_select_pods
            pr_select_images "$PR_ID"
            pr_lists_ok "$ACTION" "$FORCE" || exit 1
            pr_settle_legacy_vols
            pr_print_id
            if [[ $(( ${#PR_CTRS[@]} + ${#PR_NETS[@]} + ${#PR_VOLS[@]} + ${#PR_IMGS[@]} )) -gt 0 ]]; then
                echo "Pod resources to delete:"
                podman_list_pods
            fi
            confirm "Reset ${RATCHET_PROJECT_NAME:-ratchet} (data in ${DATA_LABEL})?"
            # Stop the installed units (the control-plane containers stay put, stopped).
            systemctl --user stop "${podman_units[@]}" 2>/dev/null || true
            podman_remove_selected
            if [[ -n "$DATA_REAL" ]]; then
                pr_empty_data ! -name tls || true
                pr_note_changed
            elif [[ -d "$DATA_GIVEN" ]]; then
                PR_LEFT+=("moved $DATA_GIVEN") # was not there to be checked
            fi
            if ! pr_report_left; then
                echo "==> Reset done, except for the resources above." >&2
                exit 1
            fi
            echo "==> Reset complete. Run 'just install', then 'just bootstrap' to enroll your first passkey."
            exit 0 ;;
        destroy)
            check_protection
            pr_resolve_data
            podman_refuse_unsafe_wipe
            podman_refuse_other_stack
            # This stack's Pod containers, networks and workspace volumes, plus
            # the Quadlet stack's own fixed names (exact, never a prefix).
            podman_select_pods
            pr_select_images "$PR_ID"
            pr_lists_ok "$ACTION" "$FORCE" || exit 1
            pr_print_id
            # The fixed names only when Quadlet manages them: a dev.sh stack
            # uses the same names and is not this stack's.
            other_stack="false"
            for n in ratchet ratchet-phonon ratchet-transcribe ratchet-socket-proxy; do
                by="$(pr_unit_of "$n")" || podman_refuse_unreadable "$n"
                if [[ -n "$by" ]]; then
                    PR_CTRS+=("$n")
                elif pr_exists container "$n"; then
                    echo "  keeping container $n: not managed by Quadlet (a dev.sh stack's?)"
                    other_stack="true"
                fi
            done
            pr_settle_legacy_vols
            # The model caches have fixed names, so another instance shares them:
            # one in the default data dir, even uninstalled (install.sh keeps the
            # data and the caches).
            keep_caches="false"
            default_data="$HOME/.local/share/ratchet-podman/data"
            if [[ -e "$default_data/instance-id" || -e "$default_data/ratchet.db" ]] && ! pr_same_dir "$default_data" "$DATA_DIR"; then
                keep_caches="true"
                echo "  keeping the model caches (ratchet-phonon-cache, ratchet-hf-cache): the instance in ${default_data} shares them; by hand: podman volume rm ratchet-phonon-cache ratchet-hf-cache"
            fi
            # That stack shares these networks and the Phonon model cache too.
            if [[ "$other_stack" == "true" ]]; then
                echo "  keeping networks ratchet-net and ratchet-control and volume ratchet-phonon-cache: that stack uses them too"
            else
                for n in ratchet-net ratchet-control; do
                    if pr_exists network "$n"; then PR_NETS+=("$n"); fi
                done
                if [[ "$keep_caches" == "false" ]] && pr_exists volume ratchet-phonon-cache; then PR_VOLS+=(ratchet-phonon-cache); fi
            fi
            if [[ "$keep_caches" == "false" ]] && pr_exists volume ratchet-hf-cache; then PR_VOLS+=(ratchet-hf-cache); fi
            if [[ $(( ${#PR_CTRS[@]} + ${#PR_NETS[@]} + ${#PR_VOLS[@]} + ${#PR_IMGS[@]} )) -gt 0 ]]; then
                echo "Resources to delete:"
                podman_list_pods
            fi
            confirm "Destroy ALL ${RATCHET_PROJECT_NAME:-ratchet} containers, networks, volumes, custom images and ${DATA_LABEL} (including the TLS certificate)?"
            bash ./deploy/podman/install.sh uninstall
            podman_remove_selected
            pr_wipe_data
            if ! pr_report_left; then
                echo "==> Destroy done, except for the resources above." >&2
                exit 1
            fi
            echo "==> Destroy complete."
            exit 0 ;;
        *)
            echo "RATCHET_RUNTIME=podman: action '$ACTION' has no Podman mapping." >&2
            echo "Supported: install, uninstall, start, stop, restart, status, logs, acme-dns, auth, bootstrap, llm, matrix, vault-reset, open, config-render, reset, destroy." >&2
            exit 2 ;;
    esac
fi

PROJECT="${RATCHET_PROJECT_NAME:-ratchet}"
CONTROL_IMG="${RATCHET_IMAGE:-ratchet:latest}"
SANDBOX_IMG="${RATCHET_SANDBOX_IMAGE:-ratchet-sandbox:latest}"
TRAEFIK_HOST="${RATCHET_TRAEFIK_HOST:-ratchet.d.rymcg.tech}"
USER_OVERRIDE_FILE="${RATCHET_COMPOSE_OVERRIDE_FILE:-deploy/docker-compose.override.yml}"
if [[ -n "${RATCHET_COMPOSE_OVERRIDE_FILE:-}" && ! -f "$USER_OVERRIDE_FILE" ]]; then
    echo "Error: RATCHET_COMPOSE_OVERRIDE_FILE=${USER_OVERRIDE_FILE} does not exist." >&2
    exit 1
fi

AUTH_MODE_LC="${RATCHET_AUTH_MODE:-fido}"
if [[ "${AUTH_MODE_LC,,}" == "dev" ]]; then
    case "$ACTION" in
        install|reinstall|start|restart)
            echo "Error: RATCHET_AUTH_MODE=dev is not supported for Docker Compose deployments (deploy/docker-compose.yml intentionally omits RATCHET_DEV_USER so dev auth cannot be exposed behind Traefik)." >&2
            echo "       Set RATCHET_AUTH_MODE=fido in ${ENV_FILE} (or use 'just run' / 'just podman-dev' for local dev)." >&2
            exit 1
            ;;
        config-render)
            echo "Warning: RATCHET_AUTH_MODE=dev is not supported for Docker Compose deployments; 'just install' will refuse until RATCHET_AUTH_MODE=fido (or proxy) is set in ${ENV_FILE}." >&2
            ;;
    esac
fi

DOCKER_ARGS=()
if [[ -n "${RATCHET_DOCKER_HOST:-}" && -z "${DOCKER_HOST:-}" ]]; then
    export DOCKER_HOST="$RATCHET_DOCKER_HOST"
elif [[ -n "${RATCHET_DOCKER_CONTEXT:-}" && "${RATCHET_DOCKER_CONTEXT}" != "default" && -z "${DOCKER_HOST:-}" ]]; then
    DOCKER_ARGS+=(--context "$RATCHET_DOCKER_CONTEXT")
fi

PROFILE_ARGS=()
case "${RATCHET_ENABLE_TRANSCRIBE:-false}" in
    true|TRUE|1|yes|YES|on|ON|cuda|CUDA|gpu|GPU)
        PROFILE_ARGS+=(--profile transcribe)
        ;;
    cpu|CPU)
        PROFILE_ARGS+=(--profile transcribe-cpu)
        ;;
esac

case "${RATCHET_ENABLE_TTS:-true}" in
    false|FALSE|0|no|NO|off|OFF)
        if [[ -z "${RATCHET_TTS_BASE_URL:-}" ]]; then
            export RATCHET_TTS_BASE_URL=""
        fi
        ;;
    *)
        PROFILE_ARGS+=(--profile tts)
        ;;
esac

# Auto-detect the external Docker network needed to reach a single-label
# container/service URL (e.g. `http://bifrost:8080/v1` -> `bifrost_default`),
# or honor an explicit network override. Only the `ratchet` control plane joins
# it; Pod sandboxes remain on their own isolated per-pod networks.
detect_url_network() {
    local url="$1" explicit_net="${2:-}"
    if [[ -n "$explicit_net" ]]; then
        printf '%s' "$explicit_net"
        return 0
    fi
    local host="${url#*://}"
    host="${host%%/*}"
    host="${host%%:*}"
    if [[ -z "$host" || "$host" == "localhost" || "$host" == "transcribe" || "$host" == "phonon" || "$host" == "docker-socket-proxy" || "$host" == *.* ]]; then
        return 0
    fi
    local cid
    cid="$(docker "${DOCKER_ARGS[@]}" ps -q --filter "label=com.docker.compose.service=${host}" 2>/dev/null | head -n1 || true)"
    if [[ -z "$cid" ]]; then
        cid="$(docker "${DOCKER_ARGS[@]}" ps -q --filter "name=${host}" 2>/dev/null | head -n1 || true)"
    fi
    [[ -n "$cid" ]] || return 0
    if command -v jq >/dev/null 2>&1; then
        docker "${DOCKER_ARGS[@]}" inspect "$cid" 2>/dev/null | jq -r '
            .[0] as $c |
            (($c.Config.Labels["com.docker.compose.project"] // "") + "_default") as $proj_net |
            ($c.NetworkSettings.Networks // {} | keys) as $nets |
            if ($nets | index($proj_net)) != null then $proj_net
            else ($nets | map(select(. != "host" and . != "none")) | first // empty)
            end
        ' 2>/dev/null || true
    else
        docker "${DOCKER_ARGS[@]}" inspect -f '{{range $k, $v := .NetworkSettings.Networks}}{{$k}}{{"\n"}}{{end}}' "$cid" 2>/dev/null | head -n1 || true
    fi
}

LLM_NET=""
LLM_URL_SRC=""
SEARXNG_NET=""
case "$ACTION" in
    install|reinstall|start|config-render)
        if [[ -n "${RATCHET_LLM_BASE_URL:-}" ]]; then
            LLM_URL_SRC="RATCHET_LLM_BASE_URL"
        elif [[ -n "${RATCHET_BIFROST_URL:-}" ]]; then
            LLM_URL_SRC="RATCHET_BIFROST_URL"
        fi
        LLM_NET="$(detect_url_network "${RATCHET_LLM_BASE_URL:-${RATCHET_BIFROST_URL:-}}" "${RATCHET_LLM_NETWORK:-}")"
        SEARXNG_NET="$(detect_url_network "${RATCHET_SEARXNG_URL:-}" "${RATCHET_SEARXNG_NETWORK:-}")"
        if [[ -n "$SEARXNG_NET" && "$SEARXNG_NET" == "$LLM_NET" ]]; then
            SEARXNG_NET=""
        fi
        ;;
    *)
        # Preserve an existing override file for status/logs/stop/uninstall if present
        ;;
esac

TEMP_OVERRIDE_FILE=""
cleanup_temp_override() {
    if [[ -n "$TEMP_OVERRIDE_FILE" ]]; then
        rm -f "$TEMP_OVERRIDE_FILE"
    fi
}
trap cleanup_temp_override EXIT

write_network_override() {
    local target="$1"
    {
        echo "# Auto-generated by scripts/deploy.sh — do not edit by hand."
        echo "services:"
        echo "  ratchet:"
        echo "    networks:"
        if [[ -n "$LLM_NET" ]]; then
            echo "      llm-net: {}"
        fi
        if [[ -n "$SEARXNG_NET" ]]; then
            echo "      searxng-net: {}"
        fi
        echo "networks:"
        if [[ -n "$LLM_NET" ]]; then
            echo "  llm-net:"
            echo "    external: true"
            echo "    name: \"${LLM_NET}\""
        fi
        if [[ -n "$SEARXNG_NET" ]]; then
            echo "  searxng-net:"
            echo "    external: true"
            echo "    name: \"${SEARXNG_NET}\""
        fi
    } >"$target"
}

COMPOSE_FILES=(-f "$COMPOSE_FILE")
if [[ "$ACTION" == "config-render" ]]; then
    # config-render is read-only: never overwrite or delete deploy/.compose.override.yml.
    if [[ -n "$LLM_NET" || -n "$SEARXNG_NET" ]]; then
        TEMP_OVERRIDE_FILE="$(mktemp "${TMPDIR:-/tmp}/ratchet-compose-override.XXXXXX.yml")"
        write_network_override "$TEMP_OVERRIDE_FILE"
        COMPOSE_FILES+=(-f "$TEMP_OVERRIDE_FILE")
    fi
elif [[ "$ACTION" =~ ^(install|reinstall|start)$ ]]; then
    if [[ -n "$LLM_NET" || -n "$SEARXNG_NET" ]]; then
        write_network_override "$OVERRIDE_FILE"
        COMPOSE_FILES+=(-f "$OVERRIDE_FILE")
    else
        rm -f "$OVERRIDE_FILE"
    fi
elif [[ -f "$OVERRIDE_FILE" ]]; then
    COMPOSE_FILES+=(-f "$OVERRIDE_FILE")
fi
if [[ -f "$USER_OVERRIDE_FILE" ]]; then
    COMPOSE_FILES+=(-f "$USER_OVERRIDE_FILE")
fi

dc() {
    docker "${DOCKER_ARGS[@]}" compose \
        --project-name "$PROJECT" \
        --env-file "$ENV_FILE" \
        "${COMPOSE_FILES[@]}" \
        "${PROFILE_ARGS[@]}" \
        "$@"
}

# no_pod_resources WHY — without the instance id and database, which destroy
# and reset delete, the Pod resources can only be left: a reason to refuse.
no_pod_resources() {
    REASONS+=("$1; without it no Pod containers, networks, workspaces or images would be removed, and they would be orphaned")
    PODS_KEPT="true"
}

# Pod sandboxes are created by Ratchet through the Docker API (not Compose),
# so `compose down` never removes them. select_pod_resources picks this
# stack's own (pod-resources.sh) from its ratchet-data volume: the Pod
# containers, networks and workspace volumes labelled with its instance id
# (select_compose adds its images),
# and unlabelled ones named after a Pod in its database (read with the local
# sqlite3), never by name prefix, so other instances and test runs on the same
# Docker host keep theirs. Call it before `compose down -v` deletes the volume.
select_pod_resources() {
    local vol id tmp read_ok="true"
    DATA_VOLS=() # the ratchet-data volume (or volumes, when that is ambiguous)
    DATA_VOLS_LISTED="false"
    local runner
    # The stack's ratchet-data volume, by compose's own labels. It is read with
    # a plain `docker run` of the already-present control-plane image (never
    # built or pulled for this), read-only and with no network.
    if ! vol="$(docker "${DOCKER_ARGS[@]}" volume ls -q --filter "label=com.docker.compose.project=${PROJECT}" --filter "label=com.docker.compose.volume=ratchet-data")"; then
        no_pod_resources "cannot list the ${PROJECT} project's volumes on $(active_target_label)"
        return 0
    fi
    DATA_VOLS_LISTED="true"
    local vols=()
    mapfile -t vols < <(printf '%s\n' "$vol" | pr_dedup)
    DATA_VOLS=("${vols[@]}")
    if [[ ${#vols[@]} -gt 1 ]]; then
        no_pod_resources "${#vols[@]} volumes carry the ${PROJECT} project's ratchet-data labels (${vols[*]}): cannot tell which holds this instance's id"
        return 0
    fi
    vol="${vols[0]:-}"
    # Compose's own name for it, when the labels are missing (a volume made by
    # hand or by an older compose).
    if [[ -z "$vol" ]] && docker "${DOCKER_ARGS[@]}" volume inspect "${PROJECT}_ratchet-data" >/dev/null 2>&1; then
        vol="${PROJECT}_ratchet-data"
        DATA_VOLS=("$vol")
    fi
    if [[ -z "$vol" ]]; then
        echo "  no ratchet-data volume for project ${PROJECT}: no instance id or database to select by"
        pr_select "" ""
        return 0
    fi
    runner=(docker "${DOCKER_ARGS[@]}" run --rm --pull never --network none -v "${vol}:/data:ro" --entrypoint sh "$CONTROL_IMG" -c)
    tmp="$(mktemp -d)"
    if ! id="$("${runner[@]}" 'if [ -f /data/instance-id ]; then cat /data/instance-id; fi' 2>/dev/null)"; then
        read_ok="false"
        id=""
    fi
    id="$(pr_trim "$id")"
    if [[ -n "$id" ]] && ! pr_valid_id "$id"; then
        rm -rf "$tmp"
        REASONS+=("malformed instance id '${id}' in the ratchet-data volume: refusing to select by it")
        WAIVABLE="false"
        return 0
    fi
    # The database (and its WAL, so recent Pods are seen) out of the volume.
    if [[ "$read_ok" == "true" ]] && ! "${runner[@]}" \
        'cd /data && if [ -f ratchet.db ]; then if [ -f ratchet.db-wal ]; then tar cf - ratchet.db ratchet.db-wal; else tar cf - ratchet.db; fi; fi' \
        >"$tmp/data.tar" 2>/dev/null; then
        read_ok="false"
    fi
    if [[ "$read_ok" != "true" ]]; then
        rm -rf "$tmp"
        no_pod_resources "cannot read the instance id and database from the ${vol} volume (docker run of ${CONTROL_IMG} failed; is the image present?)"
        return 0
    fi
    if [[ -s "$tmp/data.tar" ]]; then
        tar xf "$tmp/data.tar" -C "$tmp" 2>/dev/null || true
    fi
    pr_select "$id" "$tmp/ratchet.db"
    pr_note_env_id
    pr_settle_legacy_vols
    rm -rf "$tmp"
}

# rule_serves RULE HOST — true when a HostSNI(...) call in a Traefik rule names
# HOST; there may be several calls, and several hosts in one.
rule_serves() {
    local rule="${1,,}" hosts h call='(!?)[[:space:]]*hostsni\(([^)]*)\)(.*)$'
    while [[ "$rule" =~ $call ]]; do
        rule="${BASH_REMATCH[3]}"
        [[ -z "${BASH_REMATCH[1]}" ]] || continue # !HostSNI(...): not that host
        IFS=, read -ra hosts <<< "${BASH_REMATCH[2]}"
        for h in "${hosts[@]}"; do
            h="$(pr_trim "$h")"
            [[ "$h" != "\`${2,,}\`" && "$h" != "\"${2,,}\"" ]] || return 0
        done
    done
    return 1
}

# check_origin — Compose knows a stack only by its project name, so an .env
# that leaves RATCHET_PROJECT_NAME at another instance's name (or the default)
# selects that instance, or a mix of both when each deployed some of it. Look at
# every container of the project, and add a reason to refuse when one came from
# another directory or serves another host than this .env says, or when the
# engine fails to say. Compose puts the directory on every container, so one
# without it beside others that have it is named too, unless its host is known.
# Older engines may lack that label altogether: then the host alone decides, and
# containers with neither are a reason too. Without a container (the stack is
# uninstalled) it only sets ORIGIN_UNKNOWN, for select_compose to show.
check_origin() {
    local all c dir rule dirs="false" rules="false" stray=() bare=() hosts=() unread=() found=()
    if ! all="$("${ENGINE[@]}" ps -a --filter "label=com.docker.compose.project=${PROJECT}" --format '{{.Names}}')"; then
        all=""
        unread+=("all of them")
    fi
    while IFS= read -r c; do
        [[ -n "$c" ]] || continue
        if ! dir="$(pr_label_of container "$c" com.docker.compose.project.working_dir)" ||
            ! rule="$(pr_label_of container "$c" "traefik.tcp.routers.${PROJECT}.rule")"; then
            unread+=("$c")
            continue
        fi
        if [[ -n "$rule" ]]; then
            rules="true"
            rule_serves "$rule" "$TRAEFIK_HOST" || hosts+=("${c} serves ${rule}, but ${ENV_FILE} says ${TRAEFIK_HOST}")
        fi
        if [[ -n "$dir" ]]; then
            dirs="true"
            pr_same_dir "$dir" "$PWD/deploy" || stray+=("${c} (${dir})")
        elif [[ -z "$rule" ]]; then
            bare+=("${c} (origin unknown)")
        fi
    done <<< "$all"
    if [[ -z "$all" && ${#unread[@]} -eq 0 ]]; then
        ORIGIN_UNKNOWN="cannot tell where the ${PROJECT} stack was deployed from or which host it serves (is it uninstalled?); make sure it is this instance's"
        return 0
    fi
    # With no directory anywhere, a known host speaks for the whole stack.
    if [[ "$dirs" == "true" || "$rules" == "false" ]]; then stray+=("${bare[@]}"); fi
    if [[ ${#stray[@]} -gt 0 ]]; then
        found+=("containers not known to come from this checkout: $(printf '%s\n' "${stray[@]}" | pr_join); this checkout is ${PWD}/deploy")
    fi
    found+=("${hosts[@]}")
    if [[ ${#unread[@]} -gt 0 ]]; then
        found+=("the engine failed to list or inspect its containers ($(printf '%s\n' "${unread[@]}" | pr_join)), so where they came from cannot be told")
    fi
    [[ ${#found[@]} -gt 0 ]] || return 0
    REASONS+=("THE ${PROJECT} STACK COULD BE ANOTHER INSTANCE'S, and all its data would be deleted: $(printf '%s; ' "${found[@]}")if any of it is another's, set RATCHET_PROJECT_NAME in ${ENV_FILE} to this one's project; if all of it is this one's (say, you moved the checkout or changed the host), --force goes ahead")
}

# by_hand — the commands to find what select_compose's reasons say would be left.
by_hand() {
    if [[ "$PODS_KEPT" == "true" ]]; then
        pr_by_hand_hint
    elif [[ ${#PR_UNLISTED[@]} -gt 0 && -n "$PR_ID" ]]; then
        echo "  to find what cannot be listed by hand:"
        pr_by_hand_cmds "$PR_ID"
    fi
}

# select_compose — select what destroy and reset delete, after collecting every
# reason not to in REASONS: another instance's stack first, then what could not
# be read or listed. All of them go into one refusal, so that --force only ever
# waives what the user was shown (it prints the same reasons as warnings, above
# the prompt).
select_compose() {
    ENGINE=(docker "${DOCKER_ARGS[@]}")
    REASONS=()
    ORIGIN_UNKNOWN=""
    WAIVABLE="true"
    PODS_KEPT="false"
    check_origin
    select_pod_resources
    pr_select_images "$PR_ID"
    if [[ ${#PR_UNLISTED[@]} -gt 0 && -n "$PR_ID" ]]; then
        REASONS+=("cannot list this instance's ${PR_UNLISTED[*]}: they would be left, and the instance id (${PR_ID}) they are found by deleted")
    fi
    if [[ -n "$ORIGIN_UNKNOWN" ]]; then
        if [[ ${#REASONS[@]} -gt 0 ]]; then
            REASONS=("$ORIGIN_UNKNOWN" "${REASONS[@]}")
        else # no reason to refuse by itself
            echo "  warning: ${ORIGIN_UNKNOWN}"
        fi
    fi
    if [[ ${#REASONS[@]} -gt 0 ]]; then
        if [[ "$FORCE" == "true" && "$WAIVABLE" == "true" ]]; then
            printf '  warning: %s\n' "${REASONS[@]}"
            by_hand
            echo "  --force: going ahead in spite of the warnings above"
        else
            {
                echo "Error: Refusing to ${ACTION}; nothing was removed. Reasons:"
                printf '  * %s\n' "${REASONS[@]}"
                by_hand
                if [[ "$WAIVABLE" == "true" ]]; then
                    echo "Fix them, or pass --force to go ahead in spite of every reason (*) above."
                else
                    echo "--force does not get past a malformed instance id."
                fi
            } >&2
            exit 1
        fi
    fi
    pr_print_id
}

# compose_volumes — the names of the project's volumes, for the prompt: those
# with its label, whatever a compose override calls them, and the data volume
# select_pod_resources found by name without one.
compose_volumes() {
    local vols
    if ! vols="$("${ENGINE[@]}" volume ls -q --filter "label=com.docker.compose.project=${PROJECT}")"; then
        printf 'cannot be listed'
        return 0
    fi
    vols="$(printf '%s\n' "${DATA_VOLS[@]}" "$vols" | pr_dedup | pr_join)"
    printf '%s' "${vols:-none found}"
}

list_pod_resources() {
    local n
    for n in "${PR_CTRS[@]}"; do echo "  container $n"; done
    for n in "${PR_VOLS[@]}"; do echo "  volume    $n"; done
    for n in "${PR_NETS[@]}"; do echo "  network   $n"; done
    for n in "${PR_IMGS[@]}"; do echo "  image     $n"; done
}

remove_pod_resources() {
    pr_rm_containers "${PR_CTRS[@]}"
    pr_rm volume "${PR_VOLS[@]}"
    pr_rm network "${PR_NETS[@]}"
    pr_rm image "${PR_IMGS[@]}"
}

active_target_label() {
    if [[ -n "${DOCKER_HOST:-}" ]]; then
        printf '%s' "$DOCKER_HOST"
    elif [[ -n "${RATCHET_DOCKER_CONTEXT:-}" ]]; then
        printf 'context:%s' "$RATCHET_DOCKER_CONTEXT"
    else
        printf 'context:%s' "$(docker context show 2>/dev/null || echo default)"
    fi
}

deploy_stack() {
    local force_recreate="$1"
    shift
    echo "==> Deploying ${PROJECT} to $(active_target_label) (host=${TRAEFIK_HOST}, tls=passthrough/${RATCHET_TLS_MODE:-acme-alpn}, auth=${RATCHET_AUTH_MODE:-fido})..."
    if [[ -n "$LLM_NET" ]]; then
        echo "==> Attaching ratchet control plane to external LLM Docker network '${LLM_NET}'"
        if [[ -z "${RATCHET_LLM_NETWORK:-}" ]]; then
            echo "    note: detected from legacy ${LLM_URL_SRC:-RATCHET_LLM_BASE_URL}; set RATCHET_LLM_NETWORK=${LLM_NET} in ${ENV_FILE} before removing legacy RATCHET_LLM_* / RATCHET_BIFROST_* variables so Ratchet stays attached to '${LLM_NET}'."
        fi
    fi
    echo "==> Building Pod sandbox image (${SANDBOX_IMG})..."
    docker "${DOCKER_ARGS[@]}" build -f deploy/sandbox/Dockerfile -t "$SANDBOX_IMG" deploy/sandbox/
    echo "==> Building Ratchet stack images..."
    dc build
    local acme_dns_cname=""
    if [[ "${RATCHET_TLS_MODE:-acme-alpn}" == "acme-dns" ]]; then
        echo "==> Ensuring acme-dns credentials exist in the ratchet-data volume..."
        local acme_dns_out
        acme_dns_out="$(dc run --rm --no-deps -T ratchet tls acme-dns register --if-missing)"
        printf '%s\n' "$acme_dns_out"
        # One record for the main domain, and a second one with Pod Preview on.
        acme_dns_cname="$(printf '%s\n' "$acme_dns_out" | grep '_acme-challenge\.' | sed 's/^[[:space:]]*/      /' || true)"
    fi
    echo "==> Starting Ratchet stack..."
    if [[ "$force_recreate" == "1" ]]; then
        if [[ $# -eq 0 ]]; then
            # Update/start all services (keeping ratchet-edge running so Traefik
            # never drops the HostSNI TCP passthrough router), then force-recreate
            # ratchet itself if its container wasn't already replaced by a new build.
            local before_id after_id
            before_id="$(dc ps -q ratchet 2>/dev/null || true)"
            dc up -d --remove-orphans
            after_id="$(dc ps -q ratchet 2>/dev/null || true)"
            if [[ -n "$before_id" && "$before_id" == "$after_id" ]]; then
                dc up -d --no-deps --force-recreate ratchet
            fi
        else
            dc up -d --force-recreate --remove-orphans "$@"
        fi
    else
        dc up -d --remove-orphans "$@"
    fi
    echo ""
    dc ps
    echo ""
    echo "==> Ratchet deployed: https://${TRAEFIK_HOST}"
    if [[ -n "$acme_dns_cname" ]]; then
        echo ""
        if dc run --rm --no-deps -T ratchet tls acme-dns check >/dev/null 2>&1; then
            echo "==> acme-dns CNAME records are published:"
            echo "${acme_dns_cname}"
        else
            echo "==> ACTION REQUIRED: these CNAME records must be in your DNS zone:"
            echo ""
            echo "${acme_dns_cname}"
            echo ""
            echo "    Ratchet cannot obtain a TLS certificate for a name until its record resolves."
            echo "    Then run: just acme-dns check && just restart"
        fi
    fi
}

case "$ACTION" in
    install)
        deploy_stack 0 "$@"
        ;;
    start)
        dc up -d --no-build "$@"
        ;;
    stop)
        dc stop "$@"
        ;;
    restart)
        dc restart "$@"
        ;;
    uninstall|down)
        check_protection
        dc down "$@"
        rm -f "$OVERRIDE_FILE"
        ;;
    reinstall)
        check_protection
        # Build new images BEFORE recreating containers so the live Ratchet
        # container (and its Traefik TCP passthrough router) stays up throughout
        # the build instead of dropping traffic for 30-120s.
        deploy_stack 1 "$@"
        ;;
    destroy)
        check_protection
        select_compose
        pods="$(list_pod_resources)"
        if [[ -n "$pods" ]]; then
            echo "Pod resources to delete:"
            printf '%s\n' "$pods"
        fi
        confirm "Destroy ALL ${PROJECT} containers AND persistent volumes (including the TLS certificate) on $(active_target_label)? Volumes: $(compose_volumes)"
        # Stop the stack, remove the Pod resources, and only then the volumes:
        # the instance id is in one of them.
        dc down
        remove_pod_resources
        dc down -v "$@" || PR_LEFT+=("stack ${PROJECT}")
        rm -f "$OVERRIDE_FILE"
        if ! pr_report_left; then
            echo "==> Destroy done, except for the resources above." >&2
            exit 1
        fi
        ;;
    reset)
        # Start over with an empty instance but keep /data/tls (acme-dns
        # registration, ACME account and issued certificate), so no new CNAME
        # or certificate order is needed. Model caches are kept too.
        check_protection
        echo "Reset ${PROJECT} on $(active_target_label): delete the database, all users/passkeys,"
        echo "bots, pods, their workspaces and images. Keeps /data/tls (certificate + acme-dns registration)."
        select_compose
        pods="$(list_pod_resources)"
        if [[ -n "$pods" ]]; then
            echo "Pod resources to delete:"
            printf '%s\n' "$pods"
        fi
        data_vols="$(printf '%s\n' "${DATA_VOLS[@]}" | pr_dedup | pr_join)"
        if [[ "$DATA_VOLS_LISTED" == "false" ]]; then data_vols="cannot be listed"; fi
        confirm "Reset ${PROJECT}? Data volume: ${data_vols:-none found}"
        dc down --remove-orphans
        remove_pod_resources
        echo "==> Wiping ratchet-data volume (keeping /data/tls)..."
        dc run --rm --no-deps -T --entrypoint sh ratchet -c \
            'find /data -mindepth 1 -maxdepth 1 ! -name tls -exec rm -rf {} + && ls -A /data' ||
            PR_LEFT+=("data the ratchet-data volume")
        dc down --remove-orphans >/dev/null 2>&1 || true
        if ! pr_report_left; then
            echo "==> Reset done, except for the resources above." >&2
            exit 1
        fi
        echo "==> Reset complete. Run 'just install', then 'just bootstrap' to enroll your first passkey."
        ;;
    status|ps)
        dc ps -a "$@"
        ;;
    logs)
        tail_lines="${RATCHET_LOG_TAIL:-200}"
        if [[ $# -eq 0 ]]; then
            # Default to application services (`ratchet`, plus `transcribe` when
            # enabled) rather than `docker-socket-proxy` HAProxy chatter. Pass
            # `just logs all` to include every container.
            log_svcs=(ratchet)
            case "${RATCHET_ENABLE_TRANSCRIBE:-false}" in
                true|TRUE|1|yes|YES|on|ON|cuda|CUDA|gpu|GPU) log_svcs+=(transcribe) ;;
                cpu|CPU) log_svcs+=(transcribe-cpu) ;;
            esac
            case "${RATCHET_ENABLE_TTS:-true}" in
                false|FALSE|0|no|NO|off|OFF) ;;
                *) log_svcs+=(phonon) ;;
            esac
            dc logs -f -t --tail "$tail_lines" "${log_svcs[@]}"
        elif [[ "$1" == "all" ]]; then
            shift
            dc logs -f -t --tail "$tail_lines" "$@"
        else
            dc logs -f -t --tail "$tail_lines" "$@"
        fi
        ;;
    config-render)
        dc config "$@"
        ;;
    acme-dns)
        # `just acme-dns register` (keeps existing creds) or `just acme-dns check`.
        sub="${1:-register}"; [[ $# -gt 0 ]] && shift
        case "$sub" in
            register) dc run --rm --no-deps ratchet tls acme-dns register --if-missing "$@" ;;
            check) dc run --rm --no-deps ratchet tls acme-dns check "$@" ;;
            *) echo "usage: just acme-dns [register|check]" >&2; exit 2 ;;
        esac
        ;;
    auth)
        # Built-in FIDO2 auth admin inside the running control plane:
        # `just auth bootstrap [--ttl 15m]`, `just auth sessions`, `just auth revoke-all`.
        dc exec ratchet /usr/local/bin/ratchet auth "$@"
        ;;
    llm)
        # Per-user LLM endpoint/model management inside the running control plane:
        # `just llm list|add-endpoint|add-model|set-default|test|grant|grants|revoke`.
        # Pass -T so `--api-key-stdin < /path/to/key` works cleanly over stdin.
        dc exec -T ratchet /usr/local/bin/ratchet llm "$@"
        ;;
    matrix)
        # `just matrix registration`: print the appservice registration file.
        # -T keeps terminal line endings out of the redirected file.
        dc exec -T ratchet /usr/local/bin/ratchet matrix "$@"
        ;;
    vault-reset)
        check_protection
        rc=0
        dc exec ratchet /usr/local/bin/ratchet vault-reset "$@" || rc=$?
        # 3: it could not remove some of the Pods, but perhaps did others
        [[ $rc == 0 || $rc == 3 ]] || exit "$rc"
        dc restart ratchet
        exit "$rc"
        ;;
    open)
        url="https://${TRAEFIK_HOST}"
        echo "Opening ${url} ..."
        if [[ -n "${BROWSER:-}" ]]; then
            "$BROWSER" "$url"
        elif command -v xdg-open >/dev/null 2>&1; then
            xdg-open "$url"
        elif command -v open >/dev/null 2>&1; then
            open "$url"
        else
            echo "$url"
        fi
        ;;
    *)
        echo "Unknown deploy action: $ACTION" >&2
        exit 1
        ;;
esac
