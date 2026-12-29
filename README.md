# openkube

[![openkube — disposable AI coding workspaces in Kubernetes](site/assets/banner.svg)](https://vlkyrylenko.github.io/openkube/)

[![Build and Push Controller](https://github.com/vlkyrylenko/openkube/actions/workflows/build.yml/badge.svg)](https://github.com/vlkyrylenko/openkube/actions/workflows/build.yml)
[![Site](https://img.shields.io/badge/site-vlkyrylenko.github.io%2Fopenkube-22d3ee)](https://vlkyrylenko.github.io/openkube/)

OpenCode Kubernetes workspace controller — spin up remote OpenCode workspaces in Kubernetes.

🌐 **Interactive overview:** [vlkyrylenko.github.io/openkube](https://vlkyrylenko.github.io/openkube/) — the problem it solves, how it works, and its security model as a single visual page.

> **Status: alpha.** Experimental, single-tenant by design, intended for
> evaluation and homelab use. See [SECURITY.md](SECURITY.md) for required
> deployment hardening and the documented limitations before exposing it to
> anything you care about.

## Architecture

The controller creates per-workspace resources in your cluster:

[![Architecture diagram — clients, controller, Gateway API, workspace pod and S3 state](site/assets/architecture.svg)](https://vlkyrylenko.github.io/openkube/#architecture)

- **Pod** — runs `opencode serve` with a git-cloned workspace. Before serving, a
  single `workspace-preflight` init container runs the S3 session restore and the
  git clone **in parallel**, then stamps the workspace marker and seeds the
  openkube plugin. Everything runs in the workspace image itself, so pod startup
  needs no extra image pulls.
- **Service** — ClusterIP service exposing port 4096
- **HTTPRoute** — Gateway API route for external access via `<workspace-id>.<workspace-host>`
- **Backup sidecar** (when S3 is configured) — `openkube-backup`, a standalone
  app with its own image (`ghcr.io/<org>/openkube/backup`, built from
  `images/backup/Dockerfile`), so its release cadence is fully decoupled
  from the controller. It replaces the old inline `sh -c` sync loop: plain
  argv to the aws CLI, structured logs, and a bounded **final sync on
  SIGTERM** so a rollout persists your last session changes instead of
  losing up to one interval. Subcommands: `sync` (sidecar loop), `once`
  (cron/Job), `restore` (one-time download, guard-file aware) — usable
  directly from Helm charts or CronJobs without embedding shell.

Package boundaries: `internal/backup` owns the backup domain *and* the
sidecar wiring contract (env names, excludes, image, binary path);
`internal/podspec` is a pure pod-object builder (no k8s client — pod shape is
unit-testable as a function); `internal/k8s` keeps only lifecycle
orchestration. The pod builder imports the backup contract, so producer and
consumer can never drift silently.

> **Workspace pods launch resource-free.** openkube sets no CPU/memory on
> any container and accepts no per-workspace overrides: sizing is namespace
> policy, injected at admission by a `LimitRange` owned by the deployment
> chart. See `charts/opencode-k8s-controller` (gitops-repo) for the numbers.

Idle workspaces are automatically cleaned up after a configurable TTL (default 60 min).

> OpenCode workspace images published from this repository float on `:latest`.
> Deployment pickup is handled by argocd-image-updater (digest strategy), and
> `:latest` makes Kubernetes default to `PullAlways`, so a new CI build rolls
> out without a chart bump.

## Configuration

Environment variables:

| Variable | Default | Description |
|----------|---------|-------------|
| `PORT` | `3000` | HTTP listen port |
| `K8S_NAMESPACE` | `opencode-workspaces` | Namespace for workspace pods |
| `WORKSPACE_HOST` | `workspaces.127.0.0.1.sslip.io` | Base domain for workspace URLs |
| `WORKSPACE_TTL_MINUTES` | `60` | Auto-delete idle workspaces (0 to disable) |
| `DEFAULT_IMAGE` | `ghcr.io/vlkyrylenko/openkube/opencode:latest` | Default OpenCode workspace image |
| `GATEWAY_NAME` | `gateway` | Gateway API Gateway name |
| `GATEWAY_NAMESPACE` | `gateway-system` | Gateway namespace |
| `GATEWAY_SECTION` | `https` | Gateway listener section |
| `WORKSPACE_SETUP_IMAGE` | *(workspace image)* | Image for the `workspace-preflight` init container. Must provide `sh`, plus `git` (when cloning) and the `aws` CLI (when S3 restore is configured). The bundled toolbox image ships both |
| `WORKSPACE_GIT_DEPTH` | `1` | `git clone --depth` for new workspaces; `0` = full history (slower clone, but `git log`/`blame` work) |
| `CONTROLLER_API_URL` | *(empty)* | In-cluster API URL, e.g. `http://openkube-controller.<controller-namespace>.svc:3000`. When set, every workspace pod is seeded with the built-in OpenCode plugin and given this URL as `OPENKUBE_HOST` |
| `WORKSPACE_SERVER_PASSWORD` | *(empty)* | Master secret material from which each workspace's OpenCode server password is derived (per-workspace HMAC, delivered as `OPENCODE_PASSWORD`). Empty leaves each pod's server on its own generated password and disables pairing links. Supply it via a Kubernetes Secret in the deployment |
| `OPENKUBE_API_TOKEN` | *(empty)* | Static bearer token required on all API requests (except `/health`). Empty = API unauthenticated |
| `OPENKUBE_API_TOKEN_SECRET_NAME` | *(empty)* | Secret name (key `token`) used to hand workspace pods `OPENKUBE_API_TOKEN` at runtime instead of writing the plain value into pod specs |
| `WORKSPACE_ALLOWED_IMAGE_REGISTRIES` | *(empty)* | Comma-separated registry prefixes restricting the per-request image override (e.g. `ghcr.io/vlkyrylenko`). Empty allows any image. Restrict it in production: whoever can pick the image runs arbitrary code in the cluster |
| `MAX_WORKSPACES` | `0` | Cap on concurrently managed workspace pods; additional creates are rejected with `429`. `0` = unlimited |
| `WORKSPACE_POD_RUN_AS_NON_ROOT` | `true` | Enforce `runAsNonRoot` on workspace pods. Set `false` only for legacy root-run workspace images |
| `OPENKUBE_WORKSPACE_TOKEN_MODE` | `master` | `master`: workspace pods receive the deployment-wide `OPENKUBE_API_TOKEN` (historical). `scoped`: pods receive a per-workspace HMAC token that may only read/pair/delete **their own workspace** — a compromised pod cannot create workspaces or touch projects. Requires `WORKSPACE_SERVER_PASSWORD` as the derivation key |
| `S3_BUCKET` | *(empty)* | Session-data backup bucket; with `S3_SECRET_NAME` set, enables preflight restore + backup sidecar |
| `S3_REGION` | `ca-central-1` | AWS region for the bucket |
| `S3_SECRET_NAME` | *(empty)* | Secret (keys `access_key_id`, `secret_access_key`) injected as AWS creds for restore/backup |
| `S3_BACKUP_INTERVAL` | `300` | Seconds between sidecar backup passes |
| `BACKUP_IMAGE` | `ghcr.io/vlkyrylenko/openkube/backup:latest` | Image running the `openkube-backup` sidecar |

The seeded workspace config (`internal/workspaceconfig/opencode.jsonc`) starts the
Terrakube MCP server (`@terrakube/mcp-server`, installed into the workspace image
at build time from the committed lockfile in `images/opencode/mcp`) as a local
stdio server so workspace pods can read and drive Terrakube. It needs two
environment variables:
`TERRAKUBE_API_URL` (e.g. `https://terrakube-api.example.com/api/v1/`) and
`TERRAKUBE_PAT_TOKEN` (a Terrakube personal access token). Add both as keys in the
secret named by `PROVIDER_SECRET_NAME` and list them in
`PROVIDER_SECRET_ENV_KEYS` (e.g.
`PROVIDER_SECRET_ENV_KEYS=TERRAKUBE_API_URL,TERRAKUBE_PAT_TOKEN`). The MCP server
exposes workspace and variable management tools, so bound the token's permissions
to what workspace pods should be able to change.

## Authentication

When `OPENKUBE_API_TOKEN` is set, the API accepts only requests with
`Authorization: Bearer <token>` (constant-time checked); `/health` remains
open for cluster probes.

**Scoped workspace tokens** (`OPENKUBE_WORKSPACE_TOKEN_MODE=scoped`) are the
recommended production setup: workspace pods then hold a token that may only
read, pair, and delete **their own workspace**, so a compromised pod (for
example via prompt injection in a cloned repository) cannot create new
workspaces, delete other workspaces, or manage projects. The master token
keeps full access for desktop clients. See [docs/threat-model.md](docs/threat-model.md)
for the full trust-boundary analysis. Recommended wiring:

1. Create a secret in the controller namespace:
   `kubectl -n opencode create secret generic openkube-api-token --from-literal=token="$(openssl rand -hex 32)"`
2. On the controller deployment set `OPENKUBE_API_TOKEN` (via `valueFrom`
   that secret) and `OPENKUBE_API_TOKEN_SECRET_NAME=openkube-api-token`
3. Duplicate the secret into the workspace namespace (or use your
   ExternalSecret pipeline, like `opencode-secrets`) — the pod-side
   `secretKeyRef` is **required**, so the secret must exist before the first
   workspace pod starts; otherwise the pod fails fast with
   `CreateContainerConfigError` instead of booting without a credential

The bundled OpenCode plugin sends the header automatically — it reads the
token from plugin options or the `OPENKUBE_API_TOKEN` env var, which the
controller injects into workspace pods for you.

For interactive/desktop clients that have no injected env var, the plugin
falls back to a **token file**, checked in this order: the `tokenFile`
plugin option, the `OPENKUBE_TOKEN_FILE` env var, and
`$XDG_CONFIG_HOME/opencode/openkube-token` (`~/.config/opencode/openkube-token`
by default). Store the token with e.g.
`umask 077 && printf '%s' "$TOKEN" > ~/.config/opencode/openkube-token`.
A missing file simply means "no token"; the plugin then authenticates as
before (and gets 401s if the controller requires auth).

## API

### GET /health

Returns controller status and workspace host.

### POST /workspaces

Create a new workspace.

```json
{
  "id": "wrk_abc123",
  "name": "my-workspace",
  "projectID": "proj_xyz",
  "gitUrl": "https://github.com/user/repo",
  "gitBranch": "main",
  "env": {"FOO": "bar"}
}
```

### GET /workspaces

List all workspaces. Supports `?projectID=<id>` to filter by project.

### GET /workspaces/:id

Get workspace status.

### DELETE /workspaces/:id

Delete a workspace.

### Projects

Projects are a lightweight index for grouping workspaces. OpenCode itself
identifies a project by its directory (via the `.git/opencode` marker file
that the controller writes into the workspace); the API here just remembers
which project IDs/names exist so they can be listed before any workspace is
running. Projects are stored as ConfigMaps (`project-<id>`) in the workspace
namespace.

#### POST /projects

```json
{
  "id": "homelab",
  "name": "Homelab",
  "description": "infra repos"
}
```

`id` is optional — derived from `name` when omitted. Returns `409` if the
project already exists.

#### GET /projects / GET /projects/:id

List projects / fetch one project.

#### DELETE /projects/:id

Delete a project. Refuses with `409` while workspaces still reference it;
add `?force=true` to delete anyway.

## OpenCode Plugin

The controller embeds the plugin (`packages/plugin`) and seeds it into every
workspace pod. Desktop clients load it from a local checkout:

```jsonc
{
  "plugins": [
    {
      "package": "/path/to/openkube/packages/plugin",
      "options": { "host": "https://opencode-controller.example.com" }
    }
  ]
}
```

Plugins load into the opencode **server** process, so everything the plugin
provides is available in every client of that server — the TUI, the web UI
served by a workspace pod, and the IDE extension. Two ways to get it loaded:

- **Desktop TUI** — register the local checkout as a plugin (the `package`
  path above) with your controller `host` in options
- **Inside workspace pods (Web UI)** — set `CONTROLLER_API_URL` on the
  controller deployment. The controller keeps the plugin sources in a
  ConfigMap called `openkube-plugin` and every workspace pod seeds them into
  its opencode config directory at startup with `OPENKUBE_HOST` pointing back
  at the controller. opencode auto-loads the plugin — no custom image needed

The plugin resolves its API endpoint as: explicit `host` option → `OPENKUBE_HOST`
env → error, so the in-pod path needs no config file at all.

What the plugin provides:

- `project_list`, `project_create`, and `project_delete` agent tools plus the
  `/projects`, `/project-add`, and `/project-remove` slash commands, so you
  never need `curl` for project management. Natural language works too:
  *"add a project called terraform-cloud for my AWS workspaces"*.
- **Injects a base prompt** into every session of the server (cluster
  context, repo ownership, engineering rules) via a V2 session hook.
  Replace the whole block per deployment with the `OPENKUBE_BASE_PROMPT` env
  var on the workspace pod.
- **Runs a review loop** (seeded alongside the plugin into workspace pods):
  file-changing turns by `sidekick`, `turbo`, `budget`, or `build` must end
  with a passing `reviewer` subagent verdict; the loop follows up with
  synthetic messages up to a lap limit and then reports that the changes
  went unreviewed. Opt out per workspace with `-review-loop` in the config
  `plugins` list.
- **Defaults workspace permissions** so agents don't get prompted for their
  own volumes: `external_directory` allows `/data/**`, `/workspace/**` and
  `~/**`; `shell` allows everything except destructive commands (`sudo`,
  `rm -rf` in every flag spelling, `find -delete`) and dependency-installing
  commands (`npm`, `apk`, `pip`, `go install`, `helm repo add`), which stay
  on `ask`/`deny`. These rules are prepended, so explicit user config
  always wins on ties.

### Workspaces

OpenCode 2 removed the V1 plugin surface for registering remote workspace
providers, so workspaces are created through the controller API and then
connected to like any remote server:

```
POST /workspaces  {"id": "...", "name": "...", "projectID": "...", "gitUrl": "..."}
```

The web UI of a running pod serves the full client at the workspace URL.

### Signing In

When `WORKSPACE_SERVER_PASSWORD` is set, the controller derives a stable
per-workspace OpenCode server password, delivers it to the pod, and mints
single-use connect links so no human ever types that password:

```bash
curl -H "Authorization: Bearer $OPENKUBE_API_TOKEN" \
  "$CONTROLLER_API_URL/workspaces/<id>/pair"
```

The response carries the one-shot link and its lifetime:

```json
{"url": "https://<id>.workspaces.example/auth/connect/<code>", "expires_in": 300}
```

Opening the link signs the browser in with a session cookie that lasts
30 days; the same link works in the mobile app's server field. The link is
valid for one use for five minutes. Rotating the master password re-derives
every workspace password and signs all sessions out. Without it, pods fall
back to the server's per-start generated password and `pair` answers `503`.

### Git Clone Credentials

Preflight clones private repositories with the git credential helper when
one is available. Otherwise pass `cloneToken` in the workspace-create
request body (the controller API accepts it directly):

```bash
curl -X POST "$OPENKUBE_HOST/workspaces" \
  -H "Authorization: Bearer $OPENKUBE_API_TOKEN" \
  -d '{"id": "private-repo", "name": "Private Repo", "projectID": "infra",
       "gitUrl": "https://github.com/vlkyrylenko/private.git",
       "cloneToken": "ghp_xxx"}'
```

## Deployment

### Prerequisites

1. Create the `opencode-workspaces` namespace:
   ```bash
   kubectl create namespace opencode-workspaces
   ```

2. Ensure your Gateway API Gateway has a listener for `*.workspaces.example.com` (or adjust `WORKSPACE_HOST` accordingly).

3. Ensure your wildcard TLS certificate covers `*.workspaces.example.com`.

### Helm Values

Key values to customize in `charts/opencode-k8s-controller/values.yaml`:

- `config.workspaceHost` — base domain for workspace URLs (e.g., `workspaces.example.com`)
- `config.gatewayName` — name of your Gateway API Gateway
- `config.gatewayNamespace` — namespace of your Gateway
- `config.gatewaySection` — listener section name for workspace hostnames
- `image.repository` — controller image location
- `image.tag` — controller image tag

### DNS

Create a wildcard DNS record pointing to your ingress/load balancer:

```
*.workspaces.example.com → <ingress IP>
```

### Git Clone Secret (Optional)

If you need to clone private repositories, create a Kubernetes secret with your git token:

```bash
kubectl create secret generic git-clone-token \
  --from-literal=token=ghp_xxx \
  -n opencode-workspaces
```

Then pass it to workspaces via the `cloneToken` field in the API request or plugin config.

## Development

```bash
go mod tidy
go build -o controller ./cmd/controller
./controller
```

## License

MIT
