package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	neturl "net/url"
	goruntime "runtime"
	"strings"
	"time"

	"github.com/foisalislambd/openbackup/internal/version"
	wailsruntime "github.com/wailsapp/wails/v2/pkg/runtime"
)

const githubReleasesAPI = "https://api.github.com/repos/foisalislambd/openbackup/releases/latest"
const githubReleasesPage = "https://github.com/foisalislambd/openbackup/releases/latest"

// UpdateCheck is the result of asking GitHub whether a newer desktop build exists.
type UpdateCheck struct {
	Current         string `json:"current"`
	Latest          string `json:"latest"`
	UpdateAvailable bool   `json:"update_available"`
	ReleaseURL      string `json:"release_url"`
	DownloadURL     string `json:"download_url,omitempty"`
}

type githubRelease struct {
	TagName string        `json:"tag_name"`
	HTMLURL string        `json:"html_url"`
	Name    string        `json:"name"`
	Assets  []githubAsset `json:"assets"`
}

type githubAsset struct {
	Name               string `json:"name"`
	BrowserDownloadURL string `json:"browser_download_url"`
}

// CheckForUpdates compares this build to the latest GitHub Release.
func (a *App) CheckForUpdates() (UpdateCheck, error) {
	out := UpdateCheck{
		Current:    version.Version,
		ReleaseURL: githubReleasesPage,
	}

	ctx, cancel := context.WithTimeout(a.context(), 20*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, githubReleasesAPI, nil)
	if err != nil {
		return out, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "openbackup-desktop/"+version.Version)

	// Redirects stay on GitHub over HTTPS: the API endpoint is fixed, so a
	// redirect anywhere else means something is wrong in the middle.
	client := &http.Client{
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return fmt.Errorf("too many redirects")
			}
			host := strings.ToLower(req.URL.Hostname())
			if req.URL.Scheme != "https" ||
				(host != "api.github.com" && host != "github.com") {
				return fmt.Errorf("unexpected redirect to %s", req.URL.Redacted())
			}
			return nil
		},
	}
	resp, err := client.Do(req)
	if err != nil {
		return out, fmt.Errorf("could not reach GitHub: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return out, fmt.Errorf("GitHub returned HTTP %d", resp.StatusCode)
	}

	var rel githubRelease
	// A release payload is a few tens of kilobytes; cap it so a hostile or
	// broken endpoint cannot make the app buffer an unbounded body.
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&rel); err != nil {
		return out, fmt.Errorf("could not read the release list: %w", err)
	}
	if rel.TagName == "" {
		return out, fmt.Errorf("no release tag found")
	}

	out.Latest = rel.TagName
	if isTrustedReleaseURL(rel.HTMLURL) {
		out.ReleaseURL = rel.HTMLURL
	}
	if download := pickDesktopAsset(rel, goruntime.GOOS, goruntime.GOARCH); isTrustedReleaseURL(download) {
		out.DownloadURL = download
	}
	out.UpdateAvailable = versionNewer(rel.TagName, version.Version)
	return out, nil
}

// OpenUpdateDownload opens the installer download (or the releases page) in
// the browser. The URL is validated before it reaches the OS opener: anything
// the renderer passes must be an HTTPS link to this project's GitHub releases,
// so a compromised webview cannot use this binding to launch file://, smb:// or
// phishing URLs.
func (a *App) OpenUpdateDownload(url string) {
	if !isTrustedReleaseURL(url) {
		url = githubReleasesPage
	}
	wailsruntime.BrowserOpenURL(a.context(), url)
}

// isTrustedReleaseURL reports whether u points at this project's releases on
// GitHub — not just anywhere on github.com, where another repository's release
// (or a lookalike page) would also pass a host-only check.
func isTrustedReleaseURL(u string) bool {
	parsed, err := neturl.Parse(strings.TrimSpace(u))
	if err != nil || parsed.Scheme != "https" || parsed.User != nil {
		return false
	}
	host := strings.ToLower(parsed.Hostname())
	if host != "github.com" && host != "www.github.com" {
		return false
	}
	path := strings.ToLower(parsed.EscapedPath())
	return path == "/foisalislambd/openbackup/releases" ||
		strings.HasPrefix(path, "/foisalislambd/openbackup/releases/")
}

func pickDesktopAsset(rel githubRelease, goos, goarch string) string {
	want := ""
	switch {
	case goos == "windows" && goarch == "amd64":
		want = "openbackup-desktop-windows-amd64-setup.exe"
	case goos == "windows" && goarch == "arm64":
		want = "openbackup-desktop-windows-arm64-setup.exe"
	case goos == "linux" && goarch == "amd64":
		want = "openbackup-desktop-linux-amd64"
	case goos == "linux" && goarch == "arm64":
		want = "openbackup-desktop-linux-arm64"
	}
	fallback := ""
	for _, a := range rel.Assets {
		name := strings.ToLower(a.Name)
		if want != "" && name == want {
			return a.BrowserDownloadURL
		}
		if goos == "windows" && strings.Contains(name, "desktop") &&
			strings.Contains(name, "windows") && strings.HasSuffix(name, "-setup.exe") {
			fallback = a.BrowserDownloadURL
		}
		// The CLI agent (openbackup-linux-amd64) is also a dotless Linux
		// binary in the same release; only a desktop asset may stand in.
		if goos == "linux" && strings.Contains(name, "desktop") &&
			strings.Contains(name, "linux") && !strings.Contains(name, ".") {
			if fallback == "" {
				fallback = a.BrowserDownloadURL
			}
		}
	}
	return fallback
}

// versionNewer reports whether remote is a higher version than local.
// Accepts tags like v0.2.1 or 0.2.1; non-semver local builds (dev) treat any
// release as newer. A release outranks a pre-release of the same core version
// (0.6.0 > 0.6.0-beta), so a beta build is offered the final release.
func versionNewer(remote, local string) bool {
	r, rPre := parseVersionParts(remote)
	l, lPre := parseVersionParts(local)
	if r == nil {
		return false
	}
	if l == nil {
		return true
	}
	for i := 0; i < 3; i++ {
		if r[i] != l[i] {
			return r[i] > l[i]
		}
	}
	return lPre && !rPre
}

// parseVersionParts parses a semver core, reporting whether a pre-release
// suffix was present. Anything that is not plain numeric components is
// rejected rather than read as zeros, so "vX" cannot pose as version 0.0.0.
func parseVersionParts(v string) (parts []int, prerelease bool) {
	v = strings.TrimSpace(v)
	v = strings.TrimPrefix(strings.ToLower(v), "v")
	if v == "" || v == "dev" || v == "none" {
		return nil, false
	}
	if i := strings.Index(v, "+"); i >= 0 {
		v = v[:i] // build metadata does not affect precedence
	}
	if i := strings.Index(v, "-"); i >= 0 {
		prerelease = true
		v = v[:i]
	}
	fields := strings.Split(v, ".")
	if len(fields) > 3 {
		return nil, false
	}
	out := []int{0, 0, 0}
	for i, field := range fields {
		if field == "" {
			return nil, false
		}
		n := 0
		for _, c := range field {
			if c < '0' || c > '9' {
				return nil, false
			}
			n = n*10 + int(c-'0')
		}
		out[i] = n
	}
	return out, prerelease
}
