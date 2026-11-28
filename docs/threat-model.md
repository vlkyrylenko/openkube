# Threat model

This document states who openkube trusts, what it defends against, and —
equally important — what it does **not** defend against. Read it before
exposing a deployment to anyone other than yourself.

## Core assumption

**The agent is not trusted, even when the user is trusted.** A workspace runs
an AI coding agent that executes shell commands, installs dependencies, and
clones arbitrary repositories. Treat everything inside a workspace pod —
prompts, generated code, cloned repositories, the OpenCode process itself —
as attacker-controlled.

## Trust boundaries

```
┌────────────────────────────────────────────────────────────┐
│ Cluster control plane, secrets, node/infra credentials     │  trusted
└───────────────────────────▲────────────────────────────────┘
                            │ least-privilege RBAC (chart)
┌───────────────────────────┴────────────────────────────────┐
│ Controller: HTTP API, pod builder, TTL cleanup             │  semi-trusted
└───────────────────────────▲────────────────────────────────┘
                            │ bearer token / scoped token
┌───────────────────────────┴────────────────────────────────┐
│ Workspace pod: OpenCode agent + agent's shell + cloned repo │  NOT trusted
└────────────────────────────────────────────────────────────┘
                            │
                  git hosts, model APIs, registries (external)
```

## Threats and mitigations

| Threat | Scenario | Mitigation shipped | Limitations |
|---|---|---|---|
| Malicious prompt / prompt injection | Agent is manipulated by content in a cloned repo to exfiltrate or attack | Workspace pods run non-root with dropped caps, no SA token, RuntimeDefault seccomp; default-deny NetworkPolicy in the chart | A container is not a VM — see "Known limitations" |
| Compromised workspace attacks the controller | Agent calls the controller API from inside the pod | `OPENKUBE_WORKSPACE_TOKEN_MODE=scoped` gives pods a token limited to read/pair/delete **of their own workspace**; master token is required for creates, cross-workspace access, projects | Master mode (default) shares the full-capability token with every pod — enable scoped mode |
| Controller endpoint abuse | Internet attacker creates workloads | Static bearer token, constant-time compare; `MAX_WORKSPACES` cap; 1 MiB body limit | Default is **unauthenticated** — `OPENKUBE_API_TOKEN` must be set in every real deployment |
| Arbitrary workload creation | Token holder picks any container image | `WORKSPACE_ALLOWED_IMAGE_REGISTRIES` allowlist | Empty by default (any image) — set it in production |
| Shell injection at pod start | Branch/URL/project ID containing shell metacharacters executes in preflight | All user values POSIX-quoted into the preflight script; regression tests | URL *validation* is scheme-level only; network-level SSRF defense is the NetworkPolicy egress policy |
| TTL evasion | Caller forges `expires-at` to keep a workspace forever | `opencode.ai/*` annotation namespace is controller-managed and cannot be overridden | — |
| Resource exhaustion | Agent forks, fills disk, churns pods | ResourceQuota + LimitRange in the chart; TTL cleanup; `MAX_WORKSPACES` | Workspace pods themselves set no resource requests — the LimitRange is the enforcement point |
| Network pivoting | Agent reaches cluster services, metadata APIs, other tenants | Default-deny NetworkPolicy for workspace pods, RFC1918/metadata/link-local egress `except` rules | CNI must actually enforce NetworkPolicy (verify yours); DNS rebinding and proxy bypasses are not solved by policy alone |
| Credential theft | Git/model tokens stolen from a workspace | Tokens are per-workspace env vars from secrets, not mounted files; S3 creds are scoped to the backup bucket | Whatever key the workspace receives, the workspace can read |
| Supply chain | Malicious image or dependency | Renovate; images published from CI with `GITHUB_TOKEN` only | No image signing/SBOM yet (roadmap) |
| Abuse of a public demo | Strangers run workloads on the maintainer's cluster | Out of scope by design — openkube ships no public demo endpoint; run it in your own disposable cluster | — |

## Known limitations

Be honest about these when evaluating openkube:

1. **A container is not a VM.** The pod hardening here (non-root, dropped
   caps, seccomp, no SA token) raises the bar but does not isolate a kernel.
   For hostile multi-tenancy, run workspace pods with a sandboxed runtime
   (gVisor `runsc`, Kata) — openkube does not configure one today.
2. **`restricted` PSA compatibility is achieved by the pod builder, but the
   workspace images must run as non-root** (the shipped images run uid
   65532). Legacy root-run images need
   `WORKSPACE_POD_RUN_AS_NON_ROOT=false`, which weakens isolation.
3. **The controller writes but never reads Secrets** — credentials reach
   pods via `secretKeyRef`. Anything a workspace can read, a workspace
   attacker can read.
4. **No multi-tenancy.** There is one master token and (optionally) one
   scoped token per workspace. There are no users; do not expose this to
   mutually distrusting parties.
5. **NetworkPolicy requires a CNI that enforces it.** Default-deny is only
   as strong as your network plugin; validate it.

## Reporting

Found a way past one of these boundaries? See [SECURITY.md](../SECURITY.md).
