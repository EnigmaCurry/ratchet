#!/usr/bin/env bash
# config.sh — Interactive d.rymcg.tech-style .env configuration wizard for Ratchet.
# Usage:
#   just config              # interactive prompt wizard (preserves existing .env values)
#   just config --defaults   # non-interactive initialization from defaults / current env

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

ACTIVE_CTX="$(detect_docker_context)"

FRESH_ENV=0
if [[ ! -f "$ENV_FILE" ]]; then
    cp "$DIST_FILE" "$ENV_FILE"
    FRESH_ENV=1
fi
chmod 600 "$ENV_FILE" 2>/dev/null || true

if [[ "$FRESH_ENV" -eq 1 && -n "$ACTIVE_CTX" ]]; then
    dotenv_set "$ENV_FILE" "RATCHET_DOCKER_CONTEXT" "$ACTIVE_CTX"
fi

printf '\n============================================================\n'
printf ' Ratchet Configuration Wizard (%s)\n' "$ENV_FILE"
printf ' Active Docker context: %s\n' "$ACTIVE_CTX"
printf '============================================================\n'

ask_var "RATCHET_DOCKER_CONTEXT" \
    "Docker context to deploy Ratchet and Pod sandboxes onto" \
    "$ACTIVE_CTX"

CFG_CTX="$(dotenv_get "$ENV_FILE" "RATCHET_DOCKER_CONTEXT")"

ask_var "RATCHET_PROJECT_NAME" \
    "Docker Compose project / instance name" \
    "ratchet"

ask_var "RATCHET_TRAEFIK_HOST" \
    "Traefik public domain name for Ratchet" \
    "ratchet.d.rymcg.tech"

ask_var "RATCHET_TRAEFIK_ENTRYPOINT" \
    "Traefik HTTPS entrypoint name" \
    "websecure"

ask_var "RATCHET_TRAEFIK_AUTH_MIDDLEWARE" \
    "Traefik oauth2-proxy ForwardAuth middleware (e.g. oauth2-proxy@file or oauth2-proxy@docker)" \
    "oauth2-proxy@file"

ask_var "RATCHET_TRAEFIK_NETWORK" \
    "External Traefik Docker network name" \
    "traefik"

ask_var "RATCHET_LLM_BASE_URL" \
    "Bifrost / OpenAI-compatible LLM base URL" \
    "http://bifrost:8080/v1"

ask_secret "RATCHET_LLM_API_KEY" \
    "Bifrost / LLM bearer token"

ask_var "RATCHET_LLM_DEFAULT_MODEL" \
    "Default LLM model identifier" \
    "Qwen4-35B-A3B"

ask_var "RATCHET_ENABLE_TRANSCRIBE" \
    "Deploy GPU Cohere Transcribe 2.0 voice STT service with 'just install'? (true/false)" \
    "false"

ENABLE_STT="$(dotenv_get "$ENV_FILE" "RATCHET_ENABLE_TRANSCRIBE")"
DEFAULT_STT_URL=""
if [[ "${ENABLE_STT,,}" == "true" || "${ENABLE_STT}" == "1" || "${ENABLE_STT,,}" == "yes" ]]; then
    DEFAULT_STT_URL="http://transcribe:8000/v1"
fi

ask_var "RATCHET_STT_BASE_URL" \
    "Speech-to-text endpoint (http://transcribe:8000/v1 in Compose, or ssh://${CFG_CTX}:8091/v1 for local dev)" \
    "$DEFAULT_STT_URL"

if [[ "${ENABLE_STT,,}" == "true" || "${ENABLE_STT}" == "1" || "${ENABLE_STT,,}" == "yes" ]]; then
    ask_secret "HF_TOKEN" \
        "Hugging Face token for downloading CohereLabs/cohere-transcribe-2.0 weights"
fi

ask_var "RATCHET_SEARXNG_URL" \
    "Optional SearXNG base URL for web_search (leave empty to omit web_search tool)" \
    ""

ask_var "RATCHET_INSTANCE_PROTECTION" \
    "Enable instance protection against accidental uninstall/destroy? (false/true)" \
    "false"

chmod 600 "$ENV_FILE" 2>/dev/null || true

FINAL_HOST="$(dotenv_get "$ENV_FILE" "RATCHET_TRAEFIK_HOST")"
printf '\n------------------------------------------------------------\n'
printf ' Configured %s (context=%s, host=%s)\n' "$ENV_FILE" "$CFG_CTX" "$FINAL_HOST"
printf '%s\n\n' '------------------------------------------------------------'
printf "Remember to run the 'install' command to deploy your changes:\n\n"
printf '   just install\n\n'
