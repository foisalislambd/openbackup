package httpapi

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/foisalislambd/openbackup/internal/api"
	"github.com/foisalislambd/openbackup/internal/codec"
	"github.com/foisalislambd/openbackup/internal/hash"
	"github.com/foisalislambd/openbackup/internal/idgen"
	"github.com/foisalislambd/openbackup/internal/server/auth"
	"github.com/foisalislambd/openbackup/internal/server/store"
)

// maxDigestsPerRequest bounds a missing-chunks query so one agent cannot pin a
// CPU with a million digests.
const maxDigestsPerRequest = 4096

// maxEntriesPerRequest bounds a snapshot entry batch.
const maxEntriesPerRequest = 2000

// handleEnroll exchanges a join code for device credentials.
func (s *Server) handleEnroll(w http.ResponseWriter, r *http.Request) {
	var req api.EnrollRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	code := idgen.NormalizeJoinCode(req.JoinToken)
	if code == "" {
		writeError(w, http.StatusBadRequest, "", "join code is required")
		return
	}
	// Validate everything that can be validated before the single-use code
	// is consumed: a malformed request must not burn a valid code.
	if len(req.JoinToken) > 128 || len(req.DeviceName) > 256 || len(req.Hostname) > 256 ||
		len(req.Platform) > 32 || len(req.OSVersion) > 128 || len(req.AgentVersion) > 128 ||
		len(req.KeyID) > 128 {
		writeError(w, http.StatusBadRequest, "", "enrolment field too large")
		return
	}
	if strings.ContainsAny(req.DeviceName+req.Hostname, "\x00\r\n") {
		writeError(w, http.StatusBadRequest, "", "device name contains invalid characters")
		return
	}
	// Enrolment guesses are rate limited per source address: join codes are
	// short enough to be worth guessing otherwise.
	if !s.loginLimiter.Allow("enroll:" + s.clientIP(r)) {
		w.Header().Set("Retry-After", "900")
		writeError(w, http.StatusTooManyRequests, api.CodeRateLimited, "too many enrolment attempts, try again later")
		return
	}
	token, err := idgen.Secret(32)
	if err != nil {
		writeStoreError(w, err)
		return
	}

	deviceID := idgen.NewPrefixed("dev")
	userID, err := s.db.ConsumeJoinToken(r.Context(), auth.HashToken(code), deviceID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusUnauthorized, api.CodeInvalidToken, "join code is invalid, already used, or expired")
			return
		}
		writeStoreError(w, err)
		return
	}

	escrow, err := s.db.Escrow(r.Context(), userID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		writeStoreError(w, err)
		return
	}
	// If the account already has an encryption key, a device arriving with a
	// different one would write blobs the other devices cannot read. Refuse now
	// rather than discovering it at restore time.
	// NOTE: the code is already consumed at this point, because the store has
	// no "peek at a join token" operation. A refused enrolment therefore
	// needs a fresh code; see the audit report.
	if escrow != nil && req.KeyID != "" && escrow.KeyID != req.KeyID {
		writeError(w, http.StatusConflict, api.CodeKeyMismatch,
			"this account already uses a different encryption key; enter the account passphrase to reuse it")
		return
	}

	// Resolve the policy before creating the device: a failure after
	// CreateDevice would leave a device whose token was never delivered.
	policy, err := s.policyFor(r, userID)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	name := strings.TrimSpace(req.DeviceName)
	if name == "" {
		name = strings.TrimSpace(req.Hostname)
	}
	if name == "" {
		name = "Unnamed device"
	}
	device, err := s.db.CreateDevice(r.Context(), store.Device{
		ID:           deviceID,
		UserID:       userID,
		Name:         name,
		Hostname:     req.Hostname,
		Platform:     req.Platform,
		OSVersion:    req.OSVersion,
		AgentVersion: req.AgentVersion,
		KeyID:        req.KeyID,
	}, auth.HashToken(token))
	if err != nil {
		writeStoreError(w, err)
		return
	}
	s.loginLimiter.Reset("enroll:" + s.clientIP(r))

	s.log.Info("device enrolled", "device", device.ID, "user", userID, "platform", req.Platform, "name", name)
	writeJSON(w, http.StatusOK, api.EnrollResponse{
		DeviceID:    device.ID,
		DeviceToken: token,
		UserID:      userID,
		Policy:      policy,
		KeyEscrow:   escrow,
	})
}

// policyFor builds the policy an agent must honour: chunking parameters that
// must match across the fleet for deduplication to work, plus the account
// settings the owner controls from the dashboard.
func (s *Server) policyFor(r *http.Request, userID string) (api.Policy, error) {
	policy := api.DefaultPolicy()
	policy.RetentionDays = s.cfg.RetentionDays
	policy.QuotaBytes = s.cfg.QuotaBytes
	user, err := s.db.UserByID(r.Context(), userID)
	if err != nil {
		return policy, err
	}
	return applyUserPolicy(policy, user.Policy), nil
}

