package api

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/vlkyrylenko/openkube/internal/k8s"
	"github.com/vlkyrylenko/openkube/internal/podspec"
	"github.com/vlkyrylenko/openkube/internal/schema"
)

// Server is the HTTP API server.
type Server struct {
	*http.Server
	manager *k8s.Manager
	cfg     k8s.Config
}

// NewServer creates a new API server.
func NewServer(manager *k8s.Manager, cfg k8s.Config, addr string) *Server {
	r := chi.NewRouter()
	r.Use(middleware.Logger)
	r.Use(middleware.Recoverer)
	r.Use(middleware.RequestID)
	r.Use(corsMiddleware)

	s := &Server{
		manager: manager,
		cfg:     cfg,
	}

	// Registered after CORS so OPTIONS preflight (handled inside
	// corsMiddleware) short-circuits without credentials. /health stays
	// public for kube readiness/liveness probes.
	r.Use(s.authMiddleware)

	r.Get("/health", s.handleHealth)
	r.Route("/workspaces", func(r chi.Router) {
		r.Get("/", s.handleListWorkspaces)
		r.Post("/", s.handleCreateWorkspace)
		r.Get("/{id}", s.handleGetWorkspace)
		r.Get("/{id}/pair", s.handlePairWorkspace)
		r.Delete("/{id}", s.handleDeleteWorkspace)
	})
	r.Route("/projects", func(r chi.Router) {
		r.Get("/", s.handleListProjects)
		r.Post("/", s.handleCreateProject)
		r.Get("/{id}", s.handleGetProject)
		r.Delete("/{id}", s.handleDeleteProject)
	})

	s.Server = &http.Server{
		Addr:         addr,
		Handler:      r,
		ReadTimeout:  15 * time.Second,
		WriteTimeout: 15 * time.Second,
		IdleTimeout:  60 * time.Second,
	}
	return s
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	resp := schema.HealthResponse{
		Status:        "ok",
		WorkspaceHost: s.cfg.WorkspaceHost,
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleListWorkspaces(w http.ResponseWriter, r *http.Request) {
	workspaces, err := s.manager.ListWorkspaces(r.Context())
	if err != nil {
		slog.Error("list workspaces failed", "error", err)
		writeError(w, http.StatusInternalServerError, "failed to list workspaces")
		return
	}
	projectID := r.URL.Query().Get("projectID")
	resp := make([]schema.WorkspaceResponse, 0, len(workspaces))
	for _, ws := range workspaces {
		if projectID != "" && ws.ProjectID != projectID {
			continue
		}
		resp = append(resp, toResponse(ws))
	}
	writeJSON(w, http.StatusOK, resp)
}

// maxBodyBytes bounds request bodies. Workspace creates carry small JSON
// payloads; anything larger is either a bug or abuse.
const maxBodyBytes = 1 << 20 // 1 MiB

func (s *Server) handleCreateWorkspace(w http.ResponseWriter, r *http.Request) {
	var req schema.CreateWorkspaceRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBodyBytes)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if req.ID == "" || req.Name == "" || req.ProjectID == "" {
		writeError(w, http.StatusBadRequest, "id, name, and projectID are required")
		return
	}

	input := &k8s.CreateWorkspaceInput{
		ID:             req.ID,
		Name:           req.Name,
		ProjectID:      req.ProjectID,
		Env:            req.Env,
		Image:          req.Image,
		GitURL:         req.GitURL,
		GitBranch:      req.GitBranch,
		CloneToken:     req.CloneToken,
		LocalDirectory: req.LocalDirectory,
		Annotations:    req.Annotations,
	}
	if err := s.manager.CreateWorkspace(r.Context(), input); err != nil {
		slog.Error("create workspace failed", "id", req.ID, "error", err)
		switch {
		case errors.Is(err, k8s.ErrInvalidInput):
			writeError(w, http.StatusBadRequest, err.Error())
		case errors.Is(err, k8s.ErrWorkspaceLimit):
			writeError(w, http.StatusTooManyRequests, "workspace limit reached")
		default:
			writeError(w, http.StatusInternalServerError, "failed to create workspace")
		}
		return
	}

	resp := schema.WorkspaceResponse{
		ID:        req.ID,
		Name:      req.Name,
		ProjectID: req.ProjectID,
		Status:    "pending",
		CreatedAt: time.Now().UTC(),
	}
	writeJSON(w, http.StatusCreated, resp)
}

func (s *Server) handleGetWorkspace(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	ws, err := s.manager.GetWorkspace(r.Context(), id)
	if err != nil {
		slog.Error("get workspace failed", "id", id, "error", err)
		writeError(w, http.StatusInternalServerError, "failed to get workspace")
		return
	}
	if ws == nil {
		writeError(w, http.StatusNotFound, "workspace not found")
		return
	}
	writeJSON(w, http.StatusOK, toResponse(*ws))
}

func (s *Server) handlePairWorkspace(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	ws, err := s.manager.GetWorkspace(r.Context(), id)
	if err != nil {
		slog.Error("pair: get workspace failed", "id", id, "error", err)
		writeError(w, http.StatusInternalServerError, "failed to get workspace")
		return
	}
	if ws == nil {
		writeError(w, http.StatusNotFound, "workspace not found")
		return
	}
	if ws.Status != "running" {
		writeError(w, http.StatusConflict, "workspace is not running")
		return
	}
	link, expiresIn, err := s.manager.PairLink(r.Context(), id)
	if err != nil {
		if errors.Is(err, k8s.ErrPairDisabled) {
			writeError(w, http.StatusServiceUnavailable, "pairing disabled: WORKSPACE_SERVER_PASSWORD not set on the controller")
			return
		}
		slog.Error("pair link failed", "id", id, "error", err)
		writeError(w, http.StatusBadGateway, "failed to mint pairing link")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"url": link, "expires_in": expiresIn})
}

