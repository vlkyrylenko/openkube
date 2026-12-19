package k8s

import (
	"context"
	"encoding/base64"
	stderrors "errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/vlkyrylenko/openkube/internal/podspec"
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
	if err := gatewayv1.Install(s); err != nil {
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

	// With CONTROLLER_API_URL configured, the ConfigMap must contain the
	// embedded plugin files, and pods must reference it.
	c := fake.NewClientBuilder().WithScheme(testScheme(t)).Build()
	m := NewManager(c, Config{
		Namespace:        "opencode-workspaces",
		WorkspaceHost:    "ws.test",
		ControllerAPIURL: "http://opencode-k8s-controller.example.svc:3000",
	})
	if err := m.EnsurePluginConfigMap(ctx); err != nil {
		t.Fatalf("ensure plugin configmap: %v", err)
	}

	cm := &corev1.ConfigMap{}
	if err := c.Get(ctx, types.NamespacedName{Name: pluginConfigMapName, Namespace: "opencode-workspaces"}, cm); err != nil {
		t.Fatalf("get plugin configmap: %v", err)
	}
	for _, key := range []string{"index.ts", "review-loop.js"} {
		if cm.Data[key] == "" {
			t.Fatalf("plugin configmap missing embedded file %q", key)
		}
	}

	if err := m.CreateWorkspace(ctx, &CreateWorkspaceInput{ID: "ws-inj", Name: "Inj", ProjectID: "p"}); err != nil {
		t.Fatalf("create workspace: %v", err)
	}
	pod := &corev1.Pod{}
	if err := c.Get(ctx, types.NamespacedName{Name: "ws-inj", Namespace: "opencode-workspaces"}, pod); err != nil {
		t.Fatalf("get pod: %v", err)
	}

	var host string
	for _, ctr := range pod.Spec.Containers {
		if ctr.Name != "opencode" {
			continue
		}
		for _, e := range ctr.Env {
			if e.Name == "OPENKUBE_HOST" {
				host = e.Value
			}
			if e.Name == "OPENCODE_CONFIG_CONTENT" {
				t.Fatal("npm-based OPENCODE_CONFIG_CONTENT injection must be gone")
			}
		}
	}
	if host != "http://opencode-k8s-controller.example.svc:3000" {
		t.Fatalf("OPENKUBE_HOST not injected: %q", host)
	}

	// Plugin seeding now lives inside the merged workspace-preflight init
	// container (one spawn instead of four, restore/clone run in parallel).
	seeded := false
	for _, ic := range pod.Spec.InitContainers {
		if ic.Name == "workspace-preflight" &&
			strings.Contains(ic.Args[0], "/seed/index.ts") &&
			strings.Contains(ic.Args[0], "/seed/review-loop.js") {
			seeded = true
		}
	}
	if !seeded {
		t.Fatalf("plugin seed missing from preflight container: %v", pod.Spec.InitContainers)
	}
	if len(pod.Spec.InitContainers) != 1 {
		t.Fatalf("expected exactly one merged init container, got %v", pod.Spec.InitContainers)
	}
	vol := false
	for _, v := range pod.Spec.Volumes {
		if v.Name == "openkube-plugin" && v.ConfigMap != nil && v.ConfigMap.Name == pluginConfigMapName {
			vol = true
		}
	}
	if !vol {
		t.Fatal("plugin ConfigMap volume missing")
	}

	// Without configuration: no env, no seed container, no volume.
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
			if e.Name == "OPENKUBE_HOST" {
				t.Fatal("OPENKUBE_HOST leaked into unconfigured workspace")
			}
		}
	}
	if len(pod2.Spec.InitContainers) != 1 {
		t.Fatalf("expected exactly one preflight container, got %v", pod2.Spec.InitContainers)
	}
	for _, ic := range pod2.Spec.InitContainers {
		if strings.Contains(ic.Args[0], "/seed/") {
			t.Fatal("plugin seed leaked into unconfigured workspace")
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

func TestProviderSecretIsOptional(t *testing.T) {
	ctx := context.Background()

	c := fake.NewClientBuilder().WithScheme(testScheme(t)).Build()
	m := NewManager(c, Config{
		Namespace:          "opencode-workspaces",
		WorkspaceHost:      "ws.test",
		ProviderSecretName: "opencode-secrets",
	})
	if err := m.CreateWorkspace(ctx, &CreateWorkspaceInput{ID: "ws-sec", Name: "Sec"}); err != nil {
		t.Fatalf("create workspace: %v", err)
	}

	pod := &corev1.Pod{}
	if err := c.Get(ctx, types.NamespacedName{Name: "ws-sec", Namespace: "opencode-workspaces"}, pod); err != nil {
		t.Fatalf("get pod: %v", err)
	}
	for _, ctr := range pod.Spec.Containers {
		if ctr.Name != "opencode" {
			continue
		}
		found := map[string]bool{}
		for _, e := range ctr.Env {
			switch e.Name {
			case "OPENCODE_PROVIDER_SECRET", "OPENCODE_API_KEY", "COMMANDCODE_API_KEY":
				ref := e.ValueFrom.SecretKeyRef
				if ref.Optional == nil || !*ref.Optional {
					t.Fatalf("%s secretKeyRef must be optional so a missing secret cannot block pod startup", e.Name)
				}
				if ref.Name != "opencode-secrets" {
					t.Fatalf("%s must reference the provider secret, got %q", e.Name, ref.Name)
				}
				found[e.Name] = true
			}
		}
		for _, name := range []string{"OPENCODE_PROVIDER_SECRET", "OPENCODE_API_KEY", "COMMANDCODE_API_KEY"} {
			if !found[name] {
				t.Fatalf("%s env not found", name)
			}
		}
		return
	}
	t.Fatal("opencode container not found")
}

func TestProviderSecretEnvKeys(t *testing.T) {
	ctx := context.Background()

	c := fake.NewClientBuilder().WithScheme(testScheme(t)).Build()
	m := NewManager(c, Config{
		Namespace:             "opencode-workspaces",
		WorkspaceHost:         "ws.test",
		ProviderSecretName:    "opencode-secrets",
		ProviderSecretEnvKeys: []string{"TF_TOKEN_app_terraform_io", "OPENCODE_API_KEY", "bad-name"},
	})
	err := m.CreateWorkspace(ctx, &CreateWorkspaceInput{ID: "ws-env", Name: "Env"})
	if err == nil {
		t.Fatal("expected invalid provider env key to fail workspace creation")
	}

	c = fake.NewClientBuilder().WithScheme(testScheme(t)).Build()
	m = NewManager(c, Config{
		Namespace:             "opencode-workspaces",
		WorkspaceHost:         "ws.test",
		ProviderSecretName:    "opencode-secrets",
		ProviderSecretEnvKeys: []string{"TF_TOKEN_app_terraform_io", "OPENCODE_API_KEY"},
	})
	if err := m.CreateWorkspace(ctx, &CreateWorkspaceInput{ID: "ws-env", Name: "Env"}); err != nil {
		t.Fatalf("create workspace: %v", err)
	}

	pod := &corev1.Pod{}
	if err := c.Get(ctx, types.NamespacedName{Name: "ws-env", Namespace: "opencode-workspaces"}, pod); err != nil {
		t.Fatalf("get pod: %v", err)
	}
	counts := map[string]int{}
	for _, ctr := range pod.Spec.Containers {
		if ctr.Name != "opencode" {
			continue
		}
		for _, e := range ctr.Env {
			if e.Name == "TF_TOKEN_app_terraform_io" {
				ref := e.ValueFrom.SecretKeyRef
				if ref == nil || ref.Optional == nil || !*ref.Optional {
					t.Fatalf("TF_TOKEN_app_terraform_io secretKeyRef must be optional, got %+v", ref)
				}
				if ref.Name != "opencode-secrets" || ref.Key != "TF_TOKEN_app_terraform_io" {
					t.Fatalf("unexpected ref for TF_TOKEN_app_terraform_io: %+v", ref)
				}
			}
			counts[e.Name]++
		}
	}
	if counts["TF_TOKEN_app_terraform_io"] != 1 {
		t.Fatalf("TF_TOKEN_app_terraform_io env missing or duplicated: %d", counts["TF_TOKEN_app_terraform_io"])
	}
	if counts["OPENCODE_API_KEY"] != 1 {
		t.Fatalf("configured provider env key must not duplicate the built-in env var: %d", counts["OPENCODE_API_KEY"])
	}
}

func TestWorkspaceConfigSeeding(t *testing.T) {
	ctx := context.Background()

	// PrimaryProvider commandcode: the ConfigMap carries the embedded config
	// and fresh workspace pods mount it for the preflight seed.
	c := fake.NewClientBuilder().WithScheme(testScheme(t)).Build()
	m := NewManager(c, Config{
		Namespace:       "opencode-workspaces",
		WorkspaceHost:   "ws.test",
		PrimaryProvider: "commandcode",
	})
	if err := m.EnsureWorkspaceConfigMap(ctx); err != nil {
		t.Fatalf("ensure workspace config configmap: %v", err)
	}

	cm := &corev1.ConfigMap{}
	if err := c.Get(ctx, types.NamespacedName{Name: workspaceConfigMapName, Namespace: "opencode-workspaces"}, cm); err != nil {
		t.Fatalf("get workspace config configmap: %v", err)
	}
	if cm.Data["opencode.jsonc"] == "" {
		t.Fatal("workspace config configmap missing embedded opencode.jsonc")
	}

	if err := m.CreateWorkspace(ctx, &CreateWorkspaceInput{ID: "ws-cfg", Name: "Cfg", ProjectID: "p"}); err != nil {
		t.Fatalf("create workspace: %v", err)
	}
	pod := &corev1.Pod{}
	if err := c.Get(ctx, types.NamespacedName{Name: "ws-cfg", Namespace: "opencode-workspaces"}, pod); err != nil {
		t.Fatalf("get pod: %v", err)
	}
	var volFound, mountFound bool
	for _, v := range pod.Spec.Volumes {
		if v.Name == "openkube-config" && v.ConfigMap != nil && v.ConfigMap.Name == workspaceConfigMapName {
			volFound = true
		}
	}
	for _, m2 := range pod.Spec.InitContainers[0].VolumeMounts {
		if m2.Name == "openkube-config" && m2.MountPath == "/seed-config" {
			mountFound = true
		}
	}
	if !volFound || !mountFound {
		t.Fatalf("config volume/mount missing (vol=%v mount=%v)", volFound, mountFound)
	}

	// Ensure is idempotent and updates in place.
	if err := m.EnsureWorkspaceConfigMap(ctx); err != nil {
		t.Fatalf("re-ensure workspace config configmap: %v", err)
	}

	// Unset PrimaryProvider: no ConfigMap, no pod wiring.
	c2 := fake.NewClientBuilder().WithScheme(testScheme(t)).Build()
	m2 := NewManager(c2, Config{Namespace: "opencode-workspaces", WorkspaceHost: "ws.test"})
	if err := m2.EnsureWorkspaceConfigMap(ctx); err != nil {
		t.Fatalf("ensure without primary provider: %v", err)
	}
	if err := c2.Get(ctx, types.NamespacedName{Name: workspaceConfigMapName, Namespace: "opencode-workspaces"}, &corev1.ConfigMap{}); err == nil {
		t.Fatal("workspace config configmap must not exist without a primary provider")
	}
	if err := m2.CreateWorkspace(ctx, &CreateWorkspaceInput{ID: "ws-plain", Name: "Plain", ProjectID: "p"}); err != nil {
		t.Fatalf("create workspace: %v", err)
	}
	plain := &corev1.Pod{}
	if err := c2.Get(ctx, types.NamespacedName{Name: "ws-plain", Namespace: "opencode-workspaces"}, plain); err != nil {
		t.Fatalf("get plain pod: %v", err)
	}
	for _, v := range plain.Spec.Volumes {
		if v.Name == "openkube-config" {
			t.Fatal("openkube-config volume leaked without a primary provider")
		}
	}
}

func TestWorkspaceAPITokenSeeding(t *testing.T) {
	ctx := context.Background()

	// Preferred path: token referenced via secret, never plaintext in spec.
	c := fake.NewClientBuilder().WithScheme(testScheme(t)).Build()
	m := NewManager(c, Config{
		Namespace:          "opencode-workspaces",
		WorkspaceHost:      "ws.test",
		ControllerAPIURL:   "http://controller.example.svc:3000",
		APIToken:           "plaintext-leak-if-used",
		APITokenSecretName: "openkube-api-token",
	})
	if err := m.CreateWorkspace(ctx, &CreateWorkspaceInput{ID: "ws-tok", Name: "Tok"}); err != nil {
		t.Fatalf("create workspace: %v", err)
	}
	pod := &corev1.Pod{}
	if err := c.Get(ctx, types.NamespacedName{Name: "ws-tok", Namespace: "opencode-workspaces"}, pod); err != nil {
		t.Fatalf("get pod: %v", err)
	}
	tokFound := false
	for _, ctr := range pod.Spec.Containers {
		if ctr.Name != "opencode" {
			continue
		}
		for _, e := range ctr.Env {
			if e.Name != "OPENKUBE_API_TOKEN" {
				continue
			}
			tokFound = true
			if e.Value != "" {
				t.Fatal("plaintext token leaked into pod spec while secret ref configured")
			}
			ref := e.ValueFrom.SecretKeyRef
			// Optional must stay nil/false: a missing secret has to block pod
			// start (CreateContainerConfigError), not boot a credential-less pod.
			if ref == nil || ref.Name != "openkube-api-token" || ref.Key != "token" || (ref.Optional != nil && *ref.Optional) {
				t.Fatalf("unexpected token source: %+v", e.ValueFrom)
			}
		}
	}
	if !tokFound {
		t.Fatal("OPENKUBE_API_TOKEN env not set on workspace container")
	}

	// Fallback path: no secret name -> plain value so dev setups work.
	m2 := NewManager(fake.NewClientBuilder().WithScheme(testScheme(t)).Build(), Config{
		Namespace:        "opencode-workspaces",
		WorkspaceHost:    "ws.test",
		ControllerAPIURL: "http://controller.example.svc:3000",
		APIToken:         "dev-token",
	})
	if err := m2.CreateWorkspace(ctx, &CreateWorkspaceInput{ID: "ws-plain-tok", Name: "PT"}); err != nil {
		t.Fatalf("create workspace: %v", err)
	}
	pod2 := &corev1.Pod{}
	if err := m2.client.Get(ctx, types.NamespacedName{Name: "ws-plain-tok", Namespace: "opencode-workspaces"}, pod2); err != nil {
		t.Fatalf("get pod: %v", err)
	}
	found := false
	for _, ctr := range pod2.Spec.Containers {
		for _, e := range ctr.Env {
			if e.Name == "OPENKUBE_API_TOKEN" && e.Value == "dev-token" {
				found = true
			}
		}
	}
	if !found {
		t.Fatal("plain token env not set when no secret name configured")
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestPodEnvCarriesDerivedServerPassword(t *testing.T) {
	ctx := context.Background()
	c := fake.NewClientBuilder().WithScheme(testScheme(t)).Build()
	m := NewManager(c, Config{
		Namespace:      "opencode-workspaces",
		WorkspaceHost:  "ws.test",
		Image:          "img",
		ServerPassword: "master",
	})
	if err := m.CreateWorkspace(ctx, &CreateWorkspaceInput{ID: "pw", Name: "PW", ProjectID: "p"}); err != nil {
		t.Fatalf("create: %v", err)
	}
	pod := &corev1.Pod{}
	if err := c.Get(ctx, types.NamespacedName{Name: "pw", Namespace: "opencode-workspaces"}, pod); err != nil {
		t.Fatalf("get pod: %v", err)
	}
	var got string
	for _, e := range pod.Spec.Containers[0].Env {
		if e.Name == "OPENCODE_PASSWORD" {
			got = e.Value
		}
	}
	if want := podspec.WorkspaceServerPassword("master", "pw"); got == "" || got != want {
		t.Fatalf("OPENCODE_PASSWORD env = %q, want derived %q", got, want)
	}
}

func TestPairLink(t *testing.T) {
	m := NewManager(nil, Config{Namespace: "ns", WorkspaceHost: "ws.example", ServerPassword: "master"})
	var sawURL, sawUser, sawPass string
	m.pairHTTP = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		sawURL = r.URL.String()
		sawUser, sawPass, _ = r.BasicAuth()
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{},
			Body:       io.NopCloser(strings.NewReader(`{"code":"abc123","expires_in":300}`)),
		}, nil
	})}
	link, exp, err := m.PairLink(context.Background(), "Alpha-1")
	if err != nil {
		t.Fatalf("pair: %v", err)
	}
	name := SanitizeName("Alpha-1")
	if want := "http://" + name + ".ns.svc:4096/api/pair"; sawURL != want {
		t.Fatalf("pair called %s, want %s", sawURL, want)
	}
	if sawUser != "opencode" || sawPass != podspec.WorkspaceServerPassword("master", name) {
		t.Fatalf("pair basic auth mismatch: user=%q pass=%q", sawUser, sawPass)
	}
	if want := "https://" + name + ".ws.example/auth/connect/abc123"; link != want || exp != 300 {
		t.Fatalf("pair link = %q/%d, want %q/300", link, exp, want)
	}

	off := NewManager(nil, Config{Namespace: "ns", WorkspaceHost: "ws.example"})
	if _, _, err := off.PairLink(context.Background(), "alpha"); !stderrors.Is(err, ErrPairDisabled) {
		t.Fatalf("expected ErrPairDisabled, got %v", err)
	}
}

