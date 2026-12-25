package config

import (
	"strings"
	"testing"
	"time"
)

func TestParseBytesRejectsDangerousValues(t *testing.T) {
	invalid := []string{"", "-5GB", "-1", "infGB", "NaNGB", "1e3GB", "0x10GB",
		"1_000GB", "999999999999TB", "GB", "1.2.3GB", "+5GB", "5XB"}
	for _, in := range invalid {
		if n, err := ParseBytes(in); err == nil {
			t.Errorf("ParseBytes(%q) = %d, want error", in, n)
		}
	}
	valid := map[string]int64{
		"10": 10, "0": 0, "512K": 512 << 10, "4MiB": 4 << 20,
		"2 GB": 2_000_000_000, "1.5GB": 1_500_000_000, "2TiB": 2 << 40,
	}
	for in, want := range valid {
		if n, err := ParseBytes(in); err != nil || n != want {
			t.Errorf("ParseBytes(%q) = %d, %v; want %d", in, n, err, want)
		}
	}
}

func TestValidateRejectsUnsafeValues(t *testing.T) {
	cases := map[string]func(*Config){
		"empty addr":        func(c *Config) { c.Addr = "" },
		"bad addr":          func(c *Config) { c.Addr = "not a host:port:extra" },
		"empty data dir":    func(c *Config) { c.DataDir = "" },
		"max body zero":     func(c *Config) { c.MaxBodyBytes = 0 },
		"max body negative": func(c *Config) { c.MaxBodyBytes = -1 },
		"max chunk zero":    func(c *Config) { c.MaxChunkBytes = 0 },
		"quota negative":    func(c *Config) { c.QuotaBytes = -1 },
		"budget negative":   func(c *Config) { c.UploadBudgetBytes = -1 },
		"session ttl zero":  func(c *Config) { c.SessionTTL = 0 },
		"join ttl negative": func(c *Config) { c.JoinTokenTTL = -time.Hour },
		"gc interval zero":  func(c *Config) { c.GCInterval = 0 },
		"retention huge":    func(c *Config) { c.RetentionDays = 100000 },
		"bad log level":     func(c *Config) { c.LogLevel = "verbose" },
		"admin email only":  func(c *Config) { c.AdminEmail = "a@example.com" },
		"admin password only": func(c *Config) {
			c.AdminPassword = "a-long-enough-password"
		},
		"admin email invalid": func(c *Config) {
			c.AdminEmail = "not-an-email"
			c.AdminPassword = "a-long-enough-password"
		},
		"public url scheme": func(c *Config) { c.PublicURL = "javascript:alert(1)" },
		"public url creds":  func(c *Config) { c.PublicURL = "https://user:pass@example.com" },
		"public url query":  func(c *Config) { c.PublicURL = "https://example.com/?x=1" },
		"public url no host": func(c *Config) {
			c.PublicURL = "https:///path"
		},
	}
	for name, mutate := range cases {
		cfg := Default()
		mutate(&cfg)
		if err := cfg.Validate(); err == nil {
			t.Errorf("%s: Validate() = nil, want error", name)
		}
	}
	cfg := Default()
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Default().Validate() = %v", err)
	}
}

// An upper-case HTTPS public URL must still turn on Secure cookies; the
// scheme check used to be a case-sensitive prefix match.
func TestLoadNormalizesPublicURLAndSecureCookies(t *testing.T) {
	for _, key := range []string{
		"OPENBACKUP_ADDR", "OPENBACKUP_DATA_DIR", "OPENBACKUP_LOG_LEVEL",
		"OPENBACKUP_ADMIN_EMAIL", "OPENBACKUP_ADMIN_PASSWORD",
		"OPENBACKUP_TRUST_PROXY", "OPENBACKUP_ALLOW_SIGNUP", "OPENBACKUP_LOG_JSON",
		"OPENBACKUP_REQUIRE_ENCRYPTION", "OPENBACKUP_SECURE_COOKIES",
		"OPENBACKUP_SESSION_TTL", "OPENBACKUP_JOIN_TOKEN_TTL", "OPENBACKUP_GC_INTERVAL",
		"OPENBACKUP_RETENTION_DAYS", "OPENBACKUP_MAX_CHUNK_BYTES",
		"OPENBACKUP_MAX_BODY_BYTES", "OPENBACKUP_QUOTA_BYTES", "OPENBACKUP_UPLOAD_BUDGET",
	} {
		t.Setenv(key, "")
	}
	t.Setenv("OPENBACKUP_PUBLIC_URL", "HTTPS://Backup.Example.COM/")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.SecureCookies {
		t.Fatal("SecureCookies not derived from upper-case HTTPS public URL")
	}
	if cfg.PublicURL != "https://backup.example.com" {
		t.Fatalf("PublicURL = %q, want normalized https://backup.example.com", cfg.PublicURL)
	}
	if strings.Contains(cfg.PublicURL, " ") {
		t.Fatal("public URL contains whitespace")
	}
}
