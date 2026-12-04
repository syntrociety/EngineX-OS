package dbhealer

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/Cd1s/EngineX-OS/pkg/rbstate"
)

const (
	snapshotRelDir        = ".enginex-backup/db"
	snapshotMinBudget     = 2 * time.Second
	defaultMinFreeSpace   = uint64(64 << 20)
	logicalCollapseSample = 16
	mp3GridStampFile      = ".enginex-mp3-grid-stamp"
	mp3GridCursorFile     = ".enginex-mp3-grid-cursor"
	restorePendingFile    = "restore.pending"
)

var (
	errDatabaseCorrupt              = errors.New("database corrupt")
	errUnsupportedSchema            = errors.New("unsupported library schema")
	errSnapshotManifestCorrupt      = errors.New("corrupt snapshot manifest")
	errAutoRestoreBlockedByDeletion = errors.New("automatic snapshot restore blocked after confirmed deletion")
	errRestoreLiveChanged           = errors.New("live database changed before snapshot restore")

	snapshotMinFreeBytes = defaultMinFreeSpace
	statfsFreeBytesFn    = statfsFreeBytes
	snapshotNowFn        = func() time.Time { return time.Now().UTC() }
	syncDirFn            = syncDir
	// statTrackAudioFn looks up the audio file of a track. A variable so a test can make
	// the lookup fail.
	statTrackAudioFn = os.Stat
)

type dbSnapshotMeta struct {
	Generation       uint64 `json:"generation,omitempty"`
	File             string `json:"file,omitempty"`
	UUID             string `json:"uuid"`
	Size             int64  `json:"size"`
	ChangeCounter    uint32 `json:"change_counter"`
	SHA256           string `json:"sha256"`
	Tracks           int64  `json:"tracks"`
	Playlists        int64  `json:"playlists"`
	PlaylistEntities int64  `json:"playlist_entities"`
	MP3GridStamp     string `json:"mp3_grid_stamp,omitempty"`
	MP3GridCursor    string `json:"mp3_grid_cursor,omitempty"`
	SavedAt          string `json:"saved_at"`
}

type dbSnapshotManifest struct {
	Version           int             `json:"version"`
	NextGen           uint64          `json:"next_gen"`
	MinAutoRestoreGen uint64          `json:"min_auto_restore_gen,omitempty"`
	DeletionFenceUUID string          `json:"deletion_fence_uuid,omitempty"`
	Current           *dbSnapshotMeta `json:"current,omitempty"`
	Previous          *dbSnapshotMeta `json:"previous,omitempty"`
	Populated         *dbSnapshotMeta `json:"populated,omitempty"`
}

type liveAuthState struct {
	Exists        bool   `json:"exists"`
	Size          int64  `json:"size,omitempty"`
	ChangeCounter uint32 `json:"change_counter,omitempty"`
	SchemaCookie  uint32 `json:"schema_cookie,omitempty"`
	MagicOK       bool   `json:"magic_ok,omitempty"`
	UUID          string `json:"uuid,omitempty"`
	SchemaMajor   int    `json:"schema_major,omitempty"`
	SchemaMinor   int    `json:"schema_minor,omitempty"`
	SchemaPatch   int    `json:"schema_patch,omitempty"`
	SHA256        string `json:"sha256,omitempty"`
	Corrupt       bool   `json:"corrupt,omitempty"`
}

type dbRestorePending struct {
	Version         int            `json:"version"`
	Target          dbSnapshotMeta `json:"target"`
	AuthorizingLive liveAuthState  `json:"authorizing_live"`
	Reason          string         `json:"reason,omitempty"`
	CreatedAt       string         `json:"created_at,omitempty"`
}

type quarantineRecord struct {
	Version   int      `json:"version"`
	TargetDir string   `json:"target_dir"`
	BaseName  string   `json:"base_name"`
	Files     []string `json:"files"`
	Stage     string   `json:"stage"`
	CreatedAt string   `json:"created_at"`
}

type mainDBStats struct {
	UUID             string
	Tracks           int64
	Playlists        int64
	PlaylistEntities int64
}

type liveInspectResult struct {
	Exists                    bool
	Size                      int64
	ChangeCounter             uint32
	SchemaCookie              uint32
	MagicOK                   bool
	Corrupt                   bool
	Intact                    bool
	SupportedSchema           bool
	FutureOrUnsupportedSchema bool
	UUID                      string
	SchemaMajor               int
	SchemaMinor               int
	SchemaPatch               int
}

func snapshotDir(mount string) string {
	return filepath.Join(mount, ".enginex-backup", "db")
}

func snapshotMainPath(mount string) string {
	return filepath.Join(snapshotDir(mount), "m.db")
}

func snapshotMetaPath(mount string) string {
	return filepath.Join(snapshotDir(mount), "m.db.meta")
}

func restorePendingPath(mount string) string {
	return filepath.Join(snapshotDir(mount), restorePendingFile)
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	err = d.Sync()
	closeErr := d.Close()
	if err != nil {
		return err
	}
	return closeErr
}

// ensureSnapshotDirSynced creates /.enginex-backup and /.enginex-backup/db
// step by step, fsyncing each parent directory all the way up through the
// mount root before returning. Existing directories still re-sync their parent
// so a retry after an earlier directory-sync failure that left mkdir visible
// never skips the durability barrier before unlinking live files.
func ensureSnapshotDirSynced(mount string) (string, error) {
	mountClean := filepath.Clean(mount)
	parent := filepath.Join(mountClean, ".enginex-backup")
	base := filepath.Join(parent, "db")
	for _, step := range []struct {
		parent string
		child  string
		label  string
	}{
		{mountClean, parent, "mount root"},
		{parent, base, "backup parent dir"},
	} {
		st, err := os.Stat(step.child)
		if err == nil {
			if !st.IsDir() {
				return "", &os.PathError{Op: "mkdir", Path: step.child, Err: syscall.ENOTDIR}
			}
		} else if errors.Is(err, os.ErrNotExist) {
			if err := os.Mkdir(step.child, 0o755); err != nil && !errors.Is(err, os.ErrExist) {
				return "", err
			}
		} else {
			return "", err
		}
		if err := syncDirFn(step.parent); err != nil {
			return "", fmt.Errorf("sync %s: %w", step.label, err)
		}
	}
	return base, nil
}

func statfsFreeBytes(path string) (uint64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, err
	}
	if st.Bsize <= 0 {
		return 0, nil
	}
	return st.Bavail * uint64(st.Bsize), nil
}

// readSQLiteHeader inspects the 100-byte SQLite header, returning file size
// and the big-endian file change counter (bytes 24..27). ok is false for
// empty, truncated, or non-SQLite files. Operational read errors are returned
// unchanged rather than disguised as header corruption.
func readSQLiteHeader(path string) (size int64, changeCounter uint32, ok bool, err error) {
	size, changeCounter, _, ok, err = readSQLiteHeaderExtended(path)
	return size, changeCounter, ok, err
}

func readSQLiteHeaderExtended(path string) (size int64, changeCounter uint32, schemaCookie uint32, ok bool, err error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, 0, 0, false, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return 0, 0, 0, false, err
	}
	if info.IsDir() {
		return 0, 0, 0, false, &os.PathError{Op: "read", Path: path, Err: syscall.EISDIR}
	}
	size = info.Size()
	if size < 100 {
		return size, 0, 0, false, nil
	}
	var h [100]byte
	if _, err := io.ReadFull(f, h[:]); err != nil {
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return size, 0, 0, false, nil
		}
		return size, 0, 0, false, err
	}
	if !bytes.HasPrefix(h[:], sqliteMagic) {
		return size, 0, 0, false, nil
	}
	return size, binary.BigEndian.Uint32(h[24:28]), binary.BigEndian.Uint32(h[40:44]), true, nil
}

func pendingJournalWhy(path string) string {
	for _, suffix := range []string{"-journal", "-wal"} {
		st, err := os.Stat(path + suffix)
		switch {
		case err == nil && st.Size() > 0:
			return fmt.Sprintf("the library has a pending %s", suffix)
		case err != nil && !errors.Is(err, os.ErrNotExist):
			return fmt.Sprintf("the library's %s state cannot be read (%v)", suffix, err)
		}
	}
	return ""
}

func hasPendingJournal(path string) bool {
	return pendingJournalWhy(path) != ""
}

type snapshotHeader struct {
	size          int64
	pageSize      int64
	pages         int64
	changeCounter uint32
}

type countedLibrary struct {
	hdr   snapshotHeader
	stats mainDBStats
}

func readSnapshotHeader(path string) (snapshotHeader, string) {
	f, err := os.Open(path)
	if err != nil {
		return snapshotHeader{}, fmt.Sprintf("the library file cannot be read (%v)", err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return snapshotHeader{}, fmt.Sprintf("the library file cannot be inspected (%v)", err)
	}
	if !info.Mode().IsRegular() {
		return snapshotHeader{}, "the library file is not a regular file"
	}
	size := info.Size()
	if size < 100 {
		return snapshotHeader{}, fmt.Sprintf("the library file is truncated (%d bytes)", size)
	}
	var h [100]byte
	if _, err := io.ReadFull(f, h[:]); err != nil {
		return snapshotHeader{}, fmt.Sprintf("the library header cannot be read (%v)", err)
	}
	if !bytes.HasPrefix(h[:], sqliteMagic) {
		return snapshotHeader{}, "the library header is not valid SQLite"
	}
	rawPageSize := binary.BigEndian.Uint16(h[16:18])
	var pageSize int64
	if rawPageSize == 1 {
		pageSize = 65536
	} else {
		pageSize = int64(rawPageSize)
	}
	if pageSize < 512 || pageSize > 65536 || (pageSize&(pageSize-1)) != 0 {
		return snapshotHeader{}, fmt.Sprintf("the library has invalid SQLite page size %d", pageSize)
	}
	if size < pageSize || size%pageSize != 0 {
		return snapshotHeader{}, fmt.Sprintf("the library size %d is not a multiple of page size %d", size, pageSize)
	}
	if h[20] != 0 {
		return snapshotHeader{}, fmt.Sprintf("the library has non-zero page reserve %d", h[20])
	}
	pages := size / pageSize
	changeCounter := binary.BigEndian.Uint32(h[24:28])
	hdrPages := binary.BigEndian.Uint32(h[28:32])
	versionValidFor := binary.BigEndian.Uint32(h[92:96])
	if hdrPages != 0 && versionValidFor == changeCounter && int64(hdrPages) != pages {
		return snapshotHeader{}, fmt.Sprintf("the library header page count %d differs from file pages %d", hdrPages, pages)
	}
	return snapshotHeader{
		size:          size,
		pageSize:      pageSize,
		pages:         pages,
		changeCounter: changeCounter,
	}, ""
}

func isOperationalIOError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, syscall.EIO) ||
		errors.Is(err, syscall.EISDIR) ||
		errors.Is(err, syscall.ENOSPC) ||
		errors.Is(err, syscall.EROFS) ||
		errors.Is(err, os.ErrPermission) ||
		errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "disk i/o error") || strings.Contains(msg, "sqlite_ioerr")
}

func isSchemaError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, errUnsupportedSchema) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "unsupported library schema") ||
		strings.Contains(msg, "unsupported history schema") ||
		strings.Contains(msg, "ambiguous library identity") ||
		strings.Contains(msg, "missing library version")
}

