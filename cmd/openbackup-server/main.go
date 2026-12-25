// Command openbackup-server is the self-hosted OpenBackup server: agent
// protocol, dashboard API, and the embedded web UI in a single binary.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"runtime/debug"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/foisalislambd/openbackup/internal/idgen"
	"github.com/foisalislambd/openbackup/internal/logx"
	"github.com/foisalislambd/openbackup/internal/runtimestats"
	"github.com/foisalislambd/openbackup/internal/server/auth"
	"github.com/foisalislambd/openbackup/internal/server/config"
	"github.com/foisalislambd/openbackup/internal/server/httpapi"
	"github.com/foisalislambd/openbackup/internal/server/maintenance"
	"github.com/foisalislambd/openbackup/internal/server/store"
	"github.com/foisalislambd/openbackup/internal/server/web"
	"github.com/foisalislambd/openbackup/internal/version"
)

func main() {
	defer runtimestats.Dump(os.Getenv("OPENBACKUP_RUNTIME_STATS"))
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	command := "serve"
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		command, args = args[0], args[1:]
	} else if len(args) > 0 && (args[0] == "-h" || args[0] == "--help" || args[0] == "-help") {
		usage()
		return nil
	}
	switch command {
	case "serve":
		return runServe(args)
	case "check":
		return runCheck(args)
	case "invite":
		return runInvite(args)
	case "user":
		return runUser(args)
	case "health":
		return runHealth(args)
	case "version":
		if len(args) > 0 {
			return fmt.Errorf("version takes no arguments")
		}
		fmt.Println(version.String())
		return nil
	case "help", "-h", "--help":
		usage()
		return nil
	default:
		usage()
		return fmt.Errorf("unknown command %q", command)
	}
}

func usage() {
	fmt.Print(`openbackup-server - self-hosted backup server

Usage:
  openbackup-server [serve]            Run the server (default)
  openbackup-server check [--fix]      Verify that stored data matches the index
  openbackup-server invite [--email]   Create a device enrolment code
  openbackup-server user add           Create an account
  openbackup-server health             Probe a running server (used by Docker)
  openbackup-server version            Print the build version

Configuration comes from the environment; every value has a working default:
  OPENBACKUP_ADDR              listen address              (default :18200)
  OPENBACKUP_DATA_DIR          data directory              (default ./data)
  OPENBACKUP_PUBLIC_URL        externally reachable URL
  OPENBACKUP_ADMIN_EMAIL       bootstrap the first account
  OPENBACKUP_ADMIN_PASSWORD    bootstrap password
  OPENBACKUP_USER_PASSWORD     password for 'user add' (keeps it out of argv)
  OPENBACKUP_RETENTION_DAYS    default snapshot retention  (default 30)
  OPENBACKUP_QUOTA_BYTES       per-account quota, e.g. 500GB
  OPENBACKUP_TRUST_PROXY       honour X-Forwarded-For      (default false)
  OPENBACKUP_S3_ENDPOINT       store blobs in S3/MinIO instead of local disk
  OPENBACKUP_S3_BUCKET         bucket name
  OPENBACKUP_S3_ACCESS_KEY     access key
  OPENBACKUP_S3_SECRET_KEY     secret key
  OPENBACKUP_S3_USE_SSL        TLS to the object store     (default true)
`)
}

// deps holds the dependencies shared by every command.
type deps struct {
	cfg   config.Config
	db    *store.DB
	blobs store.Blobs
	log   *slog.Logger
}

// setup loads the configuration and opens storage.
func setup(ctx context.Context) (*deps, error) {
	cfg, err := config.Load()
	if err != nil {
		return nil, err
	}
	log := logx.New(logx.Options{Level: cfg.LogLevel, JSON: cfg.LogJSON})
	// The upload budget limits in-flight wire bytes, not the process heap.
	// When the operator has not set GOMEMLIMIT, keep the idle server from
	// holding an unbounded heap.
	if os.Getenv("GOMEMLIMIT") == "" {
		debug.SetMemoryLimit(128 << 20)
	}

	db, err := store.OpenDB(ctx, cfg.DBPath())
	if err != nil {
		return nil, err
	}
	blobs, err := openBlobs(ctx, cfg)
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	log.Info("storage ready", "blobs", blobs.Location(), "database", cfg.DBPath())
	return &deps{cfg: cfg, db: db, blobs: blobs, log: log}, nil
}

