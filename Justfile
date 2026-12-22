set dotenv-load := true
set shell := ["bash", "-euo", "pipefail", "-c"]

node := env_var_or_default("NODE", "node")
go := env_var_or_default("GO", "go")
image := env_var_or_default("IMAGE", "ratchet")
tag := env_var_or_default("TAG", "latest")

# List available Just recipes
help:
    @just -l

# ===========================================================================
# d.rymcg.tech-style Configuration & Remote Docker Context Deployment
# ===========================================================================

# Interactive wizard to configure .env (target Docker context, Traefik host, Bifrost, STT, SearXNG)
config *args:
    bash ./scripts/config.sh {{args}}

# Copy default .env.example to .env without interactive prompts
config-dist:
    if [ -f .env ]; then echo ".env already exists (use 'just config' or 'just config-edit')"; exit 1; fi
    cp .env.example .env && chmod 600 .env
    @echo "Copied .env.example -> .env. Edit .env or run 'just config', then 'just install'."

# Edit .env in your preferred $EDITOR
config-edit:
    ${EDITOR:-vi} .env

# Render resolved Docker Compose YAML for the current .env configuration
config-render:
    bash ./scripts/deploy.sh config-render

# Build images (sandbox + control plane + optional transcribe) and deploy to the configured Docker context
install *args:
    bash ./scripts/deploy.sh install {{args}}

# Remove deployed containers on the Docker context while keeping persistent volumes intact
uninstall *args:
    bash ./scripts/deploy.sh uninstall {{args}}

# Build updated images and recreate containers in place on the Docker context (live traffic stays up during build; volumes left intact)
reinstall *args:
    bash ./scripts/deploy.sh reinstall {{args}}

# Watch upstream GitHub pushes via gh and automatically pull and reinstall on the configured Docker context
sync-reinstall *args:
    bash ./scripts/sync-reinstall.sh {{args}}

# Delete deployed containers AND persistent data volumes (prompts for confirmation)
destroy *args:
    bash ./scripts/deploy.sh destroy {{args}}

# Start over with an empty instance (database, passkeys, pods) but keep the TLS certificate and acme-dns registration (prompts for confirmation)
reset *args:
    bash ./scripts/deploy.sh reset {{args}}

# Start deployed services without rebuilding
start *args:
    bash ./scripts/deploy.sh start {{args}}

# Stop deployed services
stop *args:
    bash ./scripts/deploy.sh stop {{args}}

# Restart deployed services
restart *args:
    bash ./scripts/deploy.sh restart {{args}}

# Show container status on the configured Docker context
status *args:
    bash ./scripts/deploy.sh status {{args}}

# Alias for status (docker compose ps)
ps *args:
    bash ./scripts/deploy.sh ps {{args}}

# Tail Ratchet logs on the configured Docker context (e.g. `just logs`, `just logs transcribe`, or `just logs all`)
logs *args:
    bash ./scripts/deploy.sh logs {{args}}

# Open https://$RATCHET_TRAEFIK_HOST in your browser
open:
    bash ./scripts/deploy.sh open

# Register acme-dns credentials in the ratchet-data volume (keeps existing ones) and print the CNAME, or `just acme-dns check`
acme-dns *args:
    bash ./scripts/deploy.sh acme-dns {{args}}

# Print a one-time passkey enrollment URL from the running deployment (first login, or adding another passkey)
bootstrap *args:
    bash ./scripts/deploy.sh auth bootstrap {{args}}

# Built-in FIDO2 auth admin on the running deployment: `just auth bootstrap|sessions|revoke-all`
auth *args:
    bash ./scripts/deploy.sh auth {{args}}

# Per-user LLM endpoint/model admin on the running deployment: `just llm list|add-endpoint|add-model|set-default|test|grant|grants|revoke`
llm *args:
    bash ./scripts/deploy.sh llm {{args}}

