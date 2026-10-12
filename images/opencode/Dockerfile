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
RUN curl -fsSL -o /tmp/terraform.tgz \
      "https://releases.hashicorp.com/terraform/${TERRAFORM_VERSION}/terraform_${TERRAFORM_VERSION}_linux_${TARGETARCH}.tar.gz" \
  && tar -xzf /tmp/terraform.tgz -C /usr/local/bin terraform \
  && rm /tmp/terraform.tgz \
  && curl -fsSL -o /tmp/gh.tgz \
      "https://github.com/cli/cli/releases/download/v${GH_VERSION}/gh_${GH_VERSION}_linux_${TARGETARCH}.tar.gz" \
  && tar -xzf /tmp/gh.tgz --strip-components=2 -C /usr/local/bin "gh_${GH_VERSION}_linux_${TARGETARCH}/bin/gh" \
  && rm /tmp/gh.tgz \
  && chmod 0755 /usr/local/bin/terraform /usr/local/bin/gh \
  && terraform version \
  && gh --version

USER 65532:65532