func (d *deps) Close() {
	if d.db != nil {
		_ = d.db.Close()
	}
}

// openBlobs selects the storage backend. Local disk is the default because it
// needs no credentials and no third party.
func openBlobs(ctx context.Context, cfg config.Config) (store.Blobs, error) {
	if endpoint := os.Getenv("OPENBACKUP_S3_ENDPOINT"); endpoint != "" {
		useSSL := true
		if v := os.Getenv("OPENBACKUP_S3_USE_SSL"); v != "" {
			parsed, err := strconv.ParseBool(strings.TrimSpace(v))
			if err != nil {
				// "FALSE" or "no" used to be read as true (only the exact
				// strings "false"/"0" disabled TLS), which either broke a
				// private MinIO or, worse, trained operators to ignore the
				// setting. An unparseable value now fails at startup.
				return nil, fmt.Errorf("config: OPENBACKUP_S3_USE_SSL must be a boolean: %w", err)
			}
			useSSL = parsed
		}
		bucket := os.Getenv("OPENBACKUP_S3_BUCKET")
		accessKey := os.Getenv("OPENBACKUP_S3_ACCESS_KEY")
		secretKey := os.Getenv("OPENBACKUP_S3_SECRET_KEY")
		if bucket == "" {
			return nil, errors.New("config: OPENBACKUP_S3_BUCKET is required when OPENBACKUP_S3_ENDPOINT is set")
		}
		if (accessKey == "") != (secretKey == "") {
			return nil, errors.New("config: OPENBACKUP_S3_ACCESS_KEY and OPENBACKUP_S3_SECRET_KEY must be set together")
		}
		if strings.Contains(endpoint, "://") || strings.Contains(endpoint, "/") {
			return nil, errors.New("config: OPENBACKUP_S3_ENDPOINT must be a host[:port] without a scheme or path")
		}
		return store.NewS3Blobs(ctx, store.S3Config{
			Endpoint:  endpoint,
			Bucket:    bucket,
			Prefix:    os.Getenv("OPENBACKUP_S3_PREFIX"),
			AccessKey: accessKey,
			SecretKey: secretKey,
			Region:    os.Getenv("OPENBACKUP_S3_REGION"),
			UseSSL:    useSSL,
		})
	}
	return store.NewFSBlobs(cfg.BlobDir())
}