func (s *Server) handleDeleteWorkspace(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if err := s.manager.DeleteWorkspace(r.Context(), id); err != nil {
		slog.Error("delete workspace failed", "id", id, "error", err)
		writeError(w, http.StatusInternalServerError, "failed to delete workspace")
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"success": true})
}

func (s *Server) handleListProjects(w http.ResponseWriter, r *http.Request) {
	projects, err := s.manager.ListProjects(r.Context())
	if err != nil {
		slog.Error("list projects failed", "error", err)
		writeError(w, http.StatusInternalServerError, "failed to list projects")
		return
	}
	resp := make([]schema.ProjectResponse, 0, len(projects))
	for _, p := range projects {
		resp = append(resp, toProjectResponse(p))
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleCreateProject(w http.ResponseWriter, r *http.Request) {
	var req schema.CreateProjectRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBodyBytes)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if req.Name == "" && req.ID == "" {
		writeError(w, http.StatusBadRequest, "name or id is required")
		return
	}

	project, err := s.manager.CreateProject(r.Context(), req.ID, req.Name, req.Description)
	if err != nil {
		switch {
		case errors.Is(err, k8s.ErrProjectExists):
			writeError(w, http.StatusConflict, err.Error())
		default:
			slog.Error("create project failed", "name", req.Name, "error", err)
			writeError(w, http.StatusInternalServerError, "failed to create project")
		}
		return
	}
	writeJSON(w, http.StatusCreated, toProjectResponse(*project))
}

func (s *Server) handleGetProject(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	project, err := s.manager.GetProject(r.Context(), id)
	if err != nil {
		slog.Error("get project failed", "id", id, "error", err)
		writeError(w, http.StatusInternalServerError, "failed to get project")
		return
	}
	if project == nil {
		writeError(w, http.StatusNotFound, "project not found")
		return
	}
	writeJSON(w, http.StatusOK, toProjectResponse(*project))
}

func (s *Server) handleDeleteProject(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	force := r.URL.Query().Get("force") == "true"

	if err := s.manager.DeleteProject(r.Context(), id, force); err != nil {
		switch {
		case errors.Is(err, k8s.ErrProjectNotFound):
			writeError(w, http.StatusNotFound, err.Error())
		case errors.Is(err, k8s.ErrProjectInUse):
			writeError(w, http.StatusConflict, err.Error())
		default:
			slog.Error("delete project failed", "id", id, "error", err)
			writeError(w, http.StatusInternalServerError, "failed to delete project")
		}
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"success": true})
}

