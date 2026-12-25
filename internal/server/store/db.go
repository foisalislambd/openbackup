package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	// Pure Go SQLite driver: the server must cross-compile and run in a
	// scratch container without CGO or a libc.
	_ "modernc.org/sqlite"
)

// ErrNotFound is returned by lookups that find nothing.
var ErrNotFound = errors.New("store: not found")

// ErrConflict is returned when an operation is refused because of current state
// (for example writing entries into a completed snapshot).
var ErrConflict = errors.New("store: conflict")

// ErrInvalidPath is returned when a stored path is rejected (traversal, empty).
var ErrInvalidPath = errors.New("store: invalid path")

// ErrDiskFull is returned when the blob volume cannot accept another upload.
var ErrDiskFull = errors.New("store: not enough free disk space")

// DB wraps the metadata database.
type DB struct {
	sql *sql.DB
}

// OpenDB opens (creating if needed) the SQLite database at path and applies
// migrations.
func OpenDB(ctx context.Context, path string) (*DB, error) {
	if path == "" {
		return nil, errors.New("store: database path must be set")
	}
	if dir := filepath.Dir(path); dir != "" {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			return nil, err
		}
	}
	// WAL keeps readers (the dashboard) from blocking writers (agent uploads).
	// synchronous=NORMAL can lose the last committed transaction on power
	// loss; blobs are content-addressed, so the agent re-sends. Set
	// OPENBACKUP_SQLITE_SYNC=FULL when the metadata commit itself must
	// survive power loss. The value is restricted to those two modes.
	syncMode := "NORMAL"
	if strings.EqualFold(os.Getenv("OPENBACKUP_SQLITE_SYNC"), "FULL") {
		syncMode = "FULL"
	}
	// Build the DSN as a URL so a data directory containing '?', '#' or spaces
	// cannot truncate the path or smuggle extra pragmas into the connection.
	absPath, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	q := url.Values{}
	q.Add("_pragma", "journal_mode(WAL)")
	q.Add("_pragma", "busy_timeout(10000)")
	q.Add("_pragma", "synchronous("+syncMode+")")
	q.Add("_pragma", "foreign_keys(ON)")
	// INCREMENTAL auto-vacuum only takes effect on a fresh database (or after
	// a full VACUUM); Vacuum() below handles pre-existing databases.
	q.Add("_pragma", "auto_vacuum(INCREMENTAL)")
	q.Set("_txlock", "immediate")
	dsn := sqliteFileDSN(absPath, q.Encode())
	sqlDB, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	// SQLite serialises writes anyway; a single writer connection avoids
	// SQLITE_BUSY storms, while WAL still allows concurrent reads.
	sqlDB.SetMaxOpenConns(1)
	sqlDB.SetMaxIdleConns(1)
	sqlDB.SetConnMaxLifetime(0)

	if err := sqlDB.PingContext(ctx); err != nil {
		_ = sqlDB.Close()
		return nil, fmt.Errorf("store: open %s: %w", path, err)
	}
	db := &DB{sql: sqlDB}
	// Must be set before the first table is created to take effect on a
	// fresh database; a no-op for existing ones (Vacuum handles those).
	_, _ = sqlDB.ExecContext(ctx, `PRAGMA auto_vacuum = INCREMENTAL`)
	if err := db.migrate(ctx); err != nil {
		_ = sqlDB.Close()
		return nil, err
	}
	return db, nil
}

// sqliteFileDSN builds a file: URI with each path segment escaped, keeping a
// Windows drive letter intact (file:///C:/data/openbackup.db).
func sqliteFileDSN(absPath, query string) string {
	parts := strings.Split(filepath.ToSlash(absPath), "/")
	for i, part := range parts {
		if i == 0 && len(part) == 2 && part[1] == ':' {
			continue // drive letter
		}
		parts[i] = url.PathEscape(part)
	}
	joined := strings.Join(parts, "/")
	if !strings.HasPrefix(joined, "/") {
		joined = "/" + joined
	}
	return "file://" + joined + "?" + query
}