# Matrix bridge: `just matrix registration > ratchet-registration.yaml` prints the homeserver's registration file
matrix *args:
    @bash ./scripts/deploy.sh matrix {{args}}

# Break-glass zero-knowledge Vault reset on the target Docker context (e.g. if all hardware keys & recovery key were lost)
vault-reset *args:
    bash ./scripts/deploy.sh vault-reset {{args}}

# ===========================================================================
# Standalone Cohere Transcribe 2.0 Service Helpers (for local `just run` / `sync-dev`)
# ===========================================================================

# Build and start standalone Cohere Transcribe 2.0 container on the GPU Docker host (127.0.0.1:8091)
transcribe-up:
    if [ -n "${RATCHET_DOCKER_HOST:-}" ] && [ -z "${DOCKER_HOST:-}" ]; then export DOCKER_HOST="$RATCHET_DOCKER_HOST"; elif [ -n "${RATCHET_DOCKER_CONTEXT:-}" ] && [ -z "${DOCKER_CONTEXT:-}" ] && [ -z "${DOCKER_HOST:-}" ]; then export DOCKER_CONTEXT="$RATCHET_DOCKER_CONTEXT"; fi; docker compose -f deploy/transcribe/docker-compose.yml up -d --build

# Stop standalone Cohere Transcribe 2.0 container
transcribe-down:
    if [ -n "${RATCHET_DOCKER_HOST:-}" ] && [ -z "${DOCKER_HOST:-}" ]; then export DOCKER_HOST="$RATCHET_DOCKER_HOST"; elif [ -n "${RATCHET_DOCKER_CONTEXT:-}" ] && [ -z "${DOCKER_CONTEXT:-}" ] && [ -z "${DOCKER_HOST:-}" ]; then export DOCKER_CONTEXT="$RATCHET_DOCKER_CONTEXT"; fi; docker compose -f deploy/transcribe/docker-compose.yml down

# Tail standalone Cohere Transcribe 2.0 logs
transcribe-logs:
    if [ -n "${RATCHET_DOCKER_HOST:-}" ] && [ -z "${DOCKER_HOST:-}" ]; then export DOCKER_HOST="$RATCHET_DOCKER_HOST"; elif [ -n "${RATCHET_DOCKER_CONTEXT:-}" ] && [ -z "${DOCKER_CONTEXT:-}" ] && [ -z "${DOCKER_HOST:-}" ]; then export DOCKER_CONTEXT="$RATCHET_DOCKER_CONTEXT"; fi; docker compose -f deploy/transcribe/docker-compose.yml logs -f

# ===========================================================================
# Local Development, Build & Test
# ===========================================================================

# Compile Web UI source (web/) into embedded assets (internal/ui/dist/)
build-ui:
    {{node}} web/build.mjs

# Serve the avatar test harness from web/ at http://127.0.0.1:8787/harness/ (Node only: no Go build, no Docker)
avatar-harness:
    {{node}} web/harness/serve.mjs

# Render a script of talking avatars to MP4 with karaoke captions (see video/README.md), e.g. `just avatar-video render video/examples/park.txt`
avatar-video *args:
    {{node}} video/cli.mjs {{args}}

# Build the static single-binary Control Plane at bin/ratchet
build: build-ui
    CGO_ENABLED=0 {{go}} build -trimpath -ldflags="-s -w" -o bin/ratchet ./cmd/ratchet

# Build and run the Ratchet Control Plane locally using settings from .env
run: build
    ./bin/ratchet

# Run the dev stack (control plane + socket proxy + Phonon TTS) as rootless Podman containers, building images on first run (pass --build to force a rebuild)
podman-dev *args:
    bash ./deploy/podman/dev.sh {{args}}

# Build the Ratchet control plane and sandbox images with podman (for the dev / Quadlet stacks)
podman-build:
    podman build -f deploy/Dockerfile -t ratchet:latest .
    podman build -f deploy/sandbox/Dockerfile -t ratchet-sandbox:latest deploy/sandbox/

