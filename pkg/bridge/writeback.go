package bridge

import (
	"bytes"
	"cmp"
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
	"maps"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/Cd1s/EngineX-OS/pkg/compat"
	"github.com/Cd1s/EngineX-OS/pkg/enginedb"
	"github.com/Cd1s/EngineX-OS/pkg/rbstate"
	"github.com/Cd1s/EngineX-OS/pkg/rekordbox"
	_ "modernc.org/sqlite"
)

var (
	errVolumeBusy        = errors.New("writeback: volume busy")
	errConverting        = errors.New("writeback: conversion in progress")
	usbPreparingFlagMu   sync.RWMutex
	usbPreparingFlagPath = "/run/enginex-usb-preparing"
	writeBackCut         = func(string) {} // tests: a pull between two writes

	writeBackSnapshotLoadHook func()
	writeBackFilledReadHook   func()
	writeBackBackupWalkHook   func()
	writeBackBeforeLockHook   func()
	writeBackDirtyScanHook    func()
)

func getUSBPreparingFlagPath() string {
	usbPreparingFlagMu.RLock()
	defer usbPreparingFlagMu.RUnlock()
	return usbPreparingFlagPath
}

func setUSBPreparingFlagPath(p string) string {
	usbPreparingFlagMu.Lock()
	defer usbPreparingFlagMu.Unlock()
	old := usbPreparingFlagPath
	usbPreparingFlagPath = p
	return old
}

// WriteBackOptions configures a cue write-back pass.
type WriteBackOptions struct {
	DateDir            string // the backup folder; today by default
	SkipPreparingCheck bool
	OnEject            bool
	SettleBatch        int                    // >0 bounds historical Synced==nil settles per pass (0 = all)
	DirtyBatch         int                    // >0 bounds dirty rows read per pass (0 = unlimited; OnEject defaults to 64)
	BeforeRename       func(dst string) error // tests: a pull after staging
	Session            *CueSession
	Settled            func() error // the watcher's: an error when m.db changed while it was read
	DryRun             bool         // report would-be changes without locking or modifying the stick
}

// WriteBackTrackDiff describes why a track counts as a deck edit during write-back.
type WriteBackTrackDiff struct {
	EngineID int64    `json:"engineId"`
	Key      string   `json:"key"`
	Rel      string   `json:"rel"`
	Fields   []string `json:"fields"`
}

// WriteBackResult summarizes one pass.
type WriteBackResult struct {
	TracksChecked     int                  `json:"tracksChecked"`
	TracksRead        int                  `json:"tracksRead"`
	TracksChanged     int                  `json:"tracksChanged"`
	PendingSettle     int                  `json:"pendingSettle,omitempty"`
	Changes           []WriteBackTrackDiff `json:"changes,omitempty"`
	FilesUpdated      int                  `json:"filesUpdated"`
	OneLibraryUpdated bool                 `json:"oneLibraryUpdated"`
	SkippedReason     string               `json:"skippedReason,omitempty"`
	BackupDir         string               `json:"backupDir,omitempty"`
	PhasesMS          map[string]int64     `json:"phasesMs,omitempty"`
	BytesWritten      int64                `json:"bytesWritten,omitempty"`
}

var phaseNames = []string{"candidates", "key", "decrypt", "edit", "encrypt", "write", "total"}

// noted is a row as a pass found it in sync with the export: rbstate.Track.Edit, Synced, and
// (when known/synced) Written and settled deck slot colours.
type noted struct {
	edit       int64
	digest     []byte
	metaDigest []byte
	written    []byte
	hotColors  []byte
	loopColors []byte
}

type recordHashes map[string]map[rbstate.LibraryKind]string

func applyRecordHashes(snap *rbstate.Snapshot, hashes recordHashes) {
	for key, byKind := range hashes {
		if t, ok := snap.Tracks[key]; ok {
			for i := range t.Refs {
				if hash, ok := byKind[t.Refs[i].Kind]; ok {
					t.Refs[i].RecordHash = hash
				}
			}
		}
	}
}

type fileIdent struct {
	dev, ino uint64
	size     int64
	mtimeNS  int64
}

func statIdent(path string) (fileIdent, bool) {
	st, err := os.Stat(path)
	if err != nil {
		return fileIdent{}, false
	}
	id := fileIdent{size: st.Size(), mtimeNS: st.ModTime().UnixNano()}
	if sys, ok := st.Sys().(*syscall.Stat_t); ok && sys != nil {
		id.dev = uint64(sys.Dev)
		id.ino = uint64(sys.Ino)
	}
	return id, true
}

type snapHeaderIdent struct {
	uuid           string
	stamp          string
	commit         int64
	applied        int64
	repairStamp    string
	settleCursor   int64
	djayOneLibrary bool
}

func headerIdent(h *rbstate.Header) snapHeaderIdent {
	if h == nil {
		return snapHeaderIdent{}
	}
	return snapHeaderIdent{
		uuid:           h.LibraryUUID,
		stamp:          h.Stamp,
		commit:         h.Commit,
		applied:        h.Applied,
		repairStamp:    h.RepairStamp,
		settleCursor:   h.SettleCursor,
		djayOneLibrary: h.DjayOneLibrary,
	}
}

type mdbCommitIdent struct {
	file          fileIdent
	changeCounter uint32
	versionValid  uint32
}

func sidecarActiveOrUnknown(path string) bool {
	st, err := os.Stat(path)
	if err == nil {
		return st.Size() > 0
	}
	return !errors.Is(err, os.ErrNotExist)
}

func hasLiveWAL(dbDir string) bool {
	return sidecarActiveOrUnknown(filepath.Join(dbDir, "m.db-wal"))
}

func readMDBCommitIdent(dbDir string) (mdbCommitIdent, bool) {
	for _, sidecar := range []string{"m.db-journal", "m.db-wal"} {
		if sidecarActiveOrUnknown(filepath.Join(dbDir, sidecar)) {
			return mdbCommitIdent{}, false
		}
	}
	mDB := filepath.Join(dbDir, "m.db")
	fi, ok := statIdent(mDB)
	if !ok || fi.size < 100 {
		return mdbCommitIdent{}, false
	}
	f, err := os.Open(mDB)
	if err != nil {
		return mdbCommitIdent{}, false
	}
	defer f.Close()
	var hdr [100]byte
	if _, err := io.ReadFull(f, hdr[:]); err != nil {
		return mdbCommitIdent{}, false
	}
	return mdbCommitIdent{
		file:          fi,
		changeCounter: binary.BigEndian.Uint32(hdr[24:28]),
		versionValid:  binary.BigEndian.Uint32(hdr[92:96]),
	}, true
}

// CueSession keeps, for a watcher, the rows its passes found in sync without reading the export
// (they reach the snapshot with the next pass that saves it), the stick's OneLibrary keys,
// and the parsed snapshot/backup state across idle untouched passes.
type CueSession struct {
	mu   sync.Mutex
	rows map[string]noted
	keys *rekordbox.KeyCache

	snapPath         string
	snapIdent        fileIdent
	snapHdr          snapHeaderIdent
	snap             *rbstate.Snapshot
	byID             map[int64]*rbstate.Track
	unsettledIDs     []int64
	bakStampKey      string
	bakRoot          string
	bakRootIdent     fileIdent
	bakKnown         bool
	bakRepairStamp   string
	bakHasBackups    bool
	mdbScanValid     bool
	mdbScanIdent     mdbCommitIdent
	mdbScanHdr       snapHeaderIdent
	mdbScanFileIdent fileIdent
}

type savedSnapshot struct {
	path   string
	snap   *rbstate.Snapshot
	hdr    snapHeaderIdent
	file   fileIdent
	fileOK bool
}

func indexSnapshotTracks(snap *rbstate.Snapshot) (map[int64]*rbstate.Track, []int64) {
	if snap == nil {
		return nil, nil
	}
	byID := make(map[int64]*rbstate.Track, len(snap.Tracks))
	var unsettledIDs []int64
	for _, tr := range snap.Tracks {
		if tr == nil || tr.Native || tr.EngineID == 0 {
			continue
		}
		if byID[tr.EngineID] == nil {
			byID[tr.EngineID] = tr
			if tr.Synced == nil {
				unsettledIDs = append(unsettledIDs, tr.EngineID)
			}
		}
	}
	slices.Sort(unsettledIDs)
	return byID, unsettledIDs
}

func (s *CueSession) reset() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.rows = nil
	s.snap = nil
	s.byID = nil
	s.unsettledIDs = nil
	s.snapPath = ""
	s.snapIdent = fileIdent{}
	s.snapHdr = snapHeaderIdent{}
	s.bakKnown = false
	s.mdbScanValid = false
	s.mdbScanIdent = mdbCommitIdent{}
	s.mdbScanHdr = snapHeaderIdent{}
	s.mdbScanFileIdent = fileIdent{}
	s.mu.Unlock()
}

func (s *CueSession) invalidateSnapshot() {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.snap = nil
	s.byID = nil
	s.unsettledIDs = nil
	s.snapPath = ""
	s.snapIdent = fileIdent{}
	s.snapHdr = snapHeaderIdent{}
	s.bakKnown = false
	s.mdbScanValid = false
	s.mdbScanIdent = mdbCommitIdent{}
	s.mdbScanHdr = snapHeaderIdent{}
	s.mdbScanFileIdent = fileIdent{}
}

func (s *CueSession) afterOwnSave(saved savedSnapshot, preserveMDBScan bool, mdbIdent mdbCommitIdent) {
	if s == nil {
		return
	}
	var byID map[int64]*rbstate.Track
	var unsettledIDs []int64
	if saved.fileOK && saved.snap != nil {
		byID, unsettledIDs = indexSnapshotTracks(saved.snap)
	}
	s.mu.Lock()
	s.bakKnown = false
	if saved.fileOK && saved.snap != nil {
		s.snapPath = saved.path
		s.snapIdent = saved.file
		s.snapHdr = saved.hdr
		s.snap = saved.snap
		s.byID = byID
		s.unsettledIDs = unsettledIDs
	} else {
		s.snapPath = ""
		s.snapIdent = fileIdent{}
		s.snapHdr = snapHeaderIdent{}
		s.snap = nil
		s.byID = nil
		s.unsettledIDs = nil
	}
	if preserveMDBScan && saved.fileOK && saved.hdr.uuid != "" && saved.hdr.stamp != "" {
		s.mdbScanValid = true
		s.mdbScanIdent = mdbIdent
		s.mdbScanHdr = saved.hdr
		s.mdbScanFileIdent = saved.file
	} else {
		s.mdbScanValid = false
		s.mdbScanIdent = mdbCommitIdent{}
		s.mdbScanHdr = snapHeaderIdent{}
		s.mdbScanFileIdent = fileIdent{}
	}
	s.mu.Unlock()
}

func (s *CueSession) hasCleanMDBScan(cur mdbCommitIdent, ok bool, hdr snapHeaderIdent, snapFile fileIdent, snapOK bool) bool {
	if s == nil || !ok || !snapOK {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.mdbScanValid && s.mdbScanIdent == cur && s.mdbScanHdr == hdr && s.mdbScanFileIdent == snapFile
}

// cleanScan is what hasCleanMDBScan compares: the m.db commit identity and the snapshot file this
// session last found in sync with the export (ok false: none).
func (s *CueSession) cleanScan() (mdb mdbCommitIdent, snap fileIdent, ok bool) {
	if s == nil {
		return mdbCommitIdent{}, fileIdent{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.mdbScanIdent, s.mdbScanFileIdent, s.mdbScanValid
}

func (s *CueSession) recordCleanMDBScan(cur mdbCommitIdent, ok bool, hdr snapHeaderIdent, snapFile fileIdent, snapOK bool) {
	if s == nil {
		return
	}
	s.mu.Lock()
	if ok && snapOK && hdr.uuid != "" && hdr.stamp != "" {
		s.mdbScanValid = true
		s.mdbScanIdent = cur
		s.mdbScanHdr = hdr
		s.mdbScanFileIdent = snapFile
	} else {
		s.mdbScanValid = false
		s.mdbScanIdent = mdbCommitIdent{}
		s.mdbScanHdr = snapHeaderIdent{}
		s.mdbScanFileIdent = fileIdent{}
	}
	s.mu.Unlock()
}

func (s *CueSession) hasAnyRows() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.rows) > 0
}

func (s *CueSession) loadSnapshot(dbDir string) (*rbstate.Snapshot, map[int64]*rbstate.Track, error) {
	snap, byID, _, _, _, err := s.loadSnapshotHeader(dbDir, nil)
	return snap, byID, err
}

func (s *CueSession) loadSnapshotHeader(dbDir string, wantHdr *rbstate.Header) (*rbstate.Snapshot, map[int64]*rbstate.Track, []int64, fileIdent, bool, error) {
	path := filepath.Join(dbDir, rbstate.SnapshotName)
	ident, ok := statIdent(path)
	var want snapHeaderIdent
	haveWant := wantHdr != nil
	if haveWant {
		want = headerIdent(wantHdr)
	}
	if s != nil && ok {
		if !haveWant {
			if hdr, herr := rbstate.ReadHeader(dbDir); herr == nil {
				want = headerIdent(&hdr)
				haveWant = true
			}
		}
		s.mu.Lock()
		if s.snap != nil && s.snapPath == path && s.snapIdent == ident && (!haveWant || s.snapHdr == want) {
			snap, byID, unsettledIDs, snapIdent := s.snap, s.byID, s.unsettledIDs, s.snapIdent
			s.mu.Unlock()
			return snap, byID, unsettledIDs, snapIdent, true, nil
		}
		s.mu.Unlock()
	}
	if writeBackSnapshotLoadHook != nil {
		writeBackSnapshotLoadHook()
	}
	snap, err := rbstate.Load(dbDir)
	if err != nil {
		return nil, nil, nil, fileIdent{}, false, err
	}
	if ident2, ok2 := statIdent(path); ok2 {
		ident, ok = ident2, true
	}
	byID, unsettledIDs := indexSnapshotTracks(snap)
	loadedHdr := headerIdent(&snap.Header)
	if s != nil {
		var keysToClear *rekordbox.KeyCache
		s.mu.Lock()
		if s.snapHdr.uuid != "" && loadedHdr.uuid != "" && s.snapHdr.uuid != loadedHdr.uuid {
			keysToClear = s.keys
		}
		if s.mdbScanValid && (!ok || loadedHdr != s.mdbScanHdr || ident != s.mdbScanFileIdent) {
			s.mdbScanValid = false
			s.mdbScanIdent = mdbCommitIdent{}
			s.mdbScanHdr = snapHeaderIdent{}
			s.mdbScanFileIdent = fileIdent{}
		}
		// Any reload from disk clears cached row edit timestamps so a replaced snapshot never
		// suppresses work (normal saves already drained rows via take()).
		s.rows = nil
		s.bakKnown = false
		if ok {
			s.snapPath = path
			s.snapIdent = ident
			s.snapHdr = loadedHdr
			s.snap = snap
			s.byID = byID
			s.unsettledIDs = unsettledIDs
		} else {
			s.snapPath = ""
			s.snapIdent = fileIdent{}
			s.snapHdr = snapHeaderIdent{}
			s.snap = nil
			s.byID = nil
			s.unsettledIDs = nil
		}
		s.mu.Unlock()
		if keysToClear != nil {
			keysToClear.Clear()
		}
	}
	return snap, byID, unsettledIDs, ident, ok, nil
}

func (s *CueSession) repairStamp(snapStamp, backupRoot string) (string, bool) {
	dirIdent, dirOK := statIdent(backupRoot)
	if !dirOK {
		if s != nil {
			s.mu.Lock()
			s.bakKnown = false
			s.mu.Unlock()
		}
		return "", false
	}
	if s != nil {
		s.mu.Lock()
		if s.bakKnown && s.bakStampKey == snapStamp && s.bakRoot == backupRoot && s.bakRootIdent == dirIdent {
			st, has := s.bakRepairStamp, s.bakHasBackups
			s.mu.Unlock()
			return st, has
		}
		s.mu.Unlock()
	}
	if writeBackBackupWalkHook != nil {
		writeBackBackupWalkHook()
	}
	st, has := stickRepairStamp(snapStamp, backupRoot)
	if s != nil {
		s.mu.Lock()
		s.bakKnown = true
		s.bakStampKey = snapStamp
		s.bakRoot = backupRoot
		s.bakRootIdent = dirIdent
		s.bakRepairStamp = st
		s.bakHasBackups = has
		s.mu.Unlock()
	}
	return st, has
}

func (s *CueSession) has(key string, edit int64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.rows[key]
	return ok && r.edit == edit
}

func (s *CueSession) add(rows map[string]noted) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.rows == nil {
		s.rows = map[string]noted{}
	}
	maps.Copy(s.rows, rows)
}

