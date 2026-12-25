package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/foisalislambd/openbackup/internal/api"
	"github.com/foisalislambd/openbackup/internal/hash"
	"github.com/foisalislambd/openbackup/internal/idgen"
)

// maxChainLength bounds how many delta snapshots may build on one full
// snapshot. Agents are told to run a full walk periodically; this is the
// backstop that keeps tree resolution fast and restores predictable.
const maxChainLength = 64

// StartSnapshot opens a snapshot for a device.
//
// The parent check and the insert happen in one write transaction: without
// that, retention could delete the parent between the check and the insert,
// leaving a delta whose base is gone and which can never be restored.
func (db *DB) StartSnapshot(ctx context.Context, userID, deviceID string, req api.StartSnapshotRequest) (string, api.SnapshotKind, string, error) {
	if len(req.Roots) > 1024 {
		return "", "", "", ErrConflict
	}
	roots, err := json.Marshal(req.Roots)
	if err != nil {
		return "", "", "", err
	}
	if len(roots) > 256<<10 {
		return "", "", "", ErrConflict
	}
	kind := req.Kind
	if kind != api.SnapshotDelta {
		kind = api.SnapshotFull
	}
	parent := req.ParentID

	tx, err := db.sql.BeginTx(ctx, nil)
	if err != nil {
		return "", "", "", err
	}
	defer func() { _ = tx.Rollback() }()

	if kind == api.SnapshotDelta {
		// Refuse to chain onto a parent that is not a completed snapshot owned by
		// this same device. Cross-account or foreign-device parents would leak
		// another tree into restores; an unresolvable / over-long chain would
		// produce a snapshot that cannot be restored.
		ok, err := deltaParentOK(ctx, tx, userID, deviceID, parent)
		if err != nil {
			return "", "", "", err
		}
		chain, chainErr := snapshotChain(ctx, tx, parent)
		if !ok || chainErr != nil || len(chain) == 0 || len(chain) >= maxChainLength {
			kind = api.SnapshotFull
			parent = ""
		}
	} else {
		parent = ""
	}

	id := idgen.NewPrefixed("snp")
	now := time.Now().UTC()
	started := req.StartedAt
	if started.IsZero() || started.After(now) {
		// A client clock in the future must not mint a snapshot that retention
		// can never expire and that always sorts as the newest.
		started = now
	}
	var parentArg any
	if parent != "" {
		parentArg = parent
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO snapshots (id, user_id, device_id, kind, status, parent_id, started_at, updated_at, roots)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		id, userID, deviceID, string(kind), api.SnapshotStatusRunning, parentArg, toMillis(started),
		toMillis(now), string(roots)); err != nil {
		return "", "", "", err
	}
	if err := tx.Commit(); err != nil {
		return "", "", "", err
	}
	return id, kind, parent, nil
}

// querier is the subset of *sql.DB / *sql.Tx the chain helpers need, so the
// same checks can run inside the caller's write transaction.
type querier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// deltaParentOK reports whether parent is a completed snapshot belonging to this
// device (and therefore this account).
func deltaParentOK(ctx context.Context, q querier, userID, deviceID, parent string) (bool, error) {
	if parent == "" {
		return false, nil
	}
	var owner, device, status string
	err := q.QueryRowContext(ctx,
		`SELECT user_id, device_id, status FROM snapshots WHERE id = ?`, parent).
		Scan(&owner, &device, &status)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return owner == userID && device == deviceID && status == api.SnapshotStatusComplete, nil
}

