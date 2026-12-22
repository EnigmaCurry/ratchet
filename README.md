# Ratchet

Ratchet is a self-hosted home for AI agents that stay on. You create bots,
give them a workspace and a job, and talk to them from a browser or your
phone. They sleep when there is nothing to do and wake when you message
them, when a webhook fires, when a timer is due, or when a long-running
command finishes.

It runs on your own Docker host against your own model: any
OpenAI-compatible endpoint, with a local model as the first-class case.
Nothing leaves your infrastructure unless a bot you instructed sends it
there.

<img width="1591" height="1433" alt="image" src="https://github.com/user-attachments/assets/d2dd5d64-435c-4c79-a78d-b50097717d0a" />

## The idea

Most agent tools are a session: you open one, work, and close it. Ratchet
treats an agent as a standing member of staff.

- **A bot has one conversation, forever.** Everything that happens to it
  (your messages, orders from other bots, webhooks, timers, finished jobs)
  lands in a single timeline. Old history is compacted to fit the model's
  context, and the full record stays searchable.
- **Bots live in Pods.** A Pod is a group of bots sharing one persistent
  `/workspace`, one sandbox container and one private network. Pods cannot
  see each other's files, processes or bots, so the Pod holding your cloud
  credentials is unreachable from the Pod building your web app.
- **Compute is disposable, the workspace is not.** A Pod's container starts
  when a bot needs it, stays up for as long as anything is running in it,
  and is removed when it goes idle. Home directory, SSH keys, installed
  tools and project checkouts are on the volume and are there at the next
  start. An idle bot costs no CPU and no tokens.

## What bots can do

- **Work in a real Linux environment.** Shell, file editing, background
  processes with logs, `git`, `gh`, `docker` (client), `doctl`, Python with
  `uv`, Node, and `mise` for anything else. Tools a bot installs persist on
  the workspace.
- **Run long jobs without babysitting.** A command that outlives its wait
  moves to the background; the bot ends its turn and is woken when the
  process exits.
- **Delegate to each other.** A bot can hand work to another bot in its Pod
  on your behalf and get the answer back as a message. A hop limit stops
  two bots from looping on your GPU. Messaging across Pods is off by
  default and needs opt-in on both sides.
- **Delegate to child tasks.** A bot can split work into nested task threads
  that sit under it in the sidebar. A task runs in the same Pod and
  `/workspace`, inherits its parent's live model, prompt, skills, avatar and
  voice, and reports back a summary (with optional durable facts) when it is
  done. Tasks are one level deep — a task cannot have tasks of its own.
- **Research the web.** Fetch pages as clean Markdown, and search through
  your own SearXNG instance if you have one.
- **Wake on a schedule or an event.** One-shot timers and cron schedules a
  bot sets for itself, and per-bot webhooks authenticated by bearer token
  or HMAC signature (GitHub-style).
- **Remember.** Each bot keeps a pinned `MEMORY.md` and can full-text
  search its whole history.
- **Ask you things properly.** Multiple-choice questions and multi-step
  interviews appear as cards in the chat. The bot is suspended at no cost
  until you answer.
- **Take secrets without seeing them.** When a bot needs a token or key, it
  asks through a form whose value is written straight to a file or `.env`
  in the workspace. The value never reaches the model, the transcript or
  the logs. If a secret does leak into the conversation, the bot must raise
  an alert you have to dismiss.
- **See and make images.** Bots read images with a vision model, generate
  or edit them through an OpenAI-compatible image API, and reply with
  Mermaid diagrams and SVG drawings that render inline.
- **Learn skills.** Install standard `SKILL.md` skill packages from a Git
  repository, for every Pod, one Pod, or one bot. Only a skill's name and
  description sit in the prompt until it is used.
- **Call MCP servers.** Use the built-in `ratchet-mcp` CLI (and `ratchet mcp`)
  to query and invoke stdio or Streamable HTTP Model Context Protocol servers
  configured in `/workspace/mcp.json` (with per-bot overrides and `${VAR}`
  tokens from `.env`).

## The interface

- **Chat** with live streaming, the model's thinking and tool steps
  collapsed behind each turn, full GitHub-flavoured Markdown, and a Stop
  button.
- **Bot tasks.** Start a task from a bot's `⋯` menu or by typing `/task` in
  the composer. Tasks appear nested under their bot with an Open/Closed pill,
  a close/reopen button, and their own thread; closed tasks tuck behind a
  per-bot toggle. Tasks share their parent's workspace and can run while other
  bots and tasks in the Pod are working.
- **Files and terminal.** Browse and preview a Pod's workspace, upload
  files into it, view image folders as a gallery, and open a `tmux`
  terminal in the Pod, all in the browser.
