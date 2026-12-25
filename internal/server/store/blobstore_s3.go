package store

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"

	"github.com/foisalislambd/openbackup/internal/hash"
)

// S3Config configures the object storage backend.
type S3Config struct {
	// Endpoint is the host, for example "s3.amazonaws.com" or "minio:9000".
	Endpoint string
	Bucket   string
	// Prefix namespaces the objects inside the bucket, so one bucket can hold
	// several deployments.
	Prefix    string
	AccessKey string
	SecretKey string
	Region    string
	UseSSL    bool
}

// S3Blobs stores blobs in an S3-compatible object store.
type S3Blobs struct {
	client *minio.Client
	cfg    S3Config
}

var _ Blobs = (*S3Blobs)(nil)

// NewS3Blobs connects to object storage and ensures the bucket exists.
func NewS3Blobs(ctx context.Context, cfg S3Config) (*S3Blobs, error) {
	if cfg.Endpoint == "" || cfg.Bucket == "" {
		return nil, errors.New("store: S3 endpoint and bucket are required")
	}
	if (cfg.AccessKey == "") != (cfg.SecretKey == "") {
		return nil, errors.New("store: S3 access key and secret key must be set together")
	}
	opts := &minio.Options{Secure: cfg.UseSSL, Region: cfg.Region}
	if cfg.AccessKey != "" {
		opts.Creds = credentials.NewStaticV4(cfg.AccessKey, cfg.SecretKey, "")
	}
	// With no static keys, minio falls back to its credential chain
	// (environment, shared config, instance role), which is how S3 on AWS
	// is normally deployed.
	client, err := minio.New(cfg.Endpoint, opts)
	if err != nil {
		return nil, fmt.Errorf("store: connect to object storage: %w", err)
	}
	exists, err := client.BucketExists(ctx, cfg.Bucket)
	if err != nil {
		return nil, fmt.Errorf("store: check bucket %q: %w", cfg.Bucket, err)
	}
	if !exists {
		// Creating the bucket keeps the one-command install working against a
		// fresh MinIO container.
		if err := client.MakeBucket(ctx, cfg.Bucket, minio.MakeBucketOptions{Region: cfg.Region}); err != nil {
			return nil, fmt.Errorf("store: create bucket %q: %w", cfg.Bucket, err)
		}
	}
	cfg.Prefix = strings.Trim(cfg.Prefix, "/")
	if strings.Contains(cfg.Prefix, "..") || strings.Contains(cfg.Prefix, "\\") {
		return nil, errors.New("store: S3 prefix must be a plain key prefix")
	}
	return &S3Blobs{client: client, cfg: cfg}, nil
}

// Location describes the bucket for logs and the dashboard.
func (b *S3Blobs) Location() string {
	if b.cfg.Prefix != "" {
		return fmt.Sprintf("s3://%s/%s (%s)", b.cfg.Bucket, b.cfg.Prefix, b.cfg.Endpoint)
	}
	return fmt.Sprintf("s3://%s (%s)", b.cfg.Bucket, b.cfg.Endpoint)
}

// FreeBytes is unknowable for object storage, which is effectively unbounded.
func (b *S3Blobs) FreeBytes() int64 { return -1 }

// key mirrors the filesystem sharding so a bucket can be synced to disk and
// back without rewriting object names.
func (b *S3Blobs) key(digest string) string {
	parts := []string{"blobs", digest[0:2], digest[2:4], digest}
	if b.cfg.Prefix != "" {
		parts = append([]string{b.cfg.Prefix}, parts...)
	}
	return strings.Join(parts, "/")
}

// Has reports whether an object exists.
func (b *S3Blobs) Has(ctx context.Context, digest string) (int64, bool) {
	if err := hash.Validate(digest); err != nil {
		return 0, false
	}
	info, err := b.client.StatObject(ctx, b.cfg.Bucket, b.key(digest), minio.StatObjectOptions{})
	if err != nil {
		return 0, false
	}
	return info.Size, true
}

