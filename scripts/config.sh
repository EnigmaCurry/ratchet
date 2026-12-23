#!/usr/bin/env bash
# config.sh — Interactive .env configuration wizard for Ratchet. Asks which
# container runtime `just install` should deploy (docker Compose or rootless
# Podman Quadlet) plus every option, and writes them to .env.
# Usage:
#   just config              # interactive prompt wizard (preserves existing .env values)
#   just config --defaults   # non-interactive initialization from defaults / server probe

set -euo pipefail

ENV_FILE="${ENV_FILE:-.env}"
DIST_FILE="${DIST_FILE:-.env.example}"
NON_INTERACTIVE=0
if [[ "${1:-}" == "--defaults" ]] || [[ ! -t 0 ]]; then
    NON_INTERACTIVE=1
fi

detect_docker_context() {
    if [[ -n "${DOCKER_CONTEXT:-}" ]]; then
        printf '%s\n' "$DOCKER_CONTEXT"
        return
    fi
    if command -v docker >/dev/null 2>&1; then
        local ctx
        ctx="$(docker context show 2>/dev/null || true)"
        if [[ -n "$ctx" ]]; then
            printf '%s\n' "$ctx"
            return
        fi
    fi
    local cfg="${DOCKER_CONFIG:-$HOME/.docker}/config.json"
    if [[ -f "$cfg" ]] && command -v jq >/dev/null 2>&1; then
        local ctx
        ctx="$(jq -r '.currentContext // empty' "$cfg" 2>/dev/null || true)"
        if [[ -n "$ctx" ]]; then
            printf '%s\n' "$ctx"
            return
        fi
    fi
    printf 'default\n'
}

dotenv_get() {
    local file="$1" key="$2"
    if [[ ! -f "$file" ]]; then
        return 0
    fi
    KEY="$key" awk '
        BEGIN { k = ENVIRON["KEY"]; val = ""; has = 0 }
        $0 ~ "^[[:space:]]*" k "=" {
            line = $0
            sub("^[[:space:]]*" k "=", "", line)
            if (line ~ /^".*"$/) {
                line = substr(line, 2, length(line) - 2)
                gsub(/\\"/, "\"", line)
                gsub(/\\\\/, "\\", line)
            } else if (line ~ /^\x27.*\x27$/) {
                line = substr(line, 2, length(line) - 2)
            }
            val = line
            has = 1
        }
        END { if (has && val != "") print val }
    ' "$file"
}

dotenv_format_val() {
    local val="$1"
    if [[ -z "$val" ]] || [[ "$val" =~ ^[A-Za-z0-9_./:@+=-]+$ ]]; then
        printf '%s' "$val"
    elif [[ "$val" != *"'"* ]]; then
        printf "'%s'" "$val"
    else
        local esc="${val//\\/\\\\}"
        esc="${esc//\"/\\\"}"
        esc="${esc//\$/\\\$}"
        printf '"%s"' "$esc"
    fi
}

dotenv_set() {
    local file="$1" key="$2" val="$3"
    local formatted tmp
    formatted="$(dotenv_format_val "$val")"
    tmp="$(mktemp)"
    KEY="$key" VAL="$formatted" awk '
        BEGIN { k = ENVIRON["KEY"]; v = ENVIRON["VAL"]; found = 0 }
        $0 ~ "^[[:space:]]*" k "=" {
            if (!found) {
                print k "=" v
                found = 1
            }
            next
        }
        { print }
        END {
            if (!found) {
                print k "=" v
            }
        }
    ' "$file" >"$tmp"
    mv "$tmp" "$file"
}

dotenv_delete() {
    local file="$1" key="$2"
    [[ -f "$file" ]] || return 0
    local tmp
    tmp="$(mktemp)"
    KEY="$key" awk '
        BEGIN { k = ENVIRON["KEY"] }
        $0 ~ "^[[:space:]]*" k "=" { next }
        { print }
    ' "$file" >"$tmp"
    mv "$tmp" "$file"
}

cur_or_default() {
    local key="$1" fallback="$2"
    local v
    v="$(dotenv_get "$ENV_FILE" "$key")"
    if [[ -n "$v" ]]; then
        printf '%s' "$v"
    else
        printf '%s' "$fallback"
    fi
}