func isStructuralCorruption(err error) bool {
	if err == nil {
		return false
	}
	if isSchemaError(err) ||
		errors.Is(err, os.ErrNotExist) ||
		errors.Is(err, os.ErrPermission) ||
		errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, errLibraryInUse) ||
		errors.Is(err, rbstate.ErrLocked) ||
		isSQLiteBusy(err) ||
		isOperationalIOError(err) {
		return false
	}
	if errors.Is(err, errDatabaseCorrupt) {
		return true
	}
	msg := strings.ToLower(err.Error())
	for _, needle := range []string{
		"database integrity:",
		"history integrity:",
		"file is not a database",
		"database disk image is malformed",
		"malformed",
		"corrupt",
	} {
		if strings.Contains(msg, needle) {
			return true
		}
	}
	return false
}

func readMainDBStats(ctx context.Context, db *sql.DB) (mainDBStats, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	var st mainDBStats
	if err := db.QueryRowContext(ctx, "SELECT COALESCE(uuid,'') FROM Information LIMIT 1").Scan(&st.UUID); err != nil {
		return st, err
	}
	if err := db.QueryRowContext(ctx, "SELECT count(*) FROM Track").Scan(&st.Tracks); err != nil {
		return st, err
	}
	if err := db.QueryRowContext(ctx, "SELECT count(*) FROM Playlist").Scan(&st.Playlists); err != nil {
		return st, err
	}
	if err := db.QueryRowContext(ctx, "SELECT count(*) FROM PlaylistEntity").Scan(&st.PlaylistEntities); err != nil {
		return st, err
	}
	return st, nil
}

func parseSnapshotGenNumber(name string) (uint64, bool) {
	if !strings.HasPrefix(name, "m.db.gen-") {
		return 0, false
	}
	rest := strings.TrimPrefix(name, "m.db.gen-")
	if rest == "" {
		return 0, false
	}
	n, err := strconv.ParseUint(rest, 10, 64)
	if err != nil {
		return 0, false
	}
	return n, true
}

