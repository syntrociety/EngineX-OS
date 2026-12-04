package rbstate

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	pathpkg "path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"

	"github.com/Cd1s/EngineX-OS/pkg/compat"
)

const (
	// BrowseIndexName sits beside .rb-bridge-snapshot in Engine Library/Database2 when on-demand
	// browse direct-read is active. It is a flat, pull-safe, C-readable index mapping Track.id ->
	// AnalysisPath (for on-demand .rgb / overviewWaveFormData) and base64url(DirectArtworkHash) ->
	// ArtworkPath (for on-demand Engine Library/Artwork/*.jpg -> PIONEER/Artwork/... redirect).
	BrowseIndexName = ".rb-bridge-browse"
	BrowseSwapName  = BrowseIndexName + ".swap"
	browseMagic     = "RBB1 "
)

// DirectArtworkHash is the deterministic 20-byte AlbumArt.hash used for on-demand direct-read
// covers from PIONEER/Artwork/... (AlbumArt.albumArt = NULL).
func DirectArtworkHash(artworkPath string) []byte {
	sum := sha1.Sum([]byte("rb:" + artworkPath))
	return sum[:]
}

// DirectArtworkStem is the Engine Library/Artwork/<stem>.jpg filename stem for artworkPath.
func DirectArtworkStem(artworkPath string) string {
	return base64.RawURLEncoding.EncodeToString(DirectArtworkHash(artworkPath))
}

func cleanBrowseField(s string) bool {
	return s != "" && !strings.ContainsAny(s, "\t\r\n\x00")
}

// BrowseTag binds a .rb-bridge-browse file to a specific snapshot generation, build mode, and export stamp.
func BrowseTag(h Header) string {
	applied, stamp := h.Applied, h.Stamp
	if h.BrowseStamp != "" {
		applied, stamp = h.BrowseAt, h.BrowseStamp
	}
	return fmt.Sprintf("v1:%d:%d:%s:%s", h.Commit, applied, h.Mode, stamp)
}

// ReadBrowseHeader reads the RBB1 header line from file without loading track/artwork rows.
func ReadBrowseHeader(file string) (uuid, tag string, err error) {
	f, err := os.Open(file)
	if err != nil {
		return "", "", err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return "", "", err
	}
	if !st.Mode().IsRegular() {
		return "", "", fmt.Errorf("browse index is not a regular file")
	}
	r := bufio.NewReaderSize(io.LimitReader(f, 4096), 4096)
	line, err := r.ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", "", err
	}
	if !strings.HasSuffix(line, "\n") {
		return "", "", fmt.Errorf("browse index header truncated")
	}
	if !strings.HasPrefix(line, browseMagic) {
		return "", "", fmt.Errorf("browse index invalid magic")
	}
	rest := strings.TrimRight(line[len(browseMagic):], "\r\n")
	u, tg, _ := strings.Cut(rest, " ")
	if u == "" {
		return "", "", fmt.Errorf("browse index missing uuid")
	}
	return u, tg, nil
}

// BrowseIndexMatchesFile reports whether file is an RBB1 index whose UUID and tag match h.
func BrowseIndexMatchesFile(file string, h Header) bool {
	if h.LibraryUUID == "" {
		return false
	}
	uuid, tag, err := ReadBrowseHeader(file)
	return err == nil && uuid == h.LibraryUUID && tag != "" && tag == BrowseTag(h)
}

// BrowseIndexMatches reports whether dbDir/.rb-bridge-browse matches snapshot header h.
func BrowseIndexMatches(dbDir string, h Header) bool {
	return BrowseIndexMatchesFile(filepath.Join(dbDir, BrowseIndexName), h)
}

// EncodeBrowseIndex formats the snapshot's track analysis and artwork mappings as a flat text
// table readable directly by the C browse hook without parsing gob. Covers keep the export's own
// paths; SaveBrowseIndexAsCtx writes them as they are on the stick.
func EncodeBrowseIndex(s *Snapshot) []byte { return encodeBrowseIndex(s, nil) }

// browseResolvedRow tells the hook that every A row is the picture's path as it is on the stick, so it
// opens exactly that (one open, no folder guess, review Finding 4); without it, a table an older build
// wrote, the hook finds the export folder's name once at load.
const browseResolvedRow = "R\t1\n"

