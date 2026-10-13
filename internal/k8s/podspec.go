package k8s

// This file owns workspace pod-spec construction: the preflight init script,
// the opencode app container, and the S3 backup sidecar. Keep embedded shell
// here — manager.go orchestrates the workspace lifecycle and must not grow
// every time a boot-time step changes.

import (
	"fmt"
	"strconv"
	"strings"
	"text/template"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
)

// defaultBackupImage is the image running the openkube-backup sidecar when
// Config.BackupImage is unset. The binary ships in the controller image
// (same Dockerfile build), so pinning the sidecar to a controller tag keeps
// the two version-locked; deployments should set BACKUP_IMAGE to their
// digest-pinned controller tag.
const defaultBackupImage = "ghcr.io/vlkyrylenko/openkube/controller:latest"

// s3ExcludePatterns is the shared aws s3 sync exclusion list — the single
// source of truth for both consumers: the preflight shell template renders
// it into quoted --exclude flags, and the openkube-backup sidecar receives
// it as argv tokens via OPENKUBE_BACKUP_EXCLUDES. They must agree or a
// restore pulls back junk the backup deliberately skipped.
var s3ExcludePatterns = []string{
	"worktrees/*",
	"node_modules/*",
	"opencode/node_modules/*",
	"opencode/plugins/*",
	"opencode/package.json",
	"package.json",
	"bun.lock",
	"bin/*",
	".gitignore",
	"opencode.jsonc",
	"*.env",
	"*.key",
	"*.pem",
	"*.secret",
}

// preflightExcludes renders the patterns as shell-quoted aws flags,
// preserving the exact string the preflight restore command embeds.
func preflightExcludes() string {
	var b strings.Builder
	for _, p := range s3ExcludePatterns {
		fmt.Fprintf(&b, ` --exclude %q`, p)
	}
	return b.String()
}

// backupExcludesEnv is the space-separated argv form for openkube-backup
// (none of the patterns contain spaces by construction).
func backupExcludesEnv() string {
	return strings.Join(s3ExcludePatterns, " ")
}

// preflightData feeds the workspace-preflight shell template. The steps that
// actually spend time (S3 restore, git clone) are independent — they write to
// different volumes — so they run as parallel background jobs and are waited
// on before the millisecond-scale marker/seed steps. Merging the old four
// serial init containers (restore-from-s3, git-clone, init-workspace,
// seed-openkube-plugin) into this one container:
//
//   - wall-clock for the slow phase is max(restore, clone) instead of the sum,
//   - three fewer container spawns on every workspace start,
//   - zero extra image pulls, since the container runs in the workspace image
//     (the openkube toolbox ships git and the aws CLI). The alpine/git:latest
//     clone image additionally defaulted to PullAlways — a registry round
//     trip on every single pod start.
type preflightData struct {
	Clone     bool
	CloneCmd  string // fully quoted git clone command, built in Go
	Restore   bool
	Bucket    string
	Name      string // sanitized workspace name (= S3 key prefix)
	Excludes  string // shared with the backup sidecar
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

// render executes a shell template. Parsing is template.Must at init; the
// only write errors possible would come from the writer, and strings.Builder
// never fails.
func render(t *template.Template, data any) string {
	var b strings.Builder
	_ = t.Execute(&b, data)
	return b.String()
}

func (m *Manager) restoreEnabled() bool {
	return m.cfg.S3Bucket != "" && m.cfg.S3SecretName != ""
}

// s3EnvVars returns the AWS credentials env used by both preflight and the
// backup sidecar, or nil when S3 restore is not configured.
func (m *Manager) s3EnvVars() []corev1.EnvVar {
	if !m.restoreEnabled() {
		return nil
	}
	return []corev1.EnvVar{
		{Name: "AWS_ACCESS_KEY_ID", ValueFrom: &corev1.EnvVarSource{
			SecretKeyRef: &corev1.SecretKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{Name: m.cfg.S3SecretName},
				Key:                  "access_key_id",
			},
		}},
		{Name: "AWS_SECRET_ACCESS_KEY", ValueFrom: &corev1.EnvVarSource{
			SecretKeyRef: &corev1.SecretKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{Name: m.cfg.S3SecretName},
				Key:                  "secret_access_key",
			},
		}},
		{Name: "AWS_DEFAULT_REGION", Value: m.cfg.S3Region},
	}
}

