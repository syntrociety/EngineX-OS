package dbhealer

import (
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

type trackPathRow struct {
	id        int64
	path      string
	filename  string
	fileBytes int64
	streaming string
}

type scanTrackRow struct {
	id   int64
	path string
}

type pathDirEntry struct {
	name      string
	isDir     bool
	isRegular bool
	isSymlink bool
}

type pathMatchStatus int

const (
	pathMatchAbsent pathMatchStatus = iota
	pathMatchFound
	pathMatchAmbiguous
)

type fileIdentity struct {
	dev uint64
	ino uint64
	ok  bool
}

func statIdentity(info os.FileInfo) fileIdentity {
	if info == nil {
		return fileIdentity{}
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fileIdentity{}
	}
	return fileIdentity{dev: uint64(st.Dev), ino: uint64(st.Ino), ok: true}
}

func statNlink(info os.FileInfo) uint64 {
	if info == nil {
		return 0
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0
	}
	return uint64(st.Nlink)
}

const (
	// cleanPathProbeCap bounds how long mount-time path healing spends probing
	// healthy/clean Track.path rows when the caller provided a deadline (e.g.
	// the 20 s edisksd mount hook), so healthy large libraries never stall
	// insert or starve base heal.
	cleanPathProbeCap = 500 * time.Millisecond

	pathScanPageSize       = 2048
	ownerScanPageSize      = 2048
	ownerFullIndexMaxRows  = 50000
	pathProbeCursorFile    = ".enginex-path-probe-cursor"
	pathProbeCursorV1      = "v1"
	pathProbeCursorVersion = "v2"

	// eligibleLocalTrackWhere is shared by both the main sweep and the
	// fallback remaining-count query so they always measure the exact same
	// eligible set of local, non-streaming, non-empty-path tracks. Avoiding
	// per-row lower()/LIKE/COALESCE keeps SQLite page scans fast even under
	// -race on 120k-row libraries.
	eligibleLocalTrackWhere = `path IS NOT NULL AND path <> '' AND (streamingSource IS NULL OR streamingSource = '') AND (uri IS NULL OR uri = '')`
)

// Test hooks for deterministic fault/driver simulation.
var (
	pathSameFile                = os.SameFile
	ownershipScanPageHook       func()
	ownershipRevalidatePageHook func()
	// Runs after a resumed ownership check allowed a rewrite, before its commit.
	ownershipBeforeResumeCommitHook func()
)

type mountDirCache struct {
	mount     string
	dirs      map[string][]pathDirEntry
	exact     map[string]map[string]pathDirEntry
	statCache map[string]cachedLstat
}

type cachedLstat struct {
	info os.FileInfo
	ok   bool
}

func newMountDirCache(mount string) *mountDirCache {
	return &mountDirCache{
		mount:     mount,
		dirs:      make(map[string][]pathDirEntry),
		exact:     make(map[string]map[string]pathDirEntry),
		statCache: make(map[string]cachedLstat),
	}
}

func (c *mountDirCache) lstatRel(rel string) (os.FileInfo, bool) {
	if cached, ok := c.statCache[rel]; ok {
		return cached.info, cached.ok
	}
	full := c.mount
	if rel != "" {
		full = filepath.Join(c.mount, filepath.FromSlash(rel))
	}
	st, err := os.Lstat(full)
	if err != nil {
		c.statCache[rel] = cachedLstat{ok: false}
		return nil, false
	}
	c.statCache[rel] = cachedLstat{info: st, ok: true}
	return st, true
}

func (c *mountDirCache) readDir(ctx context.Context, relDir string) ([]pathDirEntry, map[string]pathDirEntry, bool, error) {
	if entries, ok := c.dirs[relDir]; ok {
		return entries, c.exact[relDir], entries != nil, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, false, err
	}
	full := c.mount
	if relDir != "" {
		full = filepath.Join(c.mount, filepath.FromSlash(relDir))
	}
	f, err := os.Open(full)
	if err != nil {
		c.dirs[relDir] = nil
		c.exact[relDir] = nil
		return nil, nil, false, nil
	}
	defer f.Close()

	var entries []pathDirEntry
	byName := make(map[string]pathDirEntry)
	for {
		if err := ctx.Err(); err != nil {
			// Never cache partial directory listings on cancellation.
			return nil, nil, false, err
		}
		chunk, rerr := f.ReadDir(256)
		for _, ent := range chunk {
			typ := ent.Type()
			item := pathDirEntry{
				name:      ent.Name(),
				isDir:     typ.IsDir(),
				isRegular: typ.IsRegular(),
				isSymlink: typ&fs.ModeSymlink != 0,
			}
			entries = append(entries, item)
			byName[item.name] = item
		}
		if errors.Is(rerr, io.EOF) {
			break
		}
		if rerr != nil {
			c.dirs[relDir] = nil
			c.exact[relDir] = nil
			return nil, nil, false, nil
		}
	}
	if entries == nil {
		entries = []pathDirEntry{}
	}
	c.dirs[relDir] = entries
	c.exact[relDir] = byName
	return entries, byName, true, nil
}

func joinRel(cur, name string) string {
	if cur == "" {
		return name
	}
	return cur + "/" + name
}

// isExactOnDiskPath reports whether every segment of mountRel appears verbatim
// in its parent directory listing (with no symlinks). If os.Lstat succeeded on
// mountRel yet isExactOnDiskPath returns false, the mounted filesystem opened
// mountRel through a native alias (case folding, FAT32 8.3 short name,
// trailing-dot folding, or Unicode normalization).
func (c *mountDirCache) isExactOnDiskPath(ctx context.Context, mountRel string, expectDir bool) (bool, error) {
	if mountRel == "" || mountRel == "." {
		return expectDir, nil
	}
	parts := strings.Split(mountRel, "/")
	cur := ""
	for i, part := range parts {
		_, byName, ok, err := c.readDir(ctx, cur)
		if err != nil {
			return false, err
		}
		if !ok {
			return false, nil
		}
		ent, found := byName[part]
		if !found || ent.isSymlink {
			return false, nil
		}
		isLast := i == len(parts)-1
		if isLast && !expectDir {
			if !ent.isRegular {
				return false, nil
			}
		} else {
			if !ent.isDir {
				return false, nil
			}
		}
		cur = joinRel(cur, ent.name)
	}
	return true, nil
}

// resolveNativeEntry identifies the canonical directory entry corresponding to
// a component that os.Lstat already opened natively in cur. It tries exact
// byte match, os.SameFile identity, and untrimmed case-folded NFC matching
// (covering FUSE drivers with synthetic per-path inodes).
func (c *mountDirCache) resolveNativeEntry(
	ctx context.Context,
	cur string,
	part string,
	nativeSt os.FileInfo,
	wantDir bool,
	entries []pathDirEntry,
	byName map[string]pathDirEntry,
) (name string, proven bool, err error) {
	if ent, ok := byName[part]; ok {
		if ent.isSymlink {
			return "", false, nil
		}
		if (wantDir && ent.isDir) || (!wantDir && ent.isRegular) {
			return ent.name, true, nil
		}
		return "", false, nil
	}

	typeOK := func(ent pathDirEntry) bool {
		if ent.isSymlink {
			return false
		}
		if wantDir {
			return ent.isDir
		}
		return ent.isRegular
	}

	// 1. Exact kernel file identity match (covers vfat 8.3 short names,
	// kernel vfat/exfat case aliases, and trailing-dot aliases).
	var sameMatches []pathDirEntry
	for i, ent := range entries {
		if i&255 == 0 && ctx.Err() != nil {
			return "", false, ctx.Err()
		}
		if !typeOK(ent) {
			continue
		}
		est, ok := c.lstatRel(joinRel(cur, ent.name))
		if !ok {
			continue
		}
		if pathSameFile(nativeSt, est) {
			sameMatches = append(sameMatches, ent)
		}
	}
	if len(sameMatches) == 1 {
		return sameMatches[0].name, true, nil
	}
	if len(sameMatches) > 1 {
		return "", false, nil
	}

	// 2. Fallback for drivers whose synthetic inodes do not unify case aliases
	// (e.g. FUSE exfat 1.3.0): untrimmed case-folded NFC match (never trims
	// whitespace, so "Artist" matches "ARTIST" and never " Artist"). Skip for
	// FAT 8.3 '~' aliases so an unprovable 8.3 alias stays conservative.
	if strings.ContainsRune(part, '~') {
		return "", false, nil
	}
	wantFold := foldPathComponent(norm.NFC.String(part))
	var caseMatches []pathDirEntry
	for i, ent := range entries {
		if i&255 == 0 && ctx.Err() != nil {
			return "", false, ctx.Err()
		}
		if !typeOK(ent) {
			continue
		}
		if foldPathComponent(norm.NFC.String(ent.name)) == wantFold {
			caseMatches = append(caseMatches, ent)
		}
	}
	if len(caseMatches) == 1 {
		return caseMatches[0].name, true, nil
	}
	return "", false, nil
}

// resolveNativeAliasPath resolves an existing native filesystem path to its
// canonical verbatim directory-entry path. If any component cannot be uniquely
// proven to correspond to a single verbatim entry (e.g. an 8.3 alias on a
// driver without consistent inode identity), proven is false.
func (c *mountDirCache) resolveNativeAliasPath(ctx context.Context, mountRel string, expectDir bool) (canonRel string, proven bool, err error) {
	if mountRel == "" || mountRel == "." {
		return "", expectDir, nil
	}
	parts := strings.Split(mountRel, "/")
	curCanon := ""
	curRaw := ""
	for i, part := range parts {
		entries, byName, ok, rerr := c.readDir(ctx, curCanon)
		if rerr != nil {
			return "", false, rerr
		}
		if !ok {
			return "", false, nil
		}
		curRaw = joinRel(curRaw, part)
		isLast := i == len(parts)-1
		wantDir := !isLast || expectDir
		nativeSt, lok := c.lstatRel(joinRel(curCanon, part))
		if !lok {
			nativeSt, lok = c.lstatRel(curRaw)
			if !lok {
				return "", false, nil
			}
		}
		if nativeSt.Mode()&fs.ModeSymlink != 0 {
			return "", false, nil
		}
		if wantDir != nativeSt.IsDir() {
			return "", false, nil
		}
		entName, ok, err := c.resolveNativeEntry(ctx, curCanon, part, nativeSt, wantDir, entries, byName)
		if err != nil {
			return "", false, err
		}
		if !ok {
			return "", false, nil
		}
		curCanon = joinRel(curCanon, entName)
	}
	return curCanon, true, nil
}

// resolveOnDisk walks mountRel component-by-component from mount root, matching
// missing segments created by macOS / exFAT / FAT32 sync mismatches while
// refusing symlinks, ambiguous matches, and NFC-to-NFD degradation.
func (c *mountDirCache) resolveOnDisk(ctx context.Context, parts []string) (string, pathMatchStatus, error) {
	resolved, status, err := c.resolveFrom(ctx, "", parts)
	if err != nil || status != pathMatchFound {
		return "", status, err
	}
	return strings.Join(resolved, "/"), pathMatchFound, nil
}

func (c *mountDirCache) resolveFrom(ctx context.Context, cur string, parts []string) ([]string, pathMatchStatus, error) {
	if err := ctx.Err(); err != nil {
		return nil, pathMatchAbsent, err
	}
	entries, byName, ok, err := c.readDir(ctx, cur)
	if err != nil {
		return nil, pathMatchAbsent, err
	}
	if !ok {
		return nil, pathMatchAbsent, nil
	}
	part := parts[0]
	isFile := len(parts) == 1
	if isFile {
		ent, status, err := matchPathComponent(ctx, part, entries, byName, true, nil)
		if err != nil || status != pathMatchFound {
			return nil, status, err
		}
		return []string{ent.name}, pathMatchFound, nil
	}

	tried := make(map[string]bool, 2)
	wantIsNFC := norm.NFC.IsNormalString(part)

	// Step 1: Exact verbatim parent directory. Never bypass an exact-name
	// symlink; never fall back to siblings when child lookup is ambiguous.
	if ent, found := byName[part]; found {
		if ent.isSymlink {
			return nil, pathMatchAmbiguous, nil
		}
		if ent.isDir {
			tried[ent.name] = true
			tail, status, err := c.resolveFrom(ctx, joinRel(cur, ent.name), parts[1:])
			if err != nil {
				return nil, pathMatchAbsent, err
			}
			switch status {
			case pathMatchFound:
				return append([]string{ent.name}, tail...), pathMatchFound, nil
			case pathMatchAmbiguous:
				return nil, pathMatchAmbiguous, nil
			}
		}
	} else {
		// Step 2: Native filesystem parent (the directory the mounted volume
		// ALREADY natively opens via case-insensitive lookup, FAT32 8.3 alias,
		// or trailing-dot folding) MUST be resolved before considering
		// approximate whitespace-trimmed siblings.
		if nativeSt, lok := c.lstatRel(joinRel(cur, part)); lok {
			if nativeSt.Mode()&fs.ModeSymlink != 0 {
				return nil, pathMatchAmbiguous, nil
			}
			if nativeSt.IsDir() {
				nativeName, proven, err := c.resolveNativeEntry(ctx, cur, part, nativeSt, true, entries, byName)
				if err != nil {
					return nil, pathMatchAbsent, err
				}
				if !proven {
					nativeName = part
				}
				if wantIsNFC && !norm.NFC.IsNormalString(nativeName) {
					// Preserve #322 NFC contract: do not rewrite an NFC DB
					// component to an NFD on-disk spelling.
					tried[nativeName] = true
				} else {
					tried[nativeName] = true
					tail, status, err := c.resolveFrom(ctx, joinRel(cur, nativeName), parts[1:])
					if err != nil {
						return nil, pathMatchAbsent, err
					}
					switch status {
					case pathMatchFound:
						return append([]string{nativeName}, tail...), pathMatchFound, nil
					case pathMatchAmbiguous:
						return nil, pathMatchAmbiguous, nil
					}
				}
			}
		}
	}

	// Step 3: Exact NFC canonical sibling (#322) when the stored component is
	// non-NFC (before approximate siblings).
	if !wantIsNFC {
		wantNFC := norm.NFC.String(part)
		if ent, found := byName[wantNFC]; found && !tried[ent.name] {
			if ent.isSymlink {
				return nil, pathMatchAmbiguous, nil
			}
			if ent.isDir {
				tried[ent.name] = true
				tail, status, err := c.resolveFrom(ctx, joinRel(cur, ent.name), parts[1:])
				if err != nil {
					return nil, pathMatchAbsent, err
				}
				switch status {
				case pathMatchFound:
					return append([]string{ent.name}, tail...), pathMatchFound, nil
				case pathMatchAmbiguous:
					return nil, pathMatchAmbiguous, nil
				}
			}
		}
	}

	// Step 4: Approximate sibling directories. Collect all plausible sibling
	// directories in the matching tier (case-folded and whitespace/dot-trimmed
	// share one tier so whitespace trimming never beats a case match) and
	// preserve the row unchanged if two plausible directories reach different
	// recordings.
	candDirs, err := matchApproximateDirCandidates(ctx, part, entries, tried)
	if err != nil {
		return nil, pathMatchAbsent, err
	}
	if len(candDirs) == 0 {
		return nil, pathMatchAbsent, nil
	}

	var firstFound []string
	var firstStat os.FileInfo
	for _, ent := range candDirs {
		tail, status, rerr := c.resolveFrom(ctx, joinRel(cur, ent.name), parts[1:])
		if rerr != nil {
			return nil, pathMatchAbsent, rerr
		}
		switch status {
		case pathMatchAmbiguous:
			return nil, pathMatchAmbiguous, nil
		case pathMatchFound:
			fullParts := append([]string{ent.name}, tail...)
			if firstFound == nil {
				firstFound = fullParts
				if st, ok := c.lstatRel(joinRel(cur, strings.Join(fullParts, "/"))); ok {
					firstStat = st
				}
				continue
			}
			// Two plausible sibling directories both resolved a recording:
			// reject unless proven to be the exact same file on disk.
			secondStat, ok := c.lstatRel(joinRel(cur, strings.Join(fullParts, "/")))
			if !ok || firstStat == nil || !pathSameFile(firstStat, secondStat) {
				return nil, pathMatchAmbiguous, nil
			}
		}
	}
	if firstFound == nil {
		return nil, pathMatchAbsent, nil
	}
	return firstFound, pathMatchFound, nil
}

type ownerRowEntry struct {
	id        int64
	path      string
	litRel    string
	dirRel    string
	fullPath  string
	streaming string
	uri       string
}

type ownerScanProgress struct {
	trackID                int64
	targetRel              string
	scanLastID             int64
	hasEarlierCanonicalDup bool
	hasLocalBounds         bool
	localMinID             int64
	localMaxID             int64
	fileSize               int64
	fileMtime              int64
	dbGen                  string
}

func (p *ownerScanProgress) matches(trackID int64, targetRel string, st os.FileInfo, dbGen string) bool {
	if p == nil || p.trackID <= 0 || p.scanLastID <= 0 || p.dbGen == "" || dbGen == "" {
		return false
	}
	return p.trackID == trackID &&
		p.targetRel == targetRel &&
		p.fileSize == st.Size() &&
		p.fileMtime == st.ModTime().UnixNano() &&
		p.dbGen == dbGen
}

func ownerProgressChanged(prev, next *ownerScanProgress) bool {
	if next == nil || next.scanLastID <= 0 {
		return false
	}
	if prev == nil {
		return true
	}
	return next.trackID != prev.trackID ||
		next.targetRel != prev.targetRel ||
		next.scanLastID != prev.scanLastID ||
		next.hasEarlierCanonicalDup != prev.hasEarlierCanonicalDup ||
		next.hasLocalBounds != prev.hasLocalBounds ||
		next.localMinID != prev.localMinID ||
		next.localMaxID != prev.localMaxID ||
		next.fileSize != prev.fileSize ||
		next.fileMtime != prev.fileMtime ||
		next.dbGen != prev.dbGen
}

type pathOwnershipIndex struct {
	q              sqlQuerier
	mount          string
	cache          *mountDirCache
	bridgeManaged  map[int64]bool
	inTx           bool
	fullBuilt      bool
	allRows        []ownerRowEntry
	fuzzyFirst     map[string]int32
	fuzzyExtra     map[string][]int32
	byDir          map[string][]int32
	claimedByFile  map[fileIdentity]int64
	claimedByRel   map[string]int64
	conflictedFile map[fileIdentity]bool
	conflictedRel  map[string]bool
	// Whether the mount can hold links: a property of its file system, looked up once.
	// What a row's own path names there is not kept: checkLinkOwnerInAnyDir looks at
	// the live mount afresh for every candidate (#336 S18).
	linksKnown    bool
	linksPossible bool
}

// mountHoldsLinks reports whether the mounted file system can hold hard links or symlinks.
func (idx *pathOwnershipIndex) mountHoldsLinks() bool {
	if !idx.linksKnown {
		idx.linksPossible = mountSupportsLinksOrSymlinks(idx.mount)
		idx.linksKnown = true
	}
	return idx.linksPossible
}

// checkLinkOwnerInAnyDir checks whether a row in any directory owns the candidate's
// recording on a link-capable mount: its own path is a symlink to the candidate's file,
// or it names the very file (a hard link, whatever the link count says). Nothing is
// remembered from one candidate to the next: a path that was a regular file, or was
// not there, when an earlier candidate was checked can be a link to this candidate's
// recording by now. The price is one lstat per row (plus one target stat only when the
// row itself is a symlink) for every candidate on a mount that can hold links (#336 S18).
func (idx *pathOwnershipIndex) checkLinkOwnerInAnyDir(
	ctx context.Context,
	rowID int64,
	resolvedRel string,
	newPath string,
	candStat os.FileInfo,
	candID fileIdentity,
	other *ownerRowEntry,
) (bool, error) {
	if other.id == rowID || isStreamingTrack(other.streaming, other.uri) {
		return false, nil
	}
	if other.path == newPath || (other.litRel != "" && other.litRel == resolvedRel) {
		return true, nil
	}
	otherStat, isSym, otherExists := lstatFullMountPath(other.fullPath)
	if isSym {
		if other.litRel != "" {
			if symTarget, serr := os.Stat(filepath.Join(idx.mount, filepath.FromSlash(other.litRel))); serr == nil && symTarget.Mode().IsRegular() {
				if symTarget.Size() == candStat.Size() && pathSameFile(symTarget, candStat) {
					return true, nil
				}
			}
		}
		return false, nil
	}
	if otherExists && candID.ok {
		if oid := statIdentity(otherStat); oid.ok && oid == candID {
			return idx.sameFileOrNativeAlias(ctx, other.litRel, otherStat, resolvedRel, candStat)
		}
	}
	return false, nil
}

func newPathOwnershipIndex(q sqlQuerier, mount string, cache *mountDirCache, bridgeManaged map[int64]bool, inTx bool) *pathOwnershipIndex {
	return &pathOwnershipIndex{
		q:              q,
		mount:          mount,
		cache:          cache,
		bridgeManaged:  bridgeManaged,
		inTx:           inTx,
		claimedByFile:  make(map[fileIdentity]int64),
		claimedByRel:   make(map[string]int64),
		conflictedFile: make(map[fileIdentity]bool),
		conflictedRel:  make(map[string]bool),
	}
}

func isStreamingTrack(streaming, uri string) bool {
	if streaming != "" {
		return true
	}
	return hasFoldPrefix(strings.TrimSpace(uri), "streaming://")
}

func makeOwnerRowEntry(mount string, id int64, rawPath, streaming, uri string) ownerRowEntry {
	entry := ownerRowEntry{
		id:        id,
		path:      rawPath,
		streaming: streaming,
		uri:       uri,
	}
	if litRel, ok := cleanLiteralMountRel(rawPath); ok {
		entry.litRel = litRel
		entry.dirRel = path.Dir(litRel)
		if entry.dirRel == "." {
			entry.dirRel = ""
		}
	}
	if fullPath, ok := literalMountFullPath(mount, rawPath); ok {
		entry.fullPath = fullPath
	}
	return entry
}

func (idx *pathOwnershipIndex) addToFullIndex(
	allRows *[]ownerRowEntry,
	fuzzyFirst map[string]int32,
	fuzzyExtra map[string][]int32,
	byDir map[string][]int32,
	entry ownerRowEntry,
) {
	rowIdx := int32(len(*allRows))
	*allRows = append(*allRows, entry)

	addBucket := func(fk string) {
		if prev, exists := fuzzyFirst[fk]; !exists {
			fuzzyFirst[fk] = rowIdx
		} else {
			if extra, ok := fuzzyExtra[fk]; !ok {
				fuzzyExtra[fk] = []int32{prev, rowIdx}
			} else {
				fuzzyExtra[fk] = append(extra, rowIdx)
			}
		}
	}

	var litKey string
	if entry.litRel != "" {
		if fk := fuzzyMountRelKey(entry.litRel); fk != "" {
			litKey = fk
			addBucket(fk)
		}
		if !isStreamingTrack(entry.streaming, entry.uri) {
			byDir[entry.dirRel] = append(byDir[entry.dirRel], rowIdx)
		}
	}
	if strings.ContainsRune(entry.path, '\\') {
		if slashRel, ok := cleanSlashMountRel(entry.path); ok {
			if fk := fuzzyMountRelKey(slashRel); fk != "" && fk != litKey {
				addBucket(fk)
			}
		}
	}
}

func (idx *pathOwnershipIndex) sameOrAliasDir(
	ctx context.Context,
	otherDir string,
	candDir string,
	candDirStat os.FileInfo,
	dirMatchCache map[string]bool,
) (bool, error) {
	if otherDir == candDir {
		return true, nil
	}
	if matched, ok := dirMatchCache[otherDir]; ok {
		return matched, nil
	}
	fullOther := idx.mount
	if otherDir != "" {
		fullOther = filepath.Join(idx.mount, filepath.FromSlash(otherDir))
	}
	st, err := os.Stat(fullOther)
	if err != nil || !st.IsDir() {
		dirMatchCache[otherDir] = false
		return false, nil
	}
	if candDirStat != nil && pathSameFile(st, candDirStat) {
		dirMatchCache[otherDir] = true
		return true, nil
	}
	exact, err := idx.cache.isExactOnDiskPath(ctx, otherDir, true)
	if err != nil {
		return false, err
	}
	if exact {
		// Both otherDir and candDir are distinct verbatim directory paths and
		// pathSameFile returned false: proven distinct directories.
		dirMatchCache[otherDir] = false
		return false, nil
	}
	// otherDir is an existing native alias (e.g. case alias on FUSE exFAT or
	// FAT32 8.3 short directory name). Resolve canonically; if the driver
	// cannot prove distinctness, conservatively treat as matching.
	canonDir, proven, err := idx.cache.resolveNativeAliasPath(ctx, otherDir, true)
	if err != nil {
		return false, err
	}
	matched := !proven || canonDir == candDir
	dirMatchCache[otherDir] = matched
	return matched, nil
}

// sameFileOrNativeAlias checks whether an existing on-disk file at otherLitRel
// (with otherStat) refers to the same recording as resolvedRel (candStat),
// covering hard links, FAT32 8.3 short names, kernel case aliases, and FUSE
// drivers whose synthetic inodes do not unify case aliases. When otherLitRel
// is a native alias and the filesystem driver cannot prove it refers to a
// distinct verbatim entry, it conservatively reports conflict (true).
func (idx *pathOwnershipIndex) sameFileOrNativeAlias(
	ctx context.Context,
	otherLitRel string,
	otherStat os.FileInfo,
	resolvedRel string,
	candStat os.FileInfo,
) (bool, error) {
	if otherStat == nil || candStat == nil {
		return false, nil
	}
	if otherStat.Size() != candStat.Size() {
		return false, nil
	}
	if pathSameFile(otherStat, candStat) {
		return true, nil
	}
	if otherLitRel == "" {
		return false, nil
	}
	if otherLitRel == resolvedRel {
		return true, nil
	}
	exact, err := idx.cache.isExactOnDiskPath(ctx, otherLitRel, false)
	if err != nil {
		return false, err
	}
	if exact {
		// Verbatim distinct file on disk with pathSameFile == false.
		return false, nil
	}
	canonOther, proven, err := idx.cache.resolveNativeAliasPath(ctx, otherLitRel, false)
	if err != nil {
		return false, err
	}
	if !proven || canonOther == resolvedRel {
		return true, nil
	}
	return false, nil
}

func (idx *pathOwnershipIndex) checkOtherAgainstCandidate(
	ctx context.Context,
	row trackPathRow,
	resolvedRel string,
	newPath string,
	fk string,
	candStat os.FileInfo,
	candNlink uint64,
	candDir string,
	candDirStat os.FileInfo,
	other ownerRowEntry,
	dirMatchCache map[string]bool,
	hasEarlierCanonicalDup *bool,
) (conflict bool, err error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if other.id == row.id {
		return false, nil
	}
	if other.path == newPath {
		return true, nil
	}
	if other.litRel != "" && other.litRel == resolvedRel {
		return true, nil
	}
	if isStreamingTrack(other.streaming, other.uri) {
		return false, nil
	}

	fuzzyMatch := false
	if other.litRel != "" && fuzzyMountRelKey(other.litRel) == fk {
		fuzzyMatch = true
	} else if strings.ContainsRune(other.path, '\\') {
		if slashRel, ok := cleanSlashMountRel(other.path); ok && fuzzyMountRelKey(slashRel) == fk {
			fuzzyMatch = true
		}
	}

	// Which rows can name the candidate's file at all. This is one rule for every scan:
	// the fresh one, the indexed one, the forward scan behind a checkpoint and the
	// revalidated prefix (#336 S18). A row is looked at on the live mount when its
	// spelling is a variant of the candidate's, when the file has more than one hard
	// link (then any row can be one of them), when it lies in the candidate's directory
	// or an alias of it (8.3 names, case aliases, a directory reached through a link),
	// and, on a file system that can hold links, when the row's own path, in whatever
	// directory, is a symlink or names the very file of the candidate. A regular file
	// in another directory that is another file cannot be the candidate's.
	aliasCheck := fuzzyMatch || candNlink > 1
	if !aliasCheck && other.litRel != "" {
		sameDir, derr := idx.sameOrAliasDir(ctx, other.dirRel, candDir, candDirStat, dirMatchCache)
		if derr != nil {
			return false, derr
		}
		aliasCheck = sameDir
	}
	if !aliasCheck {
		if !idx.mountHoldsLinks() {
			return false, nil
		}
		return idx.checkLinkOwnerInAnyDir(ctx, row.id, resolvedRel, newPath, candStat, statIdentity(candStat), &other)
	}

	otherStat, isSym, otherExists := lstatFullMountPath(other.fullPath)
	if isSym && other.litRel != "" {
		if symTarget, serr := os.Stat(filepath.Join(idx.mount, filepath.FromSlash(other.litRel))); serr == nil && symTarget.Mode().IsRegular() {
			if symTarget.Size() == candStat.Size() && pathSameFile(symTarget, candStat) {
				return true, nil
			}
		}
	}
	if otherExists {
		same, serr := idx.sameFileOrNativeAlias(ctx, other.litRel, otherStat, resolvedRel, candStat)
		if serr != nil {
			return false, serr
		}
		if same {
			return true, nil
		}
		return false, nil
	}

	if fuzzyMatch && !idx.bridgeManaged[other.id] {
		otherRow, ferr := loadTrackPathMeta(ctx, idx.q, other.id, other.path)
		if ferr != nil {
			return false, ferr
		}
		otherRel, otherCandStat, otherOK, rerr := resolveRowCandidate(ctx, idx.mount, idx.cache, otherRow)
		if rerr != nil {
			return false, rerr
		}
		if otherOK && (otherRel == resolvedRel || pathSameFile(otherCandStat, candStat)) {
			// Preserve #322 canonical Unicode duplicate semantics when two
			// non-NFC rows encode the exact same NFC target path; reject ALL
			// competing claims whenever distinct spellings collapse onto the
			// same file (e.g. Mix?.mp3 vs Mix*.mp3).
			if norm.NFC.String(row.path) == newPath && norm.NFC.String(other.path) == newPath {
				if other.id < row.id {
					*hasEarlierCanonicalDup = true
				}
				return false, nil
			}
			return true, nil
		}
	}
	return false, nil
}

// canClaim verifies that resolvedRel (with candStat) is not already owned by
// another Track row (by raw path, canonical cleaned mount path, existing
// native filesystem alias such as FAT32 8.3 short name or exFAT/vfat case
// alias, or host hard link) and is not simultaneously claimed by another
// missing Track row with a distinct NFC spelling.
//
// When interrupted by ctx during a paged scan, it returns non-nil progress so
// the caller can persist the checkpoint and resume on the next mount. A paged
// scan that allows the claim returns its finished progress as well, for the
// caller whose commit is then cut off by the deadline.
func (idx *pathOwnershipIndex) canClaim(
	ctx context.Context,
	row trackPathRow,
	resolvedRel string,
	newPath string,
	candStat os.FileInfo,
	resume *ownerScanProgress,
) (allowed bool, progress *ownerScanProgress, err error) {
	if err := ctx.Err(); err != nil {
		return false, nil, err
	}
	candID := statIdentity(candStat)
	if idx.conflictedRel[resolvedRel] || (candID.ok && idx.conflictedFile[candID]) {
		return false, nil, nil
	}
	if owner, taken := idx.claimedByRel[resolvedRel]; taken && owner != row.id {
		return false, nil, nil
	}
	if candID.ok {
		if owner, taken := idx.claimedByFile[candID]; taken && owner != row.id {
			return false, nil, nil
		}
	}
	// Fast O(log N) exact unique-path check using Track's C_path UNIQUE index.
	var existingID int64
	if err := idx.q.QueryRowContext(ctx, `SELECT id FROM Track WHERE path=? AND id<>? LIMIT 1`, newPath, row.id).Scan(&existingID); err == nil {
		idx.markConflicted(resolvedRel, candID)
		return false, nil, nil
	} else if !errors.Is(err, sql.ErrNoRows) {
		return false, nil, err
	}

	fk := fuzzyMountRelKey(resolvedRel)
	candNlink := statNlink(candStat)
	candDir := path.Dir(resolvedRel)
	if candDir == "." {
		candDir = ""
	}
	var candDirStat os.FileInfo
	if candDir == "" {
		candDirStat, _ = os.Stat(idx.mount)
	} else {
		candDirStat, _ = os.Stat(filepath.Join(idx.mount, filepath.FromSlash(candDir)))
	}
	dirMatchCache := map[string]bool{candDir: true}
	hasEarlierCanonicalDup := false

	// Fast in-memory path once a complete scan has been indexed during this mount.
	if idx.fullBuilt {
		visited := make([]bool, len(idx.allRows))
		checkRowIdx := func(rowIdx int32) (bool, error) {
			if visited[rowIdx] {
				return false, nil
			}
			visited[rowIdx] = true
			return idx.checkOtherAgainstCandidate(
				ctx, row, resolvedRel, newPath, fk, candStat, candNlink, candDir, candDirStat,
				idx.allRows[rowIdx], dirMatchCache, &hasEarlierCanonicalDup,
			)
		}

		// 1. Check same fuzzy bucket (exact/cleaned/competing claims).
		if extra, ok := idx.fuzzyExtra[fk]; ok {
			for _, rowIdx := range extra {
				conflict, cerr := checkRowIdx(rowIdx)
				if cerr != nil {
					return false, nil, cerr
				}
				if conflict {
					idx.markConflicted(resolvedRel, candID)
					return false, nil, nil
				}
			}
		} else if first, ok := idx.fuzzyFirst[fk]; ok {
			conflict, cerr := checkRowIdx(first)
			if cerr != nil {
				return false, nil, cerr
			}
			if conflict {
				idx.markConflicted(resolvedRel, candID)
				return false, nil, nil
			}
		}

		// 2. Check existing native aliases and hard links.
		if candNlink > 1 {
			for i := range idx.allRows {
				conflict, cerr := checkRowIdx(int32(i))
				if cerr != nil {
					return false, nil, cerr
				}
				if conflict {
					idx.markConflicted(resolvedRel, candID)
					return false, nil, nil
				}
			}
		} else {
			for otherDir, indices := range idx.byDir {
				sameDir, derr := idx.sameOrAliasDir(ctx, otherDir, candDir, candDirStat, dirMatchCache)
				if derr != nil {
					return false, nil, derr
				}
				if !sameDir {
					continue
				}
				for _, rowIdx := range indices {
					conflict, cerr := checkRowIdx(rowIdx)
					if cerr != nil {
						return false, nil, cerr
					}
					if conflict {
						idx.markConflicted(resolvedRel, candID)
						return false, nil, nil
					}
				}
			}
			// 3. Rows in whatever directory whose own path is, now, a symlink or names
			// the very file: the same rule the paged scan applies row by row, and
			// like it with a fresh look at every unvisited row for this candidate.
			if idx.mountHoldsLinks() {
				for i := range idx.allRows {
					rowIdx := int32(i)
					if i&1023 == 0 {
						if cerr := ctx.Err(); cerr != nil {
							return false, nil, cerr
						}
					}
					if visited[rowIdx] {
						continue
					}
					conflict, cerr := idx.checkLinkOwnerInAnyDir(
						ctx, row.id, resolvedRel, newPath, candStat, candID, &idx.allRows[i],
					)
					if cerr != nil {
						return false, nil, cerr
					}
					if conflict {
						idx.markConflicted(resolvedRel, candID)
						return false, nil, nil
					}
				}
			}
		}

		if hasEarlierCanonicalDup {
			return false, nil, nil
		}
		idx.claimedByRel[resolvedRel] = row.id
		if candID.ok {
			idx.claimedByFile[candID] = row.id
		}
		return true, nil, nil
	}

	// Paged, resumable ownership discovery over Track in ascending primary-key
	// order. Two-stage SQL summary pages skip pure streaming pages in SQLite
	// without allocating Go strings, while persisting scan progress across
	// short-budget mounts so even 120k-row libraries make guaranteed progress.
	dbGen := ""
	if !idx.inTx {
		dbGen = readDBChangeGen(idx.mount)
	}
	var (
		afterID        int64
		resumedUpTo    int64
		hasLocalBounds = true
		localMinID     int64
		localMaxID     int64
	)
	if resume.matches(row.id, resolvedRel, candStat, dbGen) {
		// A checkpoint says only where the forward scan stopped. Nothing it learned
		// about the rows before that point is trusted on this mount: m.db can have
		// been replaced by another copy of the same library with the same change
		// counter, and the file system can have changed, without any of the
		// checkpoint's keys moving. So every local row from id 1 to the saved scan
		// end is compared again on the live database and the live mount before a
		// rewrite is allowed. The recorded local-row bounds stay in the cursor but
		// no longer narrow that range, and the recorded duplicate flag is not taken
		// over: this mount's own comparisons find an earlier duplicate again
		// (#336 S18).
		afterID = resume.scanLastID
		resumedUpTo = resume.scanLastID
		if resume.hasLocalBounds {
			localMinID = resume.localMinID
			localMaxID = resume.localMaxID
		} else {
			hasLocalBounds = false
		}
	}

	buildCache := afterID == 0
	var (
		allRows    []ownerRowEntry
		fuzzyFirst map[string]int32
		fuzzyExtra map[string][]int32
		byDir      map[string][]int32
	)
	if buildCache {
		allRows = make([]ownerRowEntry, 0, 256)
		fuzzyFirst = make(map[string]int32, 256)
		fuzzyExtra = make(map[string][]int32)
		byDir = make(map[string][]int32)
	}

	makeProg := func(scanLastID int64) *ownerScanProgress {
		if scanLastID <= 0 || dbGen == "" {
			return nil
		}
		return &ownerScanProgress{
			trackID:                row.id,
			targetRel:              resolvedRel,
			scanLastID:             scanLastID,
			hasEarlierCanonicalDup: hasEarlierCanonicalDup,
			hasLocalBounds:         hasLocalBounds,
			localMinID:             localMinID,
			localMaxID:             localMaxID,
			fileSize:               candStat.Size(),
			fileMtime:              candStat.ModTime().UnixNano(),
			dbGen:                  dbGen,
		}
	}

	// Step strictly by primary-key ranges using O(log N) MIN(id) seeks (zero
	// OFFSET walks or subquery materialization) so each page runs as one
	// direct B-tree range scan and persists scan progress across short mounts.
	const (
		ownerMinIDSQL  = `SELECT COALESCE(MIN(id), 0) FROM Track WHERE id > ?`
		ownerDetailSQL = `SELECT id, path, COALESCE(streamingSource, ''), COALESCE(uri, '') FROM Track WHERE id >= ? AND id <= ? AND ` + eligibleLocalTrackWhere + ` ORDER BY id`
	)

	var minIDStmt, detailStmt *sql.Stmt
	if prep, ok := idx.q.(sqlStmtQuerier); ok {
		var perr error
		if minIDStmt, perr = prep.PrepareContext(ctx, ownerMinIDSQL); perr != nil {
			return false, makeProg(afterID), perr
		}
		defer minIDStmt.Close()
		if detailStmt, perr = prep.PrepareContext(ctx, ownerDetailSQL); perr != nil {
			return false, makeProg(afterID), perr
		}
		defer detailStmt.Close()
	}

	nextMinID := func(after int64) (int64, error) {
		var next int64
		var err error
		if minIDStmt != nil {
			err = minIDStmt.QueryRowContext(ctx, after).Scan(&next)
		} else {
			err = idx.q.QueryRowContext(ctx, ownerMinIDSQL, after).Scan(&next)
		}
		return next, err
	}

	queryOwnerPage := func(first, last int64) ([]ownerRowEntry, error) {
		var rows *sql.Rows
		var qerr error
		if detailStmt != nil {
			rows, qerr = detailStmt.QueryContext(ctx, first, last)
		} else {
			rows, qerr = idx.q.QueryContext(ctx, ownerDetailSQL, first, last)
		}
		if qerr != nil {
			return nil, qerr
		}
		var pageEntries []ownerRowEntry
		var scanErr error
		for rows.Next() {
			var id int64
			var p, s, u string
			if err := rows.Scan(&id, &p, &s, &u); err != nil {
				scanErr = err
				break
			}
			pageEntries = append(pageEntries, makeOwnerRowEntry(idx.mount, id, p, s, u))
		}
		if scanErr == nil {
			scanErr = rows.Err()
		}
		_ = rows.Close()
		if scanErr != nil {
			return nil, scanErr
		}
		return pageEntries, nil
	}

	firstID, berr := nextMinID(afterID)
	if berr != nil {
		return false, makeProg(afterID), berr
	}
	for firstID > 0 {
		if err := ctx.Err(); err != nil {
			return false, makeProg(afterID), err
		}
		pageMaxID := int64(math.MaxInt64)
		if firstID <= math.MaxInt64-(ownerScanPageSize-1) {
			pageMaxID = firstID + ownerScanPageSize - 1
		}

		pageEntries, qerr := queryOwnerPage(firstID, pageMaxID)
		if qerr != nil {
			return false, makeProg(afterID), qerr
		}

		for _, entry := range pageEntries {
			conflict, cerr := idx.checkOtherAgainstCandidate(
				ctx, row, resolvedRel, newPath, fk, candStat, candNlink, candDir, candDirStat,
				entry, dirMatchCache, &hasEarlierCanonicalDup,
			)
			if cerr != nil {
				return false, makeProg(afterID), cerr
			}
			if conflict {
				idx.markConflicted(resolvedRel, candID)
				return false, nil, nil
			}
			if hasLocalBounds && entry.id != row.id {
				if localMinID == 0 || entry.id < localMinID {
					localMinID = entry.id
				}
				if entry.id > localMaxID {
					localMaxID = entry.id
				}
			}
			if buildCache {
				if len(allRows) >= ownerFullIndexMaxRows {
					buildCache = false
					allRows = nil
					fuzzyFirst = nil
					fuzzyExtra = nil
					byDir = nil
				} else {
					idx.addToFullIndex(&allRows, fuzzyFirst, fuzzyExtra, byDir, entry)
				}
			}
		}

		afterID = pageMaxID
		firstID, berr = nextMinID(afterID)
		if berr != nil {
			return false, makeProg(afterID), berr
		}
		if firstID == 0 {
			break
		}
		if ownershipScanPageHook != nil {
			ownershipScanPageHook()
		}
	}

	if hasEarlierCanonicalDup {
		return false, nil, nil
	}

	// Revalidate every earlier local row (id <= resumedUpTo) against the live
	// database and the live mount before authorizing a rewrite after a
	// cross-mount checkpoint resume. A filesystem change between mounts (such
	// as FAT32 8.3 alias reassignment, hard link, or symlink creation) can give
	// an earlier row live ownership of candStat without modifying m.db, file
	// size, or mtime, and a replacement m.db with the same change counter can
	// hold an owner at any id the forward scan skips. If ctx expires before
	// live revalidation finishes, defer the rewrite cleanly.
	if resumedUpTo > 0 {
		revalidateMaxID := resumedUpTo
		revalAfter := int64(0)
		revalFirstID, rberr := nextMinID(revalAfter)
		if rberr != nil {
			return false, makeProg(afterID), rberr
		}
		for revalFirstID > 0 && revalFirstID <= revalidateMaxID {
			if err := ctx.Err(); err != nil {
				return false, makeProg(afterID), err
			}
			pageMaxID := revalidateMaxID
			if revalFirstID <= math.MaxInt64-(ownerScanPageSize-1) && revalFirstID+ownerScanPageSize-1 < pageMaxID {
				pageMaxID = revalFirstID + ownerScanPageSize - 1
			}
			pageEntries, qerr := queryOwnerPage(revalFirstID, pageMaxID)
			if qerr != nil {
				return false, makeProg(afterID), qerr
			}
			for _, entry := range pageEntries {
				conflict, cerr := idx.checkOtherAgainstCandidate(
					ctx, row, resolvedRel, newPath, fk, candStat, candNlink, candDir, candDirStat,
					entry, dirMatchCache, &hasEarlierCanonicalDup,
				)
				if cerr != nil {
					return false, makeProg(afterID), cerr
				}
				if conflict {
					idx.markConflicted(resolvedRel, candID)
					return false, nil, nil
				}
			}
			revalAfter = pageMaxID
			if revalAfter >= revalidateMaxID {
				break
			}
			revalFirstID, rberr = nextMinID(revalAfter)
			if rberr != nil {
				return false, makeProg(afterID), rberr
			}
			if revalFirstID == 0 || revalFirstID > revalidateMaxID {
				break
			}
			if ownershipRevalidatePageHook != nil {
				ownershipRevalidatePageHook()
			}
		}
		if err := ctx.Err(); err != nil {
			return false, makeProg(afterID), err
		}
		if hasEarlierCanonicalDup {
			return false, nil, nil
		}
	}

	if buildCache {
		idx.allRows = allRows
		idx.fuzzyFirst = fuzzyFirst
		idx.fuzzyExtra = fuzzyExtra
		idx.byDir = byDir
		idx.fullBuilt = true
	}

	idx.claimedByRel[resolvedRel] = row.id
	if candID.ok {
		idx.claimedByFile[candID] = row.id
	}
	// The finished scan is handed back too: a caller whose commit then does not happen
	// saves it, as it saves the progress of an interrupted scan.
	return true, makeProg(afterID), nil
}

func (idx *pathOwnershipIndex) markConflicted(resolvedRel string, candID fileIdentity) {
	idx.conflictedRel[resolvedRel] = true
	if candID.ok {
		idx.conflictedFile[candID] = true
	}
}

type pendingTrackPathUpdate struct {
	row     trackPathRow
	newPath string
	newName string
}

func commitTrackPathBatchTx(ctx context.Context, tx *sql.Tx, batch []pendingTrackPathUpdate, r *Report) (committed int, lastUncommittedID int64, err error) {
	if len(batch) == 0 {
		return 0, 0, nil
	}
	if ctx.Err() != nil {
		return 0, batch[0].row.id, nil
	}
	batchFixed := 0
	for i, upd := range batch {
		if ctx.Err() != nil {
			lastUncommittedID = upd.row.id
			break
		}
		if upd.row.filename == upd.newName {
			_, err = tx.Exec(`UPDATE Track SET path=? WHERE id=? AND path=?`, upd.newPath, upd.row.id, upd.row.path)
		} else {
			var lastEditType string
			var lastEditTime any
			if err = tx.QueryRow(
				`SELECT typeof(lastEditTime), CASE typeof(lastEditTime) WHEN 'text' THEN CAST(lastEditTime AS BLOB) ELSE lastEditTime END FROM Track WHERE id=? AND path=?`,
				upd.row.id, upd.row.path,
			).Scan(&lastEditType, &lastEditTime); err == nil {
				if b, ok := lastEditTime.([]byte); ok && lastEditType == "text" {
					lastEditTime = string(b)
				} else if b, ok := lastEditTime.([]byte); ok && lastEditType == "blob" && b == nil {
					lastEditTime = []byte{}
				}
				if _, err = tx.Exec(`UPDATE Track SET path=?, filename=? WHERE id=? AND path=?`, upd.newPath, upd.newName, upd.row.id, upd.row.path); err == nil {
					_, err = tx.Exec(`UPDATE Track SET lastEditTime=? WHERE id=?`, lastEditTime, upd.row.id)
				}
			}
		}
		if err != nil {
			if strings.Contains(err.Error(), "UNIQUE constraint failed") {
				err = nil
				continue
			}
			return 0, batch[i].row.id, err
		}
		batchFixed++
	}
	r.PathsNormalized += batchFixed
	if batchFixed > 0 && normalizeTrackPathBatch != nil {
		normalizeTrackPathBatch()
	}
	return batchFixed, lastUncommittedID, nil
}

func commitTrackPathBatch(ctx context.Context, db *sql.DB, outerTx *sql.Tx, batch []pendingTrackPathUpdate, r *Report) (committed int, lastUncommittedID int64, err error) {
	if len(batch) == 0 {
		return 0, 0, nil
	}
	if outerTx != nil {
		return commitTrackPathBatchTx(ctx, outerTx, batch, r)
	}
	if ctx.Err() != nil {
		return 0, batch[0].row.id, nil
	}
	tx, err := db.Begin()
	if err != nil {
		return 0, batch[0].row.id, err
	}
	batchFixed := 0
	for i, upd := range batch {
		if ctx.Err() != nil {
			lastUncommittedID = upd.row.id
			break
		}
		if upd.row.filename == upd.newName {
			_, err = tx.Exec(`UPDATE Track SET path=? WHERE id=? AND path=?`, upd.newPath, upd.row.id, upd.row.path)
		} else {
			var lastEditType string
			var lastEditTime any
			if err = tx.QueryRow(
				`SELECT typeof(lastEditTime), CASE typeof(lastEditTime) WHEN 'text' THEN CAST(lastEditTime AS BLOB) ELSE lastEditTime END FROM Track WHERE id=? AND path=?`,
				upd.row.id, upd.row.path,
			).Scan(&lastEditType, &lastEditTime); err == nil {
				if b, ok := lastEditTime.([]byte); ok && lastEditType == "text" {
					lastEditTime = string(b)
				} else if b, ok := lastEditTime.([]byte); ok && lastEditType == "blob" && b == nil {
					lastEditTime = []byte{}
				}
				if _, err = tx.Exec(`UPDATE Track SET path=?, filename=? WHERE id=? AND path=?`, upd.newPath, upd.newName, upd.row.id, upd.row.path); err == nil {
					_, err = tx.Exec(`UPDATE Track SET lastEditTime=? WHERE id=?`, lastEditTime, upd.row.id)
				}
			}
		}
		if err != nil {
			if strings.Contains(err.Error(), "UNIQUE constraint failed") {
				err = nil
				continue
			}
			_ = tx.Rollback()
			return 0, batch[i].row.id, err
		}
		batchFixed++
	}
	if batchFixed == 0 {
		_ = tx.Rollback()
		return 0, lastUncommittedID, nil
	}
	if err := tx.Commit(); err != nil {
		return 0, batch[0].row.id, err
	}
	r.PathsNormalized += batchFixed
	if normalizeTrackPathBatch != nil {
		normalizeTrackPathBatch()
	}
	return batchFixed, lastUncommittedID, nil
}

func normalizeTrackPaths(ctx context.Context, db *sql.DB, mount string, r *Report) (int, error) {
	libUUID := queryLibraryUUID(ctx, db)
	rem, _, err := normalizeTrackPathsCore(ctx, db, nil, mount, libUUID, r)
	return rem, err
}

func normalizeTrackPathsMount(ctx context.Context, db *sql.DB, mount, libUUID string, r *Report) (remaining int, stoppedEarly bool, err error) {
	if libUUID == "" {
		libUUID = queryLibraryUUID(ctx, db)
	}
	return normalizeTrackPathsCore(ctx, db, nil, mount, libUUID, r)
}

func normalizeTrackPathsTx(ctx context.Context, tx *sql.Tx, mount, libUUID string, r *Report) (remaining int, err error) {
	if libUUID == "" {
		libUUID = queryLibraryUUID(ctx, tx)
	}
	rem, _, err := normalizeTrackPathsCore(ctx, tx, tx, mount, libUUID, r)
	return rem, err
}

func normalizeTrackPathsCore(
	ctx context.Context,
	q sqlQuerier,
	outerTx *sql.Tx,
	mount string,
	libUUID string,
	r *Report,
) (remaining int, stoppedEarly bool, err error) {
	start := time.Now()
	db, _ := q.(*sql.DB)
	var cursor pathProbeCursor
	if outerTx == nil {
		cursor = readCleanProbeCursor(mount, libUUID)
	}
	if ctx.Err() != nil {
		if outerTx != nil {
			return -1, true, ctx.Err()
		}
		rem, _ := countRemainingLocalTracksRange(ctx, q, cursor.lastID, 0)
		return rem, true, nil
	}

	bridgeManaged, err := bridgeManagedTracksContext(ctx, mount)
	if err != nil {
		if isContextStop(ctx, err) {
			if outerTx != nil {
				return -1, true, err
			}
			rem, _ := countRemainingLocalTracksRange(ctx, q, cursor.lastID, 0)
			return rem, true, nil
		}
		// Unreadable bridge state: conservatively leave all tracks untouched.
		return 0, false, nil
	}

	probeCtx := ctx
	var cancelProbe context.CancelFunc
	dl, hasDeadline := ctx.Deadline()
	if hasDeadline && outerTx == nil {
		left := time.Until(dl)
		if left <= 5*time.Millisecond {
			rem, _ := countRemainingLocalTracksRange(ctx, q, cursor.lastID, 0)
			return rem, true, nil
		}
		// Reserve a small tail margin before the outer deadline so the
		// remaining-count query and cursor save finish inside the caller budget.
		margin := min(25*time.Millisecond, left/4)
		budget := left - margin
		if budget <= 0 {
			rem, _ := countRemainingLocalTracksRange(ctx, q, cursor.lastID, 0)
			return rem, true, nil
		}
		probeCtx, cancelProbe = context.WithTimeout(ctx, budget)
		defer cancelProbe()
	}

	cache := newMountDirCache(mount)
	var ownerIdx *pathOwnershipIndex
	ensureOwnerIdx := func() *pathOwnershipIndex {
		if ownerIdx == nil {
			ownerIdx = newPathOwnershipIndex(q, mount, cache, bridgeManaged, outerTx != nil)
		}
		return ownerIdx
	}

	fixedBefore := r.PathsNormalized
	rem, lastSafeID, nextOwner, completed, err := runTrackPathSweep(
		ctx, probeCtx, q, db, outerTx, mount, cache, bridgeManaged, ensureOwnerIdx,
		cursor.lastID, 0, cursor.owner, hasDeadline && outerTx == nil, start, r,
	)
	if err != nil {
		return rem, true, err
	}
	if completed {
		if outerTx == nil && !hasDeadline && cursor.lastID > 0 && ctx.Err() == nil {
			// An unlimited pass verifies the earlier prefix once the resumed
			// tail completes, ensuring full-library coverage.
			prefixRem, _, _, prefixCompleted, perr := runTrackPathSweep(
				ctx, probeCtx, q, db, nil, mount, cache, bridgeManaged, ensureOwnerIdx,
				0, cursor.lastID, nil, false, start, r,
			)
			if perr != nil {
				return prefixRem, true, perr
			}
			if !prefixCompleted || prefixRem != 0 {
				return prefixRem, true, nil
			}
		}
		if outerTx == nil {
			removeCleanProbeCursor(mount)
		}
		slow := outerTx == nil && r.PathsNormalized != fixedBefore && time.Since(start) >= time.Second
		return 0, slow, nil
	}
	if outerTx == nil {
		saveCursor := lastSafeID > cursor.lastID || ownerProgressChanged(cursor.owner, nextOwner)
		if !saveCursor && cursor.owner != nil && nextOwner == nil {
			if lastSafeID > 0 {
				saveCursor = true
			} else {
				removeCleanProbeCursor(mount)
			}
		}
		if saveCursor {
			writeCleanProbeCursor(mount, libUUID, pathProbeCursor{
				lastID: lastSafeID,
				owner:  nextOwner,
			})
		}
	}
	return rem, true, nil
}

func runTrackPathSweep(
	outerCtx context.Context,
	probeCtx context.Context,
	q sqlQuerier,
	db *sql.DB,
	outerTx *sql.Tx,
	mount string,
	cache *mountDirCache,
	bridgeManaged map[int64]bool,
	ensureOwnerIdx func() *pathOwnershipIndex,
	afterID int64,
	maxID int64,
	resumeOwner *ownerScanProgress,
	enforceIdleCap bool,
	start time.Time,
	r *Report,
) (remaining int, lastSafeID int64, ownerProg *ownerScanProgress, completed bool, err error) {
	lastQueryID := afterID
	prevPageMaxID := afterID
	lastSafeID = afterID
	var activeCheckDur time.Duration
	lastRepairSweepElapsed := time.Duration(0)
	sweptRepairs := 0
	batch := make([]pendingTrackPathUpdate, 0, 64)

	cleanSweepElapsed := func(now time.Time) time.Duration {
		d := now.Sub(start) - activeCheckDur
		if d < 0 {
			return 0
		}
		return d
	}

	idleCapExceeded := func() bool {
		if !enforceIdleCap {
			return false
		}
		now := time.Now()
		cleanElapsed := cleanSweepElapsed(now)
		if sweptRepairs == 0 && r.PathsNormalized == 0 {
			return cleanElapsed >= cleanPathProbeCap
		}
		// Keep a fast-repair mount well under db.go's 1 s base-heal deferral
		// threshold when only clean rows remain after a small batch of fixes,
		// while excluding only active candidate ownership/link-walk checks (not
		// missing rows that have no on-disk candidate) from cleanPathProbeCap
		// (#336 S18).
		return cleanElapsed-lastRepairSweepElapsed >= cleanPathProbeCap && now.Sub(start) >= 750*time.Millisecond
	}

	flushOnSubBudget := func() (int64, error) {
		if len(batch) == 0 {
			return lastSafeID, nil
		}
		if outerCtx.Err() != nil {
			// Outer context expired: do not write after deadline; keep cursor
			// before the first uncommitted row.
			return lastSafeID, nil
		}
		lastIDInBatch := batch[len(batch)-1].row.id
		committed, uncommID, ferr := commitTrackPathBatch(outerCtx, db, outerTx, batch, r)
		batch = batch[:0]
		if committed > 0 {
			lastRepairSweepElapsed = cleanSweepElapsed(time.Now())
		}
		if ferr != nil {
			return lastSafeID, ferr
		}
		if uncommID > 0 {
			return uncommID - 1, nil
		}
		return lastIDInBatch, nil
	}

	countFallback := func(safe int64) int {
		rem, _ := countRemainingLocalTracksRange(outerCtx, q, safe, maxID)
		return rem
	}

	// Fast-resume directly to a pending ownership-scan track without re-paying
	// a full page scan before resuming its ownership cursor.
	if resumeOwner != nil && resumeOwner.trackID > lastQueryID && (maxID == 0 || resumeOwner.trackID <= maxID) {
		var sr scanTrackRow
		err := q.QueryRowContext(probeCtx,
			`SELECT id, path FROM Track WHERE id = ? AND `+eligibleLocalTrackWhere,
			resumeOwner.trackID,
		).Scan(&sr.id, &sr.path)
		if err == nil && !bridgeManaged[sr.id] {
			if _, isSym, exists := literalRegularOrSymlink(mount, sr.path); !exists && !isSym {
				checkStart := time.Now()
				row, ferr := loadTrackPathMeta(probeCtx, q, sr.id, sr.path)
				if ferr != nil {
					if outerTx == nil && isContextStop(probeCtx, ferr) {
						return countFallback(lastSafeID), lastSafeID, resumeOwner, false, nil
					}
					return -1, lastSafeID, nil, false, ferr
				}
				resolvedRel, candStat, ok, ferr := resolveRowCandidate(probeCtx, mount, cache, row)
				if ferr != nil {
					if outerTx == nil && isContextStop(probeCtx, ferr) {
						return countFallback(lastSafeID), lastSafeID, resumeOwner, false, nil
					}
					return -1, lastSafeID, nil, false, ferr
				}
				if ok {
					newPath := mountRelToTrackPath(resolvedRel)
					ownerIdx := ensureOwnerIdx()
					allowed, prog, ferr := ownerIdx.canClaim(probeCtx, row, resolvedRel, newPath, candStat, resumeOwner)
					activeCheckDur += time.Since(checkStart)
					if ferr != nil {
						if outerTx == nil && isContextStop(probeCtx, ferr) {
							if prog == nil {
								prog = resumeOwner
							}
							return countFallback(lastSafeID), lastSafeID, prog, false, nil
						}
						return -1, lastSafeID, nil, false, ferr
					}
					resumedFrom := resumeOwner
					resumeOwner = nil
					if allowed {
						if ownershipBeforeResumeCommitHook != nil {
							ownershipBeforeResumeCommitHook()
						}
						batch = append(batch, pendingTrackPathUpdate{
							row:     row,
							newPath: newPath,
							newName: path.Base(newPath),
						})
						sweptRepairs++
						lastRepairSweepElapsed = cleanSweepElapsed(time.Now())
						committed, uncommID, cerr := commitTrackPathBatch(outerCtx, db, outerTx, batch, r)
						batch = batch[:0]
						if committed > 0 {
							lastRepairSweepElapsed = cleanSweepElapsed(time.Now())
						}
						if cerr != nil {
							return countFallback(lastSafeID), lastSafeID, nil, false, cerr
						}
						if uncommID > 0 {
							// The deadline passed between the ownership check and the
							// commit, so the row is not rewritten. Its checkpoint must
							// not be lost with it: the finished scan is saved (or, without
							// one, the checkpoint this mount resumed from) and the cursor
							// does not advance. The next mount resumes there and
							// revalidates ownership on the live mount again before it
							// rewrites anything (#336 S18).
							if prog == nil {
								prog = resumedFrom
							}
							return countFallback(lastSafeID), lastSafeID, prog, false, nil
						}
					}
					lastSafeID = sr.id
					lastQueryID = sr.id
				} else {
					resumeOwner = nil
				}
			} else {
				resumeOwner = nil
			}
		} else if err != nil && !errors.Is(err, sql.ErrNoRows) {
			if outerTx == nil && isContextStop(probeCtx, err) {
				return countFallback(lastSafeID), lastSafeID, resumeOwner, false, nil
			}
			return -1, lastSafeID, nil, false, err
		} else {
			resumeOwner = nil
		}
	}

	var sweepMinSQL string
	if maxID > 0 {
		sweepMinSQL = `SELECT COALESCE(MIN(id), 0) FROM Track WHERE id > ? AND id <= ?`
	} else {
		sweepMinSQL = `SELECT COALESCE(MIN(id), 0) FROM Track WHERE id > ?`
	}
	const sweepDetailSQL = `SELECT id, path FROM Track WHERE id >= ? AND id <= ? AND ` + eligibleLocalTrackWhere + ` ORDER BY id`

	var sweepMinStmt, sweepDetailStmt *sql.Stmt
	if prep, ok := q.(sqlStmtQuerier); ok {
		var perr error
		if sweepMinStmt, perr = prep.PrepareContext(probeCtx, sweepMinSQL); perr != nil {
			if outerTx == nil && isContextStop(probeCtx, perr) {
				safe, ferr := flushOnSubBudget()
				return countFallback(safe), safe, nil, false, ferr
			}
			return -1, lastSafeID, nil, false, perr
		}
		defer sweepMinStmt.Close()
		if sweepDetailStmt, perr = prep.PrepareContext(probeCtx, sweepDetailSQL); perr != nil {
			if outerTx == nil && isContextStop(probeCtx, perr) {
				safe, ferr := flushOnSubBudget()
				return countFallback(safe), safe, nil, false, ferr
			}
			return -1, lastSafeID, nil, false, perr
		}
		defer sweepDetailStmt.Close()
	}

	nextSweepMinID := func(after int64) (int64, error) {
		var next int64
		var err error
		if sweepMinStmt != nil {
			if maxID > 0 {
				err = sweepMinStmt.QueryRowContext(probeCtx, after, maxID).Scan(&next)
			} else {
				err = sweepMinStmt.QueryRowContext(probeCtx, after).Scan(&next)
			}
		} else if maxID > 0 {
			err = q.QueryRowContext(probeCtx, sweepMinSQL, after, maxID).Scan(&next)
		} else {
			err = q.QueryRowContext(probeCtx, sweepMinSQL, after).Scan(&next)
		}
		return next, err
	}

	for {
		if probeCtx.Err() != nil || idleCapExceeded() {
			safe, ferr := flushOnSubBudget()
			if outerTx != nil && ferr == nil {
				ferr = outerCtx.Err()
			}
			return countFallback(safe), safe, nil, false, ferr
		}

		// Step by primary-key range bounds via O(log N) MIN(id) seeks (zero
		// OFFSET walks or subquery materialization).
		firstID, berr := nextSweepMinID(lastQueryID)
		if berr != nil {
			if outerTx == nil && isContextStop(probeCtx, berr) {
				safe, ferr := flushOnSubBudget()
				return countFallback(safe), safe, nil, false, ferr
			}
			return -1, lastSafeID, nil, false, berr
		}
		if firstID == 0 {
			break
		}
		pageMaxID := int64(math.MaxInt64)
		if firstID <= math.MaxInt64-(pathScanPageSize-1) {
			pageMaxID = firstID + pathScanPageSize - 1
		}
		if maxID > 0 && pageMaxID > maxID {
			pageMaxID = maxID
		}

		prevPageMaxID = lastQueryID
		lastQueryID = pageMaxID

		var rows *sql.Rows
		var qerr error
		if sweepDetailStmt != nil {
			rows, qerr = sweepDetailStmt.QueryContext(probeCtx, firstID, pageMaxID)
		} else {
			rows, qerr = q.QueryContext(probeCtx, sweepDetailSQL, firstID, pageMaxID)
		}
		if qerr != nil {
			if outerTx == nil && isContextStop(probeCtx, qerr) {
				safe, ferr := flushOnSubBudget()
				return countFallback(safe), safe, nil, false, ferr
			}
			return -1, lastSafeID, nil, false, qerr
		}

		var chunk []scanTrackRow
		for rows.Next() {
			var sr scanTrackRow
			if err := rows.Scan(&sr.id, &sr.path); err != nil {
				rows.Close()
				return -1, lastSafeID, nil, false, err
			}
			chunk = append(chunk, sr)
		}
		rerr := rows.Err()
		rows.Close()
		if rerr != nil {
			if outerTx == nil && isContextStop(probeCtx, rerr) {
				safe, ferr := flushOnSubBudget()
				return countFallback(safe), safe, nil, false, ferr
			}
			return -1, lastSafeID, nil, false, rerr
		}
		if len(chunk) == 0 {
			if len(batch) == 0 {
				lastSafeID = pageMaxID
			}
			continue
		}
		eof := false
		if nextID, nerr := nextSweepMinID(pageMaxID); nerr == nil && nextID == 0 {
			eof = true
		}

		for i, sr := range chunk {
			if probeCtx.Err() != nil || (i&63 == 0 && idleCapExceeded()) {
				safe, ferr := flushOnSubBudget()
				if outerTx != nil && ferr == nil {
					ferr = outerCtx.Err()
				}
				return remainingInChunkOrDB(outerCtx, q, chunk, i, eof && safe >= prevPageMaxID, safe, maxID), safe, nil, false, ferr
			}
			if bridgeManaged[sr.id] {
				if len(batch) == 0 {
					lastSafeID = sr.id
				}
				continue
			}

			// Fast path for every already-playable literal regular file (zero
			// ReadDir calls, zero SQLite writes, preserves literal backslashes
			// and healthy suspect-punctuation names like curly quotes).
			if _, isSym, exists := literalRegularOrSymlink(mount, sr.path); exists || isSym {
				if len(batch) == 0 {
					lastSafeID = sr.id
				}
				continue
			}

			checkStart := time.Now()
			row, ferr := loadTrackPathMeta(probeCtx, q, sr.id, sr.path)
			if ferr != nil {
				if outerTx == nil && isContextStop(probeCtx, ferr) {
					safe, cerr := flushOnSubBudget()
					return remainingInChunkOrDB(outerCtx, q, chunk, i, eof && safe >= prevPageMaxID, safe, maxID), safe, nil, false, cerr
				}
				return -1, lastSafeID, nil, false, ferr
			}
			resolvedRel, candStat, ok, ferr := resolveRowCandidate(probeCtx, mount, cache, row)
			if ferr != nil {
				if outerTx == nil && isContextStop(probeCtx, ferr) {
					safe, cerr := flushOnSubBudget()
					return remainingInChunkOrDB(outerCtx, q, chunk, i, eof && safe >= prevPageMaxID, safe, maxID), safe, nil, false, cerr
				}
				return -1, lastSafeID, nil, false, ferr
			}
			if !ok {
				if len(batch) == 0 {
					lastSafeID = sr.id
				}
				continue
			}
			newPath := mountRelToTrackPath(resolvedRel)
			ownerIdx := ensureOwnerIdx()
			var candResume *ownerScanProgress
			if resumeOwner != nil && resumeOwner.trackID == row.id {
				candResume = resumeOwner
				resumeOwner = nil
			}
			allowed, prog, ferr := ownerIdx.canClaim(probeCtx, row, resolvedRel, newPath, candStat, candResume)
			activeCheckDur += time.Since(checkStart)
			if ferr != nil {
				if outerTx == nil && isContextStop(probeCtx, ferr) {
					safe, cerr := flushOnSubBudget()
					if safe > lastSafeID {
						// Flushing an earlier batch updated m.db, so any
						// dbGen captured before flush is no longer current.
						prog = nil
					} else if prog == nil {
						prog = candResume
					}
					return remainingInChunkOrDB(outerCtx, q, chunk, i, eof && safe >= prevPageMaxID, safe, maxID), safe, prog, false, cerr
				}
				return -1, lastSafeID, nil, false, ferr
			}
			if !allowed {
				if len(batch) == 0 {
					lastSafeID = sr.id
				}
				continue
			}

			batch = append(batch, pendingTrackPathUpdate{
				row:     row,
				newPath: newPath,
				newName: path.Base(newPath),
			})
			sweptRepairs++
			lastRepairSweepElapsed = cleanSweepElapsed(time.Now())
			if len(batch) == 64 || candResume != nil {
				committed, uncommID, ferr := commitTrackPathBatch(outerCtx, db, outerTx, batch, r)
				batch = batch[:0]
				if committed > 0 {
					lastRepairSweepElapsed = cleanSweepElapsed(time.Now())
				}
				if ferr != nil {
					return remainingInChunkOrDB(outerCtx, q, chunk, i+1, eof && lastSafeID >= prevPageMaxID, lastSafeID, maxID), lastSafeID, nil, false, ferr
				}
				if uncommID > 0 {
					lastSafeID = uncommID - 1
					if outerTx != nil {
						return countFallback(lastSafeID), lastSafeID, nil, false, outerCtx.Err()
					}
					return countFallback(lastSafeID), lastSafeID, nil, false, nil
				}
				lastSafeID = sr.id
				if probeCtx.Err() != nil {
					if outerTx != nil {
						return remainingInChunkOrDB(outerCtx, q, chunk, i+1, eof && lastSafeID >= prevPageMaxID, lastSafeID, maxID), lastSafeID, nil, false, outerCtx.Err()
					}
					return remainingInChunkOrDB(outerCtx, q, chunk, i+1, eof && lastSafeID >= prevPageMaxID, lastSafeID, maxID), lastSafeID, nil, false, nil
				}
			}
		}

		if len(batch) == 0 && pageMaxID > lastSafeID {
			lastSafeID = pageMaxID
		}
		if eof {
			break
		}
	}

	if len(batch) > 0 {
		safe, ferr := flushOnSubBudget()
		if ferr != nil {
			return countFallback(safe), safe, nil, false, ferr
		}
		if outerCtx.Err() != nil {
			if outerTx != nil {
				return countFallback(safe), safe, nil, false, outerCtx.Err()
			}
			return countFallback(safe), safe, nil, false, nil
		}
		lastSafeID = safe
	}
	if probeCtx.Err() != nil {
		if outerTx != nil {
			return countFallback(lastSafeID), lastSafeID, nil, false, outerCtx.Err()
		}
		return countFallback(lastSafeID), lastSafeID, nil, false, nil
	}
	return 0, lastSafeID, nil, true, nil
}

func loadTrackPathMeta(ctx context.Context, q sqlQuerier, id int64, p string) (trackPathRow, error) {
	row := trackPathRow{id: id, path: p}
	err := q.QueryRowContext(ctx, `SELECT COALESCE(filename, ''), COALESCE(fileBytes, 0) FROM Track WHERE id=?`, id).Scan(&row.filename, &row.fileBytes)
	return row, err
}

func remainingInChunkOrDB(
	outerCtx context.Context,
	q sqlQuerier,
	chunk []scanTrackRow,
	nextIdx int,
	eof bool,
	lastSafeID int64,
	maxID int64,
) int {
	if eof {
		n := 0
		for _, row := range chunk {
			if row.id > lastSafeID {
				n++
			}
		}
		if n > 0 || nextIdx >= len(chunk) {
			return n
		}
	}
	rem, _ := countRemainingLocalTracksRange(outerCtx, q, lastSafeID, maxID)
	return rem
}

// countRemainingLocalTracksRange counts the exact eligible local non-streaming
// non-empty-path tracks after afterID (up to maxID when > 0). On query error
// it returns (-1, false) so callers distinguish an unknown count from a
// measured count. When outerCtx carries a deadline, the query timeout stays
// bounded by the remaining caller budget so short mounts do not overrun.
func countRemainingLocalTracksRange(outerCtx context.Context, q sqlQuerier, afterID, maxID int64) (int, bool) {
	budget := 2 * time.Second
	if outerCtx != nil {
		if dl, hasDL := outerCtx.Deadline(); hasDL {
			rem := time.Until(dl)
			if rem < 20*time.Millisecond {
				rem = 20 * time.Millisecond
			}
			if rem > 200*time.Millisecond {
				rem = 200 * time.Millisecond
			}
			budget = rem
		}
	}
	qctx, cancel := context.WithTimeout(context.Background(), budget)
	defer cancel()
	var total int
	var err error
	if maxID > 0 {
		err = q.QueryRowContext(qctx,
			`SELECT count(*) FROM Track WHERE id > ? AND id <= ? AND `+eligibleLocalTrackWhere,
			afterID, maxID,
		).Scan(&total)
	} else {
		err = q.QueryRowContext(qctx,
			`SELECT count(*) FROM Track WHERE id > ? AND `+eligibleLocalTrackWhere,
			afterID,
		).Scan(&total)
	}
	if err != nil {
		return -1, false
	}
	return total, true
}

func queryLibraryUUID(ctx context.Context, q sqlQuerier) string {
	qctx := ctx
	var cancel context.CancelFunc
	if qctx == nil || qctx.Err() != nil {
		qctx, cancel = context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
	}
	var u string
	if err := q.QueryRowContext(qctx, `SELECT COALESCE(uuid, '') FROM Information LIMIT 1`).Scan(&u); err != nil {
		return ""
	}
	return strings.TrimSpace(u)
}

// readDBChangeGen reads SQLite's 4-byte file change counter (bytes 24..27 of
// m.db) plus WAL size/mtime when m.db-wal exists, so an ownership-scan
// checkpoint automatically invalidates if m.db changes between mounts.
func readDBChangeGen(mount string) string {
	dbPath := filepath.Join(mount, "Engine Library", "Database2", "m.db")
	f, err := os.Open(dbPath)
	if err != nil {
		return ""
	}
	var hdr [32]byte
	_, rerr := io.ReadFull(f, hdr[:])
	_ = f.Close()
	if rerr != nil {
		return ""
	}
	gen := fmt.Sprintf("%08x", binary.BigEndian.Uint32(hdr[24:28]))
	if wst, err := os.Lstat(dbPath + "-wal"); err == nil && wst.Mode().IsRegular() {
		gen += fmt.Sprintf(":w%d:%d", wst.Size(), wst.ModTime().UnixNano())
	}
	return gen
}

type pathProbeCursor struct {
	lastID int64
	owner  *ownerScanProgress
}

func cleanProbeCursorPath(mount string) string {
	return filepath.Join(mount, "Engine Library", "Database2", pathProbeCursorFile)
}

func validCursorUUID(u string) bool {
	return u != "" && !strings.ContainsAny(u, " \t\r\n")
}

// readCleanProbeCursor loads a previously saved cursor ONLY when the library
// has a non-empty UUID and the cursor carries the exact matching UUID. An
// unscoped or foreign cursor is always ignored.
func readCleanProbeCursor(mount, wantUUID string) pathProbeCursor {
	if !validCursorUUID(wantUUID) {
		return pathProbeCursor{}
	}
	p := cleanProbeCursorPath(mount)
	st, err := os.Lstat(p)
	if err != nil || !st.Mode().IsRegular() || st.Size() <= 0 || st.Size() > 4096 {
		return pathProbeCursor{}
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return pathProbeCursor{}
	}
	fields := strings.Fields(string(b))
	if len(fields) < 2 || (fields[0] != pathProbeCursorV1 && fields[0] != pathProbeCursorVersion) {
		return pathProbeCursor{}
	}
	var (
		lastID        int64
		gotUUID       string
		ownerTrack    int64
		ownerScan     int64
		ownerTgt      string
		ownerDup      bool
		ownerLocalMin int64
		ownerLocalMax int64
		sawLocalMin   bool
		sawLocalMax   bool
		ownerSize     int64
		ownerMtime    int64
		ownerGen      string
	)
	for _, f := range fields[1:] {
		switch {
		case strings.HasPrefix(f, "last_id="):
			n, err := strconv.ParseInt(strings.TrimPrefix(f, "last_id="), 10, 64)
			if err != nil || n < 0 {
				return pathProbeCursor{}
			}
			lastID = n
		case strings.HasPrefix(f, "uuid="):
			gotUUID = strings.TrimPrefix(f, "uuid=")
		case strings.HasPrefix(f, "owner_track="):
			n, err := strconv.ParseInt(strings.TrimPrefix(f, "owner_track="), 10, 64)
			if err != nil || n <= 0 {
				return pathProbeCursor{}
			}
			ownerTrack = n
		case strings.HasPrefix(f, "owner_scan_id="):
			n, err := strconv.ParseInt(strings.TrimPrefix(f, "owner_scan_id="), 10, 64)
			if err != nil || n <= 0 {
				return pathProbeCursor{}
			}
			ownerScan = n
		case strings.HasPrefix(f, "owner_target="):
			decoded, err := url.QueryUnescape(strings.TrimPrefix(f, "owner_target="))
			if err != nil || decoded == "" {
				return pathProbeCursor{}
			}
			ownerTgt = decoded
		case strings.HasPrefix(f, "owner_dup="):
			v := strings.TrimPrefix(f, "owner_dup=")
			ownerDup = v == "1"
		case strings.HasPrefix(f, "owner_local_min="):
			n, err := strconv.ParseInt(strings.TrimPrefix(f, "owner_local_min="), 10, 64)
			if err != nil || n < 0 {
				return pathProbeCursor{}
			}
			ownerLocalMin = n
			sawLocalMin = true
		case strings.HasPrefix(f, "owner_local_max="):
			n, err := strconv.ParseInt(strings.TrimPrefix(f, "owner_local_max="), 10, 64)
			if err != nil || n < 0 {
				return pathProbeCursor{}
			}
			ownerLocalMax = n
			sawLocalMax = true
		case strings.HasPrefix(f, "owner_size="):
			n, err := strconv.ParseInt(strings.TrimPrefix(f, "owner_size="), 10, 64)
			if err != nil || n < 0 {
				return pathProbeCursor{}
			}
			ownerSize = n
		case strings.HasPrefix(f, "owner_mtime="):
			n, err := strconv.ParseInt(strings.TrimPrefix(f, "owner_mtime="), 10, 64)
			if err != nil {
				return pathProbeCursor{}
			}
			ownerMtime = n
		case strings.HasPrefix(f, "owner_gen="):
			ownerGen = strings.TrimPrefix(f, "owner_gen=")
		}
	}
	if !validCursorUUID(gotUUID) || gotUUID != wantUUID {
		return pathProbeCursor{}
	}
	cur := pathProbeCursor{lastID: lastID}
	if ownerTrack > 0 && ownerScan > 0 && ownerTgt != "" && ownerGen != "" {
		hasBounds := sawLocalMin && sawLocalMax
		if hasBounds {
			if (ownerLocalMax == 0 && ownerLocalMin != 0) ||
				(ownerLocalMax > 0 && (ownerLocalMin <= 0 || ownerLocalMin > ownerLocalMax)) {
				return pathProbeCursor{}
			}
		}
		cur.owner = &ownerScanProgress{
			trackID:                ownerTrack,
			targetRel:              ownerTgt,
			scanLastID:             ownerScan,
			hasEarlierCanonicalDup: ownerDup,
			hasLocalBounds:         hasBounds,
			localMinID:             ownerLocalMin,
			localMaxID:             ownerLocalMax,
			fileSize:               ownerSize,
			fileMtime:              ownerMtime,
			dbGen:                  ownerGen,
		}
	}
	return cur
}

func writeCleanProbeCursor(mount, libUUID string, cur pathProbeCursor) {
	if !validCursorUUID(libUUID) {
		// Never emit an unscoped cursor without a library identity.
		removeCleanProbeCursor(mount)
		return
	}
	hasOwner := cur.owner != nil && cur.owner.trackID > 0 && cur.owner.scanLastID > 0 && cur.owner.targetRel != "" && cur.owner.dbGen != ""
	if cur.lastID <= 0 && !hasOwner {
		return
	}
	p := cleanProbeCursorPath(mount)
	if st, err := os.Lstat(p); err == nil && st.Mode()&fs.ModeSymlink != 0 {
		return
	}
	dir := filepath.Dir(p)
	tmp, err := os.CreateTemp(dir, ".enginex-path-probe-cursor-*")
	if err != nil {
		return
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)

	var b strings.Builder
	fmt.Fprintf(&b, "%s last_id=%d uuid=%s", pathProbeCursorVersion, cur.lastID, libUUID)
	if hasOwner {
		dup := 0
		if cur.owner.hasEarlierCanonicalDup {
			dup = 1
		}
		fmt.Fprintf(&b, " owner_track=%d owner_scan_id=%d owner_target=%s owner_dup=%d owner_size=%d owner_mtime=%d owner_gen=%s",
			cur.owner.trackID, cur.owner.scanLastID, url.QueryEscape(cur.owner.targetRel),
			dup, cur.owner.fileSize, cur.owner.fileMtime, cur.owner.dbGen)
		if cur.owner.hasLocalBounds {
			fmt.Fprintf(&b, " owner_local_min=%d owner_local_max=%d", cur.owner.localMinID, cur.owner.localMaxID)
		}
	}
	b.WriteByte('\n')
	if _, err = tmp.WriteString(b.String()); err != nil {
		_ = tmp.Close()
		return
	}
	if err = tmp.Close(); err != nil {
		return
	}
	_ = os.Chmod(tmpName, 0o644)
	_ = os.Rename(tmpName, p)
}

func removeCleanProbeCursor(mount string) {
	p := cleanProbeCursorPath(mount)
	if st, err := os.Lstat(p); err == nil && st.Mode().IsRegular() {
		_ = os.Remove(p)
	}
}

// resolveRowCandidate checks whether row's original literal path is already
// playable (or a symlink), and if missing resolves a unique on-disk regular
// file matching Track.fileBytes (when positive).
func resolveRowCandidate(
	ctx context.Context,
	mount string,
	cache *mountDirCache,
	row trackPathRow,
) (resolvedRel string, candStat os.FileInfo, ok bool, err error) {
	if err := ctx.Err(); err != nil {
		return "", nil, false, err
	}
	if _, isSym, exists := literalRegularOrSymlink(mount, row.path); exists || isSym {
		return "", nil, false, nil
	}

	hasBackslash := strings.ContainsRune(row.path, '\\')
	if !hasBackslash {
		litParts, litOK := splitLiteralTrackMountParts(row.path)
		if !litOK {
			return "", nil, false, nil
		}
		rel, status, rerr := cache.resolveOnDisk(ctx, litParts)
		if rerr != nil || status != pathMatchFound {
			return "", nil, false, rerr
		}
		resolvedRel = rel
	} else {
		var litRel, slashRel string
		var litStatus, slashStatus pathMatchStatus
		if litParts, litOK := splitLiteralTrackMountParts(row.path); litOK {
			var rerr error
			litRel, litStatus, rerr = cache.resolveOnDisk(ctx, litParts)
			if rerr != nil {
				return "", nil, false, rerr
			}
			if litStatus == pathMatchAmbiguous {
				return "", nil, false, nil
			}
		}
		if slashParts, slashOK := splitSlashTrackMountParts(row.path); slashOK {
			var rerr error
			slashRel, slashStatus, rerr = cache.resolveOnDisk(ctx, slashParts)
			if rerr != nil {
				return "", nil, false, rerr
			}
			if slashStatus == pathMatchAmbiguous {
				return "", nil, false, nil
			}
		}
		switch {
		case litStatus == pathMatchFound && slashStatus == pathMatchFound:
			if litRel != slashRel {
				return "", nil, false, nil
			}
			resolvedRel = litRel
		case litStatus == pathMatchFound:
			resolvedRel = litRel
		case slashStatus == pathMatchFound:
			resolvedRel = slashRel
		default:
			return "", nil, false, nil
		}
	}

	newPath := mountRelToTrackPath(resolvedRel)
	if newPath == row.path {
		return "", nil, false, nil
	}
	fullCand, pathOK := trackPath(mount, newPath)
	if !pathOK {
		return "", nil, false, nil
	}
	st, serr := os.Lstat(fullCand)
	if serr != nil || !st.Mode().IsRegular() {
		return "", nil, false, nil
	}
	if row.fileBytes > 0 && st.Size() != row.fileBytes {
		return "", nil, false, nil
	}
	return resolvedRel, st, true, nil
}

// literalMountFullPath resolves the syntactic literal path inside mount
// (preserving any literal '\' characters) with the existing mount path-safety
// checks.
func literalMountFullPath(mount, raw string) (string, bool) {
	if raw == "" || raw == "." {
		return "", false
	}
	if rel, ok := fastRelativeMountPath(raw); ok {
		return mount + string(filepath.Separator) + rel, true
	}

	litRel, ok := cleanLiteralMountRel(raw)
	if !ok {
		return "", false
	}
	full := filepath.Join(mount, filepath.FromSlash(litRel))
	rel, err := filepath.Rel(mount, full)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", false
	}
	return full, true
}

