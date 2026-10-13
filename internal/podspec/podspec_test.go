package podspec

import (
	"strconv"
	"strings"
	"testing"

	"github.com/vlkyrylenko/openkube/internal/backup"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
)

func baseRequest() Request {
	return Request{
		Name:      "ws-test",
		Image:     "workspace:img",
		ProjectID: "p",
		CPU:       resource.MustParse("1"),
		Memory:    resource.MustParse("1Gi"),
	}
}

func TestBuildPreflightMergedAndParallel(t *testing.T) {
	s := Settings{
		Namespace:        "opencode-workspaces",
		S3Bucket:         "bkt",
		S3SecretName:     "creds",
		S3Region:         "ca-central-1",
		GitDepth:         1,
		ControllerAPIURL: "http://controller:3000",
		PluginConfigMap:  "openkube-plugin",
	}
	r := baseRequest()
	r.Name = "ws-perf"
	r.GitURL = "https://github.com/acme/app"
	r.GitBranch = "main"

	pod := Build(s, r)

	if pod.Namespace != "opencode-workspaces" || pod.Name != "ws-perf" {
		t.Fatalf("identity wiring wrong: %s/%s", pod.Namespace, pod.Name)
	}
	if len(pod.Spec.InitContainers) != 1 {
		t.Fatalf("want 1 merged init container, got %d", len(pod.Spec.InitContainers))
	}
	ic := pod.Spec.InitContainers[0]
	if ic.Name != "workspace-preflight" {
		t.Fatalf("unexpected init container %q", ic.Name)
	}
	// No SetupImage override => the merged preflight runs on the workspace
	// image itself — zero extra pulls.
	if ic.Image != "workspace:img" {
		t.Fatalf("preflight should use the workspace image, got %q", ic.Image)
	}
	script := ic.Args[0]

	for _, want := range []string{
		"& pid_restore=$!", "& pid_clone=$!",
		`wait "$pid_restore"`, `wait "$pid_clone"`,
	} {
		if !strings.Contains(script, want) {
			t.Fatalf("preflight script missing %q:\n%s", want, script)
		}
	}
	if !strings.Contains(script, `git clone --branch "main" --single-branch --depth 1 "https://github.com/acme/app" .`) {
		t.Fatalf("missing shallow clone command:\n%s", script)
	}
	if !strings.Contains(script, "aws s3 sync s3://bkt/workspaces/ws-perf /data") ||
		!strings.Contains(script, `--exclude "worktrees/*"`) {
		t.Fatalf("missing restore command:\n%s", script)
	}
	// The shell-quoted excludes and the sidecar argv form must derive from
	// the same backup.ExcludePatterns list.
	if strings.Count(script, "--exclude") != len(backup.ExcludePatterns) {
		t.Fatalf("exclude count drifted from backup package: %d vs %d",
			strings.Count(script, "--exclude"), len(backup.ExcludePatterns))
	}
	if !strings.Contains(script, "mkdir -p /workspace/.git") || !strings.Contains(script, "/seed/index.ts") {
		t.Fatalf("missing marker/seed steps:\n%s", script)
	}

	// Plugin seed volume sourced from Settings.PluginConfigMap.
	var volFound, mountFound bool
	for _, v := range pod.Spec.Volumes {
		if v.Name == "openkube-plugin" && v.ConfigMap != nil && v.ConfigMap.Name == "openkube-plugin" {
			volFound = true
		}
	}
	for _, m := range ic.VolumeMounts {
		if m.Name == "openkube-plugin" && m.MountPath == "/seed" && m.ReadOnly {
			mountFound = true
		}
	}
	if !volFound || !mountFound {
		t.Fatalf("plugin seed volume/mount missing (vol=%v mount=%v)", volFound, mountFound)
	}

	// Fast readiness: 1s startup probe, no initialDelay gate.
	oc := pod.Spec.Containers[0]
	if oc.StartupProbe == nil || oc.StartupProbe.PeriodSeconds != 1 {
		t.Fatalf("missing 1s startup probe: %+v", oc.StartupProbe)
	}
	if oc.ReadinessProbe != nil && oc.ReadinessProbe.InitialDelaySeconds != 0 {
		t.Fatalf("readiness probe must not delay startup: %+v", oc.ReadinessProbe)
	}

	// App sizing passes through untouched: request == limit.
	rr := oc.Resources.Requests[corev1.ResourceCPU]
	if rr.String() != "1" {
		t.Fatalf("CPU passthrough wrong: %v", oc.Resources)
	}
}

func TestBuildPreflightSetupImageAndDepthOverrides(t *testing.T) {
	s := Settings{
		Namespace:  "opencode-workspaces",
		SetupImage: "alpine/git:2.48.1",
		GitDepth:   0, // full history
	}
	r := baseRequest()
	r.GitURL = "https://github.com/acme/app"

	pod := Build(s, r)
	ic := pod.Spec.InitContainers[0]
	if ic.Image != "alpine/git:2.48.1" {
		t.Fatalf("SetupImage override not applied: %q", ic.Image)
	}
	if strings.Contains(ic.Args[0], "--depth") {
		t.Fatalf("GitDepth=0 must clone full history:\n%s", ic.Args[0])
	}
	if strings.Contains(ic.Args[0], "aws ") {
		t.Fatalf("aws restore leaked without S3 config:\n%s", ic.Args[0])
	}
}

