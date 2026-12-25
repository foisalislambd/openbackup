package store

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/foisalislambd/openbackup/internal/hash"
)

// Pack files group many small content-addressed blobs into one durable file.
//
// A pack is self-describing so a crash between the file rename and the index
// rename is repaired on the next start by scanning the frames. The blob bytes
// inside a frame are the existing codec format, unchanged, which is why an
// older repository of one-file-per-blob still restores and why encryption is
// unaffected.
//
//	magic "OBPK" | version u8 | reserved 3 bytes
//	repeated:
//	    digest 32 bytes
//	    uvarint payload length
//	    payload
//	    crc32 of the frame   (version 2 only)
//	footer "OBPF" | uint32 count | uint32 crc   (version 2 only)
//
// Version 1 packs, written by the first cut of this format, are still read.
// A short trailing frame is ignored. The ".idx" file records offsets so a
// read does not scan the pack; it is not the record of which blobs are alive.
// That record is packs/deleted, an append-only list of (digest, pack id,
// crc32). Scoping each tombstone to the pack it was deleted from matters:
// the same digest can legitimately be uploaded again later into a new pack,
// and an unscoped tombstone would silently delete that live copy on the
// next restart. Version 1 logs (digest only) are read as wildcards for
// backward compatibility and spent once applied at startup.
// A missing or torn index is rebuilt from the pack, and a digest in the
// deletion log is not resurrected. Deleting a member writes the tombstone,
// then rewrites the surviving frames into a new pack.

const (
	packMagic     = "OBPK"
	packVersion   = 1
	packVersionV2 = 2
	packFooter    = "OBPF"
	idxMagic      = "OIDX"
	idxVersion    = 1
	deletionMagic = "OBTD"

	// looseBlobThreshold is the size at which a blob stays a file of its own.
	// Below this, directory entries and per-blob fsyncs dominate the cost.
	looseBlobThreshold = 512 << 10
	// maxPackFrame refuses a length that cannot be a real chunk. It also
	// stops a corrupt index from allocating an absurd buffer.
	maxPackFrame = 16 << 20
)

var errNotPacked = errors.New("store: blob is not in a pack")

// BlobPart is one blob in a PutMany batch.
type BlobPart struct {
	Digest string
	Data   []byte
}

type packLoc struct {
	id     string
	offset int64
	length int64
}

type packInfo struct {
	records []packRecord
}

type packRecord struct {
	digest string
	offset int64
	length int64
}

// PutMany stores many blobs, packing the small ones into a single fsynced
// file. The returned slice is aligned with parts; an entry is 0 when that
// digest was already stored.
func (b *FSBlobs) PutMany(_ context.Context, parts []BlobPart) ([]int64, error) {
	written := make([]int64, len(parts))
	small := make([]int, 0, len(parts))
	for i, part := range parts {
		if err := hash.Validate(part.Digest); err != nil {
			return nil, err
		}
		if len(part.Data) >= looseBlobThreshold {
			n, err := b.putLoose(part.Digest, part.Data)
			if err != nil {
				return nil, err
			}
			written[i] = n
			continue
		}
		small = append(small, i)
	}
	if len(small) == 0 {
		return written, nil
	}
	if err := b.sealSmall(parts, small, written); err != nil {
		return nil, err
	}
	return written, nil
}