// take returns what the session kept, with rows over it, and forgets it.
func (s *CueSession) take(rows map[string]noted) map[string]noted {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.rows
	s.rows = nil
	if out == nil {
		return rows
	}
	maps.Copy(out, rows)
	return out
}

// State is the import stamp used by the write-back gate.
type State struct {
	Header  rbstate.Header
	Current string
}

func (s State) Matches() bool { return s.Header.Stamp != "" && s.Header.Stamp == s.Current }

// exportNow is the export files on the stick and their stamp.
func exportNow(abs, layout string) ([]rbstate.FileSig, string, error) {
	resolver, err := compat.NewResolver(abs)
	if err != nil {
		return nil, "", err
	}
	sources, err := FindSources(resolver, abs)
	if err != nil {
		return nil, "", err
	}
	return sources, rbstate.Stamp(layout, sources, ""), nil
}

// ImportState reads only the snapshot header and current export file signatures.
func ImportState(mount string) (State, error) {
	var out State
	abs, err := filepath.Abs(mount)
	if err != nil {
		return out, err
	}
	if out.Header, err = rbstate.ReadHeader(filepath.Join(abs, "Engine Library", "Database2")); err != nil {
		return out, err
	}
	if _, out.Current, err = exportNow(abs, out.Header.Layout); err != nil {
		return out, err
	}
	// The job has compared every track's files with what was built for this stamp: verified,
	// although no window has run since (a re-export that changed no track file stages nothing).
	if h := out.Header; h.Pending.Verify && out.Matches() {
		if stage, err := rbstate.OpenStage(h.LibraryUUID); err == nil {
			if stage.Verified() == h.Stamp {
				out.Header.Pending.Verify = false
			}
			stage.Close()
		}
	}
	return out, nil
}

// NoteWriteBack refreshes the snapshot after a pass that read the export: the ANLZ files it
// wrote, the rows it found or brought in sync, and the export files as they are now, so the
// next insert does not take the pass's own writes for a re-export. The caller holds LockVolume.
func NoteWriteBack(mount string, written map[string][]rbstate.FileSig, rows map[string]noted, hashes recordHashes) error {
	_, err := noteWriteBackCtx(context.Background(), mount, written, rows, hashes, false, 0, false)
	return err
}

func noteWriteBackCtx(ctx context.Context, mount string, written map[string][]rbstate.FileSig, rows map[string]noted, hashes recordHashes, markRepaired bool, nextCursor int64, updateCursor bool) (savedSnapshot, error) {
	if err := ctx.Err(); err != nil {
		return savedSnapshot{}, err
	}
	abs, err := filepath.Abs(mount)
	if err != nil {
		return savedSnapshot{}, err
	}
	dbDir := filepath.Join(abs, "Engine Library", "Database2")
	snap, err := rbstate.Load(dbDir)
	if err != nil {
		return savedSnapshot{}, err
	}
	if err := ctx.Err(); err != nil {
		return savedSnapshot{}, err
	}
	for key, sigs := range written {
		if t, ok := snap.Tracks[rbstate.FoldPath(key)]; ok {
			t.Built.ANLZ = sigs
		}
	}
	for key, n := range rows {
		if t, ok := snap.Tracks[key]; ok {
			t.Edit, t.Synced = n.edit, n.digest
			if len(n.metaDigest) > 0 {
				t.MetaDigest = n.metaDigest
			}
			if len(n.written) > 0 {
				t.Written = n.written
			}
			if len(n.hotColors) == 32 || len(n.loopColors) == 32 {
				t.SyncedColorTag = bytes.Clone(n.digest)
				t.SyncedHotColors = bytes.Clone(n.hotColors)
				t.SyncedLoopColors = bytes.Clone(n.loopColors)
			} else if !bytes.Equal(t.SyncedColorTag, n.digest) {
				t.SyncedColorTag, t.SyncedHotColors, t.SyncedLoopColors = nil, nil, nil
			}
		}
	}
	applyRecordHashes(snap, hashes)
	var nextBrowseAt int64
	var nextBrowseStamp string
	if snap.Header.Mode == rbstate.ModeOnDemand {
		if snap.Header.BrowseStamp != "" {
			nextBrowseAt, nextBrowseStamp = snap.Header.BrowseAt, snap.Header.BrowseStamp
		} else if rbstate.BrowseIndexMatches(dbDir, snap.Header) {
			nextBrowseAt, nextBrowseStamp = snap.Header.Applied, snap.Header.Stamp
		}
	}
	if snap.Header.Sources, snap.Header.Stamp, err = exportNow(abs, snap.Header.Layout); err != nil {
		return savedSnapshot{}, err
	}
	if markRepaired {
		if st, ok := stickRepairStamp(snap.Header.Stamp, filepath.Join(abs, ".enginex-backup")); ok {
			snap.Header.RepairStamp = st
		} else {
			snap.Header.RepairStamp = ""
		}
	}
	if updateCursor {
		hasUnsettledAfter := false
		for _, t := range snap.Tracks {
			if t != nil && !t.Native && t.EngineID > nextCursor && t.Synced == nil {
				hasUnsettledAfter = true
				break
			}
		}
		if hasUnsettledAfter {
			snap.Header.SettleCursor = nextCursor
		} else {
			snap.Header.SettleCursor = 0
		}
	}
	snap.Header.BrowseAt, snap.Header.BrowseStamp = nextBrowseAt, nextBrowseStamp
	snap.Header.AllSettled = rbstate.ComputeAllSettled(snap)
	snap.Header.Applied = time.Now().Unix()
	if err := snap.SaveCtx(ctx, dbDir); err != nil {
		return savedSnapshot{}, err
	}
	snapPath := filepath.Join(dbDir, rbstate.SnapshotName)
	fi, fiOK := statIdent(snapPath)
	return savedSnapshot{
		path:   snapPath,
		snap:   snap,
		hdr:    headerIdent(&snap.Header),
		file:   fi,
		fileOK: fiOK,
	}, nil
}

func hasDjayOneLibrary(libs map[rbstate.LibraryKind]SourceLibrary) bool {
	if one, ok := libs[rbstate.OneLibrary]; ok && one.Lib != nil && one.Lib.DjayOneLibrary {
		return true
	}
	return false
}

func noteDjayOneLibraryCtx(ctx context.Context, mount string) (savedSnapshot, error) {
	if err := ctx.Err(); err != nil {
		return savedSnapshot{}, err
	}
	abs, err := filepath.Abs(mount)
	if err != nil {
		return savedSnapshot{}, err
	}
	dbDir := filepath.Join(abs, "Engine Library", "Database2")
	snap, err := rbstate.Load(dbDir)
	if err != nil {
		return savedSnapshot{}, err
	}
	snapPath := filepath.Join(dbDir, rbstate.SnapshotName)
	if snap.Header.DjayOneLibrary {
		fi, fiOK := statIdent(snapPath)
		return savedSnapshot{path: snapPath, snap: snap, hdr: headerIdent(&snap.Header), file: fi, fileOK: fiOK}, nil
	}
	if snap.Header.Mode == rbstate.ModeOnDemand && snap.Header.BrowseStamp == "" && rbstate.BrowseIndexMatches(dbDir, snap.Header) {
		snap.Header.BrowseAt, snap.Header.BrowseStamp = snap.Header.Applied, snap.Header.Stamp
	}
	snap.Header.DjayOneLibrary = true
	snap.Header.Applied = time.Now().Unix()
	if err := snap.SaveCtx(ctx, dbDir); err != nil {
		return savedSnapshot{}, err
	}
	fi, fiOK := statIdent(snapPath)
	return savedSnapshot{
		path:   snapPath,
		snap:   snap,
		hdr:    headerIdent(&snap.Header),
		file:   fi,
		fileOK: fiOK,
	}, nil
}

// WriteBackCues writes changed deck cues, loops, and editable metadata to the ANLZ files and
// every source library named by the snapshot (design 1.6). It never uses pdbImportKey.
func WriteBackCues(ctx context.Context, mountPath string, opts WriteBackOptions) (WriteBackResult, error) {
	start := time.Now()
	p := &pass{opts: opts, phase: map[string]time.Duration{}}
	if p.opts.Session == nil {
		p.opts.Session = &CueSession{}
	}
	skip, err := p.run(ctx, mountPath)
	res := p.res
	p.phase["total"] = time.Since(start)
	res.PhasesMS = map[string]int64{}
	for _, n := range phaseNames {
		res.PhasesMS[n] = p.phase[n].Milliseconds()
	}
	if skip != "" {
		log.Printf("rb-bridge: cue write-back skipped on %s: %s", mountPath, skip)
		return res, err
	}
	kind, outcome := "manual", "done"
	if opts.DryRun {
		kind = "dry-run"
	} else if opts.OnEject {
		kind = "eject"
	} else if opts.Settled != nil {
		kind = "watcher"
	}
	if err != nil {
		outcome = "stopped: " + err.Error()
	}
	ms := res.PhasesMS
	log.Printf("rb-bridge: cue write-back of %s %s: %d tracks, %d read, %d changed; ms: candidates %d, key %d, decrypt %d, edit %d, encrypt %d, write %d, total %d; %d files, %d bytes written; pass: %s",
		mountPath, outcome, res.TracksChecked, res.TracksRead, res.TracksChanged,
		ms["candidates"], ms["key"], ms["decrypt"], ms["edit"], ms["encrypt"], ms["write"], ms["total"], res.FilesUpdated, res.BytesWritten, kind)
	for i, ch := range res.Changes {
		if i >= 20 {
			log.Printf("rb-bridge: cue write-back %s: ... (%d more changed tracks)", mountPath, len(res.Changes)-20)
			break
		}
		log.Printf("rb-bridge: cue write-back %s changed track %d (%s): %s", mountPath, ch.EngineID, ch.Rel, strings.Join(ch.Fields, ", "))
	}
	return res, err
}

// pass is one write-back pass on a stick.
type pass struct {
	opts        WriteBackOptions
	mount       string // absolute
	r           *compat.Resolver
	keys        *rekordbox.KeyCache
	preparedOne *rekordbox.PreparedOneLibrary
	res         WriteBackResult
	phase       map[string]time.Duration
}

func (p *pass) closePrepared() {
	if p.preparedOne != nil {
		_ = p.preparedOne.Close()
		p.preparedOne = nil
	}
}

// dbCandidate is an Engine row a pass compares with the export.
type dbCandidate struct {
	key                  string
	engineID             int64
	track                *rbstate.Track
	beatData, trackData  []byte
	quickCues, loops     []byte
	activeLoops          int64
	metadata             rekordbox.Metadata
	metaDigest           []byte
	writtenDigest        []byte
	rawWrittenDigest     []byte
	filledWritten        []byte
	filledWrittenNoMain  []byte
	filledBeats          []byte
	filledCues           []byte
	filledLoops          []byte
	hasFilledActiveLoops bool
	filledActiveLoops    int64
	now                  noted // the row as this pass read it
}

type trackChange struct {
	candidate     dbCandidate
	refs          map[rbstate.LibraryKind]rekordbox.Track
	cues          []rekordbox.Cue    // ANLZ layout-repair cues (when anlzCueRepair)
	anlzCues      [3][]rekordbox.Cue // per-variant merged cues (.DAT, .EXT, .2EX)
	anlzVariant   [3]bool            // per-variant cue diff flags (.DAT, .EXT, .2EX)
	oneCues       []rekordbox.Cue    // OneLibrary merged cues (when oneCuesDiff)
	beats         []rekordbox.Beat
	bpm           float64
	analysis      string // set when cuesDiff, anlzCueRepair, or gridDiff
	cuesDiff      bool
	anlzCuesDiff  bool // any ANLZ cue variant differs from merged deck cues
	oneCuesDiff   bool // OneLibrary cue rows differ from merged deck cues
	anlzCueRepair bool // ANLZ cue-section layout repair only (does not write m.db or reset OneLibrary marks)
	repairVariant [3]bool
	gridDiff      bool
	metadata      map[rbstate.LibraryKind]bool
	diff          WriteBackTrackDiff
}