// applyUserPolicy overlays an account's choices on the server defaults. Config
// values act as the floor: an environment variable can set a quota for a fresh
// install, and the dashboard can then narrow it per account.
func applyUserPolicy(policy api.Policy, user store.UserPolicy) api.Policy {
	policy.RetentionDays = user.RetentionDays
	if user.QuotaBytes > 0 {
		policy.QuotaBytes = user.QuotaBytes
	}
	if user.MaxUploadBytesPerSec > 0 {
		policy.MaxUploadBytesPerSec = user.MaxUploadBytesPerSec
	}
	if user.RequireEncryption {
		policy.RequireEncryption = true
	}
	return policy
}

func (s *Server) handleDeviceSelf(w http.ResponseWriter, r *http.Request, device *store.Device) {
	policy, err := s.policyFor(r, device.UserID)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	parent, err := s.db.LatestSnapshotID(r.Context(), device.ID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"device_id":       device.ID,
		"name":            device.Name,
		"policy":          policy,
		"latest_snapshot": parent,
		"server_time":     time.Now().UTC(),
	})
}

func (s *Server) handleHeartbeat(w http.ResponseWriter, r *http.Request, device *store.Device) {
	var req api.HeartbeatRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	// A successful heartbeat means the device can reach us. Sticky DNS/dial
	// errors from an older agent build would otherwise keep the dashboard red
	// even while uploads succeed again.
	sanitizeHeartbeat(&req)
	if err := s.db.TouchDevice(r.Context(), device.ID, req); err != nil {
		writeStoreError(w, err)
		return
	}
	policy, err := s.policyFor(r, device.UserID)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, api.HeartbeatResponse{
		Policy:     policy,
		Commands:   s.takeCommands(device.ID),
		ServerTime: time.Now().UTC(),
	})
}

// sanitizeHeartbeat clamps heartbeat fields to sane ranges before they are
// stored and shown in the dashboard, and drops stale network errors once the
// agent is talking to us again. Quota and other permanent failures are left
// alone. Unknown future states are truncated, not rejected, so an older
// server keeps working with a newer agent.
func sanitizeHeartbeat(req *api.HeartbeatRequest) {
	if len(req.State) > 32 {
		req.State = req.State[:32]
	}
	if len(req.AgentVersion) > 128 {
		req.AgentVersion = req.AgentVersion[:128]
	}
	if len(req.OSVersion) > 128 {
		req.OSVersion = req.OSVersion[:128]
	}
	if req.BatteryPct < 0 {
		req.BatteryPct = 0
	}
	if req.BatteryPct > 100 {
		req.BatteryPct = 100
	}
	if req.CPUPercent < 0 {
		req.CPUPercent = 0
	}
	if req.CPUPercent > 10000 {
		req.CPUPercent = 10000
	}
	for _, field := range []*int64{&req.QueuedFiles, &req.QueuedBytes, &req.UploadedBytes,
		&req.MemoryBytes, &req.FilesDone, &req.FilesTotal} {
		if *field < 0 {
			*field = 0
		}
	}
	if api.IsConnectivityError(req.LastError) {
		req.LastError = ""
	}
	if req.State == api.StateError && api.IsConnectivityError(req.StateReason) {
		req.State = api.StateIdle
		req.StateReason = ""
	}
}

// queueCommand adds a pending instruction for a device.
func (s *Server) queueCommand(deviceID string, cmd api.Command) {
	s.commandsMu.Lock()
	defer s.commandsMu.Unlock()
	queue := s.commands[deviceID]
	// Cap the queue: a device that is offline for a week should not receive
	// fifty stale "backup now" orders when it returns.
	if len(queue) >= 8 {
		queue = queue[len(queue)-7:]
	}
	s.commands[deviceID] = append(queue, cmd)
}

// clearCommands drops pending commands for a device that no longer exists,
// so the in-memory queue map cannot grow by one entry per removed device.
func (s *Server) clearCommands(deviceID string) {
	s.commandsMu.Lock()
	delete(s.commands, deviceID)
	s.commandsMu.Unlock()
}

// takeCommands drains the queue for a device.
func (s *Server) takeCommands(deviceID string) []api.Command {
	s.commandsMu.Lock()
	defer s.commandsMu.Unlock()
	queue := s.commands[deviceID]
	if len(queue) == 0 {
		return nil
	}
	delete(s.commands, deviceID)
	return queue
}

