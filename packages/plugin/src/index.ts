import { PluginInput, WorkspaceAdapter, WorkspaceInfo } from "./types";

export interface K8sPluginOptions {
  host: string;
  image?: string;
  namespace?: string;
  cloneToken?: string;
}

export default async function k8sPlugin(
  input: PluginInput,
  options?: K8sPluginOptions
): Promise<void> {
  const host = options?.host;
  if (!host) {
    throw new Error("host is required in plugin options");
  }

  const image = options?.image || "ghcr.io/anomalyco/opencode:latest";
  const namespace = options?.namespace;
  const cloneToken = options?.cloneToken;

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
      const response = await fetch(`${host}/workspaces`, {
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
          resources: config.resources,
        }),
      });

      if (!response.ok) {
        const error = await response.text();
        throw new Error(`Failed to create workspace: ${error}`);
      }

      const workspace = await response.json();
      console.log(`Created workspace ${workspace.id} (${workspace.status})`);
    },

    async remove(config: WorkspaceInfo): Promise<void> {
      const response = await fetch(`${host}/workspaces/${config.id}`, {
        method: "DELETE",
      });

      if (!response.ok) {
        const error = await response.text();
        throw new Error(`Failed to remove workspace: ${error}`);
      }

      console.log(`Removed workspace ${config.id}`);
    },

    async target(
      config: WorkspaceInfo
    ): Promise<{ type: "remote"; url: string }> {
      const response = await fetch(`${host}/workspaces/${config.id}`);

      if (!response.ok) {
        throw new Error(`Failed to get workspace status`);
      }

      const workspace = await response.json();

      if (workspace.status !== "running") {
        throw new Error(
          `Workspace is not running (status: ${workspace.status})`
        );
      }

      if (!workspace.url) {
        throw new Error("Workspace URL not available");
      }

      return {
        type: "remote",
        url: workspace.url,
      };
    },
  };

  input.experimental_workspace.register("kubernetes", adapter);
}
