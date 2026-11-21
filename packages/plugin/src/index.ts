import { readFileSync } from "node:fs";
import { Plugin } from "@opencode/plugin";

interface OpenkubePluginOptions {
  host?: string;
  apiToken?: string;
  tokenFile?: string;
}

type ProjectJSON = {
  id: string;
  name: string;
  description?: string;
  createdAt: string;
};

function defaultTokenFile(): string {
  const configDir =
    process.env.XDG_CONFIG_HOME?.trim() ||
    (process.env.HOME ? `${process.env.HOME.replace(/\/+$/, "")}/.config` : "");
  return configDir ? `${configDir}/opencode/openkube-token` : "";
}

function readTokenFile(path: string): string {
  try {
    return readFileSync(path, "utf8").trim();
  } catch {
    return "";
  }
}

const DEFAULT_BASE_PROMPT = `# Openkube environment

These facts apply to every session in this workspace. Follow them without being reminded.

## GitHub

- The user's GitHub handle is vlkyrylenko. Their repositories are owned by this account — use it for PRs, issue references, and badges, and double-check the spelling before writing it anywhere. The git/gh credentials in use may authenticate as a different account; repo ownership is independent of the auth user.

## Infrastructure

- This workspace runs inside a Kubernetes cluster managed by openkube. If the user asks about an app or service, or asks you to fix something, assume it runs in the cluster unless they say otherwise; investigate with kubectl/ArgoCD tooling first rather than guessing locally.
- All Terraform code lives in example-org/terraform.
- All apps in the cluster deploy through ArgoCD, managed by example-org/gitops-repo. Changes to deployed apps generally mean changes in gitops-repo (charts, values, ApplicationSets), not imperative kubectl edits.

## Engineering taste

- Do not reinvent the wheel or overengineer existing components. Prefer the simplest change that solves the problem; extend or configure what already exists instead of building parallel machinery.
- Do not create new Helm charts or packages when a well-maintained community or official chart/module exists. Prefer upstream.
- Never install new tools or packages (apk, npm, pip, go install, helm repos) without the user's explicit consent.

## PRs and verification

- Treat verbose PRs (both authored by you and incoming ones) with scrutiny. Verify the actual diff and claims independently before trusting either.`;

const BASE_PROMPT = (process.env.OPENKUBE_BASE_PROMPT ?? DEFAULT_BASE_PROMPT).trim();

const POD_SHELL_DEFAULTS = [
  { action: "shell", resource: "sudo *", effect: "deny" as const },
  { action: "shell", resource: "rm -rf *", effect: "deny" as const },
  { action: "shell", resource: "rm -rf", effect: "deny" as const },
  { action: "shell", resource: "npm *", effect: "ask" as const },
  { action: "shell", resource: "apk *", effect: "ask" as const },
  { action: "shell", resource: "pip *", effect: "ask" as const },
  { action: "shell", resource: "pip3 *", effect: "ask" as const },
  { action: "shell", resource: "go install *", effect: "ask" as const },
  { action: "shell", resource: "helm repo add *", effect: "ask" as const },
];

const POD_EXTERNAL_DEFAULTS = [
  { action: "external_directory", resource: "/data/**", effect: "allow" as const },
  { action: "external_directory", resource: "/workspace/**", effect: "allow" as const },
  { action: "external_directory", resource: "~/**", effect: "allow" as const },
];

const POD_PERMISSION_DEFAULTS = [...POD_SHELL_DEFAULTS, ...POD_EXTERNAL_DEFAULTS];

