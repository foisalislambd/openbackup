// Package config loads the server configuration.
//
// Everything has a working default and can be overridden by an environment
// variable, because the target deployment is a single docker compose file on a
// VPS where editing a config file is friction the user should not need.
package config

import (
	"errors"
	"fmt"
	"math"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/foisalislambd/openbackup/internal/server/auth"
)

// Config is the server configuration.
type Config struct {
	// Addr is the listen address.
	Addr string
	// DataDir holds the SQLite database and the blob store.
	DataDir string
	// PublicURL is the externally reachable base URL, shown in enrolment
	// instructions and used to build absolute links.
	PublicURL string
	// TrustProxy makes the server honour X-Forwarded-For, which is required
	// behind Caddy, nginx or Cloudflare and dangerous when exposed directly.
	TrustProxy bool
	// SessionTTL is how long a dashboard login lasts.
	SessionTTL time.Duration
	// JoinTokenTTL is how long an enrolment code stays valid.
	JoinTokenTTL time.Duration
	// AllowSignup permits self-registration. After the first account exists the
	// default is to require an invite, so an exposed server is not an open
	// storage relay.
	AllowSignup bool
	// MaxChunkBytes bounds a single chunk upload.
	MaxChunkBytes int64
	// MaxBodyBytes bounds JSON request bodies.
	MaxBodyBytes int64
	// RetentionDays is the default retention for new accounts.
	RetentionDays int
	// GCInterval is how often the retention and garbage collection job runs.
	GCInterval time.Duration
	// QuotaBytes is the default per-account quota; 0 means unlimited.
	QuotaBytes int64
	// UploadBudgetBytes caps the sum, across devices, of each upload's
	// max(wire bytes, declared plaintext). It is not a process heap cap.
	// Zero uses 64 MiB. A single request larger than the budget is rejected.
	UploadBudgetBytes int64
	// RequireEncryption refuses plaintext chunks server-wide. Accounts can also
	// require it individually from the dashboard; this is the harder switch, for
	// an operator who never wants readable data on the disk they administer.
	RequireEncryption bool
	// LogLevel is debug, info, warn or error.
	LogLevel string
	// LogJSON emits structured logs, which is what you want in a container.
	LogJSON bool
	// SecureCookies forces the Secure flag. Enabled automatically when
	// PublicURL is https.
	SecureCookies bool
	// AdminEmail and AdminPassword bootstrap the first account on an empty
	// database, which is what makes the one-command install work end to end.
	AdminEmail    string
	AdminPassword string
}

// Default returns the built-in configuration.
func Default() Config {
	return Config{
		Addr:          ":18200",
		DataDir:       "./data",
		SessionTTL:    30 * 24 * time.Hour,
		JoinTokenTTL:  24 * time.Hour,
		AllowSignup:   true,
		MaxChunkBytes: 16 << 20,
		MaxBodyBytes:  32 << 20,
		RetentionDays: 30,
		GCInterval:    time.Hour,
		LogLevel:      "info",
		LogJSON:       true,
	}
}

// Load builds a configuration from the environment, applying defaults.
func Load() (Config, error) {
	cfg := Default()
	cfg.Addr = strings.TrimSpace(env("OPENBACKUP_ADDR", cfg.Addr))
	cfg.DataDir = env("OPENBACKUP_DATA_DIR", cfg.DataDir)
	cfg.PublicURL = normalizePublicURL(env("OPENBACKUP_PUBLIC_URL", cfg.PublicURL))
	cfg.LogLevel = strings.ToLower(strings.TrimSpace(env("OPENBACKUP_LOG_LEVEL", cfg.LogLevel)))
	cfg.AdminEmail = auth.NormalizeEmail(env("OPENBACKUP_ADMIN_EMAIL", ""))
	cfg.AdminPassword = env("OPENBACKUP_ADMIN_PASSWORD", "")

	var err error
	if cfg.TrustProxy, err = envBool("OPENBACKUP_TRUST_PROXY", cfg.TrustProxy); err != nil {
		return cfg, err
	}
	if cfg.AllowSignup, err = envBool("OPENBACKUP_ALLOW_SIGNUP", cfg.AllowSignup); err != nil {
		return cfg, err
	}
	if cfg.LogJSON, err = envBool("OPENBACKUP_LOG_JSON", cfg.LogJSON); err != nil {
		return cfg, err
	}
	if cfg.RequireEncryption, err = envBool("OPENBACKUP_REQUIRE_ENCRYPTION", cfg.RequireEncryption); err != nil {
		return cfg, err
	}
	if cfg.SecureCookies, err = envBool("OPENBACKUP_SECURE_COOKIES", publicURLIsHTTPS(cfg.PublicURL)); err != nil {
		return cfg, err
	}
	if cfg.SessionTTL, err = envDuration("OPENBACKUP_SESSION_TTL", cfg.SessionTTL); err != nil {
		return cfg, err
	}
	if cfg.JoinTokenTTL, err = envDuration("OPENBACKUP_JOIN_TOKEN_TTL", cfg.JoinTokenTTL); err != nil {
		return cfg, err
	}
	if cfg.GCInterval, err = envDuration("OPENBACKUP_GC_INTERVAL", cfg.GCInterval); err != nil {
		return cfg, err
	}
	if cfg.RetentionDays, err = envInt("OPENBACKUP_RETENTION_DAYS", cfg.RetentionDays); err != nil {
		return cfg, err
	}
	if cfg.MaxChunkBytes, err = envBytes("OPENBACKUP_MAX_CHUNK_BYTES", cfg.MaxChunkBytes); err != nil {
		return cfg, err
	}
	if cfg.MaxBodyBytes, err = envBytes("OPENBACKUP_MAX_BODY_BYTES", cfg.MaxBodyBytes); err != nil {
		return cfg, err
	}
	if cfg.QuotaBytes, err = envBytes("OPENBACKUP_QUOTA_BYTES", cfg.QuotaBytes); err != nil {
		return cfg, err
	}
	if cfg.UploadBudgetBytes, err = envBytes("OPENBACKUP_UPLOAD_BUDGET", cfg.UploadBudgetBytes); err != nil {
		return cfg, err
	}
	return cfg, cfg.Validate()
}

