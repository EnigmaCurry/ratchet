# shellcheck shell=bash
# dotenv.sh — safe KEY=VALUE .env loader shared by scripts/deploy.sh and
# deploy/podman/install.sh. Parses lines without executing shell syntax and
# exports only allowlisted configuration keys so a hostile or careless .env
# cannot hijack execution (PATH, LD_PRELOAD, BASH_ENV, ...) or overwrite
# script-internal variables.

dotenv_key_allowed() {
    case "$1" in
        # Internal test-only preflight overrides must come from process env, not .env.
        RATCHET_SUBUID_FILE|RATCHET_SUBGID_FILE|RATCHET_CGROUP_V2_FILE|RATCHET_USER_CGROUP_FILE)
            return 1
            ;;
        RATCHET_*|BIFROST_*|COHERE_ASR_*|PTTS_*|SYNC_*)
            return 0
            ;;
        HF_TOKEN|LLM_MAX_CONCURRENT)
            return 0
            ;;
        TRANSCRIBE_BIND|TRANSCRIBE_PORT|PHONON_BIND|PHONON_PORT)
            return 0
            ;;
        DOCKER_HOST|DOCKER_CONTEXT|CONTAINER_HOST)
            return 0
            ;;
        COMPOSE_PROFILES|DOCKER_BUILDKIT|BUILDKIT_PROGRESS|TZ)
            return 0
            ;;
        HTTP_PROXY|HTTPS_PROXY|NO_PROXY|http_proxy|https_proxy|no_proxy)
            return 0
            ;;
        IDLE_REAP_GRACE_SECONDS|MAX_BOT_HOPS)
            return 0
            ;;
        *)
            return 1
            ;;
    esac
}

dotenv_load() {
    local file="$1" line key val
    while IFS= read -r line || [[ -n "$line" ]]; do
        line="${line%$'\r'}"
        line="${line#"${line%%[![:space:]]*}"}"
        [[ -z "$line" || "$line" == \#* ]] && continue
        line="${line#export }"
        [[ "$line" =~ ^([A-Za-z_][A-Za-z0-9_]*)=(.*)$ ]] || continue
        key="${BASH_REMATCH[1]}"
        val="${BASH_REMATCH[2]}"
        if ! dotenv_key_allowed "$key"; then
            printf 'warning: %s: ignoring disallowed environment key %s\n' "$file" "$key" >&2
            continue
        fi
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
