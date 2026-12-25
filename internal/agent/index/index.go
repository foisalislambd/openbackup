// Package index is the agent's local cache of what has already been backed up.
//
// It exists to answer one question cheaply: has this file changed since the last
// backup? Answering it from size and modification time means a routine backup
// reads almost nothing from disk, which is what keeps idle CPU near zero on a
// machine with a million files. Only files whose size or timestamp moved are
// re-read and re-chunked.
package index

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// Index is the local file state cache.
type Index struct {
	db *sql.DB
}

// FileState is what the agent remembers about one file.
type FileState struct {
	Path string
	Size int64
	// ModTime keeps sub-second precision where the filesystem reports it.
	// Second precision alone misses an edit made within the same second as
	// the previous backup when the size also happens to match.
	ModTime time.Time
	Digest  string
	Chunks  []string
	// Mode holds POSIX permission bits.
	Mode uint32
	// Inode is the filesystem identity. Zero means it was not recorded (an
	// older index, or a parent snapshot that has no inode). A zero value does
	// not by itself force a re-read.
	Inode uint64
}

// Open opens or creates the index at path.
func Open(ctx context.Context, path string) (*Index, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	// synchronous(NORMAL) with WAL: the file list is a cache, but the meta
	// table holds the delta-chain parent, and losing or corrupting that on a
	// power cut can orphan a chain. OFF also risks database corruption.
	// Escape each path segment so a state directory containing '?' or '#'
	// cannot smuggle extra pragmas into the DSN. url.URL{Path: ...} is not
	// enough: it escapes a Windows drive path whole (file:C%3A%5C...), which
	// SQLite rejects as an invalid URI authority.
	absPath, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	q := url.Values{}
	q.Set("_pragma", "journal_mode(WAL)")
	q.Add("_pragma", "synchronous(NORMAL)")
	q.Add("_pragma", "busy_timeout(5000)")
	dsn := sqliteFileDSN(absPath, q.Encode())
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("index: open %s: %w", path, err)
	}
	idx := &Index{db: db}
	if err := idx.migrate(ctx); err != nil {
		_ = db.Close()
		return nil, err
	}
	// The index lists every backed-up path; keep it owner-only even when the
	// state directory already existed with wider permissions.
	_ = os.Chmod(filepath.Dir(path), 0o700)
	for _, suffix := range []string{"", "-wal", "-shm"} {
		_ = os.Chmod(path+suffix, 0o600)
	}
	return idx, nil
}

// sqliteFileDSN builds a file: URI with each path segment escaped, keeping a
// Windows drive letter intact (file:///C:/state/index.db). Mirrors the
// server store's helper; the agent cannot import the server packages.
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

// Close releases the index.
func (i *Index) Close() error { return i.db.Close() }

func (i *Index) migrate(ctx context.Context) error {
	if _, err := i.db.ExecContext(ctx, `
CREATE TABLE IF NOT EXISTS files (
    path       TEXT PRIMARY KEY,
    size       INTEGER NOT NULL,
    mtime      INTEGER NOT NULL,
    digest     TEXT NOT NULL,
    chunks     TEXT NOT NULL,
    mode       INTEGER NOT NULL DEFAULT 0,
    generation INTEGER NOT NULL DEFAULT 0,
    inode      INTEGER NOT NULL DEFAULT 0
) WITHOUT ROWID;

CREATE TABLE IF NOT EXISTS meta (
    key   TEXT PRIMARY KEY,
    value TEXT NOT NULL
);`); err != nil {
		return err
	}
	// Indexes created before the inode column existed keep working. The column
	// is additive: a zero inode means "not recorded" and does not force a re-read.
	var hasInode int
	if err := i.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM pragma_table_info('files') WHERE name = 'inode'`).Scan(&hasInode); err != nil {
		return err
	}
	if hasInode == 0 {
		if _, err := i.db.ExecContext(ctx, `ALTER TABLE files ADD COLUMN inode INTEGER NOT NULL DEFAULT 0`); err != nil {
			return err
		}
	}
	var hasNs int
	if err := i.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM pragma_table_info('files') WHERE name = 'mtime_ns'`).Scan(&hasNs); err != nil {
		return err
	}
	if hasNs == 0 {
		if _, err := i.db.ExecContext(ctx, `ALTER TABLE files ADD COLUMN mtime_ns INTEGER NOT NULL DEFAULT 0`); err != nil {
			return err
		}
	}
	return nil
}