ask_var() {
    local key="$1" prompt="$2" default_val="$3"
    local current answer
    current="$(cur_or_default "$key" "$default_val")"
    if [[ "$NON_INTERACTIVE" -eq 1 ]]; then
        dotenv_set "$ENV_FILE" "$key" "$current"
        printf '  %s=%s\n' "$key" "$current"
        return
    fi
    printf '\n%s\n' "$prompt"
    read -r -e -p "${key}: " -i "$current" answer
    dotenv_set "$ENV_FILE" "$key" "$answer"
}

# ask_required — ask_var, repeated until the answer is not blank.
ask_required() {
    while :; do
        ask_var "$@"
        [[ -z "$(dotenv_get "$ENV_FILE" "$1")" ]] || return 0
        printf '  ! %s cannot be empty\n' "$1" >&2
    done
}

ask_secret() {
    local key="$1" prompt="$2"
    local current answer hint
    current="$(dotenv_get "$ENV_FILE" "$key")"
    if [[ "$NON_INTERACTIVE" -eq 1 ]]; then
        dotenv_set "$ENV_FILE" "$key" "$current"
        return
    fi
    if [[ -n "$current" ]]; then
        hint=" [leave blank to keep existing secret]"
    else
        hint=" [optional]"
    fi
    printf '\n%s%s\n' "$prompt" "$hint"
    read -r -s -p "${key}: " answer
    printf '\n'
    if [[ -n "$answer" ]]; then
        dotenv_set "$ENV_FILE" "$key" "$answer"
    elif [[ -n "$current" ]]; then
        dotenv_set "$ENV_FILE" "$key" "$current"
    fi
}

# Server discovery state populated by probe_server
SERVER_REACHABLE=0
SERVER_PROBE_TARGET=""
SERVER_HAS_TRAEFIK=0
SERVER_HAS_OAUTH2_PROXY=0
SERVER_HAS_BIFROST=0
SERVER_BIFROST_NET=""
SERVER_ROOT_DOMAIN=""
SERVER_SEARXNG_URL=""