func lstatFullMountPath(full string) (info os.FileInfo, isSymlink bool, isRegular bool) {
	if full == "" {
		return nil, false, false
	}
	st, err := os.Lstat(full)
	if err != nil {
		return nil, false, false
	}
	if st.Mode()&fs.ModeSymlink != 0 {
		return st, true, false
	}
	return st, false, st.Mode().IsRegular()
}

// literalRegularOrSymlink checks the original literal path inside mount
// (preserving any literal '\' characters) with the existing mount path-safety
// checks.
func literalRegularOrSymlink(mount, raw string) (info os.FileInfo, isSymlink bool, isRegular bool) {
	full, ok := literalMountFullPath(mount, raw)
	if !ok {
		return nil, false, false
	}
	return lstatFullMountPath(full)
}

// fastRelativeMountPath returns the mount-relative path for standard clean
// "../Music/..." strings without allocating slices or calling path.Clean.
func fastRelativeMountPath(raw string) (string, bool) {
	if !strings.HasPrefix(raw, "../") {
		return "", false
	}
	rel := raw[3:]
	if rel == "" || rel[0] == '/' || rel == "." ||
		strings.HasPrefix(rel, "./") ||
		strings.HasSuffix(rel, "/") ||
		strings.HasSuffix(rel, "/.") ||
		strings.Contains(rel, "..") ||
		strings.Contains(rel, "//") ||
		strings.Contains(rel, "/./") ||
		strings.ContainsRune(rel, '\\') ||
		strings.ContainsRune(rel, 0) {
		return "", false
	}
	return rel, true
}

