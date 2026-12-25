package main

import "testing"

func TestVersionNewer(t *testing.T) {
	t.Parallel()
	cases := []struct {
		remote, local string
		want          bool
	}{
		{"v0.2.1", "v0.2.0", true},
		{"0.2.1", "v0.2.1", false},
		{"v0.3.0", "v0.2.9", true},
		{"v0.2.0", "v0.2.1", false},
		{"v0.2.1", "dev", true},
		{"", "v0.1.0", false},
		{"v0.2.0", "v0.2.0", false},
		{"v0.6.0", "v0.6.0-beta.1", true},
		{"v0.6.0-beta.1", "v0.6.0", false},
		{"vX.Y.Z", "v0.1.0", false},
		{"v0.2.1+build", "v0.2.0", true},
	}
	for _, tc := range cases {
		if got := versionNewer(tc.remote, tc.local); got != tc.want {
			t.Errorf("versionNewer(%q, %q) = %v, want %v", tc.remote, tc.local, got, tc.want)
		}
	}
}

func TestPickDesktopAsset(t *testing.T) {
	t.Parallel()
	rel := githubRelease{
		Assets: []githubAsset{
			{Name: "openbackup-linux-amd64", BrowserDownloadURL: "http://x/cli"},
			{Name: "openbackup-desktop-windows-amd64-setup.exe", BrowserDownloadURL: "http://x/setup"},
			{Name: "openbackup-desktop-windows-amd64.exe", BrowserDownloadURL: "http://x/portable"},
		},
	}
	if got := pickDesktopAsset(rel, "windows", "amd64"); got != "http://x/setup" {
		t.Fatalf("got %q", got)
	}
}

func TestPickDesktopAssetNeverPicksCLI(t *testing.T) {
	t.Parallel()
	rel := githubRelease{
		Assets: []githubAsset{
			{Name: "openbackup-linux-amd64", BrowserDownloadURL: "https://x/cli"},
			{Name: "openbackup-server-linux-amd64", BrowserDownloadURL: "https://x/server"},
		},
	}
	if got := pickDesktopAsset(rel, "linux", "amd64"); got != "" {
		t.Fatalf("picked %q, want no desktop asset", got)
	}
}

func TestTrustedReleaseURL(t *testing.T) {
	t.Parallel()
	good := []string{
		"https://github.com/foisalislambd/openbackup/releases/latest",
		"https://github.com/foisalislambd/openbackup/releases/download/v0.5.0/openbackup-desktop-linux-amd64",
	}
	bad := []string{
		"https://github.com/someone-else/openbackup/releases/latest",
		"https://github.com/foisalislambd/other/releases/latest",
		"https://evil.example/foisalislambd/openbackup/releases/latest",
		"http://github.com/foisalislambd/openbackup/releases/latest",
		"https://user@github.com/foisalislambd/openbackup/releases/latest",
		"file:///etc/passwd",
		"",
	}
	for _, u := range good {
		if !isTrustedReleaseURL(u) {
			t.Errorf("isTrustedReleaseURL(%q) = false, want true", u)
		}
	}
	for _, u := range bad {
		if isTrustedReleaseURL(u) {
			t.Errorf("isTrustedReleaseURL(%q) = true, want false", u)
		}
	}
}
