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

## Run with Podman (rootless containers)

`just podman-dev` (`deploy/podman/dev.sh`) deploys the whole dev stack as
rootless Podman containers: the control plane (self-signed TLS on
`https://localhost:8443`, dev auth as `dev@localhost`), a Gradium Phonon TTS
container (`ptts-openai-server`), and Pod sandboxes through the host's rootless
`podman.socket` — mounted read-only into a `ratchet-socket-proxy` sidecar on an
internal `ratchet-control` network rather than directly into Ratchet (matching
the Compose topology). It builds the `ratchet` and `ratchet-sandbox` images on
first run when missing, and instance state persists in
`.ratchet-data-podman/` (gitignored).

Pass `--build` (or `RATCHET_BUILD=true`) to force-rebuild `ratchet` and
`ratchet-sandbox`; without it the dev inner loop only builds when an image is
missing. `just podman-build` rebuilds both images on their own with `podman
build`.

Overrides: `RATCHET_TTS_BASE_URL` points at an external TTS backend instead
of the bundled Phonon container (`RATCHET_ENABLE_TTS=false` disables TTS),
`RATCHET_IMAGE`/`RATCHET_SANDBOX_IMAGE`/`RATCHET_PHONON_IMAGE` and
`RATCHET_SOCKET_PROXY_IMAGE` pick the images, `RATCHET_DATA_DIR`/`RATCHET_PORT`
move state and the listen port.

`just podman-dev-clean` (`deploy/podman/clean.sh`) tears the dev stack down
(`--keep-data` keeps the instance data, Pod workspaces and extra-packages
images). It removes only
this instance's Pod containers, networks and volumes: those labelled
`ratchet.instance=<id>` with the id in the dev stack's own
`$RATCHET_DATA_DIR/instance-id` (`RATCHET_INSTANCE_ID` is ignored there), plus
older unlabelled ones it finds by exact name from the Pods in the instance
database (with `sqlite3`), keeping an unlabelled volume another container
still uses or whose name the production stack's database also derives, plus its
extra-packages images (`ratchet-pod-img-*`), by that label only.
Other instances' and test runs' resources on the same host are left alone. It
refuses to run against the production Quadlet stack's id or a data directory
that contains or sits inside prod's, and refuses to wipe `/`, `$HOME` or a
directory that does not look like a Ratchet data dir. The dev and production
stacks share the `ratchet`/`ratchet-phonon` container names, the `ratchet-net`
network and the `ratchet-phonon-cache` volume: `just podman-dev-clean` never
removes a container Quadlet manages and keeps that network and volume while
a production stack is installed, and `just podman-dev` refuses to start while
the production containers run.
The dev stacks of all checkouts share those names too. `just podman-dev-clean`
keeps the containers, network and model cache of a dev stack whose control
plane uses another data directory, and removes `ratchet-socket-proxy` and
`ratchet-control` only along with this checkout's own `ratchet` container. If
it cannot read whose the `ratchet` container is, it refuses the full wipe, as
that container could be running on the data (`--keep-data` still works);
`just podman-dev` replaces its containers
with this checkout's, saying so (or that it could not tell whose they are), and
leaves its data alone.

For a **production** rootless-Podman deployment (control plane on `:443` with
real TLS + FIDO2, managed by systemd Quadlet units), see
[Option C in setup.md](setup.md#option-c-rootless-podman-quadlet).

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

## Avatar harness

`just avatar-harness` serves `web/` with a small Node script, with the real
avatar TV set (`web/avatar.js`) at <http://127.0.0.1:8787/harness/>. It needs
only Node: no Go build, no Docker, no running control plane.

The page drives the avatar with fake speech (synthetic speech or a Morse tone
generated from the text box, manual level sliders, or the microphone) and
shows every head as a sidebar thumbnail and a static chat avatar. It can also
switch to the collapsed 40px TV and to the Canvas2D fallback renderer. Each
control is kept in the query string, and the page reloads when a file under
`web/` changes.

`web/harness/` is not copied into `internal/ui/dist/`, so it is not part of
the shipped UI.

## Avatar videos

`just avatar-video render SCRIPT` renders a script of talking avatars to a
vertical MP4 with word-by-word captions. It is a side project in `video/` that
reuses `web/avatar.js`; see `video/README.md`. Its tests run with
`node --test video/lib/lib.test.mjs`.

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
