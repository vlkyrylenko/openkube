# openkube-controller Helm chart

Self-contained chart for the [openkube](https://github.com/vlkyrylenko/openkube)
controller: the controller Deployment plus the namespace policy that makes a
workspace install safe out of the box.

```sh
helm install opencode charts/opencode-k8s-controller \
  --namespace opencode --create-namespace \
  --set config.workspaceHost=workspaces.example.com \
  --set config.gatewayName=my-gateway --set config.gatewayNamespace=gateway-system
```

Chart releases are decoupled from code releases: versioned solely by
`Chart.yaml`, published to GHCR OCI on changes under `charts/`, and tagged
`openkube-controller-v<chart-version>` with its own GitHub Release.

```sh
# Published chart
helm install opencode \
  oci://ghcr.io/vlkyrylenko/openkube/charts/opencode-k8s-controller --version <chart-version>
```

The controller namespace (`--namespace`) must already exist; only the
**workspace** namespace is created by this chart.

## Required pre-created Secrets

This chart never templates Secrets. Create them yourself (kubectl,
ExternalSecrets, SOPS, ...):

| Purpose | Set in values | Secret keys |
|---------|---------------|-------------|
| Controller API token | `secrets.apiToken.name` and `config.apiTokenSecretName` (same secret) | `token` |
| Workspace server password | `secrets.serverPassword.name` | `password` |
| Workspace provider keys | `config.providerSecretName` | `OPENCODE_API_KEY`, `COMMANDCODE_API_KEY` (optional) |
| Extra provider env keys | `config.providerSecretName` + `config.providerSecretEnvKeys` | any keys listed there, injected as optional env vars of the same name |
| S3 restore/backup | `config.s3SecretName` | `access_key_id`, `secret_access_key` |

The API-token secret must exist in `config.namespace` before the first
workspace starts: the workspace `secretKeyRef` is required by design so a pod
fails fast instead of booting without credentials.

## What the policy templates enforce

- **RBAC** (`rbac.yaml`) — a Role in the workspace namespace for
  pods/services/configmaps/httproutes only, and a ClusterRole limited to
  namespace get/create (for EnsureNamespace)
- **Controller API HTTPRoute** (`httproute.yaml`) — optional (off by
  default) Gateway API route to expose the controller API to desktop
  clients; workspace routes are created by the controller itself
  `namespaces get,create` (needed by `EnsureNamespace`). The controller never
  reads Secrets, so no secret rule exists anywhere.
- **NetworkPolicy** (`networkpolicy.yaml`) — default-deny ingress+egress for
  managed workspace pods, then: ingress only from the Gateway namespace (and
  the controller namespace, for pairing) on TCP 4096; egress only DNS, HTTPS
  443 to the internet minus RFC1918/link-local/cluster CIDRs, and TCP 3000 to
  the controller API. Override `networkPolicy.allowedEgress.exceptions` with
  your cluster's service CIDR.
- **LimitRange** (`limitrange.yaml`) — injects requests 250m/512Mi, limits
  1 CPU/2Gi and 5Gi ephemeral-storage into every container, with a
  4 CPU/8Gi per-container max.
- **ResourceQuota** (`resourcequota.yaml`) — caps pods, CPU/memory totals and
  storage.
- **Namespace** (`namespace.yaml`) — workspace namespace with
  `pod-security.kubernetes.io/{enforce,audit,warn}: restricted`.

> **Workspace pods launch resource-free.** The controller intentionally sets
> no CPU/memory on workspace containers (`internal/podspec`). The LimitRange
> is the sizing policy; it applies at admission. Sizing per workspace is not
> supported.

> **Pod Security note.** `enforce: restricted` rejects pods that do not
> declare a compliant `securityContext` (non-root, dropped capabilities,
> `RuntimeDefault` seccomp). The workspace pod builder currently sets none,
> so either relax `workspaceNamespace.podSecurity.enforce` to `baseline`
> until the controller emits a restricted-compliant pod spec, or leave
> enforcement to your own admission policy.
