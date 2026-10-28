# openkube

[![Build and Push Controller](https://github.com/vlkyrylenko/openkube/actions/workflows/build.yml/badge.svg)](https://github.com/vlkyrylenko/openkube/actions/workflows/build.yml)

OpenCode Kubernetes workspace controller — spin up remote OpenCode workspaces in Kubernetes.

## Architecture

The controller creates per-workspace resources in your cluster:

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
> chart. See `charts/opencode-k8s-controller` (argo-apps) for the numbers.

Idle workspaces are automatically cleaned up after a configurable TTL (default 60 min).

> Tip: pin `DEFAULT_IMAGE` (and your Helm `image.tag`) to a version tag like
> `ghcr.io/vlkyrylenko/openkube/opencode:1.18.34` rather than `latest`. A `:latest`
> tag forces `ImagePullPolicy: Always`, adding a registry round trip to every
> workspace pod start even when the image is already cached on the node.

## Configuration

Environment variables:

| Variable | Default | Description |
|----------|---------|-------------|
| `PORT` | `3000` | HTTP listen port |
| `K8S_NAMESPACE` | `opencode-workspaces` | Namespace for workspace pods |
| `WORKSPACE_HOST` | `workspaces.127.0.0.1.sslip.io` | Base domain for workspace URLs |
| `WORKSPACE_TTL_MINUTES` | `60` | Auto-delete idle workspaces (0 to disable) |
| `DEFAULT_IMAGE` | `ghcr.io/anomalyco/opencode:latest` | Default OpenCode image |
| `GATEWAY_NAME` | `homelab-gateway` | Gateway API Gateway name |
| `GATEWAY_NAMESPACE` | `kube-tools` | Gateway namespace |
| `GATEWAY_SECTION` | `https` | Gateway listener section |
| `WORKSPACE_SETUP_IMAGE` | *(workspace image)* | Image for the `workspace-preflight` init container. Must provide `sh`, plus `git` (when cloning) and the `aws` CLI (when S3 restore is configured). The bundled toolbox image ships both |
| `WORKSPACE_GIT_DEPTH` | `1` | `git clone --depth` for new workspaces; `0` = full history (slower clone, but `git log`/`blame` work) |
| `CONTROLLER_API_URL` | *(empty)* | In-cluster API URL, e.g. `http://opencode-k8s-controller.opencode.svc:3000`. When set, every workspace pod is seeded with the built-in OpenCode plugin and given this URL as `OPENKUBE_HOST` |
| `OPENKUBE_API_TOKEN` | *(empty)* | Static bearer token required on all API requests (except `/health`). Empty = API unauthenticated |
| `OPENKUBE_API_TOKEN_SECRET_NAME` | *(empty)* | Secret name (key `token`) used to hand workspace pods `OPENKUBE_API_TOKEN` at runtime instead of writing the plain value into pod specs |
| `S3_BUCKET` | *(empty)* | Session-data backup bucket; with `S3_SECRET_NAME` set, enables preflight restore + backup sidecar |
| `S3_REGION` | `ca-central-1` | AWS region for the bucket |
| `S3_SECRET_NAME` | *(empty)* | Secret (keys `access_key_id`, `secret_access_key`) injected as AWS creds for restore/backup |
| `S3_BACKUP_INTERVAL` | `300` | Seconds between sidecar backup passes |
| `BACKUP_IMAGE` | `ghcr.io/vlkyrylenko/openkube/backup:latest` | Image running the `openkube-backup` sidecar; pin a tag or digest from `.github/workflows/build-backup.yml` |

## Authentication

When `OPENKUBE_API_TOKEN` is set, the API accepts only requests with
`Authorization: Bearer <token>` (constant-time checked); `/health` remains
open for cluster probes. Recommended wiring:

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

Use the `opencode-k8s-workspaces` npm plugin to create workspaces from OpenCode:

```json
{
  "plugin": [
    [
      "opencode-k8s-workspaces",
      {
        "host": "https://opencode-controller.yourhomelab.ca"
      }
    ]
  ]
}
```

Then press `Ctrl+P`, type `warp`, and select **Kubernetes**.

### Managing Projects from Any Client (TUI, Web UI, IDE)

The same plugin registers project management, so you never need `curl`:

| Slash command | What it does |
|---|---|
| `/projects` | List registered projects |
| `/project-add <name> [description]` | Register a new project (id derived from name) |
| `/project-remove <id>` | Delete a project (asks before forcing if workspaces are attached) |

The plugin also exposes `project_list`, `project_create`, and `project_delete`
as agent tools, so natural language works too: *"add a project called
terraform-cloud for my AWS workspaces"*.

Plugins load into the opencode **server** process, so everything above is
available in every client of that server — the TUI, the web UI served by a
workspace pod, and the IDE extension. Two ways to get the plugin loaded:

- **Desktop TUI** — drop a loader file in `~/.config/opencode/plugins/` that
  imports `packages/plugin/src/index.ts` and passes your controller `host`
- **Inside workspace pods (Web UI)** — set `CONTROLLER_API_URL` on the
  controller deployment. The controller embeds the plugin sources
  (`packages/plugin`), keeps them in a ConfigMap called `openkube-plugin`,
  and every workspace pod seeds them into its opencode config directory at
  startup with `OPENKUBE_HOST` pointing back at the controller. opencode
  auto-loads the plugin — no npm package, no custom image required

The plugin resolves its API endpoint as: explicit `host` option → `OPENKUBE_HOST`
env → error, so the in-pod path needs no config file at all.

On top of the project tools, the seeded plugin also:

- **Injects a base prompt** into every session of the server (cluster context,
  repo ownership, engineering rules) via `experimental.chat.system.transform`.
  Replace the whole block per deployment with the `OPENKUBE_BASE_PROMPT` env
  var on the workspace pod.
- **Defaults workspace permissions** so agents don't get prompted for their
  own volumes: `external_directory` allows `/data/**`, `/workspace/**` and
  `~/**`; `bash` allows everything except destructive (`sudo`, `rm -rf`) and
  dependency-installing commands (`npm`, `apk`, `pip`, `go install`,
  `helm repo add`), which stay on `ask`/`deny`. Explicit user config always
  wins over these defaults.

> Note: the plugin sources in this repo are the ones the controller seeds.
> The third-party `opencode-k8s-workspaces` npm package is **not** used by
> workspace pods and may lag behind.

Requires a controller build that includes the `/projects` API (>= the version
shipped with PR #24).

### Git Clone Credentials

For private repositories, the plugin auto-detects HTTPS remotes and uses your git credential helper. If the credential helper is not available, set a clone token:

```json
{
  "plugin": [
    [
      "opencode-k8s-workspaces",
      {
        "host": "https://opencode-controller.yourhomelab.ca",
        "cloneToken": "{env:OPENCODE_K8S_GIT_CLONE_TOKEN}"
      }
    ]
  ]
}
```

Then set the environment variable:

```bash
export OPENCODE_K8S_GIT_CLONE_TOKEN=ghp_xxx
```

## Deployment

### Prerequisites

1. Create the `opencode-workspaces` namespace:
   ```bash
   kubectl create namespace opencode-workspaces
   ```

2. Ensure your Gateway API Gateway has a listener for `*.workspaces.yourhomelab.ca` (or adjust `WORKSPACE_HOST` accordingly).

3. Ensure your wildcard TLS certificate covers `*.workspaces.yourhomelab.ca`.

### Helm Values

Key values to customize in `charts/opencode-k8s-controller/values.yaml`:

- `config.workspaceHost` — base domain for workspace URLs (e.g., `workspaces.yourhomelab.ca`)
- `config.gatewayName` — name of your Gateway API Gateway
- `config.gatewayNamespace` — namespace of your Gateway
- `config.gatewaySection` — listener section name for workspace hostnames
- `image.repository` — controller image location
- `image.tag` — controller image tag

### DNS

Create a wildcard DNS record pointing to your ingress/load balancer:

```
*.workspaces.yourhomelab.ca → <ingress IP>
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