// Close releases the database.
func (db *DB) Close() error { return db.sql.Close() }

// SQL exposes the underlying handle. Production code should use the typed
// methods; this exists so tests can set up or backdate rows directly.
func (db *DB) SQL() *sql.DB { return db.sql }

// migrations are applied in order and recorded in schema_migrations. Each entry
// must be append-only: never edit a released migration.
var migrations = []struct {
	name string
	stmt string
}{
	{"0001_init", `
CREATE TABLE users (
    id             TEXT PRIMARY KEY,
    email          TEXT NOT NULL UNIQUE,
    password_hash  TEXT NOT NULL,
    is_admin       INTEGER NOT NULL DEFAULT 0,
    quota_bytes    INTEGER NOT NULL DEFAULT 0,
    retention_days INTEGER NOT NULL DEFAULT 30,
    created_at     INTEGER NOT NULL
);

CREATE TABLE sessions (
    token_hash TEXT PRIMARY KEY,
    user_id    TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    created_at INTEGER NOT NULL,
    expires_at INTEGER NOT NULL,
    user_agent TEXT NOT NULL DEFAULT ''
);
CREATE INDEX idx_sessions_user ON sessions(user_id);

CREATE TABLE join_tokens (
    code_hash  TEXT PRIMARY KEY,
    user_id    TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    label      TEXT NOT NULL DEFAULT '',
    created_at INTEGER NOT NULL,
    expires_at INTEGER NOT NULL,
    used_at    INTEGER,
    device_id  TEXT
);
CREATE INDEX idx_join_tokens_user ON join_tokens(user_id);

CREATE TABLE devices (
    id            TEXT PRIMARY KEY,
    user_id       TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    name          TEXT NOT NULL,
    hostname      TEXT NOT NULL DEFAULT '',
    platform      TEXT NOT NULL,
    os_version    TEXT NOT NULL DEFAULT '',
    agent_version TEXT NOT NULL DEFAULT '',
    key_id        TEXT NOT NULL DEFAULT '',
    token_hash    TEXT NOT NULL UNIQUE,
    created_at    INTEGER NOT NULL,
    last_seen     INTEGER,
    state         TEXT NOT NULL DEFAULT 'idle',
    state_reason  TEXT NOT NULL DEFAULT '',
    queued_files  INTEGER NOT NULL DEFAULT 0,
    queued_bytes  INTEGER NOT NULL DEFAULT 0,
    last_error    TEXT NOT NULL DEFAULT '',
    battery_pct   INTEGER NOT NULL DEFAULT 0,
    on_metered    INTEGER NOT NULL DEFAULT 0,
    revoked       INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX idx_devices_user ON devices(user_id);

CREATE TABLE snapshots (
    id             TEXT PRIMARY KEY,
    user_id        TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    device_id      TEXT NOT NULL REFERENCES devices(id) ON DELETE CASCADE,
    kind           TEXT NOT NULL,
    status         TEXT NOT NULL,
    parent_id      TEXT,
    started_at     INTEGER NOT NULL,
    completed_at   INTEGER,
    file_count     INTEGER NOT NULL DEFAULT 0,
    dir_count      INTEGER NOT NULL DEFAULT 0,
    total_bytes    INTEGER NOT NULL DEFAULT 0,
    uploaded_bytes INTEGER NOT NULL DEFAULT 0,
    skipped_count  INTEGER NOT NULL DEFAULT 0,
    roots          TEXT NOT NULL DEFAULT '[]',
    error          TEXT NOT NULL DEFAULT '',
    pinned         INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX idx_snapshots_device ON snapshots(device_id, started_at DESC);
CREATE INDEX idx_snapshots_user ON snapshots(user_id, started_at DESC);

CREATE TABLE entries (
    snapshot_id  TEXT NOT NULL REFERENCES snapshots(id) ON DELETE CASCADE,
    path         TEXT NOT NULL,
    type         TEXT NOT NULL,
    size         INTEGER NOT NULL DEFAULT 0,
    mode         INTEGER NOT NULL DEFAULT 0,
    mtime        INTEGER NOT NULL DEFAULT 0,
    digest       TEXT NOT NULL DEFAULT '',
    link_target  TEXT NOT NULL DEFAULT '',
    chunks       TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (snapshot_id, path)
) WITHOUT ROWID;

CREATE TABLE deletions (
    snapshot_id TEXT NOT NULL REFERENCES snapshots(id) ON DELETE CASCADE,
    path        TEXT NOT NULL,
    PRIMARY KEY (snapshot_id, path)
) WITHOUT ROWID;

CREATE TABLE chunks (
    digest       TEXT PRIMARY KEY,
    stored_bytes INTEGER NOT NULL,
    plain_bytes  INTEGER NOT NULL,
    encrypted    INTEGER NOT NULL DEFAULT 0,
    created_at   INTEGER NOT NULL
) WITHOUT ROWID;

CREATE TABLE snapshot_chunks (
    snapshot_id TEXT NOT NULL REFERENCES snapshots(id) ON DELETE CASCADE,
    digest      TEXT NOT NULL,
    PRIMARY KEY (snapshot_id, digest)
) WITHOUT ROWID;
CREATE INDEX idx_snapshot_chunks_digest ON snapshot_chunks(digest);

CREATE TABLE events (
    id        INTEGER PRIMARY KEY AUTOINCREMENT,
    user_id   TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    device_id TEXT,
    at        INTEGER NOT NULL,
    level     TEXT NOT NULL DEFAULT 'info',
    message   TEXT NOT NULL,
    path      TEXT NOT NULL DEFAULT '',
    reason    TEXT NOT NULL DEFAULT ''
);
CREATE INDEX idx_events_user_at ON events(user_id, at DESC);

CREATE TABLE key_escrow (
    user_id     TEXT PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
    key_id      TEXT NOT NULL,
    wrapped_key BLOB NOT NULL,
    salt        BLOB NOT NULL,
    created_at  INTEGER NOT NULL
);

CREATE TABLE settings (
    key   TEXT PRIMARY KEY,
    value TEXT NOT NULL
);
`},

	// Upload speed and the encryption requirement started as server-wide flags,
	// but they are decisions an owner makes per account from the dashboard, and
	// agents receive them in the policy on every heartbeat.
	{"0002_account_policy", `
ALTER TABLE users ADD COLUMN max_upload_bytes_per_sec INTEGER NOT NULL DEFAULT 0;
ALTER TABLE users ADD COLUMN require_encryption INTEGER NOT NULL DEFAULT 0;
`},

	// Live backup progress for the dashboard Logs page (which file is uploading).
	{"0003_device_progress", `
ALTER TABLE devices ADD COLUMN current_path TEXT NOT NULL DEFAULT '';
ALTER TABLE devices ADD COLUMN files_done INTEGER NOT NULL DEFAULT 0;
ALTER TABLE devices ADD COLUMN files_total INTEGER NOT NULL DEFAULT 0;
`},

	// updated_at lets the stale-snapshot reaper measure inactivity since the
	// last entry batch instead of since the backup started, so a legitimately
	// long first backup is no longer killed mid-flight. account_chunks scopes
	// chunk knowledge per account: without it, any enrolled device could probe
	// whether any other account stores a given digest.
	{"0004_snapshot_activity_and_account_chunks", `
ALTER TABLE snapshots ADD COLUMN updated_at INTEGER NOT NULL DEFAULT 0;
CREATE TABLE account_chunks (
    user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    digest  TEXT NOT NULL,
    PRIMARY KEY (user_id, digest)
) WITHOUT ROWID;
`},

	// Account-level history thinning, stale-backup alerts, dashboard session
	// ids, and the record of sampled integrity checks. All of it is additive:
	// existing rows pick up the defaults, and agents never see these columns.
	{"0005_policy_alerts_integrity", `
ALTER TABLE users ADD COLUMN keep_daily INTEGER NOT NULL DEFAULT 0;
ALTER TABLE users ADD COLUMN keep_weekly INTEGER NOT NULL DEFAULT 0;
ALTER TABLE users ADD COLUMN keep_monthly INTEGER NOT NULL DEFAULT 0;
ALTER TABLE users ADD COLUMN alert_after_hours INTEGER NOT NULL DEFAULT 48;

ALTER TABLE sessions ADD COLUMN session_id TEXT NOT NULL DEFAULT '';
UPDATE sessions SET session_id = lower(hex(randomblob(9))) WHERE session_id = '';
CREATE UNIQUE INDEX idx_sessions_public ON sessions(session_id);

CREATE TABLE alerts (
    id         TEXT PRIMARY KEY,
    user_id    TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    device_id  TEXT NOT NULL DEFAULT '',
    kind       TEXT NOT NULL,
    level      TEXT NOT NULL DEFAULT 'warn',
    message    TEXT NOT NULL,
    opened_at  INTEGER NOT NULL,
    acked_at   INTEGER
);
CREATE INDEX idx_alerts_open ON alerts(user_id, opened_at DESC);

CREATE TABLE integrity_state (
    digest     TEXT PRIMARY KEY,
    checked_at INTEGER NOT NULL,
    ok         INTEGER NOT NULL,
    detail     TEXT NOT NULL DEFAULT ''
);

CREATE TABLE integrity_runs (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    started_at  INTEGER NOT NULL,
    finished_at INTEGER NOT NULL,
    checked     INTEGER NOT NULL,
    failed      INTEGER NOT NULL,
    detail      TEXT NOT NULL DEFAULT ''
);
`},
	// Indexes for the maintenance hot paths (GC candidate scan, cascade tree,
	// event/session/token pruning, integrity sampling), plus a uniqueness
	// guarantee for open alerts so concurrent reconcile passes cannot stack
	// duplicate rows. Existing duplicate open alerts are acknowledged first,
	// keeping the newest of each (user, device, kind).
	{"0006_indexes_and_alert_uniqueness", `
CREATE INDEX IF NOT EXISTS idx_chunks_created ON chunks(created_at);
CREATE INDEX IF NOT EXISTS idx_snapshots_parent ON snapshots(parent_id);
CREATE INDEX IF NOT EXISTS idx_snapshots_status ON snapshots(status, started_at);
CREATE INDEX IF NOT EXISTS idx_events_at ON events(at);
CREATE INDEX IF NOT EXISTS idx_sessions_expires ON sessions(expires_at);
CREATE INDEX IF NOT EXISTS idx_join_tokens_expires ON join_tokens(expires_at);
CREATE INDEX IF NOT EXISTS idx_integrity_checked ON integrity_state(checked_at);
UPDATE alerts SET acked_at = opened_at
 WHERE acked_at IS NULL AND id NOT IN (
   SELECT id FROM alerts a WHERE a.acked_at IS NULL AND NOT EXISTS (
     SELECT 1 FROM alerts b
      WHERE b.acked_at IS NULL AND b.user_id = a.user_id
        AND b.device_id = a.device_id AND b.kind = a.kind
        AND (b.opened_at > a.opened_at OR (b.opened_at = a.opened_at AND b.id > a.id))
   )
 );
CREATE UNIQUE INDEX IF NOT EXISTS idx_alerts_open_unique
  ON alerts(user_id, device_id, kind) WHERE acked_at IS NULL;
`},
}