func (s *Server) handleMissingChunks(w http.ResponseWriter, r *http.Request, device *store.Device) {
	var req api.MissingChunksRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	if len(req.Digests) > maxDigestsPerRequest {
		writeError(w, http.StatusRequestEntityTooLarge, "",
			"too many digests in one request; send at most "+strconv.Itoa(maxDigestsPerRequest))
		return
	}
	for _, d := range req.Digests {
		if err := hash.Validate(d); err != nil {
			writeError(w, http.StatusBadRequest, "", "malformed digest")
			return
		}
	}
	missing, err := s.db.MissingChunks(r.Context(), device.UserID, req.Digests)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, api.MissingChunksResponse{Missing: missing})
}

func (s *Server) handlePutChunk(w http.ResponseWriter, r *http.Request, device *store.Device) {
	digest := r.PathValue("digest")
	if err := hash.Validate(digest); err != nil {
		writeError(w, http.StatusBadRequest, "", "malformed digest")
		return
	}
	if _, exists := s.blobs.Has(r.Context(), digest); exists {
		// Idempotent: the agent may be retrying after a timeout that actually
		// succeeded, or another device may have uploaded the same content.
		// The blob being present is not a free pass, though: registering it
		// to this account is new accounting, so the quota applies, and an
		// account that requires encryption must not acquire a plaintext
		// blob just because another account uploaded it first.
		if err := s.checkQuota(r, device.UserID); err != nil {
			writeQuota(w, err)
			return
		}
		plainLen := int64(-1)
		encrypted := false
		if s.requiresEncryption(r, device) {
			blob, err := s.blobs.Get(r.Context(), digest)
			if err != nil {
				writeStoreError(w, err)
				return
			}
			encrypted = codec.IsEncrypted(blob)
			if !encrypted {
				writeError(w, http.StatusBadRequest, api.CodeEncryptionRequired,
					"this account only accepts end-to-end encrypted backups")
				return
			}
			if claimed, err := codec.DeclaredPlainLen(blob); err == nil {
				plainLen = int64(claimed)
			}
		}
		if err := s.registerChunk(r, device.UserID, digest, encrypted, plainLen); err != nil {
			writeStoreError(w, err)
			return
		}
		w.WriteHeader(http.StatusOK)
		return
	}

	if err := s.checkQuota(r, device.UserID); err != nil {
		writeQuota(w, err)
		return
	}

	release, held, err := s.admitUpload(r, s.cfg.MaxChunkBytes)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "", "server is busy")
		return
	}
	defer func() { release() }()

	blob, cleanup, err := readUpload(r.Body, r.ContentLength, s.cfg.MaxChunkBytes)
	defer cleanup()
	if err != nil {
		writeUploadReadError(w, err)
		return
	}
	if len(blob) == 0 {
		writeError(w, http.StatusBadRequest, "", "empty chunk")
		return
	}

	// Charge the blob header's plaintext claim before Decode. Decode allocates
	// from that claim, and a small compressed body must not pass admission
	// just because the caller under-reports X-OpenBackup-Plain-Length.
	claimed, err := codec.DeclaredPlainLen(blob)
	if err != nil {
		writeError(w, http.StatusBadRequest, "", "chunk header is not a valid blob")
		return
	}
	plainCharge := int64(claimed)
	if hint, hintErr := strconv.ParseInt(r.Header.Get(api.HeaderChunkPlainLen), 10, 64); hintErr == nil && hint > plainCharge {
		plainCharge = hint
	}
	release, held, err = s.widenAdmission(r.Context(), release, held, int64(len(blob)), plainCharge)
	if err != nil {
		writeUploadAdmission(w, err)
		return
	}

	plainLen := plainCharge
	// Verify content addressing whenever possible. For unencrypted blobs the
	// server can decode and re-hash, which catches a broken agent or a corrupt
	// proxy before the data is committed. Encrypted blobs carry their own AEAD
	// tag and are verified by the client on restore, since the server has no key.
	if !codec.IsEncrypted(blob) {
		plain, err := s.codec.Decode(blob)
		if err != nil {
			writeError(w, http.StatusBadRequest, "", "chunk could not be decoded")
			return
		}
		if !store.VerifyDigest(digest, plain) {
			writeError(w, http.StatusBadRequest, "", "chunk content does not match its digest")
			return
		}
		plainLen = int64(len(plain))
		if int64(len(plain)) > plainCharge {
			release, held, err = s.widenAdmission(r.Context(), release, held, int64(len(blob)), int64(len(plain)))
			if err != nil {
				writeUploadAdmission(w, err)
				return
			}
		}
		if s.requiresEncryption(r, device) {
			writeError(w, http.StatusBadRequest, api.CodeEncryptionRequired,
				"this account only accepts end-to-end encrypted backups")
			return
		}
	}

	written, err := s.blobs.Put(r.Context(), digest, blob)
	if err != nil {
		s.log.Error("store blob", "digest", digest, "error", err)
		writeStoreError(w, err)
		return
	}
	if err := s.registerChunk(r, device.UserID, digest, codec.IsEncrypted(blob), plainLen); err != nil {
		writeStoreError(w, err)
		return
	}
	// Add the new bytes to the cached usage rather than re-running the aggregate
	// query, which would otherwise execute once per uploaded chunk. Without this
	// the quota would only be noticed after the cache expired, by which point an
	// agent could have written far past the limit.
	s.addUsage(device.UserID, written)
	w.WriteHeader(http.StatusCreated)
}

