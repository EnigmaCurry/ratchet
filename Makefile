# Ratchet: self-hosted multi-bot agent system.
SHELL := /bin/bash
NODE  ?= node
GO    ?= go

IMAGE ?= ratchet
TAG   ?= latest

.PHONY: all build-ui build test docker-build sandbox-image clean

all: build

## build-ui: compile the Web UI source (web/) into the embedded assets (internal/ui/dist/)
build-ui:
	$(NODE) web/build.mjs

## build: produce the static single binary at bin/ratchet
build: build-ui
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags="-s -w" -o bin/ratchet ./cmd/ratchet

## test: run the Go test suite
test:
	$(GO) test ./...

## docker-build: build the production ratchet image (control plane + embedded UI)
docker-build:
	docker build -f deploy/Dockerfile -t $(IMAGE):$(TAG) .

## sandbox-image: build the shared stateless Pod sandbox image
sandbox-image:
	docker build -f deploy/sandbox/Dockerfile -t ratchet-sandbox:latest deploy/sandbox/

clean:
	rm -rf bin dist-tmp
