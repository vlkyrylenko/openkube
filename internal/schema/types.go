package schema

import "time"

// CreateWorkspaceRequest is the JSON body for POST /workspaces.
type CreateWorkspaceRequest struct {
	ID             string            `json:"id"`
	Name           string            `json:"name"`
	ProjectID      string            `json:"projectID"`
	Env            map[string]string `json:"env,omitempty"`
	Image          string            `json:"image,omitempty"`
	GitURL         string            `json:"gitUrl,omitempty"`
	GitBranch      string            `json:"gitBranch,omitempty"`
	CloneToken     string            `json:"cloneToken,omitempty"`
	LocalDirectory string            `json:"localDirectory,omitempty"`
	Annotations    map[string]string `json:"annotations,omitempty"`
	Resources      *ResourceRequests `json:"resources,omitempty"`
	ForkFrom       string            `json:"forkFrom,omitempty"`
}

// ResourceRequests allows per-workspace CPU/memory overrides.
type ResourceRequests struct {
	CPU    string `json:"cpu,omitempty"`
	Memory string `json:"memory,omitempty"`
}

// WorkspaceResponse is returned by GET /workspaces and GET /workspaces/:id.
type WorkspaceResponse struct {
	ID            string    `json:"id"`
	Name          string    `json:"name"`
	ProjectID     string    `json:"projectID"`
	Status        string    `json:"status"`
	URL           *string   `json:"url"`
	FailureReason *string   `json:"failureReason"`
	CreatedAt     time.Time `json:"createdAt"`
}

// CreateProjectRequest is the JSON body for POST /projects.
// ID is optional: when empty it is derived from Name.
type CreateProjectRequest struct {
	ID          string `json:"id,omitempty"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

// ProjectResponse is returned by GET /projects and GET /projects/:id.
type ProjectResponse struct {
	ID          string    `json:"id"`
	Name        string    `json:"name"`
	Description string    `json:"description,omitempty"`
	CreatedAt   time.Time `json:"createdAt"`
}

// HealthResponse is returned by GET /health.
type HealthResponse struct {
	Status        string `json:"status"`
	WorkspaceHost string `json:"workspaceHost"`
}
