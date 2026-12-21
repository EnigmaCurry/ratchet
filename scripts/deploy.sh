#!/usr/bin/env bash
# deploy.sh — d.rymcg.tech-style Docker Compose lifecycle runner for Ratchet.
# Targets the Docker context configured in `.env` (`RATCHET_DOCKER_CONTEXT` or
# `RATCHET_DOCKER_HOST`, falling back to `DOCKER_CONTEXT` / active context).
# Uses host-network Traefik (`default` project bridge) with TCP TLS passthrough
# (PROXY protocol v2) and Ratchet's built-in FIDO2/WebAuthn authentication.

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
        vault-reset)
            check_protection
            podman exec ratchet /usr/local/bin/ratchet vault-reset "$@"
            exec systemctl --user restart ratchet.service ;;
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
            echo "all users/passkeys, bots, pods and their workspaces. Keeps the data dir's tls/"
            echo "(certificate + acme-dns registration)."
            confirm "Reset ${RATCHET_PROJECT_NAME:-ratchet}?"
            # Stop the installed units (the control-plane containers stay put, stopped).
            systemctl --user stop "${podman_units[@]}" 2>/dev/null || true
            # Remove Pod containers: crypt helpers first (they share the pod PID
            # namespace), then the pod/fw/du sidecars.
            mapfile -t crypt < <(podman ps -a --format '{{.Names}}' | grep -E '^ratchet-crypt-' || true)
            [[ ${#crypt[@]} -gt 0 ]] && podman rm -f "${crypt[@]}" >/dev/null || true
            mapfile -t podctrs < <(podman ps -a --format '{{.Names}}' | grep -E '^ratchet-(pod|fw|du)-' || true)
            [[ ${#podctrs[@]} -gt 0 ]] && podman rm -f "${podctrs[@]}" >/dev/null || true
            # Per-pod networks (label ratchet.pod) and their ratchet-ws-* volumes.
            mapfile -t nets < <(podman network ls --filter label=ratchet.pod --format '{{.Name}}' || true)
            [[ ${#nets[@]} -gt 0 ]] && podman network rm "${nets[@]}" >/dev/null 2>&1 || true
            mapfile -t vols < <(podman volume ls -q | grep '^ratchet-ws-' || true)
            [[ ${#vols[@]} -gt 0 ]] && podman volume rm "${vols[@]}" >/dev/null || true
            find "$DATA_DIR" -mindepth 1 -maxdepth 1 ! -name tls -exec rm -rf {} + 2>/dev/null || true
            echo "==> Reset complete. Run 'just install', then 'just bootstrap' to enroll your first passkey."
            exit 0 ;;
        destroy)
            check_protection
            confirm "Destroy ALL ${RATCHET_PROJECT_NAME:-ratchet} containers, networks, volumes, custom images and ${DATA_DIR} (including the TLS certificate)?"
            bash ./deploy/podman/install.sh uninstall
            # crypt helpers first (share pod PID namespaces), then everything else.
            mapfile -t crypt < <(podman ps -a --format '{{.Names}}' | grep -E '^ratchet-crypt-' || true)
            [[ ${#crypt[@]} -gt 0 ]] && podman rm -f "${crypt[@]}" >/dev/null || true
            mapfile -t ctrs < <(podman ps -a --format '{{.Names}}' | grep -E '^(ratchet|ratchet-phonon|ratchet-transcribe|ratchet-socket-proxy|ratchet-(pod|fw|du)-)' || true)
            [[ ${#ctrs[@]} -gt 0 ]] && podman rm -f "${ctrs[@]}" >/dev/null || true
            mapfile -t nets < <({ podman network ls --filter label=ratchet.pod --format '{{.Name}}'; podman network ls --format '{{.Name}}'; } | grep -E '^ratchet-net(-|$)|^ratchet-control$' | sort -u || true)
            [[ ${#nets[@]} -gt 0 ]] && podman network rm "${nets[@]}" >/dev/null 2>&1 || true
            mapfile -t vols < <(podman volume ls -q | grep -E '^(ratchet-ws-|ratchet-phonon-cache|ratchet-hf-cache)' || true)
            [[ ${#vols[@]} -gt 0 ]] && podman volume rm "${vols[@]}" >/dev/null 2>&1 || true
            mapfile -t imgs < <(podman image ls --format '{{.Repository}}:{{.Tag}}' | grep -E '^(localhost/)?ratchet-pod-img-' || true)
            [[ ${#imgs[@]} -gt 0 ]] && podman image rm "${imgs[@]}" >/dev/null 2>&1 || true
            rm -rf "$DATA_DIR"
            echo "==> Destroy complete."
            exit 0 ;;
        *)
            echo "RATCHET_RUNTIME=podman: action '$ACTION' has no Podman mapping." >&2
            echo "Supported: install, uninstall, start, stop, restart, status, logs, acme-dns, auth, bootstrap, vault-reset, open, config-render, reset, destroy." >&2
            exit 2 ;;
    esac
fi

PROJECT="${RATCHET_PROJECT_NAME:-ratchet}"
SANDBOX_IMG="${RATCHET_SANDBOX_IMAGE:-ratchet-sandbox:latest}"
TRAEFIK_HOST="${RATCHET_TRAEFIK_HOST:-ratchet.d.rymcg.tech}"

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
    if [[ -n "$LLM_NET" || -n "$SEARXNG_NET" ]]; then
        {
            echo "# Auto-generated by scripts/deploy.sh — do not edit by hand."
            echo "services:"
            echo "  ratchet:"
            echo "    networks:"
            [[ -n "$LLM_NET" ]] && echo "      llm-net: {}"
            [[ -n "$SEARXNG_NET" ]] && echo "      searxng-net: {}"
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
        } >"$OVERRIDE_FILE"
        COMPOSE_FILES+=(-f "$OVERRIDE_FILE")
    else
        rm -f "$OVERRIDE_FILE"
    fi
elif [[ -f "$OVERRIDE_FILE" ]]; then
    COMPOSE_FILES+=(-f "$OVERRIDE_FILE")
fi

dc() {
    docker "${DOCKER_ARGS[@]}" compose \
        --project-name "$PROJECT" \
        --env-file "$ENV_FILE" \
        "${COMPOSE_FILES[@]}" \
        "${PROFILE_ARGS[@]}" \
        "$@"
}

# Pod sandboxes are created by Ratchet through the Docker API (not Compose),
# so `compose down` never removes them.
list_pod_resources() {
    docker "${DOCKER_ARGS[@]}" ps -a --format '{{.Names}}' 2>/dev/null | grep '^ratchet-pod-' | sed 's/^/  container /' || true
    docker "${DOCKER_ARGS[@]}" volume ls -q 2>/dev/null | grep '^ratchet-ws-' | sed 's/^/  volume    /' || true
    docker "${DOCKER_ARGS[@]}" network ls --format '{{.Name}}' 2>/dev/null | grep '^ratchet-net-' | sed 's/^/  network   /' || true
}

remove_pod_resources() {
    local names
    names="$(docker "${DOCKER_ARGS[@]}" ps -a --format '{{.Names}}' | grep '^ratchet-pod-' || true)"
    [[ -n "$names" ]] && docker "${DOCKER_ARGS[@]}" rm -f $names >/dev/null
    names="$(docker "${DOCKER_ARGS[@]}" volume ls -q | grep '^ratchet-ws-' || true)"
    [[ -n "$names" ]] && docker "${DOCKER_ARGS[@]}" volume rm $names >/dev/null
    names="$(docker "${DOCKER_ARGS[@]}" network ls --format '{{.Name}}' | grep '^ratchet-net-' || true)"
    [[ -n "$names" ]] && docker "${DOCKER_ARGS[@]}" network rm $names >/dev/null
    return 0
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
        echo "==> Attaching ratchet control plane to external LLM Docker network '${LLM_NET}' (for ${RATCHET_LLM_BASE_URL})"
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
        pods="$(list_pod_resources)"
        if [[ -n "$pods" ]]; then
            echo "Pod resources to delete:"
            printf '%s\n' "$pods"
        fi
        confirm "Destroy ALL ${PROJECT} containers AND persistent volumes (including the TLS certificate) on $(active_target_label)?"
        dc down -v "$@"
        remove_pod_resources
        rm -f "$OVERRIDE_FILE"
        ;;
    reset)
        # Start over with an empty instance but keep /data/tls (acme-dns
        # registration, ACME account and issued certificate), so no new CNAME
        # or certificate order is needed. Model caches are kept too.
        check_protection
        echo "Reset ${PROJECT} on $(active_target_label): delete the database, all users/passkeys,"
        echo "bots, pods and their workspaces. Keeps /data/tls (certificate + acme-dns registration)."
        pods="$(list_pod_resources)"
        if [[ -n "$pods" ]]; then
            echo "Pod resources to delete:"
            printf '%s\n' "$pods"
        fi
        confirm "Reset ${PROJECT}?"
        dc down --remove-orphans
        remove_pod_resources
        echo "==> Wiping ratchet-data volume (keeping /data/tls)..."
        dc run --rm --no-deps -T --entrypoint sh ratchet -c \
            'find /data -mindepth 1 -maxdepth 1 ! -name tls -exec rm -rf {} + && ls -A /data'
        dc down --remove-orphans >/dev/null 2>&1 || true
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
