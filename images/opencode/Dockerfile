# OpenCode toolbox image: upstream OpenCode + the CLI tools used in daily work.
#
# Keep the base pin Renovate-friendly: the docker datasource bumps
# ghcr.io/anomalyco/opencode below, CI publishes ghcr.io/vlkyrylenko/openkube/opencode
# tagged with this base version (see .github/workflows/build-opencode.yml).
#
# renovate: datasource=docker depName=ghcr.io/anomalyco/opencode
FROM ghcr.io/anomalyco/opencode:1.18.34

# podman build does not inject TARGETARCH; default matches the cluster (amd64).
ARG TARGETARCH=amd64
ARG TERRAFORM_VERSION=1.16.5
# renovate: datasource=github-releases depName=cli/cli
ARG GH_VERSION=2.102.0

# aws-cli ships as AWS CLI v2 in Alpine (musl-native build; apk always resolves
# to the newest v2 available in the base image's Alpine repos — bumping the base
# above refreshes it). The tools-check in CI fails the build if it is not v2+.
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
    helm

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

# The base image runs as 65532 with HOME=/, which breaks opencode's state
# dir (~/.local/share) when the image is used standalone. Give it a real,
# writable home. The controller overrides XDG_* via pod env (see
# internal/k8s/manager.go), so cluster behaviour is unchanged.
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