// workspacePreflightContainer builds the single merged init container that
// runs before the opencode server: parallel restore + clone, then the
// workspace marker and plugin seed.
func (m *Manager) workspacePreflightContainer(req *CreateWorkspaceInput, name, workspaceImage string) corev1.Container {
	setupImage := m.cfg.SetupImage
	if setupImage == "" {
		setupImage = workspaceImage
	}

	data := preflightData{
		Restore:  m.restoreEnabled(),
		Bucket:   m.cfg.S3Bucket,
		Name:     name,
		Excludes: preflightExcludes(),
		Clone:    req.GitURL != "",
		Seed:     m.cfg.ControllerAPIURL != "",
	}

	if data.Clone {
		cloneURL := req.GitURL
		if req.CloneToken != "" {
			parts := strings.SplitN(cloneURL, "://", 2)
			if len(parts) == 2 {
				cloneURL = fmt.Sprintf("%s://git:%s@%s", parts[0], req.CloneToken, parts[1])
			}
		}
		depthFlag := ""
		if m.cfg.GitDepth > 0 {
			depthFlag = fmt.Sprintf(" --depth %d", m.cfg.GitDepth)
		}
		if req.GitBranch != "" {
			data.CloneCmd = fmt.Sprintf("git clone --branch \"%s\" --single-branch%s \"%s\" .", req.GitBranch, depthFlag, cloneURL)
		} else {
			data.CloneCmd = fmt.Sprintf("git clone%s \"%s\" .", depthFlag, cloneURL)
		}
	}

	data.MarkerCmd = fmt.Sprintf("mkdir -p /workspace/.git && echo '%s' > /workspace/.git/opencode", req.ProjectID)
	if req.LocalDirectory != "" {
		data.MarkerCmd += fmt.Sprintf(" && mkdir -p \"$(dirname '%s')\" && ln -sfn /workspace '%s'",
			req.LocalDirectory, req.LocalDirectory)
	}

	env := append([]corev1.EnvVar{{Name: "GIT_TERMINAL_PROMPT", Value: "0"}}, m.s3EnvVars()...)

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

// opencodeContainer is the workspace app container.
func (m *Manager) opencodeContainer(image string, envVars []corev1.EnvVar, cpu, mem resource.Quantity) corev1.Container {
	healthProbe := corev1.ProbeHandler{
		HTTPGet: &corev1.HTTPGetAction{
			Path: "/global/health",
			Port: intstr.FromInt(4096),
		},
	}
	return corev1.Container{
		Name:    "opencode",
		Image:   image,
		Command: []string{"sh", "-c"},
		// git is preinstalled in the toolbox image, which runs as uid 65532
		// (apk would fail there and short-circuit the &&). Only fall back
		// to apk for legacy/custom root-run images that lack git.
		Args:       []string{"if ! command -v git >/dev/null 2>&1; then apk add --no-cache git || true; fi && opencode serve --hostname 0.0.0.0 --log-level DEBUG --print-logs"},
		WorkingDir: "/workspace",
		Env:        envVars,
		Ports: []corev1.ContainerPort{
			{ContainerPort: 4096, Name: "http"},
		},
		// A startup probe polling every second replaces the old
		// initialDelaySeconds=3 + period=2 readiness gate: the pod
		// reports Ready ~1s after `opencode serve` binds the port
		// instead of 3-5s, and GetWorkspace surfaces "running" that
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
		Resources: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{
				corev1.ResourceCPU:    cpu,
				corev1.ResourceMemory: mem,
			},
			Limits: corev1.ResourceList{
				corev1.ResourceCPU:    cpu,
				corev1.ResourceMemory: mem,
			},
		},
		VolumeMounts: []corev1.VolumeMount{
			{Name: "workspace", MountPath: "/workspace"},
			{Name: "data", MountPath: "/data"},
		},
	}
}