func isSafeSnapshotFileName(name string) bool {
	if name == "" || filepath.Base(name) != name || strings.ContainsAny(name, `/\`) {
		return false
	}
	if name == "m.db" {
		return true
	}
	_, ok := parseSnapshotGenNumber(name)
	return ok
}

func maxExistingGenerationOnDisk(dir string) uint64 {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0
	}
	var maxGen uint64
	for _, e := range entries {
		name := e.Name()
		if n, ok := parseSnapshotGenNumber(name); ok && n > maxGen {
			maxGen = n
			continue
		}
		if strings.HasPrefix(name, ".m.db.gen-") && strings.HasSuffix(name, ".tmp") {
			trimmed := strings.TrimPrefix(name, ".")
			trimmed = strings.TrimSuffix(trimmed, ".tmp")
			if n, ok := parseSnapshotGenNumber(trimmed); ok && n > maxGen {
				maxGen = n
			}
		}
	}
	return maxGen
}

func validSnapshotMeta(m *dbSnapshotMeta) bool {
	if m == nil || m.UUID == "" || m.SHA256 == "" || m.Size < 100 {
		return false
	}
	if m.File == "" {
		m.File = "m.db"
	}
	return isSafeSnapshotFileName(m.File)
}

func cloneSnapshotMeta(m *dbSnapshotMeta) *dbSnapshotMeta {
	if m == nil {
		return nil
	}
	cp := *m
	return &cp
}

func maxManifestGen(m dbSnapshotManifest) uint64 {
	maxGen := uint64(0)
	for _, g := range []*dbSnapshotMeta{m.Current, m.Previous, m.Populated} {
		if g != nil {
			if g.Generation > maxGen {
				maxGen = g.Generation
			}
			if n, ok := parseSnapshotGenNumber(g.File); ok && n > maxGen {
				maxGen = n
			}
		}
	}
	if m.NextGen > 0 && m.NextGen-1 > maxGen {
		maxGen = m.NextGen - 1
	}
	return maxGen
}

// loadSnapshotManifest loads /.enginex-backup/db/m.db.meta.
// It distinguishes genuine absence (false, nil) from operational read errors
// such as EISDIR/EIO or malformed manifest payloads (false, err).
func loadSnapshotManifest(mount string) (dbSnapshotManifest, bool, error) {
	var manifest dbSnapshotManifest
	raw, err := os.ReadFile(snapshotMetaPath(mount))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return manifest, false, nil
		}
		return manifest, false, err
	}
	if err := json.Unmarshal(raw, &manifest); err == nil &&
		(manifest.Version >= 2 || manifest.Current != nil || manifest.Populated != nil || manifest.Previous != nil || manifest.MinAutoRestoreGen > 0) {
		if !validSnapshotMeta(manifest.Current) {
			manifest.Current = nil
		}
		if !validSnapshotMeta(manifest.Previous) {
			manifest.Previous = nil
		}
		if !validSnapshotMeta(manifest.Populated) {
			manifest.Populated = nil
		}
		if manifest.Current == nil && manifest.Previous == nil && manifest.Populated == nil && manifest.MinAutoRestoreGen == 0 {
			return manifest, false, fmt.Errorf("empty v2 snapshot manifest: %w", errSnapshotManifestCorrupt)
		}
		maxGen := maxManifestGen(manifest)
		if manifest.NextGen <= maxGen {
			manifest.NextGen = maxGen + 1
		}
		if manifest.NextGen == 0 {
			manifest.NextGen = 1
		}
		return manifest, true, nil
	}

	// Backward compatibility with legacy v1 single-file m.db snapshot manifests.
	var legacy dbSnapshotMeta
	if err := json.Unmarshal(raw, &legacy); err != nil {
		return manifest, false, fmt.Errorf("parse snapshot manifest: %w (%v)", errSnapshotManifestCorrupt, err)
	}
	if legacy.File == "" {
		legacy.File = "m.db"
	}
	if !validSnapshotMeta(&legacy) {
		return manifest, false, fmt.Errorf("invalid legacy snapshot manifest: %w", errSnapshotManifestCorrupt)
	}
	cur := legacy
	manifest = dbSnapshotManifest{
		Version: 1,
		NextGen: legacy.Generation + 1,
		Current: &cur,
	}
	if manifest.NextGen == 0 {
		manifest.NextGen = 1
	}
	if cur.Tracks > 0 || cur.Playlists > 0 {
		manifest.Populated = cloneSnapshotMeta(&cur)
	}
	return manifest, true, nil
}

func writeJSONAtomic(path string, v any, perm os.FileMode) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
	}
	if _, err := tmp.Write(raw); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	_ = os.Chmod(tmpPath, perm)
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}

func writeSnapshotManifestAtomic(mount string, manifest dbSnapshotManifest) error {
	raw, err := json.Marshal(manifest)
	if err != nil {
		return err
	}
	dir := snapshotDir(mount)
	tmpMeta := filepath.Join(dir, ".m.db.meta.tmp")
	f, err := os.OpenFile(tmpMeta, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	_, werr := f.Write(raw)
	serr := f.Sync()
	cerr := f.Close()
	if werr != nil || serr != nil || cerr != nil {
		_ = os.Remove(tmpMeta)
		if werr != nil {
			return werr
		}
		if serr != nil {
			return serr
		}
		return cerr
	}
	if err := os.Rename(tmpMeta, snapshotMetaPath(mount)); err != nil {
		_ = os.Remove(tmpMeta)
		return err
	}
	return syncDirFn(dir)
}

func loadSnapshotMeta(mount string) (dbSnapshotMeta, bool) {
	m, ok, err := loadSnapshotManifest(mount)
	if !ok || err != nil {
		return dbSnapshotMeta{}, false
	}
	if m.Current != nil {
		return *m.Current, true
	}
	if m.Populated != nil {
		return *m.Populated, true
	}
	if m.Previous != nil {
		return *m.Previous, true
	}
	return dbSnapshotMeta{}, false
}

func snapshotGenFilePath(mount string, meta dbSnapshotMeta) string {
	name := meta.File
	if name == "" {
		name = "m.db"
	}
	return filepath.Join(snapshotDir(mount), name)
}

func snapshotGenFilePresent(mount string, meta dbSnapshotMeta) bool {
	if !validSnapshotMeta(&meta) {
		return false
	}
	st, err := os.Stat(snapshotGenFilePath(mount, meta))
	return err == nil && st.Mode().IsRegular() && st.Size() == meta.Size
}

func isAutoRestoreEligible(m dbSnapshotManifest, meta dbSnapshotMeta) bool {
	if m.MinAutoRestoreGen == 0 {
		return true
	}
	if m.DeletionFenceUUID != "" && meta.UUID != "" && meta.UUID != m.DeletionFenceUUID {
		return true
	}
	return meta.Generation >= m.MinAutoRestoreGen
}

func readSmallMarker(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func currentMP3GridState(mount string) (stamp, cursor string) {
	dbDir := filepath.Join(mount, "Engine Library", "Database2")
	return readSmallMarker(filepath.Join(dbDir, mp3GridStampFile)),
		readSmallMarker(filepath.Join(dbDir, mp3GridCursorFile))
}

func mp3MarkerCorrectedCount(marker string) int {
	for _, field := range strings.Fields(marker) {
		if strings.HasPrefix(field, "corrected=") {
			n, err := strconv.Atoi(strings.TrimPrefix(field, "corrected="))
			if err == nil && n > 0 {
				return n
			}
		}
	}
	return 0
}

func writeSmallMarkerAtomic(path, content string) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".enginex-marker-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
	}
	if _, err := tmp.WriteString(content + "\n"); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	_ = os.Chmod(tmpPath, 0o644)
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}

// reconcileMP3GridStateAfterRestore ensures the on-disk MP3 grid completion
// stamp and resume cursor match the restored snapshot generation. Restoring a
// pre-stamp generation removes an obsolete stamp so FixMP3Grids repairs the
// restored library; restoring an already-stamped generation preserves its stamp
// so FixMP3Grids does not double-shift beat grids.
func reconcileMP3GridStateAfterRestore(dbDir string, meta dbSnapshotMeta) error {
	changed := false
	for _, item := range []struct {
		name string
		want string
	}{
		{mp3GridStampFile, strings.TrimSpace(meta.MP3GridStamp)},
		{mp3GridCursorFile, strings.TrimSpace(meta.MP3GridCursor)},
	} {
		p := filepath.Join(dbDir, item.name)
		cur := readSmallMarker(p)
		if cur == item.want {
			continue
		}
		if item.want == "" {
			if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		} else {
			if err := writeSmallMarkerAtomic(p, item.want); err != nil {
				return err
			}
		}
		changed = true
	}
	if changed {
		return syncDirFn(dbDir)
	}
	return nil
}

// reconcileStaleMP3GridMarkersForSnapshot catches an interrupted post-rename /
// pre-marker-reconciliation restart even when no restore.pending file exists:
// if live m.db is byte-identical (verified by SHA-256) to a manifest snapshot
// whose MP3 grid markers contradict a later stamp/cursor claiming grid edits
// were applied, reconcile the markers back to that snapshot's state before
// FixMP3Grids runs.
func reconcileStaleMP3GridMarkersForSnapshot(
	ctx context.Context,
	mount, livePath string,
	hdrSize int64,
	hdrCounter uint32,
	liveUUID string,
	manifest dbSnapshotManifest,
) error {
	if liveUUID == "" || hasPendingJournal(livePath) {
		return nil
	}
	curStamp, curCursor := currentMP3GridState(mount)
	var cands []*dbSnapshotMeta
	for _, c := range []*dbSnapshotMeta{manifest.Current, manifest.Previous, manifest.Populated} {
		if c == nil || c.UUID != liveUUID || c.Size != hdrSize || c.ChangeCounter != hdrCounter {
			continue
		}
		if c.MP3GridStamp == curStamp && c.MP3GridCursor == curCursor {
			continue
		}
		needReconcile := false
		if c.MP3GridStamp == "" && (mp3MarkerCorrectedCount(curStamp) > 0 || mp3MarkerCorrectedCount(curCursor) > 0) {
			needReconcile = true
		} else if c.MP3GridStamp != "" && curStamp != c.MP3GridStamp {
			needReconcile = true
		}
		if needReconcile {
			cands = append(cands, c)
		}
	}
	if len(cands) == 0 {
		return nil
	}
	sum, size, err := hashFileSHA256Context(ctx, livePath)
	if err != nil {
		return err
	}
	for _, c := range cands {
		if c.Size == size && c.SHA256 == sum {
			return reconcileMP3GridStateAfterRestore(filepath.Dir(livePath), *c)
		}
	}
	return nil
}

// isLogicalCollapse defines the strict threshold for automatic logical
// rollback of a live m.db (t/71200).
func isLogicalCollapse(prev dbSnapshotMeta, cur mainDBStats) bool {
	if prev.UUID == "" || prev.UUID != cur.UUID {
		return false
	}
	if prev.Playlists < 3 || prev.PlaylistEntities < 10 || prev.Tracks < 20 {
		return false
	}
	return cur.Playlists == 0 && cur.PlaylistEntities == 0 && cur.Tracks*2 <= prev.Tracks
}

// isRetentionProtectedDrop separates snapshot retention protection from the
// automatic rollback threshold so small libraries retain their populated
// backup when emptied or logically wiped while audio files remain on disk.
func isRetentionProtectedDrop(prev dbSnapshotMeta, cur mainDBStats) bool {
	if prev.UUID == "" || prev.UUID != cur.UUID {
		return false
	}
	if prev.Tracks == 0 && prev.Playlists == 0 {
		return false
	}
	if cur.Tracks == 0 && cur.Playlists == 0 {
		return true
	}
	return prev.Playlists > 0 && cur.Playlists == 0 && cur.PlaylistEntities == 0 && cur.Tracks*2 <= prev.Tracks
}

func hashReaderSHA256Context(ctx context.Context, r io.Reader) (string, int64, error) {
	if ctx != nil && ctx.Err() != nil {
		return "", 0, ctx.Err()
	}
	h := sha256.New()
	buf := make([]byte, 256*1024)
	var total int64
	for {
		if ctx != nil && ctx.Err() != nil {
			return "", 0, ctx.Err()
		}
		n, rerr := r.Read(buf)
		if n > 0 {
			_, _ = h.Write(buf[:n])
			total += int64(n)
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return "", 0, rerr
		}
	}
	return hex.EncodeToString(h.Sum(nil)), total, nil
}

func hashFileSHA256Context(ctx context.Context, path string) (string, int64, error) {
	if ctx != nil && ctx.Err() != nil {
		return "", 0, ctx.Err()
	}
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	return hashReaderSHA256Context(ctx, f)
}

func verifySnapshotFile(ctx context.Context, snapPath string, meta dbSnapshotMeta) error {
	if ctx == nil {
		ctx = context.Background()
	}
	sum, size, err := hashFileSHA256Context(ctx, snapPath)
	if err != nil {
		return err
	}
	if size != meta.Size || sum != meta.SHA256 {
		return fmt.Errorf("snapshot digest mismatch")
	}
	res, magicOK, err := reserveHeaderContext(ctx, snapPath)
	if err != nil || !magicOK || res != 0 {
		return fmt.Errorf("snapshot header invalid (reserve=%d ok=%v err=%v)", res, magicOK, err)
	}
	sdb, err := OpenContext(ctx, snapPath, true)
	if err != nil {
		return err
	}
	defer sdb.Close()
	var check string
	if err := sdb.QueryRowContext(ctx, "PRAGMA quick_check").Scan(&check); err != nil || check != "ok" {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("snapshot integrity failed: %q %v", check, err)
	}
	var major, minor, patch int
	if err := sdb.QueryRowContext(ctx, "SELECT schemaVersionMajor,schemaVersionMinor,schemaVersionPatch FROM Information LIMIT 1").Scan(&major, &minor, &patch); err != nil {
		return err
	}
	if !supportedSchema(major, minor, patch) {
		return fmt.Errorf("snapshot schema %d.%d.%d unsupported (supported %s)", major, minor, patch, supportedSchemas)
	}
	var snapUUID string
	if err := sdb.QueryRowContext(ctx, "SELECT COALESCE(uuid,'') FROM Information LIMIT 1").Scan(&snapUUID); err != nil {
		return err
	}
	if meta.UUID != "" && strings.TrimSpace(snapUUID) != meta.UUID {
		return fmt.Errorf("snapshot uuid mismatch (%q != %q)", snapUUID, meta.UUID)
	}
	return nil
}

func verifyGeneration(ctx context.Context, mount string, meta dbSnapshotMeta) (string, dbSnapshotMeta, error) {
	if !validSnapshotMeta(&meta) {
		return "", meta, fmt.Errorf("invalid snapshot metadata")
	}
	snapPath := snapshotGenFilePath(mount, meta)
	if err := verifySnapshotFile(ctx, snapPath, meta); err != nil {
		return "", meta, err
	}
	return snapPath, meta, nil
}

func verifySnapshotContext(ctx context.Context, mount string) (string, dbSnapshotMeta, error) {
	if ctx != nil && ctx.Err() != nil {
		return "", dbSnapshotMeta{}, ctx.Err()
	}
	m, ok, merr := loadSnapshotManifest(mount)
	if merr != nil {
		return "", dbSnapshotMeta{}, fmt.Errorf("read snapshot manifest: %w", merr)
	}
	if !ok {
		return "", dbSnapshotMeta{}, os.ErrNotExist
	}
	seen := map[string]bool{}
	var firstErr error
	var blockedManual []string
	for _, cand := range []*dbSnapshotMeta{m.Current, m.Previous, m.Populated} {
		if cand == nil || seen[cand.File] {
			continue
		}
		seen[cand.File] = true
		if !isAutoRestoreEligible(m, *cand) {
			blockedManual = append(blockedManual, fmt.Sprintf("%s (%d tracks, %d playlists)", cand.File, cand.Tracks, cand.Playlists))
			continue
		}
		snapPath, verified, err := verifyGeneration(ctx, mount, *cand)
		if err == nil {
			return snapPath, verified, nil
		}
		if ctx != nil && ctx.Err() != nil {
			return "", dbSnapshotMeta{}, ctx.Err()
		}
		if firstErr == nil {
			firstErr = err
		}
	}
	if len(blockedManual) > 0 {
		if firstErr != nil {
			return "", dbSnapshotMeta{}, fmt.Errorf(
				"%w: current post-deletion snapshot unavailable (%v); older generation(s) [%s] retained for explicit manual recovery only",
				errAutoRestoreBlockedByDeletion, firstErr, strings.Join(blockedManual, ", "),
			)
		}
		return "", dbSnapshotMeta{}, fmt.Errorf(
			"%w: no post-deletion snapshot available; older generation(s) [%s] retained for explicit manual recovery only",
			errAutoRestoreBlockedByDeletion, strings.Join(blockedManual, ", "),
		)
	}
	if firstErr == nil {
		firstErr = os.ErrNotExist
	}
	return "", dbSnapshotMeta{}, firstErr
}

func verifySnapshot(mount string) (string, dbSnapshotMeta, error) {
	return verifySnapshotContext(context.Background(), mount)
}

// readLiveUUIDIfReadable inspects a live m.db read-only without mutating it or
// replaying journals. If the file has a readable non-empty Information.uuid it
// returns (uuid, true, nil). Operational read errors and context cancellation
// are returned as errors so recovery never overwrites a database on I/O failure.
func readLiveUUIDIfReadable(ctx context.Context, path string) (string, bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return "", false, err
	}
	_, _, magicOK, herr := readSQLiteHeader(path)
	if errors.Is(herr, os.ErrNotExist) {
		return "", false, nil
	}
	if herr != nil {
		return "", false, herr
	}
	if !magicOK {
		return "", false, nil
	}
	db, err := openImmutableRO(ctx, path)
	if err != nil {
		if ctx.Err() != nil || isOperationalIOError(err) {
			return "", false, err
		}
		return "", false, nil
	}
	defer db.Close()
	var u string
	if err := db.QueryRowContext(ctx, "SELECT COALESCE(uuid,'') FROM Information LIMIT 1").Scan(&u); err != nil {
		if ctx.Err() != nil {
			return "", false, ctx.Err()
		}
		if isOperationalIOError(err) {
			return "", false, err
		}
		return "", false, nil
	}
	u = strings.TrimSpace(u)
	if u == "" {
		return "", false, nil
	}
	return u, true, nil
}

// inspectLiveDBState inspects livePath strictly read-only (immutable, no
// journal writes) to determine whether it is missing, structurally corrupt,
// an intact unsupported/future schema, or an intact 3.0.2/3.0.3 library.
func inspectLiveDBState(ctx context.Context, path string) (liveInspectResult, error) {
	var res liveInspectResult
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return res, err
	}
	size, counter, cookie, magicOK, herr := readSQLiteHeaderExtended(path)
	if errors.Is(herr, os.ErrNotExist) {
		return res, nil
	}
	if herr != nil {
		return res, herr
	}
	res.Exists = true
	res.Size = size
	res.ChangeCounter = counter
	res.SchemaCookie = cookie
	res.MagicOK = magicOK
	if !magicOK {
		res.Corrupt = true
		return res, nil
	}
	db, err := openImmutableRO(ctx, path)
	if err != nil {
		if ctx.Err() != nil || isOperationalIOError(err) {
			return res, err
		}
		res.Corrupt = true
		return res, nil
	}
	defer db.Close()

	// Best-effort UUID read even if later pages are corrupt.
	var u string
	if err := db.QueryRowContext(ctx, "SELECT COALESCE(uuid,'') FROM Information LIMIT 1").Scan(&u); err == nil {
		res.UUID = strings.TrimSpace(u)
	} else if ctx.Err() != nil || isOperationalIOError(err) {
		return res, err
	}

	var check string
	if err := db.QueryRowContext(ctx, "PRAGMA quick_check").Scan(&check); err != nil {
		if ctx.Err() != nil || isOperationalIOError(err) {
			return res, err
		}
		res.Corrupt = true
		return res, nil
	}
	if check != "ok" {
		res.Corrupt = true
		return res, nil
	}
	res.Intact = true
	major, minor, patch, serr := checkSchemaVersionQuerier(ctx, db)
	if serr != nil {
		if ctx.Err() != nil || isOperationalIOError(serr) {
			return res, serr
		}
		res.FutureOrUnsupportedSchema = true
		return res, nil
	}
	res.SupportedSchema = true
	res.SchemaMajor = major
	res.SchemaMinor = minor
	res.SchemaPatch = patch
	return res, nil
}

func captureAuthorizingLiveState(ctx context.Context, path string) (liveAuthState, liveInspectResult, error) {
	var auth liveAuthState
	info, err := inspectLiveDBState(ctx, path)
	if err != nil {
		return auth, info, err
	}
	auth.Exists = info.Exists
	auth.Size = info.Size
	auth.ChangeCounter = info.ChangeCounter
	auth.SchemaCookie = info.SchemaCookie
	auth.MagicOK = info.MagicOK
	auth.UUID = info.UUID
	auth.SchemaMajor = info.SchemaMajor
	auth.SchemaMinor = info.SchemaMinor
	auth.SchemaPatch = info.SchemaPatch
	auth.Corrupt = info.Corrupt
	if info.Exists && info.Intact {
		sum, size, herr := hashFileSHA256Context(ctx, path)
		if herr != nil {
			return auth, info, herr
		}
		auth.Size = size
		auth.SHA256 = sum
	}
	return auth, info, nil
}

// supportedSchemas mirrors enginedb.SupportedSchemas (dbhealer cannot import enginedb:
// enginedb's tests import dbhealer). 3.0.3 is Engine 5.4's: 3.0.2 plus OfflineStreamingMetadata.
const supportedSchemas = "3.0.2, 3.0.3"

// supportedSchema is enginedb.SupportedSchema: anything but 3.0.2 and 3.0.3 stays refused.
func supportedSchema(major, minor, patch int) bool {
	return major == 3 && minor == 0 && (patch == 2 || patch == 3)
}

// checkSchemaVersion probes the Information table layout and version after
// integrity has been confirmed. Intact databases with unknown or future schemas
// return errUnsupportedSchema; operational I/O or cancellation errors are
// returned unchanged.
func checkSchemaVersion(ctx context.Context, db *sql.DB) error {
	_, _, _, err := checkSchemaVersionQuerier(ctx, db)
	return err
}

func checkSchemaVersionQuerier(ctx context.Context, q sqlQuerier) (major, minor, patch int, err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	var hasInfo int
	if err := q.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_master WHERE type='table' AND name='Information'").Scan(&hasInfo); err != nil {
		return 0, 0, 0, err
	}
	if hasInfo == 0 {
		return 0, 0, 0, fmt.Errorf("%w: Information table not found", errUnsupportedSchema)
	}
	rows, err := q.QueryContext(ctx, `PRAGMA table_info("Information")`)
	if err != nil {
		return 0, 0, 0, err
	}
	cols := map[string]bool{}
	for rows.Next() {
		var cid, notnull, pk int
		var name, kind string
		var def any
		if serr := rows.Scan(&cid, &name, &kind, &notnull, &def, &pk); serr != nil {
			_ = rows.Close()
			return 0, 0, 0, serr
		}
		cols[strings.ToLower(name)] = true
	}
	if rerr := rows.Err(); rerr != nil {
		_ = rows.Close()
		return 0, 0, 0, rerr
	}
	_ = rows.Close()
	for _, want := range []string{"schemaversionmajor", "schemaversionminor", "schemaversionpatch"} {
		if !cols[want] {
			return 0, 0, 0, fmt.Errorf("%w: Information table lacks %s", errUnsupportedSchema, want)
		}
	}
	if err := q.QueryRowContext(ctx, "SELECT schemaVersionMajor,schemaVersionMinor,schemaVersionPatch FROM Information LIMIT 1").Scan(&major, &minor, &patch); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, 0, 0, fmt.Errorf("%w: Information table is empty", errUnsupportedSchema)
		}
		return 0, 0, 0, err
	}
	if !supportedSchema(major, minor, patch) {
		return major, minor, patch, fmt.Errorf("%w %d.%d.%d (supported %s)", errUnsupportedSchema, major, minor, patch, supportedSchemas)
	}
	return major, minor, patch, nil
}

// audioLookup is what looking up a track's audio file said.
type audioLookup int

const (
	audioPresent audioLookup = iota // a regular file is there
	audioGone                       // the file system answered: it is not there
	audioUnknown                    // the lookup failed, which is no answer
)

// lookUpTrackAudio looks up the audio file of a track. "Not there" is only what the file
// system answered after looking: the name does not exist (ENOENT), or a folder on the way
// to it is not a folder (ENOTDIR). Every other error is no answer, an I/O error and a
// refused access among them: the recording may well be there (#336 S4). That includes a
// name the file system refuses outright (ENAMETOOLONG, EILSEQ on exFAT and ext4, where
// FAT32 answers ENOENT): no error is trusted beyond the two that mean "looked, not found".
func lookUpTrackAudio(full string) (audioLookup, error) {
	st, err := statTrackAudioFn(full)
	switch {
	case err == nil && st.Mode().IsRegular():
		return audioPresent, nil
	case err == nil:
		return audioGone, nil // something else has the name
	case errors.Is(err, os.ErrNotExist), errors.Is(err, syscall.ENOTDIR):
		return audioGone, nil
	}
	return audioUnknown, err
}

// mediaSample is what a look at the audio files of the tracks a library lost found.
type mediaSample struct {
	sampled  int   // lost local tracks whose audio file was looked up
	onDisk   int   // the file is there
	unknown  int   // the lookup failed
	firstErr error // the first failure
	ok       bool  // the sample could be taken at all
}

// stillOnDisk reports that the lost tracks' recordings are still there, so the loss is
// damage and not a deletion: at least 4 were looked up and 3 in 4 of them were found. A
// failed lookup counts as looked up and not found here, so the threshold is only ever
// reached by recordings that were seen.
func (s mediaSample) stillOnDisk() bool {
	return s.ok && s.sampled >= 4 && s.onDisk*4 >= s.sampled*3
}

// undecided reports that the sample cannot say the tracks were deleted: it could not be
// taken, or lookups failed. A failed lookup never counts as a deletion.
func (s mediaSample) undecided() bool {
	return !s.ok || s.unknown > 0
}

// why says what an undecided sample lacks, without naming the user's files.
func (s mediaSample) why() string {
	if !s.ok || s.unknown == 0 {
		return "the audio files of the tracks it lost could not be looked up"
	}
	reason := s.firstErr
	var pathErr *os.PathError
	if errors.As(reason, &pathErr) {
		reason = pathErr.Err
	}
	return fmt.Sprintf("the audio files of %d of the %d lost tracks that were sampled could not be looked up (%v)", s.unknown, s.sampled, reason)
}

// sampleMissingTrackAudio looks up the audio files of up to logicalCollapseSample local
// tracks that snapPath has and curDB does not.
func sampleMissingTrackAudio(ctx context.Context, mount, snapPath string, curDB *sql.DB) mediaSample {
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return mediaSample{}
	}
	sdb, err := OpenContext(ctx, snapPath, true)
	if err != nil {
		return mediaSample{}
	}
	defer sdb.Close()

	curPaths := make(map[string]struct{})
	crows, err := curDB.QueryContext(ctx, `SELECT path FROM Track WHERE path IS NOT NULL AND path <> ''`)
	if err != nil {
		return mediaSample{}
	}
	for crows.Next() {
		if ctx.Err() != nil {
			crows.Close()
			return mediaSample{}
		}
		var p string
		if err := crows.Scan(&p); err == nil {
			curPaths[p] = struct{}{}
		}
	}
	if err := crows.Err(); err != nil {
		crows.Close()
		return mediaSample{}
	}
	crows.Close()

	srows, err := sdb.QueryContext(ctx, `SELECT path FROM Track WHERE COALESCE(streamingSource,'')='' AND path IS NOT NULL AND path <> '' ORDER BY id`)
	if err != nil {
		return mediaSample{}
	}
	defer srows.Close()

	var s mediaSample
	for srows.Next() && s.sampled < logicalCollapseSample {
		if ctx.Err() != nil {
			return mediaSample{}
		}
		var p string
		if err := srows.Scan(&p); err != nil {
			continue
		}
		if _, exists := curPaths[p]; exists {
			continue
		}
		full, valid := trackPath(mount, p)
		if !valid {
			continue
		}
		s.sampled++
		switch found, lerr := lookUpTrackAudio(full); found {
		case audioPresent:
			s.onDisk++
		case audioUnknown:
			s.unknown++
			if s.firstErr == nil {
				s.firstErr = lerr
			}
		}
	}
	if err := srows.Err(); err != nil {
		return mediaSample{}
	}
	s.ok = true
	return s
}

func makeQuarantineDir(mount string) (string, error) {
	base, err := ensureSnapshotDirSynced(mount)
	if err != nil {
		return "", err
	}
	stamp := snapshotNowFn().Format("20060102-150405")
	for i := 0; i < 100; i++ {
		name := "corrupt-" + stamp
		if i > 0 {
			name = fmt.Sprintf("%s-%d", name, i)
		}
		dir := filepath.Join(base, name)
		err := os.Mkdir(dir, 0o755)
		if err == nil {
			if serr := syncDirFn(base); serr != nil {
				return "", fmt.Errorf("sync backup dir: %w", serr)
			}
			return dir, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return "", err
		}
	}
	return "", fmt.Errorf("could not create quarantine directory")
}

func copyFileChunked(ctx context.Context, srcPath, dstPath string) (string, int64, error) {
	if ctx != nil && ctx.Err() != nil {
		return "", 0, ctx.Err()
	}
	src, err := os.Open(srcPath)
	if err != nil {
		return "", 0, err
	}
	defer src.Close()
	dst, err := os.OpenFile(dstPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return "", 0, err
	}
	cleanup := func() {
		_ = dst.Close()
		_ = os.Remove(dstPath)
	}
	h := sha256.New()
	buf := make([]byte, 256*1024)
	var total int64
	for {
		if ctx != nil && ctx.Err() != nil {
			cleanup()
			return "", 0, ctx.Err()
		}
		n, rerr := src.Read(buf)
		if n > 0 {
			if _, werr := dst.Write(buf[:n]); werr != nil {
				cleanup()
				return "", 0, werr
			}
			_, _ = h.Write(buf[:n])
			total += int64(n)
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			cleanup()
			return "", 0, rerr
		}
	}
	if err := dst.Sync(); err != nil {
		cleanup()
		return "", 0, err
	}
	if err := dst.Close(); err != nil {
		_ = os.Remove(dstPath)
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), total, nil
}

// quarantineDBSet durably copies dbPath and all SQLite companion files
// (-journal, -wal, -shm) into a timestamped quarantine directory, syncs every
// newly created parent directory through the mount root, persists a durable
// quarantine manifest, verifies the live Database2 directory can be synced
// BEFORE unlinking any live file, and retains the durable quarantine copy if
// any unlink or post-unlink sync fails.
func quarantineDBSet(ctx context.Context, mount, dbPath string) (string, error) {
	if ctx != nil && ctx.Err() != nil {
		return "", ctx.Err()
	}
	var existing []string
	for _, suffix := range []string{"", "-journal", "-wal", "-shm"} {
		src := dbPath + suffix
		if _, err := os.Stat(src); errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			return "", err
		}
		existing = append(existing, suffix)
	}
	if len(existing) == 0 {
		return "", nil
	}
	qdir, err := makeQuarantineDir(mount)
	if err != nil {
		return "", err
	}
	baseName := filepath.Base(dbPath)
	copiedFiles := make([]string, 0, len(existing))
	for _, suffix := range existing {
		src := dbPath + suffix
		dst := filepath.Join(qdir, baseName+suffix)
		if _, _, err := copyFileChunked(ctx, src, dst); err != nil {
			return "", err
		}
		copiedFiles = append(copiedFiles, baseName+suffix)
	}
	dbDir := filepath.Dir(dbPath)
	rec := quarantineRecord{
		Version:   1,
		TargetDir: dbDir,
		BaseName:  baseName,
		Files:     copiedFiles,
		Stage:     "copied",
		CreatedAt: snapshotNowFn().Format(time.RFC3339),
	}
	recPath := filepath.Join(qdir, ".quarantine.json")
	if err := writeJSONAtomic(recPath, rec, 0o644); err != nil {
		return "", fmt.Errorf("write quarantine record: %w", err)
	}
	if err := syncDirFn(qdir); err != nil {
		return "", fmt.Errorf("sync quarantine dir: %w", err)
	}
	if ctx != nil && ctx.Err() != nil {
		return "", ctx.Err()
	}
	// Verify Database2 directory durability BEFORE unlinking any live file so
	// a directory sync fault leaves all live files and journals untouched.
	if err := syncDirFn(dbDir); err != nil {
		return "", fmt.Errorf("sync Database2 before quarantine: %w", err)
	}
	// Unlink companions before the main sidecar file so any interrupted
	// quarantine remains detectable and restartable on the next mount, while
	// qdir + .quarantine.json retain the complete original set for retry/rollback.
	for _, suffix := range []string{"-journal", "-wal", "-shm", ""} {
		src := dbPath + suffix
		if err := os.Remove(src); err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("remove quarantined %s: %w", filepath.Base(src), err)
		}
	}
	if err := syncDirFn(dbDir); err != nil {
		return "", fmt.Errorf("sync Database2 after quarantine: %w", err)
	}
	rec.Stage = "completed"
	if err := writeJSONAtomic(recPath, rec, 0o644); err == nil {
		_ = syncDirFn(qdir)
	}
	rel, err := filepath.Rel(mount, qdir)
	if err != nil {
		return qdir, nil
	}
	return filepath.ToSlash(rel), nil
}

// quarantineDBCopy durably copies dbPath and any SQLite journal/WAL/SHM
// companions into a timestamped quarantine directory and fsyncs the quarantine
// directory (and newly created parents through the mount root) without
// modifying any live file.
func quarantineDBCopy(ctx context.Context, mount, dbPath string) (string, error) {
	if ctx != nil && ctx.Err() != nil {
		return "", ctx.Err()
	}
	var existing []string
	for _, suffix := range []string{"", "-journal", "-wal", "-shm"} {
		src := dbPath + suffix
		if _, err := os.Stat(src); errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			return "", err
		}
		existing = append(existing, suffix)
	}
	if len(existing) == 0 {
		return "", nil
	}
	qdir, err := makeQuarantineDir(mount)
	if err != nil {
		return "", err
	}
	baseName := filepath.Base(dbPath)
	for _, suffix := range existing {
		src := dbPath + suffix
		dst := filepath.Join(qdir, baseName+suffix)
		if _, _, err := copyFileChunked(ctx, src, dst); err != nil {
			return "", err
		}
	}
	if err := syncDirFn(qdir); err != nil {
		return "", fmt.Errorf("sync quarantine dir: %w", err)
	}
	rel, err := filepath.Rel(mount, qdir)
	if err != nil {
		return qdir, nil
	}
	return filepath.ToSlash(rel), nil
}

func saveRestorePending(mount string, pending dbRestorePending) error {
	dir, err := ensureSnapshotDirSynced(mount)
	if err != nil {
		return err
	}
	if err := writeJSONAtomic(restorePendingPath(mount), pending, 0o644); err != nil {
		return err
	}
	return syncDirFn(dir)
}

func clearRestorePending(mount string) error {
	p := restorePendingPath(mount)
	if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return syncDirFn(snapshotDir(mount))
}

func loadRestorePending(mount string) (dbRestorePending, bool, error) {
	var pending dbRestorePending
	raw, err := os.ReadFile(restorePendingPath(mount))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return pending, false, nil
		}
		return pending, false, err
	}
	if err := json.Unmarshal(raw, &pending); err != nil {
		return pending, false, err
	}
	if !validSnapshotMeta(&pending.Target) {
		return pending, false, fmt.Errorf("invalid pending restore metadata")
	}
	return pending, true, nil
}

// inspectHeldLiveDB inspects the live database strictly through the active
// liveReplaceHold (its pinned inode descriptor and exclusive SQLite connection)
// without opening or closing a separate descriptor on livePath.
func inspectHeldLiveDB(ctx context.Context, hold *liveReplaceHold) (liveInspectResult, error) {
	var res liveInspectResult
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return res, err
	}
	if err := hold.Same(); err != nil {
		return res, err
	}
	if hold.info == nil {
		return res, nil
	}
	res.Exists = true
	if hold.pin != nil {
		st, err := hold.pin.Stat()
		if err != nil {
			return res, err
		}
		res.Size = st.Size()
		if res.Size < 100 {
			res.Corrupt = true
			return res, nil
		}
		var hdr [100]byte
		n, rerr := hold.pin.ReadAt(hdr[:], 0)
		if rerr != nil && !errors.Is(rerr, io.EOF) {
			return res, rerr
		}
		if n < 100 || !bytes.HasPrefix(hdr[:], sqliteMagic) {
			res.Corrupt = true
			return res, nil
		}
		res.MagicOK = true
		res.ChangeCounter = binary.BigEndian.Uint32(hdr[24:28])
		res.SchemaCookie = binary.BigEndian.Uint32(hdr[40:44])
	} else {
		size, counter, cookie, magicOK, herr := readSQLiteHeaderExtended(hold.path)
		if errors.Is(herr, os.ErrNotExist) {
			return res, fmt.Errorf("%s disappeared before snapshot replacement", hold.path)
		}
		if herr != nil {
			return res, herr
		}
		res.Size = size
		res.ChangeCounter = counter
		res.SchemaCookie = cookie
		res.MagicOK = magicOK
		if !magicOK {
			res.Corrupt = true
			return res, nil
		}
	}
	if hold.conn == nil {
		res.Corrupt = true
		return res, nil
	}

	var u string
	if err := hold.conn.QueryRowContext(ctx, "SELECT COALESCE(uuid,'') FROM Information LIMIT 1").Scan(&u); err == nil {
		res.UUID = strings.TrimSpace(u)
	} else if ctx.Err() != nil || isOperationalIOError(err) {
		return res, err
	}

	var check string
	if err := hold.conn.QueryRowContext(ctx, "PRAGMA quick_check").Scan(&check); err != nil {
		if ctx.Err() != nil || isOperationalIOError(err) {
			return res, err
		}
		res.Corrupt = true
		return res, nil
	}
	if check != "ok" {
		res.Corrupt = true
		return res, nil
	}
	res.Intact = true
	major, minor, patch, serr := checkSchemaVersionQuerier(ctx, hold.conn)
	if serr != nil {
		if ctx.Err() != nil || isOperationalIOError(serr) {
			return res, serr
		}
		res.FutureOrUnsupportedSchema = true
		return res, nil
	}
	res.SupportedSchema = true
	res.SchemaMajor = major
	res.SchemaMinor = minor
	res.SchemaPatch = patch
	return res, nil
}

// verifyHeldLiveAuthorization re-checks live database authorization under the
// exclusive replacement hold so any stock/peer write committed after staging
// (schema migration, UUID change, generation counter/cookie bump, content edit,
// or newly created/repaired live database) is preserved and never overwritten.
func verifyHeldLiveAuthorization(ctx context.Context, hold *liveReplaceHold, meta dbSnapshotMeta, auth liveAuthState) error {
	live, err := inspectHeldLiveDB(ctx, hold)
	if err != nil {
		return err
	}
	if live.UUID != "" && meta.UUID != "" && live.UUID != meta.UUID {
		return fmt.Errorf("%w: live uuid %q differs from snapshot uuid %q", errRestoreLiveChanged, live.UUID, meta.UUID)
	}
	if !auth.Exists && live.Exists {
		return fmt.Errorf("%w: live m.db appeared before replacement (size=%d)", errRestoreLiveChanged, live.Size)
	}
	if !live.Exists || live.Corrupt {
		return nil
	}
	if live.FutureOrUnsupportedSchema {
		return fmt.Errorf("%w: live m.db is now an intact unsupported/future schema", errRestoreLiveChanged)
	}
	if !auth.Exists || auth.Corrupt {
		return fmt.Errorf("%w: previously missing/corrupt live m.db is now intact", errRestoreLiveChanged)
	}
	if auth.SchemaMajor != 0 && (live.SchemaMajor != auth.SchemaMajor || live.SchemaMinor != auth.SchemaMinor || live.SchemaPatch != auth.SchemaPatch) {
		return fmt.Errorf("%w: live schema changed from %d.%d.%d to %d.%d.%d",
			errRestoreLiveChanged, auth.SchemaMajor, auth.SchemaMinor, auth.SchemaPatch,
			live.SchemaMajor, live.SchemaMinor, live.SchemaPatch)
	}
	if live.Size != auth.Size ||
		live.ChangeCounter != auth.ChangeCounter ||
		(auth.SchemaCookie != 0 && live.SchemaCookie != auth.SchemaCookie) ||
		(auth.UUID != "" && live.UUID != auth.UUID) {
		return fmt.Errorf("%w: live generation changed (size %d->%d, counter %d->%d, schemaCookie %d->%d)",
			errRestoreLiveChanged, auth.Size, live.Size, auth.ChangeCounter, live.ChangeCounter, auth.SchemaCookie, live.SchemaCookie)
	}
	if auth.SHA256 != "" {
		var sum string
		var size int64
		if hold.pin != nil {
			sum, size, err = hashReaderSHA256Context(ctx, io.NewSectionReader(hold.pin, 0, live.Size))
		} else {
			sum, size, err = hashFileSHA256Context(ctx, hold.path)
		}
		if err != nil {
			return err
		}
		if size != auth.Size || sum != auth.SHA256 {
			return fmt.Errorf("%w: live content digest changed before replacement", errRestoreLiveChanged)
		}
	}
	return nil
}

func publishStagedRestore(ctx context.Context, mount, tmp, livePath string, meta dbSnapshotMeta, auth liveAuthState) error {
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	// Hold Database2 directory lock, live inode pin, and (when lockable)
	// SQLite BEGIN EXCLUSIVE + FileControlPersistWAL across live authorization
	// verification, sidecar unlink, and atomic rename, retiring the replaced
	// inode on Release (#336 Go R13).
	hold, err := holdLiveDBForReplace(ctx, livePath)
	if err != nil {
		return fmt.Errorf("hold live m.db for restore: %w", err)
	}
	defer hold.Release()

	if err := hold.Same(); err != nil {
		return err
	}
	dbDir := filepath.Dir(livePath)
	if err := verifyHeldLiveAuthorization(ctx, hold, meta, auth); err != nil {
		if errors.Is(err, errRestoreLiveChanged) {
			// Discard the stale staged file and pending intent so future mounts
			// cannot replay an obsolete restore over the newer live library.
			_ = os.Remove(tmp)
			_ = syncDirFn(dbDir)
			_ = clearRestorePending(mount)
		}
		return err
	}
	for _, suffix := range []string{"-journal", "-wal", "-shm"} {
		if err := os.Remove(livePath + suffix); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove stale m.db%s: %w", suffix, err)
		}
	}
	if err := hold.Same(); err != nil {
		return err
	}
	if err := os.Rename(tmp, livePath); err != nil {
		return fmt.Errorf("publish restored m.db: %w", err)
	}
	hold.Replaced()
	hold.Release()

	if err := syncDirFn(dbDir); err != nil {
		return fmt.Errorf("sync Database2 after restore: %w", err)
	}
	if err := reconcileMP3GridStateAfterRestore(dbDir, meta); err != nil {
		return fmt.Errorf("reconcile mp3 grid state after restore: %w", err)
	}
	if err := clearRestorePending(mount); err != nil {
		return fmt.Errorf("clear pending restore record: %w", err)
	}
	return nil
}

func liveMatchesAuthorizing(ctx context.Context, livePath string, live liveInspectResult, auth liveAuthState) (bool, error) {
	if !auth.Exists && live.Exists {
		return false, nil
	}
	if !live.Exists || live.Corrupt {
		return true, nil
	}
	if live.FutureOrUnsupportedSchema {
		return false, nil
	}
	if !auth.Exists || auth.Corrupt {
		// Original restore was authorized for a missing or corrupt live DB,
		// but the live DB is now intact (replaced/migrated elsewhere).
		return false, nil
	}
	if auth.SchemaMajor != 0 && (live.SchemaMajor != auth.SchemaMajor || live.SchemaMinor != auth.SchemaMinor || live.SchemaPatch != auth.SchemaPatch) {
		return false, nil
	}
	if live.Size != auth.Size ||
		live.ChangeCounter != auth.ChangeCounter ||
		(auth.SchemaCookie != 0 && live.SchemaCookie != auth.SchemaCookie) ||
		(auth.UUID != "" && live.UUID != auth.UUID) {
		return false, nil
	}
	if auth.SHA256 != "" {
		sum, size, err := hashFileSHA256Context(ctx, livePath)
		if err != nil {
			return false, err
		}
		if size != auth.Size || sum != auth.SHA256 {
			return false, nil
		}
	}
	return true, nil
}

// finishInterruptedRestore completes a previously staged, verified restore
// (via restore.pending and/or .m.db.restore.tmp) left behind by a power cut or
// killed process, including post-rename MP3 grid marker reconciliation.
// It never deletes staged data on a manifest read failure and never downgrades
// an intact newer/migrated live library.
func finishInterruptedRestore(ctx context.Context, mount, livePath string) (dbSnapshotMeta, bool, error) {
	dbDir := filepath.Dir(livePath)
	tmp := filepath.Join(dbDir, ".m.db.restore.tmp")
	pendingPath := restorePendingPath(mount)

	_, pendStatErr := os.Stat(pendingPath)
	pendAbsent := errors.Is(pendStatErr, os.ErrNotExist)
	tmpSt, tmpStatErr := os.Stat(tmp)
	tmpAbsent := errors.Is(tmpStatErr, os.ErrNotExist)
	if pendAbsent && tmpAbsent {
		return dbSnapshotMeta{}, false, nil
	}
	if ctx != nil && ctx.Err() != nil {
		return dbSnapshotMeta{}, false, ctx.Err()
	}

	if !pendAbsent {
		if pendStatErr != nil {
			return dbSnapshotMeta{}, false, pendStatErr
		}
		pending, ok, perr := loadRestorePending(mount)
		if perr != nil {
			// Operational read/parse error: retain both pending record and staged tmp.
			return dbSnapshotMeta{}, false, fmt.Errorf("read pending restore record: %w", perr)
		}
		if ok {
			// Check whether the atomic rename already completed before crash
			// and only MP3 grid marker reconciliation remained.
			if liveSize, _, magicOK, herr := readSQLiteHeader(livePath); herr == nil && magicOK && liveSize == pending.Target.Size {
				sum, size, shaErr := hashFileSHA256Context(ctx, livePath)
				if shaErr != nil {
					return pending.Target, false, shaErr
				}
				if size == pending.Target.Size && sum == pending.Target.SHA256 {
					if !tmpAbsent {
						_ = os.Remove(tmp)
						_ = syncDirFn(dbDir)
					}
					if err := reconcileMP3GridStateAfterRestore(dbDir, pending.Target); err != nil {
						return pending.Target, false, fmt.Errorf("reconcile mp3 grid state after interrupted restore: %w", err)
					}
					if err := clearRestorePending(mount); err != nil {
						return pending.Target, false, fmt.Errorf("clear pending restore record: %w", err)
					}
					log.Printf("dbhealer: mount %s reconciled markers for completed interrupted restore (%d tracks, %d playlists)",
						mount, pending.Target.Tracks, pending.Target.Playlists)
					return pending.Target, true, nil
				}
			}
			// Rename has not completed yet.
			if tmpAbsent || tmpStatErr != nil || !tmpSt.Mode().IsRegular() {
				if tmpStatErr != nil && !tmpAbsent {
					return pending.Target, false, tmpStatErr
				}
				_ = clearRestorePending(mount)
				return dbSnapshotMeta{}, false, nil
			}
			if err := verifySnapshotFile(ctx, tmp, pending.Target); err != nil {
				if ctx != nil && ctx.Err() != nil {
					return dbSnapshotMeta{}, false, ctx.Err()
				}
				_ = os.Remove(tmp)
				_ = syncDirFn(dbDir)
				_ = clearRestorePending(mount)
				return dbSnapshotMeta{}, false, nil
			}
			live, lerr := inspectLiveDBState(ctx, livePath)
			if lerr != nil {
				return pending.Target, false, lerr
			}
			if live.UUID != "" && pending.Target.UUID != "" && live.UUID != pending.Target.UUID {
				_ = os.Remove(tmp)
				_ = syncDirFn(dbDir)
				_ = clearRestorePending(mount)
				return dbSnapshotMeta{}, false, nil
			}
			authorized, aerr := liveMatchesAuthorizing(ctx, livePath, live, pending.AuthorizingLive)
			if aerr != nil {
				return pending.Target, false, aerr
			}
			if !authorized {
				_ = os.Remove(tmp)
				_ = syncDirFn(dbDir)
				_ = clearRestorePending(mount)
				return dbSnapshotMeta{}, false, nil
			}
			if err := publishStagedRestore(ctx, mount, tmp, livePath, pending.Target, pending.AuthorizingLive); err != nil {
				return pending.Target, false, err
			}
			log.Printf("dbhealer: mount %s completed interrupted restore of m.db from staged verified snapshot (%d tracks, %d playlists)",
				mount, pending.Target.Tracks, pending.Target.Playlists)
			return pending.Target, true, nil
		}
	}

	// Legacy / standalone .m.db.restore.tmp without restore.pending.
	if tmpAbsent {
		return dbSnapshotMeta{}, false, nil
	}
	if tmpStatErr != nil {
		return dbSnapshotMeta{}, false, tmpStatErr
	}
	if !tmpSt.Mode().IsRegular() {
		return dbSnapshotMeta{}, false, nil
	}
	m, hasManifest, merr := loadSnapshotManifest(mount)
	if merr != nil {
		// Never discard a potentially verified staged image on manifest read/parse failure.
		return dbSnapshotMeta{}, false, fmt.Errorf("read snapshot manifest during interrupted restore: %w", merr)
	}
	if !hasManifest {
		_ = os.Remove(tmp)
		_ = syncDirFn(dbDir)
		return dbSnapshotMeta{}, false, nil
	}
	sum, size, err := hashFileSHA256Context(ctx, tmp)
	if err != nil {
		return dbSnapshotMeta{}, false, err
	}
	var matched *dbSnapshotMeta
	for _, cand := range []*dbSnapshotMeta{m.Current, m.Previous, m.Populated} {
		if cand != nil && cand.Size == size && cand.SHA256 == sum {
			matched = cand
			break
		}
	}
	if matched == nil || verifySnapshotFile(ctx, tmp, *matched) != nil {
		if ctx != nil && ctx.Err() != nil {
			return dbSnapshotMeta{}, false, ctx.Err()
		}
		_ = os.Remove(tmp)
		_ = syncDirFn(dbDir)
		return dbSnapshotMeta{}, false, nil
	}
	live, lerr := inspectLiveDBState(ctx, livePath)
	if lerr != nil {
		return *matched, false, lerr
	}
	if live.UUID != "" && matched.UUID != "" && live.UUID != matched.UUID {
		_ = os.Remove(tmp)
		_ = syncDirFn(dbDir)
		return *matched, false, nil
	}
	// Without an authorizing restore.pending record matching this exact live
	// image, NEVER overwrite an intact live library (including a newer schema
	// migrated on another computer, e.g. schemaVersionMajor=4 with same UUID).
	if live.Intact {
		_ = os.Remove(tmp)
		_ = syncDirFn(dbDir)
		return dbSnapshotMeta{}, false, nil
	}
	auth := liveAuthState{
		Exists:        live.Exists,
		Size:          live.Size,
		ChangeCounter: live.ChangeCounter,
		SchemaCookie:  live.SchemaCookie,
		MagicOK:       live.MagicOK,
		UUID:          live.UUID,
		SchemaMajor:   live.SchemaMajor,
		SchemaMinor:   live.SchemaMinor,
		SchemaPatch:   live.SchemaPatch,
		Corrupt:       live.Corrupt,
	}
	if err := saveRestorePending(mount, dbRestorePending{
		Version:         1,
		Target:          *matched,
		AuthorizingLive: auth,
		Reason:          "interrupted staged restore",
		CreatedAt:       snapshotNowFn().Format(time.RFC3339),
	}); err != nil {
		return *matched, false, err
	}
	if err := publishStagedRestore(ctx, mount, tmp, livePath, *matched, auth); err != nil {
		return *matched, false, err
	}
	log.Printf("dbhealer: mount %s completed interrupted restore of m.db from staged verified snapshot (%d tracks, %d playlists)",
		mount, matched.Tracks, matched.Playlists)
	return *matched, true, nil
}

// restoreMainSnapshot durably copies any damaged live m.db (+ journals) into
// quarantine, records durable restore intent in restore.pending, stages the
// verified snapshot into Database2/.m.db.restore.tmp with fsync + Database2
// dir fsync, and ONLY THEN unlinks stale live journals and atomically renames
// the staged file over m.db under an R13 exclusive library hold.
func restoreMainSnapshot(ctx context.Context, mount, livePath, reason string) (string, dbSnapshotMeta, bool, error) {
	if ctx != nil && ctx.Err() != nil {
		return "", dbSnapshotMeta{}, false, ctx.Err()
	}
	snapPath, meta, err := verifySnapshotContext(ctx, mount)
	if err != nil {
		if ctx != nil && ctx.Err() != nil {
			return "", meta, false, ctx.Err()
		}
		if errors.Is(err, errAutoRestoreBlockedByDeletion) || isOperationalIOError(err) || errors.Is(err, errSnapshotManifestCorrupt) {
			return "", meta, false, err
		}
		return "", meta, false, nil
	}
	liveUUID, hasLiveUUID, uerr := readLiveUUIDIfReadable(ctx, livePath)
	if uerr != nil {
		return "", meta, false, uerr
	}
	if hasLiveUUID && meta.UUID != "" && liveUUID != meta.UUID {
		return "", meta, false, fmt.Errorf("refusing to overwrite m.db: live uuid %q differs from snapshot uuid %q", liveUUID, meta.UUID)
	}
	authState, liveInfo, aerr := captureAuthorizingLiveState(ctx, livePath)
	if aerr != nil {
		return "", meta, false, aerr
	}
	if liveInfo.FutureOrUnsupportedSchema {
		return "", meta, false, fmt.Errorf("%w: refusing to overwrite intact live m.db", errUnsupportedSchema)
	}
	qrel, err := quarantineDBCopy(ctx, mount, livePath)
	if err != nil {
		return "", meta, false, fmt.Errorf("quarantine damaged m.db: %w", err)
	}
	if err := saveRestorePending(mount, dbRestorePending{
		Version:         1,
		Target:          meta,
		AuthorizingLive: authState,
		Reason:          reason,
		CreatedAt:       snapshotNowFn().Format(time.RFC3339),
	}); err != nil {
		return qrel, meta, false, fmt.Errorf("persist restore intent: %w", err)
	}
	dbDir := filepath.Dir(livePath)
	tmp := filepath.Join(dbDir, ".m.db.restore.tmp")
	_ = os.Remove(tmp)
	sum, size, err := copyFileChunked(ctx, snapPath, tmp)
	if err != nil {
		_ = clearRestorePending(mount)
		return qrel, meta, false, fmt.Errorf("stage snapshot restore: %w", err)
	}
	if size != meta.Size || sum != meta.SHA256 {
		_ = os.Remove(tmp)
		_ = clearRestorePending(mount)
		return qrel, meta, false, fmt.Errorf("staged restore digest mismatch")
	}
	if err := syncDirFn(dbDir); err != nil {
		_ = os.Remove(tmp)
		_ = clearRestorePending(mount)
		return qrel, meta, false, fmt.Errorf("sync Database2 before restore swap: %w", err)
	}
	if ctx != nil && ctx.Err() != nil {
		_ = os.Remove(tmp)
		_ = clearRestorePending(mount)
		return qrel, meta, false, ctx.Err()
	}
	if err := publishStagedRestore(ctx, mount, tmp, livePath, meta, authState); err != nil {
		return qrel, meta, false, err
	}
	if qrel != "" {
		log.Printf("dbhealer: mount %s restored m.db from verified snapshot (%d tracks, %d playlists) after %s; damaged copy in %s",
			mount, meta.Tracks, meta.Playlists, reason, qrel)
	} else {
		log.Printf("dbhealer: mount %s restored m.db from verified snapshot (%d tracks, %d playlists) after %s",
			mount, meta.Tracks, meta.Playlists, reason)
	}
	return qrel, meta, true, nil
}

func gcUnreferencedSnapshots(mount string, manifest dbSnapshotManifest) {
	dir := snapshotDir(mount)
	keep := map[string]bool{}
	for _, g := range []*dbSnapshotMeta{manifest.Current, manifest.Previous, manifest.Populated} {
		if g != nil && g.File != "" {
			keep[g.File] = true
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	removed := false
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() {
			continue
		}
		if name == "m.db" || strings.HasPrefix(name, "m.db.gen-") || (strings.HasPrefix(name, ".m.db.gen-") && strings.HasSuffix(name, ".tmp")) {
			if !keep[name] {
				if os.Remove(filepath.Join(dir, name)) == nil {
					removed = true
				}
			}
		}
	}
	if removed {
		_ = syncDirFn(dir)
	}
}

// PublishMountSnapshot maintains a crash-safe, multi-generation verified
// snapshot of mount's Engine Library/Database2/m.db under /.enginex-backup/db/.
// It acquires the volume lock (reusing an existing caller hold per R13),
// verifies live Information.uuid before fast-skipping unchanged libraries, and
// preserves committed generations across manifest read errors.
func PublishMountSnapshot(ctx context.Context, mount string, r *Report) {
	if ctx == nil {
		ctx = context.Background()
	}
	held, release, err := rbstate.HoldVolume(ctx, mount, healLockWait(ctx))
	if err != nil {
		if r != nil {
			r.Warnings = append(r.Warnings, fmt.Sprintf("snapshot skipped: lock volume %s: %v", mount, err))
		}
		return
	}
	defer release()
	livePath := filepath.Join(mount, "Engine Library", "Database2", "m.db")
	maybeSaveMainSnapshot(held, mount, livePath, r)
}

func persistDeletionFence(mount string, manifest dbSnapshotManifest, uuidVal string, r *Report, stats mainDBStats, reason string) {
	dir, err := ensureSnapshotDirSynced(mount)
	if err != nil {
		return
	}
	minGen := maxManifestGen(manifest) + 1
	if diskMax := maxExistingGenerationOnDisk(dir); diskMax+1 > minGen {
		minGen = diskMax + 1
	}
	if minGen == 0 {
		minGen = 1
	}
	if manifest.DeletionFenceUUID == uuidVal && manifest.MinAutoRestoreGen > minGen {
		minGen = manifest.MinAutoRestoreGen
	}
	updated := manifest
	if updated.Version < 2 {
		updated.Version = 2
	}
	if updated.NextGen < minGen {
		updated.NextGen = minGen
	}
	updated.MinAutoRestoreGen = minGen
	updated.DeletionFenceUUID = uuidVal
	if err := writeSnapshotManifestAtomic(mount, updated); err != nil {
		if r != nil {
			r.Warnings = append(r.Warnings, fmt.Sprintf("confirmed deletion accepted (%d tracks, %d playlists) but deletion fence could not be persisted: %v",
				stats.Tracks, stats.Playlists, err))
		}
		return
	}
	if r != nil {
		r.Warnings = append(r.Warnings, fmt.Sprintf(
			"confirmed library deletion accepted (%d tracks, %d playlists) but new snapshot could not be saved (%s); prior generations marked manual-only so deleted tracks are not automatically restored",
			stats.Tracks, stats.Playlists, reason,
		))
	}
}

// restorableCollapseNow reports, for the snapshot step, that the library at the path is a
// collapse of its current verified snapshot that a mount's check would restore: the
// snapshot verifies and the lost tracks' recordings are still there. It returns why the
// mount is not ready, or "". media is the sample taken against ref.
func restorableCollapseNow(ctx context.Context, mount string, manifest dbSnapshotManifest, stats mainDBStats, ref *dbSnapshotMeta, media mediaSample, curDB *sql.DB) string {
	cur := manifest.Current
	if cur == nil || !isAutoRestoreEligible(manifest, *cur) || !isLogicalCollapse(*cur, stats) {
		return ""
	}
	collapsed := fmt.Sprintf("the library is a collapse of its verified snapshot (%d->%d tracks, %d->0 playlists) that the mount did not see", cur.Tracks, stats.Tracks, cur.Playlists)
	snapPath, _, verr := verifyGeneration(ctx, mount, *cur)
	if verr != nil {
		if ctx.Err() != nil || isContextStop(ctx, verr) || isOperationalIOError(verr) {
			return collapsed + "; its verified snapshot could not be read, and the next mount tries again"
		}
		return "" // no verified snapshot to restore from: as before
	}
	if ref == nil || *ref != *cur {
		media = sampleMissingTrackAudio(ctx, mount, snapPath, curDB)
	}
	switch {
	case media.stillOnDisk():
		return collapsed + "; the next mount restores it from the verified snapshot"
	case media.undecided():
		return collapsed + "; " + media.why() + ", so their removal is not confirmed, and the next mount looks again"
	}
	return ""
}

type snapshotSaveHint struct {
	manifestLoaded bool
	hasManifest    bool
	manifest       dbSnapshotManifest
}

func maybeSaveMainSnapshot(ctx context.Context, mount, livePath string, r *Report) {
	maybeSaveMainSnapshotWithHint(ctx, mount, livePath, snapshotSaveHint{}, r)
}

func countSnapshotLibrary(ctx context.Context, db *sql.DB) (mainDBStats, string) {
	if err := checkSchemaVersion(ctx, db); err != nil {
		return mainDBStats{}, fmt.Sprintf("the library schema could not be verified (%v)", err)
	}
	stats, err := readMainDBStats(ctx, db)
	if err != nil {
		return mainDBStats{}, fmt.Sprintf("the library row counts could not be read (%v)", err)
	}
	stats.UUID = strings.TrimSpace(stats.UUID)
	if stats.UUID == "" {
		return mainDBStats{}, "the library has an empty UUID"
	}
	return stats, ""
}

// liveLibraryChangedWhy reports why the live library at livePath no longer matches
// the snapshot header that was counted for publication, or "" if it is still unchanged.
func liveLibraryChangedWhy(livePath string, expected snapshotHeader) string {
	if why := pendingJournalWhy(livePath); why != "" {
		return why
	}
	afterHdr, why := readSnapshotHeader(livePath)
	if why != "" {
		return why
	}
	if afterHdr != expected {
		return "the library changed while its snapshot was taken"
	}
	return ""
}

// verifyCopiedSnapshot enforces the single publication rule on the snapshot copy itself:
// tmpDB must have no pending WAL/journal (nor may livePath), must match the counted
// library's byte size, page geometry, zero page reserve, and change counter, and must
// pass PRAGMA quick_check with the exact counted schema, UUID, and row counts.
func verifyCopiedSnapshot(ctx context.Context, livePath, tmpDB string, copied int64, counted countedLibrary) string {
	const prefix = "the library changed while its snapshot was taken"
	if why := liveLibraryChangedWhy(livePath, counted.hdr); why != "" {
		if why == prefix {
			return prefix
		}
		return fmt.Sprintf("%s (%s)", prefix, why)
	}
	if why := pendingJournalWhy(tmpDB); why != "" {
		return fmt.Sprintf("%s (copy %s)", prefix, why)
	}
	if copied != counted.hdr.size {
		return fmt.Sprintf("%s (copied %d bytes, expected %d)", prefix, copied, counted.hdr.size)
	}
	copyHdr, why := readSnapshotHeader(tmpDB)
	if why != "" {
		return fmt.Sprintf("%s (%s)", prefix, why)
	}
	if copyHdr != counted.hdr {
		return fmt.Sprintf("%s (header changed from size=%d pageSize=%d pages=%d counter=%d to size=%d pageSize=%d pages=%d counter=%d)",
			prefix,
			counted.hdr.size, counted.hdr.pageSize, counted.hdr.pages, counted.hdr.changeCounter,
			copyHdr.size, copyHdr.pageSize, copyHdr.pages, copyHdr.changeCounter)
	}
	sdb, err := OpenContext(ctx, tmpDB, true)
	if err != nil {
		return fmt.Sprintf("%s (copy could not be opened: %v)", prefix, err)
	}
	defer sdb.Close()
	var chk string
	if qerr := sdb.QueryRowContext(ctx, "PRAGMA quick_check").Scan(&chk); qerr != nil || chk != "ok" {
		return fmt.Sprintf("%s (copy integrity check failed: %q %v)", prefix, chk, qerr)
	}
	copyStats, why := countSnapshotLibrary(ctx, sdb)
	if why != "" {
		return fmt.Sprintf("%s (%s)", prefix, why)
	}
	if copyStats.UUID != counted.stats.UUID {
		return fmt.Sprintf("%s (library UUID %q changed to %q)", prefix, counted.stats.UUID, copyStats.UUID)
	}
	if copyStats != counted.stats {
		return fmt.Sprintf("%s (%d tracks, %d playlists and %d entries were counted; the copy has %d tracks, %d playlists and %d entries)",
			prefix,
			counted.stats.Tracks, counted.stats.Playlists, counted.stats.PlaylistEntities,
			copyStats.Tracks, copyStats.Playlists, copyStats.PlaylistEntities)
	}
	return ""
}

// beforeSnapshotStep, when a test sets it, runs as the snapshot step begins. Nil in production.
var beforeSnapshotStep func()

func maybeSaveMainSnapshotWithHint(ctx context.Context, mount, livePath string, hint snapshotSaveHint, r *Report) {
	if ctx == nil {
		ctx = context.Background()
	}
	if beforeSnapshotStep != nil {
		beforeSnapshotStep()
	}
	if ctx.Err() != nil {
		return
	}
	if dl, ok := ctx.Deadline(); ok && time.Until(dl) < snapshotMinBudget {
		return
	}
	if why := pendingJournalWhy(livePath); why != "" {
		deferMount(r, why)
		return
	}
	liveHdr, why := readSnapshotHeader(livePath)
	if why != "" {
		deferMount(r, why)
		return
	}
	curStamp, curCursor := currentMP3GridState(mount)
	var manifest dbSnapshotManifest
	var hasManifest bool
	if hint.manifestLoaded {
		manifest = hint.manifest
		hasManifest = hint.hasManifest
	} else {
		var merr error
		manifest, hasManifest, merr = loadSnapshotManifest(mount)
		if merr != nil {
			// Never overwrite existing committed generations or manifest on a read
			// or parse failure (e.g. EISDIR/EIO).
			if r != nil {
				r.Warnings = append(r.Warnings, fmt.Sprintf("snapshot skipped: unreadable manifest: %v", merr))
			}
			if !errors.Is(merr, errSnapshotManifestCorrupt) {
				deferMount(r, fmt.Sprintf("its snapshot manifest cannot be read (%v)", merr))
			}
			return
		}
	}

	curDB, oerr := OpenContext(ctx, livePath, true)
	if oerr != nil {
		if ctx.Err() == nil {
			deferMount(r, fmt.Sprintf("the library could not be opened for snapshot (%v)", oerr))
		}
		return
	}
	closeCurDB := func() {
		if curDB != nil {
			_ = curDB.Close()
			curDB = nil
		}
	}
	defer closeCurDB()

	stats, why := countSnapshotLibrary(ctx, curDB)
	if why != "" {
		if ctx.Err() == nil {
			deferMount(r, why)
		}
		return
	}
	counted := countedLibrary{hdr: liveHdr, stats: stats}

	if hasManifest && manifest.Current != nil {
		prev := *manifest.Current
		if prev.UUID == counted.stats.UUID &&
			prev.Size == counted.hdr.size &&
			prev.ChangeCounter == counted.hdr.changeCounter &&
			prev.Tracks == counted.stats.Tracks &&
			prev.Playlists == counted.stats.Playlists &&
			prev.PlaylistEntities == counted.stats.PlaylistEntities &&
			prev.MP3GridStamp == curStamp &&
			prev.MP3GridCursor == curCursor &&
			snapshotGenFilePresent(mount, prev) {
			closeCurDB()
			if why := pendingJournalWhy(livePath); why != "" {
				deferMount(r, why)
				return
			}
			if afterHdr, why := readSnapshotHeader(livePath); why != "" {
				deferMount(r, why)
				return
			} else if afterHdr != counted.hdr {
				deferMount(r, "the library changed during snapshot check")
				return
			}
			return
		}
	}

	// Retention protection vs confirmed user deletion:
	// - If tracks/playlists collapsed while audio files are still on disk, keep
	//   the populated backup without setting a deletion fence.
	// - If tracks/playlists were intentionally removed (audio removed or smaller
	//   non-wipe removal), record confirmedDeletion so older generations are
	//   fenced against automatic resurrection even if low space blocks copying
	//   or the new generation later becomes unavailable.
	confirmedDeletion := false
	if hasManifest {
		var ref *dbSnapshotMeta
		if manifest.Populated != nil && isRetentionProtectedDrop(*manifest.Populated, counted.stats) {
			ref = manifest.Populated
		} else if manifest.Current != nil && isRetentionProtectedDrop(*manifest.Current, counted.stats) {
			ref = manifest.Current
		}
		if ref != nil {
			refPath := snapshotGenFilePath(mount, *ref)
			media := sampleMissingTrackAudio(ctx, mount, refPath, curDB)
			if ctx.Err() != nil {
				return
			}
			if media.unknown > 0 {
				// Lookups failed. This step restores nothing, so whatever the other
				// lookups found, the mount is not ready: the library is not
				// snapshotted and nothing is fenced, the snapshot it had stays the
				// one automatic restore uses, and the next insert looks again. (The
				// mount's check, which can restore, is the only place where
				// recordings that were seen outweigh lookups that failed.)
				deferMount(r, fmt.Sprintf("the library lost tracks (%d->%d tracks, %d->%d playlists) and %s, so their removal is not confirmed",
					ref.Tracks, counted.stats.Tracks, ref.Playlists, counted.stats.Playlists, media.why()))
				return
			}
			sampled, onDisk := media.sampled, media.onDisk
			audioIntact := !media.ok || (sampled > 0 && onDisk*4 >= sampled*3) || (sampled == 0 && counted.stats.Tracks == 0 && counted.stats.Playlists == 0)
			if audioIntact {
				if why := restorableCollapseNow(ctx, mount, manifest, counted.stats, ref, media, curDB); why != "" {
					// The mount's check restores such a library, so the mount did not
					// see it like this: the library was replaced or emptied after
					// the mount's last look (#336 S4). It is not ready.
					deferMount(r, why)
					return
				}
				if r != nil {
					r.Warnings = append(r.Warnings, fmt.Sprintf(
						"preserved prior m.db snapshot (%d tracks, %d playlists) instead of overwriting with emptied library (%d tracks, %d playlists)",
						ref.Tracks, ref.Playlists, counted.stats.Tracks, counted.stats.Playlists,
					))
				}
				return
			}
			confirmedDeletion = true
		} else {
			for _, cand := range []*dbSnapshotMeta{manifest.Current, manifest.Populated} {
				if cand != nil && cand.UUID == counted.stats.UUID &&
					(counted.stats.Tracks < cand.Tracks || counted.stats.Playlists < cand.Playlists || counted.stats.PlaylistEntities < cand.PlaylistEntities) {
					confirmedDeletion = true
					break
				}
			}
		}
	}
	closeCurDB()

	free, err := statfsFreeBytesFn(mount)
	if err == nil && free < uint64(counted.hdr.size)*3+snapshotMinFreeBytes {
		if why := liveLibraryChangedWhy(livePath, counted.hdr); why != "" {
			deferMount(r, why)
			return
		}
		if confirmedDeletion && hasManifest {
			persistDeletionFence(mount, manifest, counted.stats.UUID, r, counted.stats, "insufficient free space")
		}
		return
	}
	dir, err := ensureSnapshotDirSynced(mount)
	if err != nil {
		return
	}

	// Allocate a unique generation number strictly greater than both manifest
	// metadata and every generation file already present on disk so publication
	// can never overwrite or delete a previously committed generation.
	nextGen := uint64(1)
	if hasManifest && manifest.NextGen > nextGen {
		nextGen = manifest.NextGen
	}
	if diskMax := maxExistingGenerationOnDisk(dir); diskMax+1 > nextGen {
		nextGen = diskMax + 1
	}
	var genFile, genPath string
	for {
		genFile = fmt.Sprintf("m.db.gen-%d", nextGen)
		genPath = filepath.Join(dir, genFile)
		if _, stErr := os.Lstat(genPath); errors.Is(stErr, os.ErrNotExist) {
			break
		}
		nextGen++
	}
	tmpDB := filepath.Join(dir, "."+genFile+".tmp")
	_ = os.Remove(tmpDB)
	sum, copied, err := copyFileChunked(ctx, livePath, tmpDB)
	if err != nil {
		_ = os.Remove(tmpDB)
		if why := liveLibraryChangedWhy(livePath, counted.hdr); why != "" {
			deferMount(r, why)
		} else if ctx.Err() == nil {
			deferMount(r, fmt.Sprintf("the library could not be copied while its snapshot was taken (%v)", err))
		}
		return
	}
	// Verify on the copy itself that it matches the counted library before publishing
	// anything or moving the deletion fence (#336 S4).
	if why := verifyCopiedSnapshot(ctx, livePath, tmpDB, copied, counted); why != "" {
		_ = os.Remove(tmpDB)
		if ctx.Err() == nil {
			deferMount(r, why)
		} else if lwhy := liveLibraryChangedWhy(livePath, counted.hdr); lwhy != "" {
			deferMount(r, lwhy)
		}
		return
	}
	if err := os.Rename(tmpDB, genPath); err != nil {
		_ = os.Remove(tmpDB)
		if why := liveLibraryChangedWhy(livePath, counted.hdr); why != "" {
			deferMount(r, why)
		}
		return
	}
	if err := syncDirFn(dir); err != nil {
		_ = os.Remove(genPath)
		if why := liveLibraryChangedWhy(livePath, counted.hdr); why != "" {
			deferMount(r, why)
		}
		return
	}

	newGen := dbSnapshotMeta{
		Generation:       nextGen,
		File:             genFile,
		UUID:             counted.stats.UUID,
		Size:             counted.hdr.size,
		ChangeCounter:    counted.hdr.changeCounter,
		SHA256:           sum,
		Tracks:           counted.stats.Tracks,
		Playlists:        counted.stats.Playlists,
		PlaylistEntities: counted.stats.PlaylistEntities,
		MP3GridStamp:     curStamp,
		MP3GridCursor:    curCursor,
		SavedAt:          snapshotNowFn().Format(time.RFC3339),
	}
	newManifest := dbSnapshotManifest{
		Version: 2,
		NextGen: nextGen + 1,
		Current: &newGen,
	}
	if hasManifest && manifest.DeletionFenceUUID == counted.stats.UUID && manifest.MinAutoRestoreGen > 0 {
		newManifest.MinAutoRestoreGen = manifest.MinAutoRestoreGen
		newManifest.DeletionFenceUUID = counted.stats.UUID
	}
	if confirmedDeletion {
		if newGen.Generation > newManifest.MinAutoRestoreGen {
			newManifest.MinAutoRestoreGen = newGen.Generation
		}
		newManifest.DeletionFenceUUID = counted.stats.UUID
	}
	if hasManifest && manifest.Current != nil && manifest.Current.UUID == counted.stats.UUID && manifest.Current.File != newGen.File {
		newManifest.Previous = cloneSnapshotMeta(manifest.Current)
	}
	if counted.stats.Tracks > 0 || counted.stats.Playlists > 0 {
		newManifest.Populated = cloneSnapshotMeta(&newGen)
	} else if hasManifest && manifest.Populated != nil && manifest.Populated.UUID == counted.stats.UUID {
		newManifest.Populated = cloneSnapshotMeta(manifest.Populated)
	}

	if err := writeSnapshotManifestAtomic(mount, newManifest); err != nil {
		_ = os.Remove(genPath)
		if why := liveLibraryChangedWhy(livePath, counted.hdr); why != "" {
			deferMount(r, why)
		}
		return
	}
	// Remove older unreferenced generation files ONLY AFTER the new manifest
	// is durably synced on disk.
	gcUnreferencedSnapshots(mount, newManifest)
	if why := liveLibraryChangedWhy(livePath, counted.hdr); why != "" {
		// Keep the already-verified snapshot and manifest intact (including any
		// confirmed deletion fence for the pre-swap library), and defer readiness
		// so a file swapped in during publication is handled on the next mount (#336 S4).
		deferMount(r, why)
	}
}

// checkAndQuarantineSidecars verifies secondary Engine databases (sm.db,
// stm.db) that Engine attaches alongside m.db. A structurally corrupt sidecar
// triggers Engine's handleCorruptDB() and locks out the healthy m.db; durably
// quarantining the corrupt sidecar lets Engine recreate it cleanly on attach.
func checkAndQuarantineSidecars(ctx context.Context, mount, dbDir string, r *Report) {
	if ctx == nil {
		ctx = context.Background()
	}
	for _, name := range []string{"sm.db", "stm.db"} {
		if ctx.Err() != nil {
			return
		}
		p := filepath.Join(dbDir, name)
		if _, err := os.Stat(p); err != nil {
			continue
		}
		rw, err := writable(p)
		if err != nil || !rw {
			continue
		}
		corruptReason := ""
		if _, _, magicOK, herr := readSQLiteHeader(p); herr != nil {
			// Preserve operational read errors without misclassifying as corruption.
			continue
		} else if !magicOK {
			corruptReason = "invalid or truncated SQLite header"
		} else if sdb, err := OpenContext(ctx, p, false); err != nil {
			if isStructuralCorruption(err) {
				corruptReason = err.Error()
			}
		} else {
			var check string
			qerr := sdb.QueryRowContext(ctx, "PRAGMA quick_check").Scan(&check)
			_ = sdb.Close()
			if qerr != nil {
				if isStructuralCorruption(qerr) {
					corruptReason = qerr.Error()
				}
			} else if check != "ok" {
				corruptReason = "integrity: " + check
			}
		}
		if corruptReason == "" {
			continue
		}
		qrel, err := quarantineDBSet(ctx, mount, p)
		if err != nil {
			r.Warnings = append(r.Warnings, fmt.Sprintf("corrupt %s could not be quarantined: %v", name, err))
			continue
		}
		r.QuarantinedDBs = append(r.QuarantinedDBs, name)
		r.Warnings = append(r.Warnings, fmt.Sprintf("quarantined corrupt %s (%s) to %s so m.db attaches cleanly", name, corruptReason, qrel))
		log.Printf("dbhealer: mount %s quarantined corrupt %s (%s) to %s", mount, name, corruptReason, qrel)
	}
}