func (b *FSBlobs) sealSmall(parts []BlobPart, indexes []int, written []int64) error {
	b.packMu.Lock()
	defer b.packMu.Unlock()

	fresh := make([]BlobPart, 0, len(indexes))
	freshIdx := make([]int, 0, len(indexes))
	seen := make(map[string]struct{}, len(indexes))
	for _, i := range indexes {
		part := parts[i]
		if _, dup := seen[part.Digest]; dup {
			continue // same digest twice in one batch: store (and count) it once
		}
		seen[part.Digest] = struct{}{}
		if _, ok := b.packed[part.Digest]; ok {
			continue
		}
		if _, err := os.Stat(b.path(part.Digest)); err == nil {
			continue
		}
		fresh = append(fresh, part)
		freshIdx = append(freshIdx, i)
	}
	if len(fresh) == 0 {
		return nil
	}
	raw, recs, err := buildPack(fresh)
	if err != nil {
		return err
	}
	id, err := newPackID()
	if err != nil {
		return err
	}
	dir := filepath.Join(b.root, "packs", id[:2])
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}
	if err := syncDir(filepath.Join(b.root, "packs")); err != nil {
		return err
	}
	tmpDir := filepath.Join(b.root, "tmp")
	packPath := filepath.Join(dir, id)
	// The format marker must be durable before the first v2 pack appears.
	if err := notePackFormat(b.root); err != nil {
		return err
	}
	if err := fault("pack-publish"); err != nil {
		return err
	}
	if err := writeDurable(tmpDir, packPath, raw); err != nil {
		return err
	}
	idxBytes, err := encodeIdx(recs)
	if err != nil {
		_ = os.Remove(packPath)
		return err
	}
	if err := fault("idx-publish"); err != nil {
		// The pack bytes are durable. Leaving them in place is the crash
		// between the pack rename and the index rename; the next open scans.
		return err
	}
	if err := writeDurable(tmpDir, packPath+".idx", idxBytes); err != nil {
		_ = os.Remove(packPath)
		return err
	}
	if err := syncDir(dir); err != nil {
		return err
	}
	b.packs[id] = &packInfo{records: recs}
	for _, rec := range recs {
		b.packed[rec.digest] = packLoc{id: id, offset: rec.offset, length: rec.length}
	}
	for _, i := range freshIdx {
		written[i] = int64(len(parts[i].Data))
	}
	return nil
}

func newPackID() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw[:]), nil
}

// Fault, when set, fails a named stage of a pack write. Production leaves it
// nil. Tests use it to simulate a crash or a full disk before the matching
// durable publish. The store must not update its in-memory index, and a later
// open must not resurrect a deletion that was already made durable.
//
// Stages: "pack-publish", "idx-publish", "tombstone-publish", "after-tombstone",
// "compact-publish".
var Fault func(stage string) error

func fault(stage string) error {
	// A real process kill, used by the crash tests. Production leaves both
	// variables unset. This is not a power-loss test: the kernel can still
	// hold bytes that a power cut would drop, and the kill happens at the
	// named stage rather than at a random instruction.
	crashWait(stage)
	if Fault == nil {
		return nil
	}
	return Fault(stage)
}

func writeDurable(tmpDir, final string, data []byte) error {
	tmp, err := os.CreateTemp(tmpDir, "pack-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, final); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return nil
}

func syncDir(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	err = f.Sync()
	_ = f.Close()
	// Windows rejects FlushFileBuffers on a directory opened for read
	// (ERROR_ACCESS_DENIED or ERROR_INVALID_FUNCTION). The file itself was
	// already synced before rename. There is no stronger directory flush
	// available, so this is not a failed fsync of file bytes.
	if err != nil && dirSyncUnsupported(err) {
		return nil
	}
	return err
}

func dirSyncUnsupported(err error) bool {
	if runtime.GOOS != "windows" {
		return false
	}
	var errno syscall.Errno
	if !errors.As(err, &errno) {
		return false
	}
	return errno == 5 || errno == 1
}

func encodeIdx(recs []packRecord) ([]byte, error) {
	var buf bytes.Buffer
	buf.WriteString(idxMagic)
	buf.WriteByte(idxVersion)
	for _, rec := range recs {
		raw, err := hex.DecodeString(rec.digest)
		if err != nil || len(raw) != hash.Size {
			return nil, hash.ErrInvalidDigest
		}
		buf.Write(raw)
		var tmp [8]byte
		binary.LittleEndian.PutUint64(tmp[:], uint64(rec.offset))
		buf.Write(tmp[:])
		binary.LittleEndian.PutUint64(tmp[:], uint64(rec.length))
		buf.Write(tmp[:])
	}
	return buf.Bytes(), nil
}

func (b *FSBlobs) packHas(digest string) (int64, bool) {
	b.packMu.Lock()
	defer b.packMu.Unlock()
	loc, ok := b.packed[digest]
	if !ok {
		return 0, false
	}
	return loc.length, true
}

func (b *FSBlobs) packGet(digest string) ([]byte, bool, error) {
	b.packMu.Lock()
	loc, ok := b.packed[digest]
	b.packMu.Unlock()
	if !ok {
		return nil, false, nil
	}
	f, err := os.Open(b.packPath(loc.id))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, true, ErrBlobNotFound
		}
		return nil, true, err
	}
	defer f.Close()
	buf, err := readBounded(f, loc.offset, loc.length)
	if err != nil {
		return nil, true, err
	}
	return buf, true, nil
}

