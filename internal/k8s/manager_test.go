package k8s

import (
	"context"
	stderrors "errors"
	"strings"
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
		ControllerAPIURL: "http://opencode-k8s-controller.opencode.svc:3000",
	})
	if err := m.EnsurePluginConfigMap(ctx); err != nil {
		t.Fatalf("ensure plugin configmap: %v", err)
	}

	cm := &corev1.ConfigMap{}
	if err := c.Get(ctx, types.NamespacedName{Name: pluginConfigMapName, Namespace: "opencode-workspaces"}, cm); err != nil {
		t.Fatalf("get plugin configmap: %v", err)
	}
	for _, key := range []string{"index.ts", "types.ts", "package.json"} {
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
	if host != "http://opencode-k8s-controller.opencode.svc:3000" {
		t.Fatalf("OPENKUBE_HOST not injected: %q", host)
	}

	// Plugin seeding now lives inside the merged workspace-preflight init
	// container (one spawn instead of four, restore/clone run in parallel).
	seeded := false
	for _, ic := range pod.Spec.InitContainers {
		if ic.Name == "workspace-preflight" && strings.Contains(ic.Args[0], "/seed/index.ts") {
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

func TestWorkspacePreflightMergedAndParallel(t *testing.T) {
	ctx := context.Background()
	c := fake.NewClientBuilder().WithScheme(testScheme(t)).Build()
	m := NewManager(c, Config{
		Namespace:        "opencode-workspaces",
		WorkspaceHost:    "ws.test",
		ControllerAPIURL: "http://controller:3000",
		S3Bucket:         "bkt",
		S3SecretName:     "creds",
		S3Region:         "ca-central-1",
		GitDepth:         1,
	})
	if err := m.CreateWorkspace(ctx, &CreateWorkspaceInput{
		ID: "ws-perf", Name: "Perf", ProjectID: "p",
		GitURL: "https://github.com/acme/app", GitBranch: "main",
	}); err != nil {
		t.Fatalf("create workspace: %v", err)
	}
	pod := &corev1.Pod{}
	if err := c.Get(ctx, types.NamespacedName{Name: "ws-perf", Namespace: "opencode-workspaces"}, pod); err != nil {
		t.Fatalf("get pod: %v", err)
	}

	if len(pod.Spec.InitContainers) != 1 {
		t.Fatalf("want 1 merged init container, got %d: %v", len(pod.Spec.InitContainers), pod.Spec.InitContainers)
	}
	ic := pod.Spec.InitContainers[0]
	if ic.Name != "workspace-preflight" {
		t.Fatalf("unexpected init container %q", ic.Name)
	}
	// Merged preflight runs on the workspace image — no extra pulls.
	if ic.Image != "ghcr.io/anomalyco/opencode:latest" {
		t.Fatalf("preflight should use the workspace image, got %q", ic.Image)
	}
	script := ic.Args[0]

	// The two slow, independent steps run as parallel background jobs.
	for _, want := range []string{
		"& pid_restore=$!", "& pid_clone=$!",
		`wait "$pid_restore"`, `wait "$pid_clone"`,
	} {
		if !strings.Contains(script, want) {
			t.Fatalf("preflight script missing %q:\n%s", want, script)
		}
	}
	// Shallow single-branch clone, restore excludes preserved.
	if !strings.Contains(script, `git clone --branch "main" --single-branch --depth 1 "https://github.com/acme/app" .`) {
		t.Fatalf("missing shallow clone command:\n%s", script)
	}
	if !strings.Contains(script, "aws s3 sync s3://bkt/workspaces/ws-perf /data") ||
		!strings.Contains(script, `--exclude "worktrees/*"`) {
		t.Fatalf("missing restore command:\n%s", script)
	}
	// Workspace marker and plugin seed still run after the parallel jobs.
	if !strings.Contains(script, "mkdir -p /workspace/.git") || !strings.Contains(script, "/seed/index.ts") {
		t.Fatalf("missing marker/seed steps:\n%s", script)
	}

	// Fast readiness: 1s startup probe replaces the old 3s initialDelay gate.
	oc := pod.Spec.Containers[0]
	if oc.StartupProbe == nil || oc.StartupProbe.PeriodSeconds != 1 {
		t.Fatalf("missing 1s startup probe: %+v", oc.StartupProbe)
	}
	if oc.ReadinessProbe != nil && oc.ReadinessProbe.InitialDelaySeconds != 0 {
		t.Fatalf("readiness probe must not delay startup: %+v", oc.ReadinessProbe)
	}
}

func TestWorkspacePreflightImageAndDepthOverrides(t *testing.T) {
	ctx := context.Background()
	c := fake.NewClientBuilder().WithScheme(testScheme(t)).Build()
	m := NewManager(c, Config{
		Namespace:     "opencode-workspaces",
		WorkspaceHost: "ws.test",
		SetupImage:    "alpine/git:2.48.1",
		GitDepth:      0, // full history
	})
	if err := m.CreateWorkspace(ctx, &CreateWorkspaceInput{
		ID: "ws-full", Name: "Full", ProjectID: "p",
		GitURL: "https://github.com/acme/app",
	}); err != nil {
		t.Fatalf("create workspace: %v", err)
	}
	pod := &corev1.Pod{}
	if err := c.Get(ctx, types.NamespacedName{Name: "ws-full", Namespace: "opencode-workspaces"}, pod); err != nil {
		t.Fatalf("get pod: %v", err)
	}
	ic := pod.Spec.InitContainers[0]
	if ic.Image != "alpine/git:2.48.1" {
		t.Fatalf("WORKSPACE_SETUP_IMAGE override not applied: %q", ic.Image)
	}
	if strings.Contains(ic.Args[0], "--depth") {
		t.Fatalf("GitDepth=0 must clone full history:\n%s", ic.Args[0])
	}
	// S3 not configured: no aws references at all.
	if strings.Contains(ic.Args[0], "aws ") {
		t.Fatalf("aws restore leaked without S3 config:\n%s", ic.Args[0])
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
		for _, e := range ctr.Env {
			if e.Name != "OPENCODE_PROVIDER_SECRET" {
				continue
			}
			ref := e.ValueFrom.SecretKeyRef
			if ref.Optional == nil || !*ref.Optional {
				t.Fatal("provider secretKeyRef must be optional so a missing secret cannot block pod startup")
			}
			return
		}
	}
	t.Fatal("OPENCODE_PROVIDER_SECRET env not found")
}

func TestWorkspaceAPITokenSeeding(t *testing.T) {
	ctx := context.Background()

	// Preferred path: token referenced via secret, never plaintext in spec.
	c := fake.NewClientBuilder().WithScheme(testScheme(t)).Build()
	m := NewManager(c, Config{
		Namespace:          "opencode-workspaces",
		WorkspaceHost:      "ws.test",
		ControllerAPIURL:   "http://controller.opencode.svc:3000",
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
		ControllerAPIURL: "http://controller.opencode.svc:3000",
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

func TestBackupSidecarIsStandaloneApp(t *testing.T) {
	ctx := context.Background()
	newPod := func(t *testing.T, cfg Config) *corev1.Pod {
		t.Helper()
		cfg.Namespace = "opencode-workspaces"
		cfg.WorkspaceHost = "ws.test"
		cfg.S3Bucket = "bkt"
		cfg.S3SecretName = "creds"
		cfg.S3Region = "ca-central-1"
		c := fake.NewClientBuilder().WithScheme(testScheme(t)).Build()
		m := NewManager(c, cfg)
		if err := m.CreateWorkspace(ctx, &CreateWorkspaceInput{
			ID: "ws-backup", Name: "Backup", ProjectID: "p",
		}); err != nil {
			t.Fatalf("create workspace: %v", err)
		}
		pod := &corev1.Pod{}
		if err := c.Get(ctx, types.NamespacedName{Name: "ws-backup", Namespace: "opencode-workspaces"}, pod); err != nil {
			t.Fatalf("get pod: %v", err)
		}
		return pod
	}

	pod := newPod(t, Config{S3BackupInterval: 120, BackupImage: "controller:sha-test"})
	var sidecar *corev1.Container
	for i := range pod.Spec.Containers {
		if pod.Spec.Containers[i].Name == "backup-to-s3" {
			sidecar = &pod.Spec.Containers[i]
		}
	}
	if sidecar == nil {
		t.Fatalf("backup sidecar missing: %v", pod.Spec.Containers)
	}

	// Standalone binary, not an inline shell loop.
	if sidecar.Image != "controller:sha-test" {
		t.Fatalf("BackupImage override not applied: %q", sidecar.Image)
	}
	if len(sidecar.Command) != 1 || sidecar.Command[0] != "/usr/local/bin/openkube-backup" {
		t.Fatalf("unexpected command: %v", sidecar.Command)
	}
	if len(sidecar.Args) != 1 || sidecar.Args[0] != "sync" {
		t.Fatalf("unexpected args: %v", sidecar.Args)
	}

	env := map[string]string{}
	for _, e := range sidecar.Env {
		env[e.Name] = e.Value
	}
	if env["OPENKUBE_BACKUP_BUCKET"] != "bkt" ||
		env["OPENKUBE_BACKUP_PREFIX"] != "workspaces/ws-backup" ||
		env["OPENKUBE_BACKUP_DIR"] != "/data" ||
		env["OPENKUBE_BACKUP_INTERVAL"] != "120" {
		t.Fatalf("bad backup env wiring: %+v", env)
	}
	for _, want := range []string{"worktrees/*", "node_modules/*", "*.env", "*.secret"} {
		if !strings.Contains(env["OPENKUBE_BACKUP_EXCLUDES"], want) {
			t.Fatalf("excludes missing %q: %q", want, env["OPENKUBE_BACKUP_EXCLUDES"])
		}
	}
	// Credentials env block still present (secret refs + region).
	var gotCreds, gotRegion bool
	for _, e := range sidecar.Env {
		switch e.Name {
		case "AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY":
			gotCreds = gotCreds || e.ValueFrom != nil
		case "AWS_DEFAULT_REGION":
			gotRegion = e.Value == "ca-central-1"
		}
	}
	if !gotCreds || !gotRegion {
		t.Fatalf("aws env block lost: %+v", sidecar.Env)
	}

	// Default image is the controller image (backup binary ships with it).
	pod2 := newPod(t, Config{})
	for _, cn := range pod2.Spec.Containers {
		if cn.Name == "backup-to-s3" && cn.Image != defaultBackupImage {
			t.Fatalf("default backup image wrong: %q", cn.Image)
		}
	}
}