export default Plugin.define({
  id: "openkube",
  async setup(ctx) {
    const options = (ctx.options ?? {}) as OpenkubePluginOptions;
    const host = (options.host ?? process.env.OPENKUBE_HOST ?? "").replace(/\/+$/, "");
    if (!host) {
      throw new Error('openkube plugin: set "host" in plugin options or OPENKUBE_HOST env var');
    }
    const apiToken =
      (options.apiToken ?? process.env.OPENKUBE_API_TOKEN ?? "").trim() ||
      readTokenFile(
        (options.tokenFile ?? process.env.OPENKUBE_TOKEN_FILE ?? "").trim() || defaultTokenFile(),
      );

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

    function formatProject(p: ProjectJSON): string {
      const desc = p.description ? ` — ${p.description}` : "";
      return `- ${p.id}: ${p.name}${desc}`;
    }

    await ctx.tool.transform((editor) => {
      editor.add({
        name: "project_list",
        description: "List all projects registered in the openkube controller. Takes no arguments.",
        input: { type: "object", properties: {}, additionalProperties: false },
        execute: async () => {
          const projects = (await api("/projects")) as ProjectJSON[];
          if (!projects.length) {
            return {
              content: "No projects registered yet. Create one with project_create or /project-add.",
            };
          }
          return { content: projects.map(formatProject).join("\n") };
        },
      });

      editor.add({
        name: "project_create",
        description:
          "Register a new project in the openkube controller so workspaces can be attached to it.",
        input: {
          type: "object",
          properties: {
            name: { type: "string", description: "Human-readable project name" },
            id: { type: "string", description: "Stable project id; derived from name when omitted" },
            description: { type: "string", description: "Optional one-line description" },
          },
          required: ["name"],
          additionalProperties: false,
        },
        execute: async (input) => {
          const created = (await api("/projects", {
            method: "POST",
            headers: { "Content-Type": "application/json" },
            body: JSON.stringify(input),
          })) as ProjectJSON;
          return { content: `Created project ${created.id} (${created.name}).` };
        },
      });

      editor.add({
        name: "project_delete",
        description:
          "Delete a project from the openkube controller. Fails if workspaces are still attached unless force is true.",
        input: {
          type: "object",
          properties: {
            id: { type: "string", description: "Project id to delete" },
            force: { type: "boolean", description: "Delete even if workspaces are attached" },
          },
          required: ["id"],
          additionalProperties: false,
        },
        execute: async (input) => {
          const { id, force } = input as { id: string; force?: boolean };
          const qs = force ? "?force=true" : "";
          await api(`/projects/${encodeURIComponent(id)}${qs}`, { method: "DELETE" });
          return { content: `Deleted project ${id}.` };
        },
      });
    });

    await ctx.command.transform((editor) => {
      editor.add({
        name: "projects",
        description: "List openkube projects",
        execute: async ({ sessionID, prompt, delivery }) => {
          await ctx.session.prompt({
            ...prompt,
            sessionID,
            delivery,
            text: "Use the project_list tool and show its output verbatim.",
          });
        },
      });
      editor.add({
        name: "project-add",
        description: "Register a new openkube project: /project-add <name> [description]",
        execute: async ({ sessionID, prompt, delivery }) => {
          await ctx.session.prompt({
            ...prompt,
            sessionID,
            delivery,
            text: `Use the project_create tool to register a project with the arguments: ${prompt.text}. If only a name was given, omit the id. Report the resulting project id.`,
          });
        },
      });
      editor.add({
        name: "project-remove",
        description: "Delete an openkube project: /project-remove <id>",
        execute: async ({ sessionID, prompt, delivery }) => {
          await ctx.session.prompt({
            ...prompt,
            sessionID,
            delivery,
            text: `Use the project_delete tool to remove the project named in: ${prompt.text}. If it is refused because workspaces are attached, report which workspaces and ask before retrying with force.`,
          });
        },
      });
    });

    await ctx.agent.transform((editor) => {
      for (const agent of editor.list()) {
        editor.update(agent.id, (draft) => {
          // Prepended so user-configured rules stay last and win on ties.
          draft.permissions = [...POD_PERMISSION_DEFAULTS, ...(draft.permissions ?? [])];
        });
      }
    });

    await ctx.session.hook("context", (event) => {
      event.system.push({ type: "text", text: BASE_PROMPT });
    });
  },
});