// splitStemExt splits a filename into its stem and extension text WITHOUT the
// dot separator, plus hasDot. Dotfiles like ".hidden" have hasDot == false.
func splitStemExt(name string) (stem, extText string, hasDot bool) {
	dot := strings.LastIndexByte(name, '.')
	if dot <= 0 {
		return name, "", false
	}
	return name[:dot], name[dot+1:], true
}

func isTrimSpace(r rune) bool {
	return r == ' ' || r == '\t' || r == '\u00a0' || unicode.IsSpace(r)
}

func isFATIllegalRune(r rune) bool {
	switch r {
	case ':', '*', '?', '"', '<', '>', '|', '\\':
		return true
	}
	return false
}

func containsIllegalOrSmartChar(s string) bool {
	for _, r := range s {
		if isFATIllegalRune(r) {
			return true
		}
		switch r {
		case '‘', '’', '“', '”':
			return true
		}
	}
	return false
}

func hasWindowsDrivePrefix(s string) bool {
	return len(s) >= 2 && s[1] == ':' && ((s[0] >= 'a' && s[0] <= 'z') || (s[0] >= 'A' && s[0] <= 'Z'))
}

func cleanLiteralMountRel(raw string) (string, bool) {
	if rel, ok := fastRelativeMountPath(raw); ok {
		return rel, true
	}
	if raw == "" || raw == "." || strings.ContainsRune(raw, 0) {
		return "", false
	}
	if strings.HasPrefix(raw, "/") || hasWindowsDrivePrefix(raw) {
		return "", false
	}
	cleaned := path.Clean("Engine Library/" + raw)
	if cleaned == "." || cleaned == ".." || cleaned == "Engine Library" || strings.HasPrefix(cleaned, "../") {
		return "", false
	}
	return cleaned, true
}