func (b *FSBlobs) packOpen(digest string) (io.ReadCloser, int64, bool, error) {
	b.packMu.Lock()
	loc, ok := b.packed[digest]
	b.packMu.Unlock()
	if !ok {
		return nil, 0, false, nil
	}
	f, err := os.Open(b.packPath(loc.id))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, 0, true, ErrBlobNotFound
		}
		return nil, 0, true, err
	}
	return &sectionCloser{SectionReader: io.NewSectionReader(f, loc.offset, loc.length), f: f}, loc.length, true, nil
}

type sectionCloser struct {
	*io.SectionReader
	f *os.File
}

func (s *sectionCloser) Close() error { return s.f.Close() }

func (b *FSBlobs) packDelete(digest string) error {
	b.packMu.Lock()
	defer b.packMu.Unlock()
	if _, ok := b.packed[digest]; !ok {
		return errNotPacked
	}
	return b.deletePackedLocked([]string{digest})
}

// DeleteMany removes many blobs, compacting each affected pack once instead
// of once per deleted member. Garbage collection deleting a whole pack's
// worth of chunks one at a time would rewrite the pack for every chunk.
func (b *FSBlobs) DeleteMany(_ context.Context, digests []string) error {
	for _, digest := range digests {
		if err := hash.Validate(digest); err != nil {
			return err
		}
	}
	b.packMu.Lock()
	var packed []string
	for _, digest := range digests {
		if _, ok := b.packed[digest]; ok {
			packed = append(packed, digest)
		}
	}
	var err error
	if len(packed) > 0 {
		err = b.deletePackedLocked(packed)
	}
	b.packMu.Unlock()
	if err != nil {
		return err
	}
	// Loose copies too (see Delete). Stripes are taken one at a time and
	// never while holding packMu, matching putLoose's lock order.
	for _, digest := range digests {
		lock := b.looseLock(digest)
		lock.Lock()
		rmErr := os.Remove(b.path(digest))
		lock.Unlock()
		if rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			return rmErr
		}
	}
	return nil
}

// deletePackedLocked deletes digests that are present in packs. Callers hold
// packMu. Tombstones for the whole batch are made durable first, then each
// pack is compacted once.
func (b *FSBlobs) deletePackedLocked(digests []string) error {
	byPack := make(map[string][]string)
	var tombstones []tombstone
	for _, digest := range digests {
		loc, ok := b.packed[digest]
		if !ok {
			continue
		}
		byPack[loc.id] = append(byPack[loc.id], digest)
		tombstones = append(tombstones, tombstone{digest: digest, packID: loc.id})
	}
	if len(tombstones) == 0 {
		return errNotPacked
	}
	// The deletion log is the record that survives a missing index. It is
	// written before the packs change so a crash cannot resurrect a blob.
	if err := b.appendDeletions(tombstones); err != nil {
		return err
	}
	for packID, gone := range byPack {
		goneSet := make(map[string]struct{}, len(gone))
		for _, d := range gone {
			goneSet[d] = struct{}{}
		}
		info := b.packs[packID]
		if info == nil {
			for _, d := range gone {
				delete(b.packed, d)
			}
			continue
		}
		live := make([]packRecord, 0, len(info.records))
		for _, rec := range info.records {
			if _, dead := goneSet[rec.digest]; !dead {
				live = append(live, rec)
			}
		}
		oldPath := b.packPath(packID)
		if len(live) == 0 {
			if err := removePackFiles(oldPath); err != nil {
				return err
			}
			_ = syncDir(filepath.Dir(oldPath))
			delete(b.packs, packID)
			for _, d := range gone {
				delete(b.packed, d)
			}
			continue
		}
		payloads, err := readRecordPayloads(oldPath, live)
		if err != nil {
			return err
		}
		if err := b.installCompacted(packID, payloads); err != nil {
			return err
		}
	}
	return nil
}

