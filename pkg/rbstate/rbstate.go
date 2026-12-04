// Package rbstate holds the rekordbox bridge's state formats: the snapshot beside a stick's m.db,
// the stage on the deck, the volume lock and the stamp. It imports nothing else of EngineX, so
// every reader of bridge state can use it (docs/design/rekordbox-bridge-v2.md, section 1.3).
package rbstate

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"strings"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

const (
	SnapshotName = ".rb-bridge-snapshot" // in Engine Library/Database2
	// Rules is part of every stamp and track signature: raising it stages every track again.
	// 5 follows the stamp versions v2-v4 of earlier builds; 6: #318 MP3 encoder offset + M4A elst priming fallback;
	// 7: #318 M4A priming after leading empty edits, and the refresh of on-demand rows filled under
	// rules 5 and 6 (pkg/bridge/rules_reset.go).
	Rules  = 7
	Format = 2 // of the snapshot file

	// ModeFull is the full background-perf build mode (and empty legacy default).
	ModeFull = ""
	// ModeOnDemand is the CDJ direct-read on-demand mode.
	ModeOnDemand = "ondemand"
)

// ErrLocked: another process holds the volume's lock.
var ErrLocked = errors.New("rbstate: the volume is locked by another bridge process")

// Layouts of a stick with two libraries (the setting rb_library_view).
const (
	LayoutFolders    = "folders"    // three top folders: merged, Device Library, OneLibrary
	LayoutMerged     = "merged"     // the merged view at the root
	LayoutDevice     = "device"     // Device Library only
	LayoutOneLibrary = "onelibrary" // OneLibrary only
)

// StemsRowTitle names the empty playlist the bridge writes first in each of the three folders
// (LayoutFolders): the deck's UI hook makes Engine show it as its own Stems row there, the same
// list as the drive's root row (tools/ui-mod/stems_folder_row.h). "Stems" and U+2060 WORD JOINER:
// no export spells a list so by accident, and it reads "Stems" where the hook does not run.
const StemsRowTitle = "Stems\u2060"

// FolderStemsRow: write that row. The hook knows the armhf Engines (5.3.0 and 5.3.0-sclive4); on
// arm64 (AZ04) the folders stay without it until the hook follows there.
var FolderStemsRow = runtime.GOARCH == "arm"

// LibraryKind names where a track's row comes from.
type LibraryKind uint8

const (
	DeviceLibrary LibraryKind = 1 // PIONEER/rekordbox/export.pdb
	OneLibrary    LibraryKind = 2 // PIONEER/rekordbox/exportLibrary.db
	LinkLibrary   LibraryKind = 3 // a CDJ library staged over Pro DJ Link
)

// FileSig is a file as a stat sees it. Rel is volume-relative, as spelled on the volume.
type FileSig struct {
	Rel     string `json:"r"`
	Size    int64  `json:"s"`
	MTimeNS int64  `json:"m"`
}

// IsZero reports a signature that names no file.
func (f FileSig) IsZero() bool { return f == FileSig{} }

// SourceRef is a track's row in one library.
type SourceRef struct {
	Kind       LibraryKind `json:"k"`
	Source     string      `json:"s,omitempty"` // the staged library's name for LinkLibrary
	ID         uint32      `json:"i"`
	RecordHash string      `json:"h,omitempty"`
}

// Pending is the work that is not in m.db yet.
type Pending struct {
	Rows   int  `json:"rows,omitempty"`   // tracks of the view without a row, or whose row lacks the export's fields
	Lists  bool `json:"lists,omitempty"`  // the lists are not the view's yet
	Perf   int  `json:"perf,omitempty"`   // rows without performance data for their current signature
	Verify bool `json:"verify,omitempty"` // the export changed and not every track's files were compared yet
}

// None reports that the library is complete for its stamp.
func (p Pending) None() bool { return p == Pending{} }

