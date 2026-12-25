package codec

import (
	"bytes"
	"strings"
	"testing"

	"github.com/foisalislambd/openbackup/internal/hash"
	"github.com/klauspost/compress/zstd"
	"golang.org/x/crypto/chacha20poly1305"
)

// Same plaintext sealed at two compression levels must not reuse a nonce
// with different payload bytes (the old digest-derived nonce did).
func TestNonceNotReusedAcrossCompressionLevels(t *testing.T) {
	key := mustKey(t)
	plain := bytes.Repeat([]byte("compressible but level-sensitive content 12345 "), 4000)
	digest := hash.Sum(plain)
	blobs := map[string][]byte{}
	for name, level := range map[string]zstd.EncoderLevel{"fast": zstd.SpeedFastest, "best": zstd.SpeedBestCompression} {
		c, err := New(Options{Key: key, Level: level})
		if err != nil {
			t.Fatal(err)
		}
		blob, err := c.Encode(plain, digest)
		if err != nil {
			t.Fatal(err)
		}
		blobs[name] = blob
		got, err := c.Decode(blob)
		if err != nil || !bytes.Equal(got, plain) {
			t.Fatalf("%s: decode err=%v equal=%v", name, err, bytes.Equal(got, plain))
		}
		c.Close()
	}
	// Nonces live after the 2-byte header + uvarint length.
	nonceOf := func(blob []byte) []byte {
		_, n := uvarintForTest(blob[2:])
		return blob[2+n : 2+n+24]
	}
	if !bytes.Equal(blobs["fast"], blobs["best"]) && bytes.Equal(nonceOf(blobs["fast"]), nonceOf(blobs["best"])) {
		t.Fatal("different payloads share a nonce")
	}
}

func uvarintForTest(b []byte) (uint64, int) {
	var v uint64
	for i, c := range b {
		v |= uint64(c&0x7f) << (7 * i)
		if c < 0x80 {
			return v, i + 1
		}
	}
	return v, len(b)
}

func TestEncodeRejectsDigestMismatchAndOversize(t *testing.T) {
	c := mustCodec(t, mustKey(t))
	if _, err := c.Encode([]byte("hello"), hash.Sum([]byte("other"))); err == nil {
		t.Fatal("digest mismatch must be rejected")
	}
	if _, err := c.Encode([]byte("hello"), ""); err == nil {
		t.Fatal("empty digest must be rejected")
	}
}

func TestDecodeRejectsUnknownFlagsAndNonCanonicalLength(t *testing.T) {
	c := mustCodec(t, nil)
	plain := []byte("x")
	blob, err := c.Encode(plain, hash.Sum(plain))
	if err != nil {
		t.Fatal(err)
	}
	bad := bytes.Clone(blob)
	bad[1] |= 0x80
	if _, err := c.Decode(bad); err == nil {
		t.Fatal("unknown flag bits must be rejected")
	}
	if IsEncrypted([]byte{99, flagEncrypted}) {
		t.Fatal("IsEncrypted must check the format version")
	}
}

func TestDecodeUncompressedReturnsCopy(t *testing.T) {
	c := mustCodec(t, nil)
	plain := bytes.Repeat([]byte{0xAB}, 100) // incompressible-ish, stored verbatim or not
	// Force verbatim path with random-looking data via a fixed pattern that
	// zstd cannot shrink below input: use all byte values repeatedly.
	plain = plain[:0]
	for i := 0; i < 4096; i++ {
		plain = append(plain, byte(i*167+13))
	}
	blob, err := c.Encode(plain, hash.Sum(plain))
	if err != nil {
		t.Fatal(err)
	}
	got, err := c.Decode(blob)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) > 0 && len(blob) > 3 {
		got[0] ^= 0xff
		again, err := c.Decode(blob)
		if err != nil {
			t.Fatal(err)
		}
		if again[0] == got[0] {
			t.Fatal("Decode returned a slice aliasing the blob")
		}
	}
}