func TestRouteCarriesAuthFilter(t *testing.T) {
	ctx := context.Background()
	c := fake.NewClientBuilder().WithScheme(testScheme(t)).Build()
	m := NewManager(c, Config{
		Namespace:      "opencode-workspaces",
		WorkspaceHost:  "ws.test",
		Image:          "img",
		ServerPassword: "master",
	})
	if err := m.CreateWorkspace(ctx, &CreateWorkspaceInput{ID: "filt", Name: "Filt", ProjectID: "p"}); err != nil {
		t.Fatalf("create: %v", err)
	}
	route := &gatewayv1.HTTPRoute{}
	if err := c.Get(ctx, types.NamespacedName{Name: "filt", Namespace: "opencode-workspaces"}, route); err != nil {
		t.Fatalf("get route: %v", err)
	}
	if len(route.Spec.Rules) != 1 || len(route.Spec.Rules[0].Filters) != 1 {
		t.Fatalf("expected one auth filter, got %+v", route.Spec.Rules)
	}
	f := route.Spec.Rules[0].Filters[0]
	if f.Type != gatewayv1.HTTPRouteFilterRequestHeaderModifier || f.RequestHeaderModifier == nil || len(f.RequestHeaderModifier.Set) != 1 {
		t.Fatalf("unexpected filter shape %+v", f)
	}
	h := f.RequestHeaderModifier.Set[0]
	if string(h.Name) != "Authorization" {
		t.Fatalf("header name %q", h.Name)
	}
	want, err := authHeaderFor("master", "filt")
	if err != nil {
		t.Fatalf("expectation: %v", err)
	}
	if h.Value != want {
		t.Fatalf("header value mismatch")
	}

	c2 := fake.NewClientBuilder().WithScheme(testScheme(t)).Build()
	m2 := NewManager(c2, Config{Namespace: "opencode-workspaces", WorkspaceHost: "ws.test", Image: "img"})
	if err := m2.CreateWorkspace(ctx, &CreateWorkspaceInput{ID: "bare", Name: "Bare", ProjectID: "p"}); err != nil {
		t.Fatalf("create bare: %v", err)
	}
	route2 := &gatewayv1.HTTPRoute{}
	if err := c2.Get(ctx, types.NamespacedName{Name: "bare", Namespace: "opencode-workspaces"}, route2); err != nil {
		t.Fatalf("get route2: %v", err)
	}
	if len(route2.Spec.Rules[0].Filters) != 0 {
		t.Fatalf("expected no filters without server password, got %+v", route2.Spec.Rules[0].Filters)
	}
}