// run is the pass; a non-empty skip is why the gate refused it.
func (p *pass) run(ctx context.Context, mountPath string) (skip string, err error) {
	defer p.closePrepared()
	if p.mount, err = filepath.Abs(mountPath); err != nil {
		return "", err
	}
	if st, err := os.Stat(p.mount); err != nil || !st.IsDir() {
		return "", fmt.Errorf("writeback: mount path unavailable: %s", mountPath)
	}
	if !p.opts.DryRun {
		if fs := (syscall.Statfs_t{}); syscall.Statfs(p.mount, &fs) != nil || fs.Flags&0x1 != 0 { // ST_RDONLY
			return "", fmt.Errorf("writeback: stick is read-only: %s", p.mount)
		}
	}
	if !p.opts.SkipPreparingCheck && !p.opts.OnEject {
		// The status of a job that was killed is no conversion: it is removed here.
		if ConversionInProgress(getUSBPreparingFlagPath()) {
			return "conversion is in progress", errConverting
		}
	}
	// Design 1.6: fast read-only gate check before locking so stock sticks bail immediately.
	st, err := ImportState(p.mount)
	switch {
	case err != nil:
		return "import state unavailable", nil
	case !st.Matches():
		return "import stamp does not match the current export", nil
	case !st.Header.Pending.None():
		return "import has pending work", nil
	}
	if writeBackBeforeLockHook != nil {
		writeBackBeforeLockHook()
	}
	if !p.opts.DryRun {
		unlock, err := rbstate.LockVolume(p.mount, 0)
		if err != nil {
			return "", fmt.Errorf("%w: %w", errVolumeBusy, err)
		}
		defer unlock()
		// Re-check import state under the volume lock before binding the snapshot.
		st, err = ImportState(p.mount)
		switch {
		case err != nil:
			p.opts.Session.reset()
			return "import state unavailable", nil
		case !st.Matches():
			p.opts.Session.reset()
			return "import stamp does not match the current export", nil
		case !st.Header.Pending.None():
			p.opts.Session.reset()
			return "import has pending work", nil
		}
	}
	dbDir := filepath.Join(p.mount, "Engine Library", "Database2")
	snap, byID, unsettledIDs, snapIdent, snapIdentOK, err := p.opts.Session.loadSnapshotHeader(dbDir, &st.Header)
	if err != nil {
		p.opts.Session.reset()
		return "snapshot is unavailable", nil
	}
	if snap.Header.DjayOneLibrary {
		p.res.TracksChecked = len(byID)
		p.res.SkippedReason = "djay-onelibrary"
		if curMDBIdent, mdbOK := readMDBCommitIdent(dbDir); mdbOK {
			p.opts.Session.recordCleanMDBScan(curMDBIdent, true, headerIdent(&snap.Header), snapIdent, snapIdentOK)
		}
		return "djay OneLibrary write-back is disabled to protect existing djay cues", nil
	}
	if p.keys = p.opts.Session.keys; p.keys == nil {
		p.keys = newKeyCache()
		defer p.keys.Clear()
	}
	deriveBefore := p.keys.DeriveTime()
	defer func() { p.phase["key"] = p.keys.DeriveTime() - deriveBefore }()

	mDB := filepath.Join(dbDir, "m.db")
	if _, err := os.Stat(mDB); err != nil {
		return "", fmt.Errorf("writeback: Engine library not found: %w", err)
	}
	if p.r, err = compat.NewResolver(p.mount); err != nil {
		return "", err
	}
	query, settle := "mode=ro&_pragma=busy_timeout(5000)&_pragma=query_only(1)", func() error { return nil }
	if p.opts.Settled != nil {
		// The watcher reads m.db as it is after a quiet period, and drops what it read when
		// Engine wrote meanwhile. With no live WAL it uses immutable=1 to avoid reader locks;
		// when a nonempty/unknown WAL exists it uses a normal read-only connection so
		// committed uncheckpointed WAL edits are still visible.
		settle = p.opts.Settled
		if !hasLiveWAL(dbDir) {
			query = "mode=ro&immutable=1"
		}
	}
	db, err := sql.Open("sqlite", (&url.URL{Scheme: "file", Path: mDB, RawQuery: query}).String())
	if err != nil {
		return "", err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	_, _ = db.ExecContext(ctx, "PRAGMA cache_size=-16384")

	started := time.Now()
	cs, err := readCandidates(ctx, db, dbDir, snap, byID, unsettledIDs, snapIdent, snapIdentOK, p.opts)
	if err != nil {
		return "", err
	}
	p.res.TracksChecked, p.res.TracksRead, p.res.PendingSettle = cs.checked, cs.read, cs.pendingSettle
	p.phase["candidates"] = time.Since(started)

	backupRoot := filepath.Join(p.mount, ".enginex-backup")
	curRepairStamp, hasBackups := p.opts.Session.repairStamp(snap.Header.Stamp, backupRoot)
	repairAlreadyDone := !hasBackups || snap.Header.RepairStamp == curRepairStamp
	needRepair := !p.opts.OnEject && hasBackups && !repairAlreadyDone
	markRepaired := needRepair || (repairAlreadyDone && snap.Header.RepairStamp != "")

	var libs map[rbstate.LibraryKind]SourceLibrary
	var changes []trackChange
	var matched map[string]bool
	if len(cs.rows) > 0 {
		libs, err = p.readLibraries(ctx, cs.rows, needRepair)
		if err != nil {
			return "", err
		}
		if hasDjayOneLibrary(libs) {
			p.res.SkippedReason = "djay-onelibrary"
			if !p.opts.DryRun && settle() == nil {
				if saved, serr := noteDjayOneLibraryCtx(ctx, p.mount); serr == nil {
					p.opts.Session.afterOwnSave(saved, cs.mdbIdentOK, cs.mdbIdent)
				}
			}
			return "djay OneLibrary write-back is disabled to protect existing djay cues", nil
		}
		changes, matched, err = buildChanges(ctx, p.r, libs, cs.rows)
		if err != nil {
			return "", err
		}
	}
	if needRepair {
		libs, err = p.readRepairLibraries(ctx, libs)
		if err != nil {
			return "", err
		}
		if hasDjayOneLibrary(libs) {
			p.res.SkippedReason = "djay-onelibrary"
			if !p.opts.DryRun && settle() == nil {
				if saved, serr := noteDjayOneLibraryCtx(ctx, p.mount); serr == nil {
					p.opts.Session.afterOwnSave(saved, cs.mdbIdentOK, cs.mdbIdent)
				}
			}
			return "djay OneLibrary write-back is disabled to protect existing djay cues", nil
		}
		changes = planANLZLayoutRepairs(p.r, p.mount, snap, libs, changes)
	}
	if len(cs.rows) == 0 && len(changes) == 0 {
		// Nothing to compare with the export and no EngineX-written ANLZ files need repair:
		// no export file of the stick is read or decrypted. Persist baseline Synced digests,
		// settle cursor, or the one-time repair stamp once so future passes skip repeat work.
		if settle() != nil {
			return "", errNotQuiet
		}
		if p.opts.DryRun {
			return "", nil
		}
		if cs.needSaveSynced || cs.updateCursor || needRepair {
			if err := ctx.Err(); err != nil {
				return "", err
			}
			saved, err := noteWriteBackCtx(ctx, p.mount, nil, p.opts.Session.take(cs.insync), nil, markRepaired, cs.nextCursor, cs.updateCursor)
			if err != nil {
				return "", err
			}
			p.opts.Session.afterOwnSave(saved, cs.mdbIdentOK, cs.mdbIdent)
			return "", nil
		}
		p.opts.Session.add(cs.insync)
		if cs.mdbIdentOK {
			p.opts.Session.recordCleanMDBScan(cs.mdbIdent, true, headerIdent(&snap.Header), snapIdent, snapIdentOK)
		}
		return "", nil
	}
	if err := settle(); err != nil {
		return "", err
	}
	allResolved := cs.mdbIdentOK
	// A row compared with every library that holds it is in sync once this pass is done.
	for _, row := range cs.rows {
		if matched[row.key] {
			n := row.now
			if len(row.beatData) > 0 && len(row.quickCues) > 0 && len(row.loops) > 0 && len(row.writtenDigest) > 0 {
				n.written = row.writtenDigest
			}
			cs.insync[row.key] = n
		} else {
			allResolved = false
		}
	}
	if len(changes) > 0 {
		p.res.TracksChanged = len(changes)
		p.res.Changes = make([]WriteBackTrackDiff, 0, len(changes))
		for _, ch := range changes {
			p.res.Changes = append(p.res.Changes, ch.diff)
		}
	}
	if p.opts.DryRun {
		return "", nil
	}
	if len(changes) == 0 {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		saved, err := noteWriteBackCtx(ctx, p.mount, nil, p.opts.Session.take(cs.insync), nil, markRepaired, cs.nextCursor, cs.updateCursor)
		if err != nil {
			return "", err
		}
		p.opts.Session.afterOwnSave(saved, allResolved, cs.mdbIdent)
		return "", nil
	}
	written, hashes, err := p.write(ctx, libs, changes)
	if err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	saved, err := noteWriteBackCtx(ctx, p.mount, written, p.opts.Session.take(cs.insync), hashes, markRepaired, cs.nextCursor, cs.updateCursor)
	if err != nil {
		return "", err
	}
	p.opts.Session.afterOwnSave(saved, allResolved, cs.mdbIdent)
	writeBackCut("state")
	_ = rbstate.RemoveFile(filepath.Join(dbDir, writeBackMarkName))
	return "", nil
}

type candidateSet struct {
	rows           []dbCandidate    // differ from what the stick is known to hold: compared with the export
	insync         map[string]noted // read, and still what the stick holds
	needSaveSynced bool             // an in-sync row lacked a persisted Synced digest (e.g., legacy adopt)
	pendingSettle  int              // historical Synced==nil rows deferred to subsequent idle batches
	updateCursor   bool
	nextCursor     int64
	dirtyCapped    bool
	mdbIdent       mdbCommitIdent
	mdbIdentOK     bool
	checked        int
	read           int
}

type filledStageRow struct {
	id             int64
	written        []byte
	writtenNoMain  []byte
	beats          []byte
	cues           []byte
	loops          []byte
	hasActiveLoops bool
	activeLoops    int64
}

func validStageUUID(uuid string) bool {
	return uuid != "" && uuid != "." && uuid != ".." && !strings.ContainsAny(uuid, "/\\\x00")
}

func readFilledStage(snap *rbstate.Snapshot) map[string]filledStageRow {
	if writeBackFilledReadHook != nil {
		writeBackFilledReadHook()
	}
	out := map[string]filledStageRow{}
	root, err := rbstate.StageRoot()
	if err != nil || snap == nil || !validStageUUID(snap.LibraryUUID) {
		return out
	}
	b, err := os.ReadFile(filepath.Join(root, snap.LibraryUUID, "filled.jsonl"))
	if err != nil {
		return out
	}
	var stage *rbstate.Stage
	var entries map[string]*rbstate.Staged
	if s, err := rbstate.OpenStage(snap.LibraryUUID); err == nil {
		stage = s
		defer stage.Close()
		entries, _, _ = stage.Entries()
	}
	for _, line := range bytes.Split(b, []byte{'\n'}) {
		var f struct {
			ID   int64  `json:"id"`
			K    string `json:"k"`
			WR   []byte `json:"wr"`
			WRNM []byte `json:"wrnm"`
			AL   *int64 `json:"al"`
			V    int    `json:"v"`
			W    string `json:"w"`
		}
		if json.Unmarshal(line, &f) != nil || f.ID == 0 || f.K == "" || (len(f.WR) == 0 && len(f.WRNM) == 0) {
			continue
		}
		row := filledStageRow{id: f.ID, written: f.WR, writtenNoMain: f.WRNM}
		if f.AL != nil {
			row.hasActiveLoops = true
			row.activeLoops = *f.AL
		}
		if stage != nil && entries != nil {
			if e := entries[f.K]; e != nil {
				full, rerr := stage.Read(e)
				if rerr != nil || full.Digest == nil || !bytes.Equal(full.Digest, f.WR) {
					// A newer stage entry exists and disagrees (or cannot be read); never accept
					// an older filled.jsonl digest (wr or wrnm) in its place.
					continue
				}
				row.beats, row.cues, row.loops = full.Perf.Beats, full.Perf.QuickCues, full.Perf.Loops
				if !row.hasActiveLoops {
					row.hasActiveLoops = true
					row.activeLoops = int64(e.ActiveLoops)
				}
				out[f.K] = row
				continue
			}
		}
		if f.V != 0 && f.V != rbstate.Rules {
			continue
		}
		if tr := snap.Tracks[f.K]; tr != nil && tr.Row != "" && f.W != "" && f.W != tr.Row {
			continue
		}
		out[f.K] = row
	}
	return out
}

func writtenDigestIgnoringMainCueTail(beats, cues, loops []byte) []byte {
	h := sha256.New()
	for i, blob := range [][]byte{beats, cues} {
		raw, err := enginedb.QUncompress(blob, 8<<20)
		if err != nil {
			raw = blob
		}
		if i == 1 {
			raw = normalizeMainCueForWrittenDigest(raw)
		}
		var n [8]byte
		binary.BigEndian.PutUint64(n[:], uint64(len(raw)))
		_, _ = h.Write(n[:])
		_, _ = h.Write(raw)
	}
	_, _ = h.Write(loops)
	return h.Sum(nil)[:16]
}

func normalizeMainCueForWrittenDigest(raw []byte) []byte {
	if len(raw) < 8 || binary.BigEndian.Uint64(raw) != 8 {
		return raw
	}
	off := 8
	for i := 0; i < 8; i++ {
		if off >= len(raw) || len(raw)-off-1 < int(raw[off])+12 {
			return raw
		}
		off += 1 + int(raw[off]) + 12
	}
	if off+17 != len(raw) {
		return raw
	}
	out := append([]byte(nil), raw...)
	if out[off+8] == 0 {
		clear(out[off : off+8])
	}
	clear(out[off+9:])
	return out
}

func filledActiveLoopsDiffer(row dbCandidate) bool {
	if row.hasFilledActiveLoops {
		return row.activeLoops != row.filledActiveLoops
	}
	return row.activeLoops != 0
}

func cueStateMatchesFastBase(row dbCandidate) bool {
	if row.track == nil || !row.track.FastKnown {
		return false
	}
	return bytes.Equal(
		enginedb.SyncedDigest(nil, row.quickCues, row.loops, row.activeLoops, "", "", ""),
		enginedb.SyncedDigest(nil, row.track.FastCues, row.track.FastLoops, int64(row.track.FastActive), "", "", ""),
	)
}

func syncedWasUnknownCues(row dbCandidate, refs map[rbstate.LibraryKind]rekordbox.Track) bool {
	if row.track == nil || len(row.track.Synced) == 0 {
		return false
	}
	matchesUnknownMeta := func(genre, comment, label string) bool {
		if bytes.Equal(row.track.Synced, enginedb.SyncedDigest(nil, nil, nil, 0, genre, comment, label)) {
			return true
		}
		if len(row.loops) > 0 && bytes.Equal(row.track.Synced, enginedb.SyncedDigest(nil, nil, row.loops, row.activeLoops, genre, comment, label)) {
			return true
		}
		if len(row.quickCues) > 0 && bytes.Equal(row.track.Synced, enginedb.SyncedDigest(nil, row.quickCues, nil, 0, genre, comment, label)) {
			return true
		}
		return false
	}
	if matchesUnknownMeta(row.metadata.Genre, row.metadata.Comment, row.metadata.Label) {
		return true
	}
	for _, tr := range refs {
		if matchesUnknownMeta(tr.Genre, tr.Comment, tr.Label) {
			return true
		}
	}
	return false
}

func cueStateMatchesSynced(row dbCandidate, refs map[rbstate.LibraryKind]rekordbox.Track) bool {
	if row.track == nil || len(row.track.Synced) == 0 {
		return false
	}
	for _, tr := range refs {
		if bytes.Equal(row.track.Synced, enginedb.SyncedDigest(nil, row.quickCues, row.loops, row.activeLoops, tr.Genre, tr.Comment, tr.Label)) {
			return true
		}
	}
	return false
}

func needsCueRead(row dbCandidate) bool {
	if len(row.trackData) == 0 || (len(row.quickCues) == 0 && len(row.loops) == 0) || row.track == nil {
		return false
	}
	if row.track.Synced != nil && len(row.now.digest) > 0 && bytes.Equal(row.track.Synced, row.now.digest) {
		return false
	}
	if len(row.filledCues) > 0 {
		if filledActiveLoopsDiffer(row) {
			return true
		}
		return !bytes.Equal(writtenDigestIgnoringMainCueTail(row.beatData, row.quickCues, row.loops), writtenDigestIgnoringMainCueTail(row.filledBeats, row.filledCues, row.filledLoops))
	}
	if len(row.filledWritten) > 0 || len(row.filledWrittenNoMain) > 0 {
		if filledActiveLoopsDiffer(row) {
			return true
		}
		if len(row.filledWritten) > 0 && (bytes.Equal(row.writtenDigest, row.filledWritten) || bytes.Equal(row.rawWrittenDigest, row.filledWritten)) {
			return false
		}
		if len(row.filledWrittenNoMain) > 0 && bytes.Equal(writtenDigestIgnoringMainCueTail(row.beatData, row.quickCues, row.loops), row.filledWrittenNoMain) {
			return false
		}
		return true
	}
	if len(row.track.Written) == 0 {
		if len(row.track.Synced) > 0 {
			return true
		}
		if row.track.Perf == rbstate.PerfDeck {
			if row.track.FastKnown {
				return !cueStateMatchesFastBase(row)
			}
			return true
		}
		return false
	}
	if bytes.Equal(row.writtenDigest, row.track.Written) || bytes.Equal(row.rawWrittenDigest, row.track.Written) {
		return row.track.Synced != nil
	}
	if row.track.Synced == nil && enginedb.UnadjustedLegacyMatches(row.beatData, row.quickCues, row.loops, nil, row.track.Written) {
		return false
	}
	return true
}

func beatDataBlobsEqual(a, b []byte) bool {
	if bytes.Equal(a, b) {
		return true
	}
	ra, ea := enginedb.QUncompress(a, 8<<20)
	if ea != nil {
		ra = a
	}
	rb, eb := enginedb.QUncompress(b, 8<<20)
	if eb != nil {
		rb = b
	}
	return bytes.Equal(ra, rb)
}

func needsGridRead(row dbCandidate) bool {
	if len(row.beatData) == 0 || row.track == nil {
		return false
	}
	if len(row.filledBeats) > 0 {
		return !beatDataBlobsEqual(row.beatData, row.filledBeats)
	}
	if len(row.filledWritten) > 0 || len(row.filledWrittenNoMain) > 0 {
		if len(row.filledWritten) > 0 && (bytes.Equal(row.writtenDigest, row.filledWritten) || bytes.Equal(row.rawWrittenDigest, row.filledWritten)) {
			return false
		}
		if len(row.filledWrittenNoMain) > 0 && bytes.Equal(writtenDigestIgnoringMainCueTail(row.beatData, row.quickCues, row.loops), row.filledWrittenNoMain) {
			return false
		}
		return beatDataHasAdjustedEdit(row.beatData)
	}
	if len(row.track.Written) > 0 {
		if bytes.Equal(row.writtenDigest, row.track.Written) || bytes.Equal(row.rawWrittenDigest, row.track.Written) {
			return false
		}
		if row.track.Synced == nil && enginedb.UnadjustedLegacyMatches(row.beatData, row.quickCues, row.loops, nil, row.track.Written) {
			return false
		}
		// Written hashes beats+cues+loops together: only read the beat grid when the deck
		// explicitly wrote an adjusted grid (adjusted_grid != default_grid), so cue-only
		// edits and Engine auto-analysis never trigger spurious grid rewrites.
		return beatDataHasAdjustedEdit(row.beatData)
	}
	// Synced does not hash beatData: without a grid baseline (Written, filled stage, or
	// deck-edited PerfDeck), never overwrite the export beat grid.
	if row.track.Perf != rbstate.PerfDeck {
		return false
	}
	return beatDataHasAdjustedEdit(row.beatData)
}

func appendCandidateRow(c dbCandidate, filled map[string]filledStageRow, out *candidateSet) {
	out.read++
	c.metaDigest = enginedb.MetadataDigest(c.metadata.Genre, c.metadata.Comment, c.metadata.Label)
	c.now.metaDigest = c.metaDigest
	c.now.digest = enginedb.SyncedDigest(nil, c.quickCues, c.loops, c.activeLoops, c.metadata.Genre, c.metadata.Comment, c.metadata.Label)
	c.writtenDigest = enginedb.WrittenDigest(c.beatData, c.quickCues, c.loops)
	c.rawWrittenDigest = enginedb.RawWrittenDigest(c.beatData, c.quickCues, c.loops)
	if f, ok := filled[c.key]; ok && f.id == c.engineID && len(c.track.Written) == 0 {
		c.filledWritten, c.filledWrittenNoMain = f.written, f.writtenNoMain
		c.filledBeats, c.filledCues, c.filledLoops = f.beats, f.cues, f.loops
		c.hasFilledActiveLoops, c.filledActiveLoops = f.hasActiveLoops, f.activeLoops
	}
	if c.track.Synced != nil && bytes.Equal(c.track.Synced, c.now.digest) && !needsGridRead(c) {
		out.insync[c.key] = c.now
		return
	}
	if len(c.track.MetaDigest) > 0 && bytes.Equal(c.track.MetaDigest, c.metaDigest) && !needsCueRead(c) && !needsGridRead(c) {
		if len(c.track.Written) == 0 && len(c.trackData) > 0 && len(c.beatData) > 0 && len(c.quickCues) > 0 && len(c.loops) > 0 && len(c.writtenDigest) > 0 {
			c.now.written = c.writtenDigest
		}
		if c.track.Synced == nil {
			out.needSaveSynced = true
			if deck, err := enginedb.ParseDeckCuesAndLoops(c.trackData, c.quickCues, c.loops, c.activeLoops); err == nil {
				c.now.hotColors, c.now.loopColors = extractSettledCueColors(c, deck, true)
			}
		}
		out.insync[c.key] = c.now
		return
	}
	out.rows = append(out.rows, c)
}

const (
	onEjectMaxDirty  = 64
	candidateIDChunk = 64
)

func queryDirtyByIDs(ctx context.Context, db *sql.DB, ids []int64, byID map[int64]*rbstate.Track, sess *CueSession, out *[]dbCandidate) error {
	for start := 0; start < len(ids); start += candidateIDChunk {
		if err := ctx.Err(); err != nil {
			return err
		}
		chunk := ids[start:min(start+candidateIDChunk, len(ids))]
		placeholders := strings.Repeat("?,", len(chunk))
		placeholders = placeholders[:len(placeholders)-1]
		args := make([]any, len(chunk))
		for i, id := range chunk {
			args[i] = id
		}
		q := `SELECT id, COALESCE(lastEditTime,0) FROM Track WHERE path IS NOT NULL AND id IN (` + placeholders + `)`
		rows, err := db.QueryContext(ctx, q, args...)
		if err != nil {
			return err
		}
		for rows.Next() {
			var id, edit int64
			if err := rows.Scan(&id, &edit); err != nil {
				_ = rows.Close()
				return err
			}
			tr := byID[id]
			if tr == nil || tr.Native || edit == tr.Edit || sess.has(tr.Key, edit) {
				continue
			}
			*out = append(*out, dbCandidate{engineID: id, key: tr.Key, track: tr, now: noted{edit: edit}})
		}
		if err := rows.Close(); err != nil {
			return err
		}
	}
	return nil
}

// readCandidates finds the rows a pass has to compare with the export. Unchanged m.db commits
// skip Track scanning altogether via mdbCommitIdent; historical Synced==nil settles advance a
// persisted SettleCursor directly in memory, and PerformanceData loads strictly via chunked
// ID-filtered queries so unselected rows never cross SQLite->Go.
func readCandidates(ctx context.Context, db *sql.DB, dbDir string, snap *rbstate.Snapshot, byID map[int64]*rbstate.Track, unsettledIDs []int64, snapIdent fileIdent, snapIdentOK bool, opts WriteBackOptions) (candidateSet, error) {
	out := candidateSet{insync: map[string]noted{}, checked: len(byID)}
	if len(byID) == 0 {
		return out, nil
	}

	curMDBIdent, mdbOK := readMDBCommitIdent(dbDir)
	var dirtyReads []dbCandidate
	if !opts.Session.hasCleanMDBScan(curMDBIdent, mdbOK, headerIdent(&snap.Header), snapIdent, snapIdentOK) {
		if writeBackDirtyScanHook != nil {
			writeBackDirtyScanHook()
		}
		if len(byID) <= candidateIDChunk {
			ids := make([]int64, 0, len(byID))
			for id := range byID {
				ids = append(ids, id)
			}
			slices.Sort(ids)
			if err := queryDirtyByIDs(ctx, db, ids, byID, opts.Session, &dirtyReads); err != nil {
				return out, err
			}
		} else {
			editCounts := make(map[int64]int, 8)
			var modeEdit int64
			bestCount := -1
			for _, tr := range byID {
				cnt := editCounts[tr.Edit] + 1
				editCounts[tr.Edit] = cnt
				if cnt > bestCount {
					bestCount = cnt
					modeEdit = tr.Edit
				}
			}
			handled := make(map[int64]bool)
			qrows, err := db.QueryContext(ctx, `SELECT id, COALESCE(lastEditTime,0) FROM Track WHERE path IS NOT NULL AND COALESCE(lastEditTime,0) != ?`, modeEdit)
			if err != nil {
				return out, err
			}
			scanned := 0
			for qrows.Next() {
				if scanned&255 == 0 {
					if err := ctx.Err(); err != nil {
						_ = qrows.Close()
						return out, err
					}
				}
				scanned++
				var id, edit int64
				if err := qrows.Scan(&id, &edit); err != nil {
					_ = qrows.Close()
					return out, err
				}
				handled[id] = true
				tr := byID[id]
				if tr == nil || tr.Native || edit == tr.Edit || opts.Session.has(tr.Key, edit) {
					continue
				}
				dirtyReads = append(dirtyReads, dbCandidate{engineID: id, key: tr.Key, track: tr, now: noted{edit: edit}})
			}
			if err := qrows.Close(); err != nil {
				return out, err
			}
			var remainingNonMode []int64
			for id, tr := range byID {
				if tr.Edit != modeEdit && !handled[id] {
					remainingNonMode = append(remainingNonMode, id)
				}
			}
			slices.Sort(remainingNonMode)
			if len(remainingNonMode) > 0 {
				if err := queryDirtyByIDs(ctx, db, remainingNonMode, byID, opts.Session, &dirtyReads); err != nil {
					return out, err
				}
			}
		}

		maxDirty := opts.DirtyBatch
		if maxDirty == 0 && opts.OnEject {
			maxDirty = onEjectMaxDirty
		}
		if maxDirty > 0 && len(dirtyReads) > maxDirty {
			sort.Slice(dirtyReads, func(i, j int) bool {
				if dirtyReads[i].now.edit != dirtyReads[j].now.edit {
					return dirtyReads[i].now.edit > dirtyReads[j].now.edit
				}
				return dirtyReads[i].engineID < dirtyReads[j].engineID
			})
			dirtyReads = dirtyReads[:maxDirty]
			out.dirtyCapped = true
		}
	}

	dirtySet := make(map[int64]bool, len(dirtyReads))
	for _, c := range dirtyReads {
		dirtySet[c.engineID] = true
	}

	unsettled := unsettledIDs
	if len(dirtySet) > 0 || opts.Session.hasAnyRows() {
		filtered := make([]int64, 0, len(unsettledIDs))
		for _, id := range unsettledIDs {
			tr := byID[id]
			if tr == nil || tr.Native || tr.Synced != nil || dirtySet[id] || opts.Session.has(tr.Key, tr.Edit) {
				continue
			}
			filtered = append(filtered, id)
		}
		unsettled = filtered
	}

	var settleReads []dbCandidate
	switch {
	case opts.OnEject:
		out.pendingSettle = len(unsettled)
	case len(unsettled) > 0:
		cursor := snap.Header.SettleCursor
		startIdx := sort.Search(len(unsettled), func(i int) bool { return unsettled[i] > cursor })
		if startIdx >= len(unsettled) {
			startIdx = 0
		}
		pool := unsettled[startIdx:]
		batch := pool
		if opts.SettleBatch > 0 && len(pool) > opts.SettleBatch {
			batch = pool[:opts.SettleBatch]
		}
		for _, id := range batch {
			tr := byID[id]
			settleReads = append(settleReads, dbCandidate{engineID: id, key: tr.Key, track: tr, now: noted{edit: tr.Edit}})
		}
		out.pendingSettle = len(unsettled) - len(batch)
		out.updateCursor = true
		out.nextCursor = batch[len(batch)-1]
	}

	reads := make([]dbCandidate, 0, len(dirtyReads)+len(settleReads))
	reads = append(reads, dirtyReads...)
	reads = append(reads, settleReads...)
	if len(reads) == 0 {
		if curMDBIdent2, ok2 := readMDBCommitIdent(dbDir); mdbOK && ok2 && curMDBIdent == curMDBIdent2 && !out.dirtyCapped {
			out.mdbIdent, out.mdbIdentOK = curMDBIdent, true
		}
		return out, nil
	}

	sort.Slice(reads, func(i, j int) bool { return reads[i].engineID < reads[j].engineID })
	byCandID := make(map[int64]dbCandidate, len(reads))
	for _, c := range reads {
		byCandID[c.engineID] = c
	}

	var filled map[string]filledStageRow
	for _, c := range reads {
		if len(c.track.Written) == 0 {
			filled = readFilledStage(snap)
			break
		}
	}

	for start := 0; start < len(reads); start += candidateIDChunk {
		if err := ctx.Err(); err != nil {
			return out, err
		}
		chunk := reads[start:min(start+candidateIDChunk, len(reads))]
		placeholders := strings.Repeat("?,", len(chunk))
		placeholders = placeholders[:len(placeholders)-1]
		args := make([]any, len(chunk))
		for i, c := range chunk {
			args[i] = c.engineID
		}
		q := `SELECT t.id, COALESCE(t.lastEditTime,0), COALESCE(t.path,''), COALESCE(t.genre,''), COALESCE(t.comment,''), COALESCE(t.label,''), p.beatData, p.trackData, p.quickCues, p.loops, COALESCE(p.activeOnLoadLoops,0)
			FROM Track t LEFT JOIN PerformanceData p ON p.trackId=t.id WHERE t.id IN (` + placeholders + `) ORDER BY t.id`
		qrows, err := db.QueryContext(ctx, q, args...)
		if err != nil {
			return out, err
		}
		for qrows.Next() {
			var id, edit int64
			var tpath string
			var c dbCandidate
			if err = qrows.Scan(&id, &edit, &tpath, &c.metadata.Genre, &c.metadata.Comment, &c.metadata.Label, &c.beatData, &c.trackData, &c.quickCues, &c.loops, &c.activeLoops); err != nil {
				_ = qrows.Close()
				return out, err
			}
			base, ok := byCandID[id]
			if !ok {
				continue
			}
			if trCheck, okCheck := snap.TrackAt(tpath); !okCheck || trCheck.Key != base.key || trCheck.EngineID != id {
				continue
			}
			c.engineID, c.key, c.track = base.engineID, base.key, base.track
			c.now = noted{edit: edit}
			appendCandidateRow(c, filled, &out)
		}
		if err = qrows.Close(); err != nil {
			return out, err
		}
	}

	if curMDBIdent2, ok2 := readMDBCommitIdent(dbDir); mdbOK && ok2 && curMDBIdent == curMDBIdent2 && !out.dirtyCapped {
		out.mdbIdent, out.mdbIdentOK = curMDBIdent, true
	}
	sort.Slice(out.rows, func(i, j int) bool { return out.rows[i].key < out.rows[j].key })
	return out, nil
}

var writeBackReadLibsHook func()

func (p *pass) readLibrariesFiltered(ctx context.Context, needed map[rbstate.LibraryKind]bool) (map[rbstate.LibraryKind]SourceLibrary, error) {
	if writeBackReadLibsHook != nil {
		writeBackReadLibsHook()
	}
	out := map[rbstate.LibraryKind]SourceLibrary{}
	files, err := FindSources(p.r, p.mount)
	if err != nil {
		return nil, err
	}
	if len(files) == 0 {
		return out, nil
	}
	started := time.Now()
	read, _, err := ReadSources(ctx, p.r, p.mount, files, p.keys)
	p.phase["decrypt"] += time.Since(started)
	if err != nil {
		return nil, err
	}
	for _, lib := range read {
		if needed == nil || needed[lib.Kind] {
			out[lib.Kind] = lib
		}
	}
	return out, nil
}

func (p *pass) readRepairLibraries(ctx context.Context, existing map[rbstate.LibraryKind]SourceLibrary) (map[rbstate.LibraryKind]SourceLibrary, error) {
	if existing == nil {
		return p.readLibrariesFiltered(ctx, nil)
	}
	files, err := FindSources(p.r, p.mount)
	if err != nil {
		return nil, err
	}
	allPresent := true
	for _, f := range files {
		k := rbstate.OneLibrary
		if strings.EqualFold(filepath.Base(f.Rel), "export.pdb") {
			k = rbstate.DeviceLibrary
		}
		if existing[k].Lib == nil {
			allPresent = false
			break
		}
	}
	if allPresent {
		return existing, nil
	}
	return p.readLibrariesFiltered(ctx, nil)
}

// readLibraries reads the export libraries the rows have references in. When no backup ANLZ
// layout repair is needed and every reference carries its source track ID, it decodes only
// the referenced tracks and retains the prepared OneLibrary copy for write-back.
func (p *pass) readLibraries(ctx context.Context, rows []dbCandidate, needRepair bool) (map[rbstate.LibraryKind]SourceLibrary, error) {
	needed := map[rbstate.LibraryKind]bool{}
	wantOneIDs := map[uint32]bool{}
	wantPDBIDs := map[uint32]bool{}
	canPartial := !needRepair
	for _, row := range rows {
		for _, ref := range row.track.Refs {
			needed[ref.Kind] = true
			if ref.ID == 0 || (ref.Kind != rbstate.OneLibrary && ref.Kind != rbstate.DeviceLibrary) {
				canPartial = false
				continue
			}
			if ref.Kind == rbstate.OneLibrary {
				wantOneIDs[ref.ID] = true
			} else {
				wantPDBIDs[ref.ID] = true
			}
		}
	}
	if len(needed) == 0 {
		return map[rbstate.LibraryKind]SourceLibrary{}, nil
	}
	if !canPartial {
		return p.readLibrariesFiltered(ctx, needed)
	}
	if writeBackReadLibsHook != nil {
		writeBackReadLibsHook()
	}
	out := map[rbstate.LibraryKind]SourceLibrary{}
	files, err := FindSources(p.r, p.mount)
	if err != nil {
		return nil, err
	}
	if len(files) == 0 {
		return out, nil
	}
	var failed []error
	for _, f := range files {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		kind := rbstate.OneLibrary
		if strings.EqualFold(filepath.Ext(f.Rel), ".pdb") {
			kind = rbstate.DeviceLibrary
		}
		if !needed[kind] {
			continue
		}
		full := p.r.FullPath(f.Rel)
		var l *rekordbox.Library
		var e error
		if kind == rbstate.DeviceLibrary {
			started := time.Now()
			l, e = rekordbox.ReadPDBTracksByID(full, wantPDBIDs)
			p.phase["decrypt"] += time.Since(started)
		} else if e = checkExportSQLiteSidecars(full); e == nil {
			p.closePrepared()
			prep, decDur, perr := rekordbox.PrepareOneLibrary(ctx, full, p.keys)
			p.phase["decrypt"] += decDur
			if perr != nil {
				e = perr
			} else {
				started := time.Now()
				l, e = prep.ReadTracksByID(ctx, wantOneIDs)
				p.phase["decrypt"] += time.Since(started)
				if e != nil {
					_ = prep.Close()
				} else {
					p.preparedOne = prep
				}
			}
		}
		if e != nil && ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if e != nil {
			failed = append(failed, fmt.Errorf("%s: %w", f.Rel, e))
			continue
		}
		out[kind] = SourceLibrary{Kind: kind, File: f, Lib: l}
	}
	if len(out) == 0 && len(failed) > 0 {
		return nil, errors.Join(failed...)
	}
	return out, nil
}

// buildChanges compares each row with its references (same ID, same path, same record) and
// returns the rows whose cues or metadata differ, and the rows that had a reference at all.
func buildChanges(ctx context.Context, resolver *compat.Resolver, libs map[rbstate.LibraryKind]SourceLibrary, rows []dbCandidate) ([]trackChange, map[string]bool, error) {
	var changes []trackChange
	matched := make(map[string]bool, len(rows))
	libIdx := indexSourceLibraries(libs)
	for i := range rows {
		row := rows[i]
		if err := ctx.Err(); err != nil {
			return nil, matched, err
		}
		takeOver := row.track.Synced == nil
		refs, primary, hasRef := lookupLiveTrackRefs(row.track, libIdx)
		if !hasRef {
			continue
		}
		change := trackChange{candidate: row, refs: refs, metadata: map[rbstate.LibraryKind]bool{}}
		metaDiff := false
		matchedAnyMeta := false
		for _, kind := range []rbstate.LibraryKind{rbstate.DeviceLibrary, rbstate.OneLibrary, rbstate.LinkLibrary} {
			tr, ok := change.refs[kind]
			if !ok {
				continue
			}
			diff := row.metadata != (rekordbox.Metadata{Genre: tr.Genre, Comment: tr.Comment, Label: tr.Label})
			if !diff {
				matchedAnyMeta = true
			}
			change.metadata[kind], metaDiff = diff, metaDiff || diff
		}
		if takeOver && matchedAnyMeta {
			for k := range change.metadata {
				change.metadata[k] = false
			}
			metaDiff = false
		}
		matched[row.key] = true
		// needsCue: a row that still holds the import's written digest needs no ANLZ read. A
		// missing baseline, another written digest, or a row noted before and changed now is
		// compared with the ANLZ, so a deleted cue or a loop no longer active on load is written
		// (port3 regressions) although the import's baseline is unchanged.
		var anlzOrig [3][]rekordbox.Cue
		var oneOrig []rekordbox.Cue
		if one, hasOne := change.refs[rbstate.OneLibrary]; hasOne {
			oneOrig = one.Cues
		}
		var origBeats []rekordbox.Beat
		var parsedDeck enginedb.DeckCues
		var parsedDeckOK bool
		anlzDiff, oneDiff := false, false
		hasExplicitCueBase := len(row.track.Written) > 0 || len(row.filledCues) > 0 || len(row.filledWritten) > 0 || len(row.filledWrittenNoMain) > 0 || row.track.Perf == rbstate.PerfDeck
		needsCue := needsCueRead(row) && !cueStateMatchesSynced(row, change.refs) && (hasExplicitCueBase || !syncedWasUnknownCues(row, change.refs))
		needsGrid := needsGridRead(row)
		if (needsCue || needsGrid) && primary.AnalysisPath != "" {
			offset, offsetOK := trackRekordboxOffset(resolver, primary.Path)
			if offsetOK && needsCue {
				if deck, err := enginedb.ParseDeckCuesAndLoops(row.trackData, row.quickCues, row.loops, row.activeLoops); err == nil {
					parsedDeck, parsedDeckOK = deck, true
					var anlzExists [3]bool
					hasANLZCues := false
					if base, baseOK := anlzBase(primary.AnalysisPath); baseOK {
						for i, ext := range anlzExts {
							if cues, ok := readANLZVariantCues(resolver, base, ext, i == 2); ok {
								anlzOrig[i] = cues
								anlzExists[i] = true
								if len(cues) > 0 {
									hasANLZCues = true
								}
							}
						}
					}
					cuesMatchedLegacy := false
					if takeOver && len(row.track.Written) > 0 {
						var allOrig []rekordbox.Cue
						for i := range anlzOrig {
							allOrig = append(allOrig, anlzOrig[i]...)
						}
						if len(oneOrig) > 0 {
							allOrig = append(allOrig, oneOrig...)
						}
						cands := make([]float64, 0, len(allOrig)*2+1)
						cands = append(cands, 0)
						for _, c := range allOrig {
							if c.Loop || c.HotCue != 0 {
								continue
							}
							if pos := math.Round(float64(c.TimeMS)*deck.SampleRate/1000.0 - offset); pos >= 0 {
								cands = append(cands, pos)
							}
							if pos := math.Round(float64(c.TimeMS) * deck.SampleRate / 1000.0); pos >= 0 {
								cands = append(cands, pos)
							}
						}
						cuesMatchedLegacy = enginedb.UnadjustedLegacyMatches(row.beatData, row.quickCues, row.loops, nil, row.track.Written, cands...)
					}
					if !cuesMatchedLegacy {
						legacyMP3 := len(row.track.Written) == 0 && strings.HasSuffix(strings.ToLower(primary.Path), ".mp3")
						colorEdits := buildCueColorEdits(row, deck, offset, change.refs, anlzOrig, oneOrig)
						for i := 0; i < 3; i++ {
							if !anlzExists[i] {
								continue
							}
							merged := mergeEngineCuesWithBaseline(anlzOrig[i], deck, offset, legacyMP3, colorEdits)
							var changed bool
							if i == 0 {
								changed = !cuesEquivalent(projectDATCues(anlzOrig[i]), projectDATCues(merged))
							} else {
								changed = !cuesEquivalentExactColor(anlzOrig[i], merged)
							}
							if takeOver && changed {
								mergedZero := mergeEngineCuesWithBaseline(anlzOrig[i], deck, 0, true, colorEdits)
								if i == 0 && cuesEquivalent(projectDATCues(anlzOrig[i]), projectDATCues(mergedZero)) {
									changed = false
								} else if i > 0 && cuesEquivalentExactColor(anlzOrig[i], mergedZero) {
									changed = false
								}
							}
							if changed {
								change.anlzVariant[i] = true
								change.anlzCues[i] = merged
								anlzDiff = true
							}
						}
						if _, hasOne := change.refs[rbstate.OneLibrary]; hasOne {
							oneMerged := mergeEngineCuesWithBaseline(oneOrig, deck, offset, legacyMP3, colorEdits)
							oneChanged := !cuesEquivalent(oneOrig, oneMerged)
							if takeOver && oneChanged && cuesEquivalent(oneOrig, mergeEngineCuesWithBaseline(oneOrig, deck, 0, true, colorEdits)) {
								oneChanged = false
							}
							if oneChanged && (anlzDiff || !hasANLZCues || (!takeOver && len(oneOrig) > 0 && !cuesValuesMatchIgnoringMinimalMissing(oneOrig, oneMerged))) {
								oneDiff = true
								change.oneCues = oneMerged
							}
						}
						if anlzDiff || oneDiff {
							change.anlzCuesDiff = anlzDiff
							change.oneCuesDiff = oneDiff
							change.cuesDiff = true
							change.analysis = primary.AnalysisPath
						}
					}
				}
			}
			if offsetOK && needsGrid {
				if deckBeats, adjDiff, err := decodeEngineBeatGrid(row.beatData, offset); err == nil && len(deckBeats) > 0 {
					origPair := readANLZPair(resolver, primary.AnalysisPath)
					if origPair != nil {
						origBeats = origPair.Beats
					}
					hasSubUS := origPair != nil && len(origPair.BeatSubUS) == len(origBeats) && len(origBeats) > 0
					var gridChanged bool
					if adjDiff {
						gridChanged = !beatsEquivalentAdjusted(origBeats, deckBeats, hasSubUS)
					} else {
						gridChanged = !beatsEquivalent(origBeats, deckBeats, 2.5, 0.05)
					}
					if takeOver && gridChanged && !adjDiff {
						if deckZero, _, zerr := decodeEngineBeatGrid(row.beatData, 0); zerr == nil && beatsEquivalent(origBeats, deckZero, 2.5, 0.05) {
							gridChanged = false
						}
					}
					if gridChanged {
						change.beats = deckBeats
						change.bpm = dominantBeatBPM(deckBeats)
						change.gridDiff = true
						change.analysis = primary.AnalysisPath
					}
				}
			}
		}
		rows[i].now.hotColors, rows[i].now.loopColors = extractSettledCueColors(row, parsedDeck, parsedDeckOK)
		if change.cuesDiff || change.gridDiff || metaDiff {
			change.diff = describeTrackDiff(row, change, primary, anlzOrig, origBeats, anlzDiff, oneDiff)
			changes = append(changes, change)
		}
	}
	return changes, matched, nil
}

// gridMoved is how far the deck's grid is from the export's at the beat where they differ most, in
// ms, and that beat's index. A DJ who shifts a grid keeps its beat count and BPM, so without this the
// change line of every shift reads the same (small-1130: four identical lines on the left deck).
func gridMoved(orig, deck []rekordbox.Beat) (ms float64, at int) {
	for i := 0; i < len(orig) && i < len(deck); i++ {
		d := float64(deck[i].TimeMS) - float64(orig[i].TimeMS) + (float64(deck[i].SubUS)-float64(orig[i].SubUS))/1000
		if math.Abs(d) > math.Abs(ms) {
			ms, at = d, i
		}
	}
	return ms, at
}

func describeTrackDiff(row dbCandidate, change trackChange, primary rekordbox.Track, anlzOrig [3][]rekordbox.Cue, origBeats []rekordbox.Beat, anlzDiff, oneDiff bool) WriteBackTrackDiff {
	rel := row.track.Rel
	if rel == "" {
		rel = primary.Path
	}
	var fields []string
	var genreDone, commentDone, labelDone bool
	for _, kind := range []rbstate.LibraryKind{rbstate.DeviceLibrary, rbstate.OneLibrary} {
		if !change.metadata[kind] {
			continue
		}
		tr, ok := change.refs[kind]
		if !ok {
			continue
		}
		if !genreDone && row.metadata.Genre != tr.Genre {
			fields = append(fields, fmt.Sprintf("genre(db=%q lib=%q)", row.metadata.Genre, tr.Genre))
			genreDone = true
		}
		if !commentDone && row.metadata.Comment != tr.Comment {
			fields = append(fields, fmt.Sprintf("comment(db=%q lib=%q)", row.metadata.Comment, tr.Comment))
			commentDone = true
		}
		if !labelDone && row.metadata.Label != tr.Label {
			fields = append(fields, fmt.Sprintf("label(db=%q lib=%q)", row.metadata.Label, tr.Label))
			labelDone = true
		}
	}
	if anlzDiff {
		for _, idx := range []int{1, 0, 2} {
			if change.anlzVariant[idx] {
				fields = append(fields, fmt.Sprintf("cues:anlz(orig=%d merged=%d)", len(anlzOrig[idx]), len(change.anlzCues[idx])))
				break
			}
		}
	} else if oneDiff {
		one := change.refs[rbstate.OneLibrary]
		fields = append(fields, fmt.Sprintf("cues:onelibrary(orig=%d merged=%d)", len(one.Cues), len(change.oneCues)))
	}
	if change.gridDiff {
		moved, at := gridMoved(origBeats, change.beats)
		fields = append(fields, fmt.Sprintf("grid:anlz(orig=%d deck=%d bpm=%.2f moved=%+.2fms@%d)", len(origBeats), len(change.beats), change.bpm, moved, at))
	}
	return WriteBackTrackDiff{
		EngineID: row.engineID,
		Key:      row.key,
		Rel:      rel,
		Fields:   fields,
	}
}

// trackRekordboxOffset is the offset rekordbox's cue times have against Engine's samples; false
// when the audio cannot be read (a cue is then not written).
func trackRekordboxOffset(r *compat.Resolver, trackPath string) (float64, bool) {
	if trackPath == "" {
		return 0, false
	}
	rel, err := r.Resolve(trackPath)
	if err != nil {
		return 0, false
	}
	info, err := compat.AudioHeader(r.FullPath(rel))
	if err != nil {
		return 0, false
	}
	lower := strings.ToLower(rel)
	if (strings.HasSuffix(lower, ".mp3") || compat.IsMP4AudioPath(lower)) && info.SampleRate <= 0 {
		return 0, false
	}
	return float64(info.RekordboxOffset()), true
}

// anlzBase is an analysis path without its extension, if it is a relative path in USBANLZ.
func anlzBase(p string) (string, bool) {
	clean, err := compat.CleanRelative(p)
	upper := strings.ToUpper(clean)
	if err != nil || !strings.HasPrefix(upper, "PIONEER/USBANLZ/") && !strings.HasPrefix(upper, ".PIONEER/USBANLZ/") {
		return "", false
	}
	return strings.TrimSuffix(clean, filepath.Ext(clean)), true
}

func resolveANLZVariant(r *compat.Resolver, baseRel, ext string) (string, bool) {
	if rel, err := r.Resolve(baseRel + ext); err == nil {
		return rel, true
	}
	if strings.HasPrefix(strings.ToUpper(baseRel), ".PIONEER/") {
		if rel, err := r.Resolve("PIONEER/" + baseRel[len(".PIONEER/"):] + ext); err == nil {
			return rel, true
		}
	}
	return "", false
}

// readANLZCues is the cues of a track's .DAT and .EXT together.
func readANLZCues(r *compat.Resolver, analysisPath string) []rekordbox.Cue {
	merged := readANLZPair(r, analysisPath)
	if merged == nil {
		return nil
	}
	return merged.Cues
}

func anlzHasCueSection(raw []byte) bool {
	if len(raw) < 12 || string(raw[:4]) != "PMAI" {
		return false
	}
	h, n := int(binary.BigEndian.Uint32(raw[4:])), int(binary.BigEndian.Uint32(raw[8:]))
	if h < 12 || h > n || n > len(raw) {
		return false
	}
	for off := h; off+12 <= n; {
		sn := int(binary.BigEndian.Uint32(raw[off+8:]))
		if sn < 12 || off+sn > n {
			return false
		}
		tag := string(raw[off : off+4])
		if tag == "PCOB" || tag == "PCO2" {
			return true
		}
		off += sn
	}
	return false
}

func readANLZVariantCues(r *compat.Resolver, baseRel, ext string, onlyIfCueSectionPresent bool) ([]rekordbox.Cue, bool) {
	rel, ok := resolveANLZVariant(r, baseRel, ext)
	if !ok {
		return nil, false
	}
	b, err := os.ReadFile(r.FullPath(rel))
	if err != nil {
		return nil, false
	}
	if onlyIfCueSectionPresent && !anlzHasCueSection(b) {
		return nil, false
	}
	a, err := rekordbox.ParseAnalysis(b)
	if err != nil {
		return nil, false
	}
	return a.Cues, true
}

func projectDATCues(in []rekordbox.Cue) []rekordbox.Cue {
	var out []rekordbox.Cue
	for _, c := range in {
		if c.HotCue > 3 {
			continue
		}
		out = append(out, rekordbox.Cue{
			HotCue: c.HotCue,
			TimeMS: c.TimeMS,
			EndMS:  c.EndMS,
			Loop:   c.Loop,
			Active: c.Active,
		})
	}
	return out
}

// readANLZBeats is the beat grid of a track's .DAT (PQTZ) merged with .EXT (PQT2 sub-ms).
func readANLZBeats(r *compat.Resolver, analysisPath string) []rekordbox.Beat {
	merged := readANLZPair(r, analysisPath)
	if merged == nil {
		return nil
	}
	return merged.Beats
}

func readANLZPair(r *compat.Resolver, analysisPath string) *rekordbox.Analysis {
	base, ok := anlzBase(analysisPath)
	if !ok {
		return nil
	}
	var merged *rekordbox.Analysis
	for _, ext := range []string{".DAT", ".EXT"} {
		rel, ok := resolveANLZVariant(r, base, ext)
		if !ok {
			continue
		}
		b, err := os.ReadFile(r.FullPath(rel))
		if err != nil {
			continue
		}
		if a, err := rekordbox.ParseAnalysis(b); err == nil && merged == nil {
			merged = a
		} else if err == nil {
			merged.Merge(a)
		}
	}
	return merged
}

func foldANLZBase(base string) string {
	return strings.TrimPrefix(rbstate.FoldPath(base), ".")
}

func sameANLZBase(a, b string) bool {
	ab, aok := anlzBase(a)
	bb, bok := anlzBase(b)
	return aok && bok && foldANLZBase(ab) == foldANLZBase(bb)
}

// stickRepairStamp identifies the stick's export stamp and backup folder names so legacy
// EngineX ANLZ cue-layout repair runs at most once per export/backup change.
func stickRepairStamp(snapStamp, backupRoot string) (string, bool) {
	entries, err := os.ReadDir(backupRoot)
	if err != nil {
		return "", false
	}
	var dirs []string
	for _, ent := range entries {
		if ent.IsDir() {
			dirs = append(dirs, ent.Name())
		}
	}
	if len(dirs) == 0 {
		return "", false
	}
	sort.Strings(dirs)
	h := sha256.New()
	_, _ = fmt.Fprintf(h, "stamp=%s\n", snapStamp)
	for _, d := range dirs {
		_, _ = fmt.Fprintf(h, "bak=%s\n", d)
	}
	return hex.EncodeToString(h.Sum(nil)[:16]), true
}

func deckSamplesToMS(samples, offset, sr float64) uint32 {
	v := math.Round((max(samples, 0) + offset) * 1000 / sr)
	return uint32(min(max(v, 0), math.MaxUint32))
}

func readEarliestBackup(backupRoot, rel string) ([]byte, bool) {
	entries, err := os.ReadDir(backupRoot)
	if err != nil {
		return nil, false
	}
	cleanRel, cerr := compat.CleanRelative(rel)
	if cerr != nil {
		cleanRel = strings.TrimLeft(filepath.ToSlash(rel), "/")
	}
	rels := []string{cleanRel}
	if strings.HasPrefix(cleanRel, ".PIONEER/") {
		rels = append(rels, "PIONEER/"+cleanRel[len(".PIONEER/"):])
	} else if strings.HasPrefix(cleanRel, "PIONEER/") {
		rels = append(rels, "."+cleanRel)
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		for _, candidate := range rels {
			b, err := os.ReadFile(filepath.Join(backupRoot, entry.Name(), filepath.FromSlash(candidate)))
			if err == nil {
				return b, true
			}
		}
	}
	return nil, false
}

func indexSourceLibraries(libs map[rbstate.LibraryKind]SourceLibrary) map[rbstate.LibraryKind]map[uint32]rekordbox.Track {
	if libs == nil {
		return nil
	}
	out := make(map[rbstate.LibraryKind]map[uint32]rekordbox.Track, len(libs))
	for kind, lib := range libs {
		if lib.Lib == nil {
			continue
		}
		byID := make(map[uint32]rekordbox.Track, len(lib.Lib.Tracks))
		for _, tr := range lib.Lib.Tracks {
			byID[tr.ID] = tr
		}
		out[kind] = byID
	}
	return out
}

func lookupLiveTrackRefs(tr *rbstate.Track, libIdx map[rbstate.LibraryKind]map[uint32]rekordbox.Track) (map[rbstate.LibraryKind]rekordbox.Track, rekordbox.Track, bool) {
	refs := map[rbstate.LibraryKind]rekordbox.Track{}
	var primary rekordbox.Track
	if tr == nil || libIdx == nil {
		return refs, primary, false
	}
	for _, ref := range tr.Refs {
		byID := libIdx[ref.Kind]
		if byID == nil {
			continue
		}
		libTr, ok := byID[ref.ID]
		if !ok || rbstate.FoldPath(libTr.Path) != tr.Key || (ref.RecordHash != "" && libTr.RecordHash != ref.RecordHash) {
			continue
		}
		refs[ref.Kind] = libTr
		if primary.Path == "" {
			primary = libTr
		}
	}
	if one, ok := refs[rbstate.OneLibrary]; ok && one.AnalysisPath != "" {
		primary = one
	}
	return refs, primary, len(refs) > 0
}

func resolveOwnedTrackAnalysis(tr *rbstate.Track, libIdx map[rbstate.LibraryKind]map[uint32]rekordbox.Track) (analysisPath, trackAudioPath string, refs map[rbstate.LibraryKind]rekordbox.Track, ok bool) {
	if tr == nil || tr.Native {
		return "", "", nil, false
	}
	refs, primary, hasRef := lookupLiveTrackRefs(tr, libIdx)
	if !hasRef {
		return "", "", nil, false
	}
	analysisPath = cmp.Or(primary.AnalysisPath, tr.AnalysisPath)
	if _, okBase := anlzBase(analysisPath); !okBase {
		return "", "", nil, false
	}
	trackAudioPath = cmp.Or(primary.Path, tr.Rel, tr.Key)
	return analysisPath, trackAudioPath, refs, true
}

func anlzFileOwnedByTrack(raw []byte, tr *rbstate.Track, trackAudioPath string) (hasPPTH bool, match bool) {
	ppth, pok := rekordbox.ParseANLZPath(raw)
	if !pok {
		return false, true
	}
	fppth := rbstate.FoldPath(ppth)
	if fppth == tr.Key || (tr.Rel != "" && fppth == rbstate.FoldPath(tr.Rel)) || (trackAudioPath != "" && fppth == rbstate.FoldPath(trackAudioPath)) {
		return true, true
	}
	return true, false
}

// planANLZLayoutRepairs inspects ONLY ANLZ files previously modified by EngineX (with proven
// current export identity, live AnalysisPath, live and backup PPTH ownership, and backup
// provenance) and plans in-place cue-section layout repairs (preserving later grids, leaving
// OneLibrary marks untouched, and never touching phantom hot-cue sets or writing m.db).
func planANLZLayoutRepairs(r *compat.Resolver, mount string, snap *rbstate.Snapshot, libs map[rbstate.LibraryKind]SourceLibrary, changes []trackChange) []trackChange {
	if r == nil || snap == nil || len(libs) == 0 {
		return changes
	}
	backupRoot := filepath.Join(mount, ".enginex-backup")
	backedBases := backedUpANLZBases(backupRoot)
	if len(backedBases) == 0 {
		return changes
	}

	libIdx := indexSourceLibraries(libs)
	existingIdx := make(map[string]int, len(changes))
	for i := range changes {
		existingIdx[changes[i].candidate.key] = i
	}

	keys := make([]string, 0, len(snap.Tracks))
	for k := range snap.Tracks {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	for _, k := range keys {
		tr := snap.Tracks[k]
		analysisPath, trackPath, matchedRefs, ok := resolveOwnedTrackAnalysis(tr, libIdx)
		if !ok {
			continue
		}
		base, ok := anlzBase(analysisPath)
		if !ok {
			continue
		}
		foldedBase := foldANLZBase(base)
		if !backedBases[foldedBase] {
			continue
		}

		// Live cue write-back already rewrites canonical ANLZ cue sections when targeting this path.
		liveIdx, hasLive := existingIdx[k]
		if hasLive && changes[liveIdx].cuesDiff {
			if changes[liveIdx].analysis == "" || sameANLZBase(changes[liveIdx].analysis, analysisPath) {
				continue
			}
		}

		var curRaw [3][]byte
		var repairVariant [3]bool
		anyBroken := false
		hadLegacyB29Zero := false
		ppthMismatch := false
		for i, ext := range anlzExts {
			rel, ok := resolveANLZVariant(r, base, ext)
			if !ok {
				continue
			}
			raw, err := os.ReadFile(r.FullPath(rel))
			if err != nil {
				continue
			}
			curHas, curMatch := anlzFileOwnedByTrack(raw, tr, trackPath)
			if !curMatch || (i < 2 && !curHas) {
				ppthMismatch = true
				break
			}
			bakRaw, hasBak := readEarliestBackup(backupRoot, rel)
			if !hasBak {
				continue
			}
			bakHas, bakMatch := anlzFileOwnedByTrack(bakRaw, tr, trackPath)
			if !bakMatch || (i < 2 && !bakHas) || (bakHas && !curHas) {
				ppthMismatch = true
				break
			}
			if bytes.Equal(raw, bakRaw) {
				continue
			}
			if rekordbox.ANLZNeedsCueRepair(raw, i > 0) {
				curRaw[i] = raw
				repairVariant[i] = true
				anyBroken = true
				if i == 1 && extHasLegacyB29Zero(raw) {
					hadLegacyB29Zero = true
				}
			}
		}
		if ppthMismatch || !anyBroken {
			continue
		}

		cues := readANLZCues(r, analysisPath)
		if isPhantomZeroHotCueSet(cues) {
			continue
		}
		if hadLegacyB29Zero {
			for i := range cues {
				if cues[i].HotCue > 0 && (cues[i].Name == "" || isDefaultEnginePadName(cues[i].HotCue, cues[i].Name)) {
					cues[i].Name = ""
					if isEngineDefaultHotCueColor(cues[i].HotCue, cues[i].Color) {
						cues[i].Color = [4]byte{}
						cues[i].ColorCode = 0
					} else {
						cues[i].ColorCode = 0
					}
				}
			}
		}

		plannedAny := false
		for i := 0; i < 3; i++ {
			if !repairVariant[i] {
				continue
			}
			nextRaw, chg, rerr := rekordbox.RewriteANLZCues(curRaw[i], cues, i > 0, i == 2)
			if rerr != nil || !chg || bytes.Equal(nextRaw, curRaw[i]) {
				repairVariant[i] = false
				continue
			}
			plannedAny = true
		}
		if !plannedAny {
			continue
		}

		hasGridOnSameTarget := hasLive && changes[liveIdx].gridDiff && sameANLZBase(changes[liveIdx].analysis, analysisPath)
		if hasGridOnSameTarget {
			changes[liveIdx].cues = cues
			changes[liveIdx].anlzCueRepair = true
			changes[liveIdx].repairVariant = repairVariant
			if changes[liveIdx].analysis == "" {
				changes[liveIdx].analysis = analysisPath
			}
			changes[liveIdx].diff.Fields = append(changes[liveIdx].diff.Fields, "cues:anlz-repair")
			continue
		}

		rel := cmp.Or(tr.Rel, tr.Key)
		changes = append(changes, trackChange{
			candidate:     dbCandidate{key: tr.Key, engineID: tr.EngineID, track: tr},
			refs:          matchedRefs,
			cues:          cues,
			analysis:      analysisPath,
			anlzCueRepair: true,
			repairVariant: repairVariant,
			metadata:      map[rbstate.LibraryKind]bool{},
			diff: WriteBackTrackDiff{
				EngineID: tr.EngineID,
				Key:      tr.Key,
				Rel:      rel,
				Fields:   []string{"cues:anlz-repair"},
			},
		})
	}
	return changes
}

func backedUpANLZBases(backupRoot string) map[string]bool {
	dateDirs, err := os.ReadDir(backupRoot)
	if err != nil || len(dateDirs) == 0 {
		return nil
	}
	bases := map[string]bool{}
	for _, d := range dateDirs {
		if !d.IsDir() {
			continue
		}
		dateRoot := filepath.Join(backupRoot, d.Name())
		for _, pioneer := range []string{"PIONEER", ".PIONEER"} {
			anlzRoot := filepath.Join(dateRoot, pioneer, "USBANLZ")
			if st, err := os.Stat(anlzRoot); err != nil || !st.IsDir() {
				continue
			}
			_ = filepath.WalkDir(anlzRoot, func(p string, ent os.DirEntry, werr error) error {
				if werr != nil || ent.IsDir() {
					return nil
				}
				upper := strings.ToUpper(filepath.Ext(ent.Name()))
				if upper != ".DAT" && upper != ".EXT" {
					return nil
				}
				rel, err := filepath.Rel(dateRoot, p)
				if err != nil {
					return nil
				}
				if base, ok := anlzBase(filepath.ToSlash(rel)); ok {
					bases[foldANLZBase(base)] = true
				}
				return nil
			})
		}
	}
	return bases
}

func extHasLegacyB29Zero(raw []byte) bool {
	if len(raw) < 12 || string(raw[:4]) != "PMAI" {
		return false
	}
	h, n := int(binary.BigEndian.Uint32(raw[4:])), int(binary.BigEndian.Uint32(raw[8:]))
	if h < 12 || h > n || n > len(raw) {
		return false
	}
	for off := h; off+12 <= n; {
		sn := int(binary.BigEndian.Uint32(raw[off+8:]))
		if sn < 12 || off+sn > n {
			return false
		}
		if string(raw[off:off+4]) == "PCO2" && sn >= 20 {
			cnt := int(binary.BigEndian.Uint16(raw[off+16:]))
			poff := off + 20
			for i := 0; i < cnt && poff+44 <= off+sn; i++ {
				psn := int(binary.BigEndian.Uint32(raw[poff+8:]))
				if psn < 44 || poff+psn > off+sn {
					return false
				}
				if raw[poff+29] == 0 {
					return true
				}
				poff += psn
			}
		}
		off += sn
	}
	return false
}

// engineBeatMarker is one decoded 24-byte Engine beatData grid marker.
type engineBeatMarker struct {
	pos       float64
	beatIndex int64
	numBeats  uint32
}

func parseEngineBeatDataMarkers(blob []byte) (sampleRate, gridSamples float64, def, adj []engineBeatMarker, err error) {
	raw, err := enginedb.QUncompress(blob, 8<<20)
	if err != nil {
		return 0, 0, nil, nil, err
	}
	if len(raw) < 33 || raw[16] != 1 {
		return 0, 0, nil, nil, fmt.Errorf("beatData: invalid or unanalyzed header")
	}
	sampleRate = math.Float64frombits(binary.BigEndian.Uint64(raw[0:8]))
	gridSamples = math.Float64frombits(binary.BigEndian.Uint64(raw[8:16]))
	if math.IsNaN(sampleRate) || math.IsInf(sampleRate, 0) || sampleRate < 8000 || sampleRate > 384000 ||
		math.IsNaN(gridSamples) || math.IsInf(gridSamples, 0) || gridSamples <= 0 {
		return 0, 0, nil, nil, fmt.Errorf("beatData: invalid sample rate or length")
	}
	readGrid := func(off int) ([]engineBeatMarker, int, error) {
		if len(raw)-off < 8 {
			return nil, 0, fmt.Errorf("beatData: truncated grid count")
		}
		n := binary.BigEndian.Uint64(raw[off:])
		off += 8
		if n > 65536 || n > uint64((len(raw)-off)/24) {
			return nil, 0, fmt.Errorf("beatData: invalid grid count %d", n)
		}
		markers := make([]engineBeatMarker, 0, n)
		stopped := false
		for i := uint64(0); i < n; i++ {
			p := math.Float64frombits(binary.LittleEndian.Uint64(raw[off:]))
			idx := int64(binary.LittleEndian.Uint64(raw[off+8:]))
			nb := binary.LittleEndian.Uint32(raw[off+16:])
			off += 24
			if stopped {
				continue
			}
			// Engine 5.3.0 can append a trailing NaN sentinel marker after a numBeats==0
			// terminator when a DJ shifts a grid on the deck; stop cleanly there.
			if math.IsNaN(p) || math.IsInf(p, 0) {
				if len(markers) >= 2 && markers[len(markers)-1].numBeats == 0 {
					stopped = true
					continue
				}
				return nil, 0, fmt.Errorf("beatData: non-finite marker")
			}
			if math.Abs(p) > 1e12 || idx < -1000000 || idx > 1000000 {
				return nil, 0, fmt.Errorf("beatData: out-of-range marker")
			}
			if len(markers) > 0 {
				prev := markers[len(markers)-1]
				if p <= prev.pos || idx <= prev.beatIndex {
					if len(markers) >= 2 && prev.numBeats == 0 {
						stopped = true
						continue
					}
					return nil, 0, fmt.Errorf("beatData: unordered markers")
				}
			}
			markers = append(markers, engineBeatMarker{pos: p, beatIndex: idx, numBeats: nb})
		}
		return markers, off, nil
	}
	var off int
	def, off, err = readGrid(17)
	if err != nil {
		return 0, 0, nil, nil, err
	}
	adj, _, err = readGrid(off)
	if err != nil {
		return 0, 0, nil, nil, err
	}
	return sampleRate, gridSamples, def, adj, nil
}

func engineBeatMarkersEqual(a, b []engineBeatMarker) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].beatIndex != b[i].beatIndex || math.Abs(a[i].pos-b[i].pos) > 1e-6 {
			return false
		}
	}
	return true
}