// Validate checks the configuration for values that would fail at runtime.
// The documentation promises an invalid value fails at startup naming the
// problem, rather than being silently ignored — a silently ignored limit is
// worse than a crash, because the operator believes it is in force. In
// particular a non-positive MaxBodyBytes used to disable the request body
// limit entirely, and a negative quota was read as "unlimited".
func (c *Config) Validate() error {
	if c.Addr == "" {
		return errors.New("config: listen address must not be empty")
	}
	if _, err := net.ResolveTCPAddr("tcp", c.Addr); err != nil {
		return fmt.Errorf("config: listen address %q is not a valid host:port: %w", c.Addr, err)
	}
	if c.DataDir == "" {
		return errors.New("config: data directory must not be empty")
	}
	if c.PublicURL != "" {
		if err := validatePublicURL(c.PublicURL); err != nil {
			return err
		}
	}
	switch strings.ToLower(c.LogLevel) {
	case "debug", "info", "warn", "error":
	default:
		return fmt.Errorf("config: OPENBACKUP_LOG_LEVEL %q must be debug, info, warn or error", c.LogLevel)
	}
	if c.RetentionDays < 0 || c.RetentionDays > 3650 {
		return errors.New("config: retention days must be between 0 (keep forever) and 3650")
	}
	if c.MaxChunkBytes <= 0 {
		return errors.New("config: max chunk bytes must be positive")
	}
	if c.MaxBodyBytes <= 0 {
		return errors.New("config: max body bytes must be positive")
	}
	if c.QuotaBytes < 0 {
		return errors.New("config: quota bytes must not be negative (0 means unlimited)")
	}
	if c.UploadBudgetBytes < 0 {
		return errors.New("config: upload budget must not be negative (0 means the default)")
	}
	if c.SessionTTL <= 0 || c.SessionTTL > 365*24*time.Hour {
		return errors.New("config: session TTL must be between 1ns and 8760h")
	}
	if c.JoinTokenTTL <= 0 || c.JoinTokenTTL > 30*24*time.Hour {
		return errors.New("config: join token TTL must be between 1ns and 720h")
	}
	if c.GCInterval <= 0 {
		return errors.New("config: GC interval must be positive")
	}
	if (c.AdminEmail == "") != (c.AdminPassword == "") {
		// Half-configured bootstrap used to be silently ignored, leaving the
		// first-run setup screen open to whoever found the server first while
		// the operator believed an admin already existed.
		return errors.New("config: OPENBACKUP_ADMIN_EMAIL and OPENBACKUP_ADMIN_PASSWORD must be set together")
	}
	if c.AdminEmail != "" {
		if err := auth.ValidateEmail(c.AdminEmail); err != nil {
			return fmt.Errorf("config: OPENBACKUP_ADMIN_EMAIL: %w", err)
		}
	}
	return nil
}

// normalizePublicURL trims whitespace and trailing slashes and lower-cases
// the scheme and host, so "HTTPS://Backup.Example.com/" is recognised as
// https (and therefore turns on Secure cookies) instead of silently not.
func normalizePublicURL(raw string) string {
	raw = strings.TrimRight(strings.TrimSpace(raw), "/")
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return raw
	}
	u.Scheme = strings.ToLower(u.Scheme)
	u.Host = strings.ToLower(u.Host)
	return strings.TrimRight(u.String(), "/")
}

func publicURLIsHTTPS(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && strings.EqualFold(u.Scheme, "https")
}

