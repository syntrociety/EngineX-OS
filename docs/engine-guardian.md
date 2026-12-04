# Engine Guardian (Engine OS 5.0.4 / schema 3.0.2)

`engine-guardian` uses the pure Go `modernc.org/sqlite` driver. It does not require
CGO or a device-side SQLite executable. Firmware findings are documented in
`re-report/FIRMWARE-BUGS-AND-DEBLOAT.md` and `re-report/ENGINE-OS-KNOWN-BUGS.md`;
binary layouts come from section 7 of `re-report/ENGINE-5.0.4-ANALYSIS.md`.

## Build and use

```sh
go test ./... -v
GOOS=linux GOARCH=arm GOARM=7 CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o bin/enginex-suite ./cmd/enginex-suite
bash -n rootfs-overlay/usr/local/bin/enginex-debloat

engine-guardian --heal-mount /media/USB
engine-guardian --heal-mount /media/USB --max-sessions 50
engine-guardian --status --heal-mount /media/USB
engine-guardian --status --mount-root /media
```

Commands emit a JSON array and return nonzero for a failed library.
`--status` always opens databases read-only and does not repair anything.
Without `--heal-mount`, `--status` discovers libraries at most two levels under
`--mount-root` and never walks audio directories.

Every heal (`--heal-mount` without `--status`, with or without `--data-only`)
also writes exactly one line to stderr, whether it changed anything or not:

```text
engine-guardian: heal "/media/USB": ok in 1.84s of 17s (data-only); queued-edits: applied=0 (3ms); reserve: fixed=0; paths: normalized=0 remaining=0 dropbox=0 dropbox-remaining=0 (12ms); library: playlists=0 entities=0 waveforms=0 loops=0 artwork-resized=0 reanalysis-pending=0 (640ms); artwork: reconciled=0 resized=0 orphans=0 (20ms); overviews: migrated=0 (1ms); history: cleaned=0 compacted=false pruned=false playlists=0 entities=0 waveforms=0 loops=0 artwork-resized=0 artwork-reconciled=0 (210ms); mp3-grids: corrected=0 unchanged=0 skipped=0 (5ms); deferred: none; changed=0; warnings=0
```

It names each step in the order it runs (queued Web Console edits, page
reserve, track paths, the `m.db` repairs with the playlists, artwork, RGB
overviews, the `hm.db` cleanup and repairs, the MP3 grid fix), with what the
step changed and how long it took. A step that did not run says why
(`not run (...)`), `deferred:` lists what a later mount still has to do and
why, and a failed heal says `failed (<error>)` in place of `ok`. The JSON
report is unchanged. On a deck the mount hook runs the heal as a child of
`edisksd`, before the volume becomes visible, so the line is in that unit's
journal: `journalctl -u edisksd -g "engine-guardian: heal"` (the journal is
kept in memory and starts empty after a reboot). No line means no heal ran:
the hook runs `rb-bridge` in its place on a volume with a rekordbox export,
skips a library it has marked as too large to heal inside the mount budget
(`edisksd-hook: Engine library too large to heal at mount, skipped on ...`),
and does not start a heal with less than one second of the budget left.

`--watch` is retired and exits at once. Healing a library while Engine has it
open races Engine's own writes; the edisksd mount hook repairs each volume
before Engine attaches. The unit in the player's read-only base `/etc` still
runs `--watch`, so the flag stays accepted.

## Repair behavior

- A quick integrity check and an explicit 3.0.2 schema check precede writes.
  Unknown schema versions produce an error; databases are never recreated.
  Each m.db/hm.db repair, trigger/index installation and cache refresh commits
  together; both databases receive the full repair suite. JSON repair counters
  combine both libraries.
  hm.db pruning is a separate transaction, followed by VACUUM only after deletion.
- Chains preserve surviving topology. Heads are visited by ascending ID;
  disconnected cycles start at their lowest ID. All rows survive. Playlist
  parent cycles/dangling parents are rooted at 0. Root title collisions gain a
  deterministic `[recovered ID-N]` suffix. NULL tails become 0. Existing sibling
  uniqueness constraints stay enabled; temporary NULL links are transactional.
- `MaterializedPlaylistPath` stores paths, parent/next pointers and positions.
  `PlaylistPath` transparently reads it while clean. O(1) dirty triggers detect
  edits; an ordered live traversal serves current paths until the next refresh (the original GROUP_CONCAT order is also unstable).
  The original vendor view is retained as `GuardianOriginalPlaylistPath` for
  inspection. Cache positions use breadth-first depth and linked sibling order.
