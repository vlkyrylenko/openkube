// openkube-backup is the standalone S3 backup/restore companion for opencode
// workspace pods. It replaces the inline `sh -c "while true; do aws s3 sync
// ...; sleep; done"` loop that used to be rendered into every workspace pod
// spec: configuration arrives via plain flags/env, the binary owns signal
// handling, and SIGTERM triggers one final sync so a rollout loses at most
// the delta since the last pass — which a shell sleep loop cannot promise.
//
// The binary ships in the controller image (same build, same tags) so the
// sidecar is always version-locked to the controller that created the pod.
//
// Subcommands:
//
//	sync     periodic backup loop (sidecar mode): DIR -> s3://BUCKET/PREFIX --delete
//	once     exactly one backup pass, then exit (Job/cron mode)
//	restore  one-time download s3://BUCKET/PREFIX -> DIR, skipped when the
//	         guard file already exists (resume protection, mirrors the
//	         preflight "sessions database already exists" check)
//
// Flags win over the matching OPENKUBE_BACKUP_* env vars; the env forms
// exist for pod-spec injection, the flags for helm chart `args:`.
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	envBucket   = "OPENKUBE_BACKUP_BUCKET"
	envPrefix   = "OPENKUBE_BACKUP_PREFIX"
	envDir      = "OPENKUBE_BACKUP_DIR"
	envInterval = "OPENKUBE_BACKUP_INTERVAL"
	envExcludes = "OPENKUBE_BACKUP_EXCLUDES"
	envGuard    = "OPENKUBE_BACKUP_GUARD_FILE"

	// shutdownSyncTimeout bounds the final sync on SIGTERM so kubelet's
	// terminationGracePeriod (default 30s) is never exceeded by a stuck aws
	// call; the periodic next-tick pass would catch anything it missed.
	shutdownSyncTimeout = 25 * time.Second
)

type config struct {
	mode     string
	dir      string
	bucket   string
	prefix   string
	interval time.Duration
	excludes []string
	guard    string
}

func (c config) uri() string {
	if c.prefix == "" {
		return "s3://" + c.bucket
	}
	return "s3://" + c.bucket + "/" + strings.Trim(c.prefix, "/")
}

// backupArgs assembles: aws s3 sync DIR URI [--exclude P]... --delete
func (c config) backupArgs() []string {
	args := append([]string{"s3", "sync", c.dir, c.uri()}, excludeFlags(c.excludes)...)
	return append(args, "--delete")
}

// restoreArgs assembles: aws s3 sync URI DIR [--exclude P]...
func (c config) restoreArgs() []string {
	return append([]string{"s3", "sync", c.uri(), c.dir}, excludeFlags(c.excludes)...)
}

func excludeFlags(patterns []string) []string {
	var out []string
	for _, p := range patterns {
		out = append(out, "--exclude", p)
	}
	return out
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func loadConfig(args []string) (config, error) {
	fs := flag.NewFlagSet("openkube-backup", flag.ContinueOnError)
	cfg := config{}
	fs.StringVar(&cfg.dir, "dir", envOr(envDir, "/data"), "local data directory")
	fs.StringVar(&cfg.bucket, "bucket", os.Getenv(envBucket), "S3 bucket (required)")
	fs.StringVar(&cfg.prefix, "prefix", os.Getenv(envPrefix), "key prefix under the bucket")
	fs.StringVar(&cfg.guard, "guard", envOr(envGuard, "opencode.db"), "restore guard file, relative to dir")
	interval := fs.String("interval", envOr(envInterval, "300"), "sync interval in seconds")
	excludes := fs.String("excludes", os.Getenv(envExcludes), "space-separated aws s3 --exclude patterns")

	mode := "sync"
	rest := args
	if len(rest) > 0 && !strings.HasPrefix(rest[0], "-") {
		mode = rest[0]
		rest = rest[1:]
	}
	if err := fs.Parse(rest); err != nil {
		return cfg, err
	}
	// A positional after the flags is also accepted: `-bucket bkt once`.
	if fs.NArg() > 0 {
		if mode != "sync" || fs.NArg() > 1 {
			return cfg, fmt.Errorf("unexpected extra arguments: %v", fs.Args())
		}
		mode = fs.Arg(0)
	}
	switch mode {
	case "sync", "once", "restore":
	default:
		return cfg, fmt.Errorf("unknown mode %q (want sync|once|restore)", mode)
	}
	if cfg.bucket == "" {
		return cfg, fmt.Errorf("bucket required: --bucket or %s", envBucket)
	}
	secs, err := strconv.Atoi(*interval)
	if err != nil || secs <= 0 {
		return cfg, fmt.Errorf("bad interval %q: want a positive number of seconds", *interval)
	}
	cfg.mode = mode
	cfg.interval = time.Duration(secs) * time.Second
	cfg.excludes = strings.Fields(*excludes)
	return cfg, nil
}

// runFunc abstracts the aws CLI invocation so loop/guard logic is testable
// without a real binary or credentials.
type runFunc func(ctx context.Context, cfg config, args []string) error

func execAWS(ctx context.Context, cfg config, args []string) error {
	cmd := exec.CommandContext(ctx, "aws", args...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

// backupOnce runs one upload pass; errors are reported by the caller.
func backupOnce(ctx context.Context, cfg config, run runFunc) error {
	return run(ctx, cfg, cfg.backupArgs())
}

// restoreOnce runs one download pass unless the guard file says the data is
// already present. Returns skipped=true when nothing was needed.
func restoreOnce(ctx context.Context, cfg config, run runFunc) (skipped bool, err error) {
	if cfg.guard != "" {
		if _, statErr := os.Stat(filepath.Join(cfg.dir, cfg.guard)); statErr == nil {
			return true, nil
		}
	}
	return false, run(ctx, cfg, cfg.restoreArgs())
}

// runLoop backs up immediately, then every interval, then one final time on
// context cancellation (SIGTERM) with a bounded fresh context.
func runLoop(ctx context.Context, cfg config, log *slog.Logger, run runFunc) error {
	log.Info("backup loop started", "uri", cfg.uri(), "dir", cfg.dir, "interval", cfg.interval.String(), "excludes", len(cfg.excludes))
	syncFn := func(label string, useCtx context.Context) {
		if err := backupOnce(useCtx, cfg, run); err != nil {
			log.Warn(label+" failed, will retry", "err", err)
			return
		}
		log.Info(label + " complete")
	}
	syncFn("backup", ctx)

	tick := time.NewTicker(cfg.interval)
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

func main() {
	log := slog.New(slog.NewTextHandler(os.Stdout, nil))
	cfg, err := loadConfig(os.Args[1:])
	if err != nil {
		log.Error("invalid configuration", "err", err)
		os.Exit(2)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	switch cfg.mode {
	case "once":
		if err := backupOnce(ctx, cfg, execAWS); err != nil {
			log.Error("backup failed", "err", err)
			os.Exit(1)
		}
	case "restore":
		skipped, err := restoreOnce(ctx, cfg, execAWS)
		if err != nil {
			log.Error("restore failed", "err", err)
			// Non-fatal by design of the previous preflight behavior: an
			// empty bucket (first-ever start) must not block pod startup.
			os.Exit(0)
		}
		if skipped {
			log.Info("restore skipped, guard file present", "guard", filepath.Join(cfg.dir, cfg.guard))
		}
	default:
		if err := runLoop(ctx, cfg, log, execAWS); err != nil {
			log.Error("loop failed", "err", err)
			os.Exit(1)
		}
	}
}
