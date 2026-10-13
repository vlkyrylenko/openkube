package main

import (
	"testing"
	"time"

	"github.com/vlkyrylenko/openkube/internal/backup"
)

func TestParseDefaults(t *testing.T) {
	t.Setenv(backup.EnvBucket, "bkt")
	cfg, mode, err := parse(nil)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if mode != "sync" || cfg.Dir != "/data" || cfg.Bucket != "bkt" ||
		cfg.Interval != 300*time.Second || cfg.Guard != backup.DefaultGuardFile {
		t.Fatalf("unexpected cfg: %+v mode=%s", cfg, mode)
	}
}

func TestParseFlagsBeatEnv(t *testing.T) {
	t.Setenv(backup.EnvBucket, "env-bucket")
	t.Setenv(backup.EnvPrefix, "env-prefix")
	t.Setenv(backup.EnvInterval, "60")
	cfg, mode, err := parse([]string{"once", "-bucket", "flag-bucket", "-interval", "5s"})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if mode != "once" || cfg.Bucket != "flag-bucket" || cfg.Prefix != "env-prefix" ||
		cfg.Interval != 5*time.Second {
		t.Fatalf("unexpected cfg: %+v mode=%s", cfg, mode)
	}
}

func TestParseExcludesFromEnv(t *testing.T) {
	t.Setenv(backup.EnvBucket, "bkt")
	t.Setenv(backup.EnvExcludes, "worktrees/* node_modules/* *.env")
	cfg, _, err := parse(nil)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(cfg.Excludes) != 3 || cfg.Excludes[2] != "*.env" {
		t.Fatalf("bad excludes: %#v", cfg.Excludes)
	}
}

func TestParseTrailingPositionalMode(t *testing.T) {
	t.Setenv(backup.EnvBucket, "bkt")
	_, mode, err := parse([]string{"-bucket", "bkt", "restore"})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if mode != "restore" {
		t.Fatalf("flags-then-mode form not honored: %s", mode)
	}
}

func TestParseRejects(t *testing.T) {
	t.Setenv(backup.EnvBucket, "bkt")
	if _, _, err := parse([]string{"bogus"}); err == nil {
		t.Fatal("unknown mode must fail")
	}
	if _, _, err := parse([]string{"sync", "-bucket", "b", "twice", "args"}); err == nil {
		t.Fatal("extra positionals must fail")
	}
	if _, _, err := parse([]string{"sync", "-bucket", "b", "-interval", "0s"}); err == nil {
		t.Fatal("zero interval must fail")
	}
	t.Setenv(backup.EnvBucket, "")
	if _, _, err := parse(nil); err == nil {
		t.Fatal("missing bucket must fail")
	}
}