// handlePutChunkBatch stores many small chunks from one request. Each blob is
// verified the same way as a single upload; the difference is that the filesystem
// pack and the chunk rows are committed together.
func (s *Server) handlePutChunkBatch(w http.ResponseWriter, r *http.Request, device *store.Device) {
	limit := s.cfg.MaxChunkBytes
	if limit <= 0 {
		limit = 16 << 20
	}
	// A batch is several chunks, so the body cap is the upload budget rather
	// than the single-chunk cap. withBodyLimit still applies its own ceiling.
	bodyLimit := s.uploadBudgetWeight()
	if bodyLimit < limit {
		bodyLimit = limit
	}
	if err := s.checkQuota(r, device.UserID); err != nil {
		writeQuota(w, err)
		return
	}
	release, held, err := s.admitUpload(r, bodyLimit)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "", "server is busy")
		return
	}
	defer func() { release() }()

	body, cleanup, err := readUpload(r.Body, r.ContentLength, bodyLimit)
	defer cleanup()
	if err != nil {
		writeUploadReadError(w, err)
		return
	}
	if len(body) == 0 {
		writeError(w, http.StatusBadRequest, "", "could not read request body")
		return
	}
	blobs, err := api.ReadChunkBatch(bytes.NewReader(body), int(limit))
	if err != nil {
		writeError(w, http.StatusBadRequest, "", "malformed chunk batch")
		return
	}
	if len(blobs) == 0 {
		writeError(w, http.StatusBadRequest, "", "empty chunk batch")
		return
	}
	var plainSum int64
	for _, blob := range blobs {
		claimed, err := codec.DeclaredPlainLen(blob.Blob)
		if err != nil {
			writeError(w, http.StatusBadRequest, "", "chunk header is not a valid blob")
			return
		}
		n := int64(claimed)
		if int64(blob.PlainLen) > n {
			n = int64(blob.PlainLen)
		}
		if n < 0 || plainSum > math.MaxInt64-n {
			writeUploadAdmission(w, errUploadTooLarge)
			return
		}
		plainSum += n
	}
	// Charge the header's plaintext claim before decoding. A batch field that
	// under-reports the size must not let several agents expand small bodies
	// into concurrent decoded chunks.
	release, held, err = s.widenAdmission(r.Context(), release, held, int64(len(body)), plainSum)
	if err != nil {
		writeUploadAdmission(w, err)
		return
	}

	parts := make([]store.BlobPart, 0, len(blobs))
	rows := make([]store.ChunkRegistration, 0, len(blobs))
	seen := make(map[string]struct{}, len(blobs))
	for _, blob := range blobs {
		if len(blob.Blob) == 0 {
			writeError(w, http.StatusBadRequest, "", "empty chunk")
			return
		}
		if _, dup := seen[blob.Digest]; dup {
			// A repeated digest in one batch is stored and registered
			// once; counting it twice would inflate the usage cache.
			continue
		}
		seen[blob.Digest] = struct{}{}
		claimed, _ := codec.DeclaredPlainLen(blob.Blob)
		plainLen := int64(claimed)
		if !codec.IsEncrypted(blob.Blob) {
			plain, err := s.codec.Decode(blob.Blob)
			if err != nil {
				writeError(w, http.StatusBadRequest, "", "chunk could not be decoded")
				return
			}
			if !store.VerifyDigest(blob.Digest, plain) {
				writeError(w, http.StatusBadRequest, "", "chunk content does not match its digest")
				return
			}
			plainLen = int64(len(plain))
			if s.requiresEncryption(r, device) {
				writeError(w, http.StatusBadRequest, api.CodeEncryptionRequired,
					"this account only accepts end-to-end encrypted backups")
				return
			}
		}
		parts = append(parts, store.BlobPart{Digest: blob.Digest, Data: blob.Blob})
		if plainLen <= 0 {
			plainLen = int64(len(blob.Blob))
		}
		rows = append(rows, store.ChunkRegistration{
			Digest:     blob.Digest,
			PlainBytes: plainLen,
			Encrypted:  codec.IsEncrypted(blob.Blob),
		})
	}

	written, err := s.putMany(r, parts)
	if err != nil {
		s.log.Error("store blob batch", "error", err)
		writeStoreError(w, err)
		return
	}
	var total int64
	for i, n := range written {
		rows[i].StoredBytes = n
		if n == 0 {
			if size, ok := s.blobs.Has(r.Context(), rows[i].Digest); ok {
				rows[i].StoredBytes = size
			}
		}
		total += n
	}
	if err := s.db.RegisterChunks(r.Context(), device.UserID, rows); err != nil {
		writeStoreError(w, err)
		return
	}
	s.addUsage(device.UserID, total)
	w.WriteHeader(http.StatusCreated)
}

