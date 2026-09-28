export interface WorkspaceInfo {
  id: string;
  name: string;
  projectID: string;
  image?: string;
  namespace?: string;
  gitUrl?: string;
  gitBranch?: string;
  localDirectory?: string;
  annotations?: Record<string, string>;
  resources?: {
    cpu?: string;
    memory?: string;
  };
}

export interface WorkspaceAdapter {
  name: string;
  description: string;
  configure(config: WorkspaceInfo): Promise<WorkspaceInfo>;
  create(config: WorkspaceInfo, env: Record<string, string>): Promise<void>;
  remove(config: WorkspaceInfo): Promise<void>;
  target(config: WorkspaceInfo): Promise<{ type: "remote"; url: string }>;
}

export interface PluginInput {
  experimental_workspace: {
    register(type: string, adapter: WorkspaceAdapter): void;
  };
}
