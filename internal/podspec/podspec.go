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
	"fmt"
	"strconv"
	"strings"
	"text/template"

	"github.com/vlkyrylenko/openkube/internal/backup"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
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

	// SidecarCPU / SidecarMemory are resource requests+limits for the
	// backup sidecar. They arrive from the deployment (Helm values ->
	// controller env BACKUP_CPU/BACKUP_MEMORY -> Config). Zero values mean
	// the block is omitted entirely: sizing numbers do not live in Go.
	SidecarCPU    resource.Quantity
	SidecarMemory resource.Quantity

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

	ImagePullSecrets []string
}

// RestoreEnabled reports whether S3 restore/backup is fully configured.
func (s Settings) RestoreEnabled() bool {
	return s.S3Bucket != "" && s.S3SecretName != ""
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

	CPU    resource.Quantity
	Memory resource.Quantity

	GitURL         string
	GitBranch      string
	CloneToken     string
	ProjectID      string
	LocalDirectory string
}

// preflightData feeds the workspace-preflight shell template. The steps that
// actually spend time (S3 restore, git clone) are independent — they write to
// different volumes — so they run as parallel background jobs and are waited
// on before the millisecond-scale marker/seed steps. Everything runs in one
// container so workspace start pays a single spawn and zero extra pulls.
type preflightData struct {
	Clone     bool
	CloneCmd  string // fully quoted git clone command, built in Go
	Restore   bool
	Bucket    string
	Name      string // sanitized workspace name (= S3 key suffix)
	Excludes  string // shell-quoted render of backup.ExcludePatterns
	MarkerCmd string
	Seed      bool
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
( if [ -f /data/opencode.db ]; then echo "Session database already exists, skipping restore"; else echo "Restoring session data from S3..."; aws s3 sync s3://{{.Bucket}}/workspaces/{{.Name}} /data{{.Excludes}} || echo "No data in S3 yet, continuing..."; fi ) & pid_restore=$!
{{- end}}
{{- if .Restore}}
wait "$pid_restore"
{{- end}}
{{- if .Clone}}
wait "$pid_clone"
{{- end}}
{{.MarkerCmd}}
{{- if .Seed}}

# The plugin TS files come from the openkube-plugin ConfigMap, which the
# controller keeps in sync with its own embedded copy. opencode runs
# ` + "`bun install`" + ` against the config-dir package.json at startup, so
# @opencode-ai/plugin resolves for the plugin.
mkdir -p /data/opencode/plugins
cp -f /seed/index.ts /data/opencode/plugins/openkube.ts
cp -f /seed/types.ts /data/opencode/plugins/types.ts
[ -f /data/opencode/package.json ] || cp /seed/package.json /data/opencode/package.json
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
		Restore:  s.RestoreEnabled(),
		Bucket:   s.S3Bucket,
		Name:     r.Name,
		Excludes: preflightExcludes(),
		Clone:    r.GitURL != "",
		Seed:     s.ControllerAPIURL != "",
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
			data.CloneCmd = fmt.Sprintf("git clone --branch \"%s\" --single-branch%s \"%s\" .", r.GitBranch, depthFlag, cloneURL)
		} else {
			data.CloneCmd = fmt.Sprintf("git clone%s \"%s\" .", depthFlag, cloneURL)
		}
	}

	data.MarkerCmd = fmt.Sprintf("mkdir -p /workspace/.git && echo '%s' > /workspace/.git/opencode", r.ProjectID)
	if r.LocalDirectory != "" {
		data.MarkerCmd += fmt.Sprintf(" && mkdir -p \"$(dirname '%s')\" && ln -sfn /workspace '%s'",
			r.LocalDirectory, r.LocalDirectory)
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

	return corev1.Container{
		Name:         "workspace-preflight",
		Image:        setupImage,
		Command:      []string{"sh", "-c"},
		Args:         []string{render(preflightTemplate, data)},
		Env:          env,
		VolumeMounts: mounts,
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
		Resources: resourcesOr(r.CPU, r.Memory),
		VolumeMounts: []corev1.VolumeMount{
			{Name: "workspace", MountPath: "/workspace"},
			{Name: "data", MountPath: "/data"},
		},
	}
}

// backupSidecar periodically syncs /data back to S3 using the standalone
// openkube-backup binary from its own image (images/backup). No inline
// shell: the container runs the binary directly and configuration is plain
// env; the contract constants live in internal/backup, which the binary
// itself consumes. The app owns signal handling and the SIGTERM final sync.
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
		ImagePullPolicy: corev1.PullIfNotPresent,
		Command:         []string{backup.BinaryPath},
		Args:            []string{"sync"},
		Env: append(s3EnvVars(s),
			corev1.EnvVar{Name: backup.EnvBucket, Value: s.S3Bucket},
			corev1.EnvVar{Name: backup.EnvPrefix, Value: "workspaces/" + podName},
			corev1.EnvVar{Name: backup.EnvDir, Value: "/data"},
			corev1.EnvVar{Name: backup.EnvInterval, Value: strconv.Itoa(interval)},
			corev1.EnvVar{Name: backup.EnvExcludes, Value: strings.Join(backup.ExcludePatterns, " ")},
		),
		Resources: resourcesOr(s.SidecarCPU, s.SidecarMemory),
		VolumeMounts: []corev1.VolumeMount{
			{Name: "data", MountPath: "/data"},
		},
	}
}

// resourcesOr builds a ResourceRequirements for the request==limit
// (Guaranteed-ish single-pod) pattern, or omits the block when no sizing
// was configured. The numbers themselves come from the deployment layer
// (Helm values -> controller env), never from compiled-in defaults.
func resourcesOr(cpu, mem resource.Quantity) corev1.ResourceRequirements {
	rr := corev1.ResourceRequirements{
		Requests: corev1.ResourceList{},
		Limits:   corev1.ResourceList{},
	}
	if !cpu.IsZero() {
		rr.Requests[corev1.ResourceCPU] = cpu
		rr.Limits[corev1.ResourceCPU] = cpu
	}
	if !mem.IsZero() {
		rr.Requests[corev1.ResourceMemory] = mem
		rr.Limits[corev1.ResourceMemory] = mem
	}
	if len(rr.Requests) == 0 {
		return corev1.ResourceRequirements{}
	}
	return rr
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
	return vols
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

	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:        r.Name,
			Namespace:   s.Namespace,
			Labels:      r.Labels,
			Annotations: r.Annotations,
		},
		Spec: corev1.PodSpec{
			RestartPolicy: corev1.RestartPolicyAlways,
			InitContainers: []corev1.Container{
				preflightContainer(s, r),
			},
			Containers:       containers,
			Volumes:          volumes(s),
			ImagePullSecrets: pullSecrets,
		},
	}
}
