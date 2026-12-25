package httpapi

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/foisalislambd/openbackup/internal/server/config"
)

// ZIP member names must never escape the extraction directory, whatever a
// stored path contains.
func TestArchiveEntryNameCannotTraverse(t *testing.T) {
	cases := map[[2]string]string{
		{"../../etc/passwd", ""}:                 "etc/passwd",
		{`..\..\windows\evil.dll`, ""}:           "windows/evil.dll",
		{"/abs/path.txt", ""}:                    "abs/path.txt",
		{"Documents/../secret.txt", ""}:          "Documents/secret.txt",
		{"Documents/a.txt", "Documents"}:         "a.txt",
		{"Documents", "Documents"}:               "Documents",
		{"a/b/c.txt", "a"}:                       "b/c.txt",
		{"..", ""}:                               "",
		{"Documents/sub/f.txt", "Documents/sub"}: "f.txt",
	}
	for in, want := range cases {
		if got := archiveEntryName(in[0], in[1]); got != want {
			t.Errorf("archiveEntryName(%q, %q) = %q, want %q", in[0], in[1], got, want)
		}
		if strings.Contains(archiveEntryName(in[0], in[1]), "..") {
			t.Errorf("archiveEntryName(%q, %q) still contains ..", in[0], in[1])
		}
	}
}

func TestSanitizeFilenameStripsControls(t *testing.T) {
	got := sanitizeFilename("evil\r\nSet-Cookie: x.txt")
	if strings.ContainsAny(got, "\r\n:") {
		t.Fatalf("sanitizeFilename kept header-breaking characters: %q", got)
	}
	long := sanitizeFilename(strings.Repeat("é", 100))
	if len(long) > 80 {
		t.Fatalf("sanitizeFilename length %d > 80", len(long))
	}
}

// Proxy headers are honoured only when trusted, must parse as IPs, and
// X-Real-IP is never a rate-limit identity.
func TestClientIPValidation(t *testing.T) {
	s := &Server{cfg: config.Config{TrustProxy: true}}
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "10.0.0.1:1234"

	req.Header.Set("X-Forwarded-For", "1.2.3.4, 5.6.7.8")
	if got := s.clientIP(req); got != "5.6.7.8" {
		t.Errorf("right-most XFF = %q, want 5.6.7.8", got)
	}
	req.Header.Set("X-Forwarded-For", strings.Repeat("x", 5000))
	if got := s.clientIP(req); got != "10.0.0.1" {
		t.Errorf("garbage XFF = %q, want connection address", got)
	}
	req.Header.Del("X-Forwarded-For")
	req.Header.Set("X-Real-Ip", "9.9.9.9")
	if got := s.clientIP(req); got != "10.0.0.1" {
		t.Errorf("X-Real-IP honoured: %q", got)
	}

	untrusted := &Server{cfg: config.Config{TrustProxy: false}}
	req.Header.Set("X-Forwarded-For", "5.6.7.8")
	if got := untrusted.clientIP(req); got != "10.0.0.1" {
		t.Errorf("XFF honoured without TrustProxy: %q", got)
	}
}

func TestInlineSafeType(t *testing.T) {
	if inlineSafeType("text/html; charset=utf-8") {
		t.Error("HTML must not be inline-safe")
	}
	if inlineSafeType("image/svg+xml") {
		t.Error("SVG must not be inline-safe")
	}
	if !inlineSafeType("image/png") || !inlineSafeType("application/pdf") {
		t.Error("png/pdf should be inline-safe")
	}
}
