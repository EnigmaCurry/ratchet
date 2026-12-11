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
        local prev_sha new_sha
        prev_sha="$(git rev-parse HEAD)"
        echo "[sync-reinstall] ${reason} — pulling origin/${BRANCH}..."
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
            if [ "${#DEPLOY_ARGS[@]}" -gt 0 ]; then
                exec bash ./scripts/sync-reinstall.sh "${DEPLOY_ARGS[@]}"
            else
                exec bash ./scripts/sync-reinstall.sh
            fi
        fi
        echo "[sync-reinstall] Reinstalling ${new_sha:0:7} ($(git log -1 --pretty=%s))..."
        if ! run_reinstall; then
            echo "[sync-reinstall] error: reinstall failed for ${new_sha:0:7}; waiting for next upstream push" >&2
            LAST_DEPLOYED_SHA="$new_sha"
            return 1
        fi
        LAST_DEPLOYED_SHA="$new_sha"
        echo "[sync-reinstall] Deployed commit ${LAST_DEPLOYED_SHA:0:7}; watching ${REPO}@${BRANCH} for upstream pushes..."
    }

    cleanup() {
        echo "[sync-reinstall] Shutting down watcher (deployed containers remain running)..."
        exit 0
    }
    trap cleanup INT TERM

    echo "[sync-reinstall] Watching GitHub branch ref ${REPO}@${BRANCH} via gh (poll=${INTERVAL}s, ETag-cached)..."
    git pull --ff-only origin "$BRANCH" || true
    run_reinstall
    LAST_DEPLOYED_SHA="$(git rev-parse HEAD)"
    # Seed REF_ETAG on startup so the initial head doesn't re-trigger.
    poll_upstream_ref
    echo "[sync-reinstall] Deployed commit ${LAST_DEPLOYED_SHA:0:7}; watching ${REPO}@${BRANCH} for upstream pushes..."

    while true; do
        sleep "$INTERVAL"

        poll_upstream_ref
        if [ -n "$REMOTE_SHA" ] && [ "$REMOTE_SHA" != "$LAST_DEPLOYED_SHA" ]; then
            # Ignore stale CDN responses pointing to a commit we already have in history.
            if git cat-file -e "${REMOTE_SHA}^{commit}" 2>/dev/null && git merge-base --is-ancestor "$REMOTE_SHA" "$LAST_DEPLOYED_SHA" 2>/dev/null; then
                continue
            fi
            pull_and_reinstall "Upstream push detected (${LAST_DEPLOYED_SHA:0:7} -> ${REMOTE_SHA:0:7})" || true
        fi
    done
}

main "$@"
exit $?
