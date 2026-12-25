// Package store holds the server's persistence: a content-addressed blob store
// and a SQLite metadata database.
//
// Blobs live outside the database because that is what makes a self-hosted
// deployment easy to reason about: the data is plain files you can rsync to
// another VPS, and SQLite stays small enough to stay fast.
package store

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/foisalislambd/openbackup/internal/hash"
)

// FSBlobs stores blobs on the local filesystem.
type FSBlobs struct {
	root string
	// mkdirMu serialises shard directory creation; the writes themselves run
	// concurrently.
	mkdirMu sync.Mutex
	packMu  sync.Mutex
	// packed locates blobs that live inside a pack file. Legacy blobs are
	// individual files under blobs/ and are not listed here.
	packed map[string]packLoc
	packs  map[string]*packInfo
	// looseLocks stripe loose-blob put/delete by digest prefix so a Put and a
	// Delete of the same digest cannot interleave into "Put saw it existed,
	// Delete removed it, Put reported success".
	looseLocks [64]sync.Mutex
}

func (b *FSBlobs) looseLock(digest string) *sync.Mutex {
	var n int
	for i := 0; i < 2 && i < len(digest); i++ {
		n = n*16 + int(digest[i])
	}
	return &b.looseLocks[n%len(b.looseLocks)]
}

// compile-time check that the filesystem backend satisfies the interface.
var _ Blobs = (*FSBlobs)(nil)

// NewFSBlobs prepares the on-disk layout under root.
func NewFSBlobs(root string) (*FSBlobs, error) {
	if root == "" {
		return nil, errors.New("store: blob root must be set")
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	for _, dir := range []string{abs, filepath.Join(abs, "blobs"), filepath.Join(abs, "tmp")} {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			return nil, fmt.Errorf("store: create %s: %w", dir, err)
		}
	}
	b := &FSBlobs{
		root:   abs,
		packed: make(map[string]packLoc),
		packs:  make(map[string]*packInfo),
	}
	// A crash mid-upload leaves temp files behind; clean them at startup so a
	// long-running server does not slowly fill the disk with orphans.
	b.cleanTemp()
	if err := checkPackFormat(abs); err != nil {
		return nil, err
	}
	if err := b.loadPacks(); err != nil {
		return nil, err
	}
	return b, nil
}

// Location returns the base directory.
func (b *FSBlobs) Location() string { return b.root }

// supportedPackFormat is the newest pack layout this binary will open.
// pack-format is written when a version-2 pack is created. A higher number
// means a newer server wrote the repository; opening it here could hide or
// corrupt data, so startup refuses. An older binary does not read this file.
// Do not point an older server at a directory whose pack-format is 2.
const supportedPackFormat = 2

func packFormatPath(root string) string {
	return filepath.Join(root, "pack-format")
}

func checkPackFormat(root string) error {
	data, err := os.ReadFile(packFormatPath(root))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || n < 1 {
		return fmt.Errorf("store: pack-format: invalid value %q", strings.TrimSpace(string(data)))
	}
	if n > supportedPackFormat {
		return fmt.Errorf("store: repository pack format %d is newer than this server (%d); refusing to open", n, supportedPackFormat)
	}
	return nil
}

// notePackFormat durably records that this repository contains version-2
// packs. It must land before the first v2 pack is published, and survive a
// power cut, or an older binary could be pointed at the directory and fail
// to read (or worse, misread) the packs.
func notePackFormat(root string) error {
	if data, err := os.ReadFile(packFormatPath(root)); err == nil {
		if n, err := strconv.Atoi(strings.TrimSpace(string(data))); err == nil && n >= supportedPackFormat {
			return nil // already recorded; rewriting it on every pack is waste
		}
	}
	tmpDir := filepath.Join(root, "tmp")
	if err := writeDurable(tmpDir, packFormatPath(root),
		[]byte(strconv.Itoa(supportedPackFormat)+"\n")); err != nil {
		return err
	}
	return syncDir(root)
}

