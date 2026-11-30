package backup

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

func TestConfigFromEnvDefaults(t *testing.T) {
	t.Setenv(EnvBucket, "bkt")
	cfg := ConfigFromEnv()
	if cfg.Dir != "/data" || cfg.Bucket != "bkt" ||
		cfg.Interval != 300*time.Second || cfg.Guard != DefaultGuardFile {
		t.Fatalf("unexpected defaults: %+v", cfg)
	}
	if len(cfg.Excludes) != 0 {
		t.Fatalf("excludes should start empty: %+v", cfg.Excludes)
	}
}

func TestConfigFromEnvParsesAndFallsBack(t *testing.T) {
	t.Setenv(EnvBucket, "bkt")
	t.Setenv(EnvPrefix, "workspaces/ws-1")
	t.Setenv(EnvInterval, "60")
	t.Setenv(EnvExcludes, "worktrees/* node_modules/* *.env")
	cfg := ConfigFromEnv()
	if cfg.Prefix != "workspaces/ws-1" || cfg.Interval != 60*time.Second || len(cfg.Excludes) != 3 {
		t.Fatalf("env not honored: %+v", cfg)
	}

	t.Setenv(EnvInterval, "not-a-number")
	if cfg := ConfigFromEnv(); cfg.Interval != 300*time.Second {
		t.Fatalf("bad interval should fall back to default, got %s", cfg.Interval)
	}
	t.Setenv(EnvBucket, "")
	if cfg := ConfigFromEnv(); cfg.Bucket != "" {
		t.Fatal("missing bucket must surface as empty for the caller to reject")
	}
}

func TestURI(t *testing.T) {
	c := Config{Bucket: "bkt"}
	if c.URI() != "s3://bkt" {
		t.Fatalf("no-prefix uri: %s", c.URI())
	}
	c.Prefix = "/workspaces/ws-1/"
	if c.URI() != "s3://bkt/workspaces/ws-1" {
		t.Fatalf("uri: %s", c.URI())
	}
}

func TestBackupAndRestoreArgs(t *testing.T) {
	c := Config{Dir: "/data", Bucket: "bkt", Prefix: "workspaces/ws", Excludes: []string{"a/*", "b"}}
	got := strings.Join(c.BackupArgs(), " ")
	want := "s3 sync /data s3://bkt/workspaces/ws --exclude a/* --exclude b --delete"
	if got != want {
		t.Fatalf("BackupArgs:\n got %q\nwant %q", got, want)
	}
	got = strings.Join(c.RestoreArgs(), " ")
	want = "s3 sync s3://bkt/workspaces/ws /data --exclude a/* --exclude b"
	if got != want {
		t.Fatalf("RestoreArgs:\n got %q\nwant %q", got, want)
	}
}

type recorder struct {
	mu      sync.Mutex
	calls   [][]string
	errEven error
	n       int
}

func (r *recorder) run(_ context.Context, args []string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, args)
	r.n++
	if r.errEven != nil && r.n%2 == 0 {
		return r.errEven
	}
	return nil
}

func (r *recorder) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.calls)
}

func quietLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(&strings.Builder{}, nil))
}

func TestRunLoopFinalSyncOnCancel(t *testing.T) {
	cfg := Config{Dir: "/data", Bucket: "bkt", Interval: time.Hour}
	rec := &recorder{}
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		for range 1000 {
			if rec.count() >= 1 {
				cancel()
				return
			}
			time.Sleep(time.Millisecond)
		}
	}()
	if err := RunLoop(ctx, cfg, quietLogger(), rec.run); err != nil {
		t.Fatalf("RunLoop: %v", err)
	}
	if n := rec.count(); n != 2 {
		t.Fatalf("want initial + final sync, got %d calls", n)
	}
}

func TestRunLoopSurvivesFailures(t *testing.T) {
	cfg := Config{Dir: "/data", Bucket: "bkt", Interval: 5 * time.Millisecond}
	rec := &recorder{errEven: errors.New("boom")}
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(40 * time.Millisecond)
		cancel()
	}()
	if err := RunLoop(ctx, cfg, quietLogger(), rec.run); err != nil {
		t.Fatalf("RunLoop must not abort on sync errors: %v", err)
	}
	if n := rec.count(); n < 3 {
		t.Fatalf("expected repeated retries, got %d", n)
	}
}

func TestRestoreGuard(t *testing.T) {
	dir := t.TempDir()
	cfg := Config{Dir: dir, Bucket: "bkt", Guard: DefaultGuardFile}

	rec := &recorder{}
	skipped, err := RestoreOnce(context.Background(), cfg, rec.run)
	if err != nil || skipped {
		t.Fatalf("empty dir should restore: %v %v", skipped, err)
	}
	if len(rec.calls) != 1 {
		t.Fatalf("want one restore call, got %d", len(rec.calls))
	}

	if err := os.MkdirAll(filepath.Join(dir, filepath.Dir(DefaultGuardFile)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, DefaultGuardFile), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	rec2 := &recorder{}
	skipped, err = RestoreOnce(context.Background(), cfg, rec2.run)
	if err != nil || !skipped {
		t.Fatalf("guard file should skip restore: %v %v", skipped, err)
	}
	if len(rec2.calls) != 0 {
		t.Fatal("skipped restore must not run aws")
	}
}
