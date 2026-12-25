// Package auth implements password hashing and the token handling shared by the
// dashboard and the agent API.
package auth

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/mail"
	"strconv"
	"strings"
	"unicode"

	"github.com/zeebo/blake3"
	"golang.org/x/crypto/argon2"
)

// Argon2id parameters for account passwords. 64 MiB and three passes take about
// 50 ms on a small VPS core, which is a sensible ceiling for a login endpoint
// while making offline cracking expensive.
const (
	pwTime    uint32 = 3
	pwMemory  uint32 = 64 * 1024
	pwThreads uint8  = 4
	pwKeyLen  uint32 = 32
	pwSaltLen        = 16
)

// ErrInvalidHash means a stored hash is not in the expected format.
var ErrInvalidHash = errors.New("auth: invalid password hash")

// MinPasswordLength is enforced on registration and password changes.
const MinPasswordLength = 10

// MaxPasswordLength bounds the input fed to Argon2id. Without a cap, a
// multi-megabyte "password" in a login body makes the server hash megabytes
// per attempt; no legitimate passphrase needs more than this.
const MaxPasswordLength = 1024

// Bounds for parameters read back from a stored hash. The hash string comes
// from the database, so a corrupted or tampered row must not be able to make
// VerifyPassword allocate gigabytes or burn unbounded CPU on every login
// attempt for that account. The ranges leave generous headroom above the
// parameters HashPassword writes today, so raising the cost later still
// verifies old hashes.
const (
	maxVerifyMemoryKiB = 1024 * 1024 // 1 GiB
	minVerifyMemoryKiB = 8 * 1024    // 8 MiB
	maxVerifyTime      = 16
	maxVerifyThreads   = 16
	minSaltLen         = 8
	maxSaltLen         = 64
	minKeyLen          = 16
	maxKeyLen          = 64
)

// HashPassword returns a self-describing Argon2id hash. Encoding the parameters
// means the cost can be raised later without invalidating existing passwords.
func HashPassword(password string) (string, error) {
	if len(password) < MinPasswordLength {
		return "", fmt.Errorf("auth: password must be at least %d characters", MinPasswordLength)
	}
	if len(password) > MaxPasswordLength {
		return "", fmt.Errorf("auth: password must be at most %d characters", MaxPasswordLength)
	}
	salt := make([]byte, pwSaltLen)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	key := argon2.IDKey([]byte(password), salt, pwTime, pwMemory, pwThreads, pwKeyLen)
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s",
		argon2.Version, pwMemory, pwTime, pwThreads,
		base64.RawStdEncoding.EncodeToString(salt),
		base64.RawStdEncoding.EncodeToString(key)), nil
}

// VerifyPassword checks a password against an encoded hash in constant time.
func VerifyPassword(password, encoded string) error {
	if len(password) > MaxPasswordLength {
		return errors.New("auth: password does not match")
	}
	parts := strings.Split(encoded, "$")
	if len(parts) != 6 || parts[0] != "" || parts[1] != "argon2id" {
		return ErrInvalidHash
	}
	version, ok := parseHashField(parts[2], "v=")
	if !ok || version != argon2.Version {
		return ErrInvalidHash
	}
	memory, timeCost, threads, ok := parseHashParams(parts[3])
	if !ok {
		return ErrInvalidHash
	}
	if memory < minVerifyMemoryKiB || memory > maxVerifyMemoryKiB ||
		timeCost < 1 || timeCost > maxVerifyTime ||
		threads < 1 || threads > maxVerifyThreads {
		return ErrInvalidHash
	}
	salt, err := base64.RawStdEncoding.DecodeString(parts[4])
	if err != nil || len(salt) < minSaltLen || len(salt) > maxSaltLen {
		return ErrInvalidHash
	}
	want, err := base64.RawStdEncoding.DecodeString(parts[5])
	if err != nil || len(want) < minKeyLen || len(want) > maxKeyLen {
		return ErrInvalidHash
	}
	got := argon2.IDKey([]byte(password), salt, timeCost, memory, uint8(threads), uint32(len(want)))
	if subtle.ConstantTimeCompare(got, want) != 1 {
		return errors.New("auth: password does not match")
	}
	return nil
}

