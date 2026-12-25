package httpapi_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/foisalislambd/openbackup/internal/api"
	"github.com/foisalislambd/openbackup/internal/server/auth"
	"github.com/foisalislambd/openbackup/internal/server/config"
)

// OPENBACKUP_ALLOW_SIGNUP=false must close the web setup endpoint itself,
// not just hide the form in the dashboard.
func TestSetupRefusedWhenSignupDisabled(t *testing.T) {
	cfg := config.Default()
	cfg.AllowSignup = false
	h := newHarnessCfg(t, cfg)
	resp := h.do(http.MethodPost, "/api/v1/ui/setup",
		map[string]string{"email": "attacker@example.com", "password": "a-long-enough-password"}, nil)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("setup with signup disabled returned %d, want 403", resp.StatusCode)
	}
	if count, err := h.db.CountUsers(context.Background()); err != nil || count != 0 {
		t.Fatalf("users = %d, %v; want 0", count, err)
	}
}

func TestSetupRejectsInvalidEmail(t *testing.T) {
	h := newHarness(t)
	resp := h.do(http.MethodPost, "/api/v1/ui/setup",
		map[string]string{"email": "not an email@", "password": "a-long-enough-password"}, nil)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("setup with invalid email returned %d, want 400", resp.StatusCode)
	}
}

// Cookie-authenticated mutations refuse cross-site origins and non-JSON
// bodies (the two shapes a cross-site form can produce).
func TestCSRFGuard(t *testing.T) {
	h := newHarness(t)
	h.setupAccount()

	post := func(headers map[string]string, body string) int {
		req, err := http.NewRequest(http.MethodPost, h.server.URL+"/api/v1/ui/join-tokens",
			strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := h.ui.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		_, _ = io.Copy(io.Discard, resp.Body)
		return resp.StatusCode
	}

	if got := post(map[string]string{
		"Content-Type": "application/json", "Origin": "https://evil.example",
	}, `{"label":"x"}`); got != http.StatusForbidden {
		t.Fatalf("cross-site Origin returned %d, want 403", got)
	}
	if got := post(map[string]string{
		"Content-Type": "text/plain",
	}, `{"label":"x"}`); got != http.StatusUnsupportedMediaType {
		t.Fatalf("text/plain body returned %d, want 415", got)
	}
	if got := post(map[string]string{
		"Content-Type": "application/json", "Sec-Fetch-Site": "cross-site",
	}, `{"label":"x"}`); got != http.StatusForbidden {
		t.Fatalf("Sec-Fetch-Site cross-site returned %d, want 403", got)
	}
	if got := post(map[string]string{
		"Content-Type": "application/json", "Origin": h.server.URL,
	}, `{"label":"x"}`); got != http.StatusCreated {
		t.Fatalf("same-site request returned %d, want 201", got)
	}
}

func TestUnknownAPIPathIsJSON404(t *testing.T) {
	h := newHarness(t)
	resp, err := http.Get(h.server.URL + "/api/v1/ui/no-such-endpoint")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown API path returned %d, want 404", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Fatalf("unknown API path Content-Type = %q, want JSON", ct)
	}
	if cc := resp.Header.Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("API Cache-Control = %q, want no-store", cc)
	}
	if resp.Header.Get("Permissions-Policy") == "" ||
		resp.Header.Get("Cross-Origin-Opener-Policy") == "" {
		t.Fatal("missing hardening headers")
	}
	// File previews render fetched bytes from object URLs; without blob: in
	// these directives the browser blocks image/video/audio/PDF previews.
	csp := resp.Header.Get("Content-Security-Policy")
	for _, want := range []string{"img-src 'self' data: blob:", "media-src 'self' blob:", "frame-src 'self' blob:"} {
		if !strings.Contains(csp, want) {
			t.Fatalf("Content-Security-Policy %q missing %q", csp, want)
		}
	}
}

func sessionCookie(t *testing.T, h *harness) string {
	t.Helper()
	parsed, err := url.Parse(h.server.URL)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range h.ui.Jar.Cookies(parsed) {
		if c.Name == "openbackup_session" {
			return c.Value
		}
	}
	t.Fatal("no session cookie in jar")
	return ""
}

// Login rotates the session: the cookie presented at login dies, so a
// fixated or copied session cannot survive a fresh sign-in.
func TestLoginRotatesSession(t *testing.T) {
	h := newHarness(t)
	h.setupAccount()
	first := sessionCookie(t, h)

	resp := h.do(http.MethodPost, "/api/v1/ui/login",
		map[string]string{"email": "owner@example.com", "password": "a-long-enough-password"}, nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("login returned %d", resp.StatusCode)
	}
	second := sessionCookie(t, h)
	if first == second {
		t.Fatal("session cookie was not rotated at login")
	}

	req, _ := http.NewRequest(http.MethodGet, h.server.URL+"/api/v1/ui/me", nil)
	req.AddCookie(&http.Cookie{Name: "openbackup_session", Value: first})
	oldResp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer oldResp.Body.Close()
	if oldResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("pre-login session returned %d, want 401", oldResp.StatusCode)
	}
}

