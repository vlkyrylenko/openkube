package k8s

import (
	"context"
	stderrors "errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"time"

	pluginfs "github.com/vlkyrylenko/openkube/packages/plugin"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

const (
	labelManagedBy      = "app.kubernetes.io/managed-by"
	labelWorkspaceID    = "opencode.ai/workspace-id"
	labelProjectID      = "opencode.ai/project-id"
	labelWorkspaceName  = "opencode.ai/workspace-name"
	labelResourceKind   = "opencode.ai/kind"
	kindProject         = "project"
	kindPluginSeed      = "plugin-seed"
	annotationExpiresAt = "opencode.ai/expires-at"
	annotationCreatedAt = "opencode.ai/created-at"
	managerValue        = "opencode-k8s-controller"

	// ConfigMap holding the OpenCode plugin files embedded in this binary.
	pluginConfigMapName = "openkube-plugin"
)

var nonDNS = regexp.MustCompile(`[^a-z0-9\-.]`)

// Project-related sentinel errors for API-level mapping.
var (
	ErrProjectExists   = stderrors.New("project already exists")
	ErrProjectNotFound = stderrors.New("project not found")
	ErrProjectInUse    = stderrors.New("project has attached workspaces")
)

// Config holds controller configuration.
type Config struct {
	Namespace          string
	WorkspaceHost      string
	TTLMinutes         int
	Image              string
	GatewayName        string
	GatewayNamespace   string
	GatewaySection     string
	DefaultCPU         string
	DefaultMemory      string
	S3Bucket           string
	S3Region           string
	S3SecretName       string
	S3BackupInterval   int
	ImagePullSecrets   []string
	ProviderSecretName string

	// ControllerAPIURL is the in-cluster URL of this controller's API
	// (e.g. http://opencode-k8s-controller.opencode.svc:3000). When set,
	// every workspace pod is seeded with the embedded openkube OpenCode
	// plugin (from packages/plugin, via a ConfigMap) and receives this URL
	// as OPENKUBE_HOST — so project tools and slash commands are available
	// in every opencode client: TUI, Web UI, IDE. Empty disables seeding.
	ControllerAPIURL string

	// APIToken is the static bearer token enforced on the API when set
	// (env OPENKUBE_API_TOKEN). Empty leaves the API unauthenticated.
	APIToken string
	// APITokenSecretName, when set, supplies workspace pods' OPENKUBE_API_TOKEN
	// via a required secretKeyRef (key "token") instead of writing the plain
	// value into the pod spec. The secret MUST exist in the workspace
	// namespace: pods then fail fast (CreateContainerConfigError) when it is
	// missing, instead of booting without a credential and silently 401-ing
	// every controller call.
	APITokenSecretName string
}

// Manager handles workspace lifecycle operations.
type Manager struct {
	client client.Client
	cfg    Config
}

// NewManager creates a new workspace manager.
func NewManager(c client.Client, cfg Config) *Manager {
	if cfg.Namespace == "" {
		cfg.Namespace = "opencode-workspaces"
	}
	if cfg.DefaultCPU == "" {
		cfg.DefaultCPU = "500m"
	}
	if cfg.DefaultMemory == "" {
		cfg.DefaultMemory = "512Mi"
	}
	if cfg.GatewaySection == "" {
		cfg.GatewaySection = "https"
	}
	return &Manager{client: c, cfg: cfg}
}

// EnsureNamespace creates the workspace namespace if it does not exist.
func (m *Manager) EnsureNamespace(ctx context.Context) error {
	ns := &corev1.Namespace{}
	err := m.client.Get(ctx, types.NamespacedName{Name: m.cfg.Namespace}, ns)
	if err == nil {
		return nil
	}
	if !errors.IsNotFound(err) {
		return fmt.Errorf("get namespace: %w", err)
	}
	ns = &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name: m.cfg.Namespace,
		},
	}
	return m.client.Create(ctx, ns)
}

