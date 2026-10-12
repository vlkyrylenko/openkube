package api

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/vlkyrylenko/openkube/internal/k8s"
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

	r.Get("/health", s.handleHealth)
	r.Route("/workspaces", func(r chi.Router) {
		r.Get("/", s.handleListWorkspaces)
		r.Post("/", s.handleCreateWorkspace)
		r.Get("/{id}", s.handleGetWorkspace)
		r.Delete("/{id}", s.handleDeleteWorkspace)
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
	resp := make([]schema.WorkspaceResponse, 0, len(workspaces))
	for _, ws := range workspaces {
		resp = append(resp, toResponse(ws))
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleCreateWorkspace(w http.ResponseWriter, r *http.Request) {
	var req schema.CreateWorkspaceRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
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
	if req.Resources != nil {
		input.Resources = &k8s.ResourceInput{
			CPU:    req.Resources.CPU,
			Memory: req.Resources.Memory,
		}
	}

	if err := s.manager.CreateWorkspace(r.Context(), input); err != nil {
		slog.Error("create workspace failed", "id", req.ID, "error", err)
		writeError(w, http.StatusInternalServerError, "failed to create workspace")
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

func (s *Server) handleDeleteWorkspace(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if err := s.manager.DeleteWorkspace(r.Context(), id); err != nil {
		slog.Error("delete workspace failed", "id", id, "error", err)
		writeError(w, http.StatusInternalServerError, "failed to delete workspace")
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

func corsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, DELETE, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type")
		if r.Method == "OPTIONS" {
			w.WriteHeader(http.StatusOK)
			return
		}
		next.ServeHTTP(w, r)
	})
}