func beatDataHasAdjustedEdit(blob []byte) bool {
	_, _, def, adj, err := parseEngineBeatDataMarkers(blob)
	if err != nil || len(adj) < 2 {
		return false
	}
	return !engineBeatMarkersEqual(def, adj)
}

// decodeEngineBeatGrid expands Engine PerformanceData.beatData (preferring adjusted_grid
// over default_grid) back into rekordbox beats with sub-millisecond timing and offsetSamples
// added back to convert from Engine's decoded-audio origin to rekordbox's file origin.
func decodeEngineBeatGrid(blob []byte, offsetSamples float64) ([]rekordbox.Beat, bool, error) {
	sr, _, def, adj, err := parseEngineBeatDataMarkers(blob)
	if err != nil {
		return nil, false, err
	}
	adjustedDiffers := len(adj) >= 2 && !engineBeatMarkersEqual(def, adj)
	m := adj
	if len(m) < 2 {
		m = def
	}
	if len(m) < 2 {
		return nil, adjustedDiffers, nil
	}
	totalBeats := m[len(m)-1].beatIndex - m[0].beatIndex + 1
	if totalBeats <= 0 || totalBeats > 65536 {
		return nil, adjustedDiffers, fmt.Errorf("beatData: excessive beat span %d", totalBeats)
	}
	beats := make([]rekordbox.Beat, 0, totalBeats)
	appendBeat := func(pos float64, beatIndex int64, bpm float64) {
		tUS := math.Round((pos + offsetSamples) * 1e6 / sr)
		if tUS < 0 || tUS > float64(math.MaxUint32)*1000 {
			return
		}
		us := uint64(tUS)
		timeMS := uint32(us / 1000)
		subUS := uint16(us % 1000)
		if len(beats) > 0 && timeMS <= beats[len(beats)-1].TimeMS {
			return
		}
		num := uint16(((beatIndex%4)+4)%4 + 1)
		beats = append(beats, rekordbox.Beat{
			Number: num,
			BPM:    bpm,
			TimeMS: timeMS,
			SubUS:  subUS,
		})
	}
	var lastBPM float64
	for i := 0; i+1 < len(m); i++ {
		span := m[i+1].beatIndex - m[i].beatIndex
		dp := m[i+1].pos - m[i].pos
		if span <= 0 || dp <= 0 {
			return nil, adjustedDiffers, fmt.Errorf("beatData: invalid segment")
		}
		stepSamples := dp / float64(span)
		bpm := 60.0 * sr / stepSamples
		if math.IsNaN(bpm) || math.IsInf(bpm, 0) || bpm <= 0 || bpm > 655.35 {
			return nil, adjustedDiffers, fmt.Errorf("beatData: invalid segment bpm %v", bpm)
		}
		bpm = math.Round(bpm*100) / 100
		lastBPM = bpm
		for b := m[i].beatIndex; b < m[i+1].beatIndex; b++ {
			pos := m[i].pos + float64(b-m[i].beatIndex)*stepSamples
			appendBeat(pos, b, bpm)
		}
	}
	if lastBPM > 0 {
		last := m[len(m)-1]
		appendBeat(last.pos, last.beatIndex, lastBPM)
	}
	return beats, adjustedDiffers, nil
}

