package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/foisalislambd/openbackup/internal/hash"
)

// sqliteMaxParams keeps generated IN clauses inside SQLite's variable limit.
const sqliteMaxParams = 500

// ChunkRegistration is one chunk row written by an upload.
type ChunkRegistration struct {
	Digest      string
	StoredBytes int64
	PlainBytes  int64
	Encrypted   bool
}

// RegisterChunks records many chunks in one transaction. A backup of thousands
// of small files would otherwise prepare and commit a statement per chunk.
func (db *DB) RegisterChunks(ctx context.Context, userID string, rows []ChunkRegistration) error {
	if len(rows) == 0 {
		return nil
	}
	tx, err := db.sql.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	// ON CONFLICT refreshes created_at: a re-uploaded (deduplicated) chunk is
	// in use by a backup happening now, so the GC grace period must restart.
	// Without this, a chunk first stored a year ago and referenced by no
	// snapshot could be collected in the window between upload and the entry
	// batch that references it. Sizes are not overwritten: the blob already
	// on disk is the old encoding, and its recorded size is the true one.
	chunkStmt, err := tx.PrepareContext(ctx,
		`INSERT INTO chunks (digest, stored_bytes, plain_bytes, encrypted, created_at) VALUES (?, ?, ?, ?, ?)
		 ON CONFLICT(digest) DO UPDATE SET created_at = excluded.created_at`)
	if err != nil {
		return err
	}
	defer chunkStmt.Close()
	acctStmt, err := tx.PrepareContext(ctx,
		`INSERT INTO account_chunks (user_id, digest) VALUES (?, ?) ON CONFLICT DO NOTHING`)
	if err != nil {
		return err
	}
	defer acctStmt.Close()
	now := nowMillis()
	for _, row := range rows {
		if err := hash.Validate(row.Digest); err != nil {
			return err
		}
		if row.StoredBytes < 0 || row.PlainBytes < 0 {
			return ErrConflict
		}
		if err := checkEncryptedVariant(ctx, tx, row.Digest, row.Encrypted); err != nil {
			return err
		}
		if _, err := chunkStmt.ExecContext(ctx, row.Digest, row.StoredBytes, row.PlainBytes, boolToInt(row.Encrypted), now); err != nil {
			return err
		}
		if _, err := acctStmt.ExecContext(ctx, userID, row.Digest); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// checkEncryptedVariant refuses to register a digest whose stored blob is the
// other encryption variant. A digest names the plaintext, but a plaintext blob
// and an encrypted blob for the same digest are different bytes and the store
// keeps only one of them; silently accepting the second upload would produce
// a snapshot that completes and then cannot be restored. Failing the upload
// loudly is the only safe answer until blobs are keyed by variant.
func checkEncryptedVariant(ctx context.Context, q interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}, digest string, encrypted bool) error {
	var existing int
	err := q.QueryRowContext(ctx, `SELECT encrypted FROM chunks WHERE digest = ?`, digest).Scan(&existing)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if (existing != 0) != encrypted {
		return ErrConflict
	}
	return nil
}

// RegisterChunk records a stored blob for an account. It is idempotent,
// matching the blob store, so a retried upload changes nothing. Both rows are
// written in one transaction: a crash between them would leave a chunk the
// account is told it does not have (or vice versa).
func (db *DB) RegisterChunk(ctx context.Context, userID, digest string, storedBytes, plainBytes int64, encrypted bool) error {
	if err := hash.Validate(digest); err != nil {
		return err
	}
	if storedBytes < 0 || plainBytes < 0 {
		return ErrConflict
	}
	tx, err := db.sql.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := checkEncryptedVariant(ctx, tx, digest, encrypted); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO chunks (digest, stored_bytes, plain_bytes, encrypted, created_at) VALUES (?, ?, ?, ?, ?)
		 ON CONFLICT(digest) DO UPDATE SET created_at = excluded.created_at`,
		digest, storedBytes, plainBytes, boolToInt(encrypted), nowMillis()); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO account_chunks (user_id, digest) VALUES (?, ?) ON CONFLICT DO NOTHING`,
		userID, digest); err != nil {
		return err
	}
	return tx.Commit()
}