func authHeaderFor(master, name string) (string, error) {
	b := base64.StdEncoding.EncodeToString([]byte("opencode:" + podspec.WorkspaceServerPassword(master, name)))
	return "Basic " + b, nil
}

func TestCreateWorkspaceValidations(t *testing.T) {
	ctx := context.Background()
	m := testManager(t)

	// gitUrl scheme restriction
	err := m.CreateWorkspace(ctx, &CreateWorkspaceInput{ID: "w1", Name: "W", ProjectID: "p", GitURL: "ftp://example.com/repo"})
	if !stderrors.Is(err, ErrInvalidInput) {
		t.Fatalf("ftp gitUrl: want ErrInvalidInput, got %v", err)
	}
	err = m.CreateWorkspace(ctx, &CreateWorkspaceInput{ID: "w1", Name: "W", ProjectID: "p", GitURL: "http://169.254.169.254/latest"})
	if err != nil {
		t.Fatalf("http gitUrl should pass scheme validation (network policy is the SSRF layer): %v", err)
	}

	// env name restriction
	err = m.CreateWorkspace(ctx, &CreateWorkspaceInput{ID: "w1", Name: "W", ProjectID: "p", Env: map[string]string{"bad-name": "v"}})
	if !stderrors.Is(err, ErrInvalidInput) {
		t.Fatalf("bad env name: want ErrInvalidInput, got %v", err)
	}

	// registry allowlist
	c := fake.NewClientBuilder().WithScheme(testScheme(t)).Build()
	mr := NewManager(c, Config{Namespace: "opencode-workspaces", WorkspaceHost: "ws.test", AllowedImageRegistries: []string{"ghcr.io/vlkyrylenko"}})
	err = mr.CreateWorkspace(ctx, &CreateWorkspaceInput{ID: "w2", Name: "W", ProjectID: "p", Image: "docker.io/library/alpine:3"})
	if !stderrors.Is(err, ErrInvalidInput) {
		t.Fatalf("foreign image: want ErrInvalidInput, got %v", err)
	}
	err = mr.CreateWorkspace(ctx, &CreateWorkspaceInput{ID: "w2", Name: "W", ProjectID: "p", Image: "ghcr.io/vlkyrylenko/openkube/opencode:latest"})
	if err != nil {
		t.Fatalf("allowed image rejected: %v", err)
	}
}