- qCompress parsing checks the declared length, zlib checksum, trailing data and
  a 32 MiB decode budget. Invalid overview blobs receive a 3099-byte, three-channel
  placeholder with 1024 logical bins and one extra bin. This is not a waveform
  derived from the audio. `GuardianReanalysis(trackId,field,reason)` records
  fields needing actual device-side analysis; no WaveformBuilder is invoked by
  this standalone tool. `reanalysis_pending` counts queued fields. Unknown
  track/beat formats are preserved and queued. Cues and beatData are never
  overwritten, and isAnalyzed's undocumented bit mask is never guessed.
- Loop slots use the documented uncompressed mixed-endian format. The adjusted
  beatgrid takes precedence, with piecewise interpolation across tempo changes.
  There is no stored beat-count field: only loops starting within about 1 ms of
  a beat boundary, and whose durations fit a 1/128-beat grid within that tolerance,
  are reanchored. All labels, colors, flags and unset slots survive. Unknown
  layouts and free loops are preserved. Playback-time phase accumulation inside
  the closed-source Engine executable cannot be changed by this database tool.
- Artwork reconciliation aligns both `AlbumArt` blobs and post-5.0 external
  `Engine Library/Artwork/<base64url(hash)>.jpg` files with Engine 5.3.0's
  `IFNULL(AlbumArt.albumArt, GET_ALBUM_ART(AlbumArt.hash))` read path. Any
  artwork larger than 1024 pixels on either axis or 1 MiB (including external
  files below 256 KiB and PNG/GIF payloads stored with a `.jpg` extension) is
  converted to JPEG within 512x512, maintaining aspect ratio and compositing
  alpha over white. Existing `AlbumArt.hash` values on resized DB blobs are
  preserved for bridge deduplication; empty non-NULL `AlbumArt.albumArt`
  (`X''`) is normalized to `NULL`; legacy 40-char hex `TEXT` hashes are
  upgraded to 20-byte `BLOB` hashes once the external JPEG exists; invalid
  numeric hashes that cause `GET_ALBUM_ART` to throw are recovered from
  populated blobs or embedded audio tags (or cleared to `NULL` if
  unrecoverable). Missing or zero-byte external files are reconstructed
  atomically from `AlbumArt.albumArt` or referenced tracks' embedded audio tags
  under the mount timeout budget. The stock `id=1` `NULL` sentinel and
  `image://streaming/` / `image://fileart/` URI rows are preserved. Corrupt
  images, symlinks, and images exceeding the 36-megapixel (`<= 32 MiB`) decode
  budget are preserved with warnings. Dangling `albumArtId` references become
  `NULL`, preserving `albumArtSourceHash`. In `--data-only` mount mode, DB blob
  resizing streams rows one at a time and stops cleanly when the mount deadline
  expires, deferring remaining covers to the next mount.
- History supports listId/historylistId references and recognized session date
  columns, with descending ID as a fallback/tiebreaker. An explicit full heal
  retains the newest 50 visible sessions by default (sessions deleted on the
  deck, `isDeleted`, do not count and are removed) and removes any unreferenced
  `Track`, `PerformanceData` and `AlbumArt` rows; the mount hook's `--data-only`
  heal never deletes visible sessions (`isDeleted=0`) and never alters `hm.db`'s
  schema or adds `sqlite_stat1`, while safely removing soft-deleted
  `Historylist` tombstones (`isDeleted!=0`), dangling `HistorylistEntity` rows,
  and orphan `Track`/`PerformanceData`/`AlbumArt` rows (preserving an empty
  `id=1` sentinel) and compacting freed space within the mount budget and disk
  headroom.
  The layout matches Engine 5.3.0's `hm.db` (`Historylist.id/startTime`,
  `HistorylistEntity.listId/trackId`). Tracks referenced by any independent trackId table, including
  playlists/preparation lists, survive with their PerformanceData. Unsupported
  history structures fail before deletions. The supplied reports lack the full
  hm.db DDL, so tests cover explicit supported fixtures rather than claim a
  verification against an unavailable real history database.