// Lookup returns the remembered state of a path.
func (i *Index) Lookup(ctx context.Context, path string) (*FileState, bool) {
	var (
		state     FileState
		mtime     int64
		mtimeNs   int64
		chunkJSON string
	)
	state.Path = path
	var inodeBits int64
	err := i.db.QueryRowContext(ctx,
		`SELECT size, mtime, mtime_ns, digest, chunks, mode, inode FROM files WHERE path = ?`, path).
		Scan(&state.Size, &mtime, &mtimeNs, &state.Digest, &chunkJSON, &state.Mode, &inodeBits)
	if err != nil {
		return nil, false
	}
	state.Inode = uint64(inodeBits)
	if mtimeNs != 0 {
		state.ModTime = time.Unix(0, mtimeNs).UTC()
	} else {
		state.ModTime = time.Unix(mtime, 0).UTC()
	}
	if chunkJSON != "" {
		if err := json.Unmarshal([]byte(chunkJSON), &state.Chunks); err != nil {
			// A corrupt chunk list must not be trusted: clearing it makes
			// Unchanged re-read the file instead of recording chunks the
			// snapshot cannot restore from.
			state.Chunks = nil
			state.Digest = ""
		}
	}
	return &state, true
}

// Unchanged reports whether a file matches its remembered size and timestamp.
//
// Content hashing every file would be more certain but would read the entire
// disk on every pass. Size plus second-precision mtime is the trade-off every
// backup tool makes; the periodic full scan and the server-side verification
// catch the rare case where a file is edited in place without touching either.
func (i *Index) Unchanged(ctx context.Context, path string, size int64, modTime time.Time, inode uint64) (*FileState, bool) {
	state, ok := i.Lookup(ctx, path)
	if !ok {
		return nil, false
	}
	if state.Size != size {
		return state, false
	}
	if state.ModTime.Nanosecond() == 0 && state.ModTime.Unix() != 0 {
		// Legacy row recorded at second precision: compare at that precision
		// once; the touch that follows stores the nanosecond value.
		if state.ModTime.Unix() != modTime.UTC().Unix() {
			return state, false
		}
	} else if !state.ModTime.Equal(modTime.UTC()) {
		return state, false
	}
	if state.Inode != 0 && inode != 0 && state.Inode != inode {
		return state, false
	}
	if len(state.Chunks) == 0 && size > 0 {
		// A remembered file with no chunks cannot be restored, so treat it as
		// changed and re-upload it.
		return state, false
	}
	return state, true
}

// Put records a file's state.
func (i *Index) Put(ctx context.Context, state FileState, generation int64) error {
	chunkJSON := "[]"
	if len(state.Chunks) > 0 {
		raw, err := json.Marshal(state.Chunks)
		if err != nil {
			return err
		}
		chunkJSON = string(raw)
	}
	_, err := i.db.ExecContext(ctx, `
		INSERT INTO files (path, size, mtime, mtime_ns, digest, chunks, mode, generation, inode)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(path) DO UPDATE SET size = excluded.size, mtime = excluded.mtime,
			mtime_ns = excluded.mtime_ns, digest = excluded.digest, chunks = excluded.chunks,
			mode = excluded.mode, generation = excluded.generation, inode = excluded.inode`,
		state.Path, state.Size, state.ModTime.UTC().Unix(), state.ModTime.UTC().UnixNano(), state.Digest, chunkJSON, state.Mode, generation, int64(state.Inode))
	return err
}

// Change is one index update applied with a group of others.
type Change struct {
	// Put replaces the row. When false, the path is only marked seen.
	Put        bool
	State      FileState
	Path       string
	Generation int64
	Inode      uint64
	// ModTime and Mode, when set on a touch, refresh the remembered metadata
	// (legacy second-precision rows, chmod-only changes).
	ModTime time.Time
	Mode    uint32
}

