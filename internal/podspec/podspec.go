// Package podspec builds workspace Pod objects. Pure by design: given a
// Settings (controller-wide, static per deployment) and a Request
// (per-workspace), it returns a corev1.Pod with no cluster access, no state
// and no clock, so pod shape is testable without a k8s client and lives in
// exactly one place.
//
// The package intentionally embeds shell for the preflight init script:
// the boot sequence (restore ∥ clone, marker, plugin seed) must run in one
// container to avoid four serialized container spawns — see
// TestBuildPreflight* for the invariants that shell is held to.
//
// The S3 sidecar contract (env names, exclude patterns, image, binary path)
// comes from internal/backup, which the sidecar binary itself uses; a drift
// breaks compilation instead of silently corrupting backups.
package podspec

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"text/template"

	"github.com/vlkyrylenko/openkube/internal/backup"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
)

// Settings is the static, deployment-wide input. Zero values mean
// "feature off" wherever noted.
type Settings struct {
	// Namespace the pod is created in.
	Namespace string

	// S3 restore/backup: enabled iff both Bucket and SecretName are set.
	S3Bucket         string
	S3Region         string
	S3SecretName     string
	S3BackupInterval int    // seconds; 0 -> backup.DefaultIntervalSeconds
	BackupImage      string // sidecar image; "" -> backup.DefaultImage

	// SetupImage overrides the image for the workspace-preflight init
	// container (must provide sh + git/aws when those steps run).
	// "" reuses the workspace image.
	SetupImage string
	// GitDepth is passed to git clone as --depth; 0 clones full history.
	GitDepth int

	// ControllerAPIURL, when set, enables the plugin seed volume mount so
	// the preflight copies the openkube plugin into the workspace config.
	ControllerAPIURL string
	// PluginConfigMap is the ConfigMap holding those files (owned by the
	// controller's EnsurePluginConfigMap).
	PluginConfigMap string

	// ConfigConfigMap, when set, is a chart-managed ConfigMap whose
	// opencode.jsonc is seeded into the workspace config dir on first boot.
	// The file is user territory afterwards: the seed never overwrites an
	// existing one. "" disables the mount entirely.
	ConfigConfigMap string

	ImagePullSecrets []string

	// RunAsNonRoot enforces runAsNonRoot on workspace pods. The pointer
	// defaults the secure way: nil means true, so only an explicit false
	// (controller env WORKSPACE_POD_RUN_AS_NON_ROOT=false) relaxes it —
	// needed only for legacy root-run workspace images.
	RunAsNonRoot *bool
}

// RestoreEnabled reports whether S3 restore/backup is fully configured.
func (s Settings) RestoreEnabled() bool {
	return s.S3Bucket != "" && s.S3SecretName != ""
}

// WorkspaceServerPassword is the OpenCode server password for one workspace,
// derived from the master secret. Public so pairing code and tests agree.
func WorkspaceServerPassword(master, workspaceName string) string {
	if master == "" {
		return ""
	}
	mac := hmac.New(sha256.New, []byte(master))
	mac.Write([]byte("opencode/workspace/" + workspaceName))
	return hex.EncodeToString(mac.Sum(nil))
}

// ScopedWorkspaceToken is the per-workspace controller API token handed to
// workspace pods when OPENKUBE_WORKSPACE_TOKEN_MODE=scoped. Unlike the
// master API token, it only authorizes managing its own workspace, so a
// compromised pod (e.g. via prompt injection in a cloned repo) cannot
// create workspaces, delete other workspaces, or touch projects.
func ScopedWorkspaceToken(master, workspaceName string) string {
	if master == "" {
		return ""
	}
	mac := hmac.New(sha256.New, []byte(master))
	mac.Write([]byte("opencode/scoped-token/" + workspaceName))
	return "wst_" + workspaceName + "_" + hex.EncodeToString(mac.Sum(nil))
}

