// Package engine orchestrates the agent: scanning, watching, uploading and
// reporting.
//
// The lifecycle is one long-lived loop. On start it runs a backup, then it sits
// on the watcher and only wakes when files change; a periodic full scan catches
// whatever the watcher could not see (the machine was off, an event was dropped,
// an external drive came back). Everything is gated by the governor, so none of
// it competes with the person using the computer.
package engine

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/foisalislambd/openbackup/internal/agent/config"
	"github.com/foisalislambd/openbackup/internal/agent/governor"
	"github.com/foisalislambd/openbackup/internal/agent/index"
	"github.com/foisalislambd/openbackup/internal/agent/ipc"
	"github.com/foisalislambd/openbackup/internal/agent/scanner"
	"github.com/foisalislambd/openbackup/internal/agent/uploader"
	"github.com/foisalislambd/openbackup/internal/agent/watcher"
	"github.com/foisalislambd/openbackup/internal/api"
	"github.com/foisalislambd/openbackup/internal/chunk"
	"github.com/foisalislambd/openbackup/internal/codec"
	"github.com/foisalislambd/openbackup/internal/ignore"
	"github.com/foisalislambd/openbackup/internal/throttle"
	"github.com/foisalislambd/openbackup/internal/version"
)

// entryBatchSize is how many file entries are sent per request.
const entryBatchSize = 500

// Engine runs the agent.
type Engine struct {
	// cfg is replaced by Reload and read from the heartbeat goroutine, so every
	// access goes through cfgMu (see config()).
	cfgMu  sync.RWMutex
	cfg    *config.Config
	log    *slog.Logger
	client *api.Client
	codec  *codec.Codec
	idx    *index.Index
	gov    *governor.Governor
	bucket *throttle.Bucket
	up     *uploader.Uploader

	// policy is the server-provided policy, refreshed by each heartbeat.
	policyMu sync.RWMutex
	policy   api.Policy

	// set holds the settings the engine is actually running with: the file's
	// settings with the server's policy applied on top. Reload replaces it, so
	// changing a folder or a limit takes effect without restarting the service.
	setMu sync.RWMutex
	set   config.Settings
	// rulesMu guards rules: Reload replaces the matcher while a backup or the
	// watcher may be reading it.
	rulesMu sync.RWMutex
	rules   *ignore.Matcher
	// lockFile holds the single-instance lock for the state directory.
	lockFile *os.File
	// policyCapApplied records that the upload cap came from server policy,
	// so removing the policy can restore the local limit.
	policyCapApplied bool

	// staged holds index updates until the matching chunks have been flushed.
	// Touches for unchanged files are in the same list so they are committed
	// before a full scan deletes anything it did not see.
	staged        []index.Change
	stagedEntries []api.Entry

	// watch is the live watcher, kept here so Reload can adjust which folders are
	// being watched. It is nil when real-time watching is unavailable.
	watchMu sync.Mutex
	watch   *watcher.Watcher

	mu       sync.Mutex
	state    api.AgentState
	progress Status
	// backupMu serialises backup runs: two overlapping runs would fight over the
	// index and produce confusing snapshots.
	backupMu sync.Mutex

	// trigger asks the loop to run a backup now.
	trigger chan trigger
	events  *eventBuffer

	// deferral counts consecutive governor-deferred runs, backing the retry
	// off from 2 minutes up to half an hour so a long-lived condition (a
	// permanently metered link, a kiosk that is always fullscreen) does not
	// wake the machine every two minutes forever.
	deferral int
}

// nextDeferral returns the wait before the next retry of a deferred backup,
// doubling per consecutive deferral and capped at 30 minutes.
func (e *Engine) nextDeferral() time.Duration {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.deferral++
	delay := 2 * time.Minute
	for range e.deferral - 1 {
		delay *= 2
		if delay >= 30*time.Minute {
			return 30 * time.Minute
		}
	}
	return delay
}

// trigger describes why a backup run was requested.
type trigger struct {
	full   bool
	reason string
	// paths limits the run to specific files, used for watcher-driven backups.
	paths []watcher.Change
}

// Status is a snapshot of what the agent is doing, shown by the CLI and tray.
type Status struct {
	State         api.AgentState `json:"state"`
	Message       string         `json:"message"`
	CurrentPath   string         `json:"current_path,omitempty"`
	FilesDone     int64          `json:"files_done"`
	FilesTotal    int64          `json:"files_total"`
	BytesUploaded int64          `json:"bytes_uploaded"`
	BytesSkipped  int64          `json:"bytes_skipped"`
	StartedAt     time.Time      `json:"started_at,omitempty"`
	LastBackupAt  time.Time      `json:"last_backup_at,omitempty"`
	LastError     string         `json:"last_error,omitempty"`
	Paused        bool           `json:"paused"`
	PauseReason   string         `json:"pause_reason,omitempty"`
}

// Options configures an Engine.
type Options struct {
	Config *config.Config
	Logger *slog.Logger
	// StateDir holds the local index.
	StateDir string
}

// New builds an Engine from configuration.
func New(ctx context.Context, opts Options) (*Engine, error) {
	cfg := opts.Config
	if cfg == nil {
		return nil, errors.New("engine: configuration is required")
	}
	if !cfg.Enrolled() {
		return nil, errors.New("this device is not connected to a server yet; run 'openbackup connect' first")
	}
	log := opts.Logger
	if log == nil {
		log = slog.Default()
	}

	client, err := api.NewClient(cfg.ServerURL, cfg.DeviceToken)
	if err != nil {
		return nil, err
	}

	set := cfg.Settings()
	codecOpts := codec.Options{}
	if set.Encryption.Enabled {
		key, err := codec.KeyFromRecoveryCode(set.Encryption.RecoveryCode)
		if err != nil {
			return nil, fmt.Errorf("engine: encryption is enabled but the key is unusable: %w", err)
		}
		codecOpts.Key = key
	}
	c, err := codec.New(codecOpts)
	if err != nil {
		return nil, err
	}

	stateDir := opts.StateDir
	if stateDir == "" {
		stateDir, err = config.StateDir()
		if err != nil {
			return nil, err
		}
	}
	// One engine per state directory: a CLI foreground backup racing the
	// daemon would interleave index generations and snapshot parents.
	lockFile, err := acquireInstanceLock(stateDir)
	if err != nil {
		c.Close()
		return nil, err
	}
	idx, err := index.Open(ctx, filepath.Join(stateDir, "index.db"))
	if err != nil {
		releaseInstanceLock(lockFile)
		c.Close()
		return nil, err
	}

	bucket := throttle.NewBucket(set.Limits.UploadBytesPerSec)
	up, err := uploader.New(uploader.Options{
		Client:      client,
		Codec:       c,
		Bucket:      bucket,
		ChunkConfig: chunk.DefaultConfig(),
		Concurrency: set.Limits.UploadConcurrency,
	})
	if err != nil {
		_ = idx.Close()
		releaseInstanceLock(lockFile)
		c.Close()
		return nil, err
	}

	e := &Engine{
		cfg:      cfg,
		log:      log,
		client:   client,
		codec:    c,
		idx:      idx,
		gov:      governor.New(set.Limits),
		bucket:   bucket,
		up:       up,
		trigger:  make(chan trigger, 4),
		events:   newEventBuffer(),
		state:    api.StateIdle,
		set:      set,
		rules:    ignore.New(set.IgnoreConfig()),
		lockFile: lockFile,
	}
	if set.Paused {
		e.gov.Pause()
	}
	up.Progress = e.onProgress
	up.SetReadLimit(set.Limits.ReadBytesPerSec)
	up.SetGate(e.pace)
	e.applyRuntime(set)
	return e, nil
}

// pace is the uploader's gate between chunk batches.
func (e *Engine) pace(ctx context.Context) error { return e.gov.Pace(ctx) }

