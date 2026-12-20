# syntax=docker/dockerfile:1
# Ratchet control plane: Go single binary with an embedded Web UI.

# ---------------------------------------------------------------------------
# Stage 1 — build the embedded Web UI (zero-dependency Node build).
# ---------------------------------------------------------------------------
FROM node:22-alpine AS web
WORKDIR /src
COPY web/ ./web/
# build.mjs also syncs web/shader-guard.js into internal/shader/live/ (the Go
# embed directory); this stage only carries web/, so create the target first.
RUN mkdir -p internal/shader/live
RUN node web/build.mjs

# ---------------------------------------------------------------------------
# Stage 2 — compile the static Go control plane binary.
# ---------------------------------------------------------------------------
FROM golang:1.26-alpine AS build
WORKDIR /src

# Fetch modules in a dedicated layer for cache reuse.
COPY go.mod go.sum ./
RUN go mod download

# Copy the source, then overlay the freshly built web assets.
COPY . .
COPY --from=web /src/internal/ui/dist/ ./internal/ui/dist/

ENV CGO_ENABLED=0
RUN go build -trimpath -ldflags="-s -w" -o /out/ratchet ./cmd/ratchet

# ---------------------------------------------------------------------------
# Stage 3 — minimal runtime.
# ca-certificates: HTTPS (bifrost, SearXNG, git clones).
# git:            global/pod SKILL.md repository installs.
# openssh-client: ssh:// Docker hosts and git+ssh skill sources.
# ---------------------------------------------------------------------------
FROM alpine:3.21
RUN apk add --no-cache ca-certificates git openssh-client tini 7zip \
    && addgroup -S ratchet \
    && adduser -S -G ratchet ratchet \
    && mkdir -p /data \
    && chown ratchet:ratchet /data

COPY --from=build /out/ratchet /usr/local/bin/ratchet

WORKDIR /data
USER ratchet
EXPOSE 8443

ENTRYPOINT ["/sbin/tini", "--", "/usr/local/bin/ratchet"]
