package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/vlkyrylenko/openkube/internal/api"
	"github.com/vlkyrylenko/openkube/internal/k8s"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/config"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

func main() {
	port := getEnv("PORT", "3000")
	namespace := getEnv("K8S_NAMESPACE", "opencode-workspaces")
	workspaceHost := getEnv("WORKSPACE_HOST", "workspaces.127.0.0.1.sslip.io")
	ttlMinutes, _ := strconv.Atoi(getEnv("WORKSPACE_TTL_MINUTES", "60"))
	defaultImage := getEnv("DEFAULT_IMAGE", "ghcr.io/vlkyrylenko/openkube/opencode:latest")
	gatewayName := getEnv("GATEWAY_NAME", "gateway")
	gatewayNamespace := getEnv("GATEWAY_NAMESPACE", "gateway-system")
	gatewaySection := getEnv("GATEWAY_SECTION", "https")
	s3Bucket := getEnv("S3_BUCKET", "")
	s3Region := getEnv("S3_REGION", "ca-central-1")
	s3SecretName := getEnv("S3_SECRET_NAME", "")
	s3BackupInterval, _ := strconv.Atoi(getEnv("S3_BACKUP_INTERVAL", "300"))
	imagePullSecrets := getEnvList("IMAGE_PULL_SECRETS")
	providerSecretName := getEnv("PROVIDER_SECRET_NAME", "")
	providerSecretEnvKeys := getEnvList("PROVIDER_SECRET_ENV_KEYS")
	controllerAPIURL := getEnv("CONTROLLER_API_URL", "")
	apiToken := getEnv("OPENKUBE_API_TOKEN", "")
	apiTokenSecretName := getEnv("OPENKUBE_API_TOKEN_SECRET_NAME", "")
	setupImage := getEnv("WORKSPACE_SETUP_IMAGE", "")
	primaryProvider := getEnv("PRIMARY_PROVIDER", "")
	serverPassword := getEnv("WORKSPACE_SERVER_PASSWORD", "")
	backupImage := getEnv("BACKUP_IMAGE", "")
	gitDepth, err := strconv.Atoi(getEnv("WORKSPACE_GIT_DEPTH", "1"))
	if err != nil || gitDepth < 0 {
		gitDepth = 1
	}
	allowedRegistries := getEnvList("WORKSPACE_ALLOWED_IMAGE_REGISTRIES")
	maxWorkspaces, _ := strconv.Atoi(getEnv("MAX_WORKSPACES", "0"))
	runAsNonRoot := getEnv("WORKSPACE_POD_RUN_AS_NON_ROOT", "true") != "false"
	workspaceTokenMode := getEnv("OPENKUBE_WORKSPACE_TOKEN_MODE", "master")
	if workspaceTokenMode != "master" && workspaceTokenMode != "scoped" {
		slog.Error("OPENKUBE_WORKSPACE_TOKEN_MODE must be \"master\" or \"scoped\"", "got", workspaceTokenMode)
		os.Exit(1)
	}
	if workspaceTokenMode == "scoped" && serverPassword == "" {
		slog.Error("OPENKUBE_WORKSPACE_TOKEN_MODE=scoped requires WORKSPACE_SERVER_PASSWORD as the derivation key")
		os.Exit(1)
	}

	cfg := k8s.Config{
		Namespace:              namespace,
		WorkspaceHost:          workspaceHost,
		TTLMinutes:             ttlMinutes,
		Image:                  defaultImage,
		GatewayName:            gatewayName,
		GatewayNamespace:       gatewayNamespace,
		GatewaySection:         gatewaySection,
		S3Bucket:               s3Bucket,
		S3Region:               s3Region,
		S3SecretName:           s3SecretName,
		S3BackupInterval:       s3BackupInterval,
		BackupImage:            backupImage,
		ImagePullSecrets:       imagePullSecrets,
		ProviderSecretName:     providerSecretName,
		ProviderSecretEnvKeys:  providerSecretEnvKeys,
		ControllerAPIURL:       controllerAPIURL,
		APIToken:               apiToken,
		APITokenSecretName:     apiTokenSecretName,
		SetupImage:             setupImage,
		PrimaryProvider:        primaryProvider,
		GitDepth:               gitDepth,
		ServerPassword:         serverPassword,
		AllowedImageRegistries: allowedRegistries,
		MaxWorkspaces:          maxWorkspaces,
		RunAsNonRoot:           &runAsNonRoot,
		WorkspaceTokenMode:     workspaceTokenMode,
	}

	restCfg, err := config.GetConfig()
	if err != nil {
		slog.Error("failed to get kubernetes config", "error", err)
		os.Exit(1)
	}

	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		slog.Error("failed to register core v1 in scheme", "error", err)
		os.Exit(1)
	}
	if err := gatewayv1.Install(scheme); err != nil {
		slog.Error("failed to register gateway v1 in scheme", "error", err)
		os.Exit(1)
	}

	c, err := client.New(restCfg, client.Options{Scheme: scheme})
	if err != nil {
		slog.Error("failed to create kubernetes client", "error", err)
		os.Exit(1)
	}

	mgr := k8s.NewManager(c, cfg)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	if err := mgr.EnsureNamespace(ctx); err != nil {
		slog.Error("failed to ensure namespace", "error", err)
		os.Exit(1)
	}

	if controllerAPIURL != "" {
		if err := mgr.EnsurePluginConfigMap(ctx); err != nil {
			slog.Error("failed to seed openkube plugin configmap", "error", err)
			os.Exit(1)
		}
		slog.Info("workspace plugin seeding enabled", "controllerURL", controllerAPIURL)
	}

	if primaryProvider != "" {
		if err := mgr.EnsureWorkspaceConfigMap(ctx); err != nil {
			slog.Error("failed to seed openkube workspace config configmap", "error", err)
			os.Exit(1)
		}
		if primaryProvider == "commandcode" {
			slog.Info("workspace config seeding enabled", "primaryProvider", primaryProvider)
		}
	}

	if ttlMinutes > 0 {
		interval := time.Duration(max(1, ttlMinutes/10)) * time.Minute
		go func() {
			ticker := time.NewTicker(interval)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					deleted, err := mgr.CleanupExpired(ctx)
					if err != nil {
						slog.Error("cleanup failed", "error", err)
						continue
					}
					if deleted > 0 {
						slog.Info("cleaned up expired workspaces", "count", deleted)
					}
				}
			}
		}()
		slog.Info("cleanup goroutine started", "interval", interval)
	}

	server := api.NewServer(mgr, cfg, ":"+port)

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)

	go func() {
		<-sigCh
		slog.Info("shutdown signal received")
		cancel()
		if err := server.Shutdown(context.Background()); err != nil {
			slog.Error("server shutdown error", "error", err)
		}
	}()

	slog.Info("controller starting",
		"port", port,
		"namespace", namespace,
		"workspaceHost", workspaceHost,
		"ttlMinutes", ttlMinutes,
		"gateway", fmt.Sprintf("%s/%s", gatewayNamespace, gatewayName),
		"authEnabled", apiToken != "",
	)

	if err := server.ListenAndServe(); err != nil && err.Error() != "http: Server closed" {
		slog.Error("server error", "error", err)
		os.Exit(1)
	}
}

func getEnv(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func getEnvList(key string) []string {
	v := os.Getenv(key)
	if v == "" {
		return nil
	}
	parts := strings.Split(v, ",")
	result := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" {
			result = append(result, p)
		}
	}
	return result
}