func cleanSlashMountRel(raw string) (string, bool) {
	if raw == "" || raw == "." || strings.ContainsRune(raw, 0) {
		return "", false
	}
	slash := strings.ReplaceAll(raw, "\\", "/")
	if strings.HasPrefix(slash, "/") || hasWindowsDrivePrefix(slash) {
		return "", false
	}
	cleaned := path.Clean("Engine Library/" + slash)
	if cleaned == "." || cleaned == ".." || cleaned == "Engine Library" || strings.HasPrefix(cleaned, "../") {
		return "", false
	}
	return cleaned, true
}

// splitLiteralTrackMountParts validates and cleans raw relative to
// "Engine Library/" WITHOUT rewriting literal backslashes to slashes.
func splitLiteralTrackMountParts(raw string) ([]string, bool) {
	cleaned, ok := cleanLiteralMountRel(raw)
	if !ok {
		return nil, false
	}
	return strings.Split(cleaned, "/"), true
}

// splitSlashTrackMountParts interprets Windows backslashes as '/' separators
// and validates that the cleaned path stays inside the mount.
func splitSlashTrackMountParts(raw string) ([]string, bool) {
	cleaned, ok := cleanSlashMountRel(raw)
	if !ok {
		return nil, false
	}
	return strings.Split(cleaned, "/"), true
}

