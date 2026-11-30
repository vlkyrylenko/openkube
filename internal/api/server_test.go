package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/vlkyrylenko/openkube/internal/k8s"
	"github.com/vlkyrylenko/openkube/internal/podspec"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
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

func TestCreateWorkspaceValidationStatusCodes(t *testing.T) {
	s := runtime.NewScheme()
	if err := corev1.AddToScheme(s); err != nil {
		t.Fatalf("scheme: %v", err)
	}
	if err := gatewayv1.Install(s); err != nil {
		t.Fatalf("gateway scheme: %v", err)
	}
	c := fake.NewClientBuilder().WithScheme(s).Build()
	mgr := k8s.NewManager(c, k8s.Config{Namespace: "opencode-workspaces", WorkspaceHost: "ws.test"})
	srv := NewServer(mgr, k8s.Config{}, ":0")

	post := func(body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "/workspaces", strings.NewReader(body))
		rec := httptest.NewRecorder()
		srv.Handler.ServeHTTP(rec, r)
		return rec
	}

	if rec := post(`{"id":"w1","name":"W","projectID":"p","gitUrl":"ftp://x/y"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid gitUrl: want 400, got %d", rec.Code)
	}
	if rec := post(`{"id":"w1","name":"W","projectID":"p","env":{"nope dash":"v"}}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid env name: want 400, got %d", rec.Code)
	}
	if rec := post(`{"id":"w1","name":"W","projectID":"p"}`); rec.Code != http.StatusCreated {
		t.Fatalf("valid create: want 201, got %d", rec.Code)
	}

	// Oversized bodies are rejected before they reach the decoder.
	big := make([]byte, maxBodyBytes+1)
	big[0] = '{'
	if rec := post(string(big)); rec.Code != http.StatusBadRequest {
		t.Fatalf("oversized body: want 400, got %d", rec.Code)
	}
}

func TestScopedWorkspaceTokenMiddleware(t *testing.T) {
	const (
		master   = "master-secret"
		password = "server-password"
	)
	ok := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })
	srvCfg := k8s.Config{APIToken: master, ServerPassword: password, WorkspaceTokenMode: "scoped"}
	mw := (&Server{cfg: srvCfg}).authMiddleware(ok)

	req := func(method, path, token string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, nil)
		if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		rec := httptest.NewRecorder()
		mw.ServeHTTP(rec, r)
		return rec
	}

	own := podspec.ScopedWorkspaceToken(password, "ws-a")
	// Allowed: own workspace read / pair / delete.
	for _, tc := range []struct{ m, p string }{
		{http.MethodGet, "/workspaces/ws-a"},
		{http.MethodGet, "/workspaces/ws-a/pair"},
		{http.MethodDelete, "/workspaces/ws-a"},
	} {
		if rec := req(tc.m, tc.p, own); rec.Code != http.StatusOK {
			t.Fatalf("scoped %s %s: want 200, got %d", tc.m, tc.p, rec.Code)
		}
	}
	// Forbidden: create, list, other workspaces, projects.
	for _, tc := range []struct{ m, p string }{
		{http.MethodPost, "/workspaces"},
		{http.MethodGet, "/workspaces"},
		{http.MethodGet, "/workspaces/ws-b"},
		{http.MethodDelete, "/workspaces/ws-b"},
		{http.MethodGet, "/projects"},
		{http.MethodPost, "/projects"},
	} {
		if rec := req(tc.m, tc.p, own); rec.Code != http.StatusForbidden {
			t.Fatalf("scoped %s %s: want 403, got %d", tc.m, tc.p, rec.Code)
		}
	}
	// Garbage tokens stay 401, master token keeps full access.
	if rec := req(http.MethodGet, "/workspaces/ws-a", "nope"); rec.Code != http.StatusUnauthorized {
		t.Fatalf("garbage token: want 401, got %d", rec.Code)
	}
	if rec := req(http.MethodPost, "/workspaces", master); rec.Code != http.StatusOK {
		t.Fatalf("master token: want 200, got %d", rec.Code)
	}
	// The scoped token must not double as a server password-derived value.
	if rec := req(http.MethodGet, "/workspaces/ws-a", podspec.WorkspaceServerPassword(password, "ws-a")); rec.Code != http.StatusUnauthorized {
		t.Fatalf("server password must not verify as an API token: got %d", rec.Code)
	}

	// Scoped-only mode (no master token): scoped tokens still work, requests
	// without a bearer are rejected.
	masterless := (&Server{cfg: k8s.Config{ServerPassword: password, WorkspaceTokenMode: "scoped"}}).authMiddleware(ok)
	r := httptest.NewRequest(http.MethodGet, "/workspaces/ws-a", nil)
	rec := httptest.NewRecorder()
	masterless.ServeHTTP(rec, r)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("masterless no-token: want 401, got %d", rec.Code)
	}
	r = httptest.NewRequest(http.MethodGet, "/workspaces/ws-a", nil)
	r.Header.Set("Authorization", "Bearer "+own)
	rec = httptest.NewRecorder()
	masterless.ServeHTTP(rec, r)
	if rec.Code != http.StatusOK {
		t.Fatalf("masterless scoped token: want 200, got %d", rec.Code)
	}
}