// installCompacted replaces pack id with a pack that contains only payloads.
// The in-memory map changes after the new file is durable. Callers hold packMu.
func (b *FSBlobs) installCompacted(oldID string, payloads []BlobPart) error {
	raw, recs, err := buildPack(payloads)
	if err != nil {
		return err
	}
	id, err := newPackID()
	if err != nil {
		return err
	}
	dir := filepath.Join(b.root, "packs", id[:2])
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}
	_ = syncDir(filepath.Join(b.root, "packs"))
	tmpDir := filepath.Join(b.root, "tmp")
	packPath := filepath.Join(dir, id)
	if err := notePackFormat(b.root); err != nil {
		return err
	}
	if err := fault("compact-publish"); err != nil {
		return err
	}
	if err := writeDurable(tmpDir, packPath, raw); err != nil {
		return err
	}
	idxBytes, err := encodeIdx(recs)
	if err != nil {
		_ = os.Remove(packPath)
		return err
	}
	if err := writeDurable(tmpDir, packPath+".idx", idxBytes); err != nil {
		_ = os.Remove(packPath)
		return err
	}
	if err := syncDir(dir); err != nil {
		return err
	}
	oldPath := b.packPath(oldID)
	delete(b.packs, oldID)
	for digest, loc := range b.packed {
		if loc.id == oldID {
			delete(b.packed, digest)
		}
	}
	b.packs[id] = &packInfo{records: recs}
	for _, rec := range recs {
		b.packed[rec.digest] = packLoc{id: id, offset: rec.offset, length: rec.length}
	}
	if err := removePackFiles(oldPath); err != nil {
		return err
	}
	_ = syncDir(filepath.Dir(oldPath))
	return nil
}

func (b *FSBlobs) packPath(id string) string {
	return filepath.Join(b.root, "packs", id[:2], id)
}

func (b *FSBlobs) walkPacks(ctx context.Context, fn func(digest string, size int64, modTime time.Time) error) error {
	b.packMu.Lock()
	type item struct {
		digest string
		length int64
		packID string
	}
	items := make([]item, 0, len(b.packed))
	for digest, loc := range b.packed {
		items = append(items, item{digest, loc.length, loc.id})
	}
	b.packMu.Unlock()
	mtimes := make(map[string]time.Time)
	for _, it := range items {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		mtime, ok := mtimes[it.packID]
		if !ok {
			if st, err := os.Stat(b.packPath(it.packID)); err == nil {
				mtime = st.ModTime()
			}
			mtimes[it.packID] = mtime
		}
		if err := fn(it.digest, it.length, mtime); err != nil {
			return err
		}
	}
	return nil
}

func (b *FSBlobs) loadPacks() error {
	root := filepath.Join(b.root, "packs")
	if err := os.MkdirAll(root, 0o750); err != nil {
		return err
	}
	dead, err := loadDeletionLog(b.deletionPath())
	if err != nil {
		return err
	}
	// Collect pack files first: compaction during load creates new packs,
	// and those must not be processed again by the same walk.
	var packNames []string
	if err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		name := d.Name()
		if strings.HasSuffix(name, ".idx") || strings.HasSuffix(name, ".tomb") || name == "deleted" ||
			strings.HasPrefix(name, "tmp-") || strings.HasPrefix(name, "pack-") {
			return nil
		}
		if len(name) != 32 {
			return nil
		}
		if _, err := hex.DecodeString(name); err != nil {
			return nil
		}
		packNames = append(packNames, name)
		return nil
	}); err != nil {
		return err
	}

	seen := make(map[string]struct{})
	for _, name := range packNames {
		path := b.packPath(name)
		recs, err := b.loadPackRecords(path)
		if err != nil {
			return fmt.Errorf("store: pack %s: %w", name, err)
		}
		live := make([]packRecord, 0, len(recs))
		var dropped []packRecord
		for _, rec := range recs {
			if dead.has(rec.digest, name) {
				dropped = append(dropped, rec)
				continue
			}
			if _, dup := seen[rec.digest]; dup {
				// The same digest in two packs (crash between pack publish
				// and index publish, then a re-upload). Keep the first copy
				// and compact the duplicate away, or a later delete would
				// remove one copy and the other would resurrect the blob.
				dropped = append(dropped, rec)
				continue
			}
			seen[rec.digest] = struct{}{}
			live = append(live, rec)
		}
		if len(dropped) > 0 {
			parts, err := readRecordPayloads(path, live)
			if err != nil {
				return err
			}
			if len(parts) == 0 {
				if err := removePackFiles(path); err != nil {
					return err
				}
				continue
			}
			if err := b.installCompacted(name, parts); err != nil {
				return err
			}
			continue
		}
		b.packs[name] = &packInfo{records: live}
		for _, rec := range live {
			b.packed[rec.digest] = packLoc{id: name, offset: rec.offset, length: rec.length}
		}
	}
	// Every tombstone has now been applied and the packs it referred to have
	// been compacted or removed, so the log is spent. Truncating it here
	// keeps it from growing forever and removes any legacy wildcard entries
	// before they can affect a future re-upload. A crash before the rename
	// simply reapplies the same tombstones on the next start.
	if err := b.resetDeletionLog(); err != nil {
		return err
	}
	return nil
}

