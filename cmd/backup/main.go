// openkube-backup is the standalone S3 backup/restore companion for opencode
// workspace data volumes, built as its own image (images/backup/Dockerfile)
// so its release cadence is decoupled from the controller.
//
// All logic lives in internal/backup (shared contract with the pod-spec
// builder); this binary only resolves flags/env, wires signals and picks a
// subcommand:
//
//	sync     periodic backup loop (sidecar mode) — bounded final sync on SIGTERM
//	once     exactly one backup pass, then exit (Job/cron mode)
//	restore  one-time download, skipped when the guard file already exists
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
	"strings"
	"syscall"

	"github.com/vlkyrylenko/openkube/internal/backup"
)

func main() {
	log := slog.New(slog.NewTextHandler(os.Stdout, nil))
	cfg, mode, err := parse(os.Args[1:])
	if err != nil {
		log.Error("invalid configuration", "err", err)
		os.Exit(2)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	run := backup.RunFunc(func(ctx context.Context, args []string) error {
		cmd := exec.CommandContext(ctx, "aws", args...)
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		return cmd.Run()
	})

	switch mode {
	case "once":
		if err := backup.BackupOnce(ctx, cfg, run); err != nil {
			log.Error("backup failed", "err", err)
			os.Exit(1)
		}
	case "restore":
		skipped, err := backup.RestoreOnce(ctx, cfg, run)
		if err != nil {
			// Non-fatal by design (matches the old preflight): an empty
			// bucket on the first-ever start must not block pod startup.
			log.Warn("restore failed, continuing", "err", err)
			return
		}
		if skipped {
			log.Info("restore skipped, guard file present", "guard", filepath.Join(cfg.Dir, cfg.Guard))
		}
	default:
		if err := backup.RunLoop(ctx, cfg, log, run); err != nil {
			log.Error("loop failed", "err", err)
			os.Exit(1)
		}
	}
}

// parse resolves mode + config: env first (backup.ConfigFromEnv), then
// flag overrides on top.
func parse(args []string) (backup.Config, string, error) {
	mode := "sync"
	rest := args
	if len(rest) > 0 && !strings.HasPrefix(rest[0], "-") {
		mode = rest[0]
		rest = rest[1:]
	}

	base := backup.ConfigFromEnv()

	fs := flag.NewFlagSet("openkube-backup", flag.ContinueOnError)
	dir := fs.String("dir", base.Dir, "local data directory")
	bucket := fs.String("bucket", base.Bucket, "S3 bucket (required)")
	prefix := fs.String("prefix", base.Prefix, "key prefix under the bucket")
	guard := fs.String("guard", base.Guard, "restore guard file, relative to dir")
	interval := fs.Duration("interval", base.Interval, "sync interval (e.g. 5m, 300s)")
	excludes := fs.String("excludes", strings.Join(base.Excludes, " "), "space-separated aws s3 --exclude patterns")
	if err := fs.Parse(rest); err != nil {
		return base, mode, err
	}
	if fs.NArg() > 0 {
		if mode != "sync" || fs.NArg() > 1 {
			return base, mode, fmt.Errorf("unexpected extra arguments: %v", fs.Args())
		}
		mode = fs.Arg(0)
	}
	switch mode {
	case "sync", "once", "restore":
	default:
		return base, mode, fmt.Errorf("unknown mode %q (want sync|once|restore)", mode)
	}

	cfg := backup.Config{
		Dir:      *dir,
		Bucket:   *bucket,
		Prefix:   *prefix,
		Guard:    *guard,
		Interval: *interval,
		Excludes: strings.Fields(*excludes),
	}
	if cfg.Bucket == "" {
		return cfg, mode, fmt.Errorf("bucket required: --bucket or %s", backup.EnvBucket)
	}
	if cfg.Interval <= 0 {
		return cfg, mode, fmt.Errorf("interval must be positive, got %s", cfg.Interval)
	}
	return cfg, mode, nil
}
