package hash

import "testing"

func TestZeroValueHasher(t *testing.T) {
	var h Hasher
	if _, err := h.Write([]byte("abc")); err != nil {
		t.Fatal(err)
	}
	if h.Hex() != Sum([]byte("abc")) {
		t.Fatal("zero-value hasher mismatch")
	}
	h.Reset()
	if h.Hex() != Sum(nil) {
		t.Fatal("reset mismatch")
	}
}