func mountRelToTrackPath(mountRel string) string {
	if strings.HasPrefix(mountRel, "Engine Library/") {
		return strings.TrimPrefix(mountRel, "Engine Library/")
	}
	return "../" + mountRel
}

func trimPathComponent(name string, isFile bool) string {
	s := norm.NFC.String(name)
	s = strings.TrimLeftFunc(s, isTrimSpace)
	s = strings.TrimRightFunc(s, func(r rune) bool { return isTrimSpace(r) || r == '.' })
	if isFile {
		stem, extText, hasDot := splitStemExt(s)
		stem = strings.TrimRightFunc(stem, func(r rune) bool { return isTrimSpace(r) || r == '.' })
		if stem == "" {
			return ""
		}
		if !hasDot {
			return stem
		}
		extText = strings.TrimFunc(extText, isTrimSpace)
		if extText == "" {
			return stem
		}
		return stem + "." + extText
	}
	return s
}

func foldPathComponent(s string) string {
	return norm.NFC.String(cases.Fold().String(norm.NFC.String(s)))
}

// fuzzyMountRelKey maps a cleaned mount-relative path ("Music/Artist/Song.mp3")
// to a coarse canonical key shared by every Track row that could own or
// fuzzy-match the same on-disk file, using an ASCII fast path to stay fast on
// 100k+ track libraries.
func fuzzyMountRelKey(mountRel string) string {
	if mountRel == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(mountRel))
	start := 0
	for {
		slash := strings.IndexByte(mountRel[start:], '/')
		var end int
		var isFile bool
		if slash < 0 {
			end = len(mountRel)
			isFile = true
		} else {
			end = start + slash
		}
		if start > 0 {
			b.WriteByte(0)
		}
		appendFuzzyComponentKey(&b, mountRel[start:end], isFile)
		if isFile {
			break
		}
		start = end + 1
	}
	return b.String()
}

