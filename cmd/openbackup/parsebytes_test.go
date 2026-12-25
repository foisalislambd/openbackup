package main

import "testing"

func TestParseBytes(t *testing.T) {
	good := map[string]int64{"0": 0, "5MB": 5 << 20, "500KB": 500 << 10, "2": 2, "1.5MB": 3 << 19}
	for in, want := range good {
		got, err := parseBytes(in)
		if err != nil || got != want {
			t.Errorf("parseBytes(%q) = %d, %v; want %d", in, got, err, want)
		}
	}
	for _, in := range []string{"NaN", "Inf", "5MBMB", "-5MB", "999999999999TB", "5XB", ""} {
		if _, err := parseBytes(in); err == nil {
			t.Errorf("parseBytes(%q) was accepted", in)
		}
	}
}