func writeUploadAdmission(w http.ResponseWriter, err error) {
	if errors.Is(err, errUploadTooLarge) {
		writeError(w, http.StatusRequestEntityTooLarge, "", "upload exceeds the server's in-flight memory budget")
		return
	}
	writeError(w, http.StatusServiceUnavailable, "", "server is busy")
}

func writeQuota(w http.ResponseWriter, err error) {
	if errors.Is(err, store.ErrDiskFull) {
		writeError(w, http.StatusInsufficientStorage, "", "not enough free disk space")
		return
	}
	writeError(w, http.StatusInsufficientStorage, api.CodeQuotaExceeded, err.Error())
}

// auditSnapshotBlobs reads every blob a snapshot references. A completed
// snapshot must not point at a missing file or, for an unencrypted blob, at
// bytes that do not hash to the digest. Encrypted blobs are checked for
// presence; the server has no key, and the agent checks the AEAD tag on restore.
func (s *Server) auditSnapshotBlobs(ctx context.Context, snapshotID string) (string, error) {
	var problem string
	err := s.db.IterateSnapshotChunks(ctx, snapshotID, func(digest string) error {
		blob, err := s.blobs.Get(ctx, digest)
		if errors.Is(err, store.ErrBlobNotFound) {
			problem = "snapshot references missing blob " + digest
			return store.ErrStopIteration
		}
		if err != nil {
			return err
		}
		if codec.IsEncrypted(blob) {
			return nil
		}
		plain, err := s.codec.Decode(blob)
		if err != nil || !store.VerifyDigest(digest, plain) {
			problem = "snapshot references corrupt blob " + digest
			return store.ErrStopIteration
		}
		return nil
	})
	return problem, err
}

func (s *Server) putMany(r *http.Request, parts []store.BlobPart) ([]int64, error) {
	if packer, ok := s.blobs.(interface {
		PutMany(context.Context, []store.BlobPart) ([]int64, error)
	}); ok {
		return packer.PutMany(r.Context(), parts)
	}
	out := make([]int64, len(parts))
	for i, part := range parts {
		n, err := s.blobs.Put(r.Context(), part.Digest, part.Data)
		if err != nil {
			return nil, err
		}
		out[i] = n
	}
	return out, nil
}

// requiresEncryption reports whether this device's account refuses plaintext.
// A database error errs on the side of accepting the upload: losing a backup
// because a query failed would be the worse outcome, and the setting is about
// the account's own privacy rather than the server's safety.
func (s *Server) requiresEncryption(r *http.Request, device *store.Device) bool {
	if s.cfg.RequireEncryption {
		return true
	}
	user, err := s.db.UserByID(r.Context(), device.UserID)
	if err != nil {
		return false
	}
	return user.Policy.RequireEncryption
}

// registerChunk records chunk metadata. plainLen is the server's own
// measurement (decoded length, or the blob header's claim for encrypted
// blobs), never the caller's header hint: a lying hint used to be stored
// verbatim and skewed every usage figure derived from it. A negative
// plainLen means "unknown" and falls back to the stored size.
func (s *Server) registerChunk(r *http.Request, userID, digest string, encrypted bool, plainLen int64) error {
	stored, _ := s.blobs.Has(r.Context(), digest)
	if plainLen < 0 {
		plainLen = stored
	}
	return s.db.RegisterChunk(r.Context(), userID, digest, stored, plainLen, encrypted)
}

// writeUploadReadError distinguishes an oversized upload (413, do not retry
// as-is) from a truncated or unreadable body (400).
func writeUploadReadError(w http.ResponseWriter, err error) {
	if errors.Is(err, errBodyTooLarge) {
		writeError(w, http.StatusRequestEntityTooLarge, "", "chunk exceeds the maximum upload size")
		return
	}
	var maxErr *http.MaxBytesError
	if errors.As(err, &maxErr) {
		writeError(w, http.StatusRequestEntityTooLarge, "", "chunk exceeds the maximum upload size")
		return
	}
	writeError(w, http.StatusBadRequest, "", "could not read request body")
}