// loadPackRecords returns a pack's records, using the index when it is
// present and consistent with the pack file, and scanning (and rebuilding
// the index) otherwise. Scanning reads and checksums every payload, which
// is the right fallback but a slow way to start a large repository.
func (b *FSBlobs) loadPackRecords(path string) ([]packRecord, error) {
	if recs, err := readIdx(path + ".idx"); err == nil {
		if err := validateIdx(path, recs); err == nil {
			return recs, nil
		}
	}
	recs, err := scanPack(path)
	if err != nil {
		return nil, err
	}
	idxBytes, err := encodeIdx(recs)
	if err != nil {
		return nil, err
	}
	if err := writeDurable(filepath.Join(b.root, "tmp"), path+".idx", idxBytes); err != nil {
		return nil, err
	}
	return recs, nil
}

// validateIdx checks an index against its pack file: offsets inside the
// file, lengths sane, digests unique, and (for v2 packs) the footer frame
// count matching the index. Anything else falls back to a full scan.
func validateIdx(path string, recs []packRecord) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	header := make([]byte, 8)
	if _, err := io.ReadFull(f, header); err != nil {
		return err
	}
	if string(header[:4]) != packMagic {
		return fmt.Errorf("store: bad pack header: %w", ErrBlobCorrupt)
	}
	ver := header[4]
	if ver != packVersion && ver != packVersionV2 {
		return fmt.Errorf("store: pack version %d: %w", ver, ErrBlobCorrupt)
	}
	if ver == packVersionV2 {
		if st.Size() < 8+12 {
			return fmt.Errorf("store: short pack: %w", ErrBlobCorrupt)
		}
		footer := make([]byte, 12)
		if _, err := f.ReadAt(footer, st.Size()-12); err != nil {
			return err
		}
		if string(footer[:4]) != packFooter {
			return fmt.Errorf("store: bad pack footer: %w", ErrBlobCorrupt)
		}
		if count := binary.LittleEndian.Uint32(footer[4:8]); int64(count) != int64(len(recs)) {
			return fmt.Errorf("store: pack index count does not match footer: %w", ErrBlobCorrupt)
		}
	}
	seen := make(map[string]struct{}, len(recs))
	var prevEnd int64 = 8
	for _, rec := range recs {
		if _, dup := seen[rec.digest]; dup {
			return fmt.Errorf("store: duplicate digest in pack index: %w", ErrBlobCorrupt)
		}
		seen[rec.digest] = struct{}{}
		if rec.offset < prevEnd || rec.length < 0 || rec.length > maxPackFrame ||
			rec.offset > st.Size() || rec.length > st.Size()-rec.offset {
			return fmt.Errorf("store: pack index offset out of range: %w", ErrBlobCorrupt)
		}
		prevEnd = rec.offset + rec.length
	}
	return nil
}