func toResponse(ws k8s.WorkspaceState) schema.WorkspaceResponse {
	return schema.WorkspaceResponse{
		ID:            ws.ID,
		Name:          ws.Name,
		ProjectID:     ws.ProjectID,
		Status:        ws.Status,
		URL:           ws.URL,
		FailureReason: ws.FailureReason,
		CreatedAt:     ws.CreatedAt,
	}
}

func toProjectResponse(p k8s.ProjectState) schema.ProjectResponse {
	return schema.ProjectResponse{
		ID:          p.ID,
		Name:        p.Name,
		Description: p.Description,
		CreatedAt:   p.CreatedAt,
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		slog.Error("failed to encode JSON response", "error", err)
	}
}

func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]string{"error": message})
}

// authMiddleware enforces a static bearer token when OPENKUBE_API_TOKEN is
// configured. With an empty token the API stays open (default, safe rollout).
// /health is always public so kube probes keep working.
//
// When WorkspaceTokenMode is "scoped", per-workspace tokens (wst_* format,
// derived by the controller itself) are additionally accepted — but only for
// read/pair/delete on their own workspace. Everything else stays
// master-token-only.
func (s *Server) authMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			next.ServeHTTP(w, r)
			return
		}
		// Master token unset: unauthenticated unless scoped-only mode is on.
		if s.cfg.APIToken == "" && s.cfg.WorkspaceTokenMode != "scoped" {
			next.ServeHTTP(w, r)
			return
		}
		const prefix = "Bearer "
		got := r.Header.Get("Authorization")
		if !strings.HasPrefix(got, prefix) {
			writeError(w, http.StatusUnauthorized, "missing bearer token")
			return
		}
		provided := strings.TrimPrefix(got, prefix)

		if s.cfg.APIToken != "" && subtle.ConstantTimeCompare([]byte(provided), []byte(s.cfg.APIToken)) == 1 {
			next.ServeHTTP(w, r)
			return
		}

		if s.cfg.WorkspaceTokenMode == "scoped" {
			ws, ok := podspec.VerifyScopedWorkspaceToken(s.cfg.ServerPassword, provided)
			if ok && scopedTokenAllowed(r.Method, r.URL.Path, ws) {
				next.ServeHTTP(w, r)
				return
			}
			if ok {
				slog.Warn("scoped token out of scope", "path", r.URL.Path, "remote", r.RemoteAddr)
				writeError(w, http.StatusForbidden, "scoped token may only manage its own workspace")
				return
			}
		}
		slog.Warn("unauthorized request", "path", r.URL.Path, "remote", r.RemoteAddr)
		writeError(w, http.StatusUnauthorized, "invalid token")
	})
}

// scopedTokenAllowed reports whether a per-workspace token may perform this
// request. Workspace tokens may read, pair, and delete their own workspace
// only — creating workspaces, listing others, or touching projects requires
// the master token.
func scopedTokenAllowed(method, path, workspace string) bool {
	const prefix = "/workspaces/"
	if workspace == "" || !strings.HasPrefix(path, prefix) {
		return false
	}
	rest := strings.TrimPrefix(path, prefix)
	id, suffix, hasSuffix := strings.Cut(rest, "/")
	if podspec.SanitizeWorkspaceName(id) != workspace {
		return false
	}
	if hasSuffix {
		// The only sub-resource a workspace may reach is its own pairing
		// link (the in-pod UI mints connect links through it).
		if suffix != "pair" || method != http.MethodGet {
			return false
		}
		return true
	}
	switch method {
	case http.MethodGet, http.MethodDelete:
		return true
	}
	return false
}

func corsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, DELETE, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization")
		if r.Method == "OPTIONS" {
			w.WriteHeader(http.StatusOK)
			return
		}
		next.ServeHTTP(w, r)
	})
}
