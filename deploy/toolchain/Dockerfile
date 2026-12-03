# ghcr.io/xavidop/kojo-toolchain: the image a sandbox runs when a skill's kit
# names none (sandbox.image defaults to it, at the tag of the kōjō release).
#
# It is a workbench for agents, not part of kōjō: a Debian with the tools the
# built-in skills reach for, so that reproducing a bug or running a test suite
# does not start with installing a compiler. A repository with other needs
# names its own image in its kit.
#
# What the sandbox drivers need from an image, all of which is here:
#   - sh, sleep, true, id, chown, tar, tr, grep, sed, cut, kill, env, chmod
#     and git (every driver);
#   - /bin/bash, CA certificates and a non-root user `agent` with uid 1000
#     (Docker Sandboxes' base image contract);
#   - a /workspace that user owns (the k8s driver mounts the session's
#     volume there and runs as uid 1000).
#
# It has the Docker client (docker, buildx and compose) but no daemon. A skill
# with needs_docker gets a daemon from the driver (Docker Sandboxes gives each
# sandbox its own); where the driver gives none, the client finds nothing to
# talk to and the subagent is told to work without Docker.
#
# There is no secret in it and nothing to configure: credentials never enter
# a sandbox. The default command only keeps a container alive; the drivers
# start their own.
#
# Pinned: the base by digest, Go and Node.js by version and checksum
# (Dependabot moves the base; scripts/toolchain-build.sh builds and checks it
# locally, release.yml builds it for linux/amd64 and linux/arm64). The Debian packages
# come from the release the base image is a snapshot of.
FROM debian:trixie-20261123-slim@sha256:8aa5a7bf5a1955bddbe7d74fcdd0b91ab30e74362a8b73af672b0481b35b44a0

# Set by buildx: amd64 or arm64.
ARG TARGETARCH

# Go: https://go.dev/dl/ (the sha256 of go<version>.linux-<arch>.tar.gz).
ARG GO_VERSION=1.27.4
ARG GO_SHA256_AMD64=7226736c2339719cda28fbf3a54d71aa63bcefe376e98cef00034268dab24840
ARG GO_SHA256_ARM64=3392582988a273a87ab5043ee1b2c9c17a2c3c00580bf9326c47a2e0aaaeac92

# Node.js LTS: https://nodejs.org/dist/v<version>/SHASUMS256.txt
# (node-v<version>-linux-x64.tar.xz and -linux-arm64.tar.xz).
ARG NODE_VERSION=26.14.0
ARG NODE_SHA256_AMD64=9d71dc178e15eb59247e7acfc863b1ad501d0c8feffbec81ff775d43cfb0e8f1
ARG NODE_SHA256_ARM64=99064162db575e6a4cf77a6c34ea278b41d535808078766ec6ebd833915e872b

ENV DEBIAN_FRONTEND=noninteractive \
    LANG=C.UTF-8

RUN apt-get update \
 && apt-get install -y --no-install-recommends \
      bash \
      build-essential \
      ca-certificates \
      curl \
      docker-buildx \
      docker-cli \
      docker-compose \
      git \
      jq \
      make \
      openssh-client \
      patch \
      procps \
      python3 \
      python3-pip \
      python3-venv \
      ripgrep \
      tar \
      unzip \
      wget \
      xz-utils \
      zip \
 && rm -rf /var/lib/apt/lists/*

RUN set -eu; \
    case "$TARGETARCH" in \
      amd64) go_sha="$GO_SHA256_AMD64"; node_arch=x64; node_sha="$NODE_SHA256_AMD64" ;; \
      arm64) go_sha="$GO_SHA256_ARM64"; node_arch=arm64; node_sha="$NODE_SHA256_ARM64" ;; \
      *) echo "unsupported architecture: $TARGETARCH" >&2; exit 1 ;; \
    esac; \
    curl -fsSL -o /tmp/go.tgz "https://dl.google.com/go/go${GO_VERSION}.linux-${TARGETARCH}.tar.gz"; \
    echo "$go_sha  /tmp/go.tgz" | sha256sum -c -; \
    tar -C /usr/local -xzf /tmp/go.tgz; \
    curl -fsSL -o /tmp/node.txz "https://nodejs.org/dist/v${NODE_VERSION}/node-v${NODE_VERSION}-linux-${node_arch}.tar.xz"; \
    echo "$node_sha  /tmp/node.txz" | sha256sum -c -; \
    mkdir -p /usr/local/node; \
    tar -C /usr/local/node --strip-components=1 -xJf /tmp/node.txz; \
    rm -f /tmp/go.tgz /tmp/node.txz

# The agent: uid 1000, a home of its own, and the workspace.
RUN useradd --uid 1000 --user-group --create-home --shell /bin/bash agent \
 && mkdir -p /workspace \
 && chown agent:agent /workspace

# Tool caches go to the agent's home; GOPATH/bin and npm's global prefix are
# on PATH, so `go install` and `npm install -g` work without root.
ENV HOME=/home/agent \
    GOPATH=/home/agent/go \
    NPM_CONFIG_PREFIX=/home/agent/.npm-global \
    PIP_BREAK_SYSTEM_PACKAGES=1 \
    PATH=/home/agent/go/bin:/home/agent/.npm-global/bin:/home/agent/.local/bin:/usr/local/go/bin:/usr/local/node/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin

USER 1000:1000
WORKDIR /workspace
# Keeps a container alive when nothing else is asked of it.
CMD ["sleep", "infinity"]
