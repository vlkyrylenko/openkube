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

    // Surface project management as slash commands in the OpenCode TUI.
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
    },
  };
}