func readIdx(path string) ([]packRecord, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	r := bufio.NewReader(f)
	magic := make([]byte, 4)
	if _, err := io.ReadFull(r, magic); err != nil {
		return nil, err
	}
	if string(magic) != idxMagic {
		return nil, fmt.Errorf("store: bad pack index magic: %w", ErrBlobCorrupt)
	}
	ver, err := r.ReadByte()
	if err != nil {
		return nil, err
	}
	if ver != idxVersion {
		return nil, fmt.Errorf("store: pack index version %d: %w", ver, ErrBlobCorrupt)
	}
	var recs []packRecord
	for {
		var dig [hash.Size]byte
		if _, err := io.ReadFull(r, dig[:]); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return nil, err
		}
		var offb, lenb [8]byte
		if _, err := io.ReadFull(r, offb[:]); err != nil {
			return nil, err
		}
		if _, err := io.ReadFull(r, lenb[:]); err != nil {
			return nil, err
		}
		off := binary.LittleEndian.Uint64(offb[:])
		length := binary.LittleEndian.Uint64(lenb[:])
		if off > 1<<62 || length > maxPackFrame {
			return nil, fmt.Errorf("store: pack index entry out of range: %w", ErrBlobCorrupt)
		}
		recs = append(recs, packRecord{
			digest: hex.EncodeToString(dig[:]),
			offset: int64(off),
			length: int64(length),
		})
	}
	return recs, nil
}

// scanPack reads a pack frame by frame, verifying v2 frame checksums
// without holding the whole pack in memory. A short or corrupt trailing
// frame ends the scan: complete frames before it are kept, the rest is
// treated as never written (the integrity checker reports the missing
// blobs, and agents re-upload what the server says it does not have).
func scanPack(path string) ([]packRecord, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	size := st.Size()
	r := bufio.NewReaderSize(f, 64<<10)
	header := make([]byte, 8)
	if _, err := io.ReadFull(r, header); err != nil {
		return nil, fmt.Errorf("store: short pack: %w", ErrBlobCorrupt)
	}
	if string(header[:4]) != packMagic {
		return nil, fmt.Errorf("store: bad pack header: %w", ErrBlobCorrupt)
	}
	ver := header[4]
	if ver != packVersion && ver != packVersionV2 {
		return nil, fmt.Errorf("store: pack version %d: %w", ver, ErrBlobCorrupt)
	}
	var off int64 = 8
	var recs []packRecord
	for off < size {
		if ver == packVersionV2 && size-off == 12 {
			footer, err := r.Peek(4)
			if err == nil && string(footer) == packFooter {
				break
			}
		}
		if size-off < hash.Size {
			break
		}
		frame := crc32.NewIEEE()
		dig := make([]byte, hash.Size)
		if _, err := io.ReadFull(r, dig); err != nil {
			break
		}
		frame.Write(dig)
		off += hash.Size
		// Read the uvarint byte by byte so its exact bytes feed the checksum.
		var length uint64
		var shift uint
		varintOK := false
		for i := 0; i < binary.MaxVarintLen64; i++ {
			c, err := r.ReadByte()
			if err != nil {
				break
			}
			frame.Write([]byte{c})
			off++
			if i == binary.MaxVarintLen64-1 && c > 1 {
				break // overflows uint64; not a real frame length
			}
			if c < 0x80 {
				length |= uint64(c) << shift
				varintOK = true
				break
			}
			length |= uint64(c&0x7f) << shift
			shift += 7
		}
		if !varintOK || length > maxPackFrame || int64(length) > size-off {
			break
		}
		payloadOff := off
		if _, err := io.CopyN(frame, r, int64(length)); err != nil {
			break
		}
		off += int64(length)
		if ver == packVersionV2 {
			var sum [4]byte
			if _, err := io.ReadFull(r, sum[:]); err != nil {
				break
			}
			off += 4
			if frame.Sum32() != binary.LittleEndian.Uint32(sum[:]) {
				break
			}
		}
		recs = append(recs, packRecord{
			digest: hex.EncodeToString(dig),
			offset: payloadOff,
			length: int64(length),
		})
	}
	return recs, nil
}

func readUvarintFile(f *os.File) (uint64, int, error) {
	var buf [binary.MaxVarintLen64]byte
	for i := range buf {
		var one [1]byte
		if _, err := io.ReadFull(f, one[:]); err != nil {
			return 0, 0, err
		}
		buf[i] = one[0]
		if one[0] < 0x80 {
			v, n := binary.Uvarint(buf[:i+1])
			if n <= 0 {
				return 0, 0, fmt.Errorf("store: bad pack length: %w", ErrBlobCorrupt)
			}
			return v, n, nil
		}
	}
	return 0, 0, fmt.Errorf("store: oversized pack length: %w", ErrBlobCorrupt)
}