// applyRuntime installs process limits that live outside the per-file governor
// check: memory target, scheduling priority and source-read pacing.
func (e *Engine) applyRuntime(set config.Settings) {
	governor.ApplyMemoryLimit(set.Limits.MemoryLimitBytes)
	governor.ApplyPriority(set.Limits.Priority)
	e.up.SetReadLimit(set.Limits.ReadBytesPerSec)
}

// config returns the live configuration pointer. Reload swaps it, so reads
// must go through here to stay race-free.
func (e *Engine) config() *config.Config {
	e.cfgMu.RLock()
	defer e.cfgMu.RUnlock()
	return e.cfg
}

func (e *Engine) setConfig(c *config.Config) {
	e.cfgMu.Lock()
	e.cfg = c
	e.cfgMu.Unlock()
}

// Close releases resources.
func (e *Engine) Close() {
	e.codec.Close()
	_ = e.idx.Close()
	releaseInstanceLock(e.lockFile)
	e.lockFile = nil
}

func (e *Engine) getRules() *ignore.Matcher {
	e.rulesMu.RLock()
	defer e.rulesMu.RUnlock()
	return e.rules
}

func (e *Engine) setRules(m *ignore.Matcher) {
	e.rulesMu.Lock()
	e.rules = m
	e.rulesMu.Unlock()
}