// AddEntries appends a batch of entries and deletions to an open snapshot.
// Everything happens in one transaction so a dropped connection mid-batch
// leaves no half-written state; the agent simply resends the batch.
func (db *DB) AddEntries(ctx context.Context, snapshotID string, entries []api.Entry, deleted []string) error {
	if len(entries) == 0 && len(deleted) == 0 {
		return nil
	}
	tx, err := db.sql.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	var status string
	err = tx.QueryRowContext(ctx, `SELECT status FROM snapshots WHERE id = ?`, snapshotID).Scan(&status)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if status != api.SnapshotStatusRunning {
		return fmt.Errorf("%w: snapshot is %s", ErrConflict, status)
	}

	// Touch the activity timestamp: the stale-snapshot reaper measures from the
	// last progress, not from when the backup started, so a multi-hour first
	// backup that is steadily uploading is never killed mid-flight.
	if _, err := tx.ExecContext(ctx,
		`UPDATE snapshots SET updated_at = ? WHERE id = ?`, nowMillis(), snapshotID); err != nil {
		return err
	}

	entryStmt, err := tx.PrepareContext(ctx,
		`INSERT INTO entries (snapshot_id, path, type, size, mode, mtime, digest, link_target, chunks)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(snapshot_id, path) DO UPDATE SET type = excluded.type, size = excluded.size,
		   mode = excluded.mode, mtime = excluded.mtime, digest = excluded.digest,
		   link_target = excluded.link_target, chunks = excluded.chunks`)
	if err != nil {
		return err
	}
	defer entryStmt.Close()

	refStmt, err := tx.PrepareContext(ctx,
		`INSERT INTO snapshot_chunks (snapshot_id, digest) VALUES (?, ?) ON CONFLICT DO NOTHING`)
	if err != nil {
		return err
	}
	defer refStmt.Close()

	// Paths replaced by this batch: their old chunk references may become
	// stale and are cleaned up after the inserts. Old chunk lists are read
	// first so cleanup only touches digests that actually changed — rescanning
	// every entry of a million-file snapshot per batch would be quadratic.
	replaced := make(map[string]struct{}, len(entries))
	oldChunks := make(map[string][]string, len(entries))
	{
		paths := make([]string, 0, len(entries))
		for _, e := range entries {
			if path, err := cleanStoredPath(e.Path); err == nil {
				paths = append(paths, path)
			}
		}
		for start := 0; start < len(paths); start += sqliteMaxParams {
			batch := paths[start:min(start+sqliteMaxParams, len(paths))]
			placeholders := strings.TrimSuffix(strings.Repeat("?,", len(batch)), ",")
			rows, err := tx.QueryContext(ctx,
				`SELECT path, chunks FROM entries WHERE snapshot_id = ? AND path IN (`+placeholders+`)`,
				append([]any{snapshotID}, batchArgs(batch)...)...)
			if err != nil {
				return err
			}
			for rows.Next() {
				var path, chunkJSON string
				if err := rows.Scan(&path, &chunkJSON); err != nil {
					rows.Close()
					return err
				}
				if chunkJSON != "" {
					var digests []string
					_ = json.Unmarshal([]byte(chunkJSON), &digests)
					oldChunks[path] = digests
				}
			}
			if err := rows.Err(); err != nil {
				rows.Close()
				return err
			}
			rows.Close()
		}
	}
	newChunks := make(map[string]struct{})
	for _, e := range entries {
		path, err := cleanStoredPath(e.Path)
		if err != nil {
			return err
		}
		if e.Size < 0 {
			return ErrConflict
		}
		switch e.Type {
		case api.EntryFile, api.EntryDir, api.EntrySymlink:
		default:
			return ErrConflict
		}
		if e.Digest != "" {
			if err := hash.Validate(e.Digest); err != nil {
				return err
			}
		}
		for _, digest := range e.Chunks {
			if err := hash.Validate(digest); err != nil {
				return err
			}
		}
		if e.Type != api.EntryFile && len(e.Chunks) > 0 {
			return ErrConflict
		}
		replaced[path] = struct{}{}
		var chunkJSON string
		if len(e.Chunks) > 0 {
			raw, err := json.Marshal(e.Chunks)
			if err != nil {
				return err
			}
			chunkJSON = string(raw)
		}
		if _, err := entryStmt.ExecContext(ctx, snapshotID, path, string(e.Type), e.Size, e.Mode,
			toMillis(e.ModTime), e.Digest, e.LinkTarget, chunkJSON); err != nil {
			return err
		}
		for _, digest := range e.Chunks {
			newChunks[digest] = struct{}{}
			if _, err := refStmt.ExecContext(ctx, snapshotID, digest); err != nil {
				return err
			}
		}
	}

	// Last write wins within a snapshot: a path re-added after being marked
	// deleted in an earlier batch must be visible again (tree resolution
	// would otherwise let the same-snapshot deletion hide the new entry),
	// and chunk references left behind by a replaced entry must not pin
	// blobs forever.
	for path := range replaced {
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM deletions WHERE snapshot_id = ? AND path = ?`, snapshotID, path); err != nil {
			return err
		}
	}
	var stale []string
	for _, digests := range oldChunks {
		for _, digest := range digests {
			if _, still := newChunks[digest]; !still {
				stale = append(stale, digest)
			}
		}
	}
	if err := pruneStaleRefs(ctx, tx, snapshotID, stale); err != nil {
		return err
	}

	if len(deleted) > 0 {
		delStmt, err := tx.PrepareContext(ctx,
			`INSERT INTO deletions (snapshot_id, path) VALUES (?, ?) ON CONFLICT DO NOTHING`)
		if err != nil {
			return err
		}
		defer delStmt.Close()
		var stale []string
		for _, p := range deleted {
			path, err := cleanStoredPath(p)
			if err != nil {
				return err
			}
			var chunkJSON string
			err = tx.QueryRowContext(ctx,
				`SELECT chunks FROM entries WHERE snapshot_id = ? AND path = ?`, snapshotID, path).Scan(&chunkJSON)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if chunkJSON != "" {
				var digests []string
				_ = json.Unmarshal([]byte(chunkJSON), &digests)
				stale = append(stale, digests...)
			}
			if _, err := delStmt.ExecContext(ctx, snapshotID, path); err != nil {
				return err
			}
			// A deletion supersedes an entry stored earlier in this same
			// snapshot; keeping the entry would pin its chunks and could
			// resurface if the deletion row were ever cleaned up.
			if _, err := tx.ExecContext(ctx,
				`DELETE FROM entries WHERE snapshot_id = ? AND path = ?`, snapshotID, path); err != nil {
				return err
			}
		}
		if err := pruneStaleRefs(ctx, tx, snapshotID, stale); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// pruneStaleRefs deletes snapshot_chunks rows for candidate digests that no
// entry in the snapshot references any more (an entry was replaced or deleted
// within the snapshot). Without it those blobs are pinned forever: GC sees a
// reference, quota counts them, and no later operation removes the row. Only
// candidates are examined, and the entry scan runs only when a batch actually
// changed an entry's chunk list.
func pruneStaleRefs(ctx context.Context, tx *sql.Tx, snapshotID string, candidates []string) error {
	if len(candidates) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(candidates))
	uniq := candidates[:0]
	for _, d := range candidates {
		if _, dup := seen[d]; dup {
			continue
		}
		seen[d] = struct{}{}
		uniq = append(uniq, d)
	}
	for start := 0; start < len(uniq); start += sqliteMaxParams {
		batch := uniq[start:min(start+sqliteMaxParams, len(uniq))]
		placeholders := strings.TrimSuffix(strings.Repeat("?,", len(batch)), ",")
		args := append([]any{snapshotID}, batchArgs(batch)...)
		args = append(args, snapshotID)
		if _, err := tx.ExecContext(ctx, `
			DELETE FROM snapshot_chunks
			WHERE snapshot_id = ? AND digest IN (`+placeholders+`)
			  AND digest NOT IN (
			    SELECT je.value FROM entries e, json_each(e.chunks) je
			    WHERE e.snapshot_id = ? AND e.chunks <> ''
			  )`, args...); err != nil {
			return err
		}
	}
	return nil
}

// CompleteSnapshot closes a snapshot after verifying that every chunk it
// references is actually stored.
//
// This check is the difference between a backup product and a hopeful one: a
// snapshot is only marked complete when the server can prove it is restorable.
// The missing-chunk check and the status update share one write transaction
// so a concurrent AddEntries cannot slip unverified entries into a snapshot
// that is being completed.
func (db *DB) CompleteSnapshot(ctx context.Context, snapshotID string, req api.CompleteSnapshotRequest) error {
	tx, err := db.sql.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.QueryContext(ctx,
		`SELECT sc.digest FROM snapshot_chunks sc
		 LEFT JOIN chunks c ON c.digest = sc.digest
		 WHERE sc.snapshot_id = ? AND c.digest IS NULL LIMIT 5`, snapshotID)
	if err != nil {
		return err
	}
	var missing []string
	for rows.Next() {
		var d string
		if err := rows.Scan(&d); err != nil {
			rows.Close()
			return err
		}
		missing = append(missing, d)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()

	status := api.SnapshotStatusComplete
	errMsg := req.Error
	if len(missing) > 0 {
		status = api.SnapshotStatusFailed
		errMsg = fmt.Sprintf("snapshot references %d or more chunks that were never uploaded (for example %s)",
			len(missing), missing[0])
	} else if req.Error != "" {
		status = api.SnapshotStatusFailed
	}

	now := time.Now().UTC()
	completed := req.CompletedAt
	if completed.IsZero() || completed.After(now) {
		// A future completion time would make the device look freshly backed
		// up forever and suppress stale-backup alerts.
		completed = now
	}
	// Before the status update. A kill here leaves the snapshot running.
	crashWait("snapshot-complete")
	res, err := tx.ExecContext(ctx,
		`UPDATE snapshots SET status = ?, completed_at = ?, file_count = ?, dir_count = ?, total_bytes = ?,
		 uploaded_bytes = ?, skipped_count = ?, error = ? WHERE id = ? AND status = ?`,
		status, toMillis(completed), max(req.FileCount, 0), max(req.DirCount, 0), max(req.TotalBytes, 0),
		max(req.UploadedBytes, 0), max(req.SkippedCount, 0), truncate(errMsg, 1024), snapshotID, api.SnapshotStatusRunning)
	if err := affected(res, err); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if status == api.SnapshotStatusFailed {
		return fmt.Errorf("store: snapshot marked failed: %s", errMsg)
	}
	return nil
}

// MissingSnapshotChunks lists referenced digests that are not stored, up to
// limit results.
func (db *DB) MissingSnapshotChunks(ctx context.Context, snapshotID string, limit int) ([]string, error) {
	if limit <= 0 {
		limit = 100
	}
	rows, err := db.sql.QueryContext(ctx,
		`SELECT sc.digest FROM snapshot_chunks sc
		 LEFT JOIN chunks c ON c.digest = sc.digest
		 WHERE sc.snapshot_id = ? AND c.digest IS NULL LIMIT ?`, snapshotID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var d string
		if err := rows.Scan(&d); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// FailStaleSnapshots marks snapshots abandoned by a crashed or removed agent as
// failed, so the dashboard never shows a backup "running" for days.
//
// Staleness is measured from the last activity (updated_at, touched by
// AddEntries), not from started_at: a full backup of a large disk can run for
// many hours while making steady progress, and killing it would lose the work.
func (db *DB) FailStaleSnapshots(ctx context.Context, olderThan time.Duration) (int64, error) {
	cutoff := time.Now().UTC().Add(-olderThan)
	res, err := db.sql.ExecContext(ctx,
		`UPDATE snapshots SET status = ?, completed_at = ?, error = 'agent stopped reporting before the snapshot completed'
		 WHERE status = ? AND MAX(started_at, updated_at) < ?`,
		api.SnapshotStatusFailed, nowMillis(), api.SnapshotStatusRunning, toMillis(cutoff))
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// HasSnapshots reports whether an account has stored any snapshot at all,
// including ones that are still running or failed. Used to gate settings that
// only make sense before the first backup, such as turning on the encryption
// requirement — which must be scoped to this account, not counted globally.
func (db *DB) HasSnapshots(ctx context.Context, userID string) (bool, error) {
	var one int
	err := db.sql.QueryRowContext(ctx,
		`SELECT 1 FROM snapshots WHERE user_id = ? LIMIT 1`, userID).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

const snapshotColumns = `s.id, s.device_id, s.kind, s.status, COALESCE(s.parent_id, ''), s.started_at,
	s.completed_at, s.file_count, s.dir_count, s.total_bytes, s.uploaded_bytes, s.skipped_count, s.roots, s.error,
	s.pinned`

// SnapshotByID reads one snapshot, scoped to an account.
func (db *DB) SnapshotByID(ctx context.Context, userID, snapshotID string) (*api.Snapshot, error) {
	row := db.sql.QueryRowContext(ctx,
		`SELECT `+snapshotColumns+`, COALESCE(d.name, ''), COALESCE(d.key_id, '') FROM snapshots s
		 LEFT JOIN devices d ON d.id = s.device_id
		 WHERE s.id = ? AND s.user_id = ?`, snapshotID, userID)
	s, err := scanSnapshot(row.Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &s, nil
}

// ListSnapshots returns snapshots for an account, newest first, optionally
// filtered to one device.
func (db *DB) ListSnapshots(ctx context.Context, userID, deviceID string, limit int) ([]api.Snapshot, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	query := `SELECT ` + snapshotColumns + `, COALESCE(d.name, ''), COALESCE(d.key_id, '') FROM snapshots s
		LEFT JOIN devices d ON d.id = s.device_id
		WHERE s.user_id = ?`
	args := []any{userID}
	if deviceID != "" {
		query += ` AND s.device_id = ?`
		args = append(args, deviceID)
	}
	query += ` ORDER BY s.started_at DESC, s.rowid DESC LIMIT ?`
	args = append(args, limit)

	rows, err := db.sql.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []api.Snapshot{}
	for rows.Next() {
		s, err := scanSnapshot(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

func scanSnapshot(scan func(dest ...any) error) (api.Snapshot, error) {
	var (
		s          api.Snapshot
		kind       string
		started    int64
		completed  sql.NullInt64
		roots      string
		pinned     int
		deviceName string
		keyID      string
	)
	err := scan(&s.ID, &s.DeviceID, &kind, &s.Status, &s.ParentID, &started, &completed,
		&s.FileCount, &s.DirCount, &s.TotalBytes, &s.UploadedBytes, &s.SkippedCount, &roots, &s.Error, &pinned,
		&deviceName, &keyID)
	if err != nil {
		return api.Snapshot{}, err
	}
	s.Kind = api.SnapshotKind(kind)
	s.StartedAt = fromMillis(started)
	s.CompletedAt = nullTime(completed)
	s.Pinned = pinned != 0
	s.DeviceName = deviceName
	s.Encrypted = keyID != ""
	_ = json.Unmarshal([]byte(roots), &s.Roots)
	return s, nil
}

// LatestSnapshotID returns a device's newest completed snapshot, which is what
// a delta backup chains onto.
func (db *DB) LatestSnapshotID(ctx context.Context, deviceID string) (string, error) {
	var id string
	err := db.sql.QueryRowContext(ctx,
		`SELECT id FROM snapshots WHERE device_id = ? AND status = ? ORDER BY started_at DESC, rowid DESC LIMIT 1`,
		deviceID, api.SnapshotStatusComplete).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	return id, err
}

// snapshotChain returns the snapshot ids from the full snapshot at the base of
// the chain up to and including id.
func snapshotChain(ctx context.Context, q querier, id string) ([]string, error) {
	if id == "" {
		return nil, nil
	}
	var chain []string
	current := id
	for range maxChainLength + 1 {
		var (
			kind   string
			parent sql.NullString
			status string
		)
		err := q.QueryRowContext(ctx,
			`SELECT kind, parent_id, status FROM snapshots WHERE id = ?`, current).Scan(&kind, &parent, &status)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		if err != nil {
			return nil, err
		}
		chain = append(chain, current)
		if api.SnapshotKind(kind) == api.SnapshotFull {
			// Oldest first, so a higher index means newer and therefore wins.
			reverse(chain)
			return chain, nil
		}
		if !parent.Valid || parent.String == "" {
			// A delta with no parent cannot be resolved on its own.
			return nil, fmt.Errorf("store: snapshot %s is a delta with no parent", current)
		}
		current = parent.String
	}
	return nil, fmt.Errorf("store: snapshot chain for %s exceeds %d links", id, maxChainLength)
}

// TreeQuery selects part of a snapshot's file list.
type TreeQuery struct {
	// Prefix limits the result to one path and everything under it.
	Prefix string
	// Cursor continues a previous page: pass the next cursor it returned.
	Cursor string
	Limit  int
	// DirectOnly returns just the immediate children of Prefix, the way a file
	// browser shows one folder at a time. A restore needs the whole subtree, so
	// this stays off unless a browser asks for it.
	DirectOnly bool
	// Query keeps paths whose full name contains this substring, case-insensitive.
	// Empty means no name filter.
	Query string
}

// Tree resolves the effective file list of a snapshot.
//
// Delta snapshots only store what changed, so the tree is the union of the
// chain from its base full snapshot, where a newer entry shadows an older one
// and a newer deletion removes it. Resolving at read time keeps a daily backup
// cheap: storing a materialised copy of a million-file tree per snapshot would
// cost more than the file data.
func (db *DB) Tree(ctx context.Context, snapshotID string, q TreeQuery) ([]api.Entry, string, error) {
	if q.DirectOnly {
		return db.treeChildren(ctx, snapshotID, q)
	}
	return db.treeRange(ctx, snapshotID, q)
}

// treeChildren collapses a subtree into the one level below the prefix.
//
// The rows arrive in path order, so everything under a child is contiguous and a
// single pass can fold it away. Folders that were never stored as entries of
// their own - a client may only send files - are synthesised from the paths, so
// browsing works either way.
func (db *DB) treeChildren(ctx context.Context, snapshotID string, q TreeQuery) ([]api.Entry, string, error) {
	limit := q.Limit
	if limit <= 0 || limit > 5000 {
		limit = 1000
	}
	prefix := normalizePath(q.Prefix)
	// Reading more rows than children keeps the number of queries down when the
	// folder holds deep subtrees, which is the common case.
	fetch := min(limit*8, 5000)

	out := make([]api.Entry, 0, limit)
	cursor := q.Cursor
	// A resume cursor names the last child of the previous page; rows under
	// it are still ahead of the cursor in path order and must be skipped, or
	// that child is emitted again on this page.
	lastChild := ""
	if cursor != "" {
		if name, _ := childOf(prefix, cursor); name == cursor {
			lastChild = cursor
		}
	}
	for len(out) < limit {
		rows, _, err := db.treeRange(ctx, snapshotID,
			TreeQuery{Prefix: prefix, Cursor: cursor, Limit: fetch})
		if err != nil {
			return nil, "", err
		}
		for _, row := range rows {
			cursor = row.Path
			name, nested := childOf(prefix, row.Path)
			if name == "" || name == lastChild {
				continue // the prefix itself, or another row under the child just emitted
			}
			lastChild = name
			if nested {
				// Only descendants were stored, so stand in for the folder.
				out = append(out, api.Entry{Path: name, Type: api.EntryDir})
			} else {
				out = append(out, row)
			}
			if len(out) == limit {
				break
			}
		}
		if len(rows) < fetch {
			// The subtree is exhausted, so whatever was collected is the last page.
			return out, "", nil
		}
		if len(out) == limit {
			// Resume after this child. Using lastChild (not lastChild+"0") keeps
			// siblings such as "docs0" and "docs!" visible on the next page; the
			// loop already skips the child we just emitted.
			return out, lastChild, nil
		}
	}
	return out, lastChild, nil
}

// childOf reduces a path to the name of the entry directly below prefix. It
// reports whether that name was reached through deeper path segments, meaning no
// entry of its own was stored for it.
func childOf(prefix, path string) (name string, nested bool) {
	rest := path
	if prefix != "" {
		if !strings.HasPrefix(path, prefix+"/") {
			return "", false // the prefix row itself
		}
		rest = path[len(prefix)+1:]
	}
	if rest == "" {
		return "", false
	}
	if cut := strings.Index(rest, "/"); cut >= 0 {
		rest = rest[:cut]
		nested = true
	}
	if prefix == "" {
		return rest, nested
	}
	return prefix + "/" + rest, nested
}

func (db *DB) treeRange(ctx context.Context, snapshotID string, q TreeQuery) ([]api.Entry, string, error) {
	limit := q.Limit
	if limit <= 0 || limit > 5000 {
		limit = 1000
	}
	chain, err := snapshotChain(ctx, db.sql, snapshotID)
	if err != nil {
		return nil, "", err
	}
	if len(chain) == 0 {
		return nil, "", ErrNotFound
	}

	values := make([]string, 0, len(chain))
	args := make([]any, 0, len(chain)*2+8)
	for i, sid := range chain {
		values = append(values, "(?, ?)")
		args = append(args, sid, i)
	}

	prefix := normalizePath(q.Prefix)
	pathFilter := ""
	if prefix != "" {
		// Range comparisons instead of LIKE: they use the primary key index and
		// need no escaping of % or _ in user paths.
		pathFilter = ` AND (e2.path = ? OR (e2.path >= ? AND e2.path < ?))`
	}
	needle := strings.ToLower(strings.TrimSpace(q.Query))
	nameFilter := ""
	if needle != "" {
		// instr rather than LIKE so a search for "100%" cannot become a wildcard.
		nameFilter = ` AND instr(lower(e2.path), ?) > 0`
	}

	query := `WITH chain(sid, seq) AS (VALUES ` + strings.Join(values, ", ") + `),
	latest AS (
		-- Join back to the MAX(seq) row. Bare GROUP BY cannot pick other columns
		-- from that row in SQLite, so a delta would otherwise risk serving an
		-- older version's digest/chunks for a path that changed later.
		SELECT e.path AS path, e.type AS type, e.size AS size, e.mode AS mode, e.mtime AS mtime,
		       e.digest AS digest, e.link_target AS link_target, e.chunks AS chunks, m.seq AS seq
		FROM entries e
		JOIN chain c ON c.sid = e.snapshot_id
		JOIN (
			SELECT e2.path AS path, MAX(c2.seq) AS seq
			FROM entries e2
			JOIN chain c2 ON c2.sid = e2.snapshot_id
			WHERE e2.path > ?` + pathFilter + nameFilter + `
			GROUP BY e2.path
		) m ON m.path = e.path AND m.seq = c.seq
	),
	removed AS (
		SELECT d.path AS path, MAX(c.seq) AS seq
		FROM deletions d JOIN chain c ON c.sid = d.snapshot_id
		WHERE d.path > ?` + strings.Replace(pathFilter, "e2.path", "d.path", -1) + `
		GROUP BY d.path
	)
	SELECT l.path, l.type, l.size, l.mode, l.mtime, l.digest, l.link_target, l.chunks
	FROM latest l LEFT JOIN removed r ON r.path = l.path
	WHERE r.path IS NULL OR r.seq < l.seq
	ORDER BY l.path
	LIMIT ?`

	// Cursor + optional prefix filter args are bound for the inner MAX(seq) query.
	args = append(args, q.Cursor)
	if prefix != "" {
		args = append(args, prefix, prefix+"/", prefix+"0")
	}
	if needle != "" {
		args = append(args, needle)
	}
	// The removed CTE repeats the cursor/prefix filter (without the name
	// filter: a deletion must apply even when searching).
	args = append(args, q.Cursor)
	if prefix != "" {
		args = append(args, prefix, prefix+"/", prefix+"0")
	}
	args = append(args, limit+1)

	rows, err := db.sql.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()

	entries := make([]api.Entry, 0, limit)
	for rows.Next() {
		var (
			e         api.Entry
			entryType string
			mtime     int64
			chunkJSON string
		)
		if err := rows.Scan(&e.Path, &entryType, &e.Size, &e.Mode, &mtime, &e.Digest, &e.LinkTarget, &chunkJSON); err != nil {
			return nil, "", err
		}
		e.Type = api.EntryType(entryType)
		e.ModTime = fromMillis(mtime)
		if chunkJSON != "" {
			_ = json.Unmarshal([]byte(chunkJSON), &e.Chunks)
		}
		entries = append(entries, e)
	}
	if err := rows.Err(); err != nil {
		return nil, "", err
	}

	next := ""
	if len(entries) > limit {
		entries = entries[:limit]
		next = entries[len(entries)-1].Path
	}
	return entries, next, nil
}

// TreeEntry resolves a single path within a snapshot, used to serve a file
// download.
func (db *DB) TreeEntry(ctx context.Context, snapshotID, path string) (*api.Entry, error) {
	entries, _, err := db.Tree(ctx, snapshotID, TreeQuery{Prefix: normalizePath(path), Limit: 1})
	if err != nil {
		return nil, err
	}
	want := normalizePath(path)
	for i := range entries {
		if entries[i].Path == want {
			return &entries[i], nil
		}
	}
	return nil, ErrNotFound
}

// FileVersion is one appearance of a path in a completed snapshot.
type FileVersion struct {
	Snapshot api.Snapshot `json:"snapshot"`
	Entry    api.Entry    `json:"entry"`
}

// FileVersions lists how a path looked across completed backups, newest first.
// Consecutive snapshots with the same content digest are collapsed so the UI
// shows real changes, not every incremental backup that left the file alone.
func (db *DB) FileVersions(ctx context.Context, userID, path, deviceID string, limit int) ([]FileVersion, error) {
	path, err := cleanStoredPath(path)
	if err != nil {
		return nil, err
	}
	if limit <= 0 || limit > 100 {
		limit = 40
	}
	// Scan more snapshots than we return so collapsing identical digests still
	// leaves enough distinct versions for the UI.
	snaps, err := db.ListSnapshots(ctx, userID, deviceID, limit*3)
	if err != nil {
		return nil, err
	}
	out := make([]FileVersion, 0, limit)
	var lastDigest string
	haveDigest := false
	for _, snap := range snaps {
		if snap.Status != api.SnapshotStatusComplete {
			continue
		}
		entry, err := db.TreeEntry(ctx, snap.ID, path)
		if err != nil {
			if errors.Is(err, ErrNotFound) {
				// A gap (deleted then restored) must not collapse the restored
				// copy into the pre-deletion version.
				haveDigest = false
				lastDigest = ""
				continue
			}
			return nil, err
		}
		if entry.Type == api.EntryDir {
			continue
		}
		digest := entry.Digest
		if digest == "" && len(entry.Chunks) > 0 {
			digest = strings.Join(entry.Chunks, ",")
		}
		// Only collapse when we have a real content fingerprint. Empty digests
		// (symlinks, legacy rows) must not merge distinct backups into one.
		if haveDigest && digest != "" && digest == lastDigest {
			continue
		}
		out = append(out, FileVersion{Snapshot: snap, Entry: *entry})
		lastDigest = digest
		haveDigest = digest != ""
		if len(out) >= limit {
			break
		}
	}
	return out, nil
}

// DeleteSnapshot removes a snapshot. Deltas that depend on it are removed too,
// because a delta without its base is unrestorable.
//
// Victim selection runs inside the delete transaction (and joins against live
// rows), so a delta created concurrently onto a doomed base is either included
// or left fully intact — never half-orphaned.
func (db *DB) DeleteSnapshot(ctx context.Context, userID, snapshotID string) (int, error) {
	var owner string
	err := db.sql.QueryRowContext(ctx, `SELECT user_id FROM snapshots WHERE id = ?`, snapshotID).Scan(&owner)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrNotFound
	}
	if err != nil {
		return 0, err
	}
	if owner != userID {
		return 0, ErrNotFound
	}

	tx, err := db.sql.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.QueryContext(ctx, `
		WITH RECURSIVE tree(id) AS (
			SELECT ? UNION ALL
			SELECT s.id FROM snapshots s JOIN tree t ON s.parent_id = t.id
		)
		SELECT tree.id FROM tree JOIN snapshots ON snapshots.id = tree.id`, snapshotID)
	if err != nil {
		return 0, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return 0, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, err
	}
	rows.Close()

	for _, id := range ids {
		// Entries, deletions and chunk references cascade from the snapshot row.
		if _, err := tx.ExecContext(ctx, `DELETE FROM snapshots WHERE id = ?`, id); err != nil {
			return 0, err
		}
	}
	return len(ids), tx.Commit()
}

// normalizePath canonicalises a stored path: forward slashes, no leading or
// trailing separator, and no traversal segments. Empty means "no path / root".
func normalizePath(p string) string {
	path, err := cleanStoredPath(p)
	if err != nil {
		return ""
	}
	return path
}

// cleanStoredPath is normalizePath that reports invalid input instead of mapping
// it to the empty root path (which would otherwise mean "whole tree").
func cleanStoredPath(p string) (string, error) {
	p = strings.ReplaceAll(p, `\`, "/")
	p = strings.Trim(p, "/")
	if p == "" || p == "." {
		return "", ErrInvalidPath
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return "", ErrInvalidPath
		}
	}
	return p, nil
}

func reverse[T any](s []T) {
	for i, j := 0, len(s)-1; i < j; i, j = i+1, j-1 {
		s[i], s[j] = s[j], s[i]
	}
}
