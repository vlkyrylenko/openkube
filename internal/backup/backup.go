// Package backup implements S3 backup/restore of workspace data directories.
//
// It is the single source of truth for two consumers that must never drift:
//
//   - the openkube-backup application (cmd/backup, image images/backup):
//     the pure logic below — config resolution, aws argv, the sync loop with
//     its SIGTERM final pass, and the guard-file restore check;
//   - the workspace pod-spec builder (internal/podspec): wires the sidecar
//     container using the Env*/BinaryPath/ExcludePatterns contract here.
//
// Keeping the contract in one package means a rename on either side breaks
// compilation, not production pods at 3am.
package backup

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Wiring contract shared with internal/podspec.
const (
	// DefaultImage runs the openkube-backup binary; built from
	// images/backup/Dockerfile by .github/workflows/build-backup.yml.
	// Deployments should pin a tag or digest (env BACKUP_IMAGE).
	DefaultImage = "ghcr.io/vlkyrylenko/openkube/backup:latest"
	// BinaryPath is where the image installs the entrypoint.
	BinaryPath = "/usr/local/bin/openkube-backup"
	// DefaultIntervalSeconds is the sync-loop period when unset.
	DefaultIntervalSeconds = 300

	EnvBucket   = "OPENKUBE_BACKUP_BUCKET"
	EnvPrefix   = "OPENKUBE_BACKUP_PREFIX"
	EnvDir      = "OPENKUBE_BACKUP_DIR"
	EnvInterval = "OPENKUBE_BACKUP_INTERVAL"
	EnvExcludes = "OPENKUBE_BACKUP_EXCLUDES"
	EnvGuard    = "OPENKUBE_BACKUP_GUARD_FILE"

	// DefaultGuardFile mirrors the preflight resume check: /data is
	// considered restorable-on-empty iff the session DB is absent.
	DefaultGuardFile = "opencode/opencode.db"
)

// ExcludePatterns is the shared aws s3 sync exclusion list. The preflight
// shell renders it into quoted --exclude flags and the sidecar receives it
// as plain argv tokens via EnvExcludes; both consume this slice, so backup
// and restore can never disagree on what counts as junk.
var ExcludePatterns = []string{
	"worktrees/*",
	"node_modules/*",
	"opencode/node_modules/*",
	"opencode/plugins/*",
	"opencode/package.json",
	"opencode/log/*",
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

// shutdownSyncTimeout bounds the final sync on SIGTERM so kubelet's default
// 30s terminationGracePeriod is never exceeded by a stuck aws call; the
// next scheduled pass catches anything it missed.
const shutdownSyncTimeout = 25 * time.Second

// Config is the resolved behavior of one backup/restore invocation.
type Config struct {
	Dir      string
	Bucket   string
	Prefix   string
	Interval time.Duration
	Excludes []string
	Guard    string
}

// ConfigFromEnv builds a Config from the Env* variables, applying defaults.
// It never errors: a missing bucket or bogus interval simply yields the
// defaults/zero values so callers (the CLI, with flag overrides) can decide
// what is actually invalid for their mode.
func ConfigFromEnv() Config {
	cfg := Config{
		Dir:      envOr(EnvDir, "/data"),
		Bucket:   os.Getenv(EnvBucket),
		Prefix:   os.Getenv(EnvPrefix),
		Guard:    envOr(EnvGuard, DefaultGuardFile),
		Interval: time.Duration(DefaultIntervalSeconds) * time.Second,
	}
	if secs, err := strconv.Atoi(os.Getenv(EnvInterval)); err == nil && secs > 0 {
		cfg.Interval = time.Duration(secs) * time.Second
	}
	cfg.Excludes = strings.Fields(os.Getenv(EnvExcludes))
	return cfg
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

// URI is the s3:// location for this config's bucket+prefix.
func (c Config) URI() string {
	if c.Prefix == "" {
		return "s3://" + c.Bucket
	}
	return "s3://" + c.Bucket + "/" + strings.Trim(c.Prefix, "/")
}

// BackupArgs assembles: aws s3 sync DIR URI [--exclude P]... --delete
func (c Config) BackupArgs() []string {
	args := append([]string{"s3", "sync", c.Dir, c.URI()}, excludeFlags(c.Excludes)...)
	return append(args, "--delete")
}

// RestoreArgs assembles: aws s3 sync URI DIR [--exclude P]...
func (c Config) RestoreArgs() []string {
	return append([]string{"s3", "sync", c.URI(), c.Dir}, excludeFlags(c.Excludes)...)
}

func excludeFlags(patterns []string) []string {
	var out []string
	for _, p := range patterns {
		out = append(out, "--exclude", p)
	}
	return out
}

// RunFunc abstracts the aws CLI invocation (argv straight to exec, no shell)
// so loop/guard logic is testable without a binary or credentials.
type RunFunc func(ctx context.Context, args []string) error

// BackupOnce runs one upload pass.
func BackupOnce(ctx context.Context, cfg Config, run RunFunc) error {
	return run(ctx, cfg.BackupArgs())
}

// RestoreOnce runs one download pass unless the guard file says the data is
// already present. Returns skipped=true when nothing was needed.
func RestoreOnce(ctx context.Context, cfg Config, run RunFunc) (skipped bool, err error) {
	if cfg.Guard != "" {
		if _, statErr := os.Stat(filepath.Join(cfg.Dir, cfg.Guard)); statErr == nil {
			return true, nil
		}
	}
	return false, run(ctx, cfg.RestoreArgs())
}

// RunLoop backs up immediately, then every interval, then one final bounded
// time on context cancellation (SIGTERM). Sync errors are logged, never
// fatal — the loop's whole job is to keep trying.
func RunLoop(ctx context.Context, cfg Config, log *slog.Logger, run RunFunc) error {
	log.Info("backup loop started", "uri", cfg.URI(), "dir", cfg.Dir, "interval", cfg.Interval.String(), "excludes", len(cfg.Excludes))
	syncFn := func(label string, useCtx context.Context) {
		if err := BackupOnce(useCtx, cfg, run); err != nil {
			log.Warn(label+" failed, will retry", "err", err)
			return
		}
		log.Info(label + " complete")
	}
	syncFn("backup", ctx)

	tick := time.NewTicker(cfg.Interval)
	defer tick.Stop()
	for {
		select {
		case <-tick.C:
			syncFn("backup", ctx)
		case <-ctx.Done():
			log.Info("shutdown signaled, running final backup")
			fresh, cancel := context.WithTimeout(context.Background(), shutdownSyncTimeout)
			defer cancel()
			syncFn("final backup", fresh)
			return nil
		}
	}
}