// backupSidecar periodically syncs /data back to S3 using the openkube-backup
// standalone binary (built from cmd/backup in this repo, shipped in the
// controller image so the sidecar is always version-locked to the controller
// that created the pod). No inline shell: configuration is plain env, signal
// handling and the SIGTERM final sync are the app's job.
func (m *Manager) backupSidecar(name string) corev1.Container {
	interval := m.cfg.S3BackupInterval
	if interval == 0 {
		interval = 300 // default 5 minutes
	}
	image := m.cfg.BackupImage
	if image == "" {
		image = defaultBackupImage
	}
	return corev1.Container{
		Name:            "backup-to-s3",
		Image:           image,
		ImagePullPolicy: corev1.PullIfNotPresent,
		Command:         []string{"/usr/local/bin/openkube-backup"},
		Args:            []string{"sync"},
		Env: append(m.s3EnvVars(),
			corev1.EnvVar{Name: "OPENKUBE_BACKUP_BUCKET", Value: m.cfg.S3Bucket},
			corev1.EnvVar{Name: "OPENKUBE_BACKUP_PREFIX", Value: "workspaces/" + name},
			corev1.EnvVar{Name: "OPENKUBE_BACKUP_DIR", Value: "/data"},
			corev1.EnvVar{Name: "OPENKUBE_BACKUP_INTERVAL", Value: strconv.Itoa(interval)},
			corev1.EnvVar{Name: "OPENKUBE_BACKUP_EXCLUDES", Value: backupExcludesEnv()},
		),
		Resources: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("50m"),
				corev1.ResourceMemory: resource.MustParse("128Mi"),
			},
			// openkube-backup is tiny; the memory rides on its aws CLI v2
			// child process syncing the session database.
			Limits: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("200m"),
				corev1.ResourceMemory: resource.MustParse("256Mi"),
			},
		},
		VolumeMounts: []corev1.VolumeMount{
			{Name: "data", MountPath: "/data"},
		},
	}
}

func (m *Manager) workspaceVolumes() []corev1.Volume {
	volumes := []corev1.Volume{
		{Name: "workspace", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
		{Name: "data", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
	}
	if m.cfg.ControllerAPIURL != "" {
		volumes = append(volumes, corev1.Volume{
			Name: "openkube-plugin",
			VolumeSource: corev1.VolumeSource{
				ConfigMap: &corev1.ConfigMapVolumeSource{
					LocalObjectReference: corev1.LocalObjectReference{Name: pluginConfigMapName},
				},
			},
		})
	}
	return volumes
}

// workspacePodInput bundles everything CreateWorkspace computed so
// buildWorkspacePod stays a pure constructor.
type workspacePodInput struct {
	Name        string
	Image       string
	Labels      map[string]string
	Annotations map[string]string
	Env         []corev1.EnvVar
	CPU         resource.Quantity
	Memory      resource.Quantity
	Req         *CreateWorkspaceInput
}

// buildWorkspacePod assembles the full pod: one merged preflight init
// container, the opencode server, and the backup sidecar when S3 is on.
func (m *Manager) buildWorkspacePod(in workspacePodInput) *corev1.Pod {
	containers := []corev1.Container{m.opencodeContainer(in.Image, in.Env, in.CPU, in.Memory)}
	if m.restoreEnabled() {
		containers = append(containers, m.backupSidecar(in.Name))
	}

	var pullSecrets []corev1.LocalObjectReference
	for _, s := range m.cfg.ImagePullSecrets {
		pullSecrets = append(pullSecrets, corev1.LocalObjectReference{Name: s})
	}

	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:        in.Name,
			Namespace:   m.cfg.Namespace,
			Labels:      in.Labels,
			Annotations: in.Annotations,
		},
		Spec: corev1.PodSpec{
			RestartPolicy: corev1.RestartPolicyAlways,
			InitContainers: []corev1.Container{
				m.workspacePreflightContainer(in.Req, in.Name, in.Image),
			},
			Containers:       containers,
			Volumes:          m.workspaceVolumes(),
			ImagePullSecrets: pullSecrets,
		},
	}
}
