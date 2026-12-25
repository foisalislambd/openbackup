package maintenance

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"github.com/foisalislambd/openbackup/internal/api"
	"github.com/foisalislambd/openbackup/internal/hash"
	"github.com/foisalislambd/openbackup/internal/server/store"
)

// A pinned snapshot must not consume a GFS slot and evict an in-window copy.
func TestPlanRetentionPinnedDoesNotConsumeDailySlot(t *testing.T) {
	now := time.Date(2026, 6, 10, 18, 0, 0, 0, time.UTC)
	rows := []store.RetentionRow{
		snap("today", "dev", "", now.Add(-time.Hour), false, 30, 2, 0, 0),
		snap("yesterday", "dev", "", now.Add(-26*time.Hour), false, 30, 2, 0, 0),
		snap("pinned-old", "dev", "", now.Add(-10*24*time.Hour), true, 30, 2, 0, 0),
		snap("two-days", "dev", "", now.Add(-50*time.Hour), false, 30, 2, 0, 0),
	}
	keep := planRetention(rows, now)
	for _, id := range []string{"today", "yesterday", "pinned-old"} {
		if _, ok := keep[id]; !ok {
			t.Errorf("expected %s to be kept", id)
		}
	}
	if _, ok := keep["two-days"]; ok {
		t.Error("third daily copy should be dropped")
	}
}

// An absurd retention value must not overflow and expire everything.
func TestPlanRetentionHugeWindowDoesNotExpireEverything(t *testing.T) {
	now := time.Date(2026, 6, 10, 12, 0, 0, 0, time.UTC)
	rows := []store.RetentionRow{
		snap("new", "dev", "", now.Add(-24*time.Hour), false, 1<<40, 0, 0, 0),
		snap("old", "dev", "", now.Add(-400*24*time.Hour), false, 1<<40, 0, 0, 0),
	}
	keep := planRetention(rows, now)
	if _, ok := keep["old"]; !ok {
		t.Error("snapshot expired by an overflowing retention window")
	}
}

func auditRunner(t *testing.T) (*Runner, *store.DB, *store.FSBlobs, *store.User, *store.Device) {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	db, err := store.OpenDB(ctx, filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	blobs, err := store.NewFSBlobs(filepath.Join(dir, "blobs"))
	if err != nil {
		t.Fatal(err)
	}
	user, err := db.CreateUser(ctx, "owner@example.com", "hash", true)
	if err != nil {
		t.Fatal(err)
	}
	device, err := db.CreateDevice(ctx, store.Device{UserID: user.ID, Name: "laptop", Platform: "linux"}, "token-hash")
	if err != nil {
		t.Fatal(err)
	}
	return New(db, blobs, slog.New(slog.DiscardHandler)), db, blobs, user, device
}

// Check must report a chunk row whose blob is gone, and name the snapshot
// that would fail to restore. It must not delete a young orphan (upload in
// flight) or a blob a snapshot references even if its chunk row was lost.
func TestCheckFindsMissingBlobAndProtectsOrphans(t *testing.T) {
	ctx := context.Background()
	runner, db, blobs, user, device := auditRunner(t)

	// Complete snapshot referencing a chunk, then lose the blob.
	snapID, _, _, err := db.StartSnapshot(ctx, user.ID, device.ID, api.StartSnapshotRequest{Kind: api.SnapshotFull})
	if err != nil {
		t.Fatal(err)
	}
	payload := []byte("important data")
	digest := hash.Sum(payload)
	if _, err := blobs.Put(ctx, digest, payload); err != nil {
		t.Fatal(err)
	}
	if err := db.RegisterChunk(ctx, user.ID, digest, int64(len(payload)), int64(len(payload)), false); err != nil {
		t.Fatal(err)
	}
	if err := db.AddEntries(ctx, snapID, []api.Entry{
		{Path: "a.txt", Type: api.EntryFile, Size: int64(len(payload)), Digest: digest, Chunks: []string{digest}},
	}, nil); err != nil {
		t.Fatal(err)
	}
	if err := db.CompleteSnapshot(ctx, snapID, api.CompleteSnapshotRequest{}); err != nil {
		t.Fatal(err)
	}
	if err := blobs.Delete(ctx, digest); err != nil {
		t.Fatal(err)
	}

	// Young orphan: blob present, no metadata (upload in flight).
	orphanPayload := []byte("just uploaded")
	orphanDigest := hash.Sum(orphanPayload)
	if _, err := blobs.Put(ctx, orphanDigest, orphanPayload); err != nil {
		t.Fatal(err)
	}
	// Snapshot-referenced blob whose chunk row was lost.
	referencedPayload := []byte("referenced but row lost")
	referencedDigest := hash.Sum(referencedPayload)
	if _, err := blobs.Put(ctx, referencedDigest, referencedPayload); err != nil {
		t.Fatal(err)
	}
	if _, err := db.SQL().ExecContext(ctx,
		`INSERT INTO snapshot_chunks (snapshot_id, digest) VALUES (?, ?)`, snapID, referencedDigest); err != nil {
		t.Fatal(err)
	}

	result, err := runner.Check(ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	foundMissing := false
	for _, d := range result.MissingBlobs {
		if d == digest {
			foundMissing = true
		}
	}
	if !foundMissing {
		t.Fatalf("missing blob not reported: %+v", result)
	}
	foundSnap := false
	for _, id := range result.UnrestorableSnapshots {
		if id == snapID {
			foundSnap = true
		}
	}
	if !foundSnap {
		t.Fatalf("unrestorable snapshot not reported: %+v", result)
	}
	if _, ok := blobs.Has(ctx, orphanDigest); !ok {
		t.Fatal("young orphan was deleted by check --fix")
	}
	if _, ok := blobs.Has(ctx, referencedDigest); !ok {
		t.Fatal("snapshot-referenced blob was deleted as an orphan")
	}
}

type failingBlobs struct{ store.Blobs }

func (f failingBlobs) Get(context.Context, string) ([]byte, error) {
	return nil, errors.New("s3 timeout")
}

var _ io.Closer

// A transient storage error during the integrity sample is not corruption:
// no failure count, no alert.
func TestVerifySampleTransientErrorIsNotFailure(t *testing.T) {
	ctx := context.Background()
	runner, db, blobs, user, _ := auditRunner(t)
	payload := []byte("data")
	digest := hash.Sum(payload)
	if _, err := blobs.Put(ctx, digest, payload); err != nil {
		t.Fatal(err)
	}
	if err := db.RegisterChunk(ctx, user.ID, digest, int64(len(payload)), int64(len(payload)), false); err != nil {
		t.Fatal(err)
	}
	runner.blobs = failingBlobs{blobs}
	run, err := runner.VerifySample(ctx, 24)
	if err != nil {
		t.Fatal(err)
	}
	if run.Failed != 0 {
		t.Fatalf("transient error counted as failure: %+v", run)
	}
	alerts, err := db.ListOpenAlerts(ctx, user.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(alerts) != 0 {
		t.Fatalf("transient error raised alerts: %+v", alerts)
	}
}