// A password change rotates the caller's own session too, not just others.
func TestPasswordChangeRotatesOwnSession(t *testing.T) {
	h := newHarness(t)
	h.setupAccount()
	before := sessionCookie(t, h)

	resp := h.do(http.MethodPost, "/api/v1/ui/password",
		map[string]string{"current": "a-long-enough-password", "new": "an-even-longer-password"}, nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("password change returned %d", resp.StatusCode)
	}
	after := sessionCookie(t, h)
	if before == after {
		t.Fatal("session cookie was not rotated at password change")
	}
	req, _ := http.NewRequest(http.MethodGet, h.server.URL+"/api/v1/ui/me", nil)
	req.AddCookie(&http.Cookie{Name: "openbackup_session", Value: before})
	oldResp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer oldResp.Body.Close()
	if oldResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("pre-change session returned %d, want 401", oldResp.StatusCode)
	}
}

func TestTrailingJSONAndOversizedLoginBodyRejected(t *testing.T) {
	h := newHarness(t)
	h.setupAccount()

	req, _ := http.NewRequest(http.MethodPost, h.server.URL+"/api/v1/ui/login",
		strings.NewReader(`{"email":"owner@example.com","password":"a-long-enough-password"}garbage`))
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("trailing JSON returned %d, want 400", resp.StatusCode)
	}

	big := `{"email":"owner@example.com","password":"` + strings.Repeat("x", 20000) + `"}`
	req, _ = http.NewRequest(http.MethodPost, h.server.URL+"/api/v1/ui/login", strings.NewReader(big))
	req.Header.Set("Content-Type", "application/json")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized login body returned %d, want 413", resp.StatusCode)
	}
}

// Integrity data is repository-global; a non-admin account gets neither the
// results nor the ability to trigger a run.
func TestIntegrityRequiresAdmin(t *testing.T) {
	h := newHarness(t)
	h.setupAccount()
	hash, err := auth.HashPassword("a-long-enough-password")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.db.CreateUser(context.Background(), "member@example.com", hash, false); err != nil {
		t.Fatal(err)
	}
	// Sign in as the non-admin (fresh client, no jar state from setup).
	client := &http.Client{}
	body, _ := json.Marshal(map[string]string{
		"email": "member@example.com", "password": "a-long-enough-password"})
	resp, err := client.Post(h.server.URL+"/api/v1/ui/login", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	var cookie *http.Cookie
	for _, c := range resp.Cookies() {
		if c.Name == "openbackup_session" {
			cookie = c
		}
	}
	resp.Body.Close()
	if cookie == nil {
		t.Fatal("non-admin login set no session cookie")
	}
	for _, method := range []string{http.MethodGet, http.MethodPost} {
		req, _ := http.NewRequest(method, h.server.URL+"/api/v1/ui/integrity", nil)
		req.AddCookie(cookie)
		r, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		r.Body.Close()
		if r.StatusCode != http.StatusForbidden {
			t.Fatalf("%s integrity as non-admin returned %d, want 403", method, r.StatusCode)
		}
	}
}

// A malformed enrolment must not burn the single-use join code.
func TestEnrollValidationDoesNotBurnJoinCode(t *testing.T) {
	h := newHarness(t)
	h.setupAccount()
	var invite struct {
		Code string `json:"code"`
	}
	resp := h.do(http.MethodPost, "/api/v1/ui/join-tokens", map[string]string{"label": "x"}, &invite)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("join-tokens returned %d", resp.StatusCode)
	}

	bad, _ := json.Marshal(map[string]string{
		"join_token": invite.Code, "device_name": strings.Repeat("n", 300),
		"platform": "linux", "agent_version": "test"})
	r, err := http.Post(h.server.URL+"/api/v1/agent/enroll", "application/json", bytes.NewReader(bad))
	if err != nil {
		t.Fatal(err)
	}
	r.Body.Close()
	if r.StatusCode != http.StatusBadRequest {
		t.Fatalf("oversized enrolment returned %d, want 400", r.StatusCode)
	}

	client, err := api.NewClient(h.server.URL, "")
	if err != nil {
		t.Fatal(err)
	}
	client.MaxRetries = 1
	if _, err := client.Enroll(context.Background(), api.EnrollRequest{
		JoinToken: invite.Code, DeviceName: "laptop",
		Platform: api.PlatformLinux, AgentVersion: "test",
	}); err != nil {
		t.Fatalf("join code was burned by the malformed attempt: %v", err)
	}
}