func TestReservedAnnotationsNotOverridable(t *testing.T) {
	ctx := context.Background()
	m := testManager(t)

	if err := m.CreateWorkspace(ctx, &CreateWorkspaceInput{
		ID: "ws-ann", Name: "W", ProjectID: "p",
		Annotations: map[string]string{
			"opencode.ai/expires-at": "2999-01-01T00:00:00Z", // TTL evasion
			"user.example.com/tag":   "ok",
		},
	}); err != nil {
		t.Fatalf("create: %v", err)
	}
	pod := &corev1.Pod{}
	if err := m.client.Get(ctx, types.NamespacedName{Name: "ws-ann", Namespace: "opencode-workspaces"}, pod); err != nil {
		t.Fatalf("get pod: %v", err)
	}
	if pod.Annotations["opencode.ai/expires-at"] == "2999-01-01T00:00:00Z" {
		t.Fatal("controller-managed opencode.ai/ annotations must not be overridable")
	}
	if pod.Annotations["user.example.com/tag"] != "ok" {
		t.Fatal("non-reserved annotation was dropped")
	}
}

func TestMaxWorkspacesCap(t *testing.T) {
	ctx := context.Background()
	c := fake.NewClientBuilder().WithScheme(testScheme(t)).Build()
	m := NewManager(c, Config{Namespace: "opencode-workspaces", WorkspaceHost: "ws.test", MaxWorkspaces: 1})

	if err := m.CreateWorkspace(ctx, &CreateWorkspaceInput{ID: "w-a", Name: "A", ProjectID: "p"}); err != nil {
		t.Fatalf("first create: %v", err)
	}
	err := m.CreateWorkspace(ctx, &CreateWorkspaceInput{ID: "w-b", Name: "B", ProjectID: "p"})
	if !stderrors.Is(err, ErrWorkspaceLimit) {
		t.Fatalf("second create: want ErrWorkspaceLimit, got %v", err)
	}
}

