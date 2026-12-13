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

# Remove and re-deploy containers on the Docker context (volumes left intact)
reinstall *args:
    bash ./scripts/deploy.sh reinstall {{args}}

# Watch upstream GitHub pushes via gh and automatically pull and reinstall on the configured Docker context
sync-reinstall *args:
    bash ./scripts/sync-reinstall.sh {{args}}

# Delete deployed containers AND persistent data volumes (prompts for confirmation)
destroy *args:
    bash ./scripts/deploy.sh destroy {{args}}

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

# Build the static single-binary Control Plane at bin/ratchet
build: build-ui
    CGO_ENABLED=0 {{go}} build -trimpath -ldflags="-s -w" -o bin/ratchet ./cmd/ratchet

# Build and run the Ratchet Control Plane locally using settings from .env
run: build
    ./bin/ratchet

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

# Build the Ratchet Android debug + release APKs in android/
android-build:
    cd android && ./gradlew assembleDebug assembleRelease

# Print the SHA-256 signing-cert fingerprint for RATCHET_ANDROID_SHA256_CERT_FINGERPRINTS
android-fingerprint:
    #!/usr/bin/env bash
    set -euo pipefail
    cd android
    KEYSTORE="${RATCHET_KEYSTORE_PATH:-}"
    STOREPASS="${RATCHET_KEYSTORE_PASSWORD:-}"
    ALIAS="${RATCHET_KEY_ALIAS:-}"
    KEYPASS="${RATCHET_KEY_PASSWORD:-}"
    if [ -f local.properties ]; then
      [ -z "$KEYSTORE" ] && KEYSTORE="$(sed -n 's/^RATCHET_KEYSTORE_PATH=//p' local.properties | tail -n1)"
      [ -z "$STOREPASS" ] && STOREPASS="$(sed -n 's/^RATCHET_KEYSTORE_PASSWORD=//p' local.properties | tail -n1)"
      [ -z "$ALIAS" ] && ALIAS="$(sed -n 's/^RATCHET_KEY_ALIAS=//p' local.properties | tail -n1)"
      [ -z "$KEYPASS" ] && KEYPASS="$(sed -n 's/^RATCHET_KEY_PASSWORD=//p' local.properties | tail -n1)"
    fi
    if [ -z "$KEYSTORE" ]; then
      echo "error: RATCHET_KEYSTORE_PATH not set (set it in android/local.properties or the environment)" >&2
      exit 1
    fi
    keytool -list -v -keystore "$KEYSTORE" -storepass "$STOREPASS" ${ALIAS:+-alias "$ALIAS"} ${KEYPASS:+-keypass "$KEYPASS"} | awk '/SHA256:/{sub(/^[[:space:]]*SHA256:[[:space:]]*/, ""); print; exit}'
