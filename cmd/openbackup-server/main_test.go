package main

import (
	"context"
	"testing"

	"github.com/foisalislambd/openbackup/internal/server/config"
)

func TestLocalURL(t *testing.T) {
	cases := map[string]string{
		":18200":          "http://localhost:18200",
		"0.0.0.0:18200":   "http://localhost:18200",
		"127.0.0.1:18099": "http://127.0.0.1:18099",
		"[::1]:18200":     "http://[::1]:18200",
		"garbage":         "http://localhost:18200",
	}
	for in, want := range cases {
		if got := localURL(in); got != want {
			t.Errorf("localURL(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestIsLoopbackAddr(t *testing.T) {
	for addr, want := range map[string]bool{
		"127.0.0.1:18200": true, "[::1]:18200": true, "localhost:18200": true,
		":18200": false, "0.0.0.0:18200": false, "192.168.1.5:18200": false,
	} {
		if got := isLoopbackAddr(addr); got != want {
			t.Errorf("isLoopbackAddr(%q) = %v, want %v", addr, got, want)
		}
	}
}

func TestRunRejectsExtraArguments(t *testing.T) {
	if err := run([]string{"version", "extra"}); err == nil {
		t.Error("version with extra argument accepted")
	}
	if err := run([]string{"--help"}); err != nil {
		t.Errorf("--help returned %v", err)
	}
	if err := runHealth([]string{"--timeout", "0s"}); err == nil {
		t.Error("health with zero timeout accepted")
	}
	if err := runHealth([]string{"--url", "ftp://example.com"}); err == nil {
		t.Error("health with non-http URL accepted")
	}
}

// A misspelled S3 TLS flag must fail at startup, not silently mean "true".
func TestOpenBlobsRejectsBadS3Config(t *testing.T) {
	t.Setenv("OPENBACKUP_S3_ENDPOINT", "minio.local:9000")
	t.Setenv("OPENBACKUP_S3_BUCKET", "backups")
	t.Setenv("OPENBACKUP_S3_ACCESS_KEY", "")
	t.Setenv("OPENBACKUP_S3_SECRET_KEY", "")
	t.Setenv("OPENBACKUP_S3_USE_SSL", "maybe")
	if _, err := openBlobs(context.Background(), config.Default()); err == nil {
		t.Fatal("OPENBACKUP_S3_USE_SSL=maybe accepted")
	}
	t.Setenv("OPENBACKUP_S3_USE_SSL", "false")
	t.Setenv("OPENBACKUP_S3_ENDPOINT", "https://minio.local:9000")
	if _, err := openBlobs(context.Background(), config.Default()); err == nil {
		t.Fatal("S3 endpoint with scheme accepted")
	}
	t.Setenv("OPENBACKUP_S3_ENDPOINT", "minio.local:9000")
	t.Setenv("OPENBACKUP_S3_BUCKET", "")
	if _, err := openBlobs(context.Background(), config.Default()); err == nil {
		t.Fatal("S3 without bucket accepted")
	}
}
