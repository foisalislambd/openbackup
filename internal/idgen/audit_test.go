package idgen

import "testing"

func TestNormalizeJoinCodeLookalikes(t *testing.T) {
	if got := NormalizeJoinCode("k7qm-2f9x-b4td"); got != "K7QM2F9XB4TD" {
		t.Fatalf("got %q", got)
	}
	if got := NormalizeJoinCode("OIL1"); got != "0111" {
		t.Fatalf("look-alikes: got %q", got)
	}
}

func TestSecretSizeCap(t *testing.T) {
	if _, err := Secret(1 << 30); err == nil {
		t.Fatal("huge secret must be rejected")
	}
}
