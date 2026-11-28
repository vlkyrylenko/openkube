# Changelog

All notable changes to this project are documented here.
The format follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/).

## [Unreleased]

### Added
- `LICENSE` (MIT), `SECURITY.md`, `CONTRIBUTING.md`, `CODE_OF_CONDUCT.md`
- Helm chart `charts/opencode-k8s-controller` with workspace hardening
  defaults: default-deny NetworkPolicy, LimitRange, ResourceQuota,
  restricted Pod Security Standards namespace, least-privilege RBAC
- Controller & workspace pod hardening: non-root / seccomp / dropped
  capabilities baseline, preflight shell-injection fixes, request
  validation (gitUrl scheme, env names, image registry allowlist,
  workspace cap, body size limit), protected TTL annotations
- Scoped per-workspace API tokens
  (`OPENKUBE_WORKSPACE_TOKEN_MODE=scoped`) limiting a compromised
  workspace to its own workspace
- CI: gitleaks secret scanning and CodeQL analysis
