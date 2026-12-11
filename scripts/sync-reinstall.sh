#!/usr/bin/env bash
# sync-reinstall.sh — Watch upstream GitHub branch ref via `gh api` (using HTTP
# If-None-Match ETag conditional requests so 304 Not Modified polls consume 0
# GitHub API rate-limit quota), and automatically `git pull` and
# `just reinstall` whenever a new push lands on origin. Deployed Docker
# containers are left running if the watcher itself is interrupted.

set -euo pipefail

main() {
    INTERVAL="${SYNC_INTERVAL:-4}"
    BRANCH="${SYNC_BRANCH:-$(git rev-parse --abbrev-ref HEAD)}"
    ENV_FILE="${ENV_FILE:-.env}"

    DEPLOY_ARGS=("$@")

    detect_repo() {
        if [ -n "${SYNC_REPO:-}" ]; then
            printf '%s\n' "$SYNC_REPO"
            return
        fi
        local url
        url="$(git remote get-url origin 2>/dev/null || true)"
        # Match github.com[:/]owner/repo(.git) or deploy--github.com--*:owner/repo(.git)
        if [[ "$url" =~ [:\/]([^:\/]+\/[^:\/]+)$ ]]; then
            local slug="${BASH_REMATCH[1]}"
            printf '%s\n' "${slug%.git}"
            return
        fi
        gh repo view --json nameWithOwner --jq .nameWithOwner
    }

    if ! command -v gh >/dev/null 2>&1; then
        echo "[sync-reinstall] error: 'gh' CLI not found on PATH" >&2
        exit 1
    fi

    if [[ ! -f "$ENV_FILE" ]]; then
        echo "[sync-reinstall] error: ${ENV_FILE} is missing. Run 'just config' first." >&2
        exit 1
    fi

    REPO="$(detect_repo)"

    REF_ETAG=""
    REMOTE_SHA=""
    LAST_DEPLOYED_SHA=""
    LAST_DEPLOYED_EPOCH="${SYNC_PREV_DEPLOY_EPOCH:-}"
    LAST_DEPLOYED_AT=""
    STATUS_LINE_ACTIVE=0

    is_tty() {
        [ -t 1 ] || [ "${SYNC_FORCE_TTY:-0}" = "1" ]
    }

    now_timestamp() {
        date '+%Y-%m-%d %H:%M:%S %Z'
    }

    format_elapsed() {
        local s="${1:-0}"
        if [ "$s" -lt 0 ]; then s=0; fi
        if [ "$s" -lt 60 ]; then
            printf '%ds' "$s"
        elif [ "$s" -lt 3600 ]; then
            printf '%dm %02ds' "$((s / 60))" "$((s % 60))"
        elif [ "$s" -lt 86400 ]; then
            printf '%dh %02dm %02ds' "$((s / 3600))" "$(((s % 3600) / 60))" "$((s % 60))"
        else
            printf '%dd %02dh %02dm' "$((s / 86400))" "$(((s % 86400) / 3600))" "$(((s % 3600) / 60))"
        fi
    }

    detect_term_cols() {
        local cols=""
        if [ -n "${SYNC_COLUMNS:-}" ]; then
            cols="$SYNC_COLUMNS"
        elif [ -t 1 ]; then
            cols="$(stty size <&1 2>/dev/null | awk '{print $2}' || true)"
        fi
        if ! [[ "$cols" =~ ^[0-9]+$ ]] || [ "$cols" -le 0 ]; then
            cols="$(tput cols 2>/dev/null || true)"
        fi
        if ! [[ "$cols" =~ ^[0-9]+$ ]] || [ "$cols" -le 0 ]; then
            cols="${COLUMNS:-80}"
        fi
        printf '%s' "$cols"
    }

    clear_status_line() {
        if [ "$STATUS_LINE_ACTIVE" -eq 1 ]; then
            printf '\r\033[2K\033[?7h'
            STATUS_LINE_ACTIVE=0
        fi
    }

    render_status_line() {
        if ! is_tty || [ -z "$LAST_DEPLOYED_EPOCH" ] || [ -z "$LAST_DEPLOYED_SHA" ]; then
            return
        fi
        local now_ep elapsed delta_str delta_tag green_tag cols max_len line
        now_ep="$(date +%s)"
        elapsed="$((now_ep - LAST_DEPLOYED_EPOCH))"
        delta_str="$(format_elapsed "$elapsed")"
        delta_tag="(${delta_str} ago)"
        # Pure ASCII before column truncation so character length == display columns.
        line="[sync-reinstall] Live: ${LAST_DEPLOYED_SHA:0:7} | deployed ${LAST_DEPLOYED_AT} ${delta_tag}"
        cols="$(detect_term_cols)"
        if [ "$cols" -gt 96 ]; then
            line="${line} | ${REPO}@${BRANCH}"
        fi
        if [ "$cols" -gt 4 ]; then
            max_len="$((cols - 1))"
            if [ "${#line}" -gt "$max_len" ]; then
                line="${line:0:max_len}"
            fi
        fi
        # Highlight the elapsed delta in green during the first 2 minutes (< 120s).
        if [ "$elapsed" -lt 120 ] && [ -z "${NO_COLOR:-}" ]; then
            green_tag=$'\033[1;32m'"${delta_tag}"$'\033[0m'
            line="${line/"$delta_tag"/$green_tag}"
        fi
        # Disable auto-wrap (\033[?7l) while overwriting in place and clear to EOL (\033[K)
        # so the status line can never soft-wrap onto a new terminal row.
        printf '\r\033[?7l%s\033[0m\033[K\033[?7h' "$line"
        STATUS_LINE_ACTIVE=1
    }

    record_deploy_banner() {
        local build_secs="$1"
        local now_ep now_ts build_fmt prev_note=""
        now_ep="$(date +%s)"
        now_ts="$(now_timestamp)"
        build_fmt="$(format_elapsed "$build_secs")"
        if [ -n "$LAST_DEPLOYED_EPOCH" ]; then
            local since_prev="$((now_ep - LAST_DEPLOYED_EPOCH))"
            prev_note="+$(format_elapsed "$since_prev") since previous deploy, "
        fi
        LAST_DEPLOYED_EPOCH="$now_ep"
        LAST_DEPLOYED_AT="$now_ts"
        clear_status_line
        echo "[sync-reinstall] Deployed commit ${LAST_DEPLOYED_SHA:0:7} at ${LAST_DEPLOYED_AT} (${prev_note}reinstall ${build_fmt}); watching ${REPO}@${BRANCH} for upstream pushes..."
    }

    wait_next_poll() {
        if is_tty && [[ "$INTERVAL" =~ ^[0-9]+$ ]] && [ "$INTERVAL" -gt 1 ]; then
            local tick
            for ((tick = 0; tick < INTERVAL; tick++)); do
                render_status_line
                sleep 1
            done
        else
            render_status_line
            sleep "$INTERVAL"
        fi
    }

    run_reinstall() {
        if [ "${#DEPLOY_ARGS[@]}" -gt 0 ]; then
            just reinstall "${DEPLOY_ARGS[@]}"
        else
            just reinstall
        fi
    }

    extract_json_body() {
        awk 'BEGIN{b=0} /^\r?$/{b=1; next} b{print}' "$1"
    }

    extract_header_status() {
        awk 'NR==1{print $2}' "$1"
    }

    extract_header_etag() {
        awk 'BEGIN{h=1} /^\r?$/{h=0} h && tolower($1)=="etag:"{sub(/\r$/,"",$2); print $2}' "$1" | tail -1
    }

    # NOTE: Must be called directly (NOT inside `$(...)`), so REF_ETAG and
    # REMOTE_SHA persist in the parent shell across iterations.
    poll_upstream_ref() {
        REMOTE_SHA=""
        local resp_file status new_etag sha
        resp_file="$(mktemp)"

        local args=("repos/${REPO}/git/ref/heads/${BRANCH}" --include)
        if [ -n "$REF_ETAG" ]; then
            args+=(-H "If-None-Match: ${REF_ETAG}")
        fi

        if gh api "${args[@]}" >"$resp_file" 2>/dev/null; then
            status="$(extract_header_status "$resp_file")"
            if [ "$status" = "200" ]; then
                new_etag="$(extract_header_etag "$resp_file")"
                if [ -n "$new_etag" ]; then
                    REF_ETAG="$new_etag"
                fi
                if command -v jq >/dev/null 2>&1; then
                    sha="$(extract_json_body "$resp_file" | jq -r '.object.sha // empty' 2>/dev/null || true)"
                else
                    sha="$(extract_json_body "$resp_file" | sed -n 's/.*"sha"[[:space:]]*:[[:space:]]*"\([0-9a-f]\{40\}\)".*/\1/p' | head -1)"
                fi
                REMOTE_SHA="$sha"
            fi
        fi

        rm -f "$resp_file"
    }

    pull_and_reinstall() {
        local reason="$1"
        local prev_sha new_sha start_ep end_ep
        prev_sha="$(git rev-parse HEAD)"
        clear_status_line
        echo "[sync-reinstall] ${reason} — pulling origin/${BRANCH} at $(now_timestamp)..."
        if ! git pull --ff-only origin "$BRANCH"; then
            echo "[sync-reinstall] warn: git pull --ff-only failed (local unmerged changes?); keeping current deployment running" >&2
            return 1
        fi
        new_sha="$(git rev-parse HEAD)"
        if [ "$new_sha" = "$LAST_DEPLOYED_SHA" ]; then
            return 0
        fi
        # Re-exec if this watcher script itself changed, so the running shell
        # never continues from a file git just rewrote out from under it.
        if ! git diff --quiet "$prev_sha" "$new_sha" -- scripts/sync-reinstall.sh 2>/dev/null; then
            echo "[sync-reinstall] scripts/sync-reinstall.sh updated in ${new_sha:0:7}; re-executing watcher..."
            export SYNC_PREV_DEPLOY_EPOCH="${LAST_DEPLOYED_EPOCH:-}"
            if [ "${#DEPLOY_ARGS[@]}" -gt 0 ]; then
                exec bash ./scripts/sync-reinstall.sh "${DEPLOY_ARGS[@]}"
            else
                exec bash ./scripts/sync-reinstall.sh
            fi
        fi
        echo "[sync-reinstall] Reinstalling ${new_sha:0:7} ($(git log -1 --pretty=%s))..."
        start_ep="$(date +%s)"
        if ! run_reinstall; then
            echo "[sync-reinstall] error: reinstall failed for ${new_sha:0:7} at $(now_timestamp); waiting for next upstream push" >&2
            LAST_DEPLOYED_SHA="$new_sha"
            return 1
        fi
        end_ep="$(date +%s)"
        LAST_DEPLOYED_SHA="$new_sha"
        record_deploy_banner "$((end_ep - start_ep))"
    }

    cleanup() {
        if [ "$STATUS_LINE_ACTIVE" -eq 1 ]; then
            printf '\033[?7h\n'
            STATUS_LINE_ACTIVE=0
        fi
        echo "[sync-reinstall] Shutting down watcher at $(now_timestamp) (deployed containers remain running)..."
        exit 0
    }
    trap cleanup INT TERM

    echo "[sync-reinstall] Watching GitHub branch ref ${REPO}@${BRANCH} via gh (poll=${INTERVAL}s, ETag-cached)..."
    git pull --ff-only origin "$BRANCH" || true
    STARTUP_START_EP="$(date +%s)"
    run_reinstall
    STARTUP_END_EP="$(date +%s)"
    LAST_DEPLOYED_SHA="$(git rev-parse HEAD)"
    # Seed REF_ETAG on startup so the initial head doesn't re-trigger.
    poll_upstream_ref
    record_deploy_banner "$((STARTUP_END_EP - STARTUP_START_EP))"
    render_status_line

    while true; do
        wait_next_poll

        poll_upstream_ref
        if [ -n "$REMOTE_SHA" ] && [ "$REMOTE_SHA" != "$LAST_DEPLOYED_SHA" ]; then
            # Ignore stale CDN responses pointing to a commit we already have in history.
            if git cat-file -e "${REMOTE_SHA}^{commit}" 2>/dev/null && git merge-base --is-ancestor "$REMOTE_SHA" "$LAST_DEPLOYED_SHA" 2>/dev/null; then
                render_status_line
                continue
            fi
            pull_and_reinstall "Upstream push detected (${LAST_DEPLOYED_SHA:0:7} -> ${REMOTE_SHA:0:7})" || true
            render_status_line
        else
            render_status_line
        fi
    done
}

main "$@"
exit $?
