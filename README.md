# Ratchet

Self-hosted, always-on multi-bot agent platform built for the `d.rymcg.tech` ecosystem and local **`Qwen4-35B-A3B` (`llama.cpp` behind `bifrost`)**.

See [docs/design.md](docs/design.md) for the complete V1 system architecture.

## Highlights

- **Pod Isolation:** Each Pod owns an isolated persistent `/workspace` Docker volume (`ratchet-ws-<slug>`), an isolated bridge network (`ratchet-net-<slug>`), a stateless container (`ratchet-pod-<slug>`), and its own bot namespace.
- **On-Demand Boot, Hold-While-Busy, Reap-When-Empty:** Pod containers boot on demand, stay up indefinitely while any user process (e.g. `drtctl`, SSH tunnels, `tmux`) or bot turn is active, and reap automatically after an idle grace period while preserving `/workspace` (`HOME=/workspace/home`).
- **One Eternal Thread per Bot + Intra-Pod & Privileged Cross-Pod Messaging:** Bots sleep at 0 CPU/0 tokens until woken by UI messages, peer orders (`send_bot_message`), webhooks, timers/cron, or background process exit notices. Cross-pod messaging is denied by default and permitted only via restart-latched **Privileged Pods** when the target Pod explicitly opts in.
- **Core Web Research & `SKILL.md` Skills:** Built-in `web_fetch` (SSRF-safe readability HTML-to-Markdown with blob spilling) and optional `d.rymcg.tech` **SearXNG** `web_search`, plus user-installable `skills/<name>/SKILL.md` skills at global (`/data/skills`), pod (`/workspace/skills`), and bot (`/workspace/bots/<name>/skills`) scopes.
- **`Qwen4-35B-A3B` via `bifrost` & Two-Tier Compaction:** Token-authenticated OpenAI-compatible client (`RATCHET_LLM_BASE_URL` + `RATCHET_LLM_API_KEY` / `RATCHET_LLM_API_KEY_FILE`), global priority slot scheduler (`P0` UI -> `P3` compaction), `reasoning_content` streaming & prior-turn stripping, GBNF-safe flat tool schemas, Tier 1 >12 KB Pod-scoped blob spilling, and Tier 2 75% -> 35% structured watermark compaction + FTS5 `search_transcript`.
- **`d.rymcg.tech` `oauth2-proxy` Ingress:** Protected at the Traefik edge via `oauth2-proxy` ForwardAuth (`X-Forwarded-User`), with `/api/webhooks/*` routed directly for per-webhook bearer or `X-Hub-Signature-256` HMAC authentication.

## Quick Start (Local Development)

```bash
# Optional on Nix / NixOS: enter the dev shell (Go 1.26, Node, Just, SQLite)
nix develop

# Configure local environment (loaded automatically by Just)
cp .env.example .env
$EDITOR .env

# Build embedded Web UI assets + static Go binary and launch Ratchet
just run

# Or watch upstream GitHub pushes via `gh` and auto-pull, rebuild & restart
just sync-dev
```

`RATCHET_DOCKER_HOST` supports `unix:///var/run/docker.sock`, `tcp://docker-socket-proxy:2375`, and `ssh://[user@]host[:port]` (via `docker system dial-stdio`).

## Building the `ratchet-sandbox` Image

```bash
just sandbox-image
```

## Production Deployment (`d.rymcg.tech`)

```bash
# Configure the target Docker context, Traefik host, and integration secrets
just config

# Deploy the stack to the configured Docker context
just install

# Re-deploy (uninstall + install) without touching persistent volumes
just reinstall

# Or watch upstream GitHub pushes via `gh` and auto-pull & reinstall
just sync-reinstall
```

See [deploy/docker-compose.yml](deploy/docker-compose.yml) for the full stack (`ratchet` Control Plane + `docker-socket-proxy` + Traefik `oauth2-proxy` ForwardAuth router + `/api/webhooks/*` bypass router).

## Testing

```bash
just test
```
