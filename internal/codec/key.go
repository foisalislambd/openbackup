package codec

import (
	"bytes"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base32"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"github.com/zeebo/blake3"
	"golang.org/x/crypto/argon2"
	"golang.org/x/crypto/chacha20poly1305"

	"github.com/foisalislambd/openbackup/internal/hash"
)

// Key sizes and derivation contexts. The context strings are part of the
// format and must not change.
const (
	KeySize = 32

	ctxNonce = "openbackup 2024 chunk-nonce"
	ctxID    = "openbackup 2024 key-id"
	ctxWrap  = "openbackup 2024 key-wrap"
	// ctxRecovery checksums recovery codes so a transcription typo is
	// rejected instead of silently deriving a different key.
	ctxRecovery = "openbackup 2024 recovery-code-checksum"
)

// Argon2id parameters for passphrase derivation. These are sized so that
// unlocking takes well under a second on a laptop while costing an attacker
// 64 MiB of memory per guess.
const (
	argonTime    = 3
	argonMemory  = 64 * 1024 // KiB
	argonThreads = 4
	saltSize     = 16
)

// Key is a repository master key. It never leaves the user's devices in
// plaintext; the server only ever sees a passphrase-wrapped copy.
//
// Data is exported for the few callers that must serialise it; treat it as
// read-only after construction. Subkeys are derived from Data at each use,
// so even a mutated Data cannot leave a stale nonce subkey behind that would
// pair old nonces with a new key.
type Key struct {
	Data [KeySize]byte
	// nonceKey caches the nonce subkey for Data as constructed. It is only a
	// cache: nonce derivation re-derives from Data and ignores a stale cache.
	nonceKey [KeySize]byte
}

// Zero wipes the key material. Call it when a key is no longer needed; the
// Key must not be used afterwards.
func (k *Key) Zero() {
	if k == nil {
		return
	}
	clear(k.Data[:])
	clear(k.nonceKey[:])
}

// NewRandomKey generates a fresh master key.
func NewRandomKey() (*Key, error) {
	var raw [KeySize]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return nil, err
	}
	k, err := KeyFromBytes(raw[:])
	clear(raw[:])
	return k, err
}

// KeyFromBytes adopts raw key material.
func KeyFromBytes(raw []byte) (*Key, error) {
	if len(raw) != KeySize {
		return nil, fmt.Errorf("codec: key must be %d bytes, got %d", KeySize, len(raw))
	}
	k := &Key{}
	copy(k.Data[:], raw)
	blake3.DeriveKey(ctxNonce, k.Data[:], k.nonceKey[:])
	return k, nil
}

// DeriveKeyFromPassphrase stretches a human passphrase into a master key.
// Passing a nil salt generates one, which is what happens during enrolment;
// the salt is public and is stored alongside the account. A non-nil salt must
// be full length — a short one would quietly strip Argon2id of its protection.
func DeriveKeyFromPassphrase(passphrase string, salt []byte) (*Key, []byte, error) {
	if len(passphrase) < 8 {
		return nil, nil, errors.New("codec: passphrase must be at least 8 characters")
	}
	if salt == nil {
		salt = make([]byte, saltSize)
		if _, err := rand.Read(salt); err != nil {
			return nil, nil, err
		}
	}
	if len(salt) < saltSize {
		return nil, nil, fmt.Errorf("codec: salt must be at least %d bytes, got %d", saltSize, len(salt))
	}
	if len(salt) > 64 {
		// The salt can come from the server (escrow); an unbounded one is a
		// memory-amplification knob pointed at Argon2id's input handling.
		return nil, nil, fmt.Errorf("codec: salt must be at most 64 bytes, got %d", len(salt))
	}
	pass := []byte(passphrase)
	raw := argon2.IDKey(pass, salt, argonTime, argonMemory, argonThreads, KeySize)
	clear(pass)
	k, err := KeyFromBytes(raw)
	clear(raw)
	if err != nil {
		return nil, nil, err
	}
	return k, salt, nil
}

// ID returns a public, non-secret identifier for the key. Devices send it when
// enrolling so the server can refuse a device configured with the wrong
// passphrase before it writes undecryptable blobs.
func (k *Key) ID() string {
	var out [16]byte
	blake3.DeriveKey(ctxID, k.Data[:], out[:])
	return hex.EncodeToString(out[:])
}

// Nonce derives the deterministic 24 byte nonce for a chunk digest. Encode
// no longer uses it (see nonceForPayload); it remains for callers that need
// the legacy derivation.
func (k *Key) Nonce(plainDigest string) ([]byte, error) {
	if err := hash.Validate(plainDigest); err != nil {
		return nil, err
	}
	var subkey [KeySize]byte
	blake3.DeriveKey(ctxNonce, k.Data[:], subkey[:])
	defer clear(subkey[:])
	h, err := blake3.NewKeyed(subkey[:])
	if err != nil {
		return nil, err
	}
	if _, err := h.WriteString(plainDigest); err != nil {
		return nil, err
	}
	nonce := make([]byte, chacha20poly1305.NonceSizeX)
	h.Digest().Read(nonce)
	return nonce, nil
}

