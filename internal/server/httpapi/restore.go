package httpapi

import (
	"archive/zip"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/foisalislambd/openbackup/internal/api"
	"github.com/foisalislambd/openbackup/internal/codec"
	"github.com/foisalislambd/openbackup/internal/server/store"
)

// handleDownloadFile streams one restored file straight to the browser.
//
// This only works for repositories that are not end-to-end encrypted: with E2EE
// the server holds no key, so the bytes are undecodable here by design. In that
// case the response explains that the restore must run through the agent, which
// is the honest answer rather than a generic 500.
func (s *Server) handleDownloadFile(w http.ResponseWriter, r *http.Request, user *store.User) {
	snapshotID := r.PathValue("id")
	snap, err := s.db.SnapshotByID(r.Context(), user.ID, snapshotID)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	rawPath := r.URL.Query().Get("path")
	if rawPath == "" {
		writeError(w, http.StatusBadRequest, "", "path is required")
		return
	}
	if len(rawPath) > 4096 {
		writeError(w, http.StatusBadRequest, "", "path too long")
		return
	}
	if snap.Encrypted {
		s.reportRestoreFailure(w, r, errEncryptedRepository, rawPath)
		return
	}
	entry, err := s.db.TreeEntry(r.Context(), snapshotID, rawPath)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	if entry.Type != api.EntryFile {
		writeError(w, http.StatusBadRequest, "", "only files can be downloaded directly; use the archive endpoint for folders")
		return
	}

	// Check readability before writing any response headers. Once Content-Length
	// is set, switching to a JSON error would produce a truncated body, so the
	// user would see an empty download instead of an explanation.
	if err := s.probeEntry(r, entry); err != nil {
		s.reportRestoreFailure(w, r, err, entry.Path)
		return
	}

	filename := path.Base(entry.Path)
	contentType := mime.TypeByExtension(strings.ToLower(path.Ext(filename)))
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Length", strconv.FormatInt(entry.Size, 10))
	// Inline rendering is for previews of media and documents. Serving a
	// backed-up HTML or SVG file inline would run it on the dashboard's
	// origin with the user's session; those always download, and the
	// sandbox policy neutralises anything else that slips through.
	inline := r.URL.Query().Get("inline") == "1" && inlineSafeType(contentType)
	w.Header().Set("Content-Disposition", contentDisposition(filename, inline))
	w.Header().Set("Content-Security-Policy", "sandbox")
	// Restores are private user data; never let a proxy or CDN keep a copy.
	w.Header().Set("Cache-Control", "private, no-store")

	cw := &countingWriter{w: w}
	if err := s.writePlainFile(r, cw, entry); err != nil {
		if cw.n > 0 {
			// Headers and part of the file are already sent. Appending a
			// JSON error would corrupt the download and still not explain
			// anything; log it and let the short body speak for itself.
			s.log.Error("download failed mid-stream", "path", entry.Path, "bytes", cw.n, "error", err)
			return
		}
		h := w.Header()
		h.Del("Content-Length")
		h.Del("Content-Disposition")
		h.Del("Content-Type")
		s.reportRestoreFailure(w, r, err, entry.Path)
	}
}

// countingWriter tracks how many body bytes reached the client.
type countingWriter struct {
	w io.Writer
	n int64
}

func (c *countingWriter) Write(b []byte) (int, error) {
	n, err := c.w.Write(b)
	c.n += int64(n)
	return n, err
}

// inlineSafeType lists content types the dashboard may preview inline.
// HTML, SVG and XML are excluded on purpose: they can carry script.
func inlineSafeType(contentType string) bool {
	mediaType := strings.TrimSpace(strings.Split(contentType, ";")[0])
	switch {
	case strings.HasPrefix(mediaType, "image/"):
		return mediaType != "image/svg+xml"
	case strings.HasPrefix(mediaType, "audio/"), strings.HasPrefix(mediaType, "video/"):
		return true
	case mediaType == "application/pdf", mediaType == "text/plain":
		return true
	}
	return false
}