func beatsEquivalent(a, b []rekordbox.Beat, tolMS, tolBPM float64) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Number != b[i].Number {
			return false
		}
		if math.Abs(a[i].BPM-b[i].BPM) > tolBPM {
			return false
		}
		ta := float64(a[i].TimeMS) + float64(a[i].SubUS)/1000.0
		tb := float64(b[i].TimeMS) + float64(b[i].SubUS)/1000.0
		if math.Abs(ta-tb) > tolMS {
			return false
		}
	}
	return true
}

func beatsEquivalentAdjusted(a, b []rekordbox.Beat, hasSubUS bool) bool {
	if hasSubUS {
		return beatsEquivalent(a, b, 0.05, 0.01)
	}
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Number != b[i].Number || a[i].TimeMS != b[i].TimeMS {
			return false
		}
		if math.Abs(a[i].BPM-b[i].BPM) > 0.01 {
			return false
		}
	}
	return true
}

func dominantBeatBPM(beats []rekordbox.Beat) float64 {
	if len(beats) == 0 {
		return 0
	}
	counts := map[int]int{}
	bestKey, bestCount := 0, 0
	for _, b := range beats {
		k := int(math.Round(b.BPM * 100))
		if k <= 0 {
			continue
		}
		counts[k]++
		if counts[k] > bestCount {
			bestKey, bestCount = k, counts[k]
		}
	}
	if bestKey == 0 {
		return 0
	}
	return float64(bestKey) / 100.0
}

