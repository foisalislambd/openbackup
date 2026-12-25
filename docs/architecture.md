# Architecture

Two programs and a browser. The agent decides what to back up and does the
cryptography; the server stores blocks and metadata and knows nothing about how
they were produced; the dashboard is a static bundle inside the server binary.

```
┌──────────────────────────────┐        ┌─────────────────────────────────┐
│            agent             │        │             server              │
│                              │        │                                 │
│  watch → scan → chunk → hash │ HTTPS  │  SQLite: users, devices,        │
│      → compress → encrypt    │ ─────▶ │    snapshots, entries, chunks   │
│                              │  JSON  │  blobs: content-addressed store │
│  local index (SQLite)        │ ◀───── │  maintenance: retention, GC     │
│  governor: CPU/battery/net   │        │  dashboard (embedded static)    │
└──────────────────────────────┘        └─────────────────────────────────┘
```

Communication is HTTP with JSON bodies and raw binary chunk uploads. Not gRPC:
this has to work behind every corporate proxy, be debuggable with `curl`, and be
consumable by a browser without a translation layer. The wire protocol lives in
[`internal/api`](../internal/api) and is shared by both sides, so a change that
breaks compatibility breaks the build.

## Backing up a file

1. **Scan.** The scanner walks the configured roots, applying the ignore rules and
   detecting projects as it goes ([ignore-rules.md](ignore-rules.md)). It never
   leaves those roots and does not follow symbolic links out of them.
2. **Detect changes.** The local index — a SQLite file in the agent's state
   directory — remembers each file's size, modification time, content hash and,
   when the filesystem reports one, inode. A file whose size and mtime match,
   and whose inode matches when both sides have one, is not read at all. An
   empty index is filled from the newest complete full snapshot first, so wiping
   the cache does not re-read a tree that is already stored.
3. **Chunk.** Changed files are split with **FastCDC**, content-defined chunking:
   boundaries are chosen by a rolling hash of the content, so inserting a
   paragraph at the top of a document shifts one chunk rather than every chunk
   after it. Average chunk size is around 1 MiB. The sliding window is reused
   from a size-class pool; a file smaller than the maximum chunk does not
   allocate the full window. The boundaries are the same ones earlier versions
   produced.
4. **Hash.** Each chunk is identified by its **BLAKE3-256** digest. That digest is
   the chunk's name everywhere: in the index, in the request, on disk.
5. **Ask what is missing.** The agent sends a batch of digests and the server
   replies with the ones it does not have. This is where deduplication happens,
   and it is why the second laptop with the same photo library uploads almost
   nothing.
6. **Compress, then encrypt.** Zstandard, then XChaCha20-Poly1305 if end-to-end
   encryption is on. In that order, because encrypted data does not compress.
7. **Upload** the missing chunks. The agent holds them across files and sends a
   batch (up to 32 chunks or 8 MiB) so the server can seal one pack and fsync
   once. An older server that does not know the batch route still accepts one
   chunk at a time. A token bucket enforces the upload speed limit, and a
   separate read limit can pace disk reads. The server admits uploads against a
   byte budget so many agents cannot pin unbounded memory. An interrupted upload
   resumes: chunks already stored are simply not missing next time.
8. **Record the snapshot.** Entries — path, type, size, mode, mtime, digest list —
   are sent in batches of 500, then the snapshot is completed. A snapshot that is
   never completed is cleaned up by the server after six hours rather than left to
   rot.

## Snapshots are lists, not copies

A snapshot is metadata: paths pointing at chunk digests. Nothing about it copies
data.

The first snapshot for a device is **full**. Later ones are **deltas** — only what
changed, plus a list of deletions, and a pointer to the parent. Reading a delta
means walking its chain back to the full snapshot and letting newer entries shadow
older ones, with deletions removing them. That resolution happens at read time,
in one SQL query with a recursive chain, because materialising a million-file tree
per snapshot would cost more than the file data does.

