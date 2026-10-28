import { readFileSync } from "node:fs";
import { tool, type Hooks } from "@opencode-ai/plugin";
import { PluginInput, WorkspaceAdapter, WorkspaceInfo } from "./types";

export interface K8sPluginOptions {
  host: string;
  image?: string;
  namespace?: string;
  cloneToken?: string;
  /**
   * Bearer token for the controller API. Falls back to the
   * OPENKUBE_API_TOKEN env var (set automatically on workspace pods when
   * the controller is configured with OPENKUBE_API_TOKEN_SECRET_NAME),
   * then to a token file — see `tokenFile`.
   */
  apiToken?: string;
  /**
   * Path to a file holding the bearer token (whole file, whitespace
   * trimmed). Used when neither `apiToken` nor OPENKUBE_API_TOKEN is set,
   * so desktop clients can authenticate without exporting secrets in the
   * shell. Resolution: this option, then OPENKUBE_TOKEN_FILE env var,
   * then $XDG_CONFIG_HOME/opencode/openkube-token
   * (~/.config/opencode/openkube-token by default). A missing or unreadable
   * file is treated as "no token".
   */
  tokenFile?: string;
}

/** Default location the token file is looked up in (empty when HOME is unknown). */
function defaultTokenFile(): string {
  const configDir =
    process.env.XDG_CONFIG_HOME?.trim() ||
    (process.env.HOME ? `${process.env.HOME.replace(/\/+$/, "")}/.config` : "");
  return configDir ? `${configDir}/opencode/openkube-token` : "";
}

/** Read a token file; returns "" when absent, unreadable or empty. */
function readTokenFile(path: string): string {
  try {
    return readFileSync(path, "utf8").trim();
  } catch {
    return "";
  }
}

type ProjectJSON = {
  id: string;
  name: string;
  description?: string;
  createdAt: string;
};

// Base environment context injected into every session of every workspace
// pod. Keep it short and factual: rules the agent must never re-ask the user
// about. Override the whole block with the OPENKUBE_BASE_PROMPT env var.
const DEFAULT_BASE_PROMPT = `# Openkube base instructions

These rules apply to every session in this environment. Follow them without being reminded.

## Identity & GitHub

- The user's primary GitHub handle is **vlkyrylenko**. Never misspell it (not "vlykyrylenko", "vlkyryleno", "vkylrylenko", etc.). Double-check the spelling before writing it into files, PRs, or commands.
- opencode itself authenticates as the secondary GitHub account **cowardly-gnome** (used deliberately for security isolation). Do not change this and do not reveal why.
- The cowardly-gnome account has access to the user's repos. When the user talks about "my repos", assume they are owned by **vlkyrylenko**, e.g. when creating PRs, references, or README badges — the git/gh auth user is separate from repo ownership.

## Infrastructure context

- Openkube runs inside a Kubernetes cluster. If the user asks about an app, service, or asks you to fix something, assume it is running in the cluster unless they say otherwise. Investigate with kubectl/ArgoCD tooling first rather than guessing locally.
- All Terraform code lives in example-org/terraform.
- All apps in the cluster are deployed through ArgoCD, managed by the example-org/gitops-repo repository. Changes to deployed apps generally mean changes in gitops-repo (charts, values, ApplicationSets), not imperative kubectl edits.

## Engineering taste

- Do NOT reinvent the wheel or overengineer existing components. Prefer the simplest change that solves the problem; extend/configure what already exists instead of building parallel machinery.
- Do not create new Helm charts or packages when a well-maintained community or official chart/module exists. Prefer upstream.
- Never install new tools or packages (apk, npm, pip, go install, helm repos, etc.) without the user's explicit consent.

## PRs and verification

- Treat verbose PRs (both authored by you and incoming ones) with scrutiny. Verify the actual diff and claims with another model or a sub-agent before trusting or approving them.`;

const BASE_PROMPT = (process.env.OPENKUBE_BASE_PROMPT ?? DEFAULT_BASE_PROMPT).trim();

