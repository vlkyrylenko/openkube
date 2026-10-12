# openkube

[![Build and Push Controller](https://github.com/vlkyrylenko/openkube/actions/workflows/build.yml/badge.svg)](https://github.com/vlkyrylenko/openkube/actions/workflows/build.yml)

OpenCode Kubernetes workspace controller — spin up remote OpenCode workspaces in Kubernetes.

## Architecture

The controller creates per-workspace resources in your cluster:

- **Pod** — runs `opencode serve` with a git-cloned workspace
- **Service** — ClusterIP service exposing port 4096
- **HTTPRoute** — Gateway API route for external access via `<workspace-id>.<workspace-host>`

Idle workspaces are automatically cleaned up after a configurable TTL (default 60 min).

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
| `DEFAULT_CPU` | `500m` | Default CPU request/limit per workspace |
| `DEFAULT_MEMORY` | `512Mi` | Default memory request/limit per workspace |
| `WORKSPACE_PLUGIN_SPEC` | *(empty)* | npm spec injected into every workspace server, e.g. `opencode-k8s-workspaces@0.2.0`. Empty disables injection |
| `CONTROLLER_API_URL` | *(empty)* | In-cluster API URL given to workspaces as `OPENKUBE_HOST`, e.g. `http://opencode-k8s-controller.opencode.svc:3000` |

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

- **Desktop TUI** — put a loader file in `~/.config/opencode/plugins/` that
  imports the plugin and passes `host`, or list it in `opencode.json`:
  ```json
  "plugin": [["opencode-k8s-workspaces", {"host": "https://opencode-controller.example.com"}]]
  ```
- **Inside workspace pods (web UI)** — set `WORKSPACE_PLUGIN_SPEC` and
  `CONTROLLER_API_URL` on the controller deployment. Every new workspace pod
  then receives `OPENCODE_CONFIG_CONTENT={"plugin":["<spec>"]}` and
  `OPENKUBE_HOST=<url>`; opencode auto-installs the npm plugin at startup.

The plugin resolves its API endpoint as: explicit `host` option → `OPENKUBE_HOST`
env → error, so the in-pod path needs no config file at all.

To publish a new plugin version, bump `packages/plugin/package.json` and run
`npm publish` there (`bun run e2e` validates the hooks against a stub API first).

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