func isASCIIString(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

func trimASCIIPathComponent(s string, isFile bool) string {
	i := 0
	for i < len(s) && (s[i] == ' ' || s[i] == '\t' || s[i] == '\n' || s[i] == '\r' || s[i] == '\v' || s[i] == '\f') {
		i++
	}
	j := len(s)
	for j > i && (s[j-1] == ' ' || s[j-1] == '\t' || s[j-1] == '\n' || s[j-1] == '\r' || s[j-1] == '\v' || s[j-1] == '\f' || s[j-1] == '.') {
		j--
	}
	s = s[i:j]
	if !isFile {
		return s
	}
	stem, extText, hasDot := splitStemExt(s)
	k := len(stem)
	for k > 0 && (stem[k-1] == ' ' || stem[k-1] == '\t' || stem[k-1] == '\n' || stem[k-1] == '\r' || stem[k-1] == '\v' || stem[k-1] == '\f' || stem[k-1] == '.') {
		k--
	}
	stem = stem[:k]
	if stem == "" {
		return ""
	}
	if !hasDot {
		return stem
	}
	a, c := 0, len(extText)
	for a < c && (extText[a] == ' ' || extText[a] == '\t' || extText[a] == '\n' || extText[a] == '\r' || extText[a] == '\v' || extText[a] == '\f') {
		a++
	}
	for c > a && (extText[c-1] == ' ' || extText[c-1] == '\t' || extText[c-1] == '\n' || extText[c-1] == '\r' || extText[c-1] == '\v' || extText[c-1] == '\f') {
		c--
	}
	extText = extText[a:c]
	if extText == "" {
		return stem
	}
	if len(stem)+1+len(extText) == len(s) && stem == s[:len(stem)] && extText == s[len(stem)+1:] {
		return s
	}
	return stem + "." + extText
}

func appendFuzzyComponentKey(dst *strings.Builder, name string, isFile bool) {
	if isASCIIString(name) {
		s := trimASCIIPathComponent(name, isFile)
		if s == "" {
			return
		}
		var buf [128]byte
		out := buf[:0]
		if len(s) > len(buf) {
			out = make([]byte, 0, len(s))
		}
		for i := 0; i < len(s); i++ {
			c := s[i]
			switch c {
			case ':', '*', '?', '"', '<', '>', '|', '\\', '_', '-':
				continue
			default:
				if c >= 'A' && c <= 'Z' {
					c += 'a' - 'A'
				}
				out = append(out, c)
			}
		}
		dst.WriteString(trimASCIIPathComponent(string(out), isFile))
		return
	}

	s := trimPathComponent(name, isFile)
	if s == "" {
		return
	}
	s = foldPathComponent(s)
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch r {
		case '‘', '’':
			b.WriteByte('\'')
		case '“', '”', '_', '-':
			continue
		default:
			if isFATIllegalRune(r) {
				continue
			}
			b.WriteRune(r)
		}
	}
	dst.WriteString(trimPathComponent(b.String(), isFile))
}