// MissingChunks returns the digests the account does not have yet, preserving
// the caller's order. This is the hot path of every backup: one round trip
// tells the agent exactly what it must upload.
//
// "Have" knowledge is scoped to the calling account (chunks it uploaded or that
// its snapshots reference). A global answer would let any enrolled device probe
// whether any other tenant stores a given digest — an existence oracle. The
// blob store itself still deduplicates across accounts at Put time, so nothing
// is stored twice; only redundant uploads of already-present data are possible.
func (db *DB) MissingChunks(ctx context.Context, userID string, digests []string) ([]string, error) {
	if len(digests) == 0 {
		return nil, nil
	}
	present := make(map[string]struct{}, len(digests))
	for chunkStart := 0; chunkStart < len(digests); chunkStart += sqliteMaxParams {
		end := min(chunkStart+sqliteMaxParams, len(digests))
		batch := digests[chunkStart:end]

		placeholders := strings.TrimSuffix(strings.Repeat("?,", len(batch)), ",")
		args := make([]any, 0, 2*len(batch)+2)
		args = append(args, userID)
		for _, d := range batch {
			args = append(args, d)
		}
		args = append(args, userID)
		for _, d := range batch {
			args = append(args, d)
		}
		rows, err := db.sql.QueryContext(ctx,
			`SELECT digest FROM (
			     SELECT ac.digest AS digest FROM account_chunks ac
			     WHERE ac.user_id = ? AND ac.digest IN (`+placeholders+`)
			     UNION
			     SELECT sc.digest FROM snapshot_chunks sc
			     JOIN snapshots s ON s.id = sc.snapshot_id
			     WHERE s.user_id = ? AND sc.digest IN (`+placeholders+`)
			 ) GROUP BY digest`, args...)
		if err != nil {
			return nil, err
		}
		batchPresent := 0
		for rows.Next() {
			var d string
			if err := rows.Scan(&d); err != nil {
				rows.Close()
				return nil, err
			}
			present[d] = struct{}{}
			batchPresent++
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
		// Restart the GC grace period for chunks this account is about to rely
		// on. The agent will not re-upload a chunk we just called present, and
		// the entry batch referencing it may arrive hours later; without the
		// touch, GC could delete an old unreferenced chunk in between and the
		// backup would fail (or worse, complete against a missing blob).
		// Referenced chunks need no touch, so they are not rewritten.
		if batchPresent == 0 {
			continue
		}
		if _, err := db.sql.ExecContext(ctx, `
			UPDATE chunks SET created_at = ?
			WHERE digest IN (`+placeholders+`)
			  AND EXISTS (SELECT 1 FROM account_chunks ac WHERE ac.user_id = ? AND ac.digest = chunks.digest)
			  AND NOT EXISTS (SELECT 1 FROM snapshot_chunks sc WHERE sc.digest = chunks.digest)`,
			append([]any{nowMillis()}, append(batchArgs(batch), userID)...)...); err != nil {
			return nil, err
		}
	}

	missing := make([]string, 0, len(digests)-len(present))
	seen := make(map[string]struct{}, len(digests))
	for _, d := range digests {
		if _, ok := present[d]; ok {
			continue
		}
		if _, dup := seen[d]; dup {
			continue
		}
		seen[d] = struct{}{}
		missing = append(missing, d)
	}
	return missing, nil
}

func batchArgs(batch []string) []any {
	args := make([]any, len(batch))
	for i, d := range batch {
		args[i] = d
	}
	return args
}

// AccountChunkKnown reports whether the account has the chunk: either it
// uploaded the blob itself, or one of its snapshots references it. Chunk reads
// are gated on this so one account cannot fetch another account's data by
// guessing a digest.
func (db *DB) AccountChunkKnown(ctx context.Context, userID, digest string) (bool, error) {
	var known int
	err := db.sql.QueryRowContext(ctx,
		`SELECT CASE WHEN EXISTS (
		     SELECT 1 FROM account_chunks WHERE user_id = ? AND digest = ?
		 ) OR EXISTS (
		     SELECT 1 FROM snapshot_chunks sc
		     JOIN snapshots s ON s.id = sc.snapshot_id
		     WHERE s.user_id = ? AND sc.digest = ?
		 ) THEN 1 ELSE 0 END`,
		userID, digest, userID, digest).Scan(&known)
	if err != nil {
		return false, err
	}
	return known != 0, nil
}

// ChunkInfo describes a stored chunk.
type ChunkInfo struct {
	Digest      string
	StoredBytes int64
	PlainBytes  int64
	Encrypted   bool
}

// gcGrace keeps a freshly stored chunk even when no snapshot references it
// yet. Agents upload chunks before they publish the file list.
const gcGrace = 15 * time.Minute

// UnreferencedChunks lists chunks that no snapshot references, that are older
// than the grace period, and that are not covered by a backup still running.
// The list can go stale; ClaimUnreferencedChunk must confirm each digest
// before its blob is deleted.
func (db *DB) UnreferencedChunks(ctx context.Context, limit int) ([]ChunkInfo, error) {
	if limit <= 0 {
		limit = 1000
	}
	cutoff := nowMillis() - gcGrace.Milliseconds()
	rows, err := db.sql.QueryContext(ctx, `
		SELECT c.digest, c.stored_bytes, c.plain_bytes FROM chunks c
		WHERE NOT EXISTS (SELECT 1 FROM snapshot_chunks sc WHERE sc.digest = c.digest)
		  AND NOT EXISTS (
		    SELECT 1 FROM snapshots s
		    WHERE s.status = 'running' AND c.created_at >= s.started_at - ?
		  )
		  AND c.created_at < ?
		LIMIT ?`, gcGrace.Milliseconds(), cutoff, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ChunkInfo
	for rows.Next() {
		var info ChunkInfo
		if err := rows.Scan(&info.Digest, &info.StoredBytes, &info.PlainBytes); err != nil {
			return nil, err
		}
		out = append(out, info)
	}
	return out, rows.Err()
}

// DeleteChunkRow removes chunk metadata after its blob has been deleted.
// One transaction: a crash between the deletes would leave an account_chunks
// row claiming a chunk whose blob and metadata are gone, and the agent would
// be told not to re-upload it.
func (db *DB) DeleteChunkRow(ctx context.Context, digest string) error {
	tx, err := db.sql.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, q := range []string{
		`DELETE FROM chunks WHERE digest = ?`,
		`DELETE FROM account_chunks WHERE digest = ?`,
		`DELETE FROM integrity_state WHERE digest = ?`,
	} {
		if _, err := tx.ExecContext(ctx, q, digest); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// DeleteChunkRows removes metadata for many digests in one transaction.
func (db *DB) DeleteChunkRows(ctx context.Context, digests []string) error {
	if len(digests) == 0 {
		return nil
	}
	tx, err := db.sql.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	chunkStmt, err := tx.PrepareContext(ctx, `DELETE FROM chunks WHERE digest = ?`)
	if err != nil {
		return err
	}
	defer chunkStmt.Close()
	accountStmt, err := tx.PrepareContext(ctx, `DELETE FROM account_chunks WHERE digest = ?`)
	if err != nil {
		return err
	}
	defer accountStmt.Close()
	integrityStmt, err := tx.PrepareContext(ctx, `DELETE FROM integrity_state WHERE digest = ?`)
	if err != nil {
		return err
	}
	defer integrityStmt.Close()
	for _, digest := range digests {
		if _, err := chunkStmt.ExecContext(ctx, digest); err != nil {
			return err
		}
		if _, err := accountStmt.ExecContext(ctx, digest); err != nil {
			return err
		}
		if _, err := integrityStmt.ExecContext(ctx, digest); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// IsChunkKnown reports whether any metadata still refers to a digest: a chunk
// row, a snapshot reference, or an account that uploaded it. The integrity
// checker uses it to spot orphan blobs, and "orphan" must mean truly
// unreferenced — a blob whose chunk row was lost but which a snapshot still
// references is the only copy of that data and must never be deleted as an
// orphan.
func (db *DB) IsChunkKnown(ctx context.Context, digest string) (bool, error) {
	var known int
	err := db.sql.QueryRowContext(ctx, `SELECT CASE WHEN EXISTS (
	     SELECT 1 FROM chunks WHERE digest = ?
	 ) OR EXISTS (
	     SELECT 1 FROM snapshot_chunks WHERE digest = ?
	 ) OR EXISTS (
	     SELECT 1 FROM account_chunks WHERE digest = ?
	 ) THEN 1 ELSE 0 END`, digest, digest, digest).Scan(&known)
	if err != nil {
		return false, err
	}
	return known != 0, nil
}

// IterateChunks calls fn for every digest with a metadata row. fn must not
// query this database: the single connection is held by the open cursor.
func (db *DB) IterateChunks(ctx context.Context, fn func(digest string) error) error {
	rows, err := db.sql.QueryContext(ctx, `SELECT digest FROM chunks`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var digest string
		if err := rows.Scan(&digest); err != nil {
			return err
		}
		if err := fn(digest); err != nil {
			if errors.Is(err, ErrStopIteration) {
				return nil
			}
			return err
		}
	}
	return rows.Err()
}

// SnapshotsReferencingDigests lists snapshots that reference any of the given
// digests, in batches that stay inside SQLite's variable limit.
func (db *DB) SnapshotsReferencingDigests(ctx context.Context, digests []string) ([]string, error) {
	seen := make(map[string]struct{})
	var out []string
	for start := 0; start < len(digests); start += sqliteMaxParams {
		batch := digests[start:min(start+sqliteMaxParams, len(digests))]
		placeholders := strings.TrimSuffix(strings.Repeat("?,", len(batch)), ",")
		rows, err := db.sql.QueryContext(ctx,
			`SELECT DISTINCT snapshot_id FROM snapshot_chunks WHERE digest IN (`+placeholders+`)`,
			batchArgs(batch)...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return nil, err
			}
			if _, dup := seen[id]; !dup {
				seen[id] = struct{}{}
				out = append(out, id)
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
	}
	return out, nil
}

// ClaimUnreferencedChunk deletes the metadata row only when digest is still
// unreferenced under the same rules as UnreferencedChunks, then runs deleteBlob
// before the transaction commits. AddEntries takes the same write lock, so it
// cannot publish a reference between the check and the blob delete. deleteBlob
// failure rolls the row back; the next pass tries again.
func (db *DB) ClaimUnreferencedChunk(ctx context.Context, digest string, deleteBlob func() error) (bool, error) {
	tx, err := db.sql.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	cutoff := nowMillis() - gcGrace.Milliseconds()
	res, err := tx.ExecContext(ctx, `
		DELETE FROM chunks WHERE digest = ?
		  AND NOT EXISTS (SELECT 1 FROM snapshot_chunks sc WHERE sc.digest = chunks.digest)
		  AND NOT EXISTS (
		    SELECT 1 FROM snapshots s
		    WHERE s.status = 'running' AND chunks.created_at >= s.started_at - ?
		  )
		  AND created_at < ?`, digest, gcGrace.Milliseconds(), cutoff)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	if n == 0 {
		return false, nil
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM account_chunks WHERE digest = ?`, digest); err != nil {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM integrity_state WHERE digest = ?`, digest); err != nil {
		return false, err
	}
	if deleteBlob != nil {
		if err := deleteBlob(); err != nil {
			return false, err
		}
	}
	// The blob delete is already done. A kill here rolls the row back, so the
	// deletion was not acknowledged. Nothing that committed a snapshot
	// reference can be in this branch: the DELETE matched zero rows otherwise.
	crashWait("gc-before-commit")
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

// ClaimUnreferencedChunks is ClaimUnreferencedChunk for a batch: every digest
// is rechecked and claimed in one write transaction, then deleteBlobs is
// called once with the digests that were actually claimed (so the blob store
// can compact each pack once instead of once per deleted member). If
// deleteBlobs fails, the whole batch rolls back and a later pass retries;
// blobs already deleted by a partially-failed deleteBlobs belong to chunks
// that were verified unreferenced, so no live data is lost.
func (db *DB) ClaimUnreferencedChunks(ctx context.Context, digests []string, deleteBlobs func(claimed []string) error) ([]string, error) {
	if len(digests) == 0 {
		return nil, nil
	}
	tx, err := db.sql.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	cutoff := nowMillis() - gcGrace.Milliseconds()
	var claimed []string
	for _, digest := range digests {
		res, err := tx.ExecContext(ctx, `
			DELETE FROM chunks WHERE digest = ?
			  AND NOT EXISTS (SELECT 1 FROM snapshot_chunks sc WHERE sc.digest = chunks.digest)
			  AND NOT EXISTS (
			    SELECT 1 FROM snapshots s
			    WHERE s.status = 'running' AND chunks.created_at >= s.started_at - ?
			  )
			  AND created_at < ?`, digest, gcGrace.Milliseconds(), cutoff)
		if err != nil {
			return nil, err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return nil, err
		}
		if n == 0 {
			continue
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM account_chunks WHERE digest = ?`, digest); err != nil {
			return nil, err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM integrity_state WHERE digest = ?`, digest); err != nil {
			return nil, err
		}
		claimed = append(claimed, digest)
	}
	if len(claimed) == 0 {
		return nil, nil
	}
	if deleteBlobs != nil {
		if err := deleteBlobs(claimed); err != nil {
			return nil, err
		}
	}
	crashWait("gc-before-commit")
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return claimed, nil
}

// IterateSnapshotChunks calls fn for every digest referenced by a snapshot.
// fn returning ErrStopIteration ends the walk without an error. fn must not
// query this database: the single connection is held by the open cursor, so a
// nested query would block until the context expires.
func (db *DB) IterateSnapshotChunks(ctx context.Context, snapshotID string, fn func(digest string) error) error {
	rows, err := db.sql.QueryContext(ctx, `SELECT digest FROM snapshot_chunks WHERE snapshot_id = ?`, snapshotID)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var digest string
		if err := rows.Scan(&digest); err != nil {
			return err
		}
		if err := fn(digest); err != nil {
			if errors.Is(err, ErrStopIteration) {
				return nil
			}
			return err
		}
	}
	return rows.Err()
}

// ErrStopIteration ends IterateSnapshotChunks early.
var ErrStopIteration = errors.New("store: stop iteration")
