package logx

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
)

func TestRedactsSecrets(t *testing.T) {
	var buf bytes.Buffer
	h := slog.NewTextHandler(&buf, &slog.HandlerOptions{ReplaceAttr: redactAttr})
	log := slog.New(h)
	log.Info("enrolled", "device_token", "supersecret", "key_id", "abc123", "authorization", "Bearer xyz")
	out := buf.String()
	if strings.Contains(out, "supersecret") || strings.Contains(out, "xyz") {
		t.Fatalf("secret leaked into log: %s", out)
	}
	if !strings.Contains(out, "abc123") {
		t.Fatalf("public key_id must not be masked: %s", out)
	}
}