- **Preview what a Pod serves** (optional). Open a web server running
  inside a Pod next to the chat, on a separate domain that only you can
  reach while signed in. See [setup](docs/setup.md#pod-preview).
- **Draw to explain.** Sketch, or annotate a screenshot, on a built-in
  canvas and attach it to your message.
- **Voice both ways** (optional). Dictate with near-realtime speech-to-text;
  have replies read aloud as a short spoken summary, with a voice per bot
  and a pronunciation list you can edit. Each bot also has a voice style:
  terse, chatty, read the whole reply, radio brevity, quiet unless it needs
  you, Morse code at 20 WPM, a plain chime, or a prompt you write yourself.
- **Pod monitor.** See which Pods are running, their CPU and memory, an
  `htop`-style process list with kill, and per-Pod CPU and RAM limits.
- **Avatars.** Every bot has an animated face on a small CRT: a
  vector-phosphor robot with themes, head shapes and chest emblems, or a
  textured 3D head. Bots can restyle themselves.

<img width="1080" height="1080" alt="image" src="https://github.com/user-attachments/assets/5fcd49d3-f402-42d7-8763-7ab30f607a2b" />


## On your phone

The web UI is responsive and installable. There is also a small Android
app: the same UI full-screen, plus push notifications when a bot replies,
delivered through [UnifiedPush](https://unifiedpush.org/) (for example your
own `ntfy`) and end-to-end encrypted. It supports push-to-talk on the
volume key and spoken announcements in the background.

<img width="2160" height="2400" alt="image" src="https://github.com/user-attachments/assets/bda3923a-2bca-4d24-8449-b0615b137b94" />


## From your editor

Pods can be reached over SSH for Emacs TRAMP, Zed Remote, `sftp`, `rsync`
and plain terminals. The connection tunnels through the same HTTPS endpoint
as the web UI, so no SSH port is exposed, and each workstation is paired
with its own revocable credential.

## Security

- **Invite-only multi-tenant accounts, passkey login, and built-in HTTPS.**
  Ratchet has no passwords and no open registration. The first administrator
  bootstraps with a one-time FIDO2 passkey link and can invite additional users
  via single-use invite links (requiring FIDO2 passkey registration first, then
  self-service profile customization), optionally attaching a shared starter
  LLM model (and vision model) by reference so invitees can start chatting
  immediately without seeing or copying the admin's API key. Administrators can
  also share or revoke access to their LLM models for existing users at any
  time. Tenant isolation is the default: each
  user only sees and controls their own Pods, bots, files, terminals, SSH keys,
  push devices, and live SSE streams, with optional per-user resource quotas and
  fair per-user LLM queueing. It always serves HTTPS—with automatic Let's
  Encrypt certificates (`acme-alpn` or `acme-dns`), custom PEM files, or an
  automatic self-signed certificate for local development—and when deployed
  behind Traefik uses TCP TLS passthrough so Ratchet still terminates its own
  certificate and handles authentication directly.
- **Isolation by construction.** Every Pod has its own volume, container
  and network, runs as an unprivileged user, and never gets the Docker
  socket. The model API key stays in the control plane and is never visible
  inside a Pod.
- **Encrypted Pods** (opt-in). A Pod's workspace, chat history, attachments
  and environment variables can be encrypted at rest, unlocked by touching
  a FIDO2 hardware key. The server holds no key that can decrypt them: a
  stolen disk or database yields ciphertext only. Unlocked Pods lock again
  after a timeout (12 hours by default) and on every restart. Backup keys
  and an offline recovery key cover a lost device.
- **Take your data with you.** Any workspace exports as a `.7z` archive.
  Exports of encrypted Pods are encrypted in the browser and can be
  decrypted offline with your hardware key or recovery key, with no Ratchet
  server involved.

## What you need

- A Docker host for Pod sandboxes (rootless Podman is also available as an
  experimental backend). The Ratchet control plane itself can run as a
  standalone single Go binary (`ratchet init`, `ratchet sandbox build`,
  `ratchet service systemd`), in Docker Compose behind Traefik TCP TLS
  passthrough (as in [d.rymcg.tech](https://github.com/EnigmaCurry/d.rymcg.tech)),
  or as rootless **Podman Quadlet** units bound directly to `:443` (also
  experimental, with a `just podman-dev` dev stack; encrypted Pods are not
  supported under SELinux — see
  [Option C in setup.md](docs/setup.md#option-c-rootless-podman-quadlet)).
- A FIDO2 security key or passkey that supports WebAuthn PRF (`hmac-secret`),
  such as a YubiKey 5 or a PRF-capable platform/synced passkey. Login and Vault
  keys are bundled: each key both signs you in and unlocks encrypted Pods. A
  passkey without PRF enrolled from a setup or recovery link can still sign in,
  and can then authorize adding a PRF-capable key or passkey under **Security**
  to set up the Vault.
- An OpenAI-compatible LLM endpoint with tool calling, configured per user
  account on first sign-in (**Models & Endpoints**, or headlessly via
  `ratchet llm`) with API keys encrypted at rest. It is developed against a
  local Qwen model served by `llama.cpp`, and its per-endpoint scheduling,
  tool schemas and context compaction are tuned for that: one GPU shared
  fairly between many bots, with your interactive turns first in the queue.
- Optional: a GPU for speech-to-text, a SearXNG instance for web search, an
  image generation API key.

Ratchet is a single Go binary with the web UI embedded, and SQLite for
storage. It is a young project built for self-hosted personal and small-team
deployments with invite-only tenant isolation; expect it to change.

## Documentation

- [Setup](docs/setup.md): configuring and deploying Ratchet
- [Development](docs/development.md): building, running and testing locally
- [Design](docs/design.md): the architecture in full
- [SSH access](docs/ssh-access.md): pairing a workstation, editor setup
- [Matrix bridge](docs/matrix-bridge.md): chatting with bots from Matrix
- [Speech from inside a Pod](docs/pod-speech.md): opt-in text-to-speech for a Pod's programs
- [Android app](docs/android-twa.md) and [android/README.md](android/README.md)
- [Workspace export](docs/workspace-export.md): archives and offline decryption

## License

[MIT](LICENSE) © 2026 EnigmaCurry