func encodeBrowseIndex(s *Snapshot, onStick func(exportPath string) (string, bool)) []byte {
	var b bytes.Buffer
	if s == nil {
		return nil
	}
	b.Grow(64 + len(s.Tracks)*96)
	b.WriteString(browseMagic)
	b.WriteString(s.LibraryUUID)
	b.WriteByte(' ')
	b.WriteString(BrowseTag(s.Header))
	b.WriteByte('\n')
	if onStick != nil {
		b.WriteString(browseResolvedRow)
	}

	tracks := make([]*Track, 0, len(s.Tracks))
	artByStem := make(map[string]string)
	for _, t := range s.Tracks {
		if t == nil || t.Native || t.EngineID <= 0 || t.Perf == PerfMissing {
			continue
		}
		if cleanBrowseField(t.AnalysisPath) {
			tracks = append(tracks, t)
		}
		if cleanBrowseField(t.ArtworkPath) {
			stem := DirectArtworkStem(t.ArtworkPath)
			if _, exists := artByStem[stem]; !exists {
				artByStem[stem] = t.ArtworkPath
			}
		}
	}
	slices.SortFunc(tracks, func(a, c *Track) int {
		if a.EngineID < c.EngineID {
			return -1
		}
		if a.EngineID > c.EngineID {
			return 1
		}
		return strings.Compare(a.Key, c.Key)
	})
	for _, t := range tracks {
		sr := t.SampleRate
		if sr <= 0 {
			sr = 44100
		}
		dur := t.Duration
		if dur < 0 {
			dur = 0
		}
		fmt.Fprintf(&b, "T\t%d\t%.3f\t%d\t%s\n", t.EngineID, dur, sr, t.AnalysisPath)
	}
	stems := make([]string, 0, len(artByStem))
	for stem := range artByStem {
		stems = append(stems, stem)
	}
	slices.Sort(stems)
	for _, stem := range stems {
		p := artByStem[stem]
		if onStick != nil {
			// A picture that is not on the stick keeps the export's path: the hook finds no file there
			// either, and Engine shows the placeholder, as for a stock library without the file.
			if q, ok := onStick(p); ok && cleanBrowseField(q) {
				p = q
			}
		}
		fmt.Fprintf(&b, "A\t%s\t%s\n", stem, p)
	}
	return b.Bytes()
}

// coverPaths resolves the export's cover paths to their names on the stick at mount: each folder once
// through compat.Resolver (case, NFC/NFD, the hidden or lowercase PIONEER folder; small folders), and a
// file name as the export writes it where the filesystem folds ASCII case itself (FAT32, exFAT, HFS+: no
// lookup at all), else when a first file of its folder opens so, else through that folder's listing. The
// folder holding thousands of covers is never touched for a stick rekordbox wrote: on FAT32 the first
// lookup in it reads the whole directory, seconds at deck speed (replica, 2026-11-29: the 2,400-track
// insert ran into its deadline with one probe lookup there).
type coverPaths struct {
	ctx   context.Context
	mount string
	r     *compat.Resolver
	dirs  map[string]*coverDir
	folds bool // the filesystem compares ASCII names without case
}

type coverDir struct {
	rel   string
	err   error
	exact int8 // 0 unknown, 1 names open as the export writes them, -1 the folder is listed
}

func newCoverPaths(ctx context.Context, mount string) *coverPaths {
	r, err := compat.NewResolver(mount)
	if err != nil {
		return nil
	}
	return &coverPaths{ctx: ctx, mount: mount, r: r, dirs: map[string]*coverDir{}, folds: foldsASCIICase(mount)}
}

// foldsASCIICase: FAT (vfat), exFAT and HFS+ look names up without ASCII case (HFSX, which does not,
// is not written to DJ sticks); any other filesystem is asked file by file.
func foldsASCIICase(mount string) bool {
	var st syscall.Statfs_t
	if syscall.Statfs(mount, &st) != nil {
		return false
	}
	switch int64(st.Type) {
	case 0x4d44, 0x2011bab0, 0x482b: // MSDOS_SUPER_MAGIC, EXFAT_SUPER_MAGIC, HFSPLUS_SUPER_MAGIC
		return true
	}
	return false
}

func (c *coverPaths) onStick(export string) (string, bool) {
	clean, err := compat.CleanRelative(export)
	if err != nil {
		return "", false
	}
	dir, name := pathpkg.Split(clean)
	dir = strings.TrimSuffix(dir, "/")
	d := c.dirs[dir]
	if d == nil {
		d = &coverDir{}
		if dir != "" {
			d.rel, d.err = c.r.ResolveContext(c.ctx, dir)
		}
		c.dirs[dir] = d
	}
	if d.err != nil || name == "" {
		return "", false
	}
	if isASCII(name) && c.folds {
		return "/" + pathpkg.Join(d.rel, name), true
	}
	if isASCII(name) {
		if d.exact == 0 {
			d.exact = -1
			if st, err := os.Lstat(filepath.Join(c.mount, filepath.FromSlash(d.rel), name)); err == nil && st.Mode().IsRegular() {
				d.exact = 1
			}
		}
		if d.exact == 1 {
			return "/" + pathpkg.Join(d.rel, name), true
		}
	}
	rel, err := c.r.ResolveContext(c.ctx, pathpkg.Join(d.rel, name))
	if err != nil {
		return "", false
	}
	return "/" + rel, true
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

// mountOfBrowseFile is the stick a table file in <mount>/Engine Library/Database2 belongs to.
func mountOfBrowseFile(file string) (string, bool) {
	dir := filepath.Dir(file)
	if filepath.Base(dir) != "Database2" || filepath.Base(filepath.Dir(dir)) != "Engine Library" {
		return "", false
	}
	return filepath.Dir(filepath.Dir(dir)), true
}

// SaveBrowseIndex writes .rb-bridge-browse into dbDir, pull-safe.
func SaveBrowseIndex(dbDir string, s *Snapshot) error {
	return SaveBrowseIndexCtx(context.Background(), dbDir, s)
}

// SaveBrowseIndexCtx writes .rb-bridge-browse while honoring ctx cancellation.
func SaveBrowseIndexCtx(ctx context.Context, dbDir string, s *Snapshot) error {
	return SaveBrowseIndexAsCtx(ctx, filepath.Join(dbDir, BrowseIndexName), s)
}

// SaveBrowseIndexAs writes the browse index to file, pull-safe.
func SaveBrowseIndexAs(file string, s *Snapshot) error {
	return SaveBrowseIndexAsCtx(context.Background(), file, s)
}

// SaveBrowseIndexAsCtx encodes and writes the browse index while honoring ctx cancellation.
// A table in a stick's Engine Library/Database2 holds each cover's path as it is on that stick.
func SaveBrowseIndexAsCtx(ctx context.Context, file string, s *Snapshot) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	var onStick func(string) (string, bool)
	if mount, ok := mountOfBrowseFile(file); ok {
		if c := newCoverPaths(ctx, mount); c != nil {
			onStick = c.onStick
		}
	}
	body := encodeBrowseIndex(s, onStick)
	if err := ctx.Err(); err != nil {
		return err
	}
	return ReplaceFileCtx(ctx, file, body)
}

