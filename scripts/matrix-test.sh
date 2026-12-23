#!/usr/bin/env bash
# Test the Matrix bridge against a real homeserver: starts a disposable Synapse
# container on localhost, runs TestRealHomeserver, and removes it again.
set -euo pipefail
unset CDPATH # it could send a relative cd elsewhere
cd "$(dirname "${BASH_SOURCE[0]}")/.."

engine="${CONTAINER_ENGINE:-podman}"
image="${SYNAPSE_IMAGE:-docker.io/matrixdotorg/synapse:latest}"
name="ratchet-matrix-test-$$"
port="${MATRIX_TEST_PORT:-18008}"
data="$(mktemp -d)"

cleanup() {
  status=$?
  if ((status != 0)); then "$engine" logs --tail 40 "$name" >&2 2>/dev/null || true; fi
  "$engine" rm -f "$name" >/dev/null 2>&1 || true
  "$engine" volume rm "$name" >/dev/null 2>&1 || true
  rm -rf "$data"
}
trap cleanup EXIT

secret() { od -An -N32 -tx1 /dev/urandom | tr -d ' \n'; }

export RATCHET_MATRIX_ENABLED=true
export RATCHET_MATRIX_HOMESERVER_URL="http://127.0.0.1:$port"
export RATCHET_MATRIX_SERVER_NAME=ratchet.test
export RATCHET_MATRIX_PREFIX=ratchet
export RATCHET_MATRIX_APPSERVICE_URL="http://127.0.0.1:$((port + 1))"
RATCHET_MATRIX_AS_TOKEN="$(secret)"
RATCHET_MATRIX_HS_TOKEN="$(secret)"
export RATCHET_MATRIX_AS_TOKEN RATCHET_MATRIX_HS_TOKEN

go run ./cmd/ratchet matrix registration >"$data/registration.yaml" 2>/dev/null
cat >"$data/homeserver.yaml" <<YAML
server_name: ratchet.test
report_stats: false
listeners:
  - {port: $port, bind_addresses: ["127.0.0.1"], type: http, resources: [{names: [client]}]}
database: {name: sqlite3, args: {database: /data/homeserver.db}}
media_store_path: /data/media
signing_key_path: /data/signing.key
registration_shared_secret: "$(secret)"
macaroon_secret_key: "$(secret)"
form_secret: "$(secret)"
trusted_key_servers: []
app_service_config_files: [/data/registration.yaml]
YAML

"$engine" volume create "$name" >/dev/null
"$engine" create --name "$name" --network host -v "$name:/data" \
  -e SYNAPSE_CONFIG_PATH=/data/homeserver.yaml -e UID=0 -e GID=0 "$image" >/dev/null
"$engine" cp "$data/homeserver.yaml" "$name:/data/homeserver.yaml"
"$engine" cp "$data/registration.yaml" "$name:/data/registration.yaml"
"$engine" start "$name" >/dev/null
for _ in $(seq 60); do
  curl -fsS "$RATCHET_MATRIX_HOMESERVER_URL/_matrix/client/versions" >/dev/null 2>&1 && break
  sleep 1
done

RATCHET_MATRIX_TEST_USER=owner
RATCHET_MATRIX_TEST_PASSWORD="$(secret)"
export RATCHET_MATRIX_TEST=1 RATCHET_MATRIX_TEST_USER RATCHET_MATRIX_TEST_PASSWORD
"$engine" exec "$name" register_new_matrix_user -c /data/homeserver.yaml \
  -u "$RATCHET_MATRIX_TEST_USER" -p "$RATCHET_MATRIX_TEST_PASSWORD" --no-admin "$RATCHET_MATRIX_HOMESERVER_URL"

go test -count=1 -run TestRealHomeserver -v ./internal/matrix