// nonceForPayload derives the deterministic nonce for the exact bytes about
// to be sealed. Deriving from the plaintext digest alone (the original
// scheme) reuses a nonce whenever the same plaintext compresses differently
// — another zstd level, a library upgrade, verbatim vs compressed storage —
// and XChaCha20-Poly1305 nonce reuse with different plaintext leaks the XOR
// of the payloads and the one-time Poly1305 key. Binding the nonce to the
// payload (plus the header fields that interpret it) makes reuse imply
// identical sealed bytes, which is exactly the deduplication case. The nonce
// is stored in the blob, so blobs written by the old scheme still decode.
func (k *Key) nonceForPayload(flags byte, plainLen uint64, payload []byte) ([]byte, error) {
	var subkey [KeySize]byte
	blake3.DeriveKey(ctxNonce, k.Data[:], subkey[:])
	defer clear(subkey[:])
	h, err := blake3.NewKeyed(subkey[:])
	if err != nil {
		return nil, err
	}
	var hdr [1 + binary.MaxVarintLen64]byte
	hdr[0] = flags
	n := binary.PutUvarint(hdr[1:], plainLen)
	if _, err := h.Write(hdr[:1+n]); err != nil {
		return nil, err
	}
	if _, err := h.Write(payload); err != nil {
		return nil, err
	}
	nonce := make([]byte, chacha20poly1305.NonceSizeX)
	h.Digest().Read(nonce)
	return nonce, nil
}

// RecoveryCode renders the key as a human-transcribable string. Users are told
// to store it; without it (or the passphrase) encrypted backups are lost, which
// is the honest consequence of real end-to-end encryption.
//
// The code is the 32 key bytes plus a 2-byte checksum, base32-encoded and
// grouped in eights. The checksum is what makes a mistyped code fail loudly
// instead of silently producing a different key that decrypts nothing.
// KeyFromRecoveryCode still accepts the original checksum-less 52-character
// codes, so codes written down before the checksum existed keep working.
func (k *Key) RecoveryCode() string {
	var sum [2]byte
	blake3.DeriveKey(ctxRecovery, k.Data[:], sum[:])
	raw := make([]byte, 0, KeySize+len(sum))
	raw = append(raw, k.Data[:]...)
	raw = append(raw, sum[:]...)
	enc := base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(raw)
	var b strings.Builder
	for i, r := range enc {
		if i > 0 && i%8 == 0 {
			b.WriteByte('-')
		}
		b.WriteRune(r)
	}
	return b.String()
}

// KeyFromRecoveryCode parses the output of RecoveryCode, including legacy
// codes without the checksum.
func KeyFromRecoveryCode(code string) (*Key, error) {
	clean := strings.ToUpper(strings.NewReplacer("-", "", " ", "", "\t", "", "\n", "", "\r", "").Replace(code))
	raw, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(clean)
	if err != nil {
		return nil, fmt.Errorf("codec: invalid recovery code: %w", err)
	}
	// Reject non-canonical encodings (non-zero trailing bits): two different
	// strings must never decode to the same key, or a typo in the last
	// character could pass unnoticed.
	if base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(raw) != clean {
		return nil, errors.New("codec: invalid recovery code")
	}
	switch len(raw) {
	case KeySize:
		// Legacy code without a checksum.
		return KeyFromBytes(raw)
	case KeySize + 2:
		var sum [2]byte
		blake3.DeriveKey(ctxRecovery, raw[:KeySize], sum[:])
		if !bytes.Equal(sum[:], raw[KeySize:]) {
			return nil, errors.New("codec: recovery code checksum mismatch; check for a typing mistake")
		}
		return KeyFromBytes(raw[:KeySize])
	default:
		return nil, fmt.Errorf("codec: invalid recovery code length %d", len(clean))
	}
}

// Wrap seals the master key with a passphrase-derived key so it can be stored
// server-side for cross-device restore. The server cannot open it.
func (k *Key) Wrap(passphrase string) (wrapped, salt []byte, err error) {
	kek, salt, err := DeriveKeyFromPassphrase(passphrase, nil)
	if err != nil {
		return nil, nil, err
	}
	defer kek.Zero()
	var wrapKey [KeySize]byte
	blake3.DeriveKey(ctxWrap, kek.Data[:], wrapKey[:])
	defer clear(wrapKey[:])
	aead, err := chacha20poly1305.NewX(wrapKey[:])
	if err != nil {
		return nil, nil, err
	}
	nonce := make([]byte, chacha20poly1305.NonceSizeX)
	if _, err := rand.Read(nonce); err != nil {
		return nil, nil, err
	}
	return aead.Seal(nonce, nonce, k.Data[:], []byte(ctxWrap)), salt, nil
}

// UnwrapKey reverses Wrap.
func UnwrapKey(wrapped, salt []byte, passphrase string) (*Key, error) {
	kek, _, err := DeriveKeyFromPassphrase(passphrase, salt)
	if err != nil {
		return nil, err
	}
	defer kek.Zero()
	var wrapKey [KeySize]byte
	blake3.DeriveKey(ctxWrap, kek.Data[:], wrapKey[:])
	defer clear(wrapKey[:])
	aead, err := chacha20poly1305.NewX(wrapKey[:])
	if err != nil {
		return nil, err
	}
	// A wrapped key has exactly one valid length: nonce + key + tag. Anything
	// else is malformed, not merely a wrong passphrase.
	if len(wrapped) != chacha20poly1305.NonceSizeX+KeySize+chacha20poly1305.Overhead {
		return nil, ErrMalformed
	}
	nonce, ct := wrapped[:chacha20poly1305.NonceSizeX], wrapped[chacha20poly1305.NonceSizeX:]
	raw, err := aead.Open(nil, nonce, ct, []byte(ctxWrap))
	if err != nil {
		return nil, errors.New("codec: wrong passphrase")
	}
	k, err := KeyFromBytes(raw)
	clear(raw)
	return k, err
}

// Equal compares two keys in constant time.
func (k *Key) Equal(other *Key) bool {
	if k == nil || other == nil {
		return k == other
	}
	return subtle.ConstantTimeCompare(k.Data[:], other.Data[:]) == 1
}
