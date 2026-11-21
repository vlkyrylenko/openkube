package api

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/vlkyrylenko/openkube/internal/k8s"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestAuthMiddleware(t *testing.T) {
	ok := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	authOn := (&Server{cfg: k8s.Config{APIToken: "s3cret"}}).authMiddleware(ok)
	authOff := (&Server{cfg: k8s.Config{}}).authMiddleware(ok)

	req := func(path, header string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, path, nil)
		if header != "" {
			r.Header.Set("Authorization", header)
		}
		rec := httptest.NewRecorder()
		authOn.ServeHTTP(rec, r)
		return rec
	}

	if rec := req("/workspaces", ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("missing token: want 401, got %d", rec.Code)
	}
	if rec := req("/workspaces", "Bearer wrong-token"); rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong token: want 401, got %d", rec.Code)
	}
	if rec := req("/workspaces", "s3cret"); rec.Code != http.StatusUnauthorized {
		t.Fatalf("non-bearer scheme: want 401, got %d", rec.Code)
	}
	if rec := req("/workspaces", "Bearer s3cret"); rec.Code != http.StatusOK {
		t.Fatalf("valid token: want 200, got %d", rec.Code)
	}
	// /health must stay reachable for probes even with auth enabled.
	if rec := req("/health", ""); rec.Code != http.StatusOK {
		t.Fatalf("health without token: want 200, got %d", rec.Code)
	}

	// Unconfigured token: everything passes through (default rollout state).
	r := httptest.NewRequest(http.MethodGet, "/workspaces", nil)
	rec := httptest.NewRecorder()
	authOff.ServeHTTP(rec, r)
	if rec.Code != http.StatusOK {
		t.Fatalf("auth disabled: want 200, got %d", rec.Code)
	}
}

func TestPairWorkspaceNotFound(t *testing.T) {
	s := runtime.NewScheme()
	if err := corev1.AddToScheme(s); err != nil {
		t.Fatalf("register corev1: %v", err)
	}
	c := fake.NewClientBuilder().WithScheme(s).Build()
	m := k8s.NewManager(c, k8s.Config{Namespace: "ns", WorkspaceHost: "ws.test"})
	srv := NewServer(m, k8s.Config{Namespace: "ns", WorkspaceHost: "ws.test"}, "127.0.0.1:0")

	r := httptest.NewRequest(http.MethodGet, "/workspaces/ghost/pair", nil)
	rec := httptest.NewRecorder()
	srv.Handler.ServeHTTP(rec, r)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("pair unknown workspace: want 404, got %d", rec.Code)
	}
}
