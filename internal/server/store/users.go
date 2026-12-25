package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/foisalislambd/openbackup/internal/api"
	"github.com/foisalislambd/openbackup/internal/idgen"
)

// User is an account.
type User struct {
	ID           string
	Email        string
	PasswordHash string
	IsAdmin      bool
	CreatedAt    time.Time
	// Policy is what the owner controls from the dashboard, and what every
	// device of this account is told to honour.
	Policy UserPolicy
}

// UserPolicy is the per-account half of api.Policy: the parts a person chooses,
// as opposed to the chunking parameters that must stay identical everywhere.
type UserPolicy struct {
	// QuotaBytes caps stored data; 0 means unlimited.
	QuotaBytes int64
	// RetentionDays is how long snapshots are kept; 0 means forever.
	RetentionDays int
	// MaxUploadBytesPerSec throttles every device; 0 means unlimited.
	MaxUploadBytesPerSec int64
	// RequireEncryption rejects data from devices without end-to-end encryption.
	RequireEncryption bool
	// KeepDaily, KeepWeekly and KeepMonthly thin history inside the retention
	// window. Zero for all three keeps every snapshot in that window, which is
	// how accounts created before this setting behaved.
	KeepDaily   int
	KeepWeekly  int
	KeepMonthly int
	// AlertAfterHours is how long a device may go without a completed backup
	// before the dashboard calls it stale. Zero disables that warning.
	AlertAfterHours int
}

// userColumns keeps the SELECT list in one place so adding a column cannot leave
// one query behind.
const userColumns = `id, email, password_hash, is_admin, quota_bytes, retention_days,
	max_upload_bytes_per_sec, require_encryption, keep_daily, keep_weekly, keep_monthly,
	alert_after_hours, created_at`

// defaultAlertAfterHours matches the stale threshold the dashboard used before
// the setting existed, so an upgraded server does not suddenly change who looks
// healthy.
const defaultAlertAfterHours = 48