// FreeBytesOverride replaces the filesystem reading. It is nil outside tests.
var FreeBytesOverride func() int64

// FreeBytes reports free space on the volume holding the blobs.
func (b *FSBlobs) FreeBytes() int64 {
	if FreeBytesOverride != nil {
		return FreeBytesOverride()
	}
	return freeDiskBytes(b.root)
}

// path maps a digest to its file, sharded two levels deep. Two levels of 256
// keeps directories under a few thousand entries for repositories into the
// hundreds of millions of chunks, which every filesystem handles well.
func (b *FSBlobs) path(digest string) string {
	return filepath.Join(b.root, "blobs", digest[0:2], digest[2:4], digest)
}

// Has reports whether a blob is present and returns its stored size.
func (b *FSBlobs) Has(_ context.Context, digest string) (int64, bool) {
	if err := hash.Validate(digest); err != nil {
		return 0, false
	}
	if n, ok := b.packHas(digest); ok {
		return n, true
	}
	st, err := os.Stat(b.path(digest))
	if err != nil {
		return 0, false
	}
	return st.Size(), true
}

// Put stores a blob under digest. It is idempotent: re-uploading existing
// content is a no-op, which is what lets agents retry freely.
//
// Small blobs are appended to a pack file so a backup of many tiny files does
// not pay a directory entry and an fsync per blob. Blobs at or above
// looseBlobThreshold stay as individual files: one fsync is cheap next to the
// payload, and a legacy repository of loose files is still read as-is.
func (b *FSBlobs) Put(ctx context.Context, digest string, blob []byte) (written int64, err error) {
	wrote, err := b.PutMany(ctx, []BlobPart{{Digest: digest, Data: blob}})
	if err != nil || len(wrote) == 0 {
		return 0, err
	}
	return wrote[0], nil
}

// putLoose stores one blob as its own file. The body is the historical layout;
// existing repositories and large chunks still use it.
func (b *FSBlobs) putLoose(digest string, blob []byte) (written int64, err error) {
	if err := hash.Validate(digest); err != nil {
		return 0, err
	}
	lock := b.looseLock(digest)
	lock.Lock()
	defer lock.Unlock()
	final := b.path(digest)
	if _, err := os.Stat(final); err == nil {
		// Already stored, and content addressing guarantees the bytes match.
		return 0, nil
	}
	if _, ok := b.packHas(digest); ok {
		return 0, nil
	}

	tmp, err := os.CreateTemp(filepath.Join(b.root, "tmp"), "blob-*")
	if err != nil {
		return 0, err
	}
	tmpName := tmp.Name()
	defer func() {
		if err != nil {
			_ = tmp.Close()
			_ = os.Remove(tmpName)
		}
	}()

	if _, err = tmp.Write(blob); err != nil {
		return 0, err
	}
	// fsync before rename: without it a power cut can leave a correctly named
	// file with zero bytes, and a backup that silently restores empty files is
	// worse than no backup at all.
	if err = tmp.Sync(); err != nil {
		return 0, err
	}
	if err = tmp.Close(); err != nil {
		return 0, err
	}

	b.mkdirMu.Lock()
	err = os.MkdirAll(filepath.Dir(final), 0o750)
	b.mkdirMu.Unlock()
	if err != nil {
		return 0, err
	}
	if err = os.Rename(tmpName, final); err != nil {
		// A concurrent upload of the same digest may have won the race, which is
		// fine: the content is identical by definition.
		if _, statErr := os.Stat(final); statErr == nil {
			_ = os.Remove(tmpName)
			return 0, nil
		}
		return 0, err
	}
	// Sync the shard directory (and its parent, which may have just been
	// created): without it a power cut can drop the new directory entry
	// after Put reported success and the metadata row committed, leaving a
	// snapshot that references a blob that is not there.
	if err = syncDir(filepath.Dir(final)); err != nil {
		return 0, err
	}
	if err = syncDir(filepath.Dir(filepath.Dir(final))); err != nil {
		return 0, err
	}
	return int64(len(blob)), nil
}

