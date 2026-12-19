package k8s

import (
	"context"
	"encoding/base64"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/vlkyrylenko/openkube/internal/podspec"
	workspaceconfig "github.com/vlkyrylenko/openkube/internal/workspaceconfig"
	pluginfs "github.com/vlkyrylenko/openkube/packages/plugin"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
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
	kindConfigSeed      = "config-seed"
	annotationExpiresAt = "opencode.ai/expires-at"
	annotationCreatedAt = "opencode.ai/created-at"
	managerValue        = "opencode-k8s-controller"

	// ConfigMap holding the OpenCode plugin files embedded in this binary.
	pluginConfigMapName = "openkube-plugin"

	// ConfigMap holding the OpenCode config seeded into fresh workspace
	// config dirs (primary provider "commandcode" only).
	workspaceConfigMapName = "openkube-config"
)

// Sentinel errors for request-level validation. The API layer maps these to
// 4xx responses instead of a generic 500.
var (
	ErrInvalidInput   = stderrors.New("invalid request")
	ErrWorkspaceLimit = stderrors.New("workspace limit reached")
)

// Project-related sentinel errors for API-level mapping.
var (
	ErrProjectExists   = stderrors.New("project already exists")
	ErrProjectNotFound = stderrors.New("project not found")
	ErrPairDisabled    = stderrors.New("pairing disabled: no workspace server password configured")
	ErrProjectInUse    = stderrors.New("project has attached workspaces")
)

// Config holds controller configuration.
type Config struct {
	Namespace        string
	WorkspaceHost    string
	TTLMinutes       int
	Image            string
	GatewayName      string
	GatewayNamespace string
	GatewaySection   string
	S3Bucket         string
	S3Region         string
	S3SecretName     string
	S3BackupInterval int
	// BackupImage overrides the sidecar image (env BACKUP_IMAGE).
	BackupImage        string
	ImagePullSecrets   []string
	ProviderSecretName string
	// ProviderSecretEnvKeys lists additional keys handed to workspace pods
	// as env vars from the provider secret. Each becomes an optional
	// secretKeyRef (a missing key or secret degrades to an unset var).
	ProviderSecretEnvKeys []string

	// PrimaryProvider selects the config seeded into fresh workspace config
	// dirs. Only "commandcode" is supported today; any other value (or "")
	// leaves workspaces with no seeded config file.
	PrimaryProvider string

	// SetupImage overrides the image used by the merged workspace-preflight
	// init container. It must provide a POSIX sh plus git (when cloning)
	// and the aws CLI (when S3 restore is configured). Defaults to the
	// workspace image; the openkube toolbox image ships both tools.
	SetupImage string

	// GitDepth is passed to git clone as --depth. 0 clones full history.
	GitDepth int

	// AllowedImageRegistries, when non-empty, restricts the per-request
	// image override to images under one of these registry prefixes
	// (e.g. "ghcr.io/vlkyrylenko"). An empty list allows any image — the
	// historical behavior. Setting it matters: whoever can pick the image
	// runs arbitrary code in the cluster.
	AllowedImageRegistries []string

	// MaxWorkspaces caps concurrently managed workspace pods (0 = unlimited).
	// Rejected creates surface as 429 to the API caller.
	MaxWorkspaces int

	// RunAsNonRoot is passed through to the pod builder; see
	// podspec.Settings.RunAsNonRoot. Pointer so the secure default applies
	// even when the controller env var is unset.
	RunAsNonRoot *bool

	// WorkspaceTokenMode selects what credential workspace pods receive for
	// OPENKUBE_API_TOKEN:
	//   "master" (default): the deployment-wide API token via
	//     OPENKUBE_API_TOKEN / OPENKUBE_API_TOKEN_SECRET_NAME (historical
	//     behavior — a compromised pod holds full controller access).
	//   "scoped": a per-workspace HMAC token (podspec.ScopedWorkspaceToken)
	//     that only authorizes managing its own workspace. Requires
	//     ServerPassword as the derivation key.
	WorkspaceTokenMode string

	// ControllerAPIURL is the in-cluster URL of this controller's API
	// (e.g. http://openkube-controller.<controller-namespace>.svc:3000). When set,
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

	ServerPassword string
}