// parseHashField parses a strict "prefix<number>" field. fmt.Sscanf would
// accept trailing garbage ("v=19junk"), so the whole field must be digits.
func parseHashField(field, prefix string) (uint64, bool) {
	rest, found := strings.CutPrefix(field, prefix)
	if !found || rest == "" {
		return 0, false
	}
	for _, c := range rest {
		if c < '0' || c > '9' {
			return 0, false
		}
	}
	n, err := strconv.ParseUint(rest, 10, 32)
	return n, err == nil
}

// parseHashParams parses the strict "m=<n>,t=<n>,p=<n>" parameter field.
func parseHashParams(field string) (memory, timeCost, threads uint32, ok bool) {
	segments := strings.Split(field, ",")
	if len(segments) != 3 {
		return 0, 0, 0, false
	}
	m, okM := parseHashField(segments[0], "m=")
	t, okT := parseHashField(segments[1], "t=")
	p, okP := parseHashField(segments[2], "p=")
	if !okM || !okT || !okP {
		return 0, 0, 0, false
	}
	return uint32(m), uint32(t), uint32(p), true
}

// NormalizeEmail canonicalises an address for storage and lookup: surrounding
// whitespace is dropped and the whole address is lower-cased, matching how
// the store compares emails.
func NormalizeEmail(email string) string {
	return strings.ToLower(strings.TrimSpace(email))
}

// ValidateEmail reports whether email is a plausible single mailbox address.
// It is deliberately stricter than "contains an @": first-run setup, the
// bootstrap admin and `user add` create the account every later login depends
// on, and an address with spaces, control characters or a second @ can never
// be typed back in reliably. A dot in the domain is not required, so
// admin@lan on a home network stays valid.
func ValidateEmail(email string) error {
	email = strings.TrimSpace(email)
	if email == "" || len(email) > 254 {
		return errors.New("auth: a valid email address is required")
	}
	for _, c := range email {
		if unicode.IsSpace(c) || unicode.IsControl(c) {
			return errors.New("auth: a valid email address is required")
		}
	}
	addr, err := mail.ParseAddress(email)
	if err != nil || addr.Address != email {
		return errors.New("auth: a valid email address is required")
	}
	local, domain, found := strings.Cut(email, "@")
	if !found || local == "" || len(local) > 64 || domain == "" ||
		strings.HasPrefix(domain, ".") || strings.HasSuffix(domain, ".") ||
		strings.Contains(domain, "..") || strings.Contains(domain, "@") {
		return errors.New("auth: a valid email address is required")
	}
	return nil
}

// HashToken derives the stored form of a bearer token.
//
// Device tokens, session cookies and join codes are high-entropy random strings,
// so a fast keyed hash is the right primitive: there is nothing to brute force,
// and hashing keeps a database dump from yielding usable credentials. Argon2
// here would only add latency to every single API request.
func HashToken(token string) string {
	sum := blake3.Sum256([]byte("openbackup token v1|" + token))
	return hex.EncodeToString(sum[:])
}

// BearerToken extracts a token from an Authorization header value.
func BearerToken(header string) string {
	const prefix = "Bearer "
	if len(header) > len(prefix) && strings.EqualFold(header[:len(prefix)], prefix) {
		token := strings.TrimSpace(header[len(prefix):])
		// Device tokens are ~52 characters. Anything vastly longer is not a
		// token we issued; refuse it instead of hashing kilobytes per request.
		if len(token) > 512 || strings.ContainsAny(token, " \t\r\n") {
			return ""
		}
		return token
	}
	return ""
}