func runServe(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	addr := fs.String("addr", "", "listen address (overrides OPENBACKUP_ADDR)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("serve: unexpected arguments %q", strings.Join(fs.Args(), " "))
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	d, err := setup(ctx)
	if err != nil {
		return err
	}
	defer d.Close()

	if *addr != "" {
		d.cfg.Addr = *addr
		// The override bypassed config validation; run it again so a bad
		// --addr fails here with a clear message, not inside Listen.
		if err := d.cfg.Validate(); err != nil {
			return err
		}
	}
	if err := bootstrapAdmin(ctx, d); err != nil {
		return err
	}
	if !d.cfg.SecureCookies && !isLoopbackAddr(d.cfg.Addr) {
		d.log.Warn("serving the dashboard and API without TLS on a non-loopback address; "+
			"session cookies and device tokens will cross the network in clear text. "+
			"Terminate TLS in a proxy and set OPENBACKUP_PUBLIC_URL to the https address",
			"addr", d.cfg.Addr)
	}

	ui := web.Handler()
	if ui == nil {
		d.log.Warn("no dashboard bundled in this build; the API is still fully usable")
	}
	srv, err := httpapi.New(httpapi.Options{
		Config: d.cfg,
		DB:     d.db,
		Blobs:  d.blobs,
		Logger: d.log,
		WebFS:  ui,
	})
	if err != nil {
		return err
	}
	defer srv.Close()

	// Maintenance runs in the background: retention, garbage collection, and
	// cleaning up after agents that died mid-backup. It is waited for at
	// shutdown so it cannot still be writing while the database closes.
	maintenanceDone := make(chan struct{})
	go func() {
		defer close(maintenanceDone)
		maintenance.New(d.db, d.blobs, d.log).Start(ctx, d.cfg.GCInterval)
	}()

	httpServer := &http.Server{
		Addr:    d.cfg.Addr,
		Handler: srv.Handler(),
		// Generous write timeout: a folder restore streams a ZIP that can take
		// hours on a slow link, and cutting it off would be worse than useless.
		ReadHeaderTimeout: 20 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    64 << 10,
	}

	// Bind before announcing readiness: "server listening" in the log must
	// mean the port is actually held, not merely attempted.
	listener, err := net.Listen("tcp", d.cfg.Addr)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", d.cfg.Addr, err)
	}
	errCh := make(chan error, 1)
	go func() {
		d.log.Info("server listening", "addr", listener.Addr().String(), "version", version.Version, "public_url", d.cfg.PublicURL)
		if err := httpServer.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()

	select {
	case err := <-errCh:
		stop()
		<-maintenanceDone
		return err
	case <-ctx.Done():
		d.log.Info("shutting down")
		// Give in-flight uploads and restores a moment to finish cleanly.
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		err := httpServer.Shutdown(shutdownCtx)
		select {
		case <-maintenanceDone:
		case <-time.After(10 * time.Second):
			d.log.Warn("maintenance did not stop within 10s; closing anyway")
		}
		return err
	}
}

// isLoopbackAddr reports whether a listen address only accepts local
// connections. An empty or wildcard host is not loopback.
func isLoopbackAddr(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil || host == "" {
		return false
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// bootstrapAdmin creates the first account from the environment, which is what
// lets a one-command install end with a usable login. The conditional insert
// makes "only if no account exists" atomic.
func bootstrapAdmin(ctx context.Context, d *deps) error {
	if d.cfg.AdminEmail == "" || d.cfg.AdminPassword == "" {
		return nil
	}
	count, err := d.db.CountUsers(ctx)
	if err != nil {
		return err
	}
	if count > 0 {
		return nil
	}
	hash, err := auth.HashPassword(d.cfg.AdminPassword)
	if err != nil {
		return fmt.Errorf("bootstrap admin: %w", err)
	}
	user, err := d.db.CreateFirstUser(ctx, d.cfg.AdminEmail, hash)
	if err != nil {
		if errors.Is(err, store.ErrConflict) {
			// Another process created the first account while we were hashing.
			return nil
		}
		return fmt.Errorf("bootstrap admin: %w", err)
	}
	d.log.Info("created the first administrator account", "email", user.Email)
	return nil
}

// runHealth probes a running server over HTTP and exits non-zero if it is not
// serving. The container image has no shell and no curl, so the binary has to be
// able to check itself; it also means one health definition rather than a
// Dockerfile's idea of one and the server's idea of another.
func runHealth(args []string) error {
	fs := flag.NewFlagSet("health", flag.ContinueOnError)
	target := fs.String("url", "", "base URL to probe (defaults to the configured listen address)")
	timeout := fs.Duration("timeout", 5*time.Second, "how long to wait")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("health: unexpected arguments %q", strings.Join(fs.Args(), " "))
	}
	if *timeout <= 0 {
		return errors.New("health: --timeout must be positive")
	}

	probe := *target
	if probe == "" {
		addr := os.Getenv("OPENBACKUP_ADDR")
		if addr == "" {
			addr = ":18200"
		}
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return fmt.Errorf("health: OPENBACKUP_ADDR %q is not host:port", addr)
		}
		if host == "" || host == "0.0.0.0" || host == "::" {
			host = "127.0.0.1"
		}
		probe = "http://" + net.JoinHostPort(host, port)
	}
	parsed, err := url.Parse(probe)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return fmt.Errorf("health: --url %q must be an http(s) base URL", probe)
	}

	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(probe, "/")+"/api/v1/health", nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("server is not answering on %s: %w", probe, err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("server returned %s", resp.Status)
	}
	fmt.Println("ok")
	return nil
}

func runCheck(args []string) error {
	fs := flag.NewFlagSet("check", flag.ContinueOnError)
	fix := fs.Bool("fix", false, "delete stored objects that the index does not reference")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("check: unexpected arguments %q", strings.Join(fs.Args(), " "))
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	d, err := setup(ctx)
	if err != nil {
		return err
	}
	defer d.Close()

	result, err := maintenance.New(d.db, d.blobs, d.log).Check(ctx, *fix)
	if err != nil {
		return err
	}
	fmt.Printf("scanned %d stored objects in %s\n", result.ScannedBlobs, result.Duration.Round(time.Millisecond))
	fmt.Printf("orphan objects: %d%s\n", len(result.OrphanBlobs), map[bool]string{true: " (deleted)", false: ""}[*fix])
	fmt.Printf("missing objects: %d\n", len(result.MissingBlobs))
	fmt.Printf("snapshots that would fail to restore: %d\n", len(result.UnrestorableSnapshots))
	for _, id := range result.UnrestorableSnapshots {
		fmt.Println("  ", id)
	}
	if len(result.MissingBlobs) > 0 {
		return errors.New("repository is missing data; the snapshots listed above cannot be fully restored")
	}
	return nil
}