func TestBuildBackupSidecar(t *testing.T) {
	s := Settings{
		Namespace:        "opencode-workspaces",
		S3Bucket:         "bkt",
		S3SecretName:     "creds",
		S3Region:         "ca-central-1",
		S3BackupInterval: 120,
		BackupImage:      "backup:v1",
		SidecarCPU:       resource.MustParse("50m"),
		SidecarMemory:    resource.MustParse("128Mi"),
	}
	pod := Build(s, baseRequest())

	if len(pod.Spec.Containers) != 2 {
		t.Fatalf("want app + sidecar, got %d", len(pod.Spec.Containers))
	}
	sidecar := pod.Spec.Containers[1]
	if sidecar.Name != "backup-to-s3" {
		t.Fatalf("unexpected sidecar %q", sidecar.Name)
	}

	// Standalone binary, not an inline shell loop.
	if sidecar.Image != "backup:v1" {
		t.Fatalf("BackupImage override not applied: %q", sidecar.Image)
	}
	if len(sidecar.Command) != 1 || sidecar.Command[0] != backup.BinaryPath {
		t.Fatalf("unexpected command: %v", sidecar.Command)
	}
	if len(sidecar.Args) != 1 || sidecar.Args[0] != "sync" {
		t.Fatalf("unexpected args: %v", sidecar.Args)
	}

	env := map[string]string{}
	for _, e := range sidecar.Env {
		env[e.Name] = e.Value
	}
	if env[backup.EnvBucket] != "bkt" ||
		env[backup.EnvPrefix] != "workspaces/ws-test" ||
		env[backup.EnvDir] != "/data" ||
		env[backup.EnvInterval] != "120" {
		t.Fatalf("bad backup env wiring: %+v", env)
	}
	for _, want := range backup.ExcludePatterns {
		if !strings.Contains(env[backup.EnvExcludes], want) {
			t.Fatalf("excludes missing %q", want)
		}
	}

	// Credentials env block preserved (secret refs + region).
	var gotCreds, gotRegion bool
	for _, e := range sidecar.Env {
		switch e.Name {
		case "AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY":
			if e.ValueFrom != nil && e.ValueFrom.SecretKeyRef != nil &&
				e.ValueFrom.SecretKeyRef.Name == "creds" {
				gotCreds = true
			}
		case "AWS_DEFAULT_REGION":
			gotRegion = e.Value == "ca-central-1"
		}
	}
	if !gotCreds || !gotRegion {
		t.Fatalf("aws env block lost: %+v", sidecar.Env)
	}

	// Helm-supplied sizing passes through as request==limit.
	cpu := sidecar.Resources.Limits[corev1.ResourceCPU]
	if cpu.String() != "50m" {
		t.Fatalf("sidecar CPU passthrough wrong: %v", sidecar.Resources)
	}
}

// Sizing absence must mean "no resource block", not "zero".
func TestBuildOmitsResourcesWhenUnset(t *testing.T) {
	s := Settings{
		Namespace:    "opencode-workspaces",
		S3Bucket:     "bkt",
		S3SecretName: "creds",
	}
	r := baseRequest()
	r.CPU = resource.Quantity{}
	r.Memory = resource.Quantity{}

	pod := Build(s, r)
	app, sidecar := pod.Spec.Containers[0], pod.Spec.Containers[1]
	if len(app.Resources.Requests) != 0 || len(app.Resources.Limits) != 0 {
		t.Fatalf("app must have no resources when unset: %+v", app.Resources)
	}
	if len(sidecar.Resources.Requests) != 0 || len(sidecar.Resources.Limits) != 0 {
		t.Fatalf("sidecar must have no resources when unset: %+v", sidecar.Resources)
	}
	// Interval default comes from the backup package, not a stray literal.
	for _, e := range sidecar.Env {
		if e.Name == backup.EnvInterval && e.Value != strconv.Itoa(backup.DefaultIntervalSeconds) {
			t.Fatalf("interval default mismatch: %s", e.Value)
		}
	}
}

func TestBuildNoS3MeansNoSidecar(t *testing.T) {
	pod := Build(Settings{Namespace: "ns"}, baseRequest())
	if len(pod.Spec.Containers) != 1 {
		t.Fatalf("sidecar leaked without S3 config: %v", pod.Spec.Containers)
	}
	if len(pod.Spec.InitContainers) != 1 {
		t.Fatalf("preflight missing: %v", pod.Spec.InitContainers)
	}
}

func TestBuildPullSecretsPassthrough(t *testing.T) {
	s := Settings{Namespace: "ns", ImagePullSecrets: []string{"ghcr-credentials"}}
	pod := Build(s, baseRequest())
	if len(pod.Spec.ImagePullSecrets) != 1 || pod.Spec.ImagePullSecrets[0].Name != "ghcr-credentials" {
		t.Fatalf("pull secrets not passed through: %v", pod.Spec.ImagePullSecrets)
	}
}