func (db *DB) migrate(ctx context.Context) error {
	if _, err := db.sql.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
        name TEXT PRIMARY KEY, applied_at INTEGER NOT NULL)`); err != nil {
		return fmt.Errorf("store: create migrations table: %w", err)
	}
	// A database migrated by a newer server must not be opened by this binary:
	// unknown schema changes could be silently misread or corrupted. Refuse
	// loudly instead (downgrading is documented as unsupported).
	known := make(map[string]struct{}, len(migrations))
	for _, m := range migrations {
		known[m.name] = struct{}{}
	}
	rows, err := db.sql.QueryContext(ctx, `SELECT name FROM schema_migrations`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			return err
		}
		if _, ok := known[name]; !ok {
			rows.Close()
			return fmt.Errorf("store: database schema %q is newer than this server; refusing to open (upgrade the server, do not downgrade)", name)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()

	for _, m := range migrations {
		var exists int
		err := db.sql.QueryRowContext(ctx, `SELECT 1 FROM schema_migrations WHERE name = ?`, m.name).Scan(&exists)
		if err == nil {
			continue
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		tx, err := db.sql.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		// Re-check inside the write transaction: the CLI (user add / check) can
		// open the same database while the server is starting, and both
		// processes must not apply the same migration twice.
		var applied int
		err = tx.QueryRowContext(ctx, `SELECT 1 FROM schema_migrations WHERE name = ?`, m.name).Scan(&applied)
		if err == nil {
			_ = tx.Rollback()
			continue
		}
		if !errors.Is(err, sql.ErrNoRows) {
			_ = tx.Rollback()
			return err
		}
		if _, err := tx.ExecContext(ctx, m.stmt); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("store: migration %s: %w", m.name, err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO schema_migrations (name, applied_at) VALUES (?, ?)`,
			m.name, nowMillis()); err != nil {
			_ = tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	return nil
}

