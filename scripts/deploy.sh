#!/usr/bin/env bash
# deploy.sh — d.rymcg.tech-style Docker Compose lifecycle runner for Ratchet.
# Targets the Docker context configured in `.env` (`RATCHET_DOCKER_CONTEXT` or
# `RATCHET_DOCKER_HOST`, falling back to `DOCKER_CONTEXT` / active context).

set -euo pipefail

ACTION="${1:-status}"
shift || true

ENV_FILE="${ENV_FILE:-.env}"
COMPOSE_FILE="deploy/docker-compose.yml"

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
TRAEFIK_NET="${RATCHET_TRAEFIK_NETWORK:-traefik}"
TRAEFIK_HOST="${RATCHET_TRAEFIK_HOST:-ratchet.d.rymcg.tech}"

DOCKER_ARGS=()
if [[ -n "${RATCHET_DOCKER_HOST:-}" && -z "${DOCKER_HOST:-}" ]]; then
    export DOCKER_HOST="$RATCHET_DOCKER_HOST"
elif [[ -n "${RATCHET_DOCKER_CONTEXT:-}" && "${RATCHET_DOCKER_CONTEXT}" != "default" && -z "${DOCKER_HOST:-}" ]]; then
    DOCKER_ARGS+=(--context "$RATCHET_DOCKER_CONTEXT")
fi

PROFILE_ARGS=()
case "${RATCHET_ENABLE_TRANSCRIBE:-false}" in
    true|TRUE|1|yes|YES|on|ON)
        PROFILE_ARGS+=(--profile transcribe)
        ;;
esac

dc() {
    docker "${DOCKER_ARGS[@]}" compose \
        --project-name "$PROJECT" \
        --env-file "$ENV_FILE" \
        -f "$COMPOSE_FILE" \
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
        echo "==> Deploying ${PROJECT} to $(active_target_label) (host=${TRAEFIK_HOST})..."
        if ! docker "${DOCKER_ARGS[@]}" network inspect "$TRAEFIK_NET" >/dev/null 2>&1; then
            echo "## Warning: external Docker network '${TRAEFIK_NET}' does not exist on $(active_target_label)." >&2
            echo "## Creating external bridge network '${TRAEFIK_NET}' so Compose can attach (ensure Traefik is connected to '${TRAEFIK_NET}')." >&2
            docker "${DOCKER_ARGS[@]}" network create "$TRAEFIK_NET" >/dev/null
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
        ;;
    status|ps)
        dc ps -a "$@"
        ;;
    logs)
        dc logs -f -t "$@"
        ;;
    config-render)
        dc config "$@"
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
