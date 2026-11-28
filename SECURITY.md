# Security Policy

## Reporting a vulnerability

Please do **not** open a public GitHub issue for security vulnerabilities.

Report privately via [GitHub Security Advisories](https://github.com/vlkyrylenko/openkube/security/advisories/new)
("Report a vulnerability"). Include a description, reproduction steps, and
your assessment of impact. You will get a response within 7 days.

## Scope

The following are in scope:

- The controller HTTP API (`internal/api`) — auth bypass, injection, SSRF,
  request smuggling, unsafe workspace creation.
- Workspace pod construction (`internal/podspec`, `internal/k8s`) — any path
  that lets a workspace request escape its pod template (host mounts,
  privileged containers, service account token access, node/cluster access).
- The workspace → controller trust boundary — a compromised workspace pod
  must not be able to manage other workspaces or the controller itself.
- GitHub Actions workflows in this repository.

Out of scope: OpenCode itself, your CNI/Gateway API implementation, and the
Kubernetes control plane. See `docs/threat-model.md` for the assumptions this
project makes and what it does **not** defend against.

## Deployment expectations

openkube is alpha software. Running it requires you to:

- Set `OPENKUBE_API_TOKEN` (the API is unauthenticated when it is empty).
- Restrict network access to the controller API.
- Apply the workspace namespace policies from the bundled Helm chart
  (NetworkPolicy, LimitRange, ResourceQuota).

## Hardening guarantees

- All API tokens are compared in constant time.
- Workspace pods never receive cluster credentials; the service account token
  is not automounted.
- Per-workspace scoped tokens (`OPENKUBE_WORKSPACE_TOKEN_MODE=scoped`) limit a
  compromised workspace to managing only its own workspace.