// Status returns the current status.
func (e *Engine) Status() Status {
	// Evaluate the governor before taking e.mu: the evaluation may probe CPU
	// usage, which can block for a few hundred milliseconds, and holding the
	// lock across that would stall progress updates and IPC status polls.
	paused := e.gov.Paused()
	var eval governor.State
	if !paused {
		eval = e.gov.Evaluate(context.Background())
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	status := e.progress
	status.State = e.state
	status.Paused = paused
	if !status.Paused && !eval.Allowed {
		status.Paused = true
		status.PauseReason = eval.Reason
	}
	return status
}

// Run starts the agent loop and blocks until ctx is cancelled.
func (e *Engine) Run(ctx context.Context) error {
	set := e.settings()
	e.log.Info("agent starting",
		"version", version.Version, "server", e.config().ServerURL, "device", e.config().DeviceName,
		"encrypted", set.Encryption.Enabled)

	// The first heartbeat also confirms the credentials still work, so a revoked
	// device fails immediately with a clear message instead of after a scan.
	if err := e.heartbeat(ctx); err != nil {
		if api.IsAuthError(err) {
			return fmt.Errorf("this device is no longer authorised (it may have been removed in the dashboard); "+
				"run 'openbackup connect' again: %w", err)
		}
		e.log.Warn("initial heartbeat failed; continuing offline", "error", err)
	}

	w, err := watcher.New(e.getRules(), set.Schedule.Debounce, e.log)
	if err != nil {
		e.log.Warn("real-time watching is unavailable; falling back to periodic scans", "error", err)
	}

	var wg sync.WaitGroup
	if w != nil {
		defer w.Close()
		e.setWatcher(w)
		defer e.setWatcher(nil)
		if err := w.AddRoots(ctx, set.EnabledRoots()); err != nil {
			e.log.Warn("could not watch every folder", "error", err)
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			w.Run(ctx)
		}()
	}

	wg.Add(1)
	go func() {
		defer wg.Done()
		e.heartbeatLoop(ctx)
	}()

	// Back up once at startup: the machine may have been off for a week.
	e.Trigger(trigger{full: true, reason: "agent started"})

	// A timer rather than a ticker, so a changed FullScanInterval takes effect
	// on the next fire instead of only after a restart.
	fullScan := time.NewTimer(e.settings().Schedule.FullScanInterval)
	defer fullScan.Stop()

	var changes <-chan []watcher.Change
	var overflow <-chan struct{}
	if w != nil {
		changes = w.Changes()
		overflow = w.Overflow()
	}

	for {
		select {
		case <-ctx.Done():
			wg.Wait()
			flushCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			e.flushEvents(flushCtx)
			cancel()
			return nil

		case t := <-e.trigger:
			e.runBackup(ctx, t)

		case <-fullScan.C:
			if w != nil {
				// A drive that was unplugged at startup has no watches;
				// re-registering is idempotent for folders already watched.
				if err := w.AddRoots(ctx, e.settings().EnabledRoots()); err != nil {
					e.log.Warn("could not watch every folder", "error", err)
				}
			}
			e.runBackup(ctx, trigger{full: true, reason: "scheduled full scan"})
			fullScan.Reset(max(e.settings().Schedule.FullScanInterval, time.Minute))

		case <-overflow:
			// Events were dropped, so the watcher's view is incomplete and only a
			// full scan can be trusted.
			e.log.Info("filesystem events were dropped; running a full scan to catch up")
			e.runBackup(ctx, trigger{full: true, reason: "filesystem events were dropped"})

		case batch := <-changes:
			e.runBackup(ctx, trigger{reason: fmt.Sprintf("%d files changed", len(batch)), paths: batch})
		}
	}
}

// RunOnce performs a single full backup and returns. It is what 'openbackup
// backup' uses when no background agent is running, and what a cron-style
// deployment would call.
func (e *Engine) RunOnce(ctx context.Context) error {
	e.log.Info("running a single backup", "device", e.config().DeviceName)
	// A long-lived embedder may call this repeatedly; each run must report only
	// its own numbers.
	e.backupMu.Lock()
	defer e.backupMu.Unlock()
	e.resetProgress()
	err := e.backup(ctx, trigger{full: true, reason: "manual backup"})
	flushCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	e.flushEvents(flushCtx)
	cancel()
	if err != nil {
		return err
	}
	stats := e.up.Stats()
	e.log.Info("backup finished",
		"files", stats.FilesUploaded.Load(),
		"uploaded", humanBytes(stats.BytesUploaded.Load()),
		"deduplicated", humanBytes(stats.BytesDeduplicated.Load()))
	return nil
}

// Trigger requests a backup run.
func (e *Engine) Trigger(t trigger) {
	select {
	case e.trigger <- t:
		return
	default:
	}
	if !t.full {
		return // a run is already queued; another delta would be redundant
	}
	// A full scan must not be dropped behind queued deltas: drain them and
	// queue the full run, which covers everything they would have.
	for {
		select {
		case <-e.trigger:
		default:
			select {
			case e.trigger <- t:
			default:
			}
			return
		}
	}
}

// BackupNow requests an immediate full backup, used by the CLI and by the
// dashboard's "back up now" command.
func (e *Engine) BackupNow(reason string) { e.Trigger(trigger{full: true, reason: reason}) }

// Pause stops backup work. A zero duration pauses until Resume.
func (e *Engine) Pause(d time.Duration) {
	if d < 0 {
		d = 0
	}
	if d > 0 {
		e.gov.PauseFor(d)
		return
	}
	e.gov.Pause()
	e.setPaused(true)
}

// setPaused records a lasting pause in memory and on disk, so it survives a
// restart of the service.
func (e *Engine) setPaused(paused bool) {
	e.setMu.Lock()
	e.set.Paused = paused
	e.setMu.Unlock()
	if err := e.config().Update(func(c *config.Config) error {
		c.Paused = paused
		return nil
	}); err != nil {
		e.log.Error("save configuration", "error", err)
	}
}

// Resume restarts backup work and picks up whatever changed while paused.
func (e *Engine) Resume() {
	e.gov.Resume()
	e.setPaused(false)
	e.BackupNow("resumed")
}

// settings returns the settings the engine is running with.
func (e *Engine) settings() config.Settings {
	e.setMu.RLock()
	defer e.setMu.RUnlock()
	return e.set
}

func (e *Engine) setSettings(s config.Settings) {
	e.setMu.Lock()
	e.set = s
	e.setMu.Unlock()
}

// Reload re-reads the configuration file and applies it to the running agent.
//
// This is what makes the desktop app and the command line feel immediate: adding
// a folder or lowering the upload limit changes behaviour within a second,
// without restarting the service and without losing an in-flight backup.
//
// Two things cannot be changed this way, and are reported rather than half-done:
// turning encryption on or off, and moving to another server. Both would mean the
// data already in flight no longer matches the configuration, so they need a
// restart.
func (e *Engine) Reload(ctx context.Context) error {
	// Without a file there is nothing to re-read, and resolving the default path
	// here would read some other installation's configuration.
	if e.config().Path() == "" {
		return errors.New("this agent's configuration was not loaded from a file, so it cannot be reloaded")
	}
	fresh, err := config.Load(e.config().Path())
	if err != nil {
		return err
	}
	next := fresh.Settings()
	current := e.settings()

	if next.Encryption.KeyID != current.Encryption.KeyID || next.Encryption.Enabled != current.Encryption.Enabled {
		return errors.New("encryption settings changed; restart the OpenBackup service to apply them")
	}
	// The client still holds the old server and token; applying a new
	// enrolment here would report one device while backing up as another.
	if old := e.config(); fresh.ServerURL != old.ServerURL || fresh.DeviceToken != old.DeviceToken || fresh.DeviceID != old.DeviceID {
		return errors.New("the server connection changed; restart the OpenBackup service to apply it")
	}

	// The server's policy outranks the file, so re-apply it on top of what was
	// just read; otherwise a reload would quietly undo an administrator's cap.
	e.policyMu.RLock()
	policy := e.policy
	e.policyMu.RUnlock()
	if policy.MaxUploadBytesPerSec > 0 {
		next.Limits.UploadBytesPerSec = policy.MaxUploadBytesPerSec
		e.policyCapApplied = true
	}

	e.setSettings(next)
	e.setConfig(fresh)
	e.bucket.SetRate(next.Limits.UploadBytesPerSec)
	e.gov.SetLimits(next.Limits)
	e.applyRuntime(next)
	e.setRules(ignore.New(next.IgnoreConfig()))
	if next.Paused {
		e.gov.Pause()
	} else if current.Paused {
		e.gov.Resume()
	}

	// Watch the new folder set. Rebuilding the matcher matters as much as the
	// roots: a changed exclude rule must not keep firing watcher events for files
	// the user has just excluded.
	//
	// Registering watches walks the folder trees, which can take a while on a
	// large home directory, so it happens in the background: the caller is a user
	// interface waiting for a click to feel done, and the settings above are
	// already live.
	if w := e.watcher(); w != nil {
		w.SetMatcher(e.getRules())
		go func() {
			if err := w.SetRoots(context.WithoutCancel(ctx), next.EnabledRoots()); err != nil {
				e.log.Warn("could not watch every folder after reload", "error", err)
			}
		}()
	}

	added := newRoots(current.EnabledRoots(), next.EnabledRoots())
	e.log.Info("configuration reloaded",
		"folders", len(next.EnabledRoots()), "added", len(added),
		"upload_limit", next.Limits.UploadBytesPerSec)

	// A folder that was just added has never been backed up, so waiting for the
	// next scheduled scan would leave it unprotected for hours.
	if len(added) > 0 && !next.Paused {
		e.BackupNow("a folder was added")
	}
	return nil
}

// newRoots reports which enabled roots are in next but not in current.
func newRoots(current, next []config.Root) []config.Root {
	have := make(map[string]bool, len(current))
	for _, r := range current {
		have[strings.ToLower(r.Path)] = true
	}
	var out []config.Root
	for _, r := range next {
		if !have[strings.ToLower(r.Path)] {
			out = append(out, r)
		}
	}
	return out
}

func (e *Engine) watcher() *watcher.Watcher {
	e.watchMu.Lock()
	defer e.watchMu.Unlock()
	return e.watch
}

func (e *Engine) setWatcher(w *watcher.Watcher) {
	e.watchMu.Lock()
	e.watch = w
	e.watchMu.Unlock()
}

// Control adapts the Engine to the local control protocol used by the CLI, the
// desktop app and the tray.
func (e *Engine) Control() ipc.Handler { return controlAdapter{e} }

type controlAdapter struct{ e *Engine }

func (c controlAdapter) Status() any                        { return c.e.Status() }
func (c controlAdapter) BackupNow(reason string)            { c.e.BackupNow(reason) }
func (c controlAdapter) Pause(d time.Duration)              { c.e.Pause(d) }
func (c controlAdapter) Resume()                            { c.e.Resume() }
func (c controlAdapter) Reload(ctx context.Context) error   { return c.e.Reload(ctx) }
func (c controlAdapter) RecentEvents(limit int) []api.Event { return c.e.RecentEvents(limit) }

// runBackup performs one backup pass with all the guards around it.
func (e *Engine) runBackup(ctx context.Context, t trigger) {
	e.backupMu.Lock()
	defer e.backupMu.Unlock()

	if state := e.gov.Evaluate(ctx); !state.Allowed {
		e.setState(api.StatePaused, state.Reason)
		e.log.Info("backup deferred", "reason", state.Reason)
		// A deliberate pause is lifted by Resume, which triggers a backup of
		// its own; retrying on a timer would only fight the user. Governor
		// conditions (battery, metered link, fullscreen) clear on their own,
		// so those are retried with a growing delay.
		if !e.gov.Paused() {
			delay := e.nextDeferral()
			go func() {
				timer := time.NewTimer(delay)
				defer timer.Stop()
				select {
				case <-ctx.Done():
				case <-timer.C:
					e.Trigger(t)
				}
			}()
		}
		return
	}
	e.mu.Lock()
	e.deferral = 0
	e.mu.Unlock()

	start := time.Now()
	e.setState(api.StateScanning, t.reason)
	e.resetProgress()

	err := e.backup(ctx, t)
	switch {
	case err == nil:
		e.setState(api.StateIdle, "")
		e.setCurrentPath("")
		e.mu.Lock()
		e.progress.LastBackupAt = time.Now()
		e.progress.LastError = ""
		e.mu.Unlock()
		e.log.Info("backup finished", "reason", t.reason, "duration", time.Since(start).Round(time.Second))

	case errors.Is(err, context.Canceled):
		e.setState(api.StateIdle, "stopped")
		e.setCurrentPath("")

	case api.IsAuthError(err):
		e.setState(api.StateError, "this device is no longer authorised")
		e.event("error", "This device is no longer authorised. Reconnect it from the dashboard.", "", "")

	case api.IsQuotaError(err):
		e.setState(api.StateError, "the server is out of space for this account")
		e.event("error", "Backup stopped: the account's storage quota is full. "+
			"Free space by deleting old snapshots or raise the quota.", "", "")

	default:
		e.setState(api.StateError, err.Error())
		e.mu.Lock()
		e.progress.LastError = err.Error()
		e.mu.Unlock()
		e.log.Error("backup failed", "reason", t.reason, "error", err)
		e.event("error", "Backup failed: "+err.Error(), "", "")
	}
	e.flushEvents(ctx)
}

// backup runs a single snapshot.
func (e *Engine) backup(ctx context.Context, t trigger) error {
	defer e.reclaim()
	// One snapshot of the settings for the whole run: a folder added midway
	// through would otherwise appear in the walk but not in the snapshot's roots.
	// Staged state from an earlier failed run must never leak into this
	// snapshot: its chunks may not have reached the server.
	e.staged = nil
	e.stagedEntries = nil
	e.up.DiscardPending()
	set := e.settings()
	roots := set.EnabledRoots()
	if len(roots) == 0 {
		enabled := 0
		for _, r := range set.Roots {
			if r.Enabled {
				enabled++
			}
		}
		if enabled > 0 {
			return errors.New("none of the configured folders are available right now (drive disconnected?)")
		}
		e.log.Warn("no folders are configured for backup")
		return nil
	}
	for _, missing := range set.MissingRoots() {
		e.event("warn", fmt.Sprintf("Folder %q is not available right now, so it was not backed up.", missing.Path),
			missing.Path, "the folder or drive is missing")
	}

	if e.encryptionRequired() && !set.Encryption.Enabled {
		return errors.New("this server requires end-to-end encryption; run 'openbackup encrypt' before backing up")
	}

	parentID, err := e.idx.Meta(ctx, index.MetaLastSnapshotID)
	if err != nil {
		return err
	}
	// The recorded parent may be an incomplete snapshot (crash between
	// recording it and completing it) or belong to another device. A delta
	// on either would be unrestorable, so verify before chaining onto it.
	if parentID != "" && (len(t.paths) > 0 || !t.full) && !e.parentUsable(ctx, parentID) {
		e.log.Warn("recorded parent snapshot is not a completed backup of this device; taking a full snapshot", "parent", parentID)
		parentID = ""
	}
	chainLength := e.chainLength(ctx)

	kind := api.SnapshotDelta
	full := t.full || parentID == "" || chainLength >= set.Schedule.MaxDeltaChainLength
	if full {
		kind = api.SnapshotFull
		parentID = ""
	}
	// A partial (watcher-driven) run cannot produce a full snapshot: it never
	// looked at the whole tree, so it has nothing to say about files it skipped.
	if len(t.paths) > 0 {
		if parentID == "" {
			// Nothing to build a delta on yet; promote to a real full scan.
			t.paths = nil
			kind = api.SnapshotFull
			full = true
		} else {
			kind = api.SnapshotDelta
			full = false
		}
	}

	snapshotRoots := make([]api.SnapshotRoot, 0, len(roots))
	for _, r := range roots {
		snapshotRoots = append(snapshotRoots, api.SnapshotRoot{Name: r.Name, Path: r.Path})
	}

	snapshot, err := e.client.StartSnapshot(ctx, api.StartSnapshotRequest{
		Roots:     snapshotRoots,
		Kind:      kind,
		ParentID:  parentID,
		StartedAt: time.Now().UTC(),
		// The key id tells the server which key sealed this snapshot's data, so a
		// device holding a different key cannot silently mix unreadable blobs
		// into the same repository.
		KeyID: set.Encryption.KeyID,
	})
	if err != nil {
		return err
	}
	snapshotID := snapshot.SnapshotID
	if snapshot.Kind != "" {
		kind = snapshot.Kind
	}
	parentID = snapshot.ParentID
	if kind == api.SnapshotFull {
		full = true
		// Server promoted a delta request to full: a partial watcher upload would
		// leave an unrestorable tip, so force a complete tree walk.
		t.paths = nil
	}
	e.log.Info("snapshot started", "id", snapshotID, "kind", kind, "parent", parentID, "reason", t.reason)

	sender := &entrySender{engine: e, snapshotID: snapshotID}
	var stats runStats

	if len(t.paths) > 0 {
		err = e.backupChanges(ctx, set, t.paths, sender, &stats)
	} else {
		err = e.backupFullTree(ctx, set, roots, kind, sender, &stats)
	}
	fail := func(err error) error {
		// Drop staged state: the next run must re-read these files rather
		// than publish entries whose chunks may never have uploaded.
		e.staged = nil
		e.stagedEntries = nil
		e.up.DiscardPending()
		_ = e.client.CompleteSnapshot(ctx, snapshotID, api.CompleteSnapshotRequest{
			CompletedAt: time.Now().UTC(),
			Error:       err.Error(),
		})
		return err
	}
	if err != nil {
		return fail(err)
	}
	if err := sender.flush(ctx); err != nil {
		return fail(err)
	}

	// Record the parent BEFORE completing: if the process dies in between,
	// parentUsable rejects the incomplete snapshot next time and takes a
	// full one. The reverse order could leave a completed snapshot that the
	// index does not know is the parent, and the next delta (built from an
	// index that already reflects it) would silently omit its changes.
	next := 0
	if kind == api.SnapshotDelta {
		next = chainLength + 1
	}
	if err := e.idx.SetMeta(ctx, index.MetaLastSnapshotID, snapshotID); err != nil {
		return fail(err)
	}
	if err := e.idx.SetMeta(ctx, index.MetaChainLength, strconv.Itoa(next)); err != nil {
		return fail(err)
	}
	if err := e.idx.SetMeta(ctx, index.MetaLastSnapshotTime,
		strconv.FormatInt(time.Now().Unix(), 10)); err != nil {
		return fail(err)
	}

	e.setState(api.StateUploading, "finishing")
	if err := e.client.CompleteSnapshot(ctx, snapshotID, api.CompleteSnapshotRequest{
		CompletedAt:   time.Now().UTC(),
		FileCount:     stats.files,
		DirCount:      stats.dirs,
		TotalBytes:    stats.bytes,
		UploadedBytes: e.up.Stats().BytesUploaded.Load(),
		SkippedCount:  stats.skipped + stats.failedReads,
	}); err != nil {
		return err
	}

	e.event("info", fmt.Sprintf("Backup complete: %d files, %s uploaded, %s already stored.",
		stats.files, humanBytes(e.up.Stats().BytesUploaded.Load()),
		humanBytes(e.up.Stats().BytesDeduplicated.Load())), "", "")
	return nil
}

// runStats accumulates per-run counters.
type runStats struct {
	files int64
	dirs  int64
	bytes int64
	// skipped counts files left out by ignore rules; failedReads counts files
	// that could not be read at all. They are reported together, but tracked
	// separately so unreadable files are never silently folded into the
	// "skipped on purpose" number.
	skipped      int64
	failedReads  int64
	skippedBytes int64
	// failedPaths are files that exist but could not be read this pass.
	// Their previous backed-up version must be preserved, not deleted.
	failedPaths []string
}

// backupFullTree walks every root.
func (e *Engine) backupFullTree(ctx context.Context, set config.Settings, roots []config.Root, kind api.SnapshotKind,
	sender *entrySender, stats *runStats) error {

	generation, err := e.idx.NextGeneration(ctx)
	if err != nil {
		return err
	}
	if err := e.seedIndex(ctx, roots); err != nil {
		e.log.Warn("could not reuse the previous snapshot's file list", "error", err)
	}

	// One matcher per root: project and .openbackupignore state is keyed by
	// root-relative path, so sharing one matcher across roots would let one
	// root's rules leak into another root with the same relative layout.
	var result scanner.Result
	for _, root := range roots {
		scan := scanner.New(set)
		scan.Emit = func(item scanner.Item) error {
			return e.processItem(ctx, item, kind, generation, sender, stats)
		}
		r, err := scan.Walk(ctx, []config.Root{root})
		if err != nil {
			return err
		}
		result.Dirs += r.Dirs
		result.Skipped += r.Skipped
		result.SkippedBytes += r.SkippedBytes
		result.Samples = append(result.Samples, r.Samples...)
		result.Errors = append(result.Errors, r.Errors...)
		result.Inaccessible = append(result.Inaccessible, r.Inaccessible...)
		result.Projects = append(result.Projects, r.Projects...)
	}
	stats.dirs += result.Dirs
	stats.skipped = result.Skipped
	stats.skippedBytes = result.SkippedBytes

	for _, sample := range result.Samples[:min(len(result.Samples), 20)] {
		e.event("info", "Skipped "+sample.SnapPath, sample.SnapPath, sample.Reason)
	}
	for _, msg := range result.Errors[:min(len(result.Errors), 10)] {
		e.event("warn", "Could not read "+msg, "", "")
	}
	if len(result.Projects) > 0 {
		e.log.Info("developer projects detected", "count", len(result.Projects))
	}

	if err := e.flushPipeline(ctx, sender); err != nil {
		return err
	}

	// Protected prefixes: places this walk could not see. Anything indexed
	// under them is preserved, never treated as deleted — a disconnected
	// drive, a paused folder or an unreadable directory must not erase the
	// last good copy from the newest snapshot.
	protected := append([]string{}, result.Inaccessible...)
	protected = append(protected, stats.failedPaths...)
	for _, r := range set.Roots {
		if !r.Enabled {
			protected = append(protected, r.Path)
			continue
		}
		if st, err := os.Stat(r.Path); err != nil || !st.IsDir() {
			protected = append(protected, r.Path)
		}
	}
	// If walk errors overflowed their bounds, the protected list may be
	// incomplete; in that case record no deletions at all this pass.
	scanUntrustworthy := len(result.Errors) >= 50 || len(result.Inaccessible) >= 10000

	// Anything not seen during this walk has been deleted, unless protected.
	// Loop in batches so more than one batch of deletions is fully recorded
	// instead of leaving the snapshot claiming completeness without them.
	totalDeleted := 0
	for {
		stale, err := e.idx.Stale(ctx, generation, 20000)
		if err != nil {
			return err
		}
		if len(stale) == 0 {
			break
		}
		var touches []index.Change
		var deletedAbs []string
		for _, abs := range stale {
			if scanUntrustworthy || underAnyPath(abs, protected) {
				if err := e.preserveStale(ctx, set, kind, sender, stats, abs); err != nil {
					return err
				}
				touches = append(touches, index.Change{Path: abs, Generation: generation})
				continue
			}
			snapPath, ok := e.snapPathFor(roots, abs)
			if !ok {
				// The file belonged to a root that is no longer configured;
				// drop it from the index without recording a deletion,
				// because the data in older snapshots should stay intact.
				_ = e.idx.Delete(ctx, abs)
				continue
			}
			if err := sender.addDeletion(ctx, snapPath); err != nil {
				return err
			}
			totalDeleted++
			deletedAbs = append(deletedAbs, abs)
		}
		// Publish deletions before forgetting them locally.
		if err := sender.flush(ctx); err != nil {
			return err
		}
		for _, abs := range deletedAbs {
			if err := e.idx.Delete(ctx, abs); err != nil {
				return err
			}
		}
		if err := e.idx.Apply(ctx, touches); err != nil {
			return err
		}
		if len(stale) < 20000 {
			break
		}
	}
	if totalDeleted > 0 {
		e.log.Info("recorded deletions", "count", totalDeleted)
	}
	return nil
}

// preserveStale keeps a previously backed-up file that this walk could not
// see: it is touched so it is not deleted, and in a full snapshot its entry
// is carried forward so the newest snapshot still contains it.
func (e *Engine) preserveStale(ctx context.Context, set config.Settings, kind api.SnapshotKind,
	sender *entrySender, stats *runStats, abs string) error {
	state, ok := e.idx.Lookup(ctx, abs)
	if kind == api.SnapshotFull && ok && (len(state.Chunks) > 0 || state.Size == 0) {
		if snapPath, ok := e.snapPathFor(set.Roots, abs); ok {
			if err := sender.add(ctx, api.Entry{
				Path: snapPath, Type: api.EntryFile, Size: state.Size,
				ModTime: state.ModTime, Mode: state.Mode,
				Chunks: state.Chunks, Digest: state.Digest,
			}); err != nil {
				return err
			}
			stats.files++
			stats.bytes += state.Size
		}
	}
	return nil
}

// underAnyPath reports whether abs equals or sits under any of prefixes.
func underAnyPath(abs string, prefixes []string) bool {
	abs = filepath.Clean(abs)
	for _, prefix := range prefixes {
		prefix = filepath.Clean(prefix)
		if abs == prefix || strings.HasPrefix(abs, prefix+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

// backupChanges handles a watcher-driven incremental run.
func (e *Engine) backupChanges(ctx context.Context, set config.Settings, changes []watcher.Change,
	sender *entrySender, stats *runStats) error {

	generation, err := e.idx.Generation(ctx)
	if err != nil {
		return err
	}
	rules := e.getRules()

	for _, change := range changes {
		if err := ctx.Err(); err != nil {
			return err
		}
		snapPath, ok := scanner.SnapshotPath(change.Root, change.AbsPath)
		if !ok {
			continue
		}
		absRoot, _ := filepath.Abs(change.Root.Path)
		if d := rules.SystemPathOutside(change.AbsPath, absRoot); d.Skip {
			continue
		}

		// Stat first: a path reported removed may have been recreated since
		// (rename-replace saves do exactly this), and recording a deletion
		// for a file that exists now would erase it from the snapshot.
		info, statErr := os.Lstat(change.AbsPath)
		if statErr != nil && errors.Is(statErr, os.ErrNotExist) {
			indexed, listErr := e.idx.PathsUnder(ctx, change.AbsPath)
			if listErr != nil {
				return listErr
			}
			if len(indexed) == 0 {
				indexed = []string{change.AbsPath}
			}
			for _, abs := range indexed {
				childSnap, ok := scanner.SnapshotPath(change.Root, abs)
				if !ok {
					continue
				}
				if err := sender.addDeletion(ctx, childSnap); err != nil {
					return err
				}
			}
			// Flush deletions before forgetting them locally: a crash in
			// between would otherwise lose the deletion forever.
			if err := sender.flush(ctx); err != nil {
				return err
			}
			if err := e.idx.DeleteTree(ctx, change.AbsPath); err != nil {
				return err
			}
			continue
		}
		if statErr != nil {
			e.log.Warn("could not stat a changed file; skipping until the next pass",
				"path", change.AbsPath, "error", statErr)
			continue
		}

		rel := change.AbsPath
		if r, ok := relFrom(absRoot, change.AbsPath); ok {
			rel = r
		}

		if info.IsDir() {
			if rules.Match(rel, true).Skip {
				continue
			}
			// A directory that appeared (moved in, extracted, created while
			// the watcher was down) may contain files no event named. Scan
			// the subtree; unchanged files are cheap index hits.
			sub := scanner.New(set)
			sub.Emit = func(item scanner.Item) error {
				return e.processItem(ctx, item, api.SnapshotDelta, generation, sender, stats)
			}
			if _, err := sub.Walk(ctx, []config.Root{{Name: snapPath, Path: change.AbsPath, Enabled: true}}); err != nil {
				return err
			}
			// The directory entry itself.
			if err := e.processItem(ctx, scanner.Item{
				AbsPath: change.AbsPath, SnapPath: snapPath, Type: api.EntryDir,
				ModTime: info.ModTime().UTC(), Mode: uint32(info.Mode().Perm()),
			}, api.SnapshotDelta, generation, sender, stats); err != nil {
				return err
			}
			continue
		}

		isSymlink := info.Mode()&os.ModeSymlink != 0
		skip := false
		if isSymlink {
			skip = rules.Match(rel, false).Skip
		} else if info.Mode().IsRegular() {
			skip = rules.MatchFile(rel, info.Size()).Skip
		} else {
			continue
		}
		if skip {
			stats.skipped++
			// Newly excluded (rule added, file grew past the size limit):
			// remove it from the snapshot instead of leaving a stale copy
			// the user believes is excluded.
			if _, known := e.idx.Lookup(ctx, change.AbsPath); known {
				if err := sender.addDeletion(ctx, snapPath); err != nil {
					return err
				}
				if err := sender.flush(ctx); err != nil {
					return err
				}
				_ = e.idx.Delete(ctx, change.AbsPath)
			}
			continue
		}

		item := scanner.Item{
			AbsPath:  change.AbsPath,
			SnapPath: snapPath,
			Type:     api.EntryFile,
			Size:     info.Size(),
			ModTime:  info.ModTime().UTC(),
			Mode:     uint32(info.Mode().Perm()),
			Inode:    scanner.FileIdent(info),
		}
		if isSymlink {
			target, err := os.Readlink(change.AbsPath)
			if err != nil {
				continue
			}
			item.Type = api.EntrySymlink
			item.LinkTarget = target
			item.Size = 0
		}
		if err := e.processItem(ctx, item, api.SnapshotDelta, generation, sender, stats); err != nil {
			return err
		}
	}
	return e.flushPipeline(ctx, sender)
}

// processItem uploads a file if needed and queues its entry.
func (e *Engine) processItem(ctx context.Context, item scanner.Item, kind api.SnapshotKind,
	generation int64, sender *entrySender, stats *runStats) error {

	// Between files is the right place to pause: stopping mid-file would leave
	// the upload to be redone, and pausing per chunk would react too slowly.
	if err := e.gov.Pace(ctx); err != nil {
		return err
	}

	switch item.Type {
	case api.EntryDir:
		// Sent in deltas too, so a new or re-permissioned directory is
		// recorded when it happens, not at the next full snapshot.
		return sender.add(ctx, api.Entry{
			Path: item.SnapPath, Type: api.EntryDir, ModTime: item.ModTime, Mode: item.Mode,
		})

	case api.EntrySymlink:
		return sender.add(ctx, api.Entry{
			Path: item.SnapPath, Type: api.EntrySymlink, ModTime: item.ModTime,
			LinkTarget: item.LinkTarget,
		})
	}

	state, unchanged := e.idx.Unchanged(ctx, item.AbsPath, item.Size, item.ModTime, item.Inode)
	if unchanged && state.Mode != item.Mode {
		// chmod-only change: content is already stored, only metadata moves.
		e.staged = append(e.staged, index.Change{
			Put: true, Generation: generation,
			State: index.FileState{
				Path: item.AbsPath, Size: state.Size, ModTime: item.ModTime,
				Digest: state.Digest, Chunks: state.Chunks, Mode: item.Mode, Inode: item.Inode,
			},
		})
		e.stagedEntries = append(e.stagedEntries, api.Entry{
			Path: item.SnapPath, Type: api.EntryFile, Size: state.Size, ModTime: item.ModTime,
			Mode: item.Mode, Chunks: state.Chunks, Digest: state.Digest,
		})
		stats.files++
		stats.bytes += item.Size
		return e.maybeFlushStaged(ctx, sender)
	}
	if unchanged {
		e.staged = append(e.staged, index.Change{
			Path: item.AbsPath, Generation: generation, Inode: item.Inode,
			ModTime: item.ModTime, Mode: item.Mode,
		})
		stats.files++
		stats.bytes += item.Size
		if kind == api.SnapshotFull {
			e.stagedEntries = append(e.stagedEntries, api.Entry{
				Path: item.SnapPath, Type: api.EntryFile, Size: state.Size, ModTime: state.ModTime,
				Mode: state.Mode, Chunks: state.Chunks, Digest: state.Digest,
			})
		}
		return e.maybeFlushStaged(ctx, sender)
	}

	e.setCurrentPath(item.SnapPath)
	e.setState(api.StateUploading, "")

	result, err := e.up.UploadFileExpected(ctx, item.AbsPath, item.Size, item.Inode, item.ModTime)
	if err != nil {
		if api.IsAuthError(err) || api.IsQuotaError(err) || api.IsEncryptionRequired(err) || errors.Is(err, context.Canceled) {
			return err
		}
		// One unreadable file (locked by another process, permission denied)
		// must never abort a backup of a million files.
		e.log.Warn("skipping a file that could not be read", "path", item.AbsPath, "error", err)
		e.event("warn", "Could not read "+item.SnapPath, item.SnapPath, friendlyFileError(err))
		stats.failedReads++
		stats.failedPaths = append(stats.failedPaths, item.AbsPath)
		return nil
	}

	stats.files++
	stats.bytes += result.Size
	e.mu.Lock()
	e.progress.FilesDone++
	done := e.progress.FilesDone
	e.mu.Unlock()

	// Sample file activity for the Logs pages — every file would flood the feed.
	if done == 1 || done%15 == 0 {
		e.event("info", "Backing up "+item.SnapPath, item.SnapPath, "")
		e.flushEvents(ctx)
	}

	if err := e.stageUploaded(ctx, generation, item, *result, sender); err != nil {
		return err
	}
	return nil
}

// stageUploaded remembers a file only after its chunks are queued. The index
// row and the snapshot entry are written together in flushPipeline, which
// uploads the queue first.
func (e *Engine) stageUploaded(ctx context.Context, generation int64, item scanner.Item, result uploader.FileResult, sender *entrySender) error {
	e.staged = append(e.staged, index.Change{
		Put:        true,
		Generation: generation,
		State: index.FileState{
			Path: item.AbsPath, Size: result.Size, ModTime: item.ModTime,
			Digest: result.Digest, Chunks: result.Chunks, Mode: item.Mode, Inode: item.Inode,
		},
	})
	e.stagedEntries = append(e.stagedEntries, api.Entry{
		Path: item.SnapPath, Type: api.EntryFile, Size: result.Size, ModTime: item.ModTime,
		Mode: item.Mode, Chunks: result.Chunks, Digest: result.Digest,
	})
	return e.maybeFlushStaged(ctx, sender)
}

// stageBatch publishes file metadata before the whole tree is known. The
// uploaded chunks then have snapshot references, and the agent does not hold
// every file's entry until the walk finishes.
const stageBatch = 256

func (e *Engine) maybeFlushStaged(ctx context.Context, sender *entrySender) error {
	if len(e.staged) < stageBatch && len(e.stagedEntries) < stageBatch {
		return nil
	}
	return e.flushPipeline(ctx, sender)
}

// reclaim returns pipeline memory after a backup. It is safe to call when no
// upload is in progress.
func (e *Engine) reclaim() {
	if e.up != nil {
		e.up.ReleaseMemory()
	}
	debug.FreeOSMemory()
}

// flushPipeline uploads any chunks still held by the uploader, then commits
// the index and the snapshot entries that depend on those chunks.
func (e *Engine) flushPipeline(ctx context.Context, sender *entrySender) error {
	if err := e.up.Flush(ctx); err != nil {
		return err
	}
	// Publish the snapshot entries before the local index. A crash then makes
	// the next backup read the files again (the upload is deduplicated) instead
	// of trusting an index for files the snapshot never recorded.
	for _, ent := range e.stagedEntries {
		if err := sender.add(ctx, ent); err != nil {
			return err
		}
	}
	if err := e.idx.Apply(ctx, e.staged); err != nil {
		return err
	}
	e.staged = nil
	e.stagedEntries = nil
	return nil
}

// snapPathFor maps an absolute path back to its snapshot path.
func (e *Engine) snapPathFor(roots []config.Root, abs string) (string, bool) {
	for _, root := range roots {
		if p, ok := scanner.SnapshotPath(root, abs); ok {
			return p, true
		}
	}
	return "", false
}

// parentUsable reports whether id is a completed snapshot of this device.
func (e *Engine) parentUsable(ctx context.Context, id string) bool {
	snaps, err := e.client.ListSnapshots(ctx)
	if err != nil {
		// Cannot verify: chaining onto an unverified parent risks an
		// unrestorable delta, but refusing every backup while the server is
		// briefly unreachable is worse. The snapshot start will fail anyway
		// if the server is down.
		e.log.Warn("could not verify the parent snapshot", "error", err)
		return true
	}
	deviceID := e.config().DeviceID
	for _, snap := range snaps {
		if snap.ID == id {
			return snap.Status == api.SnapshotStatusComplete && snap.Error == "" &&
				(deviceID == "" || snap.DeviceID == "" || snap.DeviceID == deviceID)
		}
	}
	return false
}

// chainLength reads how many deltas have been chained since the last full
// snapshot. Long chains make restores slower and a single lost snapshot more
// damaging, so the engine periodically starts fresh.
func (e *Engine) chainLength(ctx context.Context) int {
	raw, err := e.idx.Meta(ctx, index.MetaChainLength)
	if err != nil {
		e.log.Warn("could not read the delta chain length; forcing a full snapshot", "error", err)
		return 1 << 30
	}
	if raw == "" {
		return 0
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 0 {
		e.log.Warn("could not parse the delta chain length; forcing a full snapshot", "value", raw)
		return 1 << 30
	}
	return n
}

// entrySender batches entry uploads.
type entrySender struct {
	engine     *Engine
	snapshotID string
	entries    []api.Entry
	deletions  []string
}

func (s *entrySender) add(ctx context.Context, entry api.Entry) error {
	s.entries = append(s.entries, entry)
	if len(s.entries) >= entryBatchSize {
		return s.flush(ctx)
	}
	return nil
}

func (s *entrySender) addDeletion(ctx context.Context, path string) error {
	s.deletions = append(s.deletions, path)
	if len(s.deletions) >= entryBatchSize {
		return s.flush(ctx)
	}
	return nil
}

func (s *entrySender) flush(ctx context.Context) error {
	if len(s.entries) == 0 && len(s.deletions) == 0 {
		return nil
	}
	err := s.engine.client.AddEntries(ctx, s.snapshotID, api.AddEntriesRequest{
		Entries: s.entries,
		Deleted: s.deletions,
	})
	if err != nil {
		return err
	}
	s.entries = s.entries[:0]
	s.deletions = s.deletions[:0]
	return nil
}

// heartbeatLoop reports status and collects commands.
// While uploading/scanning it reports more often so the dashboard Logs page
// can show the current file without waiting a full minute.
func (e *Engine) heartbeatLoop(ctx context.Context) {
	for {
		interval := e.settings().Schedule.HeartbeatInterval
		if interval <= 0 {
			interval = time.Minute
		}
		st := e.Status()
		if st.State == api.StateUploading || st.State == api.StateScanning {
			if interval > 15*time.Second {
				interval = 15 * time.Second
			}
		}
		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
			if err := e.heartbeat(ctx); err != nil && ctx.Err() == nil {
				e.log.Debug("heartbeat failed", "error", err)
			}
		}
	}
}

// heartbeat sends status and applies whatever the server asks for.
func (e *Engine) heartbeat(ctx context.Context) error {
	status := e.Status()
	idxStats, _ := e.idx.Stats(ctx)
	machine := e.gov.Evaluate(ctx)

	state, reason := status.State, status.Message
	if status.Paused {
		state = api.StatePaused
		reason = status.PauseReason
	}

	resp, err := e.client.Heartbeat(ctx, api.HeartbeatRequest{
		State:       state,
		StateReason: reason,
		// The dashboard shows these as "protected on this device", which is the
		// number a user checks to confirm the agent is doing its job.
		QueuedFiles:   idxStats.Files,
		QueuedBytes:   idxStats.Bytes,
		UploadedBytes: e.up.Stats().BytesUploaded.Load(),
		CPUPercent:    machine.CPUPercent,
		MemoryBytes:   currentMemoryBytes(),
		AgentVersion:  version.Version,
		BatteryPct:    machine.Battery.Percent,
		OnMetered:     machine.Metered,
		LastError:     status.LastError,
		CurrentPath:   livePath(state, status.CurrentPath),
		FilesDone:     liveCount(state, status.FilesDone),
		FilesTotal:    liveCount(state, status.FilesTotal),
	})
	if err != nil {
		return err
	}

	// Reaching the server again means transient network failures are over.
	// Clear them and immediately report so /devices, home, and the desktop app
	// drop the stale error without waiting for the next interval. The failure
	// already remains in the activity log.
	if e.clearRecoveredErrors() {
		cleared := e.Status()
		clearedState, clearedReason := cleared.State, cleared.Message
		if cleared.Paused {
			clearedState = api.StatePaused
			clearedReason = cleared.PauseReason
		}
		if _, reportErr := e.client.Heartbeat(ctx, api.HeartbeatRequest{
			State:         clearedState,
			StateReason:   clearedReason,
			QueuedFiles:   idxStats.Files,
			QueuedBytes:   idxStats.Bytes,
			UploadedBytes: e.up.Stats().BytesUploaded.Load(),
			CPUPercent:    machine.CPUPercent,
			MemoryBytes:   currentMemoryBytes(),
			AgentVersion:  version.Version,
			BatteryPct:    machine.Battery.Percent,
			OnMetered:     machine.Metered,
			LastError:     cleared.LastError,
			CurrentPath:   livePath(clearedState, cleared.CurrentPath),
			FilesDone:     liveCount(clearedState, cleared.FilesDone),
			FilesTotal:    liveCount(clearedState, cleared.FilesTotal),
		}); reportErr != nil {
			e.log.Debug("could not report recovered status", "error", reportErr)
		}
	}

	e.policyMu.Lock()
	e.policy = resp.Policy
	e.policyMu.Unlock()
	e.applyPolicy(resp.Policy)

	for _, cmd := range resp.Commands {
		e.handleCommand(ctx, cmd)
	}
	e.flushEvents(ctx)
	return nil
}

// clearRecoveredErrors drops sticky UI errors that a successful heartbeat
// proves are no longer true (DNS/dial/timeouts, and "unauthorised" once the
// token works again). Quota errors stay until the user frees space.
// It returns true when something changed and the server should be told.
func (e *Engine) clearRecoveredErrors() bool {
	e.mu.Lock()
	defer e.mu.Unlock()

	changed := false
	if e.progress.LastError != "" && api.IsConnectivityError(e.progress.LastError) {
		e.progress.LastError = ""
		changed = true
	}

	if e.state == api.StateError {
		msg := e.progress.Message
		switch {
		case api.IsConnectivityError(msg):
			e.state = api.StateIdle
			e.progress.Message = ""
			// Message and LastError are usually the same string; clear both so
			// health cannot stay red from a leftover LastError.
			e.progress.LastError = ""
			changed = true
		case strings.Contains(msg, "no longer authorised"):
			// Heartbeat authenticated, so the device is enrolled again.
			e.state = api.StateIdle
			e.progress.Message = ""
			changed = true
		}
	}
	return changed
}

func livePath(state api.AgentState, path string) string {
	if state == api.StateUploading || state == api.StateScanning {
		return path
	}
	return ""
}

func liveCount(state api.AgentState, n int64) int64 {
	if state == api.StateUploading || state == api.StateScanning {
		return n
	}
	return 0
}

// applyPolicy takes the server's limits, which is how a user changes settings in
// the dashboard without touching each device.
//
// The bandwidth cap is applied in memory only: the local configuration stays the
// user's own, so a policy change never silently rewrites what they set on the
// machine.
func (e *Engine) applyPolicy(policy api.Policy) {
	set := e.settings()
	changed := false
	// Only a positive server cap overrides the local limit. Zero means "no
	// policy" and must not wipe a throttle the user set on this machine.
	if policy.MaxUploadBytesPerSec > 0 && policy.MaxUploadBytesPerSec != set.Limits.UploadBytesPerSec {
		set.Limits.UploadBytesPerSec = policy.MaxUploadBytesPerSec
		e.bucket.SetRate(policy.MaxUploadBytesPerSec)
		e.gov.SetLimits(set.Limits)
		e.policyCapApplied = true
		changed = true
	} else if policy.MaxUploadBytesPerSec == 0 && e.policyCapApplied {
		// The administrator removed the cap: restore the local limit instead
		// of keeping the policy value until restart.
		e.policyCapApplied = false
		local := e.config().Settings().Limits.UploadBytesPerSec
		set.Limits.UploadBytesPerSec = local
		e.bucket.SetRate(local)
		e.gov.SetLimits(set.Limits)
		changed = true
	}
	// Chunk sizes must match across devices or deduplication degrades, so the
	// server's values outrank whatever this build defaults to.
	if p := policyChunkConfig(policy); p != nil {
		e.up.SetChunkConfig(*p)
	}
	if s := policy.HeartbeatSeconds; s > 0 {
		if d := time.Duration(s) * time.Second; d != set.Schedule.HeartbeatInterval {
			set.Schedule.HeartbeatInterval = d
			changed = true
		}
	}
	if changed {
		e.setSettings(set)
	}
	if policy.RequireEncryption && !set.Encryption.Enabled {
		e.event("error", "This server requires end-to-end encryption, but this device has it turned off. "+
			"Run 'openbackup encrypt' to enable it.", "", "")
	}
}

// policyChunkConfig converts the server's chunking parameters into a chunker
// configuration. It returns nil when the policy does not carry a complete,
// sane set (older servers, or a value of zero meaning "no opinion").
func policyChunkConfig(p api.Policy) *chunk.Config {
	if p.ChunkMinSize <= 0 || p.ChunkAvgSize <= 0 || p.ChunkMaxSize <= 0 {
		return nil
	}
	def := chunk.DefaultConfig()
	cfg := def
	cfg.Min = p.ChunkMinSize
	cfg.Avg = p.ChunkAvgSize
	cfg.Max = p.ChunkMaxSize
	if err := cfg.Normalize(); err != nil {
		return nil
	}
	return &cfg
}

// encryptionRequired reports whether the account policy forbids plaintext uploads.
func (e *Engine) encryptionRequired() bool {
	e.policyMu.RLock()
	defer e.policyMu.RUnlock()
	return e.policy.RequireEncryption
}

// handleCommand executes a server command.
func (e *Engine) handleCommand(ctx context.Context, cmd api.Command) {
	e.log.Info("command received", "kind", cmd.Kind)
	switch cmd.Kind {
	case api.CommandBackupNow:
		e.BackupNow("requested from the dashboard")
	case api.CommandPause:
		e.Pause(0)
	case api.CommandResume:
		e.Resume()
	case api.CommandRescan:
		// Forget the local cache so everything is re-read and re-verified.
		// Never reset under a running backup: its staged generations would
		// be wiped mid-flight.
		if !e.backupMu.TryLock() {
			e.log.Warn("rescan requested during a backup; it will run after")
			go func() {
				e.backupMu.Lock()
				_ = e.idx.Reset(context.Background())
				e.backupMu.Unlock()
				e.BackupNow("full rescan requested")
			}()
			return
		}
		if err := e.idx.Reset(ctx); err != nil {
			e.backupMu.Unlock()
			e.log.Error("reset index", "error", err)
			return
		}
		e.backupMu.Unlock()
		e.BackupNow("full rescan requested")
	case api.CommandReloadConf:
		if err := e.Reload(ctx); err != nil {
			e.log.Error("reload configuration", "error", err)
		}
	case api.CommandForget:
		// The device was removed in the dashboard. Wipe the credentials and
		// pause immediately: the in-memory client still holds the old token.
		e.log.Warn("this device was removed from the account; clearing local credentials")
		e.gov.Pause()
		if err := e.config().Update(func(c *config.Config) error {
			c.DeviceToken = ""
			c.DeviceID = ""
			return nil
		}); err != nil {
			e.log.Error("clear credentials", "error", err)
		}
	default:
		e.log.Warn("ignoring an unknown command", "kind", cmd.Kind)
	}
}

// setState records the agent state.
func (e *Engine) setState(state api.AgentState, message string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.state = state
	e.progress.Message = message
}

func (e *Engine) setCurrentPath(path string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.progress.CurrentPath = path
}

func (e *Engine) resetProgress() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.progress.FilesDone = 0
	e.progress.BytesUploaded = 0
	e.progress.BytesSkipped = 0
	e.progress.StartedAt = time.Now()
	// A new attempt is underway; do not keep painting the previous failure on
	// the dashboard while this run is in progress.
	e.progress.LastError = ""
	e.up.ResetStats()
}

// onProgress receives uploader progress.
func (e *Engine) onProgress(p uploader.Progress) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.progress.BytesUploaded = e.up.Stats().BytesUploaded.Load()
	e.progress.BytesSkipped = e.up.Stats().BytesDeduplicated.Load()
}

// event queues an activity log entry for the dashboard.
func (e *Engine) event(level, message, path, reason string) {
	e.events.add(api.Event{
		At: time.Now().UTC(), Level: level, Message: message, Path: path, Reason: reason,
	})
}

// RecentEvents returns the newest local activity lines (for the desktop Logs page).
func (e *Engine) RecentEvents(limit int) []api.Event {
	return e.events.recent(limit)
}

// flushEvents sends buffered events. Failures are tolerated: the activity log is
// useful, but losing a line of it must never fail a backup.
func (e *Engine) flushEvents(ctx context.Context) {
	batch := e.events.take()
	if len(batch) == 0 {
		return
	}
	if err := e.client.SendEvents(ctx, batch); err != nil {
		e.log.Debug("send events", "error", err)
	}
}

// eventBuffer collects events between heartbeats and keeps a recent ring for the UI.
type eventBuffer struct {
	mu     sync.Mutex
	events []api.Event
	ring   []api.Event
}

func newEventBuffer() *eventBuffer { return &eventBuffer{} }

func (b *eventBuffer) add(event api.Event) {
	b.mu.Lock()
	defer b.mu.Unlock()
	// Collapse consecutive duplicates: a detached drive with live watching
	// would otherwise re-emit the same "folder not available" warning on every
	// backup pass and drown out everything else in the feed.
	if n := len(b.events); n > 0 && sameEvent(b.events[n-1], event) {
		return
	}
	// Bound the buffer: an agent that cannot reach the server must not grow its
	// memory forever.
	if len(b.events) >= 500 {
		b.events = b.events[1:]
	}
	b.events = append(b.events, event)
	b.ring = append(b.ring, event)
	if len(b.ring) > 200 {
		b.ring = b.ring[len(b.ring)-200:]
	}
}

func sameEvent(a, b api.Event) bool {
	return a.Level == b.Level && a.Message == b.Message && a.Path == b.Path && a.Reason == b.Reason
}

func (b *eventBuffer) take() []api.Event {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.events) == 0 {
		return nil
	}
	out := b.events
	b.events = nil
	return out
}

func (b *eventBuffer) recent(limit int) []api.Event {
	b.mu.Lock()
	defer b.mu.Unlock()
	if limit <= 0 || limit > len(b.ring) {
		limit = len(b.ring)
	}
	if limit == 0 {
		return nil
	}
	// Newest first for the Logs UI.
	src := b.ring[len(b.ring)-limit:]
	out := make([]api.Event, len(src))
	for i := range src {
		out[i] = src[len(src)-1-i]
	}
	return out
}

// relFrom returns the path of abs relative to root using forward slashes.
func relFrom(root, abs string) (string, bool) {
	rel, err := filepath.Rel(root, abs)
	if err != nil {
		return "", false
	}
	if rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", false
	}
	return filepath.ToSlash(rel), true
}

// friendlyFileError turns an OS error into something a non-technical user can
// act on.
func friendlyFileError(err error) string {
	switch {
	case errors.Is(err, os.ErrPermission):
		return "permission denied"
	case errors.Is(err, os.ErrNotExist):
		return "the file was deleted while it was being backed up"
	default:
		return err.Error()
	}
}

// currentMemoryBytes reports the agent's own resident heap, so a user can verify
// the "under 100 MB" claim from the dashboard instead of taking it on trust.
func currentMemoryBytes() int64 {
	var stats runtime.MemStats
	runtime.ReadMemStats(&stats)
	return int64(stats.Sys - stats.HeapReleased)
}

// humanBytes formats a byte count for log lines and the activity feed.
func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	value := float64(n)
	units := []string{"KiB", "MiB", "GiB", "TiB", "PiB"}
	for _, suffix := range units {
		value /= unit
		if value < unit {
			return fmt.Sprintf("%.1f %s", value, suffix)
		}
	}
	return fmt.Sprintf("%.1f EiB", value/unit)
}