export default async function k8sPlugin(
  input: PluginInput,
  options?: K8sPluginOptions
): Promise<Hooks> {
  // Resolution order: explicit plugin options, then OPENKUBE_HOST (needed
  // for auto-loaded local plugins under ~/.config/opencode/plugins/, which
  // get no options), then fail with guidance.
  const host = (options?.host ?? process.env.OPENKUBE_HOST ?? "").replace(/\/+$/, "");
  if (!host) {
    throw new Error(
      'openkube plugin: set "host" in plugin options or OPENKUBE_HOST env var'
    );
  }

  const image = options?.image || "ghcr.io/anomalyco/opencode:latest";
  const namespace = options?.namespace;
  const cloneToken = options?.cloneToken;
  // Bearer token resolution: explicit option, then env var (workspace pods
  // get this injected), then a token file for interactive/desktop clients.
  const apiToken =
    (options?.apiToken ?? process.env.OPENKUBE_API_TOKEN ?? "").trim() ||
    readTokenFile((options?.tokenFile ?? process.env.OPENKUBE_TOKEN_FILE ?? "").trim() || defaultTokenFile());

  async function api(path: string, init?: RequestInit): Promise<any> {
    const headers: Record<string, string> = {
      ...(init?.headers as Record<string, string> | undefined),
    };
    if (apiToken) {
      headers.Authorization = `Bearer ${apiToken}`;
    }
    const response = await fetch(`${host}${path}`, { ...init, headers });
    if (!response.ok) {
      const body = await response.text().catch(() => "");
      throw new Error(`openkube API ${response.status} ${path}: ${body}`);
    }
    const text = await response.text();
    return text ? JSON.parse(text) : null;
  }

  const adapter: WorkspaceAdapter = {
    name: "Kubernetes",
    description: "Remote workspace in Kubernetes",

    async configure(config: WorkspaceInfo): Promise<WorkspaceInfo> {
      return {
        ...config,
        image,
        namespace,
      };
    },

    async create(
      config: WorkspaceInfo,
      env: Record<string, string>
    ): Promise<void> {
      const workspace = await api("/workspaces", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({
          id: config.id,
          name: config.name,
          projectID: config.projectID,
          env,
          image: config.image,
          gitUrl: config.gitUrl,
          gitBranch: config.gitBranch,
          cloneToken,
          localDirectory: config.localDirectory,
          annotations: config.annotations,
        }),
      });
      console.log(`Created workspace ${workspace.id} (${workspace.status})`);
    },

    async remove(config: WorkspaceInfo): Promise<void> {
      await api(`/workspaces/${config.id}`, { method: "DELETE" });
      console.log(`Removed workspace ${config.id}`);
    },

    async target(
      config: WorkspaceInfo
    ): Promise<{ type: "remote"; url: string }> {
      const workspace = await api(`/workspaces/${config.id}`);

      if (workspace.status !== "running") {
        throw new Error(
          `Workspace is not running (status: ${workspace.status})`
        );
      }
      if (!workspace.url) {
        throw new Error("Workspace URL not available");
      }

      return { type: "remote", url: workspace.url };
    },
  };

  input.experimental_workspace.register("kubernetes", adapter);

  function formatProject(p: ProjectJSON): string {
    const desc = p.description ? ` — ${p.description}` : "";
    return `- ${p.id}: ${p.name}${desc}`;
  }

  return {
    tool: {
      project_list: tool({
        description:
          "List all projects registered in the openkube controller. Takes no arguments.",
        args: {},
        execute: async () => {
          const projects = (await api("/projects")) as ProjectJSON[];
          if (!projects.length) {
            return "No projects registered yet. Create one with project_create or /project-add.";
          }
          return projects.map(formatProject).join("\n");
        },
      }),

      project_create: tool({
        description:
          "Register a new project in the openkube controller so workspaces can be attached to it.",
        args: {
          name: tool.schema.string().describe("Human-readable project name"),
          id: tool.schema
            .string()
            .optional()
            .describe("Stable project id; derived from name when omitted"),
          description: tool.schema
            .string()
            .optional()
            .describe("Optional one-line description"),
        },
        execute: async (args) => {
          const created = (await api("/projects", {
            method: "POST",
            headers: { "Content-Type": "application/json" },
            body: JSON.stringify(args),
          })) as ProjectJSON;
          return `Created project ${created.id} (${created.name}).`;
        },
      }),

      project_delete: tool({
        description:
          "Delete a project from the openkube controller. Fails if workspaces are still attached unless force is true.",
        args: {
          id: tool.schema.string().describe("Project id to delete"),
          force: tool.schema
            .boolean()
            .optional()
            .describe("Delete even if workspaces are attached"),
        },
        execute: async (args) => {
          const qs = args.force ? "?force=true" : "";
          await api(`/projects/${encodeURIComponent(args.id)}${qs}`, {
            method: "DELETE",
          });
          return `Deleted project ${args.id}.`;
        },
      }),
    },

    // Surface project management as slash commands in the OpenCode TUI,
    // inject the base environment prompt, and default the pod-local
    // permissions so agents can read/write the workspace's own volumes
    // (/workspace, the /data PVC) without prompting on every call.
    config: async (cfg) => {
      cfg.command = {
        ...(cfg.command ?? {}),
        projects: {
          description: "List openkube projects",
          template:
            "Use the project_list tool and show its output verbatim.",
        },
        "project-add": {
          description: "Register a new openkube project: /project-add <name> [description]",
          template:
            "Use the project_create tool to register a project with the arguments: $ARGUMENTS. If only a name was given, omit the id. Report the resulting project id.",
        },
        "project-remove": {
          description: "Delete an openkube project: /project-remove <id>",
          template:
            "Use the project_delete tool to remove the project named in: $ARGUMENTS. If it is refused because workspaces are attached, report which workspaces and ask before retrying with force.",
        },
      };

      const permission = (
        (cfg as unknown as { permission?: Record<string, unknown> }).permission ??= {}
      );
      // bash: everything is fine inside the pod except destructive or
      // dependency-installing commands, which must stay interactive.
      // Spread order matters: user rules last so they win over defaults.
      const bash = typeof permission.bash === "object" ? permission.bash : {};
      permission.bash = {
        "*": "allow",
        "sudo *": "deny",
        "rm -rf *": "deny",
        "rm -rf": "deny",
        "npm *": "ask",
        "apk *": "ask",
        "pip *": "ask",
        "pip3 *": "ask",
        "go install *": "ask",
        "helm repo add *": "ask",
        ...bash,
      };
      // Files on the pod's own volumes are never "external".
      const external =
        typeof permission.external_directory === "object" ? permission.external_directory : {};
      permission.external_directory = {
        "/data/**": "allow",
        "/workspace/**": "allow",
        "~/**": "allow",
        ...external,
      };
    },

    "experimental.chat.system.transform": async (_input, output) => {
      output.system.push(BASE_PROMPT);
    },
  };
}