// handleDownloadArchive streams a folder, or a whole snapshot, as a ZIP.
//
// The archive is generated on the fly with no temporary file: entries are
// written as the chunks are fetched, so restoring 200 GiB needs no server disk
// space and starts downloading immediately.
func (s *Server) handleDownloadArchive(w http.ResponseWriter, r *http.Request, user *store.User) {
	snapshotID := r.PathValue("id")
	snap, err := s.db.SnapshotByID(r.Context(), user.ID, snapshotID)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	prefix := r.URL.Query().Get("prefix")
	if len(prefix) > 4096 {
		writeError(w, http.StatusBadRequest, "", "prefix too long")
		return
	}
	if snap.Encrypted {
		s.reportRestoreFailure(w, r, errEncryptedRepository, prefix)
		return
	}

	// Probe one entry first so an encrypted repository or a missing path fails
	// with a clean JSON error instead of a corrupt ZIP the user only discovers
	// after the download finishes.
	if err := s.probeRestorable(r, snapshotID, prefix); err != nil {
		s.reportRestoreFailure(w, r, err, prefix)
		return
	}

	name := archiveName(snap, prefix)
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", contentDisposition(name, false))
	w.Header().Set("Cache-Control", "private, no-store")
	// The length is unknown up front, so the response is streamed chunked.
	flusher, _ := w.(http.Flusher)

	zw := zip.NewWriter(w)
	var written int64
	cursor := ""
	for {
		entries, next, err := s.db.Tree(r.Context(), snapshotID,
			store.TreeQuery{Prefix: prefix, Cursor: cursor, Limit: 500})
		if err != nil {
			// Mid-stream failure. Deliberately do NOT finalise the ZIP: closing
			// the writer would emit a complete central directory and the client
			// would receive a well-formed archive that silently omits every
			// remaining file. Ending the response here leaves a detectably
			// truncated download instead.
			s.log.Error("archive tree read; aborting archive",
				"snapshot", snapshotID, "error", err, "bytes", written)
			return
		}
		if len(entries) == 0 {
			break
		}
		for _, entry := range entries {
			if r.Context().Err() != nil {
				return
			}
			if err := s.writeArchiveEntry(r, zw, entry, prefix); err != nil {
				// Same as above: abandon without writing the central directory,
				// so truncation is visible to whoever unzips this.
				s.log.Error("archive entry; aborting archive",
					"snapshot", snapshotID, "path", entry.Path, "error", err, "bytes", written)
				return
			}
			written += entry.Size
			if flusher != nil {
				flusher.Flush()
			}
		}
		if next == "" {
			break
		}
		cursor = next
	}
	if err := zw.Close(); err != nil {
		s.log.Debug("close archive", "error", err)
	}
	s.log.Info("archive restored", "snapshot", snapshotID, "user", user.ID, "prefix", prefix, "bytes", written)
}

// writeArchiveEntry adds one tree entry to the archive.
func (s *Server) writeArchiveEntry(r *http.Request, zw *zip.Writer, entry api.Entry, prefix string) error {
	name := archiveEntryName(entry.Path, prefix)
	if name == "" {
		return nil
	}
	switch entry.Type {
	case api.EntryDir:
		header := &zip.FileHeader{Name: name + "/", Method: zip.Store, Modified: entry.ModTime}
		header.SetMode(fs.FileMode(dirMode(entry.Mode)))
		_, err := zw.CreateHeader(header)
		return err
	case api.EntrySymlink:
		// Symlinks are stored as a small text member: ZIP has no portable link
		// representation, and silently following them could pull in data from
		// outside the backup.
		header := &zip.FileHeader{Name: name + ".symlink", Method: zip.Deflate, Modified: entry.ModTime}
		f, err := zw.CreateHeader(header)
		if err != nil {
			return err
		}
		_, err = io.WriteString(f, entry.LinkTarget)
		return err
	default:
		header := &zip.FileHeader{Name: name, Method: zip.Deflate, Modified: entry.ModTime}
		// Preserve permission bits (an executable must stay executable)
		// but never setuid/setgid/sticky bits from a stored entry.
		mode := entry.Mode & 0o777
		if mode == 0 {
			mode = 0o644
		}
		header.SetMode(fs.FileMode(mode))
		if entry.Size > 1<<30 {
			// ZIP64 is required past 4 GiB; archive/zip handles it, but Deflate
			// on an already-compressed multi-gigabyte file wastes CPU for
			// nothing, so store those verbatim.
			header.Method = zip.Store
		}
		f, err := zw.CreateHeader(header)
		if err != nil {
			return err
		}
		return s.streamEntry(r, f, entry)
	}
}

