package store

import (
	"context"
	"errors"
	"io"
	"time"
)

// maxBlobBytes bounds a whole-blob read. A real chunk is at most a few MiB
// (the upload path caps requests well below this); anything larger in the
// store is corruption or a planted object, and reading it whole would let it
// exhaust server memory. Streaming callers use Open instead.
const maxBlobBytes = 128 << 20

// ErrBlobNotFound is returned when a digest is not stored.
var ErrBlobNotFound = errors.New("store: blob not found")

// ErrBlobCorrupt marks structural damage in stored bytes (bad pack header,
// index pointing outside the file, unsupported pack version, oversized
// blob). It is definitive — retrying will not heal it — unlike a transient
// storage error such as an S3 timeout, so integrity checks must alarm on it
// rather than treating it as "could not read right now".
var ErrBlobCorrupt = errors.New("store: blob corrupt")

// Blobs is the content-addressed object store behind the server.
//
// Two implementations ship: the local filesystem, which is the default because
// a self-hosted VPS already has a disk, and S3-compatible object storage
// (AWS S3, MinIO, Backblaze B2, Hetzner, Wasabi) for when backups outgrow it.
// Everything above this interface is storage agnostic, so switching is a config
// change plus a copy of the blobs directory.
//
// Every method must be safe for concurrent use, and Put must be idempotent:
// content addressing means re-uploading a digest can never change its bytes.
type Blobs interface {
	// Has reports whether a blob exists and its stored size.
	Has(ctx context.Context, digest string) (int64, bool)
	// Put stores a blob, returning the bytes newly written (0 when it already
	// existed).
	Put(ctx context.Context, digest string, blob []byte) (int64, error)
	// Get reads a whole blob.
	Get(ctx context.Context, digest string) ([]byte, error)
	// Open streams a blob.
	Open(ctx context.Context, digest string) (io.ReadCloser, int64, error)
	// Delete removes a blob; a missing blob is not an error.
	Delete(ctx context.Context, digest string) error
	// Walk visits every stored digest, used by the integrity checker.
	// modTime is when the blob was stored (zero when unknown); the checker
	// uses it to avoid deleting a blob whose upload is still in flight.
	Walk(ctx context.Context, fn func(digest string, size int64, modTime time.Time) error) error
	// Location is a human readable description for logs and the dashboard.
	Location() string
	// FreeBytes reports remaining capacity, or -1 when unknown (object stores
	// generally cannot answer this).
	FreeBytes() int64
}
