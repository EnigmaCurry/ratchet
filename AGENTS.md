# AGENTS.md

Notes for AI agents working in this repository.

## Project

Ratchet is a self-hosted multi-bot agent platform (Go control plane, embedded
web UI, Android TWA wrapper). See `README.md` for an overview and
`docs/design.md` for the architecture.

- `cmd/ratchet`: entry point; `internal/`: server, actor, store, sandbox, llm, tts, ...
- `web/`: web UI sources, bundled by `web/build.mjs` and embedded in the binary
- `android/`: Android app (Gradle, its own `Justfile`)
- `scripts/`, `deploy/`: configuration and Docker deployment
- `just help` lists the recipes (`just run` builds and runs locally)

## Commits

- Follow the existing commit style: Conventional Commits with a scope,
  `type(scope): summary`, lowercase, imperative, no trailing period. Types in
  use: `feat`, `fix`, `chore`. Scopes are the area touched, comma-separated
  when there are several, e.g. `ui`, `server`, `android`, `tts`, `ssh`,
  `actor`, `store`:

  ```
  feat(ssh): add ProxyCommand SSH-over-WebSocket access with headless FIDO2 CTAP2 unlock
  fix(android,ui): reliable TWA postMessage handshake across cold starts and page reloads
  chore(tts): update factory pronunciation defaults for doctl and d.rymcg.tech
  ```

- Check `git log --oneline` for recent examples before writing a message.
- **No co-author or attribution trailers.** Do not add `Co-Authored-By:`,
  "Generated with" lines, or similar to commit messages or PR descriptions.
- One logical change per commit.
- **Always push after committing to `master`:** `git push origin master`
  right after each commit on `master`, without asking.