// Manager handles workspace lifecycle operations.
type Manager struct {
	client   client.Client
	cfg      Config
	pairHTTP *http.Client
}

// NewManager creates a new workspace manager.
func NewManager(c client.Client, cfg Config) *Manager {
	if cfg.Namespace == "" {
		cfg.Namespace = "opencode-workspaces"
	}
	if cfg.GatewaySection == "" {
		cfg.GatewaySection = "https"
	}
	return &Manager{client: c, cfg: cfg, pairHTTP: &http.Client{Timeout: 10 * time.Second}}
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
		{"review-loop.js", "src/review-loop.js"},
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

// EnsureWorkspaceConfigMap keeps the openkube-config ConfigMap in sync with
// the embedded workspace config, so fresh workspace pods always seed the
// provider wiring that matches the controller. No-op when no primary
// provider is configured.
func (m *Manager) EnsureWorkspaceConfigMap(ctx context.Context) error {
	if m.cfg.PrimaryProvider != "commandcode" {
		return nil
	}

	if !json.Valid([]byte(workspaceconfig.CommandCode)) {
		return fmt.Errorf("embedded workspace config is not valid JSON")
	}

	labels := map[string]string{
		labelManagedBy:    managerValue,
		labelResourceKind: kindConfigSeed,
	}

	existing := &corev1.ConfigMap{}
	err := m.client.Get(ctx, types.NamespacedName{Name: workspaceConfigMapName, Namespace: m.cfg.Namespace}, existing)
	if errors.IsNotFound(err) {
		cm := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name:      workspaceConfigMapName,
				Namespace: m.cfg.Namespace,
				Labels:    labels,
			},
			Data: map[string]string{"opencode.jsonc": workspaceconfig.CommandCode},
		}
		return m.client.Create(ctx, cm)
	}
	if err != nil {
		return fmt.Errorf("get workspace config configmap: %w", err)
	}
	existing.Data = map[string]string{"opencode.jsonc": workspaceconfig.CommandCode}
	if existing.Labels == nil {
		existing.Labels = map[string]string{}
	}
	for k, v := range labels {
		existing.Labels[k] = v
	}
	return m.client.Update(ctx, existing)
}

// podSettings maps the controller Config onto the pure pod-spec builder.
func (m *Manager) podSettings() podspec.Settings {
	configMap := ""
	if m.cfg.PrimaryProvider == "commandcode" {
		configMap = workspaceConfigMapName
	}
	s := podspec.Settings{
		Namespace:        m.cfg.Namespace,
		S3Bucket:         m.cfg.S3Bucket,
		S3Region:         m.cfg.S3Region,
		S3SecretName:     m.cfg.S3SecretName,
		S3BackupInterval: m.cfg.S3BackupInterval,
		BackupImage:      m.cfg.BackupImage,
		SetupImage:       m.cfg.SetupImage,
		GitDepth:         m.cfg.GitDepth,
		ControllerAPIURL: m.cfg.ControllerAPIURL,
		PluginConfigMap:  pluginConfigMapName,
		ConfigConfigMap:  configMap,
		ImagePullSecrets: m.cfg.ImagePullSecrets,
		RunAsNonRoot:     m.cfg.RunAsNonRoot,
	}
	return s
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
	s := podspec.SanitizeWorkspaceName(id)
	if s == "" {
		s = "ws"
	}
	return s
}

func (m *Manager) routeAuthFilters(name string) []gatewayv1.HTTPRouteFilter {
	pw := podspec.WorkspaceServerPassword(m.cfg.ServerPassword, name)
	if pw == "" {
		return nil
	}
	authz := "Basic " + base64.StdEncoding.EncodeToString([]byte("opencode:"+pw))
	return []gatewayv1.HTTPRouteFilter{{
		Type: gatewayv1.HTTPRouteFilterRequestHeaderModifier,
		RequestHeaderModifier: &gatewayv1.HTTPHeaderFilter{
			Set: []gatewayv1.HTTPHeader{{
				Name:  gatewayv1.HTTPHeaderName("Authorization"),
				Value: authz,
			}},
		},
	}}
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
}