// writePlainFile streams a file entry to w.
func (s *Server) writePlainFile(r *http.Request, w io.Writer, entry *api.Entry) error {
	return s.streamEntry(r, w, *entry)
}

// streamEntry fetches, decodes and writes an entry's chunks in order.
func (s *Server) streamEntry(r *http.Request, w io.Writer, entry api.Entry) error {
	for _, digest := range entry.Chunks {
		blob, err := s.blobs.Get(r.Context(), digest)
		if err != nil {
			return fmt.Errorf("read chunk %s of %s: %w", digest, entry.Path, err)
		}
		if codec.IsEncrypted(blob) {
			return errEncryptedRepository
		}
		plain, err := s.codec.Decode(blob)
		if err != nil {
			return fmt.Errorf("decode chunk %s of %s: %w", digest, entry.Path, err)
		}
		// A browser restore must verify content addressing exactly like an
		// agent restore does; a blob corrupted after the snapshot completed
		// must not be served as if it were the file.
		if !store.VerifyDigest(digest, plain) {
			return fmt.Errorf("chunk %s of %s: %w", digest, entry.Path, store.ErrBlobNotFound)
		}
		if _, err := w.Write(plain); err != nil {
			return err
		}
	}
	return nil
}

// probeEntry verifies that an entry's data is present and intact before any
// response headers are written. Every chunk is decoded and checked against
// its digest, and the total must match the entry size: probing only the
// first chunk would let a missing or corrupt second chunk corrupt the
// download half-way through, when it is too late to send a JSON error
// instead. The file is therefore read twice; correctness of the error
// contract is worth more than the extra read on a restore path.
func (s *Server) probeEntry(r *http.Request, entry *api.Entry) error {
	var total int64
	for _, digest := range entry.Chunks {
		blob, err := s.blobs.Get(r.Context(), digest)
		if err != nil {
			return fmt.Errorf("chunk %s of %s: %w", digest, entry.Path, err)
		}
		if codec.IsEncrypted(blob) {
			return errEncryptedRepository
		}
		plain, err := s.codec.Decode(blob)
		if err != nil || !store.VerifyDigest(digest, plain) {
			return fmt.Errorf("chunk %s of %s: %w", digest, entry.Path, store.ErrBlobNotFound)
		}
		total += int64(len(plain))
	}
	if total != entry.Size {
		return fmt.Errorf("entry %s size mismatch: %w", entry.Path, store.ErrBlobNotFound)
	}
	return nil
}

// probeRestorable checks the first file in the range so archive downloads fail
// early and cleanly.
func (s *Server) probeRestorable(r *http.Request, snapshotID, prefix string) error {
	entries, _, err := s.db.Tree(r.Context(), snapshotID, store.TreeQuery{Prefix: prefix, Limit: 50})
	if err != nil {
		return err
	}
	if len(entries) == 0 {
		return store.ErrNotFound
	}
	for _, entry := range entries {
		if entry.Type != api.EntryFile || len(entry.Chunks) == 0 {
			continue
		}
		blob, err := s.blobs.Get(r.Context(), entry.Chunks[0])
		if err != nil {
			return err
		}
		if codec.IsEncrypted(blob) {
			return errEncryptedRepository
		}
		return nil
	}
	return nil
}

// errEncryptedRepository means the server cannot decode the data, because only
// the user's devices hold the key.
var errEncryptedRepository = errors.New("this backup is end-to-end encrypted, so the server cannot decrypt it")