func (s *Server) handleGetChunk(w http.ResponseWriter, r *http.Request, device *store.Device) {
	digest := r.PathValue("digest")
	if err := hash.Validate(digest); err != nil {
		writeError(w, http.StatusBadRequest, "", "malformed digest")
		return
	}
	// The blob store is shared across accounts for deduplication, so serving a
	// digest to anyone with a valid token would leak other tenants' data. Only
	// serve chunks this account uploaded or that its snapshots reference.
	known, err := s.db.AccountChunkKnown(r.Context(), device.UserID, digest)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	if !known {
		writeError(w, http.StatusNotFound, api.CodeNotFound, "chunk not found")
		return
	}
	f, size, err := s.blobs.Open(r.Context(), digest)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	defer f.Close()
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
	// Content-addressed data is immutable, so it can be cached forever.
	w.Header().Set("Cache-Control", "private, max-age=31536000, immutable")
	if _, err := io.Copy(w, f); err != nil {
		// The response is already streaming, so the only useful action is to log
		// it; the agent will notice the short read and retry.
		s.log.Debug("stream chunk to agent", "digest", digest, "error", err)
	}
}

func (s *Server) handleStartSnapshot(w http.ResponseWriter, r *http.Request, device *store.Device) {
	var req api.StartSnapshotRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	if device.KeyID != "" && req.KeyID != "" && device.KeyID != req.KeyID {
		writeError(w, http.StatusConflict, api.CodeKeyMismatch, "encryption key does not match the enrolled key")
		return
	}
	if req.Kind != "" && req.Kind != api.SnapshotFull && req.Kind != api.SnapshotDelta {
		writeError(w, http.StatusBadRequest, "", "unknown snapshot kind")
		return
	}
	if len(req.Roots) > 64 || len(req.KeyID) > 128 || len(req.ParentID) > 128 {
		writeError(w, http.StatusBadRequest, "", "snapshot request field too large")
		return
	}
	for _, root := range req.Roots {
		if len(root.Name) > 128 || len(root.Path) > 4096 {
			writeError(w, http.StatusBadRequest, "", "snapshot root too large")
			return
		}
	}
	// StartedAt drives retention and ordering. A device clock set years
	// ahead would make its snapshots immortal; one set years back would
	// expire them on arrival. Clamp implausible values to server time.
	if now := time.Now().UTC(); !req.StartedAt.IsZero() &&
		(req.StartedAt.After(now.Add(24*time.Hour)) || req.StartedAt.Before(now.AddDate(-10, 0, 0))) {
		req.StartedAt = now
	}
	id, kind, parentID, err := s.db.StartSnapshot(r.Context(), device.UserID, device.ID, req)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, api.StartSnapshotResponse{
		SnapshotID: id,
		Kind:       kind,
		ParentID:   parentID,
	})
}

// maxDeletedPerRequest bounds a delta's deletion list, like entries.
const maxDeletedPerRequest = 2000

// maxChunksPerEntry bounds one file's chunk list. At the 256 KiB minimum
// chunk size this still allows a 16 GiB file, double the agent's default
// per-file cap.
const maxChunksPerEntry = 65536

