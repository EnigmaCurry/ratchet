# syntax=docker/dockerfile:1

# Ratchet sandbox base image: the shared, stateless read-only toolchain that
# every Pod container runs. Customizable per Pod via image tag or
# /workspace/etc/bootstrap.sh.

# Ubuntu 24.04 LTS base (Debian Bookworm also supported by the same set).
FROM ubuntu:24.04

# Keep apt quiet and avoid interactive prompts (e.g. tzdata).
ENV DEBIAN_FRONTEND=noninteractive

# Base toolchain + Docker CLI (client-only: no local dockerd).
RUN apt-get update && apt-get install -y --no-install-recommends \
        ca-certificates \
        curl \
        gnupg \
        && install -m 0755 -d /etc/apt/keyrings \
        && curl -fsSL https://download.docker.com/linux/ubuntu/gpg \
            -o /etc/apt/keyrings/docker.asc \
        && chmod a+r /etc/apt/keyrings/docker.asc \
        && echo "deb [arch=$(dpkg --print-architecture) signed-by=/etc/apt/keyrings/docker.asc] https://download.docker.com/linux/ubuntu $(. /etc/os-release && echo $VERSION_CODENAME) stable" \
            > /etc/apt/sources.list.d/docker.list \
        && apt-get update && apt-get install -y --no-install-recommends \
        tini \
        bash \
        fuse3 \
        gocryptfs \
        tmux \
        procps \
        psmisc \
        lsof \
        less \
        file \
        tree \
        jq \
        7zip \
        unzip \
        zip \
        xz-utils \
        zstd \
        sqlite3 \
        openssl \
        nano \
        vim-tiny \
        ripgrep \
        fd-find \
        openssh-client \
        openssh-server \
        iproute2 \
        nftables \
        iputils-ping \
        netcat-openbsd \
        traceroute \
        socat \
        dnsutils \
        wget \
        rsync \
        git \
        make \
        build-essential \
        python3 \
        python3-venv \
        python3-pip \
        nodejs \
        npm \
        docker-ce-cli \
        docker-buildx-plugin \
        docker-compose-plugin \
        && ln -sf "$(command -v fdfind || echo /usr/bin/fdfind)" /usr/local/bin/fd \
        && rm -rf /var/lib/apt/lists/*

# uv (fast Python package manager) & mise (polyglot persistent tool manager) — static binaries.
COPY --from=ghcr.io/astral-sh/uv:latest /uv /usr/local/bin/uv
COPY --from=jdxcode/mise:latest /usr/local/bin/mise /usr/local/bin/mise

# GitHub CLI (gh) — official install script.
RUN curl -fsSL https://cli.github.com/packages/githubcli-archive-keyring.gpg \
        | gpg --dearmor -o /usr/share/keyrings/githubcli-archive-keyring.gpg \
    && echo "deb [arch=$(dpkg --print-architecture) signed-by=/usr/share/keyrings/githubcli-archive-keyring.gpg] https://cli.github.com/packages stable main" \
        > /etc/apt/sources.list.d/github-cli.list \
    && apt-get update && apt-get install -y --no-install-recommends gh \
    && rm -rf /var/lib/apt/lists/*

# DigitalOcean CLI (doctl) — official static tarball.
RUN ARCH="$(dpkg --print-architecture)" \
    && case "$ARCH" in \
         amd64) DOCTL_ARCH="amd64" ;; \
         arm64) DOCTL_ARCH="arm64" ;; \
         *) echo "unsupported arch: $ARCH"; exit 1 ;; \
       esac \
    && DOCTL_VERSION="1.121.0" \
    && curl -fsSL "https://github.com/digitalocean/doctl/releases/download/v${DOCTL_VERSION}/doctl-${DOCTL_VERSION}-linux-${DOCTL_ARCH}.tar.gz" \
        | tar -xz -C /usr/local/bin doctl \
    && chmod 0755 /usr/local/bin/doctl

# Headless Chromium (via Playwright, pinned to Node-18-compatible 1.58.2) for
# Pod-local CDP preview and screenshots on both amd64 and arm64 (Ubuntu 24.04's
# apt chromium-browser is a snap stub). Prefer Playwright's dedicated
# chrome-headless-shell / headless_shell binary (bundled ANGLE + SwiftShader
# WebGL/WebGL2 libs, unthrottled headless compositor, no GCM background spam),
# falling back to full chrome if absent.
ENV PLAYWRIGHT_BROWSERS_PATH=/opt/ratchet-browser
RUN mkdir -p /opt/ratchet-browser \
    && PLAYWRIGHT_BROWSERS_PATH=/opt/ratchet-browser npx --yes playwright@1.58.2 install --with-deps chromium \
    && CHROME_PATH="$(find /opt/ratchet-browser -type f \( -name chrome-headless-shell -o -name headless_shell \) -perm -111 | sort | head -n 1)" \
    && if [ -z "$CHROME_PATH" ]; then CHROME_PATH="$(find /opt/ratchet-browser -type f -name chrome -perm -111 | sort | head -n 1)"; fi \
    && test -n "$CHROME_PATH" \
    && ln -sf "$CHROME_PATH" /usr/local/bin/ratchet-chromium \
    && chmod -R a+rX /opt/ratchet-browser \
    && rm -rf /root/.npm /root/.cache /tmp/* /var/lib/apt/lists/*

# Dedicated unprivileged sandbox account (`ratchet`, UID/GID 1000:1000, no sudo)
# + allow_other for gocryptfs FUSE mounts. Remove Ubuntu 24.04's built-in
# `ubuntu` (1000:1000) account and any sudoers drop-ins so bots cannot escalate.
RUN (userdel -r ubuntu 2>/dev/null || true) \
    && (groupdel ubuntu 2>/dev/null || true) \
    && rm -rf /etc/sudoers /etc/sudoers.d \
    && groupadd -g 1000 ratchet \
    && useradd -u 1000 -g 1000 -M -d /workspace/home -s /bin/bash ratchet \
    && mkdir -p /workspace \
    && chown 1000:1000 /workspace \
    && (grep -qxF 'user_allow_other' /etc/fuse.conf 2>/dev/null || echo 'user_allow_other' >> /etc/fuse.conf)

ENV USER=ratchet \
    LOGNAME=ratchet \
    HOME=/workspace/home \
    MISE_DATA_DIR=/workspace/home/.local/share/mise \
    MISE_CONFIG_DIR=/workspace/home/.config/mise \
    MISE_CACHE_DIR=/workspace/home/.cache/mise \
    MISE_TRUSTED_CONFIG_PATHS=/workspace \
    MISE_YES=1 \
    NPM_CONFIG_PREFIX=/workspace/home/.local \
    GOPATH=/workspace/home/go \
    CARGO_HOME=/workspace/home/.cargo \
    PATH=/workspace/home/.local/share/mise/shims:/workspace/home/.local/bin:/workspace/home/go/bin:/workspace/home/.cargo/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin
WORKDIR /workspace
USER 1000:1000

# tini is PID 1 (zombie reaping); `sleep infinity` is the anchor that keeps the
# stateless container alive between tool calls.
ENTRYPOINT ["/usr/bin/tini", "--"]
CMD ["sleep", "infinity"]