// Entry batches refuse unbounded deletion lists and unknown entry types.
func TestAddEntriesValidation(t *testing.T) {
	h := newHarness(t)
	h.setupAccount()
	client := h.enroll("laptop")
	id := openSnapshot(t, client)

	deleted := make([]string, 2001)
	for i := range deleted {
		deleted[i] = "Documents/file.txt"
	}
	if err := client.AddEntries(context.Background(), id,
		api.AddEntriesRequest{Deleted: deleted}); err == nil {
		t.Fatal("accepted 2001 deletions in one batch")
	}
	if err := client.AddEntries(context.Background(), id, api.AddEntriesRequest{
		Entries: []api.Entry{{Path: "Documents/a.txt", Type: "device-node", Size: 1}},
	}); err == nil {
		t.Fatal("accepted an unknown entry type")
	}
	if err := client.AddEntries(context.Background(), id, api.AddEntriesRequest{
		Entries: []api.Entry{{Path: "Documents/a.txt", Type: api.EntryFile, Size: -5}},
	}); err == nil {
		t.Fatal("accepted a negative entry size")
	}
}

// An encrypted snapshot's browser download fails with the documented
// encryption_required code, before any file bytes.
func TestEncryptedDownloadErrorCode(t *testing.T) {
	h := newHarness(t)
	h.setupAccount()
	var invite struct {
		Code string `json:"code"`
	}
	resp := h.do(http.MethodPost, "/api/v1/ui/join-tokens", map[string]string{"label": "x"}, &invite)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("join-tokens returned %d", resp.StatusCode)
	}
	enrollBody, _ := json.Marshal(map[string]string{
		"join_token": invite.Code, "device_name": "laptop", "platform": "linux",
		"agent_version": "test", "key_id": "key-abc"})
	r, err := http.Post(h.server.URL+"/api/v1/agent/enroll", "application/json", bytes.NewReader(enrollBody))
	if err != nil {
		t.Fatal(err)
	}
	var enrolled api.EnrollResponse
	if err := json.NewDecoder(r.Body).Decode(&enrolled); err != nil {
		t.Fatal(err)
	}
	r.Body.Close()
	client, err := api.NewClient(h.server.URL, enrolled.DeviceToken)
	if err != nil {
		t.Fatal(err)
	}
	client.MaxRetries = 1
	snapID := h.backup(client, api.SnapshotFull, "", map[string][]byte{
		"Documents/a.txt": []byte("hello"),
	}, nil)

	dl := h.do(http.MethodGet,
		"/api/v1/ui/snapshots/"+snapID+"/download?path=Documents%2Fa.txt", nil, nil)
	defer dl.Body.Close()
	if dl.StatusCode != http.StatusConflict {
		t.Fatalf("encrypted download returned %d, want 409", dl.StatusCode)
	}
	var payload api.ErrorResponse
	if err := json.NewDecoder(dl.Body).Decode(&payload); err != nil {
		t.Fatal(err)
	}
	if payload.Code != api.CodeEncryptionRequired {
		t.Fatalf("encrypted download code = %q, want %q", payload.Code, api.CodeEncryptionRequired)
	}
}

// A backed-up HTML file is never served inline on the dashboard origin.
func TestInlineDownloadOfHTMLIsAttachment(t *testing.T) {
	h := newHarness(t)
	h.setupAccount()
	client := h.enroll("laptop")
	snapID := h.backup(client, api.SnapshotFull, "", map[string][]byte{
		"Documents/evil.html": []byte("<script>alert(1)</script>"),
	}, nil)
	resp := h.do(http.MethodGet,
		"/api/v1/ui/snapshots/"+snapID+"/download?path=Documents%2Fevil.html&inline=1", nil, nil)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("download returned %d", resp.StatusCode)
	}
	if cd := resp.Header.Get("Content-Disposition"); !strings.HasPrefix(cd, "attachment") {
		t.Fatalf("Content-Disposition = %q, want attachment", cd)
	}
	if csp := resp.Header.Get("Content-Security-Policy"); csp != "sandbox" {
		t.Fatalf("Content-Security-Policy = %q, want sandbox", csp)
	}
}

// A blob corrupted after completion must fail the download cleanly, not
// stream corrupt bytes under a 200.
func TestDownloadOfCorruptBlobFailsCleanly(t *testing.T) {
	h := newHarness(t)
	h.setupAccount()
	client := h.enroll("laptop")
	snapID := h.backup(client, api.SnapshotFull, "", map[string][]byte{
		"Documents/a.txt": []byte("important contents that must not come back corrupt"),
	}, nil)
	corruptPackPayload(t, h.blobs.Location())
	resp := h.do(http.MethodGet,
		"/api/v1/ui/snapshots/"+snapID+"/download?path=Documents%2Fa.txt", nil, nil)
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("corrupt download returned 200 with %d bytes", len(body))
	}
}