// Get reads a blob.
func (b *FSBlobs) Get(_ context.Context, digest string) ([]byte, error) {
	if err := hash.Validate(digest); err != nil {
		return nil, err
	}
	if data, ok, err := b.packGet(digest); ok || err != nil {
		return data, err
	}
	f, err := os.Open(b.path(digest))
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrBlobNotFound
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if st.Size() > maxBlobBytes {
		return nil, fmt.Errorf("store: blob %s is %d bytes, over the %d byte limit: %w", digest, st.Size(), maxBlobBytes, ErrBlobCorrupt)
	}
	data := make([]byte, st.Size())
	if _, err := io.ReadFull(f, data); err != nil {
		return nil, err
	}
	return data, nil
}

// Open streams a blob.
func (b *FSBlobs) Open(_ context.Context, digest string) (io.ReadCloser, int64, error) {
	if err := hash.Validate(digest); err != nil {
		return nil, 0, err
	}
	if data, n, ok, err := b.packOpen(digest); ok || err != nil {
		return data, n, err
	}
	f, err := os.Open(b.path(digest))
	if errors.Is(err, os.ErrNotExist) {
		return nil, 0, ErrBlobNotFound
	}
	if err != nil {
		return nil, 0, err
	}
	st, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, 0, err
	}
	return f, st.Size(), nil
}

// Delete removes a blob. Missing blobs are not an error, so garbage collection
// is idempotent.
func (b *FSBlobs) Delete(_ context.Context, digest string) error {
	if err := hash.Validate(digest); err != nil {
		return err
	}
	// Remove both copies: the same digest can exist loose and packed (for
	// example a plaintext and an encrypted encoding straddling the pack
	// threshold, or a crash-recovery duplicate). Deleting only one would
	// leave the supposedly deleted data readable.
	packErr := b.packDelete(digest)
	if packErr != nil && !errors.Is(packErr, errNotPacked) {
		return packErr
	}
	lock := b.looseLock(digest)
	lock.Lock()
	defer lock.Unlock()
	err := os.Remove(b.path(digest))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// Walk visits every stored digest. Garbage collection uses it to find blobs the
// database no longer references, for example after a crash between the blob
// write and the metadata commit.
func (b *FSBlobs) Walk(ctx context.Context, fn func(digest string, size int64, modTime time.Time) error) error {
	blobs := filepath.Join(b.root, "blobs")
	err := filepath.WalkDir(blobs, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if d.IsDir() {
			return nil
		}
		name := d.Name()
		if hash.Validate(name) != nil {
			return nil
		}
		// Only count a file that sits in its own shard: a blob in the wrong
		// directory is not reachable by Get, and counting it here would make
		// the integrity checker report a missing blob as present.
		if path != b.path(name) {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return err
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		return fn(name, info.Size(), info.ModTime())
	})
	if err != nil {
		return err
	}
	return b.walkPacks(ctx, fn)
}

// cleanTemp removes leftover partial uploads.
func (b *FSBlobs) cleanTemp() {
	tmp := filepath.Join(b.root, "tmp")
	entries, err := os.ReadDir(tmp)
	if err != nil {
		return
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "blob-") || strings.HasPrefix(e.Name(), "pack-") {
			_ = os.Remove(filepath.Join(tmp, e.Name()))
		}
	}
}

// VerifyDigest recomputes a blob's content address. It applies to unencrypted
// blobs only; encrypted blobs are verified by their AEAD tag on the client,
// since the server has no key.
func VerifyDigest(digest string, plain []byte) bool {
	return subtle.ConstantTimeCompare([]byte(digest), []byte(hash.Sum(plain))) == 1
}
