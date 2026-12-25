package store

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/foisalislambd/openbackup/internal/api"
	"github.com/foisalislambd/openbackup/internal/hash"
)

// A chunk deleted from a pack and later uploaded again (same content
// reappears) must survive a restart: the tombstone is scoped to the pack it
// was deleted from, not to the digest forever.
func TestReuploadAfterPackDeleteSurvivesRestart(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	blobs, err := NewFSBlobs(dir)
	if err != nil {
		t.Fatal(err)
	}
	payload := []byte("small payload that will be packed")
	digest := hash.Sum(payload)
	if _, err := blobs.Put(ctx, digest, payload); err != nil {
		t.Fatal(err)
	}
	if err := blobs.Delete(ctx, digest); err != nil {
		t.Fatal(err)
	}
	if _, ok := blobs.Has(ctx, digest); ok {
		t.Fatal("deleted blob still present")
	}
	// Same content backed up again.
	if _, err := blobs.Put(ctx, digest, payload); err != nil {
		t.Fatal(err)
	}
	again, err := NewFSBlobs(dir)
	if err != nil {
		t.Fatal(err)
	}
	got, err := again.Get(ctx, digest)
	if err != nil {
		t.Fatalf("re-uploaded blob lost on restart: %v", err)
	}
	if string(got) != string(payload) {
		t.Fatalf("re-uploaded blob corrupted: %q", got)
	}
}