// Apply writes many updates in one transaction. The index is a cache, so a
// crash loses at most this batch and the next scan re-reads those files.
func (i *Index) Apply(ctx context.Context, changes []Change) error {
	if len(changes) == 0 {
		return nil
	}
	tx, err := i.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	putStmt, err := tx.PrepareContext(ctx, `
		INSERT INTO files (path, size, mtime, mtime_ns, digest, chunks, mode, generation, inode)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(path) DO UPDATE SET size = excluded.size, mtime = excluded.mtime,
			mtime_ns = excluded.mtime_ns, digest = excluded.digest, chunks = excluded.chunks,
			mode = excluded.mode, generation = excluded.generation, inode = excluded.inode`)
	if err != nil {
		return err
	}
	defer putStmt.Close()
	touchStmt, err := tx.PrepareContext(ctx, `
		UPDATE files SET generation = ?,
			inode = CASE WHEN ? != 0 THEN ? ELSE inode END,
			mtime_ns = CASE WHEN ? != 0 THEN ? ELSE mtime_ns END,
			mtime = CASE WHEN ? != 0 THEN ? ELSE mtime END,
			mode = CASE WHEN ? != 0 THEN ? ELSE mode END
		WHERE path = ?`)
	if err != nil {
		return err
	}
	defer touchStmt.Close()
	for _, ch := range changes {
		if ch.Put {
			chunkJSON := "[]"
			if len(ch.State.Chunks) > 0 {
				raw, err := json.Marshal(ch.State.Chunks)
				if err != nil {
					return err
				}
				chunkJSON = string(raw)
			}
			if _, err := putStmt.ExecContext(ctx, ch.State.Path, ch.State.Size, ch.State.ModTime.UTC().Unix(), ch.State.ModTime.UTC().UnixNano(),
				ch.State.Digest, chunkJSON, ch.State.Mode, ch.Generation, int64(ch.State.Inode)); err != nil {
				return err
			}
			continue
		}
		path := ch.Path
		if path == "" {
			path = ch.State.Path
		}
		var ns, sec int64
		if !ch.ModTime.IsZero() {
			ns, sec = ch.ModTime.UTC().UnixNano(), ch.ModTime.UTC().Unix()
		}
		if _, err := touchStmt.ExecContext(ctx, ch.Generation, int64(ch.Inode), int64(ch.Inode),
			ns, ns, ns, sec, ch.Mode, ch.Mode, path); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// HasFiles reports whether the cache remembers any path.
func (i *Index) HasFiles(ctx context.Context) (bool, error) {
	var n int
	err := i.db.QueryRowContext(ctx, `SELECT 1 FROM files LIMIT 1`).Scan(&n)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// Touch marks a path as seen in the current scan without rewriting its content,
// which is the common case for unchanged files.
func (i *Index) Touch(ctx context.Context, path string, generation int64) error {
	_, err := i.db.ExecContext(ctx, `UPDATE files SET generation = ? WHERE path = ?`, generation, path)
	return err
}

// Delete forgets a path.
func (i *Index) Delete(ctx context.Context, path string) error {
	_, err := i.db.ExecContext(ctx, `DELETE FROM files WHERE path = ?`, path)
	return err
}

// DeleteTree forgets a path and everything beneath it, used when a folder is
// removed or a root is dropped. Paths are matched in both slash forms because
// Windows indexes historically stored backslashes while the range upper-bound
// trick only works with '/'.
func (i *Index) DeleteTree(ctx context.Context, prefix string) error {
	slash := strings.Trim(filepath.ToSlash(filepath.Clean(prefix)), "/")
	if slash == "" || slash == "." {
		return nil
	}
	// Rebuild a native absolute prefix for legacy rows.
	native := filepath.FromSlash(slash)
	if filepath.IsAbs(prefix) || strings.Contains(prefix, `:\`) || strings.HasPrefix(prefix, `\\`) {
		native = filepath.Clean(prefix)
	}
	_, err := i.db.ExecContext(ctx, `
		DELETE FROM files WHERE path = ? OR path = ?
		 OR substr(path, 1, length(?)) = ?
		 OR substr(path, 1, length(?)) = ?`,
		slash, native,
		slash+"/", slash+"/",
		native+string(filepath.Separator), native+string(filepath.Separator),
	)
	return err
}

// Prefix matching uses substr rather than LIKE: SQLite LIKE is
// case-insensitive for ASCII, so deleting /home/Foo would also forget
// /home/foo on a case-sensitive filesystem.

// PathsUnder lists indexed paths at or under prefix (slash-normalized match plus
// native separator match for older Windows rows).
func (i *Index) PathsUnder(ctx context.Context, prefix string) ([]string, error) {
	slash := strings.Trim(filepath.ToSlash(filepath.Clean(prefix)), "/")
	native := filepath.FromSlash(slash)
	if filepath.IsAbs(prefix) || strings.Contains(prefix, `:\`) || strings.HasPrefix(prefix, `\\`) {
		native = filepath.Clean(prefix)
	}
	// Also match the slash-rooted form: on Windows a prefix like /home/Foo
	// is not "absolute" (no drive letter), so native above loses the root
	// while stored rows may keep it.
	rooted := "/" + slash
	rows, err := i.db.QueryContext(ctx, `
		SELECT path FROM files WHERE path = ? OR path = ? OR path = ?
		 OR substr(path, 1, length(?)) = ?
		 OR substr(path, 1, length(?)) = ?
		 OR substr(path, 1, length(?)) = ?`,
		slash, native, rooted,
		slash+"/", slash+"/",
		native+string(filepath.Separator), native+string(filepath.Separator),
		rooted+"/", rooted+"/",
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// Stale returns paths that were not seen in the given scan generation, i.e. the
// files that have been deleted since the last backup.
func (i *Index) Stale(ctx context.Context, generation int64, limit int) ([]string, error) {
	if limit <= 0 {
		limit = 10000
	}
	rows, err := i.db.QueryContext(ctx,
		`SELECT path FROM files WHERE generation < ? LIMIT ?`, generation, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// Stats summarises the index for the status output.
type Stats struct {
	Files int64
	Bytes int64
}

// Stats returns the number of tracked files and their total size.
func (i *Index) Stats(ctx context.Context) (Stats, error) {
	var s Stats
	err := i.db.QueryRowContext(ctx,
		`SELECT COUNT(*), COALESCE(SUM(size), 0) FROM files`).Scan(&s.Files, &s.Bytes)
	return s, err
}

// Meta keys used by the engine.
const (
	MetaLastSnapshotID   = "last_snapshot_id"
	MetaChainLength      = "delta_chain_length"
	MetaGeneration       = "scan_generation"
	MetaLastSnapshotTime = "last_snapshot_time"
)

// Meta reads a stored value.
func (i *Index) Meta(ctx context.Context, key string) (string, error) {
	var v string
	err := i.db.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = ?`, key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return v, err
}

// SetMeta writes a stored value.
func (i *Index) SetMeta(ctx context.Context, key, value string) error {
	_, err := i.db.ExecContext(ctx,
		`INSERT INTO meta (key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
		key, value)
	return err
}

// NextGeneration increments and returns the scan generation counter, which is how
// deletions are detected: everything seen during a scan is stamped with the
// current generation, and whatever still carries an older one is gone.
func (i *Index) NextGeneration(ctx context.Context) (int64, error) {
	// One atomic increment: a read-then-write pair lets two overlapping runs
	// share a generation, which makes each treat the other's files as deleted.
	var gen int64
	err := i.db.QueryRowContext(ctx, `
		INSERT INTO meta (key, value) VALUES (?, '1')
		ON CONFLICT(key) DO UPDATE SET value = CAST(value AS INTEGER) + 1
		RETURNING CAST(value AS INTEGER)`, MetaGeneration).Scan(&gen)
	if err != nil {
		return 0, err
	}
	if gen <= 0 {
		gen = 1
		if err := i.SetMeta(ctx, MetaGeneration, "1"); err != nil {
			return 0, err
		}
	}
	return gen, nil
}

// Generation returns the current scan generation.
func (i *Index) Generation(ctx context.Context) (int64, error) {
	raw, err := i.Meta(ctx, MetaGeneration)
	if err != nil || raw == "" {
		return 0, err
	}
	var gen int64
	_, err = fmt.Sscanf(raw, "%d", &gen)
	return gen, err
}

// Reset clears the cache, forcing the next backup to re-read everything. It is
// the recovery path for a corrupted or mistrusted index.
func (i *Index) Reset(ctx context.Context) error {
	tx, err := i.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `DELETE FROM files`); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM meta`); err != nil {
		return err
	}
	return tx.Commit()
}
