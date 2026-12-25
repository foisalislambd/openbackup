package maintenance

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/foisalislambd/openbackup/internal/codec"
	"github.com/foisalislambd/openbackup/internal/server/store"
)

// VerifySample reads up to limit blobs and checks that each one matches its
// record. Unencrypted blobs are decoded and hashed. Encrypted blobs are only
// checked for presence, size and a sealed header: the server does not have the
// key, and the agent verifies the digest on restore.
func (r *Runner) VerifySample(ctx context.Context, limit int) (store.IntegrityRun, error) {
	started := time.Now().UTC()
	chunks, err := r.db.SampleChunks(ctx, limit)
	if err != nil {
		return store.IntegrityRun{}, err
	}
	dec, err := codec.New(codec.Options{})
	if err != nil {
		return store.IntegrityRun{}, err
	}
	defer dec.Close()

	run := store.IntegrityRun{StartedAt: started}
	var failedDigests []string
	var notes []string
	for _, chunk := range chunks {
		if ctx.Err() != nil {
			return run, ctx.Err()
		}
		outcome, detail := r.checkChunk(ctx, dec, chunk)
		run.Checked++
		// Record every outcome so sampling rotates, but only definitive
		// corruption counts as a failure: a transient storage error (S3
		// timeout, busy disk) must not raise an integrity alarm.
		if err := r.db.RecordChunkCheck(ctx, chunk.Digest, outcome != checkFailed, detail); err != nil {
			return run, err
		}
		if outcome != checkFailed {
			if outcome == checkTransient {
				r.log.Warn("integrity check could not read blob", "digest", chunk.Digest, "detail", detail)
			}
			continue
		}
		run.Failed++
		if len(failedDigests) < 32 {
			failedDigests = append(failedDigests, chunk.Digest)
		}
		if len(notes) < 5 {
			short := chunk.Digest
			if len(short) > 8 {
				short = short[:8]
			}
			notes = append(notes, short+": "+detail)
		}
		r.log.Error("integrity check failed", "digest", chunk.Digest, "detail", detail)
	}
	run.FinishedAt = time.Now().UTC()
	if len(notes) > 0 {
		run.Detail = strings.Join(notes, "; ")
	}
	if run.Checked == 0 {
		return run, nil
	}
	if err := r.db.SaveIntegrityRun(ctx, run); err != nil {
		return run, err
	}
	if run.Failed > 0 {
		users, err := r.db.UsersOwningDigests(ctx, failedDigests)
		if err != nil {
			return run, err
		}
		msg := fmt.Sprintf("Stored data failed an integrity check (%d of %d blocks)", run.Failed, run.Checked)
		for _, userID := range users {
			if err := r.db.RaiseIntegrityAlert(ctx, userID, msg); err != nil {
				r.log.Warn("integrity alert", "user", userID, "error", err)
			}
		}
	}
	return run, nil
}

type checkOutcome int

const (
	checkOK checkOutcome = iota
	// checkFailed is definitive: the blob is missing or its bytes are wrong.
	checkFailed
	// checkTransient means the blob could not be read right now; nothing is
	// known about its integrity.
	checkTransient
)

func (r *Runner) checkChunk(ctx context.Context, dec *codec.Codec, chunk store.ChunkSample) (checkOutcome, string) {
	blob, err := r.blobs.Get(ctx, chunk.Digest)
	if err != nil {
		if errors.Is(err, store.ErrBlobNotFound) {
			return checkFailed, "blob missing"
		}
		if errors.Is(err, store.ErrBlobCorrupt) {
			return checkFailed, err.Error()
		}
		return checkTransient, err.Error()
	}
	if chunk.StoredBytes > 0 && int64(len(blob)) != chunk.StoredBytes {
		return checkFailed, "stored size does not match the index"
	}
	sealed := codec.IsEncrypted(blob)
	if sealed != chunk.Encrypted {
		return checkFailed, "encryption flag does not match the blob"
	}
	if sealed {
		// Presence, size and header only: without the key the server cannot
		// verify the AEAD tag. The agent verifies on restore.
		return checkOK, ""
	}
	plain, err := dec.Decode(blob)
	if err != nil {
		return checkFailed, "could not decode blob"
	}
	if !store.VerifyDigest(chunk.Digest, plain) {
		return checkFailed, "content does not match its digest"
	}
	return checkOK, ""
}

func (r *Runner) reconcileAlerts(ctx context.Context) error {
	rows, err := r.db.SQL().QueryContext(ctx, `SELECT id FROM users`)
	if err != nil {
		return err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	// Close before querying again: the database has a single connection, and
	// an open cursor would block the nested queries.
	rows.Close()
	for _, id := range ids {
		if err := r.db.ReconcileDeviceAlerts(ctx, id); err != nil {
			return err
		}
	}
	return nil
}
