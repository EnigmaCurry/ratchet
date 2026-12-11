#!/usr/bin/env bash
# deploy.sh — d.rymcg.tech-style Docker Compose lifecycle runner for Ratchet.
# Targets the Docker context configured in `.env` (`RATCHET_DOCKER_CONTEXT` or
# `RATCHET_DOCKER_HOST`, falling back to `DOCKER_CONTEXT` / active context).
# Uses host-network Traefik (`default` project bridge) and `forward-auth@docker`.

set -euo pipefail

ACTION="${1:-status}"
shift || true

ENV_FILE="${ENV_FILE:-.env}"
COMPOSE_FILE="deploy/docker-compose.yml"
OVERRIDE_FILE="deploy/.compose.override.yml"

if [[ ! -f "$ENV_FILE" ]]; then
    echo "Error: ${ENV_FILE} is missing. Run 'just config' first." >&2
    exit 1
fi

dotenv_load() {
    local file="$1" line key val
    while IFS= read -r line || [[ -n "$line" ]]; do
        line="${line#"${line%%[![:space:]]*}"}"
        [[ -z "$line" || "$line" == \#* ]] && continue
        line="${line#export }"
        [[ "$line" =~ ^([A-Za-z_][A-Za-z0-9_]*)=(.*)$ ]] || continue
        key="${BASH_REMATCH[1]}"
        val="${BASH_REMATCH[2]}"
        if [[ "$val" =~ ^\'(.*)\'$ ]]; then
            val="${BASH_REMATCH[1]}"
        elif [[ "$val" =~ ^\"(.*)\"$ ]]; then
            val="${BASH_REMATCH[1]}"
            val="${val//\\\"/\"}"
            val="${val//\\\$/\$}"
            val="${val//\\\\/\\}"
        else
            val="${val%%[[:space:]]#*}"
            val="${val%"${val##*[![:space:]]}"}"
        fi
        export "$key=$val"
    done <"$file"
}

dotenv_load "$ENV_FILE"

PROJECT="${RATCHET_PROJECT_NAME:-ratchet}"
SANDBOX_IMG="${RATCHET_SANDBOX_IMAGE:-ratchet-sandbox:latest}"
TRAEFIK_HOST="${RATCHET_TRAEFIK_HOST:-ratchet.d.rymcg.tech}"
AUTH_GROUP="${RATCHET_OAUTH2_AUTHORIZED_GROUP:-}"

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
SEARXNG_NET=""
case "$ACTION" in
    install|reinstall|start|config-render)
        LLM_NET="$(detect_url_network "${RATCHET_LLM_BASE_URL:-}" "${RATCHET_LLM_NETWORK:-}")"
        SEARXNG_NET="$(detect_url_network "${RATCHET_SEARXNG_URL:-}" "${RATCHET_SEARXNG_NETWORK:-}")"
        if [[ -n "$SEARXNG_NET" && "$SEARXNG_NET" == "$LLM_NET" ]]; then
            SEARXNG_NET=""
        fi
        ;;
    *)
        # Preserve an existing override file for status/logs/stop/uninstall if present
        ;;
esac

COMPOSE_FILES=(-f "$COMPOSE_FILE")
if [[ "$ACTION" =~ ^(install|reinstall|start|config-render)$ ]]; then
    if [[ -n "$AUTH_GROUP" || -n "$LLM_NET" || -n "$SEARXNG_NET" ]]; then
        if [[ -n "$AUTH_GROUP" ]]; then
            export RATCHET_OAUTH2_GROUP_MW_SUFFIX=",${PROJECT}-oauth2@docker"
        else
            export RATCHET_OAUTH2_GROUP_MW_SUFFIX=""
        fi
        {
            echo "# Auto-generated by scripts/deploy.sh — do not edit by hand."
            echo "services:"
            echo "  ratchet:"
            if [[ -n "$LLM_NET" || -n "$SEARXNG_NET" ]]; then
                echo "    networks:"
                [[ -n "$LLM_NET" ]] && echo "      llm-net: {}"
                [[ -n "$SEARXNG_NET" ]] && echo "      searxng-net: {}"
            fi
            if [[ -n "$AUTH_GROUP" ]]; then
                echo "    labels:"
                echo "      - \"traefik.http.middlewares.${PROJECT}-oauth2.plugin.headauth.header.name=X-Auth-Request-Groups\""
                echo "      - \"traefik.http.middlewares.${PROJECT}-oauth2.plugin.headauth.allowed[0]=${AUTH_GROUP}\""
            fi
            if [[ -n "$LLM_NET" || -n "$SEARXNG_NET" ]]; then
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
            fi
        } >"$OVERRIDE_FILE"
        COMPOSE_FILES+=(-f "$OVERRIDE_FILE")
    else
        export RATCHET_OAUTH2_GROUP_MW_SUFFIX=""
        rm -f "$OVERRIDE_FILE"
    fi
elif [[ -f "$OVERRIDE_FILE" ]]; then
    if [[ -n "$AUTH_GROUP" ]]; then
        export RATCHET_OAUTH2_GROUP_MW_SUFFIX=",${PROJECT}-oauth2@docker"
    else
        export RATCHET_OAUTH2_GROUP_MW_SUFFIX=""
    fi
    COMPOSE_FILES+=(-f "$OVERRIDE_FILE")
else
    export RATCHET_OAUTH2_GROUP_MW_SUFFIX=""
fi

dc() {
    docker "${DOCKER_ARGS[@]}" compose \
        --project-name "$PROJECT" \
        --env-file "$ENV_FILE" \
        "${COMPOSE_FILES[@]}" \
        "${PROFILE_ARGS[@]}" \
        "$@"
}

check_protection() {
    case "${RATCHET_INSTANCE_PROTECTION:-false}" in
        true|TRUE|1|yes|YES)
            echo "## Error: refusing to modify protected instance — RATCHET_INSTANCE_PROTECTION=${RATCHET_INSTANCE_PROTECTION} in ${ENV_FILE}." >&2
            exit 1
            ;;
    esac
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

case "$ACTION" in
    install)
        echo "==> Deploying ${PROJECT} to $(active_target_label) (host=${TRAEFIK_HOST}, auth=forward-auth@docker)..."
        if [[ -n "$LLM_NET" ]]; then
            echo "==> Attaching ratchet control plane to external LLM Docker network '${LLM_NET}' (for ${RATCHET_LLM_BASE_URL})"
        fi
        if [[ -z "$(docker "${DOCKER_ARGS[@]}" ps -a -q --filter label=com.docker.compose.service=oauth2-proxy 2>/dev/null || true)" ]]; then
            echo "## Warning: oauth2-proxy container not detected on $(active_target_label); ensure forward-auth@docker is running." >&2
        fi
        echo "==> Building Pod sandbox image (${SANDBOX_IMG})..."
        docker "${DOCKER_ARGS[@]}" build -f deploy/sandbox/Dockerfile -t "$SANDBOX_IMG" deploy/sandbox/
        echo "==> Building and starting Ratchet stack..."
        dc up -d --build --remove-orphans "$@"
        echo ""
        dc ps
        echo ""
        echo "==> Ratchet deployed: https://${TRAEFIK_HOST}"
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
        "$0" uninstall "$@"
        "$0" install "$@"
        ;;
    destroy)
        check_protection
        printf "Destroy ALL %s containers AND persistent volumes on %s? [y/N]: " "$PROJECT" "$(active_target_label)"
        read -r ans
        if [[ "${ans,,}" != "y" && "${ans,,}" != "yes" ]]; then
            echo "Canceled."
            exit 2
        fi
        dc down -v "$@"
        rm -f "$OVERRIDE_FILE"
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
    vault-reset)
        check_protection
        dc exec ratchet /usr/local/bin/ratchet vault-reset "$@"
        dc restart ratchet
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