func sanitizePathForms(name string, isFile bool) (underscoreForm, dashForm, strippedForm string) {
	nfc := norm.NFC.String(name)
	var bUnder, bDash, bStrip strings.Builder
	bUnder.Grow(len(nfc))
	bDash.Grow(len(nfc))
	bStrip.Grow(len(nfc))
	for _, r := range nfc {
		switch r {
		case '‘', '’':
			bUnder.WriteByte('\'')
			bDash.WriteByte('\'')
			bStrip.WriteByte('\'')
		case '“', '”':
			bUnder.WriteByte('_')
			bDash.WriteByte('-')
			// stripped omits double-quote
		default:
			if isFATIllegalRune(r) {
				bUnder.WriteByte('_')
				bDash.WriteByte('-')
			} else {
				bUnder.WriteRune(r)
				bDash.WriteRune(r)
				bStrip.WriteRune(r)
			}
		}
	}
	if uTrim := trimPathComponent(bUnder.String(), isFile); uTrim != "" {
		underscoreForm = foldPathComponent(uTrim)
	}
	if dTrim := trimPathComponent(bDash.String(), isFile); dTrim != "" {
		dashForm = foldPathComponent(dTrim)
	}
	if sTrim := trimPathComponent(bStrip.String(), isFile); sTrim != "" {
		strippedForm = foldPathComponent(sTrim)
	}
	return underscoreForm, dashForm, strippedForm
}

