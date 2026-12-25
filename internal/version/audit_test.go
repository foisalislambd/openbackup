package version

import "testing"

func TestParseRejectsOverflowingNumbers(t *testing.T) {
	for _, s := range []string{"99999999999999999999.0.0", "1.9999999999.0", "1.0.2147483648"} {
		if _, err := Parse(s); err == nil {
			t.Errorf("Parse(%q) must reject overflow", s)
		}
	}
}

func TestCompareHugePrereleaseNumbers(t *testing.T) {
	a := mustParse(t, "1.0.0-99999999999999999999")
	b := mustParse(t, "1.0.0-100000000000000000000")
	if a.Compare(b) >= 0 {
		t.Fatal("huge numeric prerelease identifiers must compare numerically")
	}
	c := mustParse(t, "1.0.0-alpha")
	if a.Compare(c) >= 0 {
		t.Fatal("numeric identifiers sort before alphanumeric")
	}
}

func TestStampRejectsMalformedProduct(t *testing.T) {
	for _, p := range []string{"", "1", "1..2", ".1.2", "1.2.", "1.2.3.4.5", "a.b"} {
		if err := StampWailsProductVersion("/nonexistent/wails.json", p); err == nil {
			t.Errorf("product %q must be rejected", p)
		}
	}
}