The chain is bounded: after 24 deltas the agent takes a full snapshot again, so a
restore never walks an unbounded history and losing one snapshot cannot cost you
years of it.

Two consequences worth knowing:

- **Deleting a snapshot deletes the deltas that depend on it**, because a delta
  without its base cannot be restored.
- **Retention never removes the newest complete snapshot**, even when it is older
  than the window. An old backup beats no backup.

## The block store

Blocks live in a content-addressed store. A blob of 512 KiB or more is one file,
sharded by the first bytes of its digest, which is the layout every existing
repository already uses. Smaller blobs are appended to a pack file (`OBPK`) with
a companion index (`OIDX`). New packs checksum every frame. The index speeds
startup; membership of a deleted blob is a checksummed tombstone in
`packs/deleted`, so a missing index cannot bring a deleted blob back. A short
read keeps only complete frames. Deleting a member rewrites the surviving
frames into a new pack, which is what returns the disk space. Version 1 packs
still restore. The bytes inside the pack are the same codec blobs
as before, so a restore does not learn a new format. S3 storage stays one object
per blob. Writes are still fsynced and renamed into place, and the new pack
directory is synced into `packs/`. Reads verify nothing
at the store level — the agent verifies every chunk against its digest as it
restores, which catches corruption wherever it happened.

The default backend is the local filesystem. An S3-compatible backend exists behind
the same interface, and the database stays local either way. Retention, restore,
and deletion were exercised against a local S3 mock, not against AWS.

Reference counting is per snapshot: a row per (snapshot, chunk). A chunk is
deletable when no snapshot references it, it is older than 15 minutes, and no
snapshot that is still running could have uploaded it. The collector rechecks
that inside the write transaction and deletes the blob before the transaction
commits. A blob delete that fails puts the row back. Cleanup runs in batches so
a large deletion does not hold the writer for the whole set.

## Upgrade, downgrade, and resource limits

Upgrade the server before the agents. An older agent still uploads one chunk at
a time; the server packs those small blobs. An older server does not read
version-2 packs. Do not downgrade a server that has written a version-2 pack.
Version-1 packs (the first cut of pack files, no per-frame checksum) and loose
blobs (the original one-file-per-digest layout, and every blob of 512 KiB or
more) still restore on this server. A repository can hold all three at once.

`OPENBACKUP_UPLOAD_BUDGET` (default 64 MiB) is the sum, across every device, of
each upload's larger of wire size and the plaintext length stored in the blob
header. A caller-supplied length that is smaller does not reduce the charge,
and the reservation is taken before the blob is decoded. A request that cannot
fit is rejected. It is not a cap on the process heap. `memory_limit_bytes` on
the agent defaults to 128 MiB (`-1` disables it). The server applies the same
128 MiB target when `GOMEMLIMIT` is unset. Uploads are also refused when the
blob volume has less than 8 MiB free. Pack and index files are fsynced before
rename on every OS. Linux and macOS also fsync the directory. Windows rejects
that directory flush (`FlushFileBuffers` returns access denied on a directory
handle); the file fsync still happens, and a crash in the moment after the
rename can drop the new directory entry until the volume flushes it.
`OPENBACKUP_SQLITE_SYNC=FULL` makes
metadata commits durable across power loss; the default remains
`synchronous=NORMAL`.

`pack-format` is written next to the blobs when this server creates a
version-2 pack. A repository written by an older build of this series has v2
packs and no marker until the next pack write; a missing marker is not proof
that the directory is safe to open with an older binary. This server refuses
to open a repository whose `pack-format` is newer than 2. An older binary
does not read that file. Do not point an older server at a directory that
contains version-2 packs; it will not refuse, and it cannot read them. Loose
blobs and version-1 packs still open on this server.

Process-kill tests stop the server at a named stage and reopen the directory.
That is not a power-loss test. The kill happens after the fsync for stages
that claim the bytes are durable, but the kernel can still hold data a power
cut would drop, and SQLite's default `synchronous=NORMAL` can lose the last
committed metadata transaction on power loss.