// Put uploads a blob unless it is already present.
func (b *S3Blobs) Put(ctx context.Context, digest string, blob []byte) (int64, error) {
	if err := hash.Validate(digest); err != nil {
		return 0, err
	}
	if _, exists := b.Has(ctx, digest); exists {
		return 0, nil
	}
	_, err := b.client.PutObject(ctx, b.cfg.Bucket, b.key(digest), bytes.NewReader(blob), int64(len(blob)),
		minio.PutObjectOptions{ContentType: "application/octet-stream"})
	if err != nil {
		return 0, fmt.Errorf("store: upload blob: %w", err)
	}
	return int64(len(blob)), nil
}

// Get downloads a whole blob.
func (b *S3Blobs) Get(ctx context.Context, digest string) ([]byte, error) {
	rc, size, err := b.Open(ctx, digest)
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	if size > maxBlobBytes {
		return nil, fmt.Errorf("store: blob %s is %d bytes, over the %d byte limit: %w", digest, size, maxBlobBytes, ErrBlobCorrupt)
	}
	buf := bytes.NewBuffer(make([]byte, 0, max(size, 0)))
	// LimitReader as well as the size check: a lying or racing object must
	// not be able to grow the buffer without bound.
	if _, err := io.Copy(buf, io.LimitReader(rc, maxBlobBytes+1)); err != nil {
		return nil, err
	}
	if int64(buf.Len()) > maxBlobBytes {
		return nil, fmt.Errorf("store: blob %s exceeds the %d byte limit: %w", digest, maxBlobBytes, ErrBlobCorrupt)
	}
	return buf.Bytes(), nil
}

// Open streams a blob.
func (b *S3Blobs) Open(ctx context.Context, digest string) (io.ReadCloser, int64, error) {
	if err := hash.Validate(digest); err != nil {
		return nil, 0, err
	}
	obj, err := b.client.GetObject(ctx, b.cfg.Bucket, b.key(digest), minio.GetObjectOptions{})
	if err != nil {
		return nil, 0, translateS3Error(err)
	}
	// GetObject is lazy, so the first Stat is what surfaces a missing object.
	info, err := obj.Stat()
	if err != nil {
		_ = obj.Close()
		return nil, 0, translateS3Error(err)
	}
	return obj, info.Size, nil
}

// Delete removes an object.
func (b *S3Blobs) Delete(ctx context.Context, digest string) error {
	if err := hash.Validate(digest); err != nil {
		return err
	}
	err := b.client.RemoveObject(ctx, b.cfg.Bucket, b.key(digest), minio.RemoveObjectOptions{})
	if err != nil && !errors.Is(translateS3Error(err), ErrBlobNotFound) {
		return err
	}
	return nil
}

// Walk lists every stored object.
func (b *S3Blobs) Walk(ctx context.Context, fn func(digest string, size int64, modTime time.Time) error) error {
	prefix := "blobs/"
	if b.cfg.Prefix != "" {
		prefix = b.cfg.Prefix + "/blobs/"
	}
	for obj := range b.client.ListObjects(ctx, b.cfg.Bucket, minio.ListObjectsOptions{
		Prefix:    prefix,
		Recursive: true,
	}) {
		if obj.Err != nil {
			return obj.Err
		}
		// Only count objects in their own shard, matching key(): an object
		// elsewhere in the bucket is not reachable by Get and must not make
		// the integrity checker report a missing blob as present.
		rel := strings.TrimPrefix(obj.Key, prefix)
		parts := strings.Split(rel, "/")
		if len(parts) != 3 {
			continue
		}
		name := parts[2]
		if hash.Validate(name) != nil || parts[0] != name[0:2] || parts[1] != name[2:4] {
			continue
		}
		if err := fn(name, obj.Size, obj.LastModified); err != nil {
			return err
		}
	}
	return ctx.Err()
}

// DeleteMany removes many objects. S3 has no pack to compact, so this is a
// loop, but it gives maintenance one code path for both backends.
func (b *S3Blobs) DeleteMany(ctx context.Context, digests []string) error {
	for _, digest := range digests {
		if err := b.Delete(ctx, digest); err != nil {
			return err
		}
	}
	return nil
}

// translateS3Error maps a missing object onto the shared sentinel so callers do
// not need to know which backend they are talking to.
func translateS3Error(err error) error {
	if err == nil {
		return nil
	}
	resp := minio.ToErrorResponse(err)
	if resp.StatusCode == http.StatusNotFound || resp.Code == "NoSuchKey" {
		return ErrBlobNotFound
	}
	return err
}