func (s *Server) handleAddEntries(w http.ResponseWriter, r *http.Request, device *store.Device) {
	snapshotID := r.PathValue("id")
	if err := s.assertSnapshotOwner(r, device, snapshotID); err != nil {
		writeStoreError(w, err)
		return
	}
	var req api.AddEntriesRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	if len(req.Entries) > maxEntriesPerRequest {
		writeError(w, http.StatusRequestEntityTooLarge, "",
			"too many entries in one batch; send at most "+strconv.Itoa(maxEntriesPerRequest))
		return
	}
	if len(req.Deleted) > maxDeletedPerRequest {
		writeError(w, http.StatusRequestEntityTooLarge, "",
			"too many deletions in one batch; send at most "+strconv.Itoa(maxDeletedPerRequest))
		return
	}
	for _, p := range req.Deleted {
		if len(p) > 4096 {
			writeError(w, http.StatusBadRequest, "", "deleted path too long")
			return
		}
	}
	for _, e := range req.Entries {
		switch e.Type {
		case api.EntryFile, api.EntryDir, api.EntrySymlink:
		default:
			writeError(w, http.StatusBadRequest, "", "unknown entry type")
			return
		}
		if len(e.Path) > 4096 || len(e.LinkTarget) > 4096 {
			writeError(w, http.StatusBadRequest, "", "entry path too long")
			return
		}
		if e.Size < 0 {
			writeError(w, http.StatusBadRequest, "", "entry size must not be negative")
			return
		}
		if e.Digest != "" {
			if err := hash.Validate(e.Digest); err != nil {
				writeError(w, http.StatusBadRequest, "", "entry has a malformed file digest")
				return
			}
		}
		if len(e.Chunks) > maxChunksPerEntry {
			writeError(w, http.StatusRequestEntityTooLarge, "", "entry has too many chunks")
			return
		}
		for _, d := range e.Chunks {
			if err := hash.Validate(d); err != nil {
				writeError(w, http.StatusBadRequest, "", "entry has a malformed chunk digest")
				return
			}
		}
	}
	if err := s.db.AddEntries(r.Context(), snapshotID, req.Entries, req.Deleted); err != nil {
		writeStoreError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleCompleteSnapshot(w http.ResponseWriter, r *http.Request, device *store.Device) {
	snapshotID := r.PathValue("id")
	if err := s.assertSnapshotOwner(r, device, snapshotID); err != nil {
		writeStoreError(w, err)
		return
	}
	var req api.CompleteSnapshotRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	for _, field := range []*int64{&req.FileCount, &req.DirCount, &req.TotalBytes,
		&req.UploadedBytes, &req.SkippedCount} {
		if *field < 0 {
			*field = 0
		}
	}
	if len(req.Error) > 1024 {
		req.Error = req.Error[:1024]
	}
	if now := time.Now().UTC(); !req.CompletedAt.IsZero() &&
		(req.CompletedAt.After(now.Add(24*time.Hour)) || req.CompletedAt.Before(now.AddDate(-10, 0, 0))) {
		req.CompletedAt = now
	}
	if req.Error == "" {
		// The audit reads and decodes every referenced blob. Bound how many
		// run at once so a fleet finishing together cannot pin unbounded
		// memory; waiting respects the agent's connection.
		if s.auditSem != nil {
			select {
			case s.auditSem <- struct{}{}:
				defer func() { <-s.auditSem }()
			case <-r.Context().Done():
				return
			}
		}
		problem, err := s.auditSnapshotBlobs(r.Context(), snapshotID)
		if err != nil {
			writeStoreError(w, err)
			return
		}
		if problem != "" {
			req.Error = problem
		}
	}
	if err := s.db.CompleteSnapshot(r.Context(), snapshotID, req); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusConflict, "", "snapshot is not open")
			return
		}
		if req.Error != "" {
			// A failed completion is a real answer, not a server fault: the
			// snapshot was recorded as failed and the agent should report
			// why to the user. The store's message is not reflected; the
			// reason the agent itself supplied (or the audit found) is.
			writeError(w, http.StatusUnprocessableEntity, "", "snapshot marked failed: "+req.Error)
			return
		}
		writeStoreError(w, err)
		return
	}
	s.invalidateUsage(device.UserID)
	writeJSON(w, http.StatusOK, map[string]string{"snapshot_id": snapshotID, "status": api.SnapshotStatusComplete})
}

func (s *Server) handleAgentListSnapshots(w http.ResponseWriter, r *http.Request, device *store.Device) {
	snapshots, err := s.db.ListSnapshots(r.Context(), device.UserID, device.ID, 50)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"snapshots": snapshots})
}

// handleAgentTree serves snapshot entries so the agent can restore.
func (s *Server) handleAgentTree(w http.ResponseWriter, r *http.Request, device *store.Device) {
	snapshotID := r.PathValue("id")
	// Restores may read any snapshot on the account, not just this device's:
	// that is the point of restoring a dead laptop onto a new one.
	if _, err := s.db.SnapshotByID(r.Context(), device.UserID, snapshotID); err != nil {
		writeStoreError(w, err)
		return
	}
	if len(r.URL.Query().Get("prefix")) > 4096 || len(r.URL.Query().Get("cursor")) > 4096 {
		writeError(w, http.StatusBadRequest, "", "prefix or cursor too long")
		return
	}
	entries, next, err := s.db.Tree(r.Context(), snapshotID, treeQuery(r))
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"entries": entries, "next_cursor": next})
}

// handleAgentFileVersions lists distinct versions of a path on this device.
func (s *Server) handleAgentFileVersions(w http.ResponseWriter, r *http.Request, device *store.Device) {
	path := strings.TrimSpace(r.URL.Query().Get("path"))
	if path == "" {
		writeError(w, http.StatusBadRequest, "", "path is required")
		return
	}
	if len(path) > 4096 {
		writeError(w, http.StatusBadRequest, "", "path too long")
		return
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	versions, err := s.db.FileVersions(r.Context(), device.UserID, path, device.ID, limit)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"path": path, "versions": versions})
}