- Read-only media is inspected without repair. Pending WAL/journal data requires
  recovery on writable media first; immutable reads never silently ignore it.
  Explicit full-heal tuning sets `synchronous=FULL`, `mmap_size=128 MiB` and
  `temp_store=MEMORY` without forcing `journal_mode=WAL`; mount-hook
  `--data-only` repairs also explicitly enforce `PRAGMA synchronous=FULL`
  (matching SQLite's rollback-journal default) without running `PRAGMA optimize`
  (so `sqlite_stat1` is never added). No journal tuning is attempted on
  read-only media.
- Crash-safe rolling snapshots live under `/.enginex-backup/db/` using unique,
  non-colliding generation files (`m.db.gen-<N>`, allocated above both manifest
  and on-disk generation numbers) published atomically via `m.db.meta` (which
  tracks `current`, `previous`, `populated`, and `min_auto_restore_gen`, with
  backward compatibility for legacy single-file `m.db` snapshots). Manifest
  read or parse failures (such as `EISDIR` / `EIO`) are distinguished from
  absence so existing committed generations and staged restores are never
  overwritten or discarded on I/O errors. Unchanged healthy mounts verify live
  `Information.uuid` alongside the 100-byte SQLite header and grid markers
  before fast-skipping (reusing the live UUID, header, and manifest already
  validated under the mount's volume lock and reading the 100-byte header
  in-process under kernel-verified Linux OFD locking to avoid duplicate
  `PRAGMA quick_check`, duplicate SQLite opens, and per-mount `/bin/sh` + `dd`
  forks; on the 35.6 MB padded warm unchanged-insert fixture this measures
  `36,725,569 B` `rchar` (`-7,477 B` vs base `36,733,046 B`, `16.95 ms` vs
  `19.97 ms`), and on the 20,000-track fixture `12,150,214 B` `rchar`
  (`-7,189 B` vs base `12,157,403 B`, `787.50 ms` vs `800.30 ms`) — warm
  process `rchar`, not a physical USB timing guarantee). Tight data-only mount budgets (`< 250 ms` remaining) defer
  snapshot manifest and pre-check work past the bounded resumable NFD/Dropbox
  track pass so short mount windows still make forward progress. The check is
  put off, never skipped: after the pass the same integrity and logical-collapse
  check runs and restores from the verified snapshot, and a mount with no budget
  left for it is reported deferred, not ready. A mount is ready only when that
  comparison concluded on the library as it is when the mount decides, and a
  mount whose comparison did not conclude (the budget ended, or the snapshot
  manifest, the header or the rows cannot be read) is deferred whatever path it
  returned on. The comparison reads the library's rows through SQLite, not its
  header: UUID, file size and change counter do not say what a library
  contains (another copy with as many commits shares them, and a commit that
  sits in the WAL does not move the header). One row lookup in `Playlist` and
  `PlaylistEntity` rules a collapse out on every insert; only a library that
  has neither is counted. A library that is a restorable collapse of its
  verified snapshot by the end of the mount is deferred too and is not
  snapshotted, also when its snapshot could not be read in the time that was
  left; the next mount restores it first. Whether lost tracks were deleted is
  read from their audio files, and a lookup has three answers: the file is
  there, the file system looked and says it is not (`ENOENT`, `ENOTDIR`), or
  the lookup failed. A failed lookup (an I/O error, a refused access, any
  other error) is never counted as a deletion: recordings that were seen can
  still restore the library (3 in 4 of those sampled), and otherwise the
  mount is deferred, the snapshot step publishes nothing and the deletion
  fence does not move, so automatic restore stays available. Only the
  mount's check restores; the snapshot step restores nothing, so after any
  failed lookup it defers the mount whatever the other lookups found. Such a
  mount stays deferred on every insert for as long as the lookups fail.
  A connection reads the file it opened, not what is at the library's path
  later: when another file is renamed into place while the mount works, the
  mount's check and repairs were the old file's. So before its last look the
  mount compares the file at the path with the one it opened (device and
  inode, which cannot pass to another file while the mount holds its own
  open) and is deferred when they differ. The snapshot step runs after the
  connection is closed and relies on no inode numbers or mount row hints: it
  opens and counts the file at the path itself, is deferred on any pending
  WAL/journal, unreadable/corrupt file, unreadable manifest, or collapse the
  check would have restored, and publishes a copy only after verifying on the
  copy itself (`verifyCopiedSnapshot`) that neither the live path nor the copy
  has a pending WAL/journal, that the live library header still matches, that
  the copy matches the counted library's byte
  size, page size and page count, zero page reserve, and file change counter,
  and that it passes `PRAGMA quick_check` with the exact counted schema, UUID,
  and row counts; on any mismatch or copy error it removes the temporary copy,
  defers the mount with the reason, and never moves the deletion fence. After
  `writeSnapshotManifestAtomic` persists the verified generation (and fence, if
  any), it re-checks the live library's journal and header once more and defers
  the mount on a mismatch while keeping the already-verified generation intact. A
  file put in place after the snapshot step is the next mount's. The
  JSON carries `"deferred": true` and `"library_check": "<why it was not
  compared>"` for such a mount, with exit code 0 and `"healthy": true` as
  before; a ready mount has neither key. Intact
  unrecognized or future schemas are preserved unchanged, operational read
  errors are returned unchanged, and snapshots never overwrite a live database
  whose readable UUID differs. After a confirmed user track or playlist
  deletion, older generations are fenced via `min_auto_restore_gen` so low free
  space or an unavailable current generation never resurrects deleted tracks
  automatically and instead returns an explicit recovery error naming retained
  older generations.
- Quarantine and recovery durability: before copying or removing any damaged
  file, backup parent directories (`mount` root and `/.enginex-backup`) are
  synced on every durable write and retry even when the directories already
  exist in cache, so an earlier directory-sync `EIO` cannot bypass the barrier
  on the next mount. Quarantine copies damaged databases and SQLite journals
  together with a durable `.quarantine.json` record, syncs the quarantine
  directory, and syncs `Database2` before unlinking any live sidecar. Verified
  restores hold the R13 volume lock, directory lock, readable inode pin, and
  exclusive SQLite lock (`FileControlPersistWAL` + `rbstate.RetireReplaced`),
  repeat the live authorization check (inode identity, schema version, UUID,
  change counter, schema cookie, and SHA-256 digest) under that exclusive hold
  before unlinking sidecars or renaming so any late committed stock/peer write
  (including schema upgrades or schema-3 edits) is preserved rather than
  discarded, persist a durable `restore.pending` record bound to the authorizing
  live state across `.m.db.restore.tmp` -> `m.db` replacement and MP3 grid
  stamp/cursor reconciliation, never downgrade an intact newer schema on
  restart, and honor context cancellation throughout both recovery and reserve
  rebuilds before touching the live database.
- On mount, `engine-guardian --heal-mount` holds the R13 volume lock once per
  mount, recovers/heals the database first, then replays queued Web Console
  edits (`enginex-pending.json`), then runs MP3 beat-grid migration
  (reconciling `.enginex-mp3-grid-stamp` / cursor when restoring an earlier
  generation or resuming after an interrupted swap), and publishes the verified
  snapshot only after those steps complete.
- Missing live `m.db` boundary: `dbhealer` / `engine-guardian --heal-mount`
  recovers a missing `m.db` when `Engine Library/Database2` already exists on a
  writable volume and a verified snapshot exists in `/.enginex-backup/db/`
  (never creating a database on an unrelated empty drive without a verified
  snapshot). `edisksd-hook`'s automatic pre-mount trigger still gates on an
  existing `Engine Library/Database2/m.db` filename on non-rekordbox Engine
  drives, so a stock-unlinked missing `m.db` requires an explicit
  `engine-guardian --heal-mount` invocation.

## Overlay integration

Copy the overlay into a **writable staging root**, install the ARM binary as
`usr/local/bin/engine-guardian`, then run:

```sh
sh rootfs-overlay/usr/local/bin/enginex-debloat --root /path/to/staging-root
```

This patches the original engine/prerequisite scripts, fixes `shift1`, disables
explicit automatic `az01-update --erase-data` calls, installs the cleanup link,
limits core dumps and volatile journal size, and adds telemetry hosts entries.
It preserves existing hosts entries and does not erase downloads or stems.
Persistent downloaded music should live under `/media/enginex-sd-cache/Downloads`;
the vendor's remaining encryption/storage behavior is not replaced here.

The overlay enables both systemd units through relative wants links. The engine
drop-in runs runtime tuning before startup, and `enginex-debloat.service` repeats
it after the vendor prerequisites. Runtime mode never rewrites the rootfs.
IRQs and their threads keep the placement stock gives them (#298), and guardian runs with
idle CPU/I/O scheduling on CPU 3. Missing hardware utilities are tolerated;
gigabit negotiation failure falls back to 100 Mbps. Wi-Fi keeps the stock kernel
power-saving default (`power_save on`); `stream-sync` persists per-interface ARP
isolation (`arp_announce=2`, `arp_ignore=1`) across `wlan0` down/up cycles and
driver/SDIO interface resets without changing network manager ownership.

Hosts entries block known inmusicbrands.com/PostHog endpoints. The staged
`dnsmasq.d` file additionally blocks subdomains **only on images actually using
dnsmasq**; installing this file does not change the resolver or start dnsmasq.
Disabling core dumps avoids the vendor crash-upload path; it does not replace
all Reporter call sites in the proprietary binary.

Tests execute the offline patcher twice against a fake root and execute its
runtime block against redirected fake proc files and mocked hardware commands,
including Ethernet fallback and audio scheduling. No hardware/firmware tree is
accessed. Actual SC5000 hardware timing and UI playback need device validation.