// Header is the snapshot's first line: all an unchanged insert reads.
type Header struct {
	Format      int       `json:"format"`
	Rules       int       `json:"rules"`
	LibraryUUID string    `json:"uuid"`
	Stamp       string    `json:"stamp"`
	Layout      string    `json:"layout"`
	Sources     []FileSig `json:"sources"`
	Tracks      int       `json:"tracks"`
	Lists       int       `json:"lists"`
	Pending     Pending   `json:"pending"`
	Applied     int64     `json:"applied"` // unix seconds of the last commit
	Commit      int64     `json:"commit"`  // the library's commit ID this snapshot describes (see SaveNext)
	// LegacyArtwork records that an adopted older library may still hold TEXT AlbumArt hashes
	// needing bounded background conversion and Artwork/*.jpg extraction.
	LegacyArtwork bool `json:"legacyArtwork,omitempty"`
	// Base, in a swap snapshot only: the state of the stick's library (enginedb.LibraryState)
	// whose every row the next library has taken.
	Base string `json:"base,omitempty"`
	// Mode distinguishes build modes that share Rules ("" = full perf build, "ondemand" = CDJ direct-read).
	Mode string `json:"mode,omitempty"`
	// RepairStamp records that historical .enginex-backup ANLZ cue-layout repair has run for this volume state.
	RepairStamp string `json:"repairStamp,omitempty"`
	// SettleCursor is the highest EngineID whose historical Synced==nil baseline settle pass
	// has been checkpointed for the current export stamp.
	SettleCursor int64 `json:"settleCursor,omitempty"`
	// BrowseAt and BrowseStamp pin the snapshot generation whose contents .rb-bridge-browse holds
	// so cue write-back metadata bumps (Applied/Stamp) do not invalidate an unchanged browse index.
	BrowseAt    int64  `json:"browseAt,omitempty"`
	BrowseStamp string `json:"browseStamp,omitempty"`
	// AllSettled reports that every non-native track in the snapshot already has a baseline Synced digest.
	AllSettled bool `json:"allSettled,omitempty"`
	// DjayOneLibrary reports that exportLibrary.db contains Algoriddim djay vendor tables
	// (djay_content / djay_migrations), so cue write-back stays read-only until verified (#112).
	DjayOneLibrary bool `json:"djayOneLibrary,omitempty"`
}

// ComputeAllSettled reports whether every non-native track in s has a recorded Synced digest
// or has already been covered by SettleCursor.
func ComputeAllSettled(s *Snapshot) bool {
	if s == nil {
		return false
	}
	for _, t := range s.Tracks {
		if t != nil && !t.Native && len(t.Synced) == 0 && (t.EngineID == 0 || t.EngineID > s.Header.SettleCursor) {
			return false
		}
	}
	return true
}

// PerfState says what a row's performance data is.
type PerfState uint8

const (
	PerfNone     PerfState = 0 // what the export alone gives, and what Engine added
	PerfApplied  PerfState = 1 // grid, cues, loops and waveforms written from Built
	PerfDegraded PerfState = 2 // the sources were unreadable for Built; tried again when they change
	PerfDeck     PerfState = 3 // the deck changed the row: it stays the deck's until the export changes
	PerfMissing  PerfState = 4 // the volume has no file for the track: it has no row until the file is back
)

// TrackSig is everything a track's staged data was built from.
type TrackSig struct {
	// Rules: the rules it was built under. An on-demand row has no other Built: the rules refresh
	// (#318) sets Rules alone once it has looked at the row under them.
	Rules   int       `json:"v,omitempty"`
	Row     string    `json:"w,omitempty"` // the view's hash of the export fields
	Audio   FileSig   `json:"a"`
	ANLZ    []FileSig `json:"z,omitempty"` // the .DAT, .EXT and .2EX that exist
	Artwork FileSig   `json:"c"`           // zero when the export names none
}

// Equal reports the same inputs.
func (s TrackSig) Equal(o TrackSig) bool {
	return s.Rules == o.Rules && s.Row == o.Row && s.Audio == o.Audio && s.Artwork == o.Artwork && slices.Equal(s.ANLZ, o.ANLZ)
}