// near: two cue times the same within the rounding of a sample position to milliseconds.
func near(a, b uint32) bool { return max(a, b)-min(a, b) <= 2 }

func cueColorEquivalent(x, y rekordbox.Cue, exactRGB bool) bool {
	if x.HotCue == 0 {
		return x.ColorID == y.ColorID
	}
	if uncoloured(x) && uncoloured(y) {
		return true
	}
	if uncoloured(x) != uncoloured(y) {
		return false
	}
	cx := x.ColorCode
	if cx == 0 && x.Color != ([4]byte{}) {
		cx = rekordbox.NearestCueColorCode(x.Color)
	}
	cy := y.ColorCode
	if cy == 0 && y.Color != ([4]byte{}) {
		cy = rekordbox.NearestCueColorCode(y.Color)
	}
	if exactRGB {
		return canonicalCueRGB(x.Color) == canonicalCueRGB(y.Color) && cx == cy
	}
	if x.Color != ([4]byte{}) && canonicalCueRGB(x.Color) == canonicalCueRGB(y.Color) {
		return true
	}
	return cx != 0 && cx == cy
}

func cuesEquivalentWithColorMode(a, b []rekordbox.Cue, exactRGB bool) bool {
	na, nb := sortedCues(a), sortedCues(b)
	if len(na) != len(nb) {
		return false
	}
	for i, x := range na {
		y := nb[i]
		if x.HotCue != y.HotCue || x.Loop != y.Loop || x.Name != y.Name || x.Active != y.Active || !near(x.TimeMS, y.TimeMS) || x.Loop && !near(x.EndMS, y.EndMS) {
			return false
		}
		if !cueColorEquivalent(x, y, exactRGB) {
			return false
		}
	}
	return true
}