// reportRestoreFailure turns a restore error into the clearest possible answer.
func (s *Server) reportRestoreFailure(w http.ResponseWriter, r *http.Request, err error, path string) {
	switch {
	case errors.Is(err, errEncryptedRepository):
		// The documented code is encryption_required; clients branch on it.
		writeError(w, http.StatusConflict, api.CodeEncryptionRequired,
			"This backup is end-to-end encrypted, so the server cannot read it. "+
				"Restore from a device with: openbackup restore --snapshot <id> --path "+path)
	case errors.Is(err, store.ErrBlobNotFound):
		s.log.Error("restore hit a missing blob", "path", path, "error", err)
		writeError(w, http.StatusGone, "missing_data",
			"Some data for this file is missing from storage. Run 'openbackup-server check' for details.")
	case errors.Is(err, r.Context().Err()):
		// Client cancelled the download; nothing to report.
	default:
		writeStoreError(w, err)
	}
}

// archiveName builds a friendly download filename.
func archiveName(snap *api.Snapshot, prefix string) string {
	base := "backup"
	if snap.DeviceName != "" {
		base = sanitizeFilename(snap.DeviceName)
	}
	when := snap.StartedAt
	if when.IsZero() {
		when = time.Now()
	}
	name := fmt.Sprintf("%s-%s", base, when.UTC().Format("2006-01-02-1504"))
	if prefix != "" {
		name += "-" + sanitizeFilename(path.Base(prefix))
	}
	return name + ".zip"
}

// archiveEntryName makes the member path relative to the requested prefix, so a
// folder restore does not recreate the whole absolute tree. The result is
// cleaned segment by segment: a stored path containing ".." or backslashes
// must never become a ZIP member that extracts outside the destination
// (zip-slip), however it got into the snapshot.
func archiveEntryName(entryPath, prefix string) string {
	name := strings.Trim(strings.ReplaceAll(entryPath, `\`, "/"), "/")
	prefix = strings.Trim(strings.ReplaceAll(prefix, `\`, "/"), "/")
	if prefix != "" {
		if name == prefix {
			name = path.Base(name)
		} else {
			name = strings.TrimPrefix(name, prefix+"/")
		}
	}
	segments := make([]string, 0, 8)
	for _, seg := range strings.Split(name, "/") {
		if seg == "" || seg == "." || seg == ".." {
			continue
		}
		segments = append(segments, seg)
	}
	return strings.Join(segments, "/")
}

// dirMode returns a ZIP directory mode: stored permission bits (masked like
// files) plus the directory file-type bit archive/zip expects.
func dirMode(stored uint32) uint32 {
	mode := stored & 0o777
	if mode == 0 {
		mode = 0o755
	}
	return mode | uint32(fs.ModeDir)
}

// sanitizeFilename strips characters that break Content-Disposition or land
// badly on a Windows filesystem, including control characters a stored path
// could carry into a response header.
func sanitizeFilename(s string) string {
	var b strings.Builder
	for _, c := range s {
		switch {
		case c < 0x20 || c == 0x7f:
			b.WriteByte(' ')
		case strings.ContainsRune(`/:*?"<>|;`, c):
			b.WriteByte('-')
		default:
			b.WriteRune(c)
		}
	}
	out := strings.TrimSpace(b.String())
	if out == "" || out == "." || out == ".." {
		return "backup"
	}
	if len(out) > 80 {
		out = out[:80]
		for !utf8.ValidString(out) {
			out = out[:len(out)-1]
		}
		out = strings.TrimSpace(out)
	}
	return out
}

// contentDisposition builds a header that works for both ASCII and Unicode
// filenames, since browsers disagree about the plain form.
func contentDisposition(filename string, inline bool) string {
	safe := sanitizeFilename(filename)
	kind := "attachment"
	if inline {
		kind = "inline"
	}
	return fmt.Sprintf(`%s; filename="%s"; filename*=UTF-8''%s`, kind, safe, url.PathEscape(filename))
}
