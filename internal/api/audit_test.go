package api

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/foisalislambd/openbackup/internal/hash"
)

func TestNewClientRejectsBadURLs(t *testing.T) {
	for _, u := range []string{
		"https://user:pass@example.com",
		"https://example.com/?x=1",
		"https://example.com/#frag",
		"https://",
		"ftp://example.com",
	} {
		if _, err := NewClient(u, "tok"); err == nil {
			t.Errorf("NewClient(%q) must fail", u)
		}
	}
	if _, err := NewClient("https://example.com/prefix/", "tok"); err != nil {
		t.Errorf("path prefix must be allowed: %v", err)
	}
}

func TestClientRefusesCrossHostRedirect(t *testing.T) {
	var leaked string
	evil := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		leaked = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusOK)
	}))
	defer evil.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, evil.URL+"/steal", http.StatusTemporaryRedirect)
	}))
	defer srv.Close()
	c, err := NewClient(srv.URL, "device-secret")
	if err != nil {
		t.Fatal(err)
	}
	c.MaxRetries = 1
	if err := c.Health(context.Background()); err == nil {
		t.Fatal("cross-host redirect must be refused")
	}
	if leaked != "" {
		t.Fatalf("device token leaked to redirect target: %q", leaked)
	}
}

func TestRetryAfterClamped(t *testing.T) {
	resp := &http.Response{
		StatusCode: 429,
		Status:     "429 Too Many Requests",
		Header:     http.Header{"Retry-After": []string{"999999999"}},
		Body:       http.NoBody,
	}
	e := parseError(resp)
	if e.RetryAfter <= 0 || e.RetryAfter > 5*time.Minute {
		t.Fatalf("RetryAfter = %v, want clamped to <=5m", e.RetryAfter)
	}
	resp.Header.Set("Retry-After", "-50")
	if e := parseError(resp); e.RetryAfter != 0 {
		t.Fatalf("negative RetryAfter = %v", e.RetryAfter)
	}
}

func TestBatchValidation(t *testing.T) {
	good := ChunkBlob{Digest: hash.Sum([]byte("a")), PlainLen: 1, Blob: []byte{1, 2, 3}}
	var buf bytes.Buffer
	if err := WriteChunkBatch(&buf, []ChunkBlob{good, {Digest: "nope", PlainLen: 1, Blob: []byte{1}}}); err == nil {
		t.Fatal("invalid digest in batch must fail")
	}
	if buf.Len() != 0 {
		t.Fatal("nothing may be written when validation fails")
	}
	if err := WriteChunkBatch(&buf, []ChunkBlob{{Digest: good.Digest, PlainLen: -1, Blob: []byte{1}}}); err == nil {
		t.Fatal("negative PlainLen must fail")
	}
	if _, err := ReadChunkBatch(strings.NewReader("OBB1\x00"), 0); err == nil {
		t.Fatal("non-positive limit must fail")
	}
	if _, err := ReadChunkBatch(strings.NewReader("OBB1\x00"), -5); err == nil {
		t.Fatal("negative limit must fail")
	}
}

func TestPutChunkValidation(t *testing.T) {
	c, err := NewClient("https://example.com", "tok")
	if err != nil {
		t.Fatal(err)
	}
	if err := c.PutChunk(context.Background(), hash.Sum([]byte("a")), nil, 1); err == nil {
		t.Fatal("empty blob must fail before any request")
	}
	if err := c.PutChunk(context.Background(), hash.Sum([]byte("a")), []byte{1}, -1); err == nil {
		t.Fatal("negative plainLen must fail")
	}
	if _, err := c.MissingChunks(context.Background(), []string{"zz"}); err == nil {
		t.Fatal("invalid digest must fail")
	}
}