// browseArt keeps the cover rows of the tables last read, one per library, by the signature of the
// table and of the snapshot it belongs to: a lookup stats the two files and reads neither while both
// are the same (review Finding 7: a Pro DJ Link export of a 2,400-track stick read both headers for
// each of its 2,200 covers).
var browseArt struct {
	sync.Mutex
	libs map[string]*browseArtLib
	tick uint64
}

type browseArtLib struct {
	sig  [2]fileSig // .rb-bridge-browse, .rb-bridge-snapshot
	ok   bool       // the table matches the snapshot, which is on-demand
	art  map[string]string
	used uint64
}

type fileSig struct{ dev, ino, size, mtime int64 }

const browseArtLibs = 8

func statSig(file string) (fileSig, bool) {
	st, err := os.Stat(file)
	if err != nil || !st.Mode().IsRegular() {
		return fileSig{}, false
	}
	sig := fileSig{size: st.Size(), mtime: st.ModTime().UnixNano()}
	if sys, ok := st.Sys().(*syscall.Stat_t); ok {
		sig.dev, sig.ino = int64(sys.Dev), int64(sys.Ino)
	}
	return sig, true
}

// BrowseArtworkPath is the rekordbox picture of the cover Engine names <stem>.jpg in the library
// in dbDir: its "A" row in the browse table the mount build writes, the picture's path on the stick
// (as the export writes it, in a table from an older build). Engine's opens of the cover are answered
// with that file (the UI hook); the suite's own readers take it from here. ok is false without a table
// that matches the library's snapshot.
func BrowseArtworkPath(dbDir, stem string) (path string, ok bool) {
	file := filepath.Join(dbDir, BrowseIndexName)
	tableSig, ok1 := statSig(file)
	snapSig, ok2 := statSig(filepath.Join(dbDir, SnapshotName))
	if !ok1 || !ok2 {
		return "", false
	}
	sig := [2]fileSig{tableSig, snapSig}
	browseArt.Lock()
	defer browseArt.Unlock()
	if browseArt.libs == nil {
		browseArt.libs = map[string]*browseArtLib{}
	}
	browseArt.tick++
	lib := browseArt.libs[dbDir]
	if lib == nil || lib.sig != sig {
		lib = &browseArtLib{sig: sig}
		if head, err := ReadHeader(dbDir); err == nil && head.Mode == ModeOnDemand && BrowseIndexMatchesFile(file, head) {
			if art, err := readBrowseArt(file); err == nil {
				lib.ok, lib.art = true, art
			}
		}
		if len(browseArt.libs) >= browseArtLibs && browseArt.libs[dbDir] == nil {
			var oldest string
			for k, v := range browseArt.libs {
				if oldest == "" || v.used < browseArt.libs[oldest].used {
					oldest = k
				}
			}
			delete(browseArt.libs, oldest)
		}
		browseArt.libs[dbDir] = lib
	}
	lib.used = browseArt.tick
	if !lib.ok {
		return "", false
	}
	path, ok = lib.art[stem]
	return path, ok
}

// browseArtReads counts table reads, for the test that a lookup reads no file while nothing changed.
var browseArtReads int

func readBrowseArt(file string) (map[string]string, error) {
	browseArtReads++
	f, err := os.Open(file)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	art := map[string]string{}
	scan := bufio.NewScanner(io.LimitReader(f, 64<<20))
	for scan.Scan() {
		if fields := strings.SplitN(scan.Text(), "\t", 3); len(fields) == 3 && fields[0] == "A" {
			art[fields[1]] = fields[2]
		}
	}
	return art, scan.Err()
}