// validatePublicURL rejects values that would produce broken enrolment
// commands or misleading cookie flags: a non-http(s) scheme, a missing host,
// embedded credentials, or a query/fragment (the value is a base URL that
// paths are appended to, and it is printed into a copy-paste shell command).
func validatePublicURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("config: OPENBACKUP_PUBLIC_URL %q is not a valid URL: %w", raw, err)
	}
	if !strings.EqualFold(u.Scheme, "http") && !strings.EqualFold(u.Scheme, "https") {
		return fmt.Errorf("config: OPENBACKUP_PUBLIC_URL %q must start with http:// or https://", raw)
	}
	if u.Host == "" {
		return fmt.Errorf("config: OPENBACKUP_PUBLIC_URL %q has no host", raw)
	}
	if u.User != nil {
		return errors.New("config: OPENBACKUP_PUBLIC_URL must not contain credentials")
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return errors.New("config: OPENBACKUP_PUBLIC_URL must not contain a query or fragment")
	}
	if strings.ContainsAny(raw, " \t\r\n") {
		return errors.New("config: OPENBACKUP_PUBLIC_URL must not contain whitespace")
	}
	return nil
}

// DBPath returns the SQLite file path.
func (c *Config) DBPath() string { return filepath.Join(c.DataDir, "openbackup.db") }

// BlobDir returns the blob store root.
func (c *Config) BlobDir() string { return filepath.Join(c.DataDir, "blobs") }

func env(key, def string) string {
	if v, ok := os.LookupEnv(key); ok && v != "" {
		return v
	}
	return def
}

func envBool(key string, def bool) (bool, error) {
	v, ok := os.LookupEnv(key)
	if !ok || v == "" {
		return def, nil
	}
	b, err := strconv.ParseBool(strings.TrimSpace(v))
	if err != nil {
		return def, fmt.Errorf("config: %s must be a boolean: %w", key, err)
	}
	return b, nil
}

func envInt(key string, def int) (int, error) {
	v, ok := os.LookupEnv(key)
	if !ok || v == "" {
		return def, nil
	}
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil {
		return def, fmt.Errorf("config: %s must be an integer: %w", key, err)
	}
	return n, nil
}

func envDuration(key string, def time.Duration) (time.Duration, error) {
	v, ok := os.LookupEnv(key)
	if !ok || v == "" {
		return def, nil
	}
	d, err := time.ParseDuration(strings.TrimSpace(v))
	if err != nil {
		return def, fmt.Errorf("config: %s must be a duration such as 30m or 24h: %w", key, err)
	}
	return d, nil
}

// envBytes parses a size that may carry a unit suffix, so operators can write
// OPENBACKUP_QUOTA_BYTES=500GB instead of counting zeros.
func envBytes(key string, def int64) (int64, error) {
	v, ok := os.LookupEnv(key)
	if !ok || v == "" {
		return def, nil
	}
	n, err := ParseBytes(v)
	if err != nil {
		return def, fmt.Errorf("config: %s: %w", key, err)
	}
	return n, nil
}

// ParseBytes parses sizes such as "10", "512K", "4MiB", "2 GB". Negative,
// non-finite and overflowing values are rejected: strconv.ParseFloat happily
// accepts "inf", "NaN" and hex floats, and converting those to int64 wraps
// into a negative limit that downstream code reads as "unlimited".
func ParseBytes(s string) (int64, error) {
	s = strings.TrimSpace(strings.ToUpper(s))
	if s == "" {
		return 0, errors.New("empty size")
	}
	multipliers := []struct {
		suffix string
		factor int64
	}{
		{"KIB", 1 << 10}, {"MIB", 1 << 20}, {"GIB", 1 << 30}, {"TIB", 1 << 40},
		{"KB", 1000}, {"MB", 1000 * 1000}, {"GB", 1000 * 1000 * 1000}, {"TB", 1000 * 1000 * 1000 * 1000},
		{"K", 1 << 10}, {"M", 1 << 20}, {"G", 1 << 30}, {"T", 1 << 40}, {"B", 1},
	}
	for _, m := range multipliers {
		if strings.HasSuffix(s, m.suffix) {
			num := strings.TrimSpace(strings.TrimSuffix(s, m.suffix))
			if !isDecimalNumber(num) {
				return 0, fmt.Errorf("invalid size %q", s)
			}
			f, err := strconv.ParseFloat(num, 64)
			if err != nil || math.IsNaN(f) || math.IsInf(f, 0) || f < 0 {
				return 0, fmt.Errorf("invalid size %q", s)
			}
			scaled := f * float64(m.factor)
			if scaled > float64(math.MaxInt64) {
				return 0, fmt.Errorf("size %q is too large", s)
			}
			return int64(scaled), nil
		}
	}
	if !isDecimalNumber(s) {
		return 0, fmt.Errorf("invalid size %q", s)
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid size %q", s)
	}
	return n, nil
}

// isDecimalNumber accepts only plain non-negative decimal notation: digits
// with at most one fractional part. Signs, exponents, hex, underscores and
// the words ParseFloat special-cases are all refused.
func isDecimalNumber(s string) bool {
	if s == "" {
		return false
	}
	digits, dots := 0, 0
	for _, c := range s {
		switch {
		case c >= '0' && c <= '9':
			digits++
		case c == '.':
			dots++
			if dots > 1 {
				return false
			}
		default:
			return false
		}
	}
	return digits > 0
}
