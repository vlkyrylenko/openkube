package k8s

import (
	"context"
	stderrors "errors"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

func testScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	if err := corev1.AddToScheme(s); err != nil {
		t.Fatalf("register corev1: %v", err)
	}
	if err := gatewayv1.AddToScheme(s); err != nil {
		t.Fatalf("register gateway-api: %v", err)
	}
	return s
}

func testManager(t *testing.T) *Manager {
	t.Helper()
	c := fake.NewClientBuilder().WithScheme(testScheme(t)).Build()
	return NewManager(c, Config{Namespace: "opencode-workspaces", WorkspaceHost: "ws.test"})
}

func TestProjectLifecycle(t *testing.T) {
	ctx := context.Background()
	m := testManager(t)

	// Create
	p, err := m.CreateProject(ctx, "homelab", "Homelab", "infra repos")
	if err != nil {
		t.Fatalf("create project: %v", err)
	}
	if p.ID != "homelab" || p.Name != "Homelab" || p.Description != "infra repos" {
		t.Fatalf("unexpected project state: %+v", p)
	}

	// Duplicate is rejected with the sentinel error.
	if _, err := m.CreateProject(ctx, "homelab", "Other", ""); !stderrors.Is(err, ErrProjectExists) {
		t.Fatalf("expected ErrProjectExists, got %v", err)
	}

	// ID derived from name when omitted.
	derived, err := m.CreateProject(ctx, "", "Terraform Cloud", "")
	if err != nil {
		t.Fatalf("create derived project: %v", err)
	}
	if derived.ID != "terraform-cloud" {
		t.Fatalf("expected derived id terraform-cloud, got %q", derived.ID)
	}

	// List + Get
	projects, err := m.ListProjects(ctx)
	if err != nil {
		t.Fatalf("list projects: %v", err)
	}
	if len(projects) != 2 {
		t.Fatalf("expected 2 projects, got %d", len(projects))
	}
	got, err := m.GetProject(ctx, "homelab")
	if err != nil {
		t.Fatalf("get project: %v", err)
	}
	if got == nil || got.Name != "Homelab" {
		t.Fatalf("unexpected get result: %+v", got)
	}
	missing, err := m.GetProject(ctx, "nope")
	if err != nil || missing != nil {
		t.Fatalf("expected (nil, nil) for missing project, got (%+v, %v)", missing, err)
	}

	// Delete refuses while a workspace references the project.
	if err := m.CreateWorkspace(ctx, &CreateWorkspaceInput{
		ID:        "ws-1",
		Name:      "Ws One",
		ProjectID: "homelab",
	}); err != nil {
		t.Fatalf("create workspace: %v", err)
	}
	if err := m.DeleteProject(ctx, "homelab", false); !stderrors.Is(err, ErrProjectInUse) {
		t.Fatalf("expected ErrProjectInUse, got %v", err)
	}
	if err := m.DeleteProject(ctx, "homelab", true); err != nil {
		t.Fatalf("forced delete: %v", err)
	}
	if err := m.DeleteProject(ctx, "homelab", true); !stderrors.Is(err, ErrProjectNotFound) {
		t.Fatalf("expected ErrProjectNotFound, got %v", err)
	}
}

func TestWorkspacePluginInjection(t *testing.T) {
	ctx := context.Background()

	// With spec + URL configured, the opencode container must receive both
	// env vars so the plugin (and project tools) load in the pod for all
	// clients: TUI, Web UI, IDE.
	c := fake.NewClientBuilder().WithScheme(testScheme(t)).Build()
	m := NewManager(c, Config{
		Namespace:           "opencode-workspaces",
		WorkspaceHost:       "ws.test",
		WorkspacePluginSpec: "opencode-k8s-workspaces@0.2.0",
		ControllerAPIURL:    "http://opencode-k8s-controller.opencode.svc:3000",
	})
	if err := m.CreateWorkspace(ctx, &CreateWorkspaceInput{ID: "ws-inj", Name: "Inj", ProjectID: "p"}); err != nil {
		t.Fatalf("create workspace: %v", err)
	}

	pod := &corev1.Pod{}
	if err := c.Get(ctx, types.NamespacedName{Name: "ws-inj", Namespace: "opencode-workspaces"}, pod); err != nil {
		t.Fatalf("get pod: %v", err)
	}
	envs := map[string]string{}
	for _, ctr := range pod.Spec.Containers {
		if ctr.Name != "opencode" {
			continue
		}
		for _, e := range ctr.Env {
			envs[e.Name] = e.Value
		}
	}
	if envs["OPENKUBE_HOST"] != "http://opencode-k8s-controller.opencode.svc:3000" {
		t.Fatalf("OPENKUBE_HOST not injected: %v", envs)
	}
	if envs["OPENCODE_CONFIG_CONTENT"] != `{"plugin":["opencode-k8s-workspaces@0.2.0"]}` {
		t.Fatalf("OPENCODE_CONFIG_CONTENT not injected correctly: %q", envs["OPENCODE_CONFIG_CONTENT"])
	}

	// Without configuration, neither env var may appear.
	m2 := testManager(t)
	if err := m2.CreateWorkspace(ctx, &CreateWorkspaceInput{ID: "ws-plain", Name: "Plain"}); err != nil {
		t.Fatalf("create plain workspace: %v", err)
	}
	pod2 := &corev1.Pod{}
	if err := m2.client.Get(ctx, types.NamespacedName{Name: "ws-plain", Namespace: "opencode-workspaces"}, pod2); err != nil {
		t.Fatalf("get plain pod: %v", err)
	}
	for _, ctr := range pod2.Spec.Containers {
		for _, e := range ctr.Env {
			if e.Name == "OPENKUBE_HOST" || e.Name == "OPENCODE_CONFIG_CONTENT" {
				t.Fatalf("plugin env %q leaked into unconfigured workspace", e.Name)
			}
		}
	}
}

func TestWorkspaceProjectRoundTrip(t *testing.T) {
	ctx := context.Background()
	m := testManager(t)

	// A projectID that is not a valid label value must still round-trip
	// (raw value lives in the annotation, sanitized copy in the label).
	if err := m.CreateWorkspace(ctx, &CreateWorkspaceInput{
		ID:        "tf-test",
		Name:      "Terraform / AWS old",
		ProjectID: "My Project/1",
	}); err != nil {
		t.Fatalf("create workspace: %v", err)
	}

	ws, err := m.GetWorkspace(ctx, "tf-test")
	if err != nil {
		t.Fatalf("get workspace: %v", err)
	}
	if ws == nil {
		t.Fatal("expected workspace, got nil")
	}
	if ws.ProjectID != "My Project/1" {
		t.Fatalf("expected raw projectID round-trip, got %q", ws.ProjectID)
	}
	if ws.Name != "Terraform / AWS old" {
		t.Fatalf("expected raw name round-trip, got %q", ws.Name)
	}

	list, err := m.ListWorkspaces(ctx)
	if err != nil {
		t.Fatalf("list workspaces: %v", err)
	}
	if len(list) != 1 || list[0].ProjectID != "My Project/1" {
		t.Fatalf("unexpected list result: %+v", list)
	}
}