func cuesEquivalent(a, b []rekordbox.Cue) bool {
	return cuesEquivalentWithColorMode(a, b, false)
}

func cuesEquivalentExactColor(a, b []rekordbox.Cue) bool {
	return cuesEquivalentWithColorMode(a, b, true)
}

// cuesValuesMatchIgnoringMinimalMissing reports whether OneLibrary cue rows (refCues) carry the
// same cue positions and hot-cue slots as merged, ignoring default Engine pad names and colors
// that minimal 44-byte rekordbox ANLZ entries intentionally omit.
func cuesValuesMatchIgnoringMinimalMissing(refCues, merged []rekordbox.Cue) bool {
	na, nb := sortedCues(refCues), sortedCues(merged)
	if len(na) != len(nb) {
		return false
	}
	for i, x := range na {
		y := nb[i]
		if x.HotCue != y.HotCue || x.Loop != y.Loop || x.Active != y.Active || !near(x.TimeMS, y.TimeMS) || (x.Loop && !near(x.EndMS, y.EndMS)) {
			return false
		}
		nameMatch := x.Name == y.Name || (y.HotCue > 0 && y.Name == "" && isDefaultEnginePadName(y.HotCue, x.Name))
		if !nameMatch {
			return false
		}
		colorMatch := cueColorEquivalent(x, y, false) || (y.HotCue > 0 && uncoloured(y))
		if !colorMatch {
			return false
		}
	}
	return true
}

// isPhantomZeroHotCueSet identifies the unedited eight-pad zero-start phantom hot-cue set
// (Hot Cues 1..8 all starting at identical <= 60 ms); ANLZ layout repair leaves it untouched.
func isPhantomZeroHotCueSet(cues []rekordbox.Cue) bool {
	var seen [8]bool
	var refMS uint32
	count := 0
	for _, c := range cues {
		if c.HotCue < 1 || c.HotCue > 8 || c.Loop {
			continue
		}
		if c.TimeMS > 60 {
			return false
		}
		idx := int(c.HotCue - 1)
		if seen[idx] {
			continue
		}
		if count == 0 {
			refMS = c.TimeMS
		} else if c.TimeMS != refMS {
			return false
		}
		seen[idx] = true
		count++
	}
	return count == 8
}

func sortedCues(in []rekordbox.Cue) []rekordbox.Cue {
	return slices.SortedStableFunc(slices.Values(in), func(a, b rekordbox.Cue) int {
		loop := func(c rekordbox.Cue) int {
			if c.Loop {
				return 1
			}
			return 0
		}
		return cmp.Or(cmp.Compare(a.HotCue, b.HotCue), cmp.Compare(loop(a), loop(b)), cmp.Compare(a.TimeMS, b.TimeMS), cmp.Compare(a.EndMS, b.EndMS))
	})
}

// The colours Engine gives a hot cue and a loop that had none: an imported cue without a colour
// keeps none while the deck shows it so.
var (
	engineDefaultHotCueColor = [4]byte{255, 0, 255, 0}
	engineDefaultLoopColor   = [4]byte{255, 255, 127, 0}
	engineDefaultPadColors   = [8][4]byte{
		{255, 0xf4, 0xd3, 0x38}, // Pad 1 / Cue 1
		{255, 0xef, 0x81, 0x30}, // Pad 2 / Cue 2
		{255, 0xaa, 0x55, 0xc4}, // Pad 3 / Cue 3
		{255, 0xce, 0x32, 0x39}, // Pad 4 / Cue 4
		{255, 0x86, 0xc6, 0x4b}, // Pad 5 / Cue 5
		{255, 0x20, 0xc6, 0x70}, // Pad 6 / Cue 6
		{255, 0x00, 0xa8, 0xa9}, // Pad 7 / Cue 7
		{255, 0x15, 0x71, 0xe2}, // Pad 8 / Cue 8
	}
)

func uncoloured(c rekordbox.Cue) bool {
	return (c.Color == ([4]byte{}) || c.Color == ([4]byte{255, 0, 0, 0})) && c.ColorCode == 0 && c.ColorID == 0
}

func isEngineDefaultHotCueColor(pad uint32, rgb [4]byte) bool {
	if rgb == ([4]byte{}) || rgb == engineDefaultHotCueColor {
		return true
	}
	return pad >= 1 && pad <= 8 && rgb == engineDefaultPadColors[pad-1]
}

func isEngineDefaultLoopColor(pad uint32, rgb [4]byte) bool {
	return rgb == ([4]byte{}) || rgb == engineDefaultLoopColor || isEngineDefaultHotCueColor(pad, rgb)
}

// canonicalCueRGB normalizes explicit RGB values to opaque (alpha 255) while preserving the
// all-zero unknown sentinel, so alpha-only storage differences are not treated as colour edits.
func canonicalCueRGB(c [4]byte) [4]byte {
	if c == ([4]byte{}) {
		return [4]byte{}
	}
	return [4]byte{255, c[1], c[2], c[3]}
}

func sameDeckCueColor(a, b [4]byte) bool {
	return canonicalCueRGB(a) == canonicalCueRGB(b)
}

type cueColorEdits struct {
	hot  [8]bool
	loop [8]bool
}

func packSlotColors(colors [8][4]byte, present [8]bool) []byte {
	var out [32]byte
	any := false
	for s := 0; s < 8; s++ {
		if !present[s] || colors[s] == ([4]byte{}) {
			continue
		}
		copy(out[s*4:s*4+4], colors[s][:])
		any = true
	}
	if !any {
		return nil
	}
	return out[:]
}

