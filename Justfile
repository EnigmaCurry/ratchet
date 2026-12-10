set shell := ["bash", "-euo", "pipefail", "-c"]

node := env_var_or_default("NODE", "node")
go := env_var_or_default("GO", "go")
image := env_var_or_default("IMAGE", "ratchet")
tag := env_var_or_default("TAG", "latest")

# List available Just recipes
help:
    @just -l

# Compile Web UI source (web/) into embedded assets (internal/ui/dist/)
build-ui:
    {{node}} web/build.mjs

# Build the static single-binary Control Plane at bin/ratchet
build: build-ui
    CGO_ENABLED=0 {{go}} build -trimpath -ldflags="-s -w" -o bin/ratchet ./cmd/ratchet

# Run the full Go test suite with race detector
test:
    {{go}} test -race ./...

# Run go vet across all packages
vet:
    {{go}} vet ./...

# Format Go source files
fmt:
    gofmt -w .

# Build the production Ratchet Control Plane container image
docker-build:
    docker build -f deploy/Dockerfile -t {{image}}:{{tag}} .

# Build the shared stateless Pod sandbox image (ratchet-sandbox:latest)
sandbox-image:
    docker build -f deploy/sandbox/Dockerfile -t ratchet-sandbox:latest deploy/sandbox/

# Remove build artifacts
clean:
    rm -rf bin dist-tmp
