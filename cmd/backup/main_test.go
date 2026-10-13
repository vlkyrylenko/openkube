package main

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestLoadConfigDefaults(t *testing.T) {
	t.Setenv(envBucket, "bkt")
	cfg, err := loadConfig(nil)
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	if cfg.mode != "sync" || cfg.dir != "/data" || cfg.bucket != "bkt" ||
		cfg.interval != 300*time.Second || cfg.guard != "opencode.db" {
		t.Fatalf("unexpected defaults: %+v", cfg)
	}
}

func TestLoadConfigFlagsBeatEnv(t *testing.T) {
	t.Setenv(envBucket, "env-bucket")
	t.Setenv(envPrefix, "env-prefix")
	t.Setenv(envInterval, "60")
	cfg, err := loadConfig([]string{"once", "-bucket", "flag-bucket", "-interval", "5"})
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	if cfg.mode != "once" || cfg.bucket != "flag-bucket" || cfg.prefix != "env-prefix" ||
		cfg.interval != 5*time.Second {
		t.Fatalf("unexpected cfg: %+v", cfg)
	}
}

func TestLoadConfigExcludesSplit(t *testing.T) {
	t.Setenv(envBucket, "bkt")
	t.Setenv(envExcludes, "worktrees/* node_modules/* *.env")
	cfg, err := loadConfig(nil)
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	if len(cfg.excludes) != 3 || cfg.excludes[2] != "*.env" {
		t.Fatalf("bad excludes: %#v", cfg.excludes)
	}
}

func TestLoadConfigRejects(t *testing.T) {
	if _, err := loadConfig([]string{"-bucket", "bkt", "bogus"}); err == nil {
		t.Fatal("unknown mode must fail")
	}
	if _, err := loadConfig(nil); err == nil {
		t.Fatal("missing bucket must fail")
	}
	t.Setenv(envBucket, "bkt")
	if _, err := loadConfig([]string{"sync", "-interval", "0"}); err == nil {
		t.Fatal("zero interval must fail")
	}
}

func TestURI(t *testing.T) {
	c := config{bucket: "bkt"}
	if c.uri() != "s3://bkt" {
		t.Fatalf("no-prefix uri: %s", c.uri())
	}
	c.prefix = "/workspaces/ws-1/"
	if c.uri() != "s3://bkt/workspaces/ws-1" {
		t.Fatalf("uri: %s", c.uri())
	}
}

func TestBackupAndRestoreArgs(t *testing.T) {
	c := config{dir: "/data", bucket: "bkt", prefix: "workspaces/ws", excludes: []string{"a/*", "b"}}
	got := strings.Join(c.backupArgs(), " ")
	want := "s3 sync /data s3://bkt/workspaces/ws --exclude a/* --exclude b --delete"
	if got != want {
		t.Fatalf("backupArgs:\n got %q\nwant %q", got, want)
	}
	got = strings.Join(c.restoreArgs(), " ")
	want = "s3 sync s3://bkt/workspaces/ws /data --exclude a/* --exclude b"
	if got != want {
		t.Fatalf("restoreArgs:\n got %q\nwant %q", got, want)
	}
}

type recorder struct {
	mu       sync.Mutex
	calls    [][]string
	errEvery error
	n        int
}

func (r *recorder) run(_ context.Context, _ config, args []string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, args)
	r.n++
	if r.errEvery != nil && r.n%2 == 0 {
		return r.errEvery
	}
	return nil
}

func quietLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(&strings.Builder{}, nil))
}

func TestRunLoopFinalSyncOnCancel(t *testing.T) {
	cfg := config{mode: "sync", dir: "/data", bucket: "bkt", interval: time.Hour}
	rec := &recorder{}
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		for range 1000 {
			rec.mu.Lock()
			done := len(rec.calls) >= 1
			rec.mu.Unlock()
			if done {
				cancel()
				return
			}
			time.Sleep(time.Millisecond)
		}
	}()
	if err := runLoop(ctx, cfg, quietLogger(), rec.run); err != nil {
		t.Fatalf("runLoop: %v", err)
	}
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if len(rec.calls) != 2 {
		t.Fatalf("want initial + final sync, got %d calls: %v", len(rec.calls), rec.calls)
	}
}

func TestRunLoopSurvivesFailures(t *testing.T) {
	cfg := config{mode: "sync", dir: "/data", bucket: "bkt", interval: 5 * time.Millisecond}
	rec := &recorder{errEvery: errors.New("boom")}
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(40 * time.Millisecond)
		cancel()
	}()
	if err := runLoop(ctx, cfg, quietLogger(), rec.run); err != nil {
		t.Fatalf("runLoop must not abort on sync errors: %v", err)
	}
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if len(rec.calls) < 3 {
		t.Fatalf("expected repeated retries, got %d", len(rec.calls))
	}
}

func TestRestoreGuard(t *testing.T) {
	dir := t.TempDir()
	cfg := config{dir: dir, bucket: "bkt", guard: "opencode.db"}

	rec := &recorder{}
	skipped, err := restoreOnce(context.Background(), cfg, rec.run)
	if err != nil || skipped {
		t.Fatalf("empty dir should restore: %v %v", skipped, err)
	}
	if len(rec.calls) != 1 {
		t.Fatalf("want one restore call, got %d", len(rec.calls))
	}

	if err := os.WriteFile(filepath.Join(dir, "opencode.db"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	rec2 := &recorder{}
	skipped, err = restoreOnce(context.Background(), cfg, rec2.run)
	if err != nil || !skipped {
		t.Fatalf("guard file should skip restore: %v %v", skipped, err)
	}
	if len(rec2.calls) != 0 {
		t.Fatal("skipped restore must not run aws")
	}
}
