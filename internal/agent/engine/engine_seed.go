package engine

import (
	"context"
	"path"
	"path/filepath"
	"strings"

	"github.com/foisalislambd/openbackup/internal/agent/config"
	"github.com/foisalislambd/openbackup/internal/agent/index"
	"github.com/foisalislambd/openbackup/internal/api"
)

// seedIndex fills an empty local cache from the newest complete full snapshot.
// A wiped cache would otherwise re-read every file. The rows are stored at
// generation 0 so a file that no longer exists is still reported deleted by
// the scan that follows. Inode is left at 0: the snapshot does not carry it,
// and a zero inode does not force a re-read when size and mtime match.
func (e *Engine) seedIndex(ctx context.Context, roots []config.Root) error {
	has, err := e.idx.HasFiles(ctx)
	if err != nil || has {
		return err
	}
	snaps, err := e.client.ListSnapshots(ctx)
	if err != nil {
		return err
	}
	byID := make(map[string]api.Snapshot, len(snaps))
	for _, snap := range snaps {
		byID[snap.ID] = snap
	}
	full, ok := newestFull(snaps, byID, e.config().DeviceID)
	if !ok {
		return nil
	}

	cursor := ""
	seenCursors := map[string]bool{}
	batch := make([]index.Change, 0, 500)
	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		if err := e.idx.Apply(ctx, batch); err != nil {
			return err
		}
		batch = batch[:0]
		return nil
	}
	for {
		entries, next, err := e.client.SnapshotEntries(ctx, full.ID, api.EntryQuery{Cursor: cursor, Limit: 2000})
		if err != nil {
			return err
		}
		for _, ent := range entries {
			if ent.Type != api.EntryFile || (len(ent.Chunks) == 0 && ent.Size > 0) {
				continue
			}
			abs, ok := absFromSnapshot(roots, ent.Path)
			if !ok {
				continue
			}
			batch = append(batch, index.Change{
				Put:        true,
				Generation: 0,
				State: index.FileState{
					Path:    abs,
					Size:    ent.Size,
					ModTime: ent.ModTime.UTC(),
					Digest:  ent.Digest,
					Chunks:  ent.Chunks,
					Mode:    ent.Mode,
				},
			})
			if len(batch) >= 500 {
				if err := flush(); err != nil {
					return err
				}
			}
		}
		if next == "" {
			break
		}
		if seenCursors[next] {
			break
		}
		seenCursors[next] = true
		cursor = next
	}
	if err := flush(); err != nil {
		return err
	}
	e.log.Info("reused the previous snapshot so unchanged files are not re-read", "snapshot", full.ID)
	return nil
}

// newestFull finds the newest complete full snapshot belonging to THIS
// device. Seeding from another device's snapshot would record its chunks
// against this machine's files whenever size and mtime happen to match.
func newestFull(snaps []api.Snapshot, byID map[string]api.Snapshot, deviceID string) (api.Snapshot, bool) {
	own := func(snap api.Snapshot) bool {
		return deviceID == "" || snap.DeviceID == "" || snap.DeviceID == deviceID
	}
	var best api.Snapshot
	found := false
	for _, snap := range snaps {
		if snap.Status != api.SnapshotStatusComplete || snap.Error != "" || !own(snap) {
			continue
		}
		cur := snap
		seen := map[string]bool{}
		for {
			if cur.Kind == api.SnapshotFull || cur.ParentID == "" {
				if cur.Kind == api.SnapshotFull && cur.Status == api.SnapshotStatusComplete && cur.Error == "" && own(cur) {
					if !found || cur.StartedAt.After(best.StartedAt) {
						best, found = cur, true
					}
				}
				break
			}
			if seen[cur.ID] {
				break
			}
			seen[cur.ID] = true
			parent, ok := byID[cur.ParentID]
			if !ok || parent.Status != api.SnapshotStatusComplete {
				break
			}
			cur = parent
		}
	}
	return best, found
}

func absFromSnapshot(roots []config.Root, snapPath string) (string, bool) {
	for _, root := range roots {
		prefix := root.Name + "/"
		if !strings.HasPrefix(snapPath, prefix) {
			continue
		}
		rel := snapPath[len(prefix):]
		if rel == "" || strings.Contains(rel, "\x00") {
			continue
		}
		// A crafted entry must not seed index rows outside the root.
		clean := path.Clean("/" + rel)
		if clean == "/" || strings.HasPrefix(rel, "../") || rel == ".." {
			continue
		}
		rel = strings.TrimPrefix(clean, "/")
		absRoot, err := filepath.Abs(root.Path)
		if err != nil {
			continue
		}
		return filepath.Join(absRoot, filepath.FromSlash(rel)), true
	}
	return "", false
}