// VerifyScopedWorkspaceToken checks a bearer token against the per-workspace
// scoped token space and returns the workspace it belongs to. ok=false for
// any master-format or malformed token.
func VerifyScopedWorkspaceToken(master, token string) (workspace string, ok bool) {
	if master == "" || !strings.HasPrefix(token, "wst_") {
		return "", false
	}
	rest := strings.TrimPrefix(token, "wst_")
	name, sig, ok := strings.Cut(rest, "_")
	if !ok || name == "" || sig == "" || !dnsNameRe.MatchString(name) {
		return "", false
	}
	expected := ScopedWorkspaceToken(master, name)
	if subtle.ConstantTimeCompare([]byte(token), []byte(expected)) != 1 {
		return "", false
	}
	return name, true
}

// Request is the per-workspace input CreateWorkspace computed.
type Request struct {
	// Name is the sanitized (DNS-1123) pod name; also the S3 key suffix.
	Name  string
	Image string

	Labels      map[string]string
	Annotations map[string]string

	// Env is the fully assembled opencode container environment
	// (XDG contract, provider secret ref, controller token, ...); env
	// assembly is lifecycle logic and stays in internal/k8s.
	Env []corev1.EnvVar

	GitURL         string
	GitBranch      string
	CloneToken     string
	ProjectID      string
	LocalDirectory string
}

// dnsNameRe matches the sanitized (DNS-1123) workspace names the controller
// generates; scoped tokens are only minted for such names.
var dnsNameRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9\-.]*[a-z0-9])?$`)

// SanitizeWorkspaceName mirrors k8s.SanitizeName for the API layer: it maps
// a workspace ID to the pod name a scoped token was minted for, so tokens
// can be validated without importing the k8s client package.
func SanitizeWorkspaceName(id string) string {
	s := strings.ToLower(id)
	s = nonDNSRe.ReplaceAllString(s, "-")
	s = strings.Trim(s, "-")
	s = strings.ReplaceAll(s, "..", ".")
	for strings.Contains(s, "--") {
		s = strings.ReplaceAll(s, "--", "-")
	}
	return s
}

var nonDNSRe = regexp.MustCompile(`[^a-z0-9\-.]`)

// shQuote POSIX-single-quotes a string so it can be embedded safely in a sh
// script: every user-controlled value (git URL, branch, project ID, workspace
// name) passed into the preflight template must go through this. Raw
// interpolation is shell injection — the preflight script runs with the
// workspace image's capabilities.
func shQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// preflightData feeds the workspace-preflight shell template. The steps that
// actually spend time (S3 restore, git clone) are independent — they write to
// different volumes — so they run as parallel background jobs and are waited
// on before the millisecond-scale marker/seed steps. Everything runs in one
// container so workspace start pays a single spawn and zero extra pulls.
type preflightData struct {
	Clone      bool
	CloneCmd   string // fully quoted git clone command, built in Go
	Restore    bool
	RestoreSrc string // shell-quoted s3://bucket/workspaces/<name> source
	Excludes   string // shell-quoted render of backup.ExcludePatterns
	MarkerCmd  string
	Seed       bool
	SeedConfig bool
}

var preflightTemplate = template.Must(template.New("workspace-preflight").Parse(`set -e
{{- if .Restore}}
command -v aws >/dev/null 2>&1 || { echo "preflight image lacks the aws CLI; set WORKSPACE_SETUP_IMAGE"; exit 1; }
{{- end}}
{{- if .Clone}}
command -v git >/dev/null 2>&1 || { echo "preflight image lacks git; set WORKSPACE_SETUP_IMAGE"; exit 1; }
( cd /workspace && {{.CloneCmd}} ) & pid_clone=$!
{{- end}}
{{- if .Restore}}
( if [ -f /data/opencode/opencode.db ]; then echo "Session database already exists, skipping restore"; else echo "Restoring session data from S3..."; aws s3 sync {{.RestoreSrc}} /data{{.Excludes}} || echo "No data in S3 yet, continuing..."; fi ) & pid_restore=$!
{{- end}}
{{- if .Restore}}
wait "$pid_restore"
{{- end}}
{{- if .Clone}}
wait "$pid_clone"
{{- end}}
{{.MarkerCmd}}

