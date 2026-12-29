# OpenCode toolbox image: upstream OpenCode + the CLI tools used in daily work.
#
# CI publishes ghcr.io/vlkyrylenko/openkube/opencode tagged with
# OPENCODE_VERSION (see .github/workflows/build-opencode.yml).
#
# renovate: datasource=docker depName=alpine
FROM alpine:3.24

# podman build does not inject TARGETARCH; default matches the cluster (amd64).
ARG TARGETARCH=amd64
# renovate: datasource=github-releases depName=anomalyco/opencode
ARG OPENCODE_VERSION=2.4.2
# renovate: datasource=github-releases depName=cli/cli
ARG GH_VERSION=2.102.0
ARG TERRAFORM_VERSION=1.16.5

RUN apk add --no-cache \
    bash \
    ca-certificates \
    tzdata \
    curl \
    wget \
    git \
    openssh-client \
    jq \
    yq \
    fd \
    fzf \
    sqlite \
    unzip \
    make \
    gcc \
    g++ \
    musl-dev \
    nodejs \
    npm \
    python3 \
    py3-pip \
    go \
    aws-cli \
    kubectl \
    helm \
    actionlint \
    git-filter-repo \
    k9s \
    pre-commit

# Terrakube MCP server, installed from the committed lockfile so transitive
# dependencies are integrity-pinned; workspace pods run this local entrypoint.
COPY mcp/package.json mcp/package-lock.json /opt/terrakube-mcp/
RUN cd /opt/terrakube-mcp \
  && npm ci --omit=dev --ignore-scripts \
  && npm cache clean --force

RUN case "$TARGETARCH" in \
      amd64) arch=x64 ;; \
      arm64) arch=arm64 ;; \
      *) echo "unsupported TARGETARCH: $TARGETARCH" >&2; exit 1 ;; \
    esac \
  && curl -fsSL -o /tmp/opencode.tgz \
      "https://github.com/anomalyco/opencode/releases/download/v${OPENCODE_VERSION}/opencode-linux-${arch}-musl.tar.gz" \
  && tar -xzf /tmp/opencode.tgz -C /usr/local/bin \
  && rm /tmp/opencode.tgz \
  && chmod 0755 /usr/local/bin/opencode \
  && opencode --version

# Terraform and GitHub CLI are not packaged for Alpine — install pinned binaries.
RUN curl -fsSL -o /tmp/terraform.zip \
      "https://releases.hashicorp.com/terraform/${TERRAFORM_VERSION}/terraform_${TERRAFORM_VERSION}_linux_${TARGETARCH}.zip" \
  && unzip /tmp/terraform.zip terraform -d /usr/local/bin \
  && rm /tmp/terraform.zip \
  && curl -fsSL -o /tmp/gh.tgz \
      "https://github.com/cli/cli/releases/download/v${GH_VERSION}/gh_${GH_VERSION}_linux_${TARGETARCH}.tar.gz" \
  && tar -xzf /tmp/gh.tgz --strip-components=2 -C /usr/local/bin "gh_${GH_VERSION}_linux_${TARGETARCH}/bin/gh" \
  && rm /tmp/gh.tgz \
  && chmod 0755 /usr/local/bin/terraform /usr/local/bin/gh \
  && terraform version \
  && gh --version

# OpenCode agent definitions (images/opencode/agents): baked in so the image
# carries the same per-agent model config as a local install. The controller
# mirrors them into /data/opencode/agents at pod startup (internal/podspec).
COPY agents /home/opencode/.config/opencode/agents

# The toolbox must run as the unprivileged pod user with a real, writable
# home so opencode's state dir (~/.local/share) works standalone. The
# controller overrides XDG_* via pod env (see internal/k8s/manager.go), so
# cluster behaviour is unchanged.
ENV HOME=/home/opencode \
    XDG_DATA_HOME=/home/opencode/.local/share \
    XDG_CONFIG_HOME=/home/opencode/.config \
    XDG_CACHE_HOME=/home/opencode/.cache \
    XDG_STATE_HOME=/home/opencode/.local/state \
    BROWSER=/bin/true
RUN mkdir -p \
      /home/opencode/.local/share \
      /home/opencode/.local/state \
      /home/opencode/.config \
      /home/opencode/.cache \
  && chown -R 65532:65532 /home/opencode

USER 65532:65532
