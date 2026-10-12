package k8s

// This file owns workspace pod-spec construction. manager.go orchestrates the
// workspace lifecycle; container plumbing and embedded shell live here so the
// app code does not grow every time a boot-time step changes.

import (
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
)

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

// buildWorkspacePod assembles the workspace pod.
func (m *Manager) buildWorkspacePod(in workspacePodInput) *corev1.Pod {
	initContainers := []corev1.Container{}

	// Restore session data from S3 if it doesn't exist locally
	if m.cfg.S3Bucket != "" && m.cfg.S3SecretName != "" {
		initContainers = append(initContainers, corev1.Container{
			Name:            "restore-from-s3",
			Image:           "amazon/aws-cli:latest",
			ImagePullPolicy: corev1.PullIfNotPresent,
			Command:         []string{"/bin/sh", "-c"},
			Args: []string{`
				if [ -f /data/opencode.db ]; then
					echo "Session database already exists, skipping restore"
					exit 0
				fi
				echo "Restoring session data from S3..."
				aws s3 sync s3://` + m.cfg.S3Bucket + `/workspaces/` + in.Name + ` /data \
					--exclude "worktrees/*" \
					--exclude "node_modules/*" \
					--exclude "opencode/node_modules/*" \
					--exclude "opencode/plugins/*" \
					--exclude "opencode/package.json" \
					--exclude "package.json" \
					--exclude "bun.lock" \
					--exclude "bin/*" \
					--exclude ".gitignore" \
					--exclude "opencode.jsonc" \
					--exclude "*.env" \
					--exclude "*.key" \
					--exclude "*.pem" \
					--exclude "*.secret" || echo "No data in S3 yet, continuing..."
			`},
			Env: []corev1.EnvVar{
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
			},
			VolumeMounts: []corev1.VolumeMount{
				{Name: "data", MountPath: "/data"},
			},
		})
	}

	if in.Req.GitURL != "" {
		cloneURL := in.Req.GitURL
		if in.Req.CloneToken != "" {
			parts := strings.SplitN(cloneURL, "://", 2)
			if len(parts) == 2 {
				cloneURL = fmt.Sprintf("%s://git:%s@%s", parts[0], in.Req.CloneToken, parts[1])
			}
		}
		cloneCmd := fmt.Sprintf(`git clone "%s" .`, cloneURL)
		if in.Req.GitBranch != "" {
			cloneCmd = fmt.Sprintf(`git clone --branch "%s" --single-branch "%s" .`, in.Req.GitBranch, cloneURL)
		}
		initContainers = append(initContainers, corev1.Container{
			Name:         "git-clone",
			Image:        "alpine/git:latest",
			Command:      []string{"sh", "-c"},
			Args:         []string{cloneCmd},
			WorkingDir:   "/workspace",
			Env:          []corev1.EnvVar{{Name: "GIT_TERMINAL_PROMPT", Value: "0"}},
			VolumeMounts: []corev1.VolumeMount{{Name: "workspace", MountPath: "/workspace"}},
		})
	}

	initWorkspaceCmd := fmt.Sprintf("mkdir -p /workspace/.git && echo '%s' > /workspace/.git/opencode", in.Req.ProjectID)
	if in.Req.LocalDirectory != "" {
		initWorkspaceCmd += fmt.Sprintf(" && mkdir -p \"$(dirname '%s')\" && ln -sfn /workspace '%s'",
			in.Req.LocalDirectory, in.Req.LocalDirectory)
	}
	initContainers = append(initContainers, corev1.Container{
		Name:         "init-workspace",
		Image:        in.Image,
		Command:      []string{"sh", "-c"},
		Args:         []string{initWorkspaceCmd},
		VolumeMounts: []corev1.VolumeMount{{Name: "workspace", MountPath: "/workspace"}},
	})

	if m.cfg.ControllerAPIURL != "" {
		initContainers = append(initContainers, corev1.Container{
			Name:            "seed-openkube-plugin",
			Image:           in.Image,
			ImagePullPolicy: corev1.PullIfNotPresent,
			Command:         []string{"sh", "-c"},
			// The plugin TS files come from the openkube-plugin ConfigMap,
			// which the controller keeps in sync with its own embedded copy.
			// opencode runs `bun install` against the config-dir package.json
			// at startup, so @opencode-ai/plugin resolves for the plugin.
			Args: []string{`
				set -e
				mkdir -p /data/opencode/plugins
				cp -f /seed/index.ts /data/opencode/plugins/openkube.ts
				cp -f /seed/types.ts /data/opencode/plugins/types.ts
				[ -f /data/opencode/package.json ] || cp /seed/package.json /data/opencode/package.json
			`},
			VolumeMounts: []corev1.VolumeMount{
				{Name: "data", MountPath: "/data"},
				{Name: "openkube-plugin", MountPath: "/seed", ReadOnly: true},
			},
		})
	}

	containers := []corev1.Container{
		{
			Name:    "opencode",
			Image:   in.Image,
			Command: []string{"sh", "-c"},
			// git is preinstalled in the toolbox image, which runs as uid 65532
			// (apk would fail there and short-circuit the &&). Only fall back
			// to apk for legacy/custom root-run images that lack git.
			Args:       []string{"if ! command -v git >/dev/null 2>&1; then apk add --no-cache git || true; fi && opencode serve --hostname 0.0.0.0 --log-level DEBUG --print-logs"},
			WorkingDir: "/workspace",
			Env:        in.Env,
			Ports: []corev1.ContainerPort{
				{ContainerPort: 4096, Name: "http"},
			},
			ReadinessProbe: &corev1.Probe{
				ProbeHandler: corev1.ProbeHandler{
					HTTPGet: &corev1.HTTPGetAction{
						Path: "/global/health",
						Port: intstr.FromInt(4096),
					},
				},
				InitialDelaySeconds: 3,
				PeriodSeconds:       2,
				FailureThreshold:    3,
			},
			Resources: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceCPU:    in.CPU,
					corev1.ResourceMemory: in.Memory,
				},
				Limits: corev1.ResourceList{
					corev1.ResourceCPU:    in.CPU,
					corev1.ResourceMemory: in.Memory,
				},
			},
			VolumeMounts: []corev1.VolumeMount{
				{Name: "workspace", MountPath: "/workspace"},
				{Name: "data", MountPath: "/data"},
			},
		},
	}

	// Add S3 backup sidecar if configured
	if m.cfg.S3Bucket != "" && m.cfg.S3SecretName != "" {
		backupInterval := m.cfg.S3BackupInterval
		if backupInterval == 0 {
			backupInterval = 300 // default 5 minutes
		}
		containers = append(containers, corev1.Container{
			Name:            "backup-to-s3",
			Image:           "amazon/aws-cli:latest",
			ImagePullPolicy: corev1.PullIfNotPresent,
			Command:         []string{"/bin/sh", "-c"},
			Args: []string{`
				echo "Starting backup sidecar (interval: ` + fmt.Sprintf("%d", backupInterval) + `s)"
				while true; do
					echo "Backing up session data to S3..."
					aws s3 sync /data s3://` + m.cfg.S3Bucket + `/workspaces/` + in.Name + ` \
						--exclude "worktrees/*" \
						--exclude "node_modules/*" \
						--exclude "opencode/node_modules/*" \
						--exclude "opencode/plugins/*" \
						--exclude "opencode/package.json" \
						--exclude "package.json" \
						--exclude "bun.lock" \
						--exclude "bin/*" \
						--exclude ".gitignore" \
						--exclude "opencode.jsonc" \
						--exclude "*.env" \
						--exclude "*.key" \
						--exclude "*.pem" \
						--exclude "*.secret" \
						--delete || echo "Backup failed, will retry"
					echo "Backup complete, sleeping for ` + fmt.Sprintf("%d", backupInterval) + `s"
					sleep ` + fmt.Sprintf("%d", backupInterval) + `
				done
			`},
			Env: []corev1.EnvVar{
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
			},
			Resources: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("50m"),
					corev1.ResourceMemory: resource.MustParse("64Mi"),
				},
				Limits: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("200m"),
					corev1.ResourceMemory: resource.MustParse("128Mi"),
				},
			},
			VolumeMounts: []corev1.VolumeMount{
				{Name: "data", MountPath: "/data"},
			},
		})
	}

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

	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:        in.Name,
			Namespace:   m.cfg.Namespace,
			Labels:      in.Labels,
			Annotations: in.Annotations,
		},
		Spec: corev1.PodSpec{
			RestartPolicy:  corev1.RestartPolicyAlways,
			InitContainers: initContainers,
			Containers:     containers,
			Volumes:        volumes,
			ImagePullSecrets: func() []corev1.LocalObjectReference {
				if len(m.cfg.ImagePullSecrets) == 0 {
					return nil
				}
				secrets := make([]corev1.LocalObjectReference, len(m.cfg.ImagePullSecrets))
				for i, s := range m.cfg.ImagePullSecrets {
					secrets[i] = corev1.LocalObjectReference{Name: s}
				}
				return secrets
			}(),
		},
	}
}