func (s *Server) handlePutEscrow(w http.ResponseWriter, r *http.Request, device *store.Device) {
	var req api.Escrow
	if !decodeJSONBody(w, r, &req) {
		return
	}
	if req.KeyID == "" || len(req.WrappedKey) == 0 || len(req.Salt) == 0 {
		writeError(w, http.StatusBadRequest, "", "key_id, wrapped_key and salt are required")
		return
	}
	// A wrapped key and its salt are a few hundred bytes. Anything vastly
	// larger is not key material, just database filler.
	if len(req.KeyID) > 128 || len(req.WrappedKey) > 8192 || len(req.Salt) > 1024 {
		writeError(w, http.StatusBadRequest, "", "key escrow field too large")
		return
	}
	existing, err := s.db.Escrow(r.Context(), device.UserID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		writeStoreError(w, err)
		return
	}
	// Overwriting an existing escrow with a different key would orphan every
	// blob already stored under the old one.
	if existing != nil && existing.KeyID != req.KeyID {
		writeError(w, http.StatusConflict, api.CodeKeyMismatch,
			"this account already has a different encryption key stored")
		return
	}
	if err := s.db.PutEscrow(r.Context(), device.UserID, req); err != nil {
		writeStoreError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleGetEscrow(w http.ResponseWriter, r *http.Request, device *store.Device) {
	escrow, err := s.db.Escrow(r.Context(), device.UserID)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, escrow)
}

func (s *Server) handleAgentEvents(w http.ResponseWriter, r *http.Request, device *store.Device) {
	var req api.EventsRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	if len(req.Events) > 500 {
		// Refuse rather than silently drop the tail: the agent believes
		// these events were recorded.
		writeError(w, http.StatusRequestEntityTooLarge, "", "too many events in one batch; send at most 500")
		return
	}
	now := time.Now().UTC()
	for i := range req.Events {
		e := &req.Events[i]
		if len(e.Level) > 16 {
			e.Level = e.Level[:16]
		}
		if len(e.Message) > 1024 {
			e.Message = e.Message[:1024]
		}
		if len(e.Path) > 1024 {
			e.Path = e.Path[:1024]
		}
		if len(e.Reason) > 256 {
			e.Reason = e.Reason[:256]
		}
		if e.At.After(now.Add(24 * time.Hour)) {
			e.At = now
		}
	}
	if err := s.db.AddEvents(r.Context(), device.UserID, device.ID, req.Events); err != nil {
		writeStoreError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// assertSnapshotOwner checks that a snapshot belongs to the calling device.
func (s *Server) assertSnapshotOwner(r *http.Request, device *store.Device, snapshotID string) error {
	snap, err := s.db.SnapshotByID(r.Context(), device.UserID, snapshotID)
	if err != nil {
		return err
	}
	if snap.DeviceID != device.ID {
		return store.ErrNotFound
	}
	return nil
}

// checkQuota enforces the account storage limit, with a short cache so a backup
// of ten thousand chunks does not run ten thousand aggregate queries.
// minFreeDisk refuses uploads when the volume is this close to full. The
// check is racy with other writers; the store still cleans up a failed write.
const minFreeDisk int64 = 8 << 20

func (s *Server) checkQuota(r *http.Request, userID string) error {
	if free := s.blobs.FreeBytes(); free >= 0 && free < minFreeDisk {
		return store.ErrDiskFull
	}
	user, err := s.db.UserByID(r.Context(), userID)
	if err != nil {
		return err
	}
	quota := user.Policy.QuotaBytes
	if quota == 0 {
		quota = s.cfg.QuotaBytes
	}
	if quota <= 0 {
		return nil
	}

	s.usageMu.Lock()
	cached, ok := s.usageCache[userID]
	s.usageMu.Unlock()
	used := cached.bytes
	if !ok || time.Now().After(cached.expiresAt) {
		used, err = s.db.AccountStoredBytes(r.Context(), userID)
		if err != nil {
			return err
		}
		// Another goroutine may have refreshed the entry or accounted new
		// uploads while we were reading from the database; prefer its fresher
		// number over clobbering it with our stale snapshot.
		now := time.Now()
		s.usageMu.Lock()
		if cur, ok := s.usageCache[userID]; ok && now.Before(cur.expiresAt) {
			used = cur.bytes
		} else {
			s.usageCache[userID] = cachedUsage{bytes: used, expiresAt: now.Add(usageCacheTTL)}
		}
		s.usageMu.Unlock()
	}
	if used >= quota {
		return errors.New("storage quota reached; delete old snapshots or raise the quota")
	}
	return nil
}

// addUsage accounts newly stored bytes against the cached total.
func (s *Server) addUsage(userID string, n int64) {
	if n <= 0 {
		return
	}
	s.usageMu.Lock()
	defer s.usageMu.Unlock()
	if cached, ok := s.usageCache[userID]; ok {
		cached.bytes += n
		s.usageCache[userID] = cached
	}
}

func (s *Server) invalidateUsage(userID string) {
	s.usageMu.Lock()
	delete(s.usageCache, userID)
	s.usageMu.Unlock()
}
