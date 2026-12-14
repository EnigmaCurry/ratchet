# Development

Building and running Ratchet locally. `AGENTS.md` at the root of the
repository has the layout and the commit conventions.

## Run locally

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

Ratchet is always **HTTPS-only**. By default it generates a persistent
self-signed certificate under `$RATCHET_DATA_DIR/tls/` and listens on
`127.0.0.1:8443` (open `https://localhost:8443` in your browser so WebAuthn
passkeys work—browsers reject IP literals like `127.0.0.1` as RP IDs).

Authentication defaults to built-in FIDO2 passkey login (`RATCHET_AUTH_MODE=fido`).
For fast local iteration without touching a hardware key, `.env.example` sets
`RATCHET_AUTH_MODE=dev` and `RATCHET_DEV_USER=dev@localhost` (which Ratchet only
permits on loopback addresses).

Pod sandboxes need a Docker daemon (rootless Podman is also available as an
**experimental** backend via `RATCHET_CONTAINER_RUNTIME=podman` or auto-detected
`podman.socket`). `RATCHET_DOCKER_HOST` supports `unix:///var/run/docker.sock`,
`tcp://docker-socket-proxy:2375`, and `ssh://[user@]host[:port]` (via
`docker system dial-stdio`); left unset, `RATCHET_DOCKER_CONTEXT` or the active
`docker context` is used.

## The sandbox image

Every Pod container runs `ratchet-sandbox`. Build it on the container host the
sandboxes will run on:

```bash
just sandbox-image
# Or directly from the compiled binary (uses the embedded Dockerfile):
./bin/ratchet sandbox build
```

## Speech-to-text during development

`just transcribe-up`, `transcribe-down` and `transcribe-logs` run the
standalone transcription service for use with `just run`.

## Checks

```bash
just test   # go test -race ./...
just vet    # go vet ./...
just fmt    # gofmt -w .
```

## Other recipes

- `just build-ui` bundles `web/` (`web/build.mjs`); `just build` does that
  and builds the binary.
- `just docker-build` builds the production control plane image.
- `just android-build`, `android-deploy`, `android-fingerprint`: see
  [android/README.md](../android/README.md).
- `just clean` removes local build artifacts.
