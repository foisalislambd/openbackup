package store

import (
	"context"
	"database/sql"
	"time"

	"github.com/foisalislambd/openbackup/internal/api"
)

// RetentionRow is the minimum information the retention planner needs about a
// snapshot.
type RetentionRow struct {
	ID            string
	UserID        string
	DeviceID      string
	Kind          api.SnapshotKind
	ParentID      string
	StartedAt     time.Time
	Pinned        bool
	RetentionDays int
	KeepDaily     int
	KeepWeekly    int
	KeepMonthly   int
}

// SnapshotsForRetention lists every snapshot with its account's retention
// setting, newest first.
func (db *DB) SnapshotsForRetention(ctx context.Context) ([]RetentionRow, error) {
	rows, err := db.sql.QueryContext(ctx, `
		SELECT s.id, s.user_id, s.device_id, s.kind, COALESCE(s.parent_id, ''), s.started_at, s.pinned,
		       u.retention_days, u.keep_daily, u.keep_weekly, u.keep_monthly
		FROM snapshots s JOIN users u ON u.id = s.user_id
		WHERE s.status = ?
		ORDER BY s.device_id, s.started_at DESC, s.rowid DESC`, api.SnapshotStatusComplete)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []RetentionRow
	for rows.Next() {
		var (
			r       RetentionRow
			kind    string
			started int64
			pinned  int
		)
		if err := rows.Scan(&r.ID, &r.UserID, &r.DeviceID, &kind, &r.ParentID, &started, &pinned,
			&r.RetentionDays, &r.KeepDaily, &r.KeepWeekly, &r.KeepMonthly); err != nil {
			return nil, err
		}
		r.Kind = api.SnapshotKind(kind)
		r.StartedAt = fromMillis(started)
		r.Pinned = pinned != 0
		out = append(out, r)
	}
	return out, rows.Err()
}

// SetSnapshotPinned protects a snapshot from retention. Users pin the snapshot
// from the day before something went wrong, and retention must never eat it.
func (db *DB) SetSnapshotPinned(ctx context.Context, userID, snapshotID string, pinned bool) error {
	res, err := db.sql.ExecContext(ctx,
		`UPDATE snapshots SET pinned = ? WHERE id = ? AND user_id = ?`, boolToInt(pinned), snapshotID, userID)
	return affected(res, err)
}

// DeleteSnapshotCascade removes a snapshot and everything chained onto it,
// without an ownership check. Only internal maintenance may call it.
//
// Victim selection and deletion happen in one transaction and the recursive
// tree is joined against live rows, so the returned count reflects only
// snapshots that actually existed — re-running over a subtree that a previous
// cascade already removed reports zero rather than inflating the tally.
func (db *DB) DeleteSnapshotCascade(ctx context.Context, snapshotID string) (int, error) {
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

// DeleteExpiredSnapshotCascade is DeleteSnapshotCascade for retention: it
// refuses to delete a subtree that contains a pinned snapshot or a snapshot
// still running. The retention planner already keeps ancestors of kept
// snapshots, but a backup that started after the plan was made can chain onto
// a snapshot the plan decided to expire; deleting its base mid-backup would
// destroy the in-flight backup. Refusing costs one maintenance pass of delay.
func (db *DB) DeleteExpiredSnapshotCascade(ctx context.Context, snapshotID string) (int, error) {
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
		SELECT snapshots.id, snapshots.status, snapshots.pinned
		FROM tree JOIN snapshots ON snapshots.id = tree.id`, snapshotID)
	if err != nil {
		return 0, err
	}
	var ids []string
	for rows.Next() {
		var id, status string
		var pinned int
		if err := rows.Scan(&id, &status, &pinned); err != nil {
			rows.Close()
			return 0, err
		}
		if pinned != 0 || status == string(api.SnapshotStatusRunning) {
			rows.Close()
			return 0, nil
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, err
	}
	rows.Close()

	for _, id := range ids {
		if _, err := tx.ExecContext(ctx, `DELETE FROM snapshots WHERE id = ?`, id); err != nil {
			return 0, err
		}
	}
	return len(ids), tx.Commit()
}

// DeleteFailedSnapshotsOlderThan removes failed snapshots past the given age.
// A failed snapshot can never be a delta parent and can never be restored,
// but its entry and chunk-reference rows pin blobs against GC forever if it
// is kept. The age keeps recent failures visible in the dashboard for
// diagnosis. Descendants cannot exist (a parent must be complete), so a plain
// delete with cascading rows is enough.
func (db *DB) DeleteFailedSnapshotsOlderThan(ctx context.Context, age time.Duration) (int64, error) {
	cutoff := toMillis(time.Now().UTC().Add(-age))
	res, err := db.sql.ExecContext(ctx,
		`DELETE FROM snapshots WHERE status = ? AND MAX(started_at, COALESCE(completed_at, 0)) < ? AND pinned = 0`,
		api.SnapshotStatusFailed, cutoff)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// CountRows returns the row count of a whitelisted table, for the status page.
func (db *DB) CountRows(ctx context.Context, table string) (int64, error) {
	switch table {
	case "users", "devices", "snapshots", "entries", "chunks", "events", "snapshot_chunks":
	default:
		return 0, ErrNotFound
	}
	var n int64
	// The table name is validated against a fixed list above, never interpolated
	// from user input.
	err := db.sql.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+table).Scan(&n)
	if err != nil && err != sql.ErrNoRows {
		return 0, err
	}
	return n, nil
}