// EnsurePluginConfigMap keeps the openkube-plugin ConfigMap in sync with the
// plugin sources embedded in this controller binary, so workspace pods always
// run the plugin version that matches the controller that created them.
func (m *Manager) EnsurePluginConfigMap(ctx context.Context) error {
	data := map[string]string{}
	for _, f := range []struct{ key, path string }{
		{"index.ts", "src/index.ts"},
		{"types.ts", "src/types.ts"},
		{"package.json", "pod-package.json"},
	} {
		b, err := pluginfs.Files.ReadFile(f.path)
		if err != nil {
			return fmt.Errorf("read embedded plugin file %s: %w", f.path, err)
		}
		data[f.key] = string(b)
	}

	labels := map[string]string{
		labelManagedBy:    managerValue,
		labelResourceKind: kindPluginSeed,
	}

	existing := &corev1.ConfigMap{}
	err := m.client.Get(ctx, types.NamespacedName{Name: pluginConfigMapName, Namespace: m.cfg.Namespace}, existing)
	if errors.IsNotFound(err) {
		cm := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name:      pluginConfigMapName,
				Namespace: m.cfg.Namespace,
				Labels:    labels,
			},
			Data: data,
		}
		return m.client.Create(ctx, cm)
	}
	if err != nil {
		return fmt.Errorf("get plugin configmap: %w", err)
	}
	existing.Data = data
	if existing.Labels == nil {
		existing.Labels = map[string]string{}
	}
	for k, v := range labels {
		existing.Labels[k] = v
	}
	return m.client.Update(ctx, existing)
}

func (m *Manager) labels(id string) map[string]string {
	return map[string]string{
		labelManagedBy:   managerValue,
		labelWorkspaceID: id,
	}
}

func (m *Manager) expiresAt() string {
	if m.cfg.TTLMinutes == 0 {
		return ""
	}
	return time.Now().Add(time.Duration(m.cfg.TTLMinutes) * time.Minute).UTC().Format(time.RFC3339)
}

// SanitizeName converts an ID to a valid Kubernetes name.
func SanitizeName(id string) string {
	s := strings.ToLower(id)
	s = nonDNS.ReplaceAllString(s, "-")
	s = strings.Trim(s, "-")
	s = strings.ReplaceAll(s, "..", ".")
	for strings.Contains(s, "--") {
		s = strings.ReplaceAll(s, "--", "-")
	}
	if s == "" {
		s = "ws"
	}
	return s
}

// CreateWorkspaceInput is the internal input for CreateWorkspace.
type CreateWorkspaceInput struct {
	ID             string
	Name           string
	ProjectID      string
	Env            map[string]string
	Image          string
	GitURL         string
	GitBranch      string
	CloneToken     string
	LocalDirectory string
	Annotations    map[string]string
	Resources      *ResourceInput
}

// ResourceInput holds per-workspace resource overrides.
type ResourceInput struct {
	CPU    string
	Memory string
}