# Tear down the podman dev stack (containers + networks; add --keep-data to keep the instance data, model cache and Pod workspaces)
podman-dev-clean *args:
    bash ./deploy/podman/clean.sh {{args}}

# Install/update the production stack as rootless Podman Quadlet units (control plane on :443 + socket proxy + Phonon TTS), e.g. `just podman-install --domain ratchet.example.com`
podman-install *args:
    bash ./deploy/podman/install.sh install {{args}}

# Remove the production Quadlet units (keeps instance state and the phonon/hf cache volumes)
podman-uninstall:
    bash ./deploy/podman/install.sh uninstall

# Show the production Quadlet stack status (optional sidecars may not be installed)
podman-status:
    systemctl --user status ratchet.service ratchet-socket-proxy.service ratchet-phonon.service ratchet-transcribe.service --no-pager || true

# Follow the production Quadlet stack logs (app units only by default)
podman-logs *args:
    journalctl --user -u ratchet.service -u ratchet-phonon.service -u ratchet-transcribe.service -f {{args}}

# Stop the production Quadlet stack (required units; optional sidecars best-effort)
podman-stop:
    systemctl --user stop ratchet.service ratchet-socket-proxy.service
    systemctl --user stop ratchet-phonon.service ratchet-transcribe.service 2>/dev/null || true

# Watch upstream GitHub pushes via gh and automatically pull, rebuild, and restart Ratchet
sync-dev:
    bash ./scripts/sync-dev.sh

# Run the full Go test suite with race detector
test:
    {{go}} test -race ./...

# Run go vet across all packages
vet:
    {{go}} vet ./...

# Format Go source files
fmt:
    gofmt -w .

# Build the production Ratchet Control Plane container image directly
docker-build:
    if [ -n "${RATCHET_DOCKER_HOST:-}" ] && [ -z "${DOCKER_HOST:-}" ]; then export DOCKER_HOST="$RATCHET_DOCKER_HOST"; elif [ -n "${RATCHET_DOCKER_CONTEXT:-}" ] && [ -z "${DOCKER_CONTEXT:-}" ] && [ -z "${DOCKER_HOST:-}" ]; then export DOCKER_CONTEXT="$RATCHET_DOCKER_CONTEXT"; fi; docker build -f deploy/Dockerfile -t {{image}}:{{tag}} .

# Build the shared stateless Pod sandbox image (ratchet-sandbox:latest) directly
sandbox-image:
    if [ -n "${RATCHET_DOCKER_HOST:-}" ] && [ -z "${DOCKER_HOST:-}" ]; then export DOCKER_HOST="$RATCHET_DOCKER_HOST"; elif [ -n "${RATCHET_DOCKER_CONTEXT:-}" ] && [ -z "${DOCKER_CONTEXT:-}" ] && [ -z "${DOCKER_HOST:-}" ]; then export DOCKER_CONTEXT="$RATCHET_DOCKER_CONTEXT"; fi; docker build -f deploy/sandbox/Dockerfile -t ratchet-sandbox:latest deploy/sandbox/

# Remove local build artifacts
clean:
    rm -rf bin dist-tmp

# ===========================================================================
# Android App (android/ — Kotlin TWA + UnifiedPush)
# ===========================================================================

# Build the Ratchet Android APK in android/ (variant: debug | release)
android-build variant="debug":
    just -f android/Justfile -d android build {{variant}}

# Build and install the Ratchet Android APK onto a connected adb device
android-deploy variant="debug":
    just -f android/Justfile -d android deploy {{variant}}

# Print the SHA-256 signing-cert fingerprint for RATCHET_ANDROID_SHA256_CERT_FINGERPRINTS (kind: debug | release)
android-fingerprint kind="debug":
    just -f android/Justfile -d android fingerprint {{kind}}