func buildPack(parts []BlobPart) ([]byte, []packRecord, error) {
	var buf bytes.Buffer
	buf.WriteString(packMagic)
	buf.Write([]byte{packVersionV2, 0, 0, 0})
	recs := make([]packRecord, 0, len(parts))
	for _, part := range parts {
		raw, err := hex.DecodeString(part.Digest)
		if err != nil || len(raw) != hash.Size {
			return nil, nil, hash.ErrInvalidDigest
		}
		frameStart := buf.Len()
		buf.Write(raw)
		var tmp [binary.MaxVarintLen64]byte
		n := binary.PutUvarint(tmp[:], uint64(len(part.Data)))
		buf.Write(tmp[:n])
		offset := buf.Len()
		buf.Write(part.Data)
		sum := crc32.ChecksumIEEE(buf.Bytes()[frameStart:])
		var cbuf [4]byte
		binary.LittleEndian.PutUint32(cbuf[:], sum)
		buf.Write(cbuf[:])
		recs = append(recs, packRecord{digest: part.Digest, offset: int64(offset), length: int64(len(part.Data))})
	}
	buf.WriteString(packFooter)
	var tail [8]byte
	binary.LittleEndian.PutUint32(tail[:4], uint32(len(recs)))
	binary.LittleEndian.PutUint32(tail[4:], crc32.ChecksumIEEE(buf.Bytes()[8:buf.Len()-len(packFooter)]))
	buf.Write(tail[:])
	return buf.Bytes(), recs, nil
}

func readBounded(f *os.File, offset, length int64) ([]byte, error) {
	if offset < 0 || length < 0 || length > maxPackFrame {
		return nil, fmt.Errorf("store: pack location out of range: %w", ErrBlobCorrupt)
	}
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if offset > st.Size() || length > st.Size()-offset {
		return nil, fmt.Errorf("store: pack location out of range: %w", ErrBlobCorrupt)
	}
	buf := make([]byte, length)
	if _, err := f.ReadAt(buf, offset); err != nil {
		return nil, err
	}
	return buf, nil
}

func readRecordPayloads(path string, recs []packRecord) ([]BlobPart, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	out := make([]BlobPart, 0, len(recs))
	for _, rec := range recs {
		buf, err := readBounded(f, rec.offset, rec.length)
		if err != nil {
			return nil, err
		}
		out = append(out, BlobPart{Digest: rec.digest, Data: buf})
	}
	return out, nil
}