// CreateWorkspace creates a pod, service, and HTTPRoute for a workspace.
func (m *Manager) CreateWorkspace(ctx context.Context, req *CreateWorkspaceInput) error {
	name := SanitizeName(req.ID)
	image := req.Image
	if image == "" {
		image = m.cfg.Image
	}
	if image == "" {
		image = "ghcr.io/anomalyco/opencode:latest"
	}

	labels := m.labels(req.ID)
	if req.ProjectID != "" {
		// Sanitize so the label value is always valid; raw value is kept
		// in the annotation below and preferred on reads.
		labels[labelProjectID] = SanitizeName(req.ProjectID)
	}
	annotations := map[string]string{
		annotationCreatedAt: time.Now().UTC().Format(time.RFC3339),
	}
	if req.ProjectID != "" {
		annotations[labelProjectID] = req.ProjectID
	}
	if req.Name != "" {
		annotations[labelWorkspaceName] = req.Name
	}
	if exp := m.expiresAt(); exp != "" {
		annotations[annotationExpiresAt] = exp
	}
	for k, v := range req.Annotations {
		annotations[k] = v
	}

	envVars := []corev1.EnvVar{
		{Name: "PROJECT_ID", Value: req.ProjectID},
		{Name: "OPENCODE_WORKSPACE_NAME", Value: req.Name},
		// Full HOME/XDG contract: every mutable path opencode touches must
		// live on the writable /data PVC. The toolbox image defaults these
		// to /home/opencode; setting them explicitly keeps sessions working
		// even if the pod profile ever becomes readOnlyRootFilesystem.
		{Name: "HOME", Value: "/data"},
		{Name: "XDG_DATA_HOME", Value: "/data"},
		{Name: "XDG_CONFIG_HOME", Value: "/data"},
		{Name: "XDG_STATE_HOME", Value: "/data"},
		{Name: "XDG_CACHE_HOME", Value: "/data"},
		{Name: "BROWSER", Value: "/bin/true"},
		{Name: "PATH", Value: "/data:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"},
	}
	for k, v := range req.Env {
		envVars = append(envVars, corev1.EnvVar{Name: k, Value: v})
	}

	// Add provider secret if configured. Marked optional so a missing or
	// late-provisioned secret degrades to "no provider key" instead of
	// blocking pod startup with CreateContainerConfigError.
	if m.cfg.ProviderSecretName != "" {
		envVars = append(envVars, corev1.EnvVar{
			Name: "OPENCODE_PROVIDER_SECRET",
			ValueFrom: &corev1.EnvVarSource{
				SecretKeyRef: &corev1.SecretKeySelector{
					LocalObjectReference: corev1.LocalObjectReference{Name: m.cfg.ProviderSecretName},
					Key:                  "OPENCODE_API_KEY",
					Optional:             ptrTo(true),
				},
			},
		})
	}

	// When configured, tell the plugin which controller API to talk to. The
	// plugin file itself is seeded into /data/opencode/plugins/ by the
	// seed-openkube-plugin init container below; opencode auto-loads it, so
	// project tools/commands appear in every client (TUI, Web UI, IDE) of
	// this workspace's server.
	if m.cfg.ControllerAPIURL != "" {
		envVars = append(envVars, corev1.EnvVar{Name: "OPENKUBE_HOST", Value: m.cfg.ControllerAPIURL})
		// Give the in-pod plugin a credential for the controller API. When a
		// secret name is provided the token is resolved at pod runtime (the
		// ref is NOT optional: a missing secret must block pod start rather
		// than let it boot credential-less into silent 401s) and never
		// written into the pod spec; otherwise fall back to the plain value
		// (convenient for dev, visible via `kubectl get pod -o yaml`).
		if m.cfg.APITokenSecretName != "" {
			envVars = append(envVars, corev1.EnvVar{
				Name: "OPENKUBE_API_TOKEN",
				ValueFrom: &corev1.EnvVarSource{
					SecretKeyRef: &corev1.SecretKeySelector{
						LocalObjectReference: corev1.LocalObjectReference{Name: m.cfg.APITokenSecretName},
						Key:                  "token",
					},
				},
			})
		} else if m.cfg.APIToken != "" {
			envVars = append(envVars, corev1.EnvVar{Name: "OPENKUBE_API_TOKEN", Value: m.cfg.APIToken})
		}
	}

	cpuReq, _ := resource.ParseQuantity(m.cfg.DefaultCPU)
	memReq, _ := resource.ParseQuantity(m.cfg.DefaultMemory)
	if req.Resources != nil {
		if req.Resources.CPU != "" {
			cpuReq, _ = resource.ParseQuantity(req.Resources.CPU)
		}
		if req.Resources.Memory != "" {
			memReq, _ = resource.ParseQuantity(req.Resources.Memory)
		}
	}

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
				aws s3 sync s3://` + m.cfg.S3Bucket + `/workspaces/` + name + ` /data \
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

	if req.GitURL != "" {
		cloneURL := req.GitURL
		if req.CloneToken != "" {
			parts := strings.SplitN(cloneURL, "://", 2)
			if len(parts) == 2 {
				cloneURL = fmt.Sprintf("%s://git:%s@%s", parts[0], req.CloneToken, parts[1])
			}
		}
		cloneCmd := fmt.Sprintf(`git clone "%s" .`, cloneURL)
		if req.GitBranch != "" {
			cloneCmd = fmt.Sprintf(`git clone --branch "%s" --single-branch "%s" .`, req.GitBranch, cloneURL)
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

	initWorkspaceCmd := fmt.Sprintf("mkdir -p /workspace/.git && echo '%s' > /workspace/.git/opencode", req.ProjectID)
	if req.LocalDirectory != "" {
		initWorkspaceCmd += fmt.Sprintf(" && mkdir -p \"$(dirname '%s')\" && ln -sfn /workspace '%s'",
			req.LocalDirectory, req.LocalDirectory)
	}
	initContainers = append(initContainers, corev1.Container{
		Name:         "init-workspace",
		Image:        image,
		Command:      []string{"sh", "-c"},
		Args:         []string{initWorkspaceCmd},
		VolumeMounts: []corev1.VolumeMount{{Name: "workspace", MountPath: "/workspace"}},
	})

	if m.cfg.ControllerAPIURL != "" {
		initContainers = append(initContainers, corev1.Container{
			Name:            "seed-openkube-plugin",
			Image:           image,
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
					corev1.ResourceCPU:    cpuReq,
					corev1.ResourceMemory: memReq,
				},
				Limits: corev1.ResourceList{
					corev1.ResourceCPU:    cpuReq,
					corev1.ResourceMemory: memReq,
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
					aws s3 sync /data s3://` + m.cfg.S3Bucket + `/workspaces/` + name + ` \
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

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:        name,
			Namespace:   m.cfg.Namespace,
			Labels:      labels,
			Annotations: annotations,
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

	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:        name,
			Namespace:   m.cfg.Namespace,
			Labels:      labels,
			Annotations: annotations,
		},
		Spec: corev1.ServiceSpec{
			Selector: labels,
			Ports: []corev1.ServicePort{
				{Port: 4096, TargetPort: intstr.FromInt(4096), Name: "http"},
			},
		},
	}

	hostname := fmt.Sprintf("%s.%s", name, m.cfg.WorkspaceHost)
	gwName := m.cfg.GatewayName
	gwNs := m.cfg.GatewayNamespace
	if gwNs == "" {
		gwNs = m.cfg.Namespace
	}
	sectionName := gatewayv1.SectionName(m.cfg.GatewaySection)

	httpRoute := &gatewayv1.HTTPRoute{
		ObjectMeta: metav1.ObjectMeta{
			Name:        name,
			Namespace:   m.cfg.Namespace,
			Labels:      labels,
			Annotations: annotations,
		},
		Spec: gatewayv1.HTTPRouteSpec{
			CommonRouteSpec: gatewayv1.CommonRouteSpec{
				ParentRefs: []gatewayv1.ParentReference{
					{
						Name:        gatewayv1.ObjectName(gwName),
						Namespace:   ptrTo(gatewayv1.Namespace(gwNs)),
						SectionName: &sectionName,
					},
				},
			},
			Hostnames: []gatewayv1.Hostname{
				gatewayv1.Hostname(hostname),
			},
			Rules: []gatewayv1.HTTPRouteRule{
				{
					BackendRefs: []gatewayv1.HTTPBackendRef{
						{
							BackendRef: gatewayv1.BackendRef{
								BackendObjectReference: gatewayv1.BackendObjectReference{
									Name: gatewayv1.ObjectName(name),
									Port: ptrTo(gatewayv1.PortNumber(4096)),
								},
							},
						},
					},
				},
			},
		},
	}

	created := []string{}
	cleanup := func() {
		for i := len(created) - 1; i >= 0; i-- {
			switch created[i] {
			case "HTTPRoute":
				_ = m.client.Delete(ctx, httpRoute)
			case "Service":
				_ = m.client.Delete(ctx, svc)
			case "Pod":
				_ = m.client.Delete(ctx, pod)
			}
		}
	}

	if err := m.client.Create(ctx, pod); err != nil {
		return fmt.Errorf("create pod: %w", err)
	}
	created = append(created, "Pod")

	if err := m.client.Create(ctx, svc); err != nil {
		cleanup()
		return fmt.Errorf("create service: %w", err)
	}
	created = append(created, "Service")

	if err := m.client.Create(ctx, httpRoute); err != nil {
		cleanup()
		return fmt.Errorf("create httproute: %w", err)
	}
	created = append(created, "HTTPRoute")

	slog.Info("workspace created", "id", req.ID, "name", name, "hostname", hostname)
	return nil
}

// DeleteWorkspace removes the pod, service, and HTTPRoute for a workspace.
func (m *Manager) DeleteWorkspace(ctx context.Context, id string) error {
	name := SanitizeName(id)

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: m.cfg.Namespace},
	}
	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: m.cfg.Namespace},
	}
	route := &gatewayv1.HTTPRoute{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: m.cfg.Namespace},
	}

	errs := []error{}
	if err := m.client.Delete(ctx, route); err != nil && !errors.IsNotFound(err) {
		errs = append(errs, fmt.Errorf("delete httproute: %w", err))
	}
	if err := m.client.Delete(ctx, svc); err != nil && !errors.IsNotFound(err) {
		errs = append(errs, fmt.Errorf("delete service: %w", err))
	}
	if err := m.client.Delete(ctx, pod); err != nil && !errors.IsNotFound(err) {
		errs = append(errs, fmt.Errorf("delete pod: %w", err))
	}

	if len(errs) > 0 {
		return fmt.Errorf("delete workspace %s: %v", id, errs)
	}
	slog.Info("workspace deleted", "id", id, "name", name)
	return nil
}