// Track is one track of the stick's library.
type Track struct {
	Key          string      `json:"k"`
	EngineID     int64       `json:"id,omitempty"`  // Track.id; 0 while the row is not written
	Rel          string      `json:"p"`             // the row's path without "../"; the export's spelling until Resolved
	AnalysisPath string      `json:"ap,omitempty"`  // volume-relative rekordbox ANLZ .DAT path from the export
	ArtworkPath  string      `json:"aw,omitempty"`  // volume-relative rekordbox artwork path from the export
	Duration     float64     `json:"dur,omitempty"` // export duration in seconds (for on-demand overview scaling)
	SampleRate   int         `json:"sr,omitempty"`  // export sample rate in Hz (for on-demand overview scaling)
	Resolved     bool        `json:"res,omitempty"`
	Refs         []SourceRef `json:"refs,omitempty"`
	Row          string      `json:"row,omitempty"` // the view hash the row was written from
	Rating       int         `json:"rt,omitempty"`  // the rating the bridge last wrote: another one in the row is the deck's
	Perf         PerfState   `json:"perf,omitempty"`
	Built        TrackSig    `json:"built"`
	Written      []byte      `json:"wr,omitempty"` // digest of grid, cues and loops as the bridge last wrote them
	// Write-back's note of the row: the digest of its cues, loops and tags the export holds, and
	// the row's lastEditTime then. A row whose time has not moved is not read.
	Synced           []byte `json:"sy,omitempty"`
	MetaDigest       []byte `json:"md,omitempty"`
	Edit             int64  `json:"ed,omitempty"`
	Native           bool   `json:"nat,omitempty"` // an Engine-made row: lists refer to it, the bridge never writes it
	FastCues         []byte `json:"frc,omitempty"`
	FastLoops        []byte `json:"frl,omitempty"`
	FastActive       uint32 `json:"fra,omitempty"`
	FastKnown        bool   `json:"frk,omitempty"`
	SyncedColorTag   []byte `json:"sct,omitempty"`
	SyncedHotColors  []byte `json:"shc,omitempty"`
	SyncedLoopColors []byte `json:"slc,omitempty"`
	ExportRefresh    bool   `json:"er,omitempty"`
}

// List is one playlist or folder of the view.
type List struct {
	Key      string `json:"k"`
	EngineID int64  `json:"id,omitempty"` // Playlist.id
	Hash     string `json:"h"`
}

// Snapshot is the last import of a stick: what m.db holds of the export, by key.
type Snapshot struct {
	Header
	Tracks map[string]*Track
	Lists  map[string]*List
}

// New returns an empty snapshot of the library uuid.
func New(uuid string) *Snapshot {
	return &Snapshot{
		Header: Header{Format: Format, Rules: Rules, LibraryUUID: uuid},
		Tracks: map[string]*Track{},
		Lists:  map[string]*List{},
	}
}

// TrackAt is the track of an Engine path ("../Contents/…") or of a volume-relative path.
func (s *Snapshot) TrackAt(enginePath string) (*Track, bool) {
	t, ok := s.Tracks[FoldPath(enginePath)]
	return t, ok
}

// EngineIDs is the set of Track.id values the bridge owns in the library.
func (s *Snapshot) EngineIDs() map[int64]bool {
	ids, _ := s.EngineIDsContext(context.Background())
	return ids
}

// EngineIDsContext returns the set of Track.id values the bridge owns while observing ctx.
func (s *Snapshot) EngineIDsContext(ctx context.Context) (map[int64]bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ids := make(map[int64]bool, len(s.Tracks))
	i := 0
	for _, t := range s.Tracks {
		if i&255 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		i++
		if t.EngineID != 0 && !t.Native {
			ids[t.EngineID] = true
		}
	}
	return ids, nil
}

// FoldPath is a track's key: its volume-relative path with forward slashes, without a leading
// "/" or "../", NFC and case-folded, the equivalence pkg/compat resolves paths by.
func FoldPath(rel string) string {
	rel = strings.ReplaceAll(rel, "\\", "/")
	rel = strings.TrimPrefix(rel, "../")
	rel = strings.TrimLeft(rel, "/")
	ascii, upper := true, false
	for i := 0; i < len(rel); i++ {
		c := rel[i]
		if c >= 0x80 {
			ascii = false
			break
		}
		upper = upper || (c >= 'A' && c <= 'Z')
	}
	if ascii {
		if !upper {
			return rel
		}
		return strings.ToLower(rel)
	}
	return norm.NFC.String(cases.Fold().String(norm.NFC.String(rel)))
}

// Stamp names an import's inputs: the rules, the layout, each export file and the staged CDJ
// libraries. Sizes and times only name the files; they never choose between libraries. The three
// folders with their Stems rows are a layout of their own, so a library built without them (an
// older bridge) is built again once: its lists, not its tracks.
func Stamp(layout string, sources []FileSig, staged string) string {
	if len(sources) == 0 && staged == "" {
		return ""
	}
	if layout == LayoutFolders && FolderStemsRow {
		layout += "+stems"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "v%d %s", Rules, layout)
	for _, f := range sources {
		fmt.Fprintf(&b, " | %s %d %d", f.Rel, f.Size, f.MTimeNS)
	}
	if staged != "" {
		b.WriteString(" | staged " + staged)
	}
	return b.String()
}