func unpackSlotColors(raw []byte) (colors [8][4]byte, present [8]bool) {
	if len(raw) != 32 {
		return colors, present
	}
	for s := 0; s < 8; s++ {
		copy(colors[s][:], raw[s*4:s*4+4])
		present[s] = colors[s] != ([4]byte{})
	}
	return colors, present
}

func extractDeckSlotColors(deck enginedb.DeckCues) (hot [8][4]byte, hasHot [8]bool, loop [8][4]byte, hasLoop [8]bool) {
	for s := 0; s < 8; s++ {
		if hc := deck.HotCues[s]; hc != nil && hc.Color != ([4]byte{}) {
			hot[s], hasHot[s] = hc.Color, true
		}
		if lp := deck.Loops[s]; lp != nil {
			rgb := lp.Color
			if hc := deck.HotCues[s]; hc != nil {
				rgb = cmp.Or(lp.Color, hc.Color)
			}
			if rgb != ([4]byte{}) {
				loop[s], hasLoop[s] = rgb, true
			}
		}
	}
	return hot, hasHot, loop, hasLoop
}

func extractSettledCueColors(row dbCandidate, deck enginedb.DeckCues, deckOK bool) ([]byte, []byte) {
	if !deckOK {
		if row.track != nil && len(row.track.SyncedColorTag) > 0 && bytes.Equal(row.track.SyncedColorTag, row.now.digest) {
			return bytes.Clone(row.track.SyncedHotColors), bytes.Clone(row.track.SyncedLoopColors)
		}
		var err error
		deck, err = enginedb.ParseDeckCuesAndLoops(row.trackData, row.quickCues, row.loops, row.activeLoops)
		if err != nil {
			return nil, nil
		}
	}
	hotSlots, hasHot, loopSlots, hasLoop := extractDeckSlotColors(deck)
	var hotColors, loopColors []byte
	if deck.QuickCuesUnknown {
		if row.track != nil && len(row.track.SyncedHotColors) == 32 {
			hotColors = bytes.Clone(row.track.SyncedHotColors)
		}
	} else {
		hotColors = packSlotColors(hotSlots, hasHot)
	}
	if deck.LoopsUnknown {
		if row.track != nil && len(row.track.SyncedLoopColors) == 32 {
			loopColors = bytes.Clone(row.track.SyncedLoopColors)
		}
	} else {
		loopColors = packSlotColors(loopSlots, hasLoop)
	}
	return hotColors, loopColors
}

func buildCueColorEdits(row dbCandidate, deck enginedb.DeckCues, offset float64, refs map[rbstate.LibraryKind]rekordbox.Track, anlzOrig [3][]rekordbox.Cue, oneOrig []rekordbox.Cue) cueColorEdits {
	var out cueColorEdits
	if row.track == nil || len(row.track.Synced) == 0 {
		return out
	}
	var baseHot, baseLoop [8][4]byte
	var hasHot, hasLoop [8]bool
	haveBase := false

	decodeBlobs := func(q, l []byte, active int64) ([8][4]byte, [8]bool, [8][4]byte, [8]bool, bool) {
		bd, err := enginedb.ParseDeckCuesAndLoops(row.trackData, q, l, active)
		if err != nil {
			return [8][4]byte{}, [8]bool{}, [8][4]byte{}, [8]bool{}, false
		}
		h, hh, lp, hl := extractDeckSlotColors(bd)
		return h, hh, lp, hl, true
	}

	syncedMatches := func(q, l []byte, active int64) bool {
		if bytes.Equal(row.track.Synced, enginedb.SyncedDigest(nil, q, l, active, row.metadata.Genre, row.metadata.Comment, row.metadata.Label)) {
			return true
		}
		for _, tr := range refs {
			if bytes.Equal(row.track.Synced, enginedb.SyncedDigest(nil, q, l, active, tr.Genre, tr.Comment, tr.Label)) {
				return true
			}
		}
		return false
	}

	tryBlobs := func(q, l []byte, active int64) bool {
		if len(q) == 0 && len(l) == 0 {
			return false
		}
		for _, cand := range [3]struct {
			q, l   []byte
			active int64
		}{
			{q, l, active},
			{q, row.loops, row.activeLoops},
			{row.quickCues, l, active},
		} {
			if syncedMatches(cand.q, cand.l, cand.active) {
				baseHot, hasHot, baseLoop, hasLoop, haveBase = decodeBlobs(cand.q, cand.l, cand.active)
				if haveBase {
					return true
				}
			}
		}
		return false
	}

	if bytes.Equal(row.track.Synced, row.track.SyncedColorTag) {
		baseHot, hasHot = unpackSlotColors(row.track.SyncedHotColors)
		baseLoop, hasLoop = unpackSlotColors(row.track.SyncedLoopColors)
		haveBase = true
	} else {
		_ = tryBlobs(row.filledCues, row.filledLoops, row.filledActiveLoops)
		if !haveBase && row.track.FastKnown {
			_ = tryBlobs(row.track.FastCues, row.track.FastLoops, int64(row.track.FastActive))
		}
		if !haveBase {
			offsets := []int{int(math.Round(offset))}
			if offsets[0] != 0 {
				offsets = append(offsets, 0)
			}
			synth := rekordbox.Track{
				SampleRate:  int(math.Round(deck.SampleRate)),
				SampleCount: uint64(math.Round(deck.SampleCount)),
			}
		digestSearch:
			for _, list := range [4][]rekordbox.Cue{anlzOrig[1], anlzOrig[2], oneOrig, anlzOrig[0]} {
				if len(list) == 0 {
					continue
				}
				for _, tryOff := range offsets {
					synth.StartOffsetSamples = tryOff
					p, err := enginedb.EncodePerformance(synth, &rekordbox.Analysis{Cues: list})
					if err != nil {
						continue
					}
					if tryBlobs(p.QuickCues, p.Loops, int64(p.ActiveLoops)) {
						break digestSearch
					}
				}
			}
		}
	}

	if !haveBase {
		return out
	}
	for s := 0; s < 8; s++ {
		hc, lp := deck.HotCues[s], deck.Loops[s]
		if !deck.QuickCuesUnknown && hc != nil && hc.Color != ([4]byte{}) && hasHot[s] && !sameDeckCueColor(baseHot[s], hc.Color) {
			out.hot[s] = true
		}
		if !deck.LoopsUnknown && lp != nil {
			rgb := lp.Color
			if hc != nil {
				rgb = cmp.Or(lp.Color, hc.Color)
			}
			baseRGB, ok := baseLoop[s], hasLoop[s]
			if !ok {
				baseRGB, ok = baseHot[s], hasHot[s]
			}
			if rgb != ([4]byte{}) && ok && !sameDeckCueColor(baseRGB, rgb) {
				out.loop[s] = true
			}
		}
	}
	return out
}

func resolveCueColor(pad uint32, isLoop bool, name string, deckRGB [4]byte, oc rekordbox.Cue, hasOrig, edited bool) ([4]byte, byte) {
	deckRGB = canonicalCueRGB(deckRGB)
	if hasOrig && oc.Loop == isLoop {
		if !edited {
			if uncoloured(oc) {
				return [4]byte{}, 0
			}
			return oc.Color, oc.ColorCode
		}
		if oc.Color == deckRGB && oc.ColorCode != 0 {
			return deckRGB, oc.ColorCode
		}
		return deckRGB, rekordbox.NearestCueColorCode(deckRGB)
	}
	isDefault := isEngineDefaultHotCueColor(pad, deckRGB)
	if isLoop {
		isDefault = isEngineDefaultLoopColor(pad, deckRGB)
	}
	if !edited && name == "" {
		if isDefault {
			return [4]byte{}, 0
		}
		return deckRGB, 0
	}
	return deckRGB, rekordbox.NearestCueColorCode(deckRGB)
}

// isDefaultEnginePadName reports Engine's auto-generated unnamed hot-cue label ("Cue 1".."Cue 8").
// Stripping it for unnamed deck pads yields rekordbox's compact 44/48-byte unnamed PCP2 layout.
func isDefaultEnginePadName(pad uint32, name string) bool {
	return pad >= 1 && pad <= 8 && name == fmt.Sprintf("Cue %d", pad)
}

// mergeEngineCues is the cue list the export gets for the deck's cues: the deck's hot cues and
// loops, with what the import had and Engine cannot hold kept (clamped starts, loop fractions,
// colour codes, no colour), and the imported memory points as they are. NULL/missing deck parts
// (QuickCuesUnknown / LoopsUnknown) mean unknown and never erase the export's corresponding cues.
func mergeEngineCues(orig []rekordbox.Cue, deck enginedb.DeckCues, offset float64, legacy bool) []rekordbox.Cue {
	return mergeEngineCuesWithBaseline(orig, deck, offset, legacy, cueColorEdits{})
}

func mergeEngineCuesWithBaseline(orig []rekordbox.Cue, deck enginedb.DeckCues, offset float64, legacy bool, colorEdits cueColorEdits) []rekordbox.Cue {
	if deck.QuickCuesUnknown && deck.LoopsUnknown {
		return append([]rekordbox.Cue(nil), orig...)
	}
	origHot := map[uint32]rekordbox.Cue{}
	var memPoints, memLoops []rekordbox.Cue
	for _, c := range orig {
		switch {
		case c.HotCue > 0:
			origHot[c.HotCue] = c
		case c.Loop:
			memLoops = append(memLoops, c)
		default:
			memPoints = append(memPoints, c)
		}
	}
	toMS := func(samples float64) uint32 {
		return deckSamplesToMS(samples, offset, deck.SampleRate)
	}
	// atZero: the deck clamped to zero a cue the import has before the track's first sample.
	atZero := func(samples float64, oc rekordbox.Cue) bool {
		return samples <= 0.5 && float64(oc.TimeMS)*deck.SampleRate/1000 <= offset+0.5
	}
	// sameLoop: the deck's loop is the imported loop oc; start is the one to write.
	sameLoop := func(samples float64, oc rekordbox.Cue, start, end uint32) (uint32, bool) {
		if atZero(samples, oc) && near(oc.EndMS, end) && oc.TimeMS < end {
			start = oc.TimeMS
		}
		return start, near(oc.TimeMS, start) && near(oc.EndMS, end)
	}
	var out []rekordbox.Cue
	var consumed [8]bool
	if deck.QuickCuesUnknown {
		for s := 0; s < 8; s++ {
			pad := uint32(s + 1)
			oc, hasOrig := origHot[pad]
			if !hasOrig {
				continue
			}
			if oc.Loop && !deck.LoopsUnknown {
				if lp := deck.Loops[s]; lp != nil && near(oc.TimeMS, toMS(lp.StartSamples)) {
					consumed[s] = true
					start, end := oc.TimeMS, max(toMS(lp.EndSamples), oc.TimeMS+1)
					name := lp.Name
					if isDefaultEnginePadName(pad, name) && oc.Name == "" {
						name = ""
					}
					if name == "" {
						name = oc.Name
					}
					rgb, code := resolveCueColor(pad, true, name, lp.Color, oc, true, colorEdits.loop[s])
					var num, den uint16
					if st, ok := sameLoop(lp.StartSamples, oc, start, end); ok {
						start, num, den = st, oc.LoopNumerator, oc.LoopDenominator
					}
					if near(oc.TimeMS, start) && near(oc.EndMS, end) && oc.Active == lp.Active && oc.Name == name && !colorEdits.loop[s] {
						out = append(out, oc)
					} else {
						out = append(out, rekordbox.Cue{HotCue: pad, TimeMS: start, EndMS: end, Loop: true, Active: lp.Active, Name: name, Color: rgb, ColorCode: code, LoopNumerator: num, LoopDenominator: den, Extended: true})
					}
					continue
				}
			}
			out = append(out, oc)
		}
	} else {
		for s := 0; s < 8; s++ {
			hc := deck.HotCues[s]
			if hc == nil {
				continue
			}
			pad := uint32(s + 1)
			start := toMS(hc.Samples)
			oc, hasOrig := origHot[pad]
			if lp := deck.Loops[s]; lp != nil && near(start, toMS(lp.StartSamples)) {
				consumed[s] = true
				end := max(toMS(lp.EndSamples), start+1)
				name, deckRGB := cmp.Or(lp.Name, hc.Name), cmp.Or(lp.Color, hc.Color)
				if isDefaultEnginePadName(pad, name) && (!hasOrig || oc.Name == "") {
					name = ""
				}
				rgb, code := resolveCueColor(pad, true, name, deckRGB, oc, hasOrig, colorEdits.loop[s])
				var num, den uint16
				if st, ok := sameLoop(hc.Samples, oc, start, end); hasOrig && oc.Loop && ok {
					start, num, den = st, oc.LoopNumerator, oc.LoopDenominator
				}
				out = append(out, rekordbox.Cue{HotCue: pad, TimeMS: start, EndMS: end, Loop: true, Active: lp.Active, Name: name, Color: rgb, ColorCode: code, LoopNumerator: num, LoopDenominator: den, Extended: true})
				continue
			}
			if deck.LoopsUnknown && hasOrig && oc.Loop && (atZero(hc.Samples, oc) || near(oc.TimeMS, start) || (legacy && hc.Name == "" && oc.Name == "" && max(oc.TimeMS, start)-min(oc.TimeMS, start) <= 60)) {
				c := oc
				if hc.Name != "" && !isDefaultEnginePadName(pad, hc.Name) {
					c.Name = hc.Name
				}
				out = append(out, c)
				continue
			}
			name := hc.Name
			if isDefaultEnginePadName(pad, name) && (!hasOrig || oc.Name == "") {
				name = ""
			}
			rgb, code := resolveCueColor(pad, false, name, hc.Color, oc, hasOrig, colorEdits.hot[s])
			if hasOrig && !oc.Loop && (atZero(hc.Samples, oc) || legacy && hc.Name == "" && oc.Name == "" && max(oc.TimeMS, start)-min(oc.TimeMS, start) <= 60) {
				start = oc.TimeMS
			}
			out = append(out, rekordbox.Cue{HotCue: pad, TimeMS: start, Name: name, Color: rgb, ColorCode: code, Extended: true})
		}
	}
	if deck.LoopsUnknown {
		out = append(out, memLoops...)
	} else {
		for s, lp := range deck.Loops {
			if consumed[s] || lp == nil {
				continue
			}
			start, end := toMS(lp.StartSamples), toMS(lp.EndSamples)
			if end <= start {
				continue
			}
			id := rekordbox.NearestMemoryColorID(lp.Color)
			var num, den uint16
			for _, oc := range memLoops {
				if st, ok := sameLoop(lp.StartSamples, oc, start, end); ok {
					start, num, den = st, oc.LoopNumerator, oc.LoopDenominator
					if uncoloured(oc) && lp.Color == engineDefaultLoopColor {
						id = 0
					} else if oc.ColorID != 0 {
						id = oc.ColorID
					}
					break
				}
			}
			out = append(out, rekordbox.Cue{TimeMS: start, EndMS: end, Loop: true, Active: lp.Active, Name: lp.Name, ColorID: id, LoopNumerator: num, LoopDenominator: den, Extended: true})
		}
	}
	if !deck.QuickCuesUnknown && deck.MainCue >= 0 && deck.MainCueAdjusted {
		mainMS := toMS(deck.MainCue)
		seenMain := false
		for _, mc := range memPoints {
			if near(mc.TimeMS, mainMS) || atZero(deck.MainCue, mc) {
				seenMain = true
				break
			}
		}
		if !seenMain {
			for _, ml := range memLoops {
				if near(ml.TimeMS, mainMS) || atZero(deck.MainCue, ml) {
					seenMain = true
					break
				}
			}
		}
		if !seenMain {
			memPoints = append(memPoints, rekordbox.Cue{HotCue: 0, TimeMS: mainMS, Extended: true})
		}
	}
	return append(out, memPoints...)
}