// WorkspaceState is the internal representation of a workspace.
type WorkspaceState struct {
	ID            string
	Name          string
	ProjectID     string
	Status        string
	URL           *string
	FailureReason *string
	CreatedAt     time.Time
}

// GetWorkspace returns the current state of a workspace.
func (m *Manager) GetWorkspace(ctx context.Context, id string) (*WorkspaceState, error) {
	name := SanitizeName(id)
	pod := &corev1.Pod{}
	err := m.client.Get(ctx, types.NamespacedName{Name: name, Namespace: m.cfg.Namespace}, pod)
	if err != nil {
		if errors.IsNotFound(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("get pod: %w", err)
	}

	status := podStatus(pod)
	var url *string
	if status == "running" {
		u := fmt.Sprintf("https://%s.%s", name, m.cfg.WorkspaceHost)
		url = &u
	}

	var failureReason *string
	if status == "failed" {
		reason := readFailureReason(pod)
		if reason != "" {
			failureReason = &reason
		}
	}

	if m.cfg.TTLMinutes > 0 && status == "running" {
		go m.bumpExpiry(context.Background(), name)
	}

	createdAt := pod.CreationTimestamp.Time
	if ann := pod.Annotations[annotationCreatedAt]; ann != "" {
		if t, err := time.Parse(time.RFC3339, ann); err == nil {
			createdAt = t
		}
	}

	return &WorkspaceState{
		ID:            id,
		Name:          firstNonEmpty(pod.Annotations[labelWorkspaceName], pod.Labels[labelWorkspaceName]),
		ProjectID:     firstNonEmpty(pod.Annotations[labelProjectID], pod.Labels[labelProjectID]),
		Status:        status,
		URL:           url,
		FailureReason: failureReason,
		CreatedAt:     createdAt,
	}, nil
}

// ListWorkspaces returns all managed workspaces.
func (m *Manager) ListWorkspaces(ctx context.Context) ([]WorkspaceState, error) {
	podList := &corev1.PodList{}
	err := m.client.List(ctx, podList,
		client.InNamespace(m.cfg.Namespace),
		client.MatchingLabels{labelManagedBy: managerValue},
	)
	if err != nil {
		return nil, fmt.Errorf("list pods: %w", err)
	}

	result := make([]WorkspaceState, 0, len(podList.Items))
	for i := range podList.Items {
		pod := &podList.Items[i]
		name := pod.Name
		id := pod.Labels[labelWorkspaceID]
		if id == "" {
			id = name
		}
		status := podStatus(pod)
		var url *string
		if status == "running" {
			u := fmt.Sprintf("https://%s.%s", name, m.cfg.WorkspaceHost)
			url = &u
		}
		var failureReason *string
		if status == "failed" {
			reason := readFailureReason(pod)
			if reason != "" {
				failureReason = &reason
			}
		}
		createdAt := pod.CreationTimestamp.Time

		result = append(result, WorkspaceState{
			ID:            id,
			Name:          firstNonEmpty(pod.Annotations[labelWorkspaceName], pod.Labels[labelWorkspaceName]),
			ProjectID:     firstNonEmpty(pod.Annotations[labelProjectID], pod.Labels[labelProjectID]),
			Status:        status,
			URL:           url,
			FailureReason: failureReason,
			CreatedAt:     createdAt,
		})
	}
	return result, nil
}

// CleanupExpired deletes workspaces past their TTL.
func (m *Manager) CleanupExpired(ctx context.Context) (int, error) {
	if m.cfg.TTLMinutes == 0 {
		return 0, nil
	}

	podList := &corev1.PodList{}
	err := m.client.List(ctx, podList,
		client.InNamespace(m.cfg.Namespace),
		client.MatchingLabels{labelManagedBy: managerValue},
	)
	if err != nil {
		return 0, fmt.Errorf("list pods: %w", err)
	}

	now := time.Now()
	deleted := 0
	for i := range podList.Items {
		pod := &podList.Items[i]
		expiresAt := pod.Annotations[annotationExpiresAt]
		if expiresAt == "" {
			continue
		}
		expTime, err := time.Parse(time.RFC3339, expiresAt)
		if err != nil {
			continue
		}
		if expTime.Before(now) {
			id := pod.Labels[labelWorkspaceID]
			if err := m.DeleteWorkspace(ctx, id); err != nil {
				slog.Error("failed to clean up expired workspace", "id", id, "error", err)
				continue
			}
			deleted++
		}
	}
	return deleted, nil
}

func (m *Manager) bumpExpiry(ctx context.Context, name string) {
	exp := m.expiresAt()
	if exp == "" {
		return
	}
	pod := &corev1.Pod{}
	err := m.client.Get(ctx, types.NamespacedName{Name: name, Namespace: m.cfg.Namespace}, pod)
	if err != nil {
		return
	}
	if pod.Annotations == nil {
		pod.Annotations = map[string]string{}
	}
	pod.Annotations[annotationExpiresAt] = exp
	if err := m.client.Update(ctx, pod); err != nil {
		slog.Warn("failed to bump expiry", "name", name, "error", err)
	}
}

func podStatus(pod *corev1.Pod) string {
	phase := pod.Status.Phase
	if phase == "" {
		return "pending"
	}
	if phase == corev1.PodPending {
		for _, cs := range pod.Status.InitContainerStatuses {
			if cs.State.Terminated != nil && cs.State.Terminated.ExitCode != 0 {
				return "failed"
			}
		}
		return "pending"
	}
	if phase == corev1.PodRunning {
		for _, cs := range pod.Status.ContainerStatuses {
			if !cs.Ready {
				return "pending"
			}
		}
		return "running"
	}
	if phase == corev1.PodFailed {
		return "failed"
	}
	if phase == corev1.PodSucceeded {
		return "terminated"
	}
	return "pending"
}

func readFailureReason(pod *corev1.Pod) string {
	for _, cs := range pod.Status.InitContainerStatuses {
		if cs.State.Terminated != nil && cs.State.Terminated.ExitCode != 0 {
			t := cs.State.Terminated
			if t.Message != "" {
				return t.Message
			}
			if t.Reason != "" {
				return t.Reason
			}
			return fmt.Sprintf("init container %q failed with exit code %d", cs.Name, t.ExitCode)
		}
	}
	for _, cs := range pod.Status.ContainerStatuses {
		if cs.State.Terminated != nil && cs.State.Terminated.ExitCode != 0 {
			t := cs.State.Terminated
			if t.Message != "" {
				return t.Message
			}
			if t.Reason != "" {
				return t.Reason
			}
			return fmt.Sprintf("container %q failed with exit code %d", cs.Name, t.ExitCode)
		}
		if cs.State.Waiting != nil && cs.State.Waiting.Reason == "CrashLoopBackOff" {
			if cs.State.Waiting.Message != "" {
				return cs.State.Waiting.Message
			}
			return "container is crash-looping"
		}
	}
	return ""
}

// ProjectState is the internal representation of a project.
type ProjectState struct {
	ID          string
	Name        string
	Description string
	CreatedAt   time.Time
}

// projectConfigMapName maps a project ID to its ConfigMap name.
func projectConfigMapName(id string) string {
	return "project-" + SanitizeName(id)
}

func projectLabels(id string) map[string]string {
	return map[string]string{
		labelManagedBy:    managerValue,
		labelProjectID:    SanitizeName(id),
		labelResourceKind: kindProject,
	}
}

// CreateProject stores a new project as a ConfigMap in the workspace namespace.
func (m *Manager) CreateProject(ctx context.Context, id, name, description string) (*ProjectState, error) {
	if id == "" {
		id = SanitizeName(name)
	}
	if SanitizeName(id) == "" {
		return nil, fmt.Errorf("project id %q is not usable as a name", id)
	}

	createdAt := time.Now().UTC()
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:        projectConfigMapName(id),
			Namespace:   m.cfg.Namespace,
			Labels:      projectLabels(id),
			Annotations: map[string]string{labelProjectID: id},
		},
		Data: map[string]string{
			"id":          id,
			"name":        name,
			"description": description,
			"createdAt":   createdAt.Format(time.RFC3339),
		},
	}

	err := m.client.Create(ctx, cm)
	if err != nil {
		if errors.IsAlreadyExists(err) {
			return nil, fmt.Errorf("project %q: %w", id, ErrProjectExists)
		}
		return nil, fmt.Errorf("create project configmap: %w", err)
	}

	slog.Info("project created", "id", id, "name", name)
	return &ProjectState{ID: id, Name: name, Description: description, CreatedAt: createdAt}, nil
}