// CreateUser inserts a user. Email comparison is case-insensitive because
// treating Alice@ and alice@ as different accounts only ever confuses people.
func (db *DB) CreateUser(ctx context.Context, email, passwordHash string, isAdmin bool) (*User, error) {
	if normalizeEmail(email) == "" || passwordHash == "" {
		return nil, ErrConflict
	}
	u := &User{
		ID:           idgen.NewPrefixed("usr"),
		Email:        normalizeEmail(email),
		PasswordHash: passwordHash,
		IsAdmin:      isAdmin,
		CreatedAt:    time.Now().UTC(),
		Policy:       defaultPolicy(),
	}
	_, err := db.sql.ExecContext(ctx,
		`INSERT INTO users (id, email, password_hash, is_admin, quota_bytes, retention_days,
		 max_upload_bytes_per_sec, require_encryption, keep_daily, keep_weekly, keep_monthly,
		 alert_after_hours, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		u.ID, u.Email, u.PasswordHash, boolToInt(isAdmin), u.Policy.QuotaBytes, u.Policy.RetentionDays,
		u.Policy.MaxUploadBytesPerSec, boolToInt(u.Policy.RequireEncryption),
		u.Policy.KeepDaily, u.Policy.KeepWeekly, u.Policy.KeepMonthly, u.Policy.AlertAfterHours,
		toMillis(u.CreatedAt))
	if err != nil {
		return nil, err
	}
	return u, nil
}

// CreateFirstUser inserts the initial administrator, but only while no account
// exists yet. The conditional INSERT makes first-run setup atomic: two
// concurrent setup requests cannot both observe an empty users table and mint
// two independent administrators.
func (db *DB) CreateFirstUser(ctx context.Context, email, passwordHash string) (*User, error) {
	if normalizeEmail(email) == "" || passwordHash == "" {
		return nil, ErrConflict
	}
	u := &User{
		ID:           idgen.NewPrefixed("usr"),
		Email:        normalizeEmail(email),
		PasswordHash: passwordHash,
		IsAdmin:      true,
		CreatedAt:    time.Now().UTC(),
		Policy:       defaultPolicy(),
	}
	res, err := db.sql.ExecContext(ctx,
		`INSERT INTO users (id, email, password_hash, is_admin, quota_bytes, retention_days,
		 max_upload_bytes_per_sec, require_encryption, keep_daily, keep_weekly, keep_monthly,
		 alert_after_hours, created_at)
		 SELECT ?, ?, ?, 1, 0, ?, 0, 0, ?, ?, ?, ?, ?
		 WHERE NOT EXISTS (SELECT 1 FROM users)`,
		u.ID, u.Email, u.PasswordHash, u.Policy.RetentionDays,
		u.Policy.KeepDaily, u.Policy.KeepWeekly, u.Policy.KeepMonthly, u.Policy.AlertAfterHours,
		toMillis(u.CreatedAt))
	if err != nil {
		return nil, err
	}
	if n, err := res.RowsAffected(); err != nil {
		return nil, err
	} else if n == 0 {
		return nil, ErrConflict
	}
	return u, nil
}

// UserByEmail looks up an account for login.
func (db *DB) UserByEmail(ctx context.Context, email string) (*User, error) {
	return db.scanUser(db.sql.QueryRowContext(ctx,
		`SELECT `+userColumns+` FROM users WHERE email = ?`, normalizeEmail(email)))
}

// UserByID looks up an account by id.
func (db *DB) UserByID(ctx context.Context, id string) (*User, error) {
	return db.scanUser(db.sql.QueryRowContext(ctx,
		`SELECT `+userColumns+` FROM users WHERE id = ?`, id))
}

func defaultPolicy() UserPolicy {
	return UserPolicy{
		RetentionDays:   api.DefaultPolicy().RetentionDays,
		AlertAfterHours: defaultAlertAfterHours,
	}
}

func (db *DB) scanUser(row *sql.Row) (*User, error) {
	var (
		u         User
		admin     int
		encrypted int
		created   int64
	)
	err := row.Scan(&u.ID, &u.Email, &u.PasswordHash, &admin, &u.Policy.QuotaBytes, &u.Policy.RetentionDays,
		&u.Policy.MaxUploadBytesPerSec, &encrypted,
		&u.Policy.KeepDaily, &u.Policy.KeepWeekly, &u.Policy.KeepMonthly, &u.Policy.AlertAfterHours,
		&created)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	u.IsAdmin = admin != 0
	u.Policy.RequireEncryption = encrypted != 0
	u.CreatedAt = fromMillis(created)
	return &u, nil
}

// FirstUser returns the oldest account. Single-account servers are the common
// self-hosted case, so CLI commands can default to it instead of demanding an
// email address.
func (db *DB) FirstUser(ctx context.Context) (*User, error) {
	return db.scanUser(db.sql.QueryRowContext(ctx,
		`SELECT `+userColumns+` FROM users ORDER BY created_at ASC LIMIT 1`))
}

// CountUsers reports how many accounts exist. The server uses it to decide
// whether to show the first-run setup screen.
func (db *DB) CountUsers(ctx context.Context) (int64, error) {
	var n int64
	err := db.sql.QueryRowContext(ctx, `SELECT COUNT(*) FROM users`).Scan(&n)
	return n, err
}

// UpdateUserPassword sets a new password hash.
func (db *DB) UpdateUserPassword(ctx context.Context, userID, passwordHash string) error {
	res, err := db.sql.ExecContext(ctx, `UPDATE users SET password_hash = ? WHERE id = ?`, passwordHash, userID)
	return affected(res, err)
}

// UpdateUserPolicy stores the account's dashboard-controlled settings.
// Values are range-checked here, at the store boundary: a negative retention
// window or an absurdly large one (which overflows time.Duration when the
// planner multiplies it out) must never reach retention, where it would
// delete snapshots the owner meant to keep.
func (db *DB) UpdateUserPolicy(ctx context.Context, userID string, p UserPolicy) error {
	if p.QuotaBytes < 0 || p.MaxUploadBytesPerSec < 0 ||
		p.RetentionDays < 0 || p.RetentionDays > 36500 ||
		p.KeepDaily < 0 || p.KeepDaily > 3650 ||
		p.KeepWeekly < 0 || p.KeepWeekly > 520 ||
		p.KeepMonthly < 0 || p.KeepMonthly > 1200 ||
		p.AlertAfterHours < 0 || p.AlertAfterHours > 24*365 {
		return ErrConflict
	}
	res, err := db.sql.ExecContext(ctx,
		`UPDATE users SET retention_days = ?, quota_bytes = ?, max_upload_bytes_per_sec = ?,
		 require_encryption = ?, keep_daily = ?, keep_weekly = ?, keep_monthly = ?,
		 alert_after_hours = ? WHERE id = ?`,
		p.RetentionDays, p.QuotaBytes, p.MaxUploadBytesPerSec, boolToInt(p.RequireEncryption),
		p.KeepDaily, p.KeepWeekly, p.KeepMonthly, p.AlertAfterHours, userID)
	return affected(res, err)
}

// CreateSession stores a dashboard session. Only the hash of the token is
// stored, so a database leak does not hand out live sessions.
func (db *DB) CreateSession(ctx context.Context, userID, tokenHash, userAgent string, ttl time.Duration) error {
	if tokenHash == "" || ttl <= 0 {
		return ErrConflict
	}
	now := time.Now().UTC()
	_, err := db.sql.ExecContext(ctx,
		`INSERT INTO sessions (token_hash, user_id, created_at, expires_at, user_agent, session_id)
		 VALUES (?, ?, ?, ?, ?, ?)`,
		tokenHash, userID, toMillis(now), toMillis(now.Add(ttl)), truncate(userAgent, 256), idgen.New())
	return err
}

// DashboardSession is a browser sign-in the owner can see and revoke. The
// token itself is never returned.
type DashboardSession struct {
	ID        string
	CreatedAt time.Time
	ExpiresAt time.Time
	UserAgent string
	Current   bool
}

// ListSessions returns live sign-ins for an account, newest first.
func (db *DB) ListSessions(ctx context.Context, userID, currentTokenHash string) ([]DashboardSession, error) {
	rows, err := db.sql.QueryContext(ctx,
		`SELECT session_id, token_hash, created_at, expires_at, user_agent FROM sessions
		 WHERE user_id = ? AND expires_at > ? ORDER BY created_at DESC`, userID, nowMillis())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []DashboardSession{}
	for rows.Next() {
		var (
			s       DashboardSession
			hash    string
			created int64
			expires int64
		)
		if err := rows.Scan(&s.ID, &hash, &created, &expires, &s.UserAgent); err != nil {
			return nil, err
		}
		s.CreatedAt = fromMillis(created)
		s.ExpiresAt = fromMillis(expires)
		s.Current = hash == currentTokenHash && currentTokenHash != ""
		out = append(out, s)
	}
	return out, rows.Err()
}

// DeleteSessionByID revokes one sign-in. It refuses the caller's own session so
// "remove" cannot be confused with signing out.
func (db *DB) DeleteSessionByID(ctx context.Context, userID, sessionID, currentTokenHash string) error {
	res, err := db.sql.ExecContext(ctx,
		`DELETE FROM sessions WHERE user_id = ? AND session_id = ? AND token_hash <> ?`,
		userID, sessionID, currentTokenHash)
	return affected(res, err)
}

// SessionUser resolves a session token hash to its account, refusing expired
// sessions.
func (db *DB) SessionUser(ctx context.Context, tokenHash string) (*User, error) {
	var userID string
	var expires int64
	err := db.sql.QueryRowContext(ctx,
		`SELECT user_id, expires_at FROM sessions WHERE token_hash = ?`, tokenHash).Scan(&userID, &expires)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if expires <= nowMillis() {
		_ = db.DeleteSession(ctx, tokenHash)
		return nil, ErrNotFound
	}
	return db.UserByID(ctx, userID)
}

// DeleteSession logs a browser out.
func (db *DB) DeleteSession(ctx context.Context, tokenHash string) error {
	_, err := db.sql.ExecContext(ctx, `DELETE FROM sessions WHERE token_hash = ?`, tokenHash)
	return err
}

// DeleteUserSessions revokes every session of an account except keepTokenHash
// (the caller's own session, so changing the password does not log the person
// who changed it out of the dashboard). A password change must kill sessions an
// attacker may have copied; otherwise rotation achieves nothing.
func (db *DB) DeleteUserSessions(ctx context.Context, userID, keepTokenHash string) (int64, error) {
	res, err := db.sql.ExecContext(ctx,
		`DELETE FROM sessions WHERE user_id = ? AND token_hash <> ?`, userID, keepTokenHash)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// DeleteExpiredSessions is called by the maintenance loop.
func (db *DB) DeleteExpiredSessions(ctx context.Context) (int64, error) {
	res, err := db.sql.ExecContext(ctx, `DELETE FROM sessions WHERE expires_at <= ?`, nowMillis())
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// JoinToken is a one-time device enrolment code.
type JoinToken struct {
	CodeHash  string
	UserID    string
	Label     string
	CreatedAt time.Time
	ExpiresAt time.Time
	UsedAt    *time.Time
	DeviceID  string
}

// CreateJoinToken stores a hashed enrolment code.
func (db *DB) CreateJoinToken(ctx context.Context, userID, codeHash, label string, ttl time.Duration) (*JoinToken, error) {
	if codeHash == "" || ttl <= 0 {
		return nil, ErrConflict
	}
	now := time.Now().UTC()
	jt := &JoinToken{
		CodeHash:  codeHash,
		UserID:    userID,
		Label:     truncate(label, 128),
		CreatedAt: now,
		ExpiresAt: now.Add(ttl),
	}
	_, err := db.sql.ExecContext(ctx,
		`INSERT INTO join_tokens (code_hash, user_id, label, created_at, expires_at) VALUES (?, ?, ?, ?, ?)`,
		jt.CodeHash, jt.UserID, jt.Label, toMillis(jt.CreatedAt), toMillis(jt.ExpiresAt))
	if err != nil {
		return nil, err
	}
	return jt, nil
}

// ConsumeJoinToken atomically marks a valid code as used and returns its owner.
// The single UPDATE ... WHERE used_at IS NULL is what makes enrolment codes
// genuinely one-time even if two devices race.
func (db *DB) ConsumeJoinToken(ctx context.Context, codeHash, deviceID string) (userID string, err error) {
	tx, err := db.sql.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback() }()

	var expires int64
	err = tx.QueryRowContext(ctx,
		`SELECT user_id, expires_at FROM join_tokens WHERE code_hash = ? AND used_at IS NULL`,
		codeHash).Scan(&userID, &expires)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", err
	}
	if expires <= nowMillis() {
		return "", ErrNotFound
	}
	res, err := tx.ExecContext(ctx,
		`UPDATE join_tokens SET used_at = ?, device_id = ? WHERE code_hash = ? AND used_at IS NULL`,
		nowMillis(), deviceID, codeHash)
	if err != nil {
		return "", err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return "", ErrNotFound
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	return userID, nil
}

// ListJoinTokens returns the account's outstanding codes.
func (db *DB) ListJoinTokens(ctx context.Context, userID string) ([]JoinToken, error) {
	rows, err := db.sql.QueryContext(ctx,
		`SELECT code_hash, user_id, label, created_at, expires_at, used_at, COALESCE(device_id, '')
		 FROM join_tokens WHERE user_id = ? ORDER BY created_at DESC LIMIT 50`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []JoinToken
	for rows.Next() {
		var (
			jt      JoinToken
			created int64
			expires int64
			used    sql.NullInt64
		)
		if err := rows.Scan(&jt.CodeHash, &jt.UserID, &jt.Label, &created, &expires, &used, &jt.DeviceID); err != nil {
			return nil, err
		}
		jt.CreatedAt = fromMillis(created)
		jt.ExpiresAt = fromMillis(expires)
		jt.UsedAt = nullTime(used)
		out = append(out, jt)
	}
	return out, rows.Err()
}

// DeleteExpiredJoinTokens removes stale codes. Used codes are kept for a
// month as an enrolment audit trail, then pruned so the table cannot grow
// without bound.
func (db *DB) DeleteExpiredJoinTokens(ctx context.Context) (int64, error) {
	res, err := db.sql.ExecContext(ctx,
		`DELETE FROM join_tokens
		 WHERE (expires_at <= ? AND used_at IS NULL)
		    OR (used_at IS NOT NULL AND used_at < ?)`,
		nowMillis(), nowMillis()-int64(30*24*time.Hour/time.Millisecond))
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// PutEscrow stores the passphrase-wrapped master key for an account.
func (db *DB) PutEscrow(ctx context.Context, userID string, e api.Escrow) error {
	// Refuse to overwrite a wrapped key with an empty or implausible one:
	// that would silently destroy the only escrowed copy of the master key.
	if e.KeyID == "" || len(e.WrappedKey) == 0 || len(e.WrappedKey) > 4096 ||
		len(e.Salt) == 0 || len(e.Salt) > 4096 {
		return ErrConflict
	}
	_, err := db.sql.ExecContext(ctx,
		`INSERT INTO key_escrow (user_id, key_id, wrapped_key, salt, created_at) VALUES (?, ?, ?, ?, ?)
		 ON CONFLICT(user_id) DO UPDATE SET key_id = excluded.key_id, wrapped_key = excluded.wrapped_key,
		 salt = excluded.salt, created_at = excluded.created_at`,
		userID, e.KeyID, e.WrappedKey, e.Salt, nowMillis())
	return err
}

// Escrow reads the wrapped master key.
func (db *DB) Escrow(ctx context.Context, userID string) (*api.Escrow, error) {
	var (
		e       api.Escrow
		created int64
	)
	err := db.sql.QueryRowContext(ctx,
		`SELECT key_id, wrapped_key, salt, created_at FROM key_escrow WHERE user_id = ?`, userID).
		Scan(&e.KeyID, &e.WrappedKey, &e.Salt, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	e.CreatedAt = fromMillis(created)
	return &e, nil
}

func normalizeEmail(email string) string {
	return strings.ToLower(strings.TrimSpace(email))
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	// Cut on a rune boundary so stored text stays valid UTF-8.
	s = s[:n]
	for len(s) > 0 && !utf8.ValidString(s) {
		s = s[:len(s)-1]
	}
	return s
}

// affected turns "UPDATE matched nothing" into ErrNotFound.
func affected(res sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}