Completing a snapshot reads every referenced blob. Unencrypted blobs must hash
to their digest. Encrypted blobs must be present; the server has no key, and
the agent checks the AEAD tag while restoring. A failure marks the snapshot
failed. A deletion that returns an error has not been acknowledged: the blob
stays visible until a later open applies a tombstone that did get written.

## The agent's parts

| Package | Responsibility |
| --- | --- |
| [`scanner`](../internal/agent/scanner) | Walk roots, apply rules, emit candidates |
| [`watcher`](../internal/agent/watcher) | React to filesystem events, debounce, handle overflow by asking for a rescan |
| [`index`](../internal/agent/index) | Remember what is already backed up |
| [`uploader`](../internal/agent/uploader) | Chunk, ask what is missing, compress, encrypt, upload with throttling |
| [`governor`](../internal/agent/governor) | Decide whether now is a good time: CPU, battery, metered link, full-screen app |
| [`engine`](../internal/agent/engine) | Own the loop: scan, back up, heartbeat, obey server commands, reload settings |
| [`restore`](../internal/agent/restore) | Rebuild files, verify digests, resolve conflicts safely |
| [`control`](../internal/agent/control) | High-level operations shared by the CLI and the desktop app |
| [`ipc`](../internal/agent/ipc) | Loopback HTTP with a shared secret, so the CLI and the app can talk to the running service |

The **governor** is why this stays installed on people's machines: a backup tool
that competes with a game gets blamed for the game stuttering, and uninstalled.

The **control** layer exists so the CLI and the desktop app cannot drift apart. A
folder added in the window and a folder added in the terminal take exactly the
same path through the code, and both cause the running service to reload rather
than only editing a file that nothing has read yet.

## The server's parts

| Package | Responsibility |
| --- | --- |
| [`store`](../internal/server/store) | SQLite schema and queries, blob backends |
| [`httpapi`](../internal/server/httpapi) | The agent protocol, the dashboard API, the embedded UI |
| [`auth`](../internal/server/auth) | Password hashing (Argon2id), token hashing, constant-time comparison |
| [`maintenance`](../internal/server/maintenance) | Retention, garbage collection, stale snapshots, log pruning, expired sessions |

SQLite, not PostgreSQL, and a pure-Go driver: one container, one volume, no
credentials to manage, and a database you can copy while it runs. The workload is
tiny metadata writes from a handful of devices, which is exactly what SQLite in
WAL mode is good at. The storage layer is behind interfaces, so a deployment that
outgrows it has somewhere to go.

Sessions are opaque cookies stored server-side, not JWTs, so signing out and
removing a device take effect immediately instead of at the end of a token's life.

## The dashboard

A Vite React SPA, copied into `internal/server/web/dist` and embedded with
`//go:embed`. The server therefore ships its UI: no second container, no CDN, no
version skew between the API and the pages calling it. `go build` alone produces a
working server — it just embeds whatever dashboard was last built.

## The desktop app

A separate Go module in [`desktop/`](../desktop/README.md), built with Wails. It
is not a second implementation: it runs the same engine in-process (closing
the window hides to the tray and backups continue) and calls the same
`control` package the CLI uses. It is a separate module because
Wails links against the platform's webview, and the server and agent must stay
pure-Go cross-compiles so one machine can build every release target.

## Invariants

These are the properties the design protects. Changing any of them is a breaking
change, not a refactor:

1. **Nothing outside a configured root is read.**
2. **A restore writes only inside its destination.** Paths from a snapshot are
   treated as untrusted input: absolute paths, `..` and symlink tricks are
   rejected.
3. **A chunk is what its digest says it is.** Verified on restore, always.
4. **An interrupted operation is safe.** Partial uploads are not referenced,
   partial snapshots are cleaned up, partial blocks never get a final name.
5. **The server never receives the encryption key.**
6. **An older agent keeps working against a newer server.** The wire protocol is
   additive within a major version.