// CreateWorkspace creates a pod, service, and HTTPRoute for a workspace.
func (m *Manager) CreateWorkspace(ctx context.Context, req *CreateWorkspaceInput) error {
	if m.cfg.MaxWorkspaces > 0 {
		podList := &corev1.PodList{}
		err := m.client.List(ctx, podList,
			client.InNamespace(m.cfg.Namespace),
			client.MatchingLabels{labelManagedBy: managerValue},
		)
		if err != nil {
			return fmt.Errorf("count workspaces: %w", err)
		}
		if len(podList.Items) >= m.cfg.MaxWorkspaces {
			return fmt.Errorf("%w: %d/%d workspaces", ErrWorkspaceLimit, len(podList.Items), m.cfg.MaxWorkspaces)
		}
	}

	if req.GitURL != "" {
		u, err := url.Parse(req.GitURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return fmt.Errorf("%w: gitUrl must be an absolute http(s) URL", ErrInvalidInput)
		}
	}
	for k := range req.Env {
		if !envNameRe.MatchString(k) {
			return fmt.Errorf("%w: env var name %q must match [A-Za-z_][A-Za-z0-9_]*", ErrInvalidInput, k)
		}
	}

	name := SanitizeName(req.ID)
	image := req.Image
	if image == "" {
		image = m.cfg.Image
	}
	if image == "" {
		image = "ghcr.io/vlkyrylenko/openkube/opencode:latest"
	}
	if err := imageAllowed(image, m.cfg.AllowedImageRegistries); err != nil {
		return err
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
		// The opencode.ai/ annotation namespace is controller-managed
		// (created-at, expires-at drive TTL cleanup); request-supplied
		// keys under it would let a caller forge or clear its own expiry.
		if strings.HasPrefix(k, "opencode.ai/") {
			continue
		}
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
		// The built-in "opencode" provider resolves OPENCODE_API_KEY natively;
		// OPENCODE_PROVIDER_SECRET predates it and stays for existing consumers.
		// Both plus COMMANDCODE_API_KEY come from the same ExternalSecret-synced
		// secret and are optional for the same reason as above.
		envVars = append(envVars, corev1.EnvVar{
			Name: "OPENCODE_API_KEY",
			ValueFrom: &corev1.EnvVarSource{
				SecretKeyRef: &corev1.SecretKeySelector{
					LocalObjectReference: corev1.LocalObjectReference{Name: m.cfg.ProviderSecretName},
					Key:                  "OPENCODE_API_KEY",
					Optional:             ptrTo(true),
				},
			},
		})
		envVars = append(envVars, corev1.EnvVar{
			Name: "COMMANDCODE_API_KEY",
			ValueFrom: &corev1.EnvVarSource{
				SecretKeyRef: &corev1.SecretKeySelector{
					LocalObjectReference: corev1.LocalObjectReference{Name: m.cfg.ProviderSecretName},
					Key:                  "COMMANDCODE_API_KEY",
					Optional:             ptrTo(true),
				},
			},
		})
		for _, key := range m.cfg.ProviderSecretEnvKeys {
			if !envNameRe.MatchString(key) {
				// Same validation as request-supplied env names: a bad
				// configured key must fail workspace creation, not surface
				// later as a rejected pod spec.
				return fmt.Errorf("%w: provider env key %q must match [A-Za-z_][A-Za-z0-9_]*", ErrInvalidInput, key)
			}
			switch key {
			case "OPENCODE_PROVIDER_SECRET", "OPENCODE_API_KEY", "COMMANDCODE_API_KEY":
				continue
			}
			envVars = append(envVars, corev1.EnvVar{
				Name: key,
				ValueFrom: &corev1.EnvVarSource{
					SecretKeyRef: &corev1.SecretKeySelector{
						LocalObjectReference: corev1.LocalObjectReference{Name: m.cfg.ProviderSecretName},
						Key:                  key,
						Optional:             ptrTo(true),
					},
				},
			})
		}
	}

	// When configured, tell the plugin which controller API to talk to. The
	// plugin file itself is seeded into /data/opencode/plugins/ by the
	// workspace-preflight init container (internal/podspec); opencode auto-loads it, so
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
		if m.cfg.WorkspaceTokenMode == "scoped" {
			// Per-workspace token: a compromised pod can only read, pair,
			// or delete its own workspace — never create new ones or touch
			// other workspaces/projects. Derived locally, so no secret
			// object or secretKeyRef is involved.
			envVars = append(envVars, corev1.EnvVar{
				Name:  "OPENKUBE_API_TOKEN",
				Value: podspec.ScopedWorkspaceToken(m.cfg.ServerPassword, name),
			})
		} else if m.cfg.APITokenSecretName != "" {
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

	if pw := podspec.WorkspaceServerPassword(m.cfg.ServerPassword, name); pw != "" {
		envVars = append(envVars, corev1.EnvVar{Name: "OPENCODE_PASSWORD", Value: pw})
	}

	pod := podspec.Build(m.podSettings(), podspec.Request{
		Name:           name,
		Image:          image,
		Labels:         labels,
		Annotations:    annotations,
		Env:            envVars,
		GitURL:         req.GitURL,
		GitBranch:      req.GitBranch,
		CloneToken:     req.CloneToken,
		ProjectID:      req.ProjectID,
		LocalDirectory: req.LocalDirectory,
	})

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
					Filters: m.routeAuthFilters(name),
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

// V2 servers always use the username "opencode"; only the password varies.
func (m *Manager) PairLink(ctx context.Context, id string) (string, int, error) {
	if m.cfg.ServerPassword == "" {
		return "", 0, ErrPairDisabled
	}
	name := SanitizeName(id)
	endpoint := fmt.Sprintf("http://%s.%s.svc:4096/api/pair", name, m.cfg.Namespace)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, nil)
	if err != nil {
		return "", 0, fmt.Errorf("build pair request: %w", err)
	}
	req.SetBasicAuth("opencode", podspec.WorkspaceServerPassword(m.cfg.ServerPassword, name))
	resp, err := m.pairHTTP.Do(req)
	if err != nil {
		return "", 0, fmt.Errorf("pair request to workspace %s: %w", name, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", 0, fmt.Errorf("pair request to workspace %s: status %d", name, resp.StatusCode)
	}
	var body struct {
		Code      string `json:"code"`
		ExpiresIn int    `json:"expires_in"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return "", 0, fmt.Errorf("decode pair response: %w", err)
	}
	if body.Code == "" {
		return "", 0, fmt.Errorf("pair response for workspace %s carried no code", name)
	}
	link := fmt.Sprintf("https://%s.%s/auth/connect/%s", name, m.cfg.WorkspaceHost, body.Code)
	return link, body.ExpiresIn, nil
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

// envNameRe restricts caller-supplied env var names to POSIX identifiers.
// Anything else is rejected rather than passed through: it either fails pod
// validation late or smuggles surprising values into the container env.
var envNameRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// imageAllowed enforces the configured registry allowlist. An empty
// allowlist permits any image (historical behavior); each entry must be a
// prefix at a path boundary, so "ghcr.io/vlky" allows "ghcr.io/vlky/x:1"
// but not "ghcr.io/vlkyattacker/x".
func imageAllowed(image string, allowed []string) error {
	if len(allowed) == 0 {
		return nil
	}
	for _, reg := range allowed {
		if image == reg || strings.HasPrefix(image, reg+"/") {
			return nil
		}
	}
	return fmt.Errorf("%w: image %q is not under an allowed registry (%s)", ErrInvalidInput, image, strings.Join(allowed, ", "))
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}