probe_server() {
    local ctx="$1"
    command -v docker >/dev/null 2>&1 || return 0
    [[ "${RATCHET_SKIP_PROBE:-0}" == "1" ]] && return 0

    local docker_host="${DOCKER_HOST:-${RATCHET_DOCKER_HOST:-}}"
    if [[ -z "$docker_host" ]]; then
        docker_host="$(dotenv_get "$ENV_FILE" "RATCHET_DOCKER_HOST")"
    fi

    local -a dcmd=(docker)
    if [[ -n "$docker_host" ]]; then
        dcmd=(env "DOCKER_HOST=$docker_host" docker)
        SERVER_PROBE_TARGET="$docker_host"
    else
        SERVER_PROBE_TARGET="context ${ctx}"
        if [[ -n "$ctx" && "$ctx" != "default" ]]; then
            dcmd+=(--context "$ctx")
        fi
    fi

    local ids
    if ! ids="$("${dcmd[@]}" ps -a -q 2>/dev/null)"; then
        return 0
    fi
    SERVER_REACHABLE=1
    [[ -n "$ids" ]] || return 0

    if ! command -v jq >/dev/null 2>&1; then
        if [[ -n "$("${dcmd[@]}" ps -a -q --filter label=com.docker.compose.service=oauth2-proxy 2>/dev/null)" ]]; then
            SERVER_HAS_OAUTH2_PROXY=1
        fi
        if [[ -n "$("${dcmd[@]}" ps -a -q --filter label=com.docker.compose.service=traefik 2>/dev/null)" ]]; then
            SERVER_HAS_TRAEFIK=1
        fi
        return 0
    fi

    local inspect_json
    # shellcheck disable=SC2086
    inspect_json="$("${dcmd[@]}" inspect $ids 2>/dev/null || true)"
    [[ -n "$inspect_json" ]] || return 0

    if jq -e '.[] | select((.Config.Labels["com.docker.compose.service"] // "") == "traefik")' >/dev/null 2>&1 <<<"$inspect_json"; then
        SERVER_HAS_TRAEFIK=1
    fi
    if jq -e '.[] | select((.Config.Labels["com.docker.compose.service"] // "") == "oauth2-proxy" or (.Config.Labels["traefik.http.middlewares.forward-auth.forwardAuth.address"] // "") != "")' >/dev/null 2>&1 <<<"$inspect_json"; then
        SERVER_HAS_OAUTH2_PROXY=1
    fi
    if jq -e '.[] | select((.Config.Labels["com.docker.compose.service"] // "") == "bifrost")' >/dev/null 2>&1 <<<"$inspect_json"; then
        SERVER_HAS_BIFROST=1
        SERVER_BIFROST_NET="$(jq -r '
            [.[] | select((.Config.Labels["com.docker.compose.service"] // "") == "bifrost")][0] as $c |
            (($c.Config.Labels["com.docker.compose.project"] // "") + "_default") as $proj_net |
            ($c.NetworkSettings.Networks // {} | keys) as $nets |
            if ($nets | index($proj_net)) != null then $proj_net
            else ($nets | first // empty)
            end
        ' <<<"$inspect_json" 2>/dev/null || true)"
    fi

    # Detect server TRAEFIK_ROOT_DOMAIN (from traefik env or oauth2-proxy Host rule)
    SERVER_ROOT_DOMAIN="$(jq -r '
        [
            (.[] | .Config.Env[]? | select(startswith("TRAEFIK_ROOT_DOMAIN=")) | sub("^TRAEFIK_ROOT_DOMAIN="; "")),
            (.[] | select((.Config.Labels["com.docker.compose.service"] // "") == "oauth2-proxy")
                 | .Config.Env[]? | select(startswith("OAUTH2_PROXY_COOKIE_DOMAIN=")) | sub("^OAUTH2_PROXY_COOKIE_DOMAIN=\\.?"; "")),
            (.[] | select((.Config.Labels["com.docker.compose.service"] // "") == "oauth2-proxy")
                 | .Config.Env[]? | select(startswith("OAUTH2_PROXY_HOST=")) | sub("^OAUTH2_PROXY_HOST=[^.]+\\."; ""))
        ] | map(select(length > 0)) | first // empty
    ' <<<"$inspect_json" 2>/dev/null || true)"

    # Detect deployed SearXNG URL if installed on the same d.rymcg.tech server
    local sx_host
    sx_host="$(jq -r '
        [
            (.[] | select((.Config.Labels["com.docker.compose.service"] // "") == "searxng")
                 | .Config.Env[]? | select(startswith("SEARXNG_BASE_URL=")) | sub("^SEARXNG_BASE_URL="; "") | sub("/+$"; ""))
        ] | map(select(length > 0 and (contains("localhost") | not))) | first // empty
    ' <<<"$inspect_json" 2>/dev/null || true)"
    if [[ -n "$sx_host" ]]; then
        SERVER_SEARXNG_URL="$sx_host"
    fi
}

ACTIVE_CTX="$(detect_docker_context)"

FRESH_ENV=0
if [[ ! -f "$ENV_FILE" ]]; then
    cp "$DIST_FILE" "$ENV_FILE"
    FRESH_ENV=1
    # .env.example keeps local-dev defaults (dev/selfsigned) for `just config-dist` + `just run`.
    # A fresh .env initialized by `just config` defaults to production values (fido/acme-alpn).
    dotenv_set "$ENV_FILE" "RATCHET_AUTH_MODE" "fido"
    dotenv_set "$ENV_FILE" "RATCHET_TLS_MODE" "acme-alpn"
fi
chmod 600 "$ENV_FILE" 2>/dev/null || true

# Clean up obsolete non-d.rymcg.tech keys from earlier .env files
dotenv_delete "$ENV_FILE" "RATCHET_TRAEFIK_AUTH_MIDDLEWARE"
dotenv_delete "$ENV_FILE" "RATCHET_TRAEFIK_NETWORK"

if [[ "$FRESH_ENV" -eq 1 && -n "$ACTIVE_CTX" ]]; then
    dotenv_set "$ENV_FILE" "RATCHET_DOCKER_CONTEXT" "$ACTIVE_CTX"
fi

# The runtime decides which backend `just install` deploys (Docker Compose or
# rootless Podman Quadlet). Ask first — the wizard and `just install` follow it.
ask_var "RATCHET_RUNTIME" \
    "Deploy with which container runtime? (docker | podman)" \
    "docker"
RUNTIME="$(dotenv_get "$ENV_FILE" "RATCHET_RUNTIME")"
RUNTIME="${RUNTIME:-docker}"
# Always defined (the Docker branch re-reads it after asking); the STT/TTS prompt
# hints and summary reference it under `set -u`.
CFG_CTX="$(dotenv_get "$ENV_FILE" "RATCHET_DOCKER_CONTEXT")"

printf '\n============================================================\n'
printf ' Ratchet Configuration Wizard (%s)\n' "$ENV_FILE"
if [[ "$RUNTIME" == "podman" ]]; then
    printf ' Runtime: rootless Podman (Quadlet) — this host, Ratchet binds the port directly\n'
else
    printf ' Runtime: Docker Compose — active context: %s\n' "$ACTIVE_CTX"
fi
printf '============================================================\n'

if [[ "$RUNTIME" != "podman" ]]; then
    ask_var "RATCHET_DOCKER_CONTEXT" \
        "Docker context to deploy Ratchet and Pod sandboxes onto" \
        "$ACTIVE_CTX"

    CFG_CTX="$(dotenv_get "$ENV_FILE" "RATCHET_DOCKER_CONTEXT")"

    probe_server "$CFG_CTX"
    if [[ "$SERVER_REACHABLE" -eq 1 ]]; then
        if [[ "$SERVER_HAS_TRAEFIK" -eq 1 ]]; then
            printf '  ✓ Detected d.rymcg.tech Traefik (host network) on %s\n' "$SERVER_PROBE_TARGET"
        else
            printf '  ! Warning: Traefik container not found on %s\n' "$SERVER_PROBE_TARGET"
        fi
        if [[ "$SERVER_HAS_BIFROST" -eq 1 ]]; then
            printf '  ✓ Detected Bifrost on %s (network=%s — http://bifrost:8080/v1 auto-linked on install)\n' "$SERVER_PROBE_TARGET" "${SERVER_BIFROST_NET:-bifrost_default}"
        fi
    fi
fi

if [[ "$RUNTIME" == "podman" ]]; then
    AUTH_PROMPT="Auth mode? (fido = WebAuthn passkeys | dev = no passkey; dev is only sensible on loopback)"
else
    AUTH_PROMPT="Auth mode? (fido = WebAuthn passkeys [recommended for Docker Compose]; dev is local/Podman only)"
fi
ask_var "RATCHET_AUTH_MODE" \
    "$AUTH_PROMPT" \
    "fido"
CHOSEN_AUTH="$(dotenv_get "$ENV_FILE" "RATCHET_AUTH_MODE")"
if [[ "$RUNTIME" != "podman" && "${CHOSEN_AUTH,,}" == "dev" ]]; then
    printf '  ! Warning: RATCHET_AUTH_MODE=dev is not supported in Docker Compose deployments\n' >&2
    printf '    (deploy/docker-compose.yml intentionally omits RATCHET_DEV_USER). Leaving\n' >&2
    printf '    RATCHET_AUTH_MODE=dev untouched in %s; switch to fido before '\''just install'\''\n' "$ENV_FILE" >&2
    printf '    (or use '\''just run'\'' / '\''just podman-dev'\'' for local dev).\n' >&2
fi

DEFAULT_TRAEFIK_HOST="ratchet.d.rymcg.tech"
if [[ -n "$SERVER_ROOT_DOMAIN" ]]; then
    DEFAULT_TRAEFIK_HOST="ratchet.${SERVER_ROOT_DOMAIN}"
    if [[ "$FRESH_ENV" -eq 1 ]] || [[ "$(dotenv_get "$ENV_FILE" "RATCHET_TRAEFIK_HOST")" == "ratchet.d.rymcg.tech" ]]; then
        dotenv_set "$ENV_FILE" "RATCHET_TRAEFIK_HOST" "$DEFAULT_TRAEFIK_HOST"
    fi
fi

ask_var "RATCHET_TRAEFIK_HOST" \
    "Ratchet public domain — TLS certificate name and WebAuthn origin" \
    "$DEFAULT_TRAEFIK_HOST"

ask_var "RATCHET_TLS_MODE" \
    "In-app TLS mode (acme-alpn | acme-dns | files | selfsigned). ACME is recommended; files uses your own certificate, for a private CA or a host that cannot use ACME" \
    "acme-alpn"

CHOSEN_TLS="$(dotenv_get "$ENV_FILE" "RATCHET_TLS_MODE")"
if [[ "${CHOSEN_TLS,,}" == "files" ]]; then
    ask_required "RATCHET_TLS_CERT_FILE" \
        "PEM certificate chain, as a path inside the container (/data is the instance data volume)" \
        "/data/tls/fullchain.pem"
    ask_required "RATCHET_TLS_KEY_FILE" \
        "PEM private key, as a path inside the container" \
        "/data/tls/privkey.pem"
fi

ask_var "RATCHET_ACME_EMAIL" \
    "Email address for Let's Encrypt ACME account (recommended for acme-alpn/acme-dns)" \
    ""

if [[ "$(dotenv_get "$ENV_FILE" "RATCHET_TLS_MODE")" == "acme-dns" ]]; then
    ask_var "RATCHET_ACME_DNS_SERVER" \
        "acme-dns API server URL for DNS-01 (public default, or your own acme-dns instance)" \
        "https://auth.acme-dns.io"
fi

ask_var "RATCHET_PREVIEW_DOMAIN" \
    "Pod Preview domain, e.g. ratchet-preview.example.com (needs wildcard DNS and TLS mode acme-dns or files; blank to disable)" \
    ""
PREVIEW_DOMAIN_VAL="$(dotenv_get "$ENV_FILE" "RATCHET_PREVIEW_DOMAIN")"
if [[ -n "$PREVIEW_DOMAIN_VAL" ]]; then
    # Normalize to match Go's normalizePreviewDomain (lowercase, strip whitespace,
    # leading "*." / dots, and trailing dots) so Traefik's HostSNIRegexp matches.
    PREVIEW_DOMAIN_NORM="${PREVIEW_DOMAIN_VAL,,}"
    PREVIEW_DOMAIN_NORM="${PREVIEW_DOMAIN_NORM#"${PREVIEW_DOMAIN_NORM%%[![:space:]]*}"}"
    PREVIEW_DOMAIN_NORM="${PREVIEW_DOMAIN_NORM%"${PREVIEW_DOMAIN_NORM##*[![:space:]]}"}"
    PREVIEW_DOMAIN_NORM="${PREVIEW_DOMAIN_NORM#\*.}"
    while [[ "$PREVIEW_DOMAIN_NORM" == .* ]]; do PREVIEW_DOMAIN_NORM="${PREVIEW_DOMAIN_NORM#.}"; done
    while [[ "$PREVIEW_DOMAIN_NORM" == *. ]]; do PREVIEW_DOMAIN_NORM="${PREVIEW_DOMAIN_NORM%.}"; done
    if [[ "$PREVIEW_DOMAIN_NORM" != "$PREVIEW_DOMAIN_VAL" ]]; then
        dotenv_set "$ENV_FILE" "RATCHET_PREVIEW_DOMAIN" "$PREVIEW_DOMAIN_NORM"
    fi
fi

if [[ "$RUNTIME" != "podman" && "$SERVER_HAS_BIFROST" -eq 1 ]]; then
    ask_var "RATCHET_LLM_NETWORK" \
        "External Docker network to join so admins can reach Bifrost (e.g. http://bifrost:8080/v1 in Models & Endpoints)" \
        "${SERVER_BIFROST_NET:-bifrost_default}"
fi

ask_var "RATCHET_DEFAULT_CONTEXT_WINDOW" \
    "Default per-bot context window in tokens (compaction triggers at RATCHET_COMPACT_HIGH_PCT of it, less the reply's max_tokens)" \
    "262144"

ask_var "RATCHET_ENABLE_TRANSCRIBE" \
    "Deploy Cohere Transcribe 2.0 voice STT service with 'just install'? (false / true for NVIDIA CDI GPU / cpu)" \
    "false"

ENABLE_STT="$(dotenv_get "$ENV_FILE" "RATCHET_ENABLE_TRANSCRIBE")"
DEFAULT_STT_URL=""
case "${ENABLE_STT,,}" in
    true|1|yes|cuda|gpu|cpu)
        DEFAULT_STT_URL="http://transcribe:8000/v1"
        ;;
esac

ask_var "RATCHET_STT_BASE_URL" \
    "Speech-to-text endpoint (http://transcribe:8000/v1 in Compose, or ssh://${CFG_CTX}:8091/v1 for local dev)" \
    "$DEFAULT_STT_URL"

case "${ENABLE_STT,,}" in
    true|1|yes|cuda|gpu|cpu)
        ask_secret "HF_TOKEN" \
            "Hugging Face token for downloading CohereLabs/cohere-transcribe-2.0 weights"
        ;;
esac

ask_var "RATCHET_ENABLE_TTS" \
    "Deploy Gradium Phonon CPU TTS service with 'just install'? (true/false)" \
    "true"

ENABLE_TTS="$(dotenv_get "$ENV_FILE" "RATCHET_ENABLE_TTS")"
DEFAULT_TTS_URL=""
TTS_URL_HINT=""
case "${ENABLE_TTS,,}" in
    true|1|yes|on)
        if [[ "$RUNTIME" == "podman" ]]; then
            DEFAULT_TTS_URL="http://ratchet-phonon:8880/v1"
            TTS_URL_HINT="http://ratchet-phonon:8880/v1 in Podman (the phonon alias also works)"
        else
            DEFAULT_TTS_URL="http://phonon:8880/v1"
            TTS_URL_HINT="http://phonon:8880/v1 in Compose"
        fi
        ;;
esac

ask_var "RATCHET_TTS_BASE_URL" \
    "Text-to-speech endpoint (${TTS_URL_HINT:-http://phonon:8880/v1 in Compose}, or ssh://${CFG_CTX}:8892/v1 for local dev; empty disables)" \
    "$DEFAULT_TTS_URL"

ask_var "RATCHET_TTS_DEFAULT_VOICE" \
    "Default Phonon voice" \
    "default"

DEFAULT_SEARXNG_URL="$SERVER_SEARXNG_URL"
ask_var "RATCHET_SEARXNG_URL" \
    "Optional SearXNG base URL for web_search (leave empty to omit web_search tool)" \
    "$DEFAULT_SEARXNG_URL"

ask_var "RATCHET_MATRIX_ENABLED" \
    "Enable the Matrix bridge, to chat with bots through your own Matrix homeserver? (true/false)" \
    "false"
MATRIX_ON="$(dotenv_get "$ENV_FILE" "RATCHET_MATRIX_ENABLED")"
case "${MATRIX_ON,,}" in
    true|1|yes|on)
        ask_var "RATCHET_MATRIX_HOMESERVER_URL" \
            "Matrix homeserver URL, as reached from Ratchet, e.g. https://matrix.example.com" \
            ""
        ask_var "RATCHET_MATRIX_SERVER_NAME" \
            "Matrix server name (the part after ':' in your Matrix user ID)" \
            ""
        ask_var "RATCHET_MATRIX_PREFIX" \
            "Name prefix for the bridge's Matrix users (must be unique per Ratchet instance on that homeserver)" \
            "ratchet"
        ask_var "RATCHET_MATRIX_APPSERVICE_URL" \
            "Ratchet's URL as reached from the homeserver (blank for Ratchet's public URL)" \
            ""
        for key in RATCHET_MATRIX_AS_TOKEN RATCHET_MATRIX_HS_TOKEN; do
            if [[ -z "$(dotenv_get "$ENV_FILE" "$key")" ]]; then
                dotenv_set "$ENV_FILE" "$key" "$(od -An -N32 -tx1 /dev/urandom | tr -d ' \n')"
                printf '\nGenerated %s.\n' "$key"
            fi
        done
        ;;
esac

ask_var "RATCHET_INSTANCE_PROTECTION" \
    "Enable instance protection against accidental uninstall/destroy? (false/true)" \
    "false"

if [[ "$RUNTIME" == "podman" ]]; then
    ask_var "RATCHET_PODMAN_PORT" \
        "Host HTTPS port for the Podman stack (443 rootless needs net.ipv4.ip_unprivileged_port_start<=443; pick a higher port otherwise)" \
        "443"
    ask_var "RATCHET_PODMAN_DATA_DIR" \
        "Instance state directory (SQLite DB, TLS cert, blobs, Pod workspaces)" \
        "$HOME/.local/share/ratchet-podman/data"
fi

# Ensure non-prompted defaults remain present in .env
dotenv_set "$ENV_FILE" "RATCHET_PROJECT_NAME" "$(cur_or_default "RATCHET_PROJECT_NAME" "ratchet")"
dotenv_set "$ENV_FILE" "RATCHET_TRAEFIK_ENTRYPOINT" "$(cur_or_default "RATCHET_TRAEFIK_ENTRYPOINT" "websecure")"

chmod 600 "$ENV_FILE" 2>/dev/null || true

FINAL_HOST="$(dotenv_get "$ENV_FILE" "RATCHET_TRAEFIK_HOST")"
FINAL_TLS="$(dotenv_get "$ENV_FILE" "RATCHET_TLS_MODE")"
FINAL_AUTH="$(dotenv_get "$ENV_FILE" "RATCHET_AUTH_MODE")"
printf '\n------------------------------------------------------------\n'
if [[ "$RUNTIME" == "podman" ]]; then
    printf ' Configured %s (runtime=podman, host=%s, tls=%s, auth=%s)\n' "$ENV_FILE" "$FINAL_HOST" "${FINAL_TLS:-acme-alpn}" "${FINAL_AUTH:-fido}"
else
    printf ' Configured %s (context=%s, host=%s, tls=passthrough/%s, auth=%s)\n' "$ENV_FILE" "${CFG_CTX:-}" "$FINAL_HOST" "${FINAL_TLS:-acme-alpn}" "${FINAL_AUTH:-fido}"
fi
printf '%s\n\n' '------------------------------------------------------------'
printf "Remember to run the 'install' command to deploy your changes:\n\n"
printf '   just install\n\n'
printf 'Note: LLM endpoints and models are configured per user account in the Web UI\n'
printf 'on first sign-in (or headlessly with `ratchet llm`).\n\n'
if [[ "${FINAL_TLS:-}" == "acme-dns" ]]; then
    printf 'TLS mode is acme-dns: `just install` registers with %s\n' "$(cur_or_default "RATCHET_ACME_DNS_SERVER" "https://auth.acme-dns.io")"
    printf '(an existing registration is kept) and prints a CNAME record:\n\n'
    printf '   _acme-challenge.%s CNAME <id>.<acme-dns-domain>.\n\n' "$FINAL_HOST"
    printf 'Publish that record in DNS, then verify and restart:\n\n'
    printf '   just acme-dns check\n'
    printf '   just restart\n\n'
    printf 'Run `just acme-dns` at any time to print the record again.\n\n'
fi
if [[ "${FINAL_TLS,,}" == "files" ]]; then
    printf 'TLS mode is files: these must exist, readable by the user Ratchet runs as,\n'
    printf 'before you install, or the container keeps restarting:\n\n'
    printf '   %s\n' "$(dotenv_get "$ENV_FILE" "RATCHET_TLS_CERT_FILE")" "$(dotenv_get "$ENV_FILE" "RATCHET_TLS_KEY_FILE")"
    if [[ "$RUNTIME" == "podman" ]]; then
        printf '\nThese are paths inside the container; /data is %s on this host.\n' "$(dotenv_get "$ENV_FILE" "RATCHET_PODMAN_DATA_DIR")"
    else
        printf '\nThese are paths inside the container; /data is the ratchet-data volume.\n'
    fi
    printf 'See "Using your own certificate" in docs/setup.md.\n\n'
fi
FINAL_PREVIEW="$(dotenv_get "$ENV_FILE" "RATCHET_PREVIEW_DOMAIN")"
if [[ -n "${FINAL_PREVIEW:-}" ]]; then
    printf 'Pod Preview is on for %s. It needs:\n\n' "$FINAL_PREVIEW"
    printf '   a wildcard DNS record   *.%s   pointing at this server\n' "$FINAL_PREVIEW"
    if [[ "${FINAL_TLS:-}" == "acme-dns" ]]; then
        printf '   a second CNAME          _acme-challenge.%s   (printed by `just install`)\n' "$FINAL_PREVIEW"
    elif [[ "${FINAL_TLS:-}" == "files" ]]; then
        printf '   a certificate that also covers *.%s\n' "$FINAL_PREVIEW"
    fi
    printf '\n'
    if [[ "${FINAL_TLS:-acme-alpn}" == "acme-alpn" ]]; then
        printf 'WARNING: RATCHET_TLS_MODE=acme-alpn cannot issue the wildcard certificate\n'
        printf 'Pod Preview needs, and Ratchet will refuse to start. Run `just config`\n'
        printf 'again and choose acme-dns (or files), or clear RATCHET_PREVIEW_DOMAIN.\n\n'
    fi
fi
case "${MATRIX_ON,,}" in
    true|1|yes|on)
        printf 'The Matrix bridge is on. After `just install`, register it with your homeserver:\n\n'
        printf '   just matrix registration > ratchet-registration.yaml\n\n'
        printf 'That file contains secrets. See docs/matrix-bridge.md.\n\n'
        ;;
esac