func runInvite(args []string) error {
	fs := flag.NewFlagSet("invite", flag.ContinueOnError)
	email := fs.String("email", "", "account to enrol the device into (defaults to the only account)")
	label := fs.String("label", "", "note shown next to the code in the dashboard")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("invite: unexpected arguments %q", strings.Join(fs.Args(), " "))
	}
	if len(*label) > 128 {
		return errors.New("invite: --label must be at most 128 characters")
	}
	if *email != "" {
		if err := auth.ValidateEmail(*email); err != nil {
			return err
		}
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	d, err := setup(ctx)
	if err != nil {
		return err
	}
	defer d.Close()

	user, err := resolveUser(ctx, d, auth.NormalizeEmail(*email))
	if err != nil {
		return err
	}
	code, err := idgen.JoinCode()
	if err != nil {
		return err
	}
	token, err := d.db.CreateJoinToken(ctx, user.ID, auth.HashToken(idgen.NormalizeJoinCode(code)), *label, d.cfg.JoinTokenTTL)
	if err != nil {
		return err
	}
	serverURL := d.cfg.PublicURL
	if serverURL == "" {
		serverURL = localURL(d.cfg.Addr)
	}
	fmt.Printf(`Enrolment code for %s (valid until %s):

    %s

Run this on the device you want to back up:

    openbackup connect --server %s --code %s

`, user.Email, token.ExpiresAt.Local().Format(time.RFC1123), code, serverURL, code)
	return nil
}

// localURL turns a listen address into an address a device can dial.
//
// The listen address may be ":18200", "0.0.0.0:18200" or "127.0.0.1:18099", and
// only the last is a usable host. Printing a URL that cannot be dialled is worse
// than printing none, because the first thing a new user does is copy it.
func localURL(addr string) string {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return "http://localhost:18200"
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "localhost"
	}
	return "http://" + net.JoinHostPort(host, port)
}

func runUser(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: openbackup-server user add --email <email> [--password <password>]")
	}
	switch args[0] {
	case "add":
	default:
		return fmt.Errorf("unknown user subcommand %q", args[0])
	}
	fs := flag.NewFlagSet("user add", flag.ContinueOnError)
	email := fs.String("email", "", "email address")
	password := fs.String("password", "", "password (generated and printed when omitted; OPENBACKUP_USER_PASSWORD keeps it out of argv)")
	admin := fs.Bool("admin", true, "grant administrator rights")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("user add: unexpected arguments %q", strings.Join(fs.Args(), " "))
	}
	if *email == "" {
		return errors.New("--email is required")
	}
	if err := auth.ValidateEmail(*email); err != nil {
		return err
	}
	*email = auth.NormalizeEmail(*email)
	if *password == "" {
		// Prefer the environment over argv: a password on the command line
		// is visible in the process list and shell history.
		*password = os.Getenv("OPENBACKUP_USER_PASSWORD")
	}
	generated := false
	if *password == "" {
		secret, err := idgen.Secret(12)
		if err != nil {
			return err
		}
		*password = secret
		generated = true
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	d, err := setup(ctx)
	if err != nil {
		return err
	}
	defer d.Close()

	hash, err := auth.HashPassword(*password)
	if err != nil {
		return err
	}
	user, err := d.db.CreateUser(ctx, *email, hash, *admin)
	if err != nil {
		return err
	}
	fmt.Printf("created account %s\n", user.Email)
	if generated {
		fmt.Printf("password: %s\n", *password)
	}
	return nil
}

// resolveUser finds the account to act on, defaulting to the only one when a
// server has just one, which is the common self-hosted case.
func resolveUser(ctx context.Context, d *deps, email string) (*store.User, error) {
	if email != "" {
		return d.db.UserByEmail(ctx, email)
	}
	count, err := d.db.CountUsers(ctx)
	if err != nil {
		return nil, err
	}
	if count == 0 {
		return nil, errors.New("no accounts exist yet; create one with 'openbackup-server user add --email you@example.com'")
	}
	if count > 1 {
		return nil, errors.New("several accounts exist; pass --email to choose one")
	}
	return d.db.FirstUser(ctx)
}
