//go:build linux || freebsd || openbsd || netbsd

package userdirs

import "testing"

func TestParseUserDirsLineEscapes(t *testing.T) {
	home := "/home/user"
	cases := []struct {
		line string
		ok   bool
		want string
	}{
		{`XDG_DOCUMENTS_DIR="$HOME/Documents"`, true, "/home/user/Documents"},
		{`XDG_DOCUMENTS_DIR="${HOME}/Docs"`, true, "/home/user/Docs"},
		{`XDG_DOCUMENTS_DIR="$HOME"`, false, ""},
		{`XDG_DOCUMENTS_DIR="$HOME/"`, false, ""},
		{`XDG_DOCUMENTS_DIR="$HOME/.."`, false, ""},
		{`XDG_DOCUMENTS_DIR="/"`, false, ""},
		{`XDG_DOCUMENTS_DIR="/mnt/docs"`, true, "/mnt/docs"},
	}
	for _, tc := range cases {
		_, got, ok := parseUserDirsLine(tc.line, home)
		if ok != tc.ok || (ok && got != tc.want) {
			t.Errorf("%s: got (%q,%v), want (%q,%v)", tc.line, got, ok, tc.want, tc.ok)
		}
	}
}