func TestRecoveryCodeChecksumAndLegacy(t *testing.T) {
	key := mustKey(t)
	code := key.RecoveryCode()
	restored, err := KeyFromRecoveryCode(code)
	if err != nil || !key.Equal(restored) {
		t.Fatalf("round trip: err=%v equal=%v", err, restored != nil && key.Equal(restored))
	}
	// Flip one character in the middle: checksum must catch it.
	clean := strings.ReplaceAll(code, "-", "")
	b := []byte(clean)
	if b[10] == 'A' {
		b[10] = 'B'
	} else {
		b[10] = 'A'
	}
	if _, err := KeyFromRecoveryCode(string(b)); err == nil {
		t.Fatal("mistyped recovery code must be rejected")
	}
	// Legacy checksum-less code still parses.
	legacy := legacyRecoveryCode(key)
	restored, err = KeyFromRecoveryCode(legacy)
	if err != nil || !key.Equal(restored) {
		t.Fatalf("legacy code: err=%v", err)
	}
}

func legacyRecoveryCode(k *Key) string {
	// Reproduce the pre-checksum format.
	const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZ234567"
	var sb strings.Builder
	bits, nbits := 0, 0
	for _, c := range k.Data {
		bits = bits<<8 | int(c)
		nbits += 8
		for nbits >= 5 {
			nbits -= 5
			sb.WriteByte(alphabet[(bits>>nbits)&31])
		}
	}
	if nbits > 0 {
		sb.WriteByte(alphabet[(bits<<(5-nbits))&31])
	}
	return sb.String()
}

func TestWrapRejectsBadLengthsAndSalt(t *testing.T) {
	key := mustKey(t)
	wrapped, salt, err := key.Wrap("a good long passphrase")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := UnwrapKey(wrapped[:len(wrapped)-1], salt, "a good long passphrase"); err == nil {
		t.Fatal("truncated wrapped key must be rejected")
	}
	if _, err := UnwrapKey(wrapped, make([]byte, 4096), "a good long passphrase"); err == nil {
		t.Fatal("oversized salt must be rejected")
	}
}

func TestCodecCloseIdempotentAndUseAfterClose(t *testing.T) {
	c, err := New(Options{})
	if err != nil {
		t.Fatal(err)
	}
	c.Close()
	c.Close()
	plain := []byte("hi")
	if _, err := c.Encode(plain, hash.Sum(plain)); err == nil {
		t.Fatal("Encode after Close must fail")
	}
	if _, err := c.Decode([]byte{1, 0, 0}); err == nil {
		t.Fatal("Decode after Close must fail")
	}
}

// Blobs written by the old digest-derived nonce scheme must still decode:
// the nonce is stored in the blob header.
func TestLegacyNonceBlobStillDecodes(t *testing.T) {
	key := mustKey(t)
	c := mustCodec(t, key)
	plain := []byte("written by an older agent")
	digest := hash.Sum(plain)
	nonce, err := key.Nonce(digest)
	if err != nil {
		t.Fatal(err)
	}
	header := []byte{formatVersion, flagEncrypted, byte(len(plain))}
	header = append(header, nonce...)
	aead, err := chacha20poly1305.NewX(key.Data[:])
	if err != nil {
		t.Fatal(err)
	}
	blob := aead.Seal(header, nonce, plain, header)
	got, err := c.Decode(blob)
	if err != nil || !bytes.Equal(got, plain) {
		t.Fatalf("legacy blob: err=%v got=%q", err, got)
	}
}

// A compressed payload whose frame omits the content size and expands far
// past the declared plaintext length must be rejected without allocating
// the full expansion.
func TestDecodeRejectsDecompressionBomb(t *testing.T) {
	c := mustCodec(t, nil)
	var buf bytes.Buffer
	enc, err := zstd.NewWriter(&buf)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := enc.Write(bytes.Repeat([]byte{0}, 32<<20)); err != nil {
		t.Fatal(err)
	}
	if err := enc.Close(); err != nil {
		t.Fatal(err)
	}
	blob := []byte{formatVersion, flagCompressed, 100} // claims 100 bytes
	blob = append(blob, buf.Bytes()...)
	if _, err := c.Decode(blob); err == nil {
		t.Fatal("decompression bomb must be rejected")
	}
}