func TestScopedTokenInjection(t *testing.T) {
	ctx := context.Background()
	const (
		password = "server-password"
		master   = "master-secret"
	)
	c := fake.NewClientBuilder().WithScheme(testScheme(t)).Build()
	m := NewManager(c, Config{
		Namespace:          "opencode-workspaces",
		WorkspaceHost:      "ws.test",
		ControllerAPIURL:   "http://controller:3000",
		ServerPassword:     password,
		APIToken:           master,
		WorkspaceTokenMode: "scoped",
	})
	if err := m.CreateWorkspace(ctx, &CreateWorkspaceInput{ID: "ws-scope", Name: "S", ProjectID: "p"}); err != nil {
		t.Fatalf("create: %v", err)
	}
	pod := &corev1.Pod{}
	if err := c.Get(ctx, types.NamespacedName{Name: "ws-scope", Namespace: "opencode-workspaces"}, pod); err != nil {
		t.Fatalf("get pod: %v", err)
	}
	var got string
	for _, ev := range pod.Spec.Containers[0].Env {
		if ev.Name == "OPENKUBE_API_TOKEN" {
			got = ev.Value
		}
	}
	if want := podspec.ScopedWorkspaceToken(password, "ws-scope"); got != want {
		t.Fatalf("scoped token not injected: got %q want %q", got, want)
	}
	if got == master || got == podspec.WorkspaceServerPassword(password, "ws-scope") {
		t.Fatal("workspace pod must receive the scoped token, not the master token or server password")
	}
}