// GetProject returns a project by ID, or nil if it does not exist.
func (m *Manager) GetProject(ctx context.Context, id string) (*ProjectState, error) {
	cm := &corev1.ConfigMap{}
	err := m.client.Get(ctx, types.NamespacedName{
		Name:      projectConfigMapName(id),
		Namespace: m.cfg.Namespace,
	}, cm)
	if err != nil {
		if errors.IsNotFound(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("get project configmap: %w", err)
	}
	return projectFromConfigMap(cm), nil
}

// ListProjects returns all managed projects.
func (m *Manager) ListProjects(ctx context.Context) ([]ProjectState, error) {
	cmList := &corev1.ConfigMapList{}
	err := m.client.List(ctx, cmList,
		client.InNamespace(m.cfg.Namespace),
		client.MatchingLabels{labelManagedBy: managerValue, labelResourceKind: kindProject},
	)
	if err != nil {
		return nil, fmt.Errorf("list project configmaps: %w", err)
	}

	result := make([]ProjectState, 0, len(cmList.Items))
	for i := range cmList.Items {
		p := projectFromConfigMap(&cmList.Items[i])
		if p != nil {
			result = append(result, *p)
		}
	}
	return result, nil
}

// DeleteProject removes a project. It refuses to delete projects that still
// have workspaces attached unless force is set.
func (m *Manager) DeleteProject(ctx context.Context, id string, force bool) error {
	if !force {
		wss, err := m.ListWorkspaces(ctx)
		if err != nil {
			return fmt.Errorf("list workspaces: %w", err)
		}
		for _, ws := range wss {
			if ws.ProjectID == id {
				return fmt.Errorf("project %q still has workspace %q attached: %w", id, ws.ID, ErrProjectInUse)
			}
		}
	}

	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: projectConfigMapName(id), Namespace: m.cfg.Namespace},
	}
	if err := m.client.Delete(ctx, cm); err != nil {
		if errors.IsNotFound(err) {
			return fmt.Errorf("project %q: %w", id, ErrProjectNotFound)
		}
		return fmt.Errorf("delete project configmap: %w", err)
	}
	slog.Info("project deleted", "id", id)
	return nil
}

// projectFromConfigMap decodes a project ConfigMap; nil when malformed.
func projectFromConfigMap(cm *corev1.ConfigMap) *ProjectState {
	id := cm.Data["id"]
	if id == "" {
		return nil
	}
	createdAt := cm.CreationTimestamp.Time
	if s := cm.Data["createdAt"]; s != "" {
		if t, err := time.Parse(time.RFC3339, s); err == nil {
			createdAt = t
		}
	}
	return &ProjectState{
		ID:          id,
		Name:        cm.Data["name"],
		Description: cm.Data["description"],
		CreatedAt:   createdAt,
	}
}

func ptrTo[T any](v T) *T {
	return &v
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}
