package ignore

import (
	"strings"
	"testing"
	"time"
)

func TestPatternEscapesAndEmptySegments(t *testing.T) {
	if p := ParsePattern(`\#notes`, ""); p == nil || !p.Match("#notes", false, false) {
		t.Fatal(`\#notes must match a literal #notes`)
	}
	if p := ParsePattern(`\!important`, ""); p == nil || p.Negated() || !p.Match("!important", false, false) {
		t.Fatal(`\!important must match literally without negation`)
	}
	if p := ParsePattern("a//b", ""); p == nil || !p.Match("a/b", false, false) {
		t.Fatal("a//b must match a/b")
	}
	if p := ParsePattern("build//", ""); p == nil || !p.Match("build", true, false) {
		t.Fatal("build// must be a dir-only build pattern")
	}
}

func TestPatternUnicodeSegment(t *testing.T) {
	if p := ParsePattern("caf?", ""); p == nil || !p.Match("café", false, false) {
		t.Fatal("? must match one rune, not one byte")
	}
	if p := ParsePattern("[é]clair", ""); p == nil || !p.Match("éclair", false, false) {
		t.Fatal("unicode class must match")
	}
}

// Several ** segments against a deep path was exponential with naive
// recursion; the DP matcher must answer instantly.
func TestPatternDoubleStarNotExponential(t *testing.T) {
	p := ParsePattern("**/a/**/a/**/a/**/a/**/a/**/zzz", "")
	path := strings.Repeat("a/", 60) + "file.txt"
	start := time.Now()
	if p.Match(path, false, false) {
		t.Fatal("should not match")
	}
	if time.Since(start) > 2*time.Second {
		t.Fatalf("matching took %v", time.Since(start))
	}
}

func TestExcludeNegationDoesNotOverrideBuiltins(t *testing.T) {
	m := New(Config{Exclude: []string{"*.log", "!keep.log"}})
	if d := m.Match("keep.log", false); d.Skip {
		t.Fatal("negated exclude must re-include a plain file")
	}
	if d := m.Match("node_modules/keep.log", false); !d.Skip {
		t.Fatal("exclude negation must not override the node_modules rule")
	}
}

func TestLockfilesAreBackedUp(t *testing.T) {
	m := New(Config{})
	for _, f := range []string{"yarn.lock", "Gemfile.lock", "poetry.lock", "flake.lock"} {
		if d := m.Match(f, false); d.Skip {
			t.Errorf("%s must be backed up, skipped by %s", f, d.Rule)
		}
	}
}

func TestOversizedIgnoreFileIgnoredWholly(t *testing.T) {
	m := New(Config{})
	big := []byte("*.secret\n" + strings.Repeat("# pad\n", 60000))
	m.ObserveDirectory("", []string{IgnoreFileName}, func() ([]byte, error) { return big, nil })
	if d := m.Match("x.secret", false); d.Skip {
		t.Fatal("oversized .openbackupignore must not be partially applied")
	}
}

func TestForbiddenFilesystemRoot(t *testing.T) {
	m := New(Config{})
	if d := m.IsForbiddenRoot("/"); !d.Skip {
		t.Fatal("filesystem root must be forbidden")
	}
}

func TestDetectProjectCopiesExcluded(t *testing.T) {
	p1 := DetectProject("", []string{"package.json"})
	p1.Excluded[0] = "MUTATED"
	p2 := DetectProject("", []string{"package.json"})
	if p2.Excluded[0] == "MUTATED" {
		t.Fatal("DetectProject must not alias the marker table")
	}
}