// Vacuum reclaims space after large deletions. Called by the retention job.
//
// incremental_vacuum is a no-op unless the database was created with
// auto_vacuum=INCREMENTAL, so pre-existing databases need one full VACUUM
// (which also enables incremental mode for the future). The full rewrite is
// only done when the freelist is actually large.
func (db *DB) Vacuum(ctx context.Context) error {
	var pageSize, freelist, autoVacuum int64
	if err := db.sql.QueryRowContext(ctx, `PRAGMA page_size`).Scan(&pageSize); err != nil {
		return err
	}
	if err := db.sql.QueryRowContext(ctx, `PRAGMA freelist_count`).Scan(&freelist); err != nil {
		return err
	}
	if err := db.sql.QueryRowContext(ctx, `PRAGMA auto_vacuum`).Scan(&autoVacuum); err != nil {
		return err
	}
	if autoVacuum == 2 { // INCREMENTAL
		if _, err := db.sql.ExecContext(ctx, `PRAGMA incremental_vacuum`); err != nil {
			return err
		}
	} else if pageSize > 0 && freelist*pageSize >= 64<<20 {
		if _, err := db.sql.ExecContext(ctx, `PRAGMA auto_vacuum = INCREMENTAL`); err != nil {
			return err
		}
		if _, err := db.sql.ExecContext(ctx, `VACUUM`); err != nil {
			return err
		}
	}
	// Checkpoint separately: a multi-statement Exec is not guaranteed to run
	// every statement, and the truncate is what actually returns WAL space.
	var busy, logPages, checkpointed int64
	return db.sql.QueryRowContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`).
		Scan(&busy, &logPages, &checkpointed)
}

// nowMillis is the single time source for stored timestamps.
func nowMillis() int64 { return time.Now().UTC().UnixMilli() }

// toMillis converts a time to the stored representation.
func toMillis(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UTC().UnixMilli()
}

// fromMillis converts a stored timestamp back to a time.
func fromMillis(ms int64) time.Time {
	if ms == 0 {
		return time.Time{}
	}
	return time.UnixMilli(ms).UTC()
}

// nullTime converts a nullable stored timestamp.
func nullTime(ms sql.NullInt64) *time.Time {
	if !ms.Valid || ms.Int64 == 0 {
		return nil
	}
	t := fromMillis(ms.Int64)
	return &t
}
