package podspec

import (
	"strconv"
	"strings"
	"testing"

	"github.com/vlkyrylenko/openkube/internal/backup"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/utils/ptr"
)

func baseRequest() Request {
	return Request{
		Name:      "ws-test",
		Image:     "workspace:img",
		ProjectID: "p",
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
	if !strings.Contains(script, `git clone --branch 'main' --single-branch --depth 1 'https://github.com/acme/app' .`) {
		t.Fatalf("missing shallow clone command:\n%s", script)
	}
	if !strings.Contains(script, "aws s3 sync 's3://bkt/workspaces/ws-perf' /data") ||
		!strings.Contains(script, `--exclude "worktrees/*"`) {
		t.Fatalf("missing restore command:\n%s", script)
	}
	// The shell-quoted excludes and the sidecar argv form must derive from
	// the same backup.ExcludePatterns list.
	if strings.Count(script, "--exclude") != len(backup.ExcludePatterns) {
		t.Fatalf("exclude count drifted from backup package: %d vs %d",
			strings.Count(script, "--exclude"), len(backup.ExcludePatterns))
	}
	if !strings.Contains(script, "mkdir -p /workspace/.git") ||
		!strings.Contains(script, "/seed/index.ts") ||
		!strings.Contains(script, "/seed/review-loop.js") {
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

func TestBuildConfigSeed(t *testing.T) {
	s := Settings{
		Namespace:       "opencode-workspaces",
		ConfigConfigMap: "openkube-config",
	}
	r := baseRequest()

	pod := Build(s, r)
	ic := pod.Spec.InitContainers[0]
	script := ic.Args[0]

	if !strings.Contains(script, "if [ -f /seed-config/opencode.jsonc ] && [ ! -f /data/opencode/opencode.jsonc ]; then") {
		t.Fatalf("config seed step missing or not copy-once:\n%s", script)
	}

	var volFound bool
	for _, v := range pod.Spec.Volumes {
		if v.Name == "openkube-config" && v.ConfigMap != nil && v.ConfigMap.Name == "openkube-config" {
			if v.ConfigMap.Optional == nil || !*v.ConfigMap.Optional {
				t.Fatal("config ConfigMap volume must be optional so a missing ConfigMap cannot block pod startup")
			}
			volFound = true
		}
	}
	if !volFound {
		t.Fatal("openkube-config volume missing")
	}
	var mountFound bool
	for _, m := range ic.VolumeMounts {
		if m.Name == "openkube-config" && m.MountPath == "/seed-config" && m.ReadOnly {
			mountFound = true
		}
	}
	if !mountFound {
		t.Fatal("openkube-config volume mount missing")
	}

	// Unset ConfigConfigMap: neither mount nor seed step may appear.
	pod = Build(Settings{Namespace: "opencode-workspaces"}, r)
	if strings.Contains(pod.Spec.InitContainers[0].Args[0], "opencode.jsonc") {
		t.Fatalf("config seed leaked with ConfigConfigMap empty:\n%s", pod.Spec.InitContainers[0].Args[0])
	}
	for _, v := range pod.Spec.Volumes {
		if v.Name == "openkube-config" {
			t.Fatal("openkube-config volume leaked with ConfigConfigMap empty")
		}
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

}

// Workspace pods must launch resource-free: sizing is namespace policy
// (LimitRange), never app code. This is now an invariant, not a fallback.
func TestBuildNeverSpecifiesResources(t *testing.T) {
	s := Settings{
		Namespace:        "opencode-workspaces",
		S3Bucket:         "bkt",
		S3SecretName:     "creds",
		S3BackupInterval: 0, // default interval still comes from the backup pkg
		SetupImage:       "setup:img",
	}
	pod := Build(s, baseRequest())
	containers := append([]corev1.Container{}, pod.Spec.InitContainers...)
	containers = append(containers, pod.Spec.Containers...)
	for _, c := range containers {
		if len(c.Resources.Requests) != 0 || len(c.Resources.Limits) != 0 {
			t.Fatalf("container %q must not specify resources: %+v", c.Name, c.Resources)
		}
	}
	sidecar := pod.Spec.Containers[1]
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

func TestWorkspaceServerPassword(t *testing.T) {
	if got := WorkspaceServerPassword("", "alpha"); got != "" {
		t.Fatalf("empty master must derive empty, got %q", got)
	}
	a := WorkspaceServerPassword("master", "alpha")
	if a == "" || a != WorkspaceServerPassword("master", "alpha") {
		t.Fatal("derivation must be deterministic and non-empty")
	}
	if a == WorkspaceServerPassword("master", "beta") {
		t.Fatal("per-workspace passwords must differ")
	}
	if a == WorkspaceServerPassword("other-master", "alpha") {
		t.Fatal("password must depend on the master secret")
	}
}

func TestPreflightShellQuoting(t *testing.T) {
	s := Settings{Namespace: "ns", S3Bucket: "bkt", S3SecretName: "creds"}
	r := baseRequest()
	r.Name = "ws-inject"
	r.ProjectID = "p'; rm -rf /; echo '"
	r.GitURL = "https://github.com/acme/app"
	r.GitBranch = "main'; curl evil; echo '"
	r.LocalDirectory = "/home/x'; touch /pwned; echo '"

	script := Build(s, r).Spec.InitContainers[0].Args[0]

	// Every user-controlled value must appear in its fully sh-escaped form:
	// the payload may still *appear* in the script, but always inside a
	// quoting context it cannot terminate.
	if !strings.Contains(script, shQuote(r.ProjectID)) {
		t.Fatalf("projectID not sh-escaped:\n%s", script)
	}
	if !strings.Contains(script, shQuote(r.GitBranch)) {
		t.Fatalf("branch not sh-escaped:\n%s", script)
	}
	if !strings.Contains(script, shQuote(r.LocalDirectory)) {
		t.Fatalf("localDirectory not sh-escaped:\n%s", script)
	}
	// The old interpolation formats (raw double quotes) must be gone.
	for _, bad := range []string{`--branch "main`, `echo 'p';`} {
		if strings.Contains(script, bad) {
			t.Fatalf("preflight script still interpolates raw value %q:\n%s", bad, script)
		}
	}
	if !strings.Contains(script, `s3://bkt/workspaces/ws-inject`) {
		t.Fatalf("restore source missing:\n%s", script)
	}
}

func TestShQuote(t *testing.T) {
	cases := map[string]string{
		"plain":                `'plain'`,
		"it's":                 `'it'\''s'`,
		"a'; rm -rf /; echo '": `'a'\''; rm -rf /; echo '\'''`,
	}
	for in, want := range cases {
		if got := shQuote(in); got != want {
			t.Errorf("shQuote(%q) = %s, want %s", in, got, want)
		}
	}
}

func TestPodSecurityDefaults(t *testing.T) {
	s := Settings{Namespace: "ns"}
	pod := Build(s, baseRequest())

	if pod.Spec.AutomountServiceAccountToken == nil || *pod.Spec.AutomountServiceAccountToken {
		t.Fatal("workspace pods must not automount a service account token")
	}
	sc := pod.Spec.SecurityContext
	if sc == nil || sc.RunAsNonRoot == nil || !*sc.RunAsNonRoot {
		t.Fatal("runAsNonRoot must default to true")
	}
	if sc.SeccompProfile == nil || sc.SeccompProfile.Type != corev1.SeccompProfileTypeRuntimeDefault {
		t.Fatal("seccomp must default to RuntimeDefault")
	}
	all := append(append([]corev1.Container{}, pod.Spec.Containers...), pod.Spec.InitContainers...)
	for _, c := range all {
		if c.SecurityContext == nil || c.SecurityContext.AllowPrivilegeEscalation == nil || *c.SecurityContext.AllowPrivilegeEscalation {
			t.Fatalf("container %q must set allowPrivilegeEscalation=false", c.Name)
		}
		if c.SecurityContext.Capabilities == nil || len(c.SecurityContext.Capabilities.Drop) == 0 {
			t.Fatalf("container %q must drop capabilities", c.Name)
		}
	}
}

func TestRunAsNonRootOverride(t *testing.T) {
	s := Settings{Namespace: "ns", RunAsNonRoot: ptr.To(false)}
	pod := Build(s, baseRequest())
	if pod.Spec.SecurityContext.RunAsNonRoot == nil || *pod.Spec.SecurityContext.RunAsNonRoot {
		t.Fatal("explicit RunAsNonRoot=false must be honored")
	}
}

func TestScopedWorkspaceTokenRoundTrip(t *testing.T) {
	const master = "master-secret"
	tok := ScopedWorkspaceToken(master, "ws-demo")
	if !strings.HasPrefix(tok, "wst_ws-demo_") {
		t.Fatalf("unexpected token format: %s", tok)
	}
	ws, ok := VerifyScopedWorkspaceToken(master, tok)
	if !ok || ws != "ws-demo" {
		t.Fatalf("round-trip failed: ws=%q ok=%v", ws, ok)
	}

	// Deterministic per workspace, distinct across workspaces.
	if ScopedWorkspaceToken(master, "ws-demo") != tok {
		t.Fatal("token derivation is not deterministic")
	}
	if ScopedWorkspaceToken(master, "ws-other") == tok {
		t.Fatal("different workspaces must not share a token")
	}

	for _, bad := range []string{
		"", tok + "x", "wst_wrong-sig", "master-token", "wst_" + ScopedWorkspaceToken(master, "ws-demo"),
	} {
		if _, ok := VerifyScopedWorkspaceToken(master, bad); ok {
			t.Fatalf("bad token accepted: %q", bad)
		}
	}
	// A token minted under a different master must not verify.
	if _, ok := VerifyScopedWorkspaceToken("other-master", tok); ok {
		t.Fatal("cross-master token accepted")
	}
}
