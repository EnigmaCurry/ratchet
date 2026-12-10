#!/usr/bin/env bash
# sync-dev.sh — Watch upstream GitHub PushEvents & branch head via `gh api`
# (using HTTP If-None-Match ETag conditional requests so 304 Not Modified polls
# consume 0 GitHub API rate-limit quota), and automatically `git pull`,
# `just build`, and restart `./bin/ratchet` whenever a new push lands.

set -euo pipefail

INTERVAL="${SYNC_INTERVAL:-4}"
BRANCH="${SYNC_BRANCH:-$(git rev-parse --abbrev-ref HEAD)}"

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
    echo "[sync-dev] error: 'gh' CLI not found on PATH" >&2
    exit 1
fi

REPO="$(detect_repo)"
SERVER_PID=""
COMMITS_ETAG=""
EVENTS_ETAG=""
LAST_BUILT_SHA=""

stop_server() {
    if [ -n "$SERVER_PID" ] && kill -0 "$SERVER_PID" 2>/dev/null; then
        echo "[sync-dev] Stopping ratchet (pid=$SERVER_PID)..."
        kill -TERM "$SERVER_PID" 2>/dev/null || true
        for _ in $(seq 1 50); do
            if ! kill -0 "$SERVER_PID" 2>/dev/null; then
                break
            fi
            sleep 0.1
        done
        if kill -0 "$SERVER_PID" 2>/dev/null; then
            kill -KILL "$SERVER_PID" 2>/dev/null || true
        fi
        wait "$SERVER_PID" 2>/dev/null || true
    fi
    SERVER_PID=""
}

cleanup() {
    echo ""
    echo "[sync-dev] Shutting down..."
    stop_server
    exit 0
}
trap cleanup INT TERM

start_server() {
    ./bin/ratchet &
    SERVER_PID=$!
    echo "[sync-dev] Ratchet running (pid=$SERVER_PID, commit=$(git rev-parse --short HEAD))"
}

pull_build_and_restart() {
    local reason="$1"
    echo "[sync-dev] ${reason} — pulling origin/${BRANCH}..."
    if ! git pull --ff-only origin "$BRANCH"; then
        echo "[sync-dev] warn: git pull --ff-only failed (local unmerged changes?); keeping current instance running" >&2
        return 1
    fi
    local new_sha
    new_sha="$(git rev-parse HEAD)"
    if [ "$new_sha" = "$LAST_BUILT_SHA" ] && [ -n "$SERVER_PID" ] && kill -0 "$SERVER_PID" 2>/dev/null; then
        return 0
    fi
    echo "[sync-dev] Building ${new_sha:0:7} ($(git log -1 --pretty=%s))..."
    if ! just build; then
        echo "[sync-dev] error: build failed for ${new_sha:0:7}; keeping previous server running until next push" >&2
        LAST_BUILT_SHA="$new_sha"
        return 1
    fi
    LAST_BUILT_SHA="$new_sha"
    stop_server
    start_server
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

check_upstream_sha() {
    local resp_file status new_etag sha
    resp_file="$(mktemp)"

    # 1. Check repository PushEvents endpoint with ETag conditional request.
    local ev_args=("repos/${REPO}/events?per_page=10" --include)
    if [ -n "$EVENTS_ETAG" ]; then
        ev_args+=(-H "If-None-Match: ${EVENTS_ETAG}")
    fi
    if gh api "${ev_args[@]}" >"$resp_file" 2>/dev/null; then
        status="$(extract_header_status "$resp_file")"
        if [ "$status" = "200" ]; then
            new_etag="$(extract_header_etag "$resp_file")"
            if [ -n "$new_etag" ]; then
                EVENTS_ETAG="$new_etag"
            fi
            if command -v jq >/dev/null 2>&1; then
                sha="$(extract_json_body "$resp_file" | jq -r --arg ref "refs/heads/${BRANCH}" '[.[] | select(.type=="PushEvent" and .payload.ref==$ref) | .payload.head][0] // empty' 2>/dev/null || true)"
                if [ -n "$sha" ]; then
                    rm -f "$resp_file"
                    printf '%s\n' "$sha"
                    return 0
                fi
            fi
        fi
    fi

    # 2. Check branch commit endpoint with ETag conditional request (covers force-pushes
    #    or environments without jq).
    local cm_args=("repos/${REPO}/commits/${BRANCH}" --include)
    if [ -n "$COMMITS_ETAG" ]; then
        cm_args+=(-H "If-None-Match: ${COMMITS_ETAG}")
    fi
    if gh api "${cm_args[@]}" >"$resp_file" 2>/dev/null; then
        status="$(extract_header_status "$resp_file")"
        if [ "$status" = "200" ]; then
            new_etag="$(extract_header_etag "$resp_file")"
            if [ -n "$new_etag" ]; then
                COMMITS_ETAG="$new_etag"
            fi
            if command -v jq >/dev/null 2>&1; then
                sha="$(extract_json_body "$resp_file" | jq -r '.sha // empty' 2>/dev/null || true)"
            else
                sha="$(extract_json_body "$resp_file" | sed -n 's/.*"sha"[[:space:]]*:[[:space:]]*"\([0-9a-f]\{40\}\)".*/\1/p' | head -1)"
            fi
            if [ -n "$sha" ]; then
                rm -f "$resp_file"
                printf '%s\n' "$sha"
                return 0
            fi
        fi
    fi

    rm -f "$resp_file"
    return 1
}

echo "[sync-dev] Watching GitHub push events on ${REPO}@${BRANCH} via gh (poll=${INTERVAL}s, ETag-cached)..."
git pull --ff-only origin "$BRANCH" || true
just build
LAST_BUILT_SHA="$(git rev-parse HEAD)"
start_server

CRASH_WARNED=0
while true; do
    sleep "$INTERVAL"

    if [ -n "$SERVER_PID" ] && ! kill -0 "$SERVER_PID" 2>/dev/null; then
        if [ "$CRASH_WARNED" -eq 0 ]; then
            ec=0
            wait "$SERVER_PID" 2>/dev/null || ec=$?
            echo "[sync-dev] warn: ratchet exited (code=${ec}); waiting for next upstream push..." >&2
            CRASH_WARNED=1
        fi
    fi

    remote_sha="$(check_upstream_sha || true)"
    if [ -n "$remote_sha" ] && [ "$remote_sha" != "$LAST_BUILT_SHA" ]; then
        CRASH_WARNED=0
        pull_build_and_restart "Upstream push detected (${LAST_BUILT_SHA:0:7} -> ${remote_sha:0:7})" || true
    fi
done