func removePackFiles(packPath string) error {
	if err := os.Remove(packPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.Remove(packPath + ".idx"); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func (b *FSBlobs) deletionPath() string {
	return filepath.Join(b.root, "packs", "deleted")
}

// tombstone records that digest was deleted from pack packID. A zero packID
// is a legacy wildcard entry that matches any pack.
type tombstone struct {
	digest string
	packID string
}

type tombstoneSet map[string]struct{}

func (t tombstoneSet) has(digest, packID string) bool {
	if _, ok := t[digest+"\x00"+packID]; ok {
		return true
	}
	_, ok := t[digest+"\x00"]
	return ok
}

const (
	deletionVersionV1 = 1
	deletionVersionV2 = 2
	// v2 record: digest 32 | pack id 16 | crc32 of both
	deletionRecordV2 = hash.Size + 16 + 4
	deletionRecordV1 = hash.Size + 4
)

// appendDeletions durably appends tombstones to the deletion log. The log is
// append-only between restarts; a legacy v1 log is migrated to v2 (entries
// become wildcards) on first append.
func (b *FSBlobs) appendDeletions(tombs []tombstone) error {
	if len(tombs) == 0 {
		return nil
	}
	path := b.deletionPath()
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return err
	}
	// Migrate or create the log if it is not already v2.
	header := make([]byte, 5)
	existing, err := os.Open(path)
	if err == nil {
		_, readErr := io.ReadFull(existing, header)
		_ = existing.Close()
		if readErr != nil || string(header[:4]) != deletionMagic || header[4] != deletionVersionV2 {
			legacy, err := loadDeletionLog(path)
			if err != nil {
				return err
			}
			var buf bytes.Buffer
			buf.WriteString(deletionMagic)
			buf.WriteByte(deletionVersionV2)
			for key := range legacy {
				digest, packID, _ := strings.Cut(key, "\x00")
				writeTombstone(&buf, tombstone{digest: digest, packID: packID})
			}
			if err := writeDurable(filepath.Join(b.root, "tmp"), path, buf.Bytes()); err != nil {
				return err
			}
			if err := syncDir(filepath.Dir(path)); err != nil {
				return err
			}
		}
	} else if errors.Is(err, os.ErrNotExist) {
		if err := writeDurable(filepath.Join(b.root, "tmp"), path,
			[]byte(deletionMagic+"\x02")); err != nil {
			return err
		}
		if err := syncDir(filepath.Dir(path)); err != nil {
			return err
		}
	} else {
		return err
	}

	var buf bytes.Buffer
	for _, t := range tombs {
		if err := writeTombstone(&buf, t); err != nil {
			return err
		}
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o640)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := fault("tombstone-publish"); err != nil {
		return err
	}
	if _, err := f.Write(buf.Bytes()); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if err := syncDir(filepath.Dir(path)); err != nil {
		return err
	}
	return fault("after-tombstone")
}

func writeTombstone(buf *bytes.Buffer, t tombstone) error {
	raw, err := hex.DecodeString(t.digest)
	if err != nil || len(raw) != hash.Size {
		return hash.ErrInvalidDigest
	}
	var packRaw [16]byte
	if t.packID != "" {
		decoded, err := hex.DecodeString(t.packID)
		if err != nil || len(decoded) != 16 {
			return hash.ErrInvalidDigest
		}
		copy(packRaw[:], decoded)
	}
	body := make([]byte, 0, hash.Size+16)
	body = append(body, raw...)
	body = append(body, packRaw[:]...)
	buf.Write(body)
	var sum [4]byte
	binary.LittleEndian.PutUint32(sum[:], crc32.ChecksumIEEE(body))
	buf.Write(sum[:])
	return nil
}

// resetDeletionLog replaces the log with an empty v2 one after loadPacks has
// applied every entry.
func (b *FSBlobs) resetDeletionLog() error {
	path := b.deletionPath()
	if data, err := os.ReadFile(path); err == nil && string(data) == deletionMagic+"\x02" {
		return nil
	}
	if err := writeDurable(filepath.Join(b.root, "tmp"), path,
		[]byte(deletionMagic+"\x02")); err != nil {
		return err
	}
	return syncDir(filepath.Dir(path))
}

func loadDeletionLog(path string) (tombstoneSet, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return tombstoneSet{}, nil
	}
	if err != nil {
		return nil, err
	}
	out := tombstoneSet{}
	if len(data) < 5 || string(data[:4]) != deletionMagic {
		// A torn or foreign file: ignoring it can resurrect deleted blobs as
		// orphans (GC reclaims them), which is safer than refusing to start.
		return out, nil
	}
	body := data[5:]
	switch data[4] {
	case deletionVersionV1:
		n := len(body) / deletionRecordV1
		for i := 0; i < n; i++ {
			item := body[i*deletionRecordV1 : (i+1)*deletionRecordV1]
			sum := binary.LittleEndian.Uint32(item[hash.Size:])
			if crc32.ChecksumIEEE(item[:hash.Size]) != sum {
				continue
			}
			out[hex.EncodeToString(item[:hash.Size])+"\x00"] = struct{}{}
		}
	case deletionVersionV2:
		n := len(body) / deletionRecordV2
		for i := 0; i < n; i++ {
			item := body[i*deletionRecordV2 : (i+1)*deletionRecordV2]
			sum := binary.LittleEndian.Uint32(item[hash.Size+16:])
			if crc32.ChecksumIEEE(item[:hash.Size+16]) != sum {
				continue
			}
			packID := hex.EncodeToString(item[hash.Size : hash.Size+16])
			if packID == strings.Repeat("0", 32) {
				packID = ""
			}
			out[hex.EncodeToString(item[:hash.Size])+"\x00"+packID] = struct{}{}
		}
	}
	return out, nil
}