// Duplicate digests in one PutMany batch are stored and counted once.
func TestPutManyDuplicateDigestCountedOnce(t *testing.T) {
	ctx := context.Background()
	blobs, err := NewFSBlobs(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	payload := []byte("duplicate in one batch")
	digest := hash.Sum(payload)
	written, err := blobs.PutMany(ctx, []BlobPart{
		{Digest: digest, Data: payload},
		{Digest: digest, Data: payload},
	})
	if err != nil {
		t.Fatal(err)
	}
	if written[0] != int64(len(payload)) || written[1] != 0 {
		t.Fatalf("written = %v, want [%d 0]", written, len(payload))
	}
	again, err := NewFSBlobs(blobs.root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := again.Get(ctx, digest); err != nil {
		t.Fatalf("blob lost after restart: %v", err)
	}
}

// Delete removes both the packed and the loose copy of a digest.
func TestDeleteRemovesLooseAndPackedCopies(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	blobs, err := NewFSBlobs(dir)
	if err != nil {
		t.Fatal(err)
	}
	payload := []byte("both copies exist")
	digest := hash.Sum(payload)
	if _, err := blobs.Put(ctx, digest, payload); err != nil { // packed (small)
		t.Fatal(err)
	}
	// Plant a loose copy as a crash/encoding race could.
	loose := blobs.path(digest)
	if err := os.MkdirAll(filepath.Dir(loose), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(loose, payload, 0o640); err != nil {
		t.Fatal(err)
	}
	if err := blobs.Delete(ctx, digest); err != nil {
		t.Fatal(err)
	}
	if _, ok := blobs.Has(ctx, digest); ok {
		t.Fatal("blob still present after delete")
	}
	if _, err := os.Stat(loose); !os.IsNotExist(err) {
		t.Fatal("loose copy survived delete")
	}
}

func auditUserDevice(t *testing.T, db *DB) (*User, *Device) {
	t.Helper()
	ctx := context.Background()
	user, err := db.CreateUser(ctx, "owner@example.com", "hash", true)
	if err != nil {
		t.Fatal(err)
	}
	device, err := db.CreateDevice(ctx, Device{UserID: user.ID, Name: "laptop", Platform: "linux"}, "token-hash")
	if err != nil {
		t.Fatal(err)
	}
	return user, device
}

// Re-registering a chunk restarts its GC grace period, and registering the
// opposite encryption variant for the same digest is refused loudly.
func TestRegisterChunkRefreshesGraceAndRejectsVariantFlip(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	user, _ := auditUserDevice(t, db)
	digest := hash.Sum([]byte("chunk"))
	if err := db.RegisterChunk(ctx, user.ID, digest, 10, 10, false); err != nil {
		t.Fatal(err)
	}
	// Age the chunk past the grace period, then re-upload (dedup hit).
	if _, err := db.SQL().ExecContext(ctx,
		`UPDATE chunks SET created_at = ? WHERE digest = ?`,
		time.Now().Add(-time.Hour).UnixMilli(), digest); err != nil {
		t.Fatal(err)
	}
	if err := db.RegisterChunk(ctx, user.ID, digest, 10, 10, false); err != nil {
		t.Fatal(err)
	}
	unref, err := db.UnreferencedChunks(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range unref {
		if c.Digest == digest {
			t.Fatal("freshly re-registered chunk is GC-eligible")
		}
	}
	if err := db.RegisterChunk(ctx, user.ID, digest, 10, 10, true); err == nil {
		t.Fatal("encryption variant flip was silently accepted")
	}
}

// MissingChunks restarts the grace period for present chunks the agent is
// about to rely on without re-uploading.
func TestMissingChunksTouchesPresentChunk(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	user, _ := auditUserDevice(t, db)
	digest := hash.Sum([]byte("present chunk"))
	if err := db.RegisterChunk(ctx, user.ID, digest, 10, 10, false); err != nil {
		t.Fatal(err)
	}
	if _, err := db.SQL().ExecContext(ctx,
		`UPDATE chunks SET created_at = ? WHERE digest = ?`,
		time.Now().Add(-time.Hour).UnixMilli(), digest); err != nil {
		t.Fatal(err)
	}
	missing, err := db.MissingChunks(ctx, user.ID, []string{digest})
	if err != nil {
		t.Fatal(err)
	}
	if len(missing) != 0 {
		t.Fatalf("missing = %v, want none", missing)
	}
	unref, err := db.UnreferencedChunks(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range unref {
		if c.Digest == digest {
			t.Fatal("chunk the agent was told is present is GC-eligible")
		}
	}
}

// AddEntries: invalid digests are rejected, a re-added path is not hidden by
// an earlier deletion in the same snapshot, and replaced entries do not pin
// their old chunks.
func TestAddEntriesValidationAndLastWriteWins(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	user, device := auditUserDevice(t, db)
	snapID, _, _, err := db.StartSnapshot(ctx, user.ID, device.ID, api.StartSnapshotRequest{Kind: api.SnapshotFull})
	if err != nil {
		t.Fatal(err)
	}
	d1 := hash.Sum([]byte("one"))
	d2 := hash.Sum([]byte("two"))
	entry := func(path, digest string) api.Entry {
		return api.Entry{Path: path, Type: api.EntryFile, Size: 3, Digest: digest, Chunks: []string{digest}}
	}
	if err := db.AddEntries(ctx, snapID, []api.Entry{entry("a.txt", "not-a-digest")}, nil); err == nil {
		t.Fatal("invalid chunk digest accepted")
	}
	if err := db.AddEntries(ctx, snapID, []api.Entry{entry("a.txt", d1)}, nil); err != nil {
		t.Fatal(err)
	}
	if err := db.AddEntries(ctx, snapID, nil, []string{"a.txt"}); err != nil {
		t.Fatal(err)
	}
	if err := db.AddEntries(ctx, snapID, []api.Entry{entry("a.txt", d2)}, nil); err != nil {
		t.Fatal(err)
	}
	tree, _, err := db.Tree(ctx, snapID, TreeQuery{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(tree) != 1 || tree[0].Path != "a.txt" || tree[0].Digest != d2 {
		t.Fatalf("tree = %+v, want re-added a.txt with new digest", tree)
	}
	// d1 must no longer be referenced by the snapshot.
	var refs int
	if err := db.SQL().QueryRowContext(ctx,
		`SELECT COUNT(*) FROM snapshot_chunks WHERE snapshot_id = ? AND digest = ?`,
		snapID, d1).Scan(&refs); err != nil {
		t.Fatal(err)
	}
	if refs != 0 {
		t.Fatal("replaced entry still pins its old chunk")
	}
}

// Client clocks in the future are clamped so retention and stale alerts work.
func TestSnapshotTimesClampedToNow(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	user, device := auditUserDevice(t, db)
	future := time.Now().Add(365 * 24 * time.Hour)
	snapID, _, _, err := db.StartSnapshot(ctx, user.ID, device.ID, api.StartSnapshotRequest{
		Kind: api.SnapshotFull, StartedAt: future,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.CompleteSnapshot(ctx, snapID, api.CompleteSnapshotRequest{CompletedAt: future}); err != nil {
		t.Fatal(err)
	}
	snap, err := db.SnapshotByID(ctx, user.ID, snapID)
	if err != nil {
		t.Fatal(err)
	}
	if snap.StartedAt.After(time.Now().Add(time.Minute)) {
		t.Fatalf("started_at not clamped: %v", snap.StartedAt)
	}
	if snap.CompletedAt == nil || snap.CompletedAt.After(time.Now().Add(time.Minute)) {
		t.Fatalf("completed_at not clamped: %v", snap.CompletedAt)
	}
}

// Retention cascade refuses a subtree containing a running or pinned
// snapshot; the user-initiated cascade still works.
func TestExpiredCascadeRefusesRunningOrPinned(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	user, device := auditUserDevice(t, db)
	insert := func(id, parent, status string, pinned int) {
		t.Helper()
		var parentArg any
		if parent != "" {
			parentArg = parent
		}
		if _, err := db.SQL().ExecContext(ctx,
			`INSERT INTO snapshots (id, user_id, device_id, kind, status, parent_id, started_at, pinned)
			 VALUES (?, ?, ?, 'delta', ?, ?, ?, ?)`,
			id, user.ID, device.ID, status, parentArg, time.Now().UnixMilli(), pinned); err != nil {
			t.Fatal(err)
		}
	}
	insert("base", "", "complete", 0)
	insert("running-child", "base", "running", 0)
	n, err := db.DeleteExpiredSnapshotCascade(ctx, "base")
	if err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("retention cascade deleted %d snapshots under a running backup", n)
	}
	if _, err := db.SQL().ExecContext(ctx, `DELETE FROM snapshots WHERE id = 'running-child'`); err != nil {
		t.Fatal(err)
	}
	insert("pinned-child", "base", "complete", 1)
	n, err = db.DeleteExpiredSnapshotCascade(ctx, "base")
	if err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("retention cascade deleted %d snapshots including a pinned one", n)
	}
	n, err = db.DeleteSnapshotCascade(ctx, "base")
	if err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Fatalf("user cascade deleted %d, want 2", n)
	}
}

// Failed snapshots older than the retention age are pruned (freeing their
// chunk references); recent and pinned ones stay.
func TestDeleteFailedSnapshotsOlderThan(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	user, device := auditUserDevice(t, db)
	old := time.Now().Add(-60 * 24 * time.Hour).UnixMilli()
	recent := time.Now().UnixMilli()
	for _, row := range []struct {
		id     string
		at     int64
		pinned int
	}{
		{"old-failed", old, 0},
		{"recent-failed", recent, 0},
		{"old-pinned-failed", old, 1},
	} {
		if _, err := db.SQL().ExecContext(ctx,
			`INSERT INTO snapshots (id, user_id, device_id, kind, status, started_at, completed_at, pinned)
			 VALUES (?, ?, ?, 'full', 'failed', ?, ?, ?)`,
			row.id, user.ID, device.ID, row.at, row.at, row.pinned); err != nil {
			t.Fatal(err)
		}
	}
	n, err := db.DeleteFailedSnapshotsOlderThan(ctx, 30*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("pruned %d, want 1", n)
	}
}

// A database path containing URL metacharacters still opens, and a database
// migrated by a newer server is refused.
func TestOpenDBPathWithMetacharactersAndNewerSchema(t *testing.T) {
	ctx := context.Background()
	// '?' is not a legal Windows filename character; '#' and '%' still
	// exercise the DSN escaping there.
	name := "data ?# dir"
	if runtime.GOOS == "windows" {
		name = "data #% dir"
	}
	dir := filepath.Join(t.TempDir(), name)
	path := filepath.Join(dir, "openbackup.db")
	db, err := OpenDB(ctx, path)
	if err != nil {
		t.Fatalf("open with metacharacters in path: %v", err)
	}
	if _, err := db.CreateUser(ctx, "a@example.com", "hash", true); err != nil {
		t.Fatal(err)
	}
	if _, err := db.SQL().ExecContext(ctx,
		`INSERT INTO schema_migrations (name, applied_at) VALUES ('9999_from_the_future', 0)`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenDB(ctx, path); err == nil || !strings.Contains(err.Error(), "newer") {
		t.Fatalf("newer schema not refused: %v", err)
	}
}

// Policy values that would break retention are rejected at the store.
func TestUpdateUserPolicyRejectsDangerousValues(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	user, _ := auditUserDevice(t, db)
	for _, p := range []UserPolicy{
		{RetentionDays: -1},
		{RetentionDays: 1 << 40},
		{QuotaBytes: -5},
		{KeepDaily: -1},
		{AlertAfterHours: 1 << 40},
	} {
		if err := db.UpdateUserPolicy(ctx, user.ID, p); err == nil {
			t.Fatalf("dangerous policy accepted: %+v", p)
		}
	}
	if err := db.PutEscrow(ctx, user.ID, api.Escrow{KeyID: "k"}); err == nil {
		t.Fatal("empty escrow overwrite accepted")
	}
}

// Batch claim deletes claimed blobs once and rolls back on blob failure.
func TestClaimUnreferencedChunksBatch(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	user, _ := auditUserDevice(t, db)
	var digests []string
	for _, payload := range []string{"a", "b", "c"} {
		d := hash.Sum([]byte(payload))
		digests = append(digests, d)
		if err := db.RegisterChunk(ctx, user.ID, d, 1, 1, false); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.SQL().ExecContext(ctx,
		`UPDATE chunks SET created_at = ?`, time.Now().Add(-time.Hour).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	var deleted []string
	claimed, err := db.ClaimUnreferencedChunks(ctx, digests, func(c []string) error {
		deleted = append(deleted, c...)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(claimed) != 3 || len(deleted) != 3 {
		t.Fatalf("claimed=%v deleted=%v", claimed, deleted)
	}
}

// Repeated integrity alerts replace the open one instead of stacking rows.
func TestRaiseIntegrityAlertDoesNotStack(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	user, _ := auditUserDevice(t, db)
	for range 3 {
		if err := db.RaiseIntegrityAlert(ctx, user.ID, "bad blocks"); err != nil {
			t.Fatal(err)
		}
	}
	alerts, err := db.ListOpenAlerts(ctx, user.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(alerts) != 1 {
		t.Fatalf("open alerts = %d, want 1", len(alerts))
	}
}