if [ -d /home/opencode/.config/opencode/agents ]; then
  mkdir -p /data/opencode/agents
  cp -f /home/opencode/.config/opencode/agents/*.md /data/opencode/agents/
fi
{{- if .SeedConfig}}

if [ -f /seed-config/opencode.jsonc ] && [ ! -f /data/opencode/opencode.jsonc ]; then
  cp -f /seed-config/opencode.jsonc /data/opencode/opencode.jsonc
fi
{{- end}}
{{- if .Seed}}

mkdir -p /data/opencode/plugins
cp -f /seed/index.ts /data/opencode/plugins/openkube.ts
cp -f /seed/review-loop.js /data/opencode/plugins/review-loop.js
{{- end}}`))

// preflightExcludes renders the shared patterns as shell-quoted aws flags,
// preserving the exact string the preflight restore command embeds.
func preflightExcludes() string {
	var b strings.Builder
	for _, p := range backup.ExcludePatterns {
		fmt.Fprintf(&b, ` --exclude %q`, p)
	}
	return b.String()
}

// render executes a shell template. Parsing is template.Must at init; the
// only write errors possible would come from the writer, and strings.Builder
// never fails.
func render(t *template.Template, data any) string {
	var b strings.Builder
	_ = t.Execute(&b, data)
	return b.String()
}

// s3EnvVars returns the AWS credentials env used by both preflight and the
// backup sidecar, or nil when S3 is not configured.
func s3EnvVars(s Settings) []corev1.EnvVar {
	if !s.RestoreEnabled() {
		return nil
	}
	return []corev1.EnvVar{
		{Name: "AWS_ACCESS_KEY_ID", ValueFrom: &corev1.EnvVarSource{
			SecretKeyRef: &corev1.SecretKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{Name: s.S3SecretName},
				Key:                  "access_key_id",
			},
		}},
		{Name: "AWS_SECRET_ACCESS_KEY", ValueFrom: &corev1.EnvVarSource{
			SecretKeyRef: &corev1.SecretKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{Name: s.S3SecretName},
				Key:                  "secret_access_key",
			},
		}},
		{Name: "AWS_DEFAULT_REGION", Value: s.S3Region},
	}
}

// preflightContainer builds the single merged init container that runs
// before the opencode server: parallel restore + clone, then the workspace
// marker and plugin seed.
func preflightContainer(s Settings, r Request) corev1.Container {
	setupImage := s.SetupImage
	if setupImage == "" {
		setupImage = r.Image
	}

	data := preflightData{
		Restore:    s.RestoreEnabled(),
		RestoreSrc: shQuote("s3://" + s.S3Bucket + "/workspaces/" + r.Name),
		Excludes:   preflightExcludes(),
		Clone:      r.GitURL != "",
		Seed:       s.ControllerAPIURL != "",
		SeedConfig: s.ConfigConfigMap != "",
	}

	if data.Clone {
		cloneURL := r.GitURL
		if r.CloneToken != "" {
			parts := strings.SplitN(cloneURL, "://", 2)
			if len(parts) == 2 {
				cloneURL = fmt.Sprintf("%s://git:%s@%s", parts[0], r.CloneToken, parts[1])
			}
		}
		depthFlag := ""
		if s.GitDepth > 0 {
			depthFlag = fmt.Sprintf(" --depth %d", s.GitDepth)
		}
		if r.GitBranch != "" {
			data.CloneCmd = fmt.Sprintf("git clone --branch %s --single-branch%s %s .", shQuote(r.GitBranch), depthFlag, shQuote(cloneURL))
		} else {
			data.CloneCmd = fmt.Sprintf("git clone%s %s .", depthFlag, shQuote(cloneURL))
		}
	}

	data.MarkerCmd = fmt.Sprintf("mkdir -p /workspace/.git && echo %s > /workspace/.git/opencode", shQuote(r.ProjectID))
	if r.LocalDirectory != "" {
		data.MarkerCmd += fmt.Sprintf(" && mkdir -p \"$(dirname %s)\" && ln -sfn /workspace %s",
			shQuote(r.LocalDirectory), shQuote(r.LocalDirectory))
	}

	env := append([]corev1.EnvVar{{Name: "GIT_TERMINAL_PROMPT", Value: "0"}}, s3EnvVars(s)...)

	mounts := []corev1.VolumeMount{
		{Name: "workspace", MountPath: "/workspace"},
		{Name: "data", MountPath: "/data"},
	}
	if data.Seed {
		mounts = append(mounts,
			corev1.VolumeMount{Name: "openkube-plugin", MountPath: "/seed", ReadOnly: true})
	}
	if data.SeedConfig {
		mounts = append(mounts,
			corev1.VolumeMount{Name: "openkube-config", MountPath: "/seed-config", ReadOnly: true})
	}

	return corev1.Container{
		Name:            "workspace-preflight",
		Image:           setupImage,
		Command:         []string{"sh", "-c"},
		Args:            []string{render(preflightTemplate, data)},
		Env:             env,
		SecurityContext: containerSecurityContext(),
		VolumeMounts:    mounts,
	}
}

// appContainer is the workspace app container running `opencode serve`.
func appContainer(r Request) corev1.Container {
	healthProbe := corev1.ProbeHandler{
		HTTPGet: &corev1.HTTPGetAction{
			Path: "/global/health",
			Port: intstr.FromInt(4096),
		},
	}
	return corev1.Container{
		Name:    "opencode",
		Image:   r.Image,
		Command: []string{"sh", "-c"},
		// git is preinstalled in the toolbox image, which runs as uid 65532
		// (apk would fail there and short-circuit the &&). Only fall back
		// to apk for legacy/custom root-run images that lack git.
		Args:       []string{"if ! command -v git >/dev/null 2>&1; then apk add --no-cache git || true; fi && opencode serve --hostname 0.0.0.0 --log-level DEBUG --print-logs"},
		WorkingDir: "/workspace",
		Env:        r.Env,
		Ports: []corev1.ContainerPort{
			{ContainerPort: 4096, Name: "http"},
		},
		// A startup probe polling every second replaces the old
		// initialDelaySeconds=3 + period=2 readiness gate: the pod
		// reports Ready ~1s after `opencode serve` binds the port
		// instead of 3-5s, and the controller surfaces "running" that
		// much sooner for the plugin/UI waiting on it.
		StartupProbe: &corev1.Probe{
			ProbeHandler:     healthProbe,
			PeriodSeconds:    1,
			TimeoutSeconds:   2,
			FailureThreshold: 60,
		},
		ReadinessProbe: &corev1.Probe{
			ProbeHandler:     healthProbe,
			PeriodSeconds:    2,
			FailureThreshold: 3,
		},
		SecurityContext: containerSecurityContext(),
		VolumeMounts: []corev1.VolumeMount{
			{Name: "workspace", MountPath: "/workspace"},
			{Name: "data", MountPath: "/data"},
		},
	}
}

// backupSidecar runs the standalone openkube-backup image, wired via plain
// env. The sync loop and SIGTERM final pass are the app's concern.
func backupSidecar(s Settings, podName string) corev1.Container {
	interval := s.S3BackupInterval
	if interval == 0 {
		interval = backup.DefaultIntervalSeconds
	}
	image := s.BackupImage
	if image == "" {
		image = backup.DefaultImage
	}
	return corev1.Container{
		Name:            "backup-to-s3",
		Image:           image,
		ImagePullPolicy: corev1.PullAlways,
		Command:         []string{backup.BinaryPath},
		Args:            []string{"sync"},
		SecurityContext: containerSecurityContext(),
		Env: append(s3EnvVars(s),
			corev1.EnvVar{Name: backup.EnvBucket, Value: s.S3Bucket},
			corev1.EnvVar{Name: backup.EnvPrefix, Value: "workspaces/" + podName},
			corev1.EnvVar{Name: backup.EnvDir, Value: "/data"},
			corev1.EnvVar{Name: backup.EnvInterval, Value: strconv.Itoa(interval)},
			corev1.EnvVar{Name: backup.EnvExcludes, Value: strings.Join(backup.ExcludePatterns, " ")},
		),
		VolumeMounts: []corev1.VolumeMount{
			{Name: "data", MountPath: "/data"},
		},
	}
}

func volumes(s Settings) []corev1.Volume {
	vols := []corev1.Volume{
		{Name: "workspace", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
		{Name: "data", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
	}
	if s.ControllerAPIURL != "" {
		vols = append(vols, corev1.Volume{
			Name: "openkube-plugin",
			VolumeSource: corev1.VolumeSource{
				ConfigMap: &corev1.ConfigMapVolumeSource{
					LocalObjectReference: corev1.LocalObjectReference{Name: s.PluginConfigMap},
				},
			},
		})
	}
	if s.ConfigConfigMap != "" {
		// Optional: the ConfigMap is chart-managed and may lag its consumer;
		// a missing file degrades to "no seeded config", never to a pod that
		// cannot start.
		vols = append(vols, corev1.Volume{
			Name: "openkube-config",
			VolumeSource: corev1.VolumeSource{
				ConfigMap: &corev1.ConfigMapVolumeSource{
					LocalObjectReference: corev1.LocalObjectReference{Name: s.ConfigConfigMap},
					Optional:             ptr.To(true),
				},
			},
		})
	}
	return vols
}

// podSecurityContext is the baseline every workspace pod runs with: no
// service account token (workspace pods never talk to the Kubernetes API),
// RuntimeDefault seccomp, and non-root unless explicitly disabled.
func podSecurityContext(runAsNonRoot bool) *corev1.PodSecurityContext {
	return &corev1.PodSecurityContext{
		RunAsNonRoot:   ptr.To(runAsNonRoot),
		SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
	}
}

// containerSecurityContext hardens each container: no privilege
// escalation, all capabilities dropped. These never break a normal
// non-root image; they close the easy container-escape paths.
func containerSecurityContext() *corev1.SecurityContext {
	return &corev1.SecurityContext{
		AllowPrivilegeEscalation: ptr.To(false),
		Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
	}
}

// Build assembles the full workspace pod: one merged preflight init
// container, the opencode server, and the backup sidecar when S3 is on.
func Build(s Settings, r Request) *corev1.Pod {
	containers := []corev1.Container{appContainer(r)}
	if s.RestoreEnabled() {
		containers = append(containers, backupSidecar(s, r.Name))
	}

	var pullSecrets []corev1.LocalObjectReference
	for _, sec := range s.ImagePullSecrets {
		pullSecrets = append(pullSecrets, corev1.LocalObjectReference{Name: sec})
	}

	runAsNonRoot := s.RunAsNonRoot == nil || *s.RunAsNonRoot

	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:        r.Name,
			Namespace:   s.Namespace,
			Labels:      r.Labels,
			Annotations: r.Annotations,
		},
		Spec: corev1.PodSpec{
			RestartPolicy:                corev1.RestartPolicyAlways,
			AutomountServiceAccountToken: ptr.To(false),
			SecurityContext:              podSecurityContext(runAsNonRoot),
			InitContainers: []corev1.Container{
				preflightContainer(s, r),
			},
			Containers:       containers,
			Volumes:          volumes(s),
			ImagePullSecrets: pullSecrets,
		},
	}
}