// matchApproximateDirCandidates collects all plausible approximate sibling
// directories for want (excluding tried, symlinks, and NFC->NFD degradations).
// Case-folded and whitespace/dot-trimmed matches share one tier so whitespace
// trimming never arbitrarily beats a case match.
func matchApproximateDirCandidates(
	ctx context.Context,
	want string,
	entries []pathDirEntry,
	tried map[string]bool,
) ([]pathDirEntry, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	wantIsNFC := norm.NFC.IsNormalString(want)
	wantTrim := trimPathComponent(want, false)
	if wantTrim == "" {
		return nil, nil
	}
	wantFold := foldPathComponent(wantTrim)

	okDir := func(ent pathDirEntry) bool {
		if ent.isSymlink || !ent.isDir || tried[ent.name] {
			return false
		}
		if wantIsNFC && !norm.NFC.IsNormalString(ent.name) {
			return false
		}
		return true
	}

	var matched []pathDirEntry
	for i, ent := range entries {
		if i&255 == 0 && ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if !okDir(ent) {
			continue
		}
		entTrim := trimPathComponent(ent.name, false)
		if entTrim != "" && foldPathComponent(entTrim) == wantFold {
			matched = append(matched, ent)
		}
	}
	if len(matched) > 0 || !containsIllegalOrSmartChar(want) {
		return matched, nil
	}

	wantUnder, wantDash, wantStrip := sanitizePathForms(want, false)
	for i, ent := range entries {
		if i&255 == 0 && ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if !okDir(ent) {
			continue
		}
		entTrim := trimPathComponent(ent.name, false)
		if entTrim == "" {
			continue
		}
		entFold := foldPathComponent(entTrim)
		if (wantUnder != "" && entFold == wantUnder) ||
			(wantDash != "" && entFold == wantDash) ||
			(wantStrip != "" && entFold == wantStrip) {
			matched = append(matched, ent)
		}
	}
	return matched, nil
}

func matchPathComponent(
	ctx context.Context,
	want string,
	entries []pathDirEntry,
	byName map[string]pathDirEntry,
	isFile bool,
	skip map[string]bool,
) (pathDirEntry, pathMatchStatus, error) {
	if err := ctx.Err(); err != nil {
		return pathDirEntry{}, pathMatchAbsent, err
	}
	typeOK := func(ent pathDirEntry) bool {
		if ent.isSymlink {
			return false
		}
		if isFile {
			return ent.isRegular
		}
		return ent.isDir
	}
	candOK := func(ent pathDirEntry) bool {
		if skip[ent.name] {
			return false
		}
		return typeOK(ent)
	}

	// Tier 0: exact byte match. Never bypass an exact-name symlink.
	if !skip[want] {
		if ent, ok := byName[want]; ok {
			if ent.isSymlink {
				return pathDirEntry{}, pathMatchAmbiguous, nil
			}
			if typeOK(ent) {
				return ent, pathMatchFound, nil
			}
		}
	}

	wantIsNFC := norm.NFC.IsNormalString(want)
	nfcOK := func(ent pathDirEntry) bool {
		// Never degrade an already-NFC DB component to an NFD disk entry
		// (preserves the #322 NFC contract).
		if wantIsNFC && !norm.NFC.IsNormalString(ent.name) {
			return false
		}
		return true
	}

	// Tier 1: exact NFC match for non-NFC DB entries (#322).
	if !wantIsNFC {
		wantNFC := norm.NFC.String(want)
		if ent, ok := byName[wantNFC]; ok {
			if ent.isSymlink && !skip[ent.name] {
				return pathDirEntry{}, pathMatchAmbiguous, nil
			}
			if candOK(ent) {
				return ent, pathMatchFound, nil
			}
		}
	}

	wantTrim := trimPathComponent(want, isFile)
	if wantTrim == "" {
		return pathDirEntry{}, pathMatchAbsent, nil
	}
	wantFold := foldPathComponent(wantTrim)
	_, wantExt, _ := splitStemExt(wantFold)

	// Tier 2: unified case-folded and whitespace/dot-trimmed NFC match so a
	// whitespace-trimmed sibling never arbitrarily wins over a case match.
	var t2 []pathDirEntry
	for i, ent := range entries {
		if i&255 == 0 && ctx.Err() != nil {
			return pathDirEntry{}, pathMatchAbsent, ctx.Err()
		}
		if !candOK(ent) || !nfcOK(ent) {
			continue
		}
		entTrim := trimPathComponent(ent.name, isFile)
		if entTrim != "" && foldPathComponent(entTrim) == wantFold {
			t2 = append(t2, ent)
		}
	}
	if len(t2) == 1 {
		return t2[0], pathMatchFound, nil
	}
	if len(t2) > 1 {
		return pathDirEntry{}, pathMatchAmbiguous, nil
	}

	// Tier 3: FAT32/exFAT sanitized character match (underscore, dash, or
	// stripped, plus smart quotes normalized) — all variants share one tier so
	// if both "Track_.mp3" and "Track-.mp3" (or "Track.mp3") exist for
	// "Track?.mp3", the match is rejected as ambiguous.
	if !containsIllegalOrSmartChar(want) {
		return pathDirEntry{}, pathMatchAbsent, nil
	}
	wantUnder, wantDash, wantStrip := sanitizePathForms(want, isFile)
	var t3 []pathDirEntry
	for i, ent := range entries {
		if i&255 == 0 && ctx.Err() != nil {
			return pathDirEntry{}, pathMatchAbsent, ctx.Err()
		}
		if !candOK(ent) || !nfcOK(ent) {
			continue
		}
		entTrim := trimPathComponent(ent.name, isFile)
		if entTrim == "" {
			continue
		}
		entFold := foldPathComponent(entTrim)
		if isFile {
			_, entExt, _ := splitStemExt(entFold)
			if entExt != wantExt {
				continue
			}
		}
		if (wantUnder != "" && entFold == wantUnder) ||
			(wantDash != "" && entFold == wantDash) ||
			(wantStrip != "" && entFold == wantStrip) {
			t3 = append(t3, ent)
		}
	}
	if len(t3) == 1 {
		return t3[0], pathMatchFound, nil
	}
	if len(t3) > 1 {
		return pathDirEntry{}, pathMatchAmbiguous, nil
	}
	return pathDirEntry{}, pathMatchAbsent, nil
}
