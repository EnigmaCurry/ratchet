# Setup

How to configure and deploy Ratchet. For what Ratchet is, see the
[README](../README.md); for how it works, [design.md](design.md).

## Requirements

- A Docker host running [d.rymcg.tech](https://github.com/EnigmaCurry/d.rymcg.tech)
  with Traefik and `oauth2-proxy` (`forward-auth@docker`).
- An OpenAI-compatible LLM endpoint and its API key (`RATCHET_LLM_BASE_URL`,
  `RATCHET_LLM_API_KEY` or `RATCHET_LLM_API_KEY_FILE`).
- On the machine you deploy from: `just`, and a Docker context for the
  target host.
- Optional: an NVIDIA GPU on the Docker host for speech-to-text, and a
  SearXNG instance for `web_search`.

## Deploy

```bash
# Configure the target Docker context, Traefik host, and integration secrets
just config

# Deploy the stack to the configured Docker context
just install
```

`just config` is an interactive wizard that writes `.env`. It defaults to
the active Docker context, probes the target for Traefik, `oauth2-proxy`
and SearXNG, and keeps earlier values when run again. `.env.example` lists
every setting with comments. `just config-edit` opens `.env` in your
editor and `just config-render` prints the rendered Compose configuration.

`just install` builds the sandbox image, the control plane image and any
enabled sidecars on the target Docker context, and brings the stack up
behind Traefik. See [deploy/docker-compose.yml](../deploy/docker-compose.yml)
for the full stack: the `ratchet` control plane, `docker-socket-proxy`, the
`oauth2-proxy` ForwardAuth router, and the `/api/webhooks/*` bypass router.

## Operating

| Command | What it does |
| :--- | :--- |
| `just start`, `stop`, `restart` | Start, stop or restart the stack |
| `just status`, `just ps` | Show the stack's containers |
| `just logs` | Follow the logs |
| `just open` | Open the web UI |
| `just reinstall` | Uninstall and install again, keeping all volumes |
| `just sync-reinstall` | Watch upstream GitHub pushes via `gh`; pull and reinstall on each |
| `just uninstall` | Remove the containers, keeping the data, cache and `ratchet-ws-*` volumes |
| `just destroy` | Remove the volumes too (asks first; refused when `RATCHET_INSTANCE_PROTECTION=true`) |
| `just vault-reset` | Break-glass reset of the encryption vault after total key loss |

`just help` lists every recipe.

## Optional services

- **Speech-to-text:** set `RATCHET_ENABLE_TRANSCRIBE=true` to deploy the GPU
  `transcribe` sidecar, or point `RATCHET_STT_BASE_URL` at an existing one
  (`http(s)://` or `ssh://`).
- **Text-to-speech:** the lightweight CPU `phonon` sidecar is deployed by
  default (`RATCHET_ENABLE_TTS=true`); `RATCHET_TTS_BASE_URL` points at one
  elsewhere.
- **Web search:** set `RATCHET_SEARXNG_URL` (and
  `RATCHET_SEARXNG_AUTH_HEADER` if it is protected). Without it bots have
  `web_fetch` only.
- **Android app and push:** `RATCHET_ANDROID_PACKAGE` and
  `RATCHET_ANDROID_SHA256_CERT_FINGERPRINTS`; see
  [android-twa.md](android-twa.md) and [android/README.md](../android/README.md).
- **Per-Pod resource limits:** `RATCHET_POD_DEFAULT_CPUS`,
  `RATCHET_POD_DEFAULT_MEMORY_MB`, and the ceilings `RATCHET_POD_MAX_CPUS`,
  `RATCHET_POD_MAX_MEMORY_MB`.

## Related

- [SSH access](ssh-access.md): reaching Pods from an editor or terminal
- [Workspace export](workspace-export.md): backups and offline decryption
