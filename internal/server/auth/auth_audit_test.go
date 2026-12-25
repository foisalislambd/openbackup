package auth

import (
	"encoding/base64"
	"fmt"
	"strings"
	"testing"
)

// A stored hash is database input. Tampered parameters must be rejected
// before Argon2id sees them, or one bad row turns every login for that
// account into a multi-gigabyte allocation.
func TestVerifyRejectsOutOfBoundsParameters(t *testing.T) {
	salt := base64.RawStdEncoding.EncodeToString(make([]byte, 16))
	key := base64.RawStdEncoding.EncodeToString(make([]byte, 32))
	cases := []string{
		fmt.Sprintf("$argon2id$v=19$m=%d,t=3,p=4$%s$%s", 4294967295, salt, key), // 4 TiB memory claim
		fmt.Sprintf("$argon2id$v=19$m=65536,t=0,p=4$%s$%s", salt, key),
		fmt.Sprintf("$argon2id$v=19$m=65536,t=1000000,p=4$%s$%s", salt, key),
		fmt.Sprintf("$argon2id$v=19$m=65536,t=3,p=0$%s$%s", salt, key),
		fmt.Sprintf("$argon2id$v=19$m=65536,t=3,p=255$%s$%s", salt, key),
		fmt.Sprintf("$argon2id$v=19$m=1024,t=3,p=4$%s$%s", salt, key), // below minimum memory
		fmt.Sprintf("$argon2id$v=19junk$m=65536,t=3,p=4$%s$%s", salt, key),
		fmt.Sprintf("$argon2id$v=19$m=65536,t=3,p=4junk$%s$%s", salt, key),
		fmt.Sprintf("x$argon2id$v=19$m=65536,t=3,p=4$%s$%s", salt, key),
		fmt.Sprintf("$argon2id$v=19$m=65536,t=3,p=4$%s$%s",
			base64.RawStdEncoding.EncodeToString(make([]byte, 4)), key), // salt too short
		fmt.Sprintf("$argon2id$v=19$m=65536,t=3,p=4$%s$%s",
			salt, base64.RawStdEncoding.EncodeToString(make([]byte, 8))), // key too short
		fmt.Sprintf("$argon2id$v=19$m=65536,t=3,p=4$%s$%s",
			salt, base64.RawStdEncoding.EncodeToString(make([]byte, 256))), // key too long
	}
	for _, encoded := range cases {
		if err := VerifyPassword("a-long-enough-password", encoded); err != ErrInvalidHash {
			t.Errorf("VerifyPassword(%q) = %v, want ErrInvalidHash", encoded, err)
		}
	}
}

func TestPasswordLengthCap(t *testing.T) {
	long := strings.Repeat("x", MaxPasswordLength+1)
	if _, err := HashPassword(long); err == nil {
		t.Fatal("expected over-long password to be rejected at creation")
	}
	hash, err := HashPassword("a-long-enough-password")
	if err != nil {
		t.Fatal(err)
	}
	if err := VerifyPassword(long, hash); err == nil {
		t.Fatal("expected over-long password to fail verification")
	}
}

func TestValidateEmail(t *testing.T) {
	valid := []string{"owner@example.com", "Admin@LAN", "a.b+tag@sub.example.co.uk"}
	for _, email := range valid {
		if err := ValidateEmail(email); err != nil {
			t.Errorf("ValidateEmail(%q) = %v, want nil", email, err)
		}
	}
	invalid := []string{"", "no-at-sign", "a@@b.com", "@example.com", "a@",
		"a b@example.com", "a@example..com", "a@.example.com", "a@example.com.",
		"Name <a@example.com>", strings.Repeat("a", 65) + "@example.com",
		"a@example.com\nBcc: x@y.z"}
	for _, email := range invalid {
		if err := ValidateEmail(email); err == nil {
			t.Errorf("ValidateEmail(%q) = nil, want error", email)
		}
	}
}

func TestBearerTokenRejectsImplausibleTokens(t *testing.T) {
	if got := BearerToken("Bearer " + strings.Repeat("a", 600)); got != "" {
		t.Errorf("over-long token accepted: %q...", got[:16])
	}
	if got := BearerToken("Bearer abc def"); got != "" {
		t.Errorf("token with embedded space accepted: %q", got)
	}
}
