package webui

// Cache rekordbox's analysis while browsing a computer's track list.
// The native hook fills Engine's rows on its own connection as Engine reads them.

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"io"
	"log"
	"net"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf16"

	"github.com/Cd1s/EngineX-OS/internal/smbclient"
	"github.com/Cd1s/EngineX-OS/pkg/compat"
	"github.com/Cd1s/EngineX-OS/pkg/enginedb"
	"github.com/Cd1s/EngineX-OS/pkg/prolink"
	"github.com/Cd1s/EngineX-OS/pkg/rekordbox"
)

// Use a new cache directory so an upgrade does not reuse the old grids and cues.
var rbxAnalysisDir = "/run/enginex-rbx-analysis-v3"

var (
	rbxCacheMu              sync.Mutex
	rbxCacheSeq             uint64
	rbxCacheOrder                 = map[string]uint64{}
	rbxAnalysisCacheBudget  int64 = 32 << 20 // aggregate cap across /run/enginex-rbx-analysis-v3
	rbxAnalysisCacheMinFree int64 = 16 << 20 // free-space floor on /run tmpfs
	rbxAnalysisFreeBytes          = func(dir string) (int64, bool) {
		var st syscall.Statfs_t
		err := syscall.Statfs(dir, &st)
		if errors.Is(err, os.ErrNotExist) {
			err = syscall.Statfs(filepath.Dir(filepath.Clean(dir)), &st)
		}
		if err != nil {
			return 0, false
		}
		return int64(st.Bavail) * int64(st.Bsize), true
	}
)

type rbxInodeKey struct {
	dev uint64
	ino uint64
}

type rbxCacheGroup struct {
	key   string
	id    int64
	paths []string
	size  int64
	mtime time.Time
}

func rbxParseTrackFile(name string) (id int64, isPerf bool, ok bool) {
	for _, ext := range []string{".bin", ".bin.perf", ".bin.source", ".bin.previous", ".cover"} {
		if base, has := strings.CutSuffix(name, ext); has {
			parsed, err := strconv.ParseInt(base, 10, 64)
			if err != nil || parsed <= 0 {
				return 0, false, false
			}
			return parsed, ext == ".bin.perf", true
		}
	}
	return 0, false, false
}

func rbxIsReplayAlias(name string) bool {
	hexPart, ok := strings.CutSuffix(name, ".perf")
	if !ok || len(hexPart) != 40 {
		return false
	}
	for i := 0; i < len(hexPart); i++ {
		c := hexPart[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func rbxAnalysisIDFromPath(out string) int64 {
	if filepath.Clean(filepath.Dir(out)) != filepath.Clean(rbxAnalysisDir) {
		return 0
	}
	base, ok := strings.CutSuffix(filepath.Base(out), ".bin")
	if !ok {
		return 0
	}
	id, err := strconv.ParseInt(base, 10, 64)
	if err != nil || id <= 0 {
		return 0
	}
	return id
}

func rbxNoteCacheTouchLocked(id int64) {
	if id <= 0 {
		return
	}
	rbxCacheSeq++
	rbxCacheOrder["id:"+strconv.FormatInt(id, 10)] = rbxCacheSeq
}

func rbxTouchAnalysis(id int64) {
	if id <= 0 {
		return
	}
	rbxCacheMu.Lock()
	defer rbxCacheMu.Unlock()
	rbxNoteCacheTouchLocked(id)
	now := time.Now()
	_ = os.Chtimes(rbxAnalysisPath(id), now, now)
}

func rbxScanCacheLocked(dir string) ([]*rbxCacheGroup, int64) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, 0
	}
	type replayEntry struct {
		name string
		full string
		info os.FileInfo
	}
	var groups []*rbxCacheGroup
	idGroups := map[int64]*rbxCacheGroup{}
	perfInodes := map[rbxInodeKey]int64{}
	var replayFiles []replayEntry
	var totalBytes int64

	groupForID := func(id int64) *rbxCacheGroup {
		if g := idGroups[id]; g != nil {
			return g
		}
		g := &rbxCacheGroup{key: "id:" + strconv.FormatInt(id, 10), id: id}
		idGroups[id] = g
		groups = append(groups, g)
		return g
	}
	addFile := func(g *rbxCacheGroup, full string, info os.FileInfo, countBytes bool) {
		g.paths = append(g.paths, full)
		if countBytes {
			g.size += info.Size()
			totalBytes += info.Size()
		}
		if info.ModTime().After(g.mtime) {
			g.mtime = info.ModTime()
		}
	}

	for _, e := range entries {
		name := e.Name()
		if name == "build" || name == "rowmap" || name == "rowmap.tmp" || name == ".loading" || name == "names" || strings.HasSuffix(name, ".tmp") {
			continue
		}
		if !e.Type().IsRegular() {
			continue
		}
		info, err := e.Info()
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		full := filepath.Join(dir, name)
		if id, isPerf, ok := rbxParseTrackFile(name); ok {
			g := groupForID(id)
			addFile(g, full, info, true)
			if isPerf {
				if sys, ok := info.Sys().(*syscall.Stat_t); ok && sys != nil {
					perfInodes[rbxInodeKey{dev: uint64(sys.Dev), ino: uint64(sys.Ino)}] = id
				}
			}
		} else if rbxIsReplayAlias(name) {
			replayFiles = append(replayFiles, replayEntry{name: name, full: full, info: info})
		}
	}

	for _, rf := range replayFiles {
		if sys, ok := rf.info.Sys().(*syscall.Stat_t); ok && sys != nil {
			if id, matched := perfInodes[rbxInodeKey{dev: uint64(sys.Dev), ino: uint64(sys.Ino)}]; matched {
				addFile(idGroups[id], rf.full, rf.info, false)
				continue
			}
		}
		g := &rbxCacheGroup{
			key:   "replay:" + rf.name,
			paths: []string{rf.full},
			size:  rf.info.Size(),
			mtime: rf.info.ModTime(),
		}
		groups = append(groups, g)
		totalBytes += rf.info.Size()
	}

	namesDir := filepath.Join(dir, "names")
	if sizeDirs, err := os.ReadDir(namesDir); err == nil {
		for _, sd := range sizeDirs {
			if !sd.IsDir() {
				continue
			}
			sdPath := filepath.Join(namesDir, sd.Name())
			files, err := os.ReadDir(sdPath)
			if err != nil {
				continue
			}
			if len(files) == 0 {
				_ = os.Remove(sdPath)
				continue
			}
			for _, f := range files {
				if !f.Type().IsRegular() || strings.HasSuffix(f.Name(), ".tmp") {
					continue
				}
				info, err := f.Info()
				if err != nil || !info.Mode().IsRegular() {
					continue
				}
				full := filepath.Join(sdPath, f.Name())
				if b, err := os.ReadFile(full); err == nil {
					if parsedID, perr := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64); perr == nil && parsedID > 0 {
						if g := idGroups[parsedID]; g != nil {
							addFile(g, full, info, true)
							continue
						}
					}
				}
				g := &rbxCacheGroup{
					key:   "name:" + sd.Name() + "/" + f.Name(),
					paths: []string{full},
					size:  info.Size(),
					mtime: info.ModTime(),
				}
				groups = append(groups, g)
				totalBytes += info.Size()
			}
		}
	}
	return groups, totalBytes
}

func rbxEvictGroupLocked(g *rbxCacheGroup) {
	for _, p := range g.paths {
		if strings.HasSuffix(p, ".bin") {
			_ = os.Remove(p)
		}
	}
	for _, p := range g.paths {
		if !strings.HasSuffix(p, ".bin") {
			_ = os.Remove(p)
			if parent := filepath.Dir(p); filepath.Base(filepath.Dir(parent)) == "names" {
				_ = os.Remove(parent)
			}
		}
	}
	delete(rbxCacheOrder, g.key)
}

// rbxLoadedProvider lists the gateway tracks loaded on a deck; the cache never evicts them
// (a playing track lost its grid and Performance data to browsing). Set by newTidalGateway;
// one gateway per process, so the last one set wins.
var rbxLoadedProvider atomic.Pointer[func() map[int64]bool]

func (g *tidalGateway) rbxLoadedIDs() map[int64]bool {
	loaded := make(map[int64]bool)
	if g == nil || g.s == nil || g.s.shadow == nil {
		return loaded
	}
	g.s.shadow.mu.Lock()
	defer g.s.shadow.mu.Unlock()
	for _, decks := range [][]deckState{g.s.shadow.own, g.s.shadow.clockDecks} {
		for _, d := range decks {
			if id, ok := gatewayTrackID(d.Net); ok {
				loaded[id] = true
			}
		}
	}
	return loaded
}

func rbxTrimAnalysisCacheLocked(keepID int64, needBytes int64) bool {
	budget := rbxAnalysisCacheBudget
	minFree := rbxAnalysisCacheMinFree
	freeFn := rbxAnalysisFreeBytes

	groups, totalBytes := rbxScanCacheLocked(rbxAnalysisDir)
	overBudget := func() bool {
		return budget > 0 && totalBytes+needBytes > budget
	}
	shortFree := func() bool {
		if minFree <= 0 || freeFn == nil {
			return false
		}
		free, ok := freeFn(rbxAnalysisDir)
		return ok && free-needBytes < minFree
	}
	if !overBudget() && !shortFree() {
		return true
	}

	var loaded map[int64]bool
	if f := rbxLoadedProvider.Load(); f != nil {
		loaded = (*f)()
	}
	evictable := make([]*rbxCacheGroup, 0, len(groups))
	for _, g := range groups {
		if g.id > 0 {
			if g.id == keepID || loaded[g.id] {
				continue
			}
			if _, active := rbxAnalysing.Load(g.id); active {
				continue
			}
		}
		evictable = append(evictable, g)
	}
	slices.SortFunc(evictable, func(a, b *rbxCacheGroup) int {
		if !a.mtime.Equal(b.mtime) {
			if a.mtime.Before(b.mtime) {
				return -1
			}
			return 1
		}
		return cmp.Or(
			cmp.Compare(rbxCacheOrder[a.key], rbxCacheOrder[b.key]),
			cmp.Compare(a.id, b.id),
			strings.Compare(a.key, b.key),
		)
	})
	for _, g := range evictable {
		if !overBudget() && !shortFree() {
			break
		}
		rbxEvictGroupLocked(g)
		totalBytes -= g.size
	}
	return !overBudget() && !shortFree()
}

// DropStaleRekordboxAnalysis empties the cache another build of stream-sync left: /run
// outlives a restart, a ready file is never encoded again, and so an update's encoder fix
// did not reach a track cached before it. build names this binary; the cache of an
// unknown build is not trusted. rowmap is the hook's own and stays.
func DropStaleRekordboxAnalysis(build string) {
	rbxCacheMu.Lock()
	defer rbxCacheMu.Unlock()
	stamp := filepath.Join(rbxAnalysisDir, "build")
	if old, err := os.ReadFile(stamp); err == nil && build != "" && string(old) == build {
		rbxTrimAnalysisCacheLocked(0, 0)
		return
	}
	entries, _ := os.ReadDir(rbxAnalysisDir)
	for _, e := range entries {
		if e.Name() != "rowmap" {
			os.RemoveAll(filepath.Join(rbxAnalysisDir, e.Name()))
		}
	}
	clear(rbxCacheOrder)
	if build != "" && os.MkdirAll(rbxAnalysisDir, 0o755) == nil {
		rbxWriteFileAtomic(stamp, []byte(build))
	}
}

// rbxAnalysing are the tracks whose analysis is being read; rbxAnalysisJobs waits for them.
var (
	rbxAnalysing    sync.Map
	rbxAnalysisJobs sync.WaitGroup
)

// rbxAnalysisMagic heads the file: then trackData, overviewWaveFormData, beatData,
// quickCues and loops, each a little-endian uint32 length and its bytes. The
// last byte is EncodePerformance's analysed flag, absent in older files.
const rbxAnalysisMagic = "RBXA1"

const rbxPrefetchBudget = 2 * time.Second

// The newest list replaces any pending work. A single worker can finish
// cancelling an old session before it starts the new list.
type rbxPrefetchQueue struct {
	mu      sync.Mutex
	cancel  context.CancelFunc
	pending func()
	running bool
}

func (q *rbxPrefetchQueue) begin() context.Context {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.cancel != nil {
		q.cancel()
	}
	ctx, cancel := context.WithCancel(context.Background())
	q.cancel, q.pending = cancel, nil
	return ctx
}

func (q *rbxPrefetchQueue) enqueue(ctx context.Context, work func()) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if ctx.Err() != nil {
		return
	}
	q.pending = work
	if q.running {
		return
	}
	q.running = true
	rbxAnalysisJobs.Add(1)
	go func() {
		defer rbxAnalysisJobs.Done()
		for {
			q.mu.Lock()
			work := q.pending
			q.pending = nil
			if work == nil {
				q.running = false
				q.mu.Unlock()
				return
			}
			q.mu.Unlock()
			work()
		}
	}()
}

// rbxMarkLoading opens the hook for a while: only a deck's request for a Pro DJ Link track
// does, so a drive's load stays as stock (the hook does not even read then).
func rbxMarkLoading() {
	mark := filepath.Join(rbxAnalysisDir, ".loading")
	if err := os.MkdirAll(rbxAnalysisDir, 0o755); err != nil {
		return
	}
	now := time.Now()
	if os.Chtimes(mark, now, now) != nil {
		_ = os.WriteFile(mark, nil, 0o644)
	}
}

// rbxWriteAnalysis writes track id's analysis (the gateway's id, the one in Engine's uri)
// for rekordbox track tid of the library ip (a computer, or a player's medium), whose audio is file.
func (g *tidalGateway) rbxWriteAnalysis(id int64, ip string, tid uint32, rbPath, file string) {
	defer rbxAnalysisJobs.Done()
	if rbxAnalysisReady(id) {
		return
	}
	if _, running := rbxAnalysing.LoadOrStore(id, true); running {
		return
	}
	defer rbxAnalysing.Delete(id)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	defer rbxClaim()()
	rbxSession.Lock()
	link, err := g.s.rbxDial(ctx, ip)
	if err != nil {
		rbxSession.Unlock()
		log.Printf("stream-sync: load track=%d provider=rekordbox step=analysis result=failed error=%v", id, err)
		return
	}
	t, a, source := rbxReadAnalysis(link, tid, rbPath)
	link.Close()
	rbxSession.Unlock()
	rbxHeader(file, &t)
	_, slot := rbxMedia(ip)
	rbxStoreAnalysis(id, t, a, source, slot == 0)
}

func rbxAnalysisPath(id int64) string {
	return filepath.Join(rbxAnalysisDir, strconv.FormatInt(id, 10)+".bin")
}

func rbxAnalysisReady(id int64) bool {
	if id <= 0 {
		return false
	}
	_, err := os.Stat(rbxAnalysisPath(id))
	return err == nil
}

var rbxReplayIndexMu sync.Mutex

// The analyzer is a separate process. Publish the name and full audio size
// before streaming, even when the analysis job has not produced a .perf yet.
func rbxIndexReplay(id int64, rbPath, file string) {
	var size int64
	if copy := rbxRunning(file); copy != nil {
		size = copy.size
	} else if st, err := os.Stat(file); err == nil && st.Mode().IsRegular() {
		size = st.Size()
	}
	name := path.Base(rbxPath(rbPath))
	if size <= 0 || id <= 0 || name == "." || name == "/" {
		return
	}
	dir := filepath.Join(rbxAnalysisDir, "names", strconv.FormatInt(size, 10))
	key := filepath.Join(dir, name)
	rbxReplayIndexMu.Lock()
	defer rbxReplayIndexMu.Unlock()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return
	}
	entry := strconv.FormatInt(id, 10) + "\n"
	if old, err := os.ReadFile(key); err == nil && string(old) != entry {
		entry = "0\n" // Two sources can have the same filename and size.
	}
	rbxWriteCache(key, []byte(entry))
}

func rbxReadAnalysis(link rbxLink, tid uint32, rbPath string) (rekordbox.Track, *rekordbox.Analysis, rbxFingerprint) {
	var meta []prolink.RekordboxItem
	if m, ok := link.(interface {
		Metadata(uint32) ([]prolink.RekordboxItem, error)
	}); ok {
		meta, _ = m.Metadata(tid)
	}
	a, source := rbxAnalysisWithSource(link, tid)
	return rbxTrackFacts(meta, tid, rbPath), a, source
}

func rbxEncodeAnalysis(p enginedb.Performance) []byte {
	var b bytes.Buffer
	b.WriteString(rbxAnalysisMagic)
	for _, blob := range [][]byte{p.TrackData, p.Overview, p.Beats, p.QuickCues, p.Loops} {
		_ = binary.Write(&b, binary.LittleEndian, uint32(len(blob)))
		b.Write(blob)
	}
	if p.Complete {
		b.WriteByte(1)
	} else {
		b.WriteByte(0)
	}
	return b.Bytes()
}

func rbxWritePublishedLocked(out string, id int64, binBytes, perfBytes []byte) bool {
	if !rbxWritePerfAndBin(out, binBytes, perfBytes) {
		return false
	}
	if id > 0 {
		rbxNoteCacheTouchLocked(id)
	}
	return true
}

func rbxStoreAnalysis(id int64, t rekordbox.Track, a *rekordbox.Analysis, source rbxFingerprint, replay bool) {
	if id <= 0 || rbxAnalysisReady(id) || t.SampleRate <= 0 || t.SampleCount == 0 {
		return
	}
	if len(a.Beats) > 0 && a.Beats[0].BPM >= 499.5 {
		a.Beats = nil
	}
	if t.BPM == 0 && len(a.Beats) > 0 {
		t.BPM = a.Beats[0].BPM
	}
	p, err := enginedb.EncodePerformance(t, a)
	if err != nil || len(p.Beats) == 0 {
		log.Printf("stream-sync: load track=%d provider=rekordbox step=analysis result=none error=%v", id, err)
		return
	}
	out := rbxAnalysisPath(id)
	binBytes := rbxEncodeAnalysis(p)
	var perfBytes []byte
	if replay && p.Complete {
		if perf, err := perfFromBlobs(t.BPM, p.TrackData, p.Beats, p.Overview); err == nil && validPerf(perf) {
			perfBytes = perf
		}
	}
	var sourceBytes []byte
	if source != (rbxFingerprint{}) {
		sourceBytes = source[:]
	}

	rbxCacheMu.Lock()
	if rbxAnalysisReady(id) || !rbxTrimAnalysisCacheLocked(id, int64(len(binBytes)+len(perfBytes)+len(sourceBytes))) {
		rbxCacheMu.Unlock()
		return
	}
	if os.MkdirAll(rbxAnalysisDir, 0o755) != nil || !rbxWritePublishedLocked(out, id, binBytes, perfBytes) {
		rbxCacheMu.Unlock()
		return
	}
	if len(sourceBytes) > 0 {
		_ = rbxWriteFileAtomic(out+".source", sourceBytes)
	}
	rbxNoteCacheTouchLocked(id)
	rbxTrimAnalysisCacheLocked(id, 0)
	rbxCacheMu.Unlock()

	hot := 0
	for _, cue := range a.Cues {
		if cue.HotCue > 0 {
			hot++
		}
	}
	log.Printf("stream-sync: load track=%d provider=rekordbox step=analysis result=ready rate=%d grid=%d cues=%d hot=%d overview=%d", id, t.SampleRate, len(p.Beats), len(a.Cues), hot, len(p.Overview))
}

func rbxPublishAnalysis(out string, p enginedb.Performance, bpm float64, replay bool) bool {
	binBytes := rbxEncodeAnalysis(p)
	var perfBytes []byte
	if replay && p.Complete {
		if perf, err := perfFromBlobs(bpm, p.TrackData, p.Beats, p.Overview); err == nil && validPerf(perf) {
			perfBytes = perf
		}
	}
	id := rbxAnalysisIDFromPath(out)
	if id > 0 || filepath.Clean(filepath.Dir(out)) == filepath.Clean(rbxAnalysisDir) {
		rbxCacheMu.Lock()
		defer rbxCacheMu.Unlock()
		if !rbxTrimAnalysisCacheLocked(id, int64(len(binBytes)+len(perfBytes))) {
			return false
		}
		if os.MkdirAll(rbxAnalysisDir, 0o755) != nil {
			return false
		}
		if !rbxWritePublishedLocked(out, id, binBytes, perfBytes) {
			return false
		}
		rbxTrimAnalysisCacheLocked(id, 0)
		return true
	}
	if os.MkdirAll(filepath.Dir(out), 0o755) != nil {
		return false
	}
	return rbxWritePerfAndBin(out, binBytes, perfBytes)
}

// rbxWritePerfAndBin publishes .bin only after its .perf landed: a .bin without the .perf
// Engine expects next to it is a half-published track. Engine can request OfflineAnalyzer
// even after reading PerformanceData.
func rbxWritePerfAndBin(out string, binBytes, perfBytes []byte) bool {
	if len(perfBytes) > 0 {
		if err := savePerf(out, perfBytes); err != nil {
			// savePerf removed its own temp file; nothing of this publication is on disk.
			log.Printf("stream-sync: rekordbox analysis %s not published: %v", filepath.Base(out), err)
			return false
		}
	}
	if !rbxWriteFileAtomic(out, binBytes) {
		if len(perfBytes) > 0 {
			os.Remove(out + ".perf") // the .perf of a .bin that never landed
		}
		return false
	}
	return true
}

func rbxWriteFileAtomic(out string, b []byte) bool {
	tmp := out + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil || os.Rename(tmp, out) != nil {
		os.Remove(tmp)
		return false
	}
	return true
}

func rbxWriteCache(out string, b []byte) bool {
	cleanDir := filepath.Clean(rbxAnalysisDir)
	cleanOut := filepath.Clean(out)
	rel, err := filepath.Rel(cleanDir, cleanOut)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return rbxWriteFileAtomic(out, b)
	}
	slashRel := filepath.ToSlash(rel)
	if slashRel == "build" || slashRel == "rowmap" || slashRel == ".loading" {
		return rbxWriteFileAtomic(out, b)
	}
	var id int64
	if parsed, _, ok := rbxParseTrackFile(filepath.Base(cleanOut)); ok {
		id = parsed
	} else if strings.HasPrefix(slashRel, "names/") {
		if parsed, perr := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64); perr == nil && parsed > 0 {
			id = parsed
		}
	}
	rbxCacheMu.Lock()
	defer rbxCacheMu.Unlock()
	if !rbxTrimAnalysisCacheLocked(id, int64(len(b))) {
		return false
	}
	if os.MkdirAll(filepath.Dir(cleanOut), 0o755) != nil {
		return false
	}
	if !rbxWriteFileAtomic(cleanOut, b) {
		return false
	}
	if id > 0 {
		rbxNoteCacheTouchLocked(id)
	}
	rbxTrimAnalysisCacheLocked(id, 0)
	return true
}

func rbxCachedPerformance(b []byte) (p enginedb.Performance) {
	b, ok := bytes.CutPrefix(b, []byte(rbxAnalysisMagic))
	if !ok {
		return p
	}
	for _, blob := range []*[]byte{&p.TrackData, &p.Overview, &p.Beats, &p.QuickCues, &p.Loops} {
		if len(b) < 4 {
			return enginedb.Performance{}
		}
		n := binary.LittleEndian.Uint32(b)
		b = b[4:]
		if uint64(n) > uint64(len(b)) {
			return enginedb.Performance{}
		}
		*blob, b = b[:n], b[n:]
	}
	p.Complete = len(b) == 1 && b[0] == 1
	return p
}

// Refresh only the editable sections. The original audio header supplies the
// sample timeline again, so an AAC offset is never applied to an encoded grid.
func (g *tidalGateway) rbxRefresh(ctx context.Context, link rbxLink, ip string, id int64, tid uint32, rbPath string) {
	if ctx.Err() != nil {
		return
	}
	if _, running := rbxAnalysing.LoadOrStore(id, true); running {
		return
	}
	defer rbxAnalysing.Delete(id)
	out := rbxAnalysisPath(id)
	stamp, _ := os.ReadFile(out + ".source")
	var previous rbxFingerprint
	if len(stamp) == len(previous) {
		copy(previous[:], stamp)
	}
	a, next := rbxReadSourceEdits(link, tid, previous)
	gridChanged := !bytes.Equal(next[:sha256.Size], previous[:sha256.Size])
	cuesChanged := !bytes.Equal(next[sha256.Size:], previous[sha256.Size:])
	if ctx.Err() != nil || (!gridChanged && !cuesChanged) {
		return
	}
	if !gridChanged {
		a.Beats = nil
	}
	if !cuesChanged {
		a.Cues = nil
	}
	if rbPath == "" {
		var err error
		if rbPath, err = link.Path(tid); err != nil {
			return
		}
	}
	info, err := g.rbxRemoteHeader(ctx, ip, rbPath)
	if err != nil || ctx.Err() != nil || info.SampleRate <= 0 || info.Samples == 0 {
		return
	}
	var t rekordbox.Track
	rbxApplyHeader(&t, info)
	p, err := enginedb.EncodePerformance(t, &a)
	if err != nil {
		return
	}
	b, _ := os.ReadFile(out)
	cached := rbxCachedPerformance(b)
	if len(cached.TrackData) == 0 || len(cached.Beats) == 0 || ctx.Err() != nil {
		return
	}
	changed := (gridChanged && !bytes.Equal(cached.Beats, p.Beats)) ||
		(cuesChanged && !bytes.Equal(cached.QuickCues, p.QuickCues))
	rbxCacheMu.Lock()
	defer rbxCacheMu.Unlock()
	if changed {
		if gridChanged {
			cached.Beats = p.Beats
		}
		if cuesChanged {
			cached.QuickCues = p.QuickCues
		}
		var bpm float64
		if len(a.Beats) > 0 {
			bpm = a.Beats[0].BPM
		}
		binBytes := rbxEncodeAnalysis(cached)
		var perfBytes []byte
		if gridChanged && cached.Complete {
			if perf, err := perfFromBlobs(bpm, cached.TrackData, cached.Beats, cached.Overview); err == nil && validPerf(perf) {
				perfBytes = perf
			}
		}
		need := int64(len(b)) + int64(len(binBytes)) + int64(len(perfBytes)) + int64(len(next))
		if !rbxTrimAnalysisCacheLocked(id, need) {
			return
		}
		// Keep the immediate predecessor for the hook's import comparison.
		if !rbxWriteFileAtomic(out+".previous", b) {
			return
		}
		if !rbxWritePublishedLocked(out, id, binBytes, perfBytes) {
			return
		}
		log.Printf("stream-sync: load track=%d provider=rekordbox step=analysis result=refreshed cues=%t grid=%t", id, cuesChanged, gridChanged)
	} else if !rbxTrimAnalysisCacheLocked(id, int64(len(next))) {
		return
	}
	if rbxWriteFileAtomic(out+".source", next[:]) {
		rbxNoteCacheTouchLocked(id)
		rbxTrimAnalysisCacheLocked(id, 0)
	}
}

// rbxPrefetch runs before publishing the page: Engine snapshots the analysed
// state while it ingests the list and may never read the row again at load.
// Bounded work on one dbserver session keeps slow or large libraries browseable.
func (g *tidalGateway) rbxPrefetch(ctx context.Context, ip string, targets []rbxPrefetchTarget) (ready bool) {
	if _, slot := rbxMedia(ip); slot != 0 || len(targets) == 0 {
		return false // keep the CDJ media load path as before
	}
	ctx, cancel := context.WithTimeout(ctx, rbxPrefetchBudget)
	defer cancel()
	var link rbxLink
	defer func() {
		if link != nil {
			link.Close()
			rbxSession.Unlock()
		}
	}()
	for i, target := range targets {
		if ctx.Err() != nil || i == 48 {
			break
		}
		if rbxAnalysisReady(target.id) {
			rbxTouchAnalysis(target.id)
			ready = true
			continue
		}
		if link == nil {
			if !rbxSession.TryLock() {
				break
			}
			var err error
			link, err = g.s.rbxDial(ctx, ip)
			if err != nil {
				rbxSession.Unlock()
				break
			}
			if _, ok := link.(interface {
				Analysis(uint32, string, string) ([]byte, error)
			}); !ok {
				break
			}
		}
		g.rbxPrefetchTrack(ctx, link, ip, target.id, target.tid)
		ready = rbxAnalysisReady(target.id) || ready
	}
	return ready
}

func (g *tidalGateway) rbxPrefetchTrack(ctx context.Context, link rbxLink, ip string, id int64, tid uint32) {
	rbPath, err := link.Path(tid)
	if err != nil {
		return
	}
	if _, ok := localCodecs[strings.ToLower(path.Ext(rbxPath(rbPath)))]; !ok {
		return
	}
	info, err := g.rbxRemoteHeader(ctx, ip, rbPath)
	if err != nil || info.SampleRate <= 0 || info.Samples == 0 {
		return
	}
	t, a, source := rbxReadAnalysis(link, tid, rbPath)
	rbxApplyHeader(&t, info)
	if ctx.Err() == nil {
		if _, running := rbxAnalysing.LoadOrStore(id, true); !running {
			rbxStoreAnalysis(id, t, a, source, true)
			rbxAnalysing.Delete(id)
		}
	}
}

func (g *tidalGateway) rbxPrefetchContinue(ctx context.Context, ip string, targets []rbxPrefetchTarget, extra []prolink.RekordboxTrack) {
	var check, marked time.Time
	active := func() bool {
		if ctx.Err() != nil {
			return false
		}
		if time.Now().Before(check) {
			return true
		}
		check = time.Now().Add(500 * time.Millisecond)
		return g.s.rekordboxAvailable(ip)
	}
	step := func(id int64, tid uint32) bool {
		if !active() {
			return false
		}
		// Yield between tracks: foreground listing and loading share this player session.
		for !rbxSession.TryLock() {
			select {
			case <-ctx.Done():
				return false
			case <-time.After(25 * time.Millisecond):
				if !active() {
					return false
				}
			}
		}
		ok := g.rbxPrefetchOne(ctx, ip, id, tid)
		rbxSession.Unlock()
		if !ok {
			return false
		}
		if ctx.Err() == nil && time.Since(marked) >= time.Minute && rbxAnalysisReady(id) {
			rbxMarkLoading()
			marked = time.Now()
		}
		return true
	}
	for _, target := range targets {
		if !step(target.id, target.tid) {
			return
		}
	}
	for _, row := range extra {
		if !active() {
			return
		}
		id := g.addTrack(rbxTrackRef(ip, 0, row))
		if id == 0 {
			continue
		}
		if !step(id, row.ID) {
			return
		}
	}
}

// The playback manifest is the load boundary. Refresh there once per request,
// without repeating dbserver reads for the audio's Range requests.
func (g *tidalGateway) rbxRefreshLoad(ctx context.Context, id int64) {
	ip, tid, ok := g.rekordboxLoaded("streaming://TIDAL/Track/" + strconv.FormatInt(id, 10))
	if _, slot := rbxMedia(ip); !ok || slot != 0 || !rbxAnalysisReady(id) {
		return
	}
	rbxTouchAnalysis(id)
	rbxMarkLoading()
	ctx, cancel := context.WithTimeout(ctx, rbxPrefetchBudget)
	defer cancel()
	for !rbxSession.TryLock() {
		select {
		case <-ctx.Done():
			return
		case <-time.After(10 * time.Millisecond):
		}
	}
	defer rbxSession.Unlock()
	link, err := g.s.rbxDial(ctx, ip)
	if err == nil {
		defer link.Close()
		g.rbxRefresh(ctx, link, ip, id, tid, "")
	}
}

// rbxPrefetchOne owns one bounded session. The caller holds rbxSession.
func (g *tidalGateway) rbxPrefetchOne(ctx context.Context, ip string, id int64, tid uint32) bool {
	ctx, cancel := context.WithTimeout(ctx, rbxPrefetchBudget)
	defer cancel()
	link, err := g.s.rbxDial(ctx, ip)
	if err != nil {
		return false
	}
	defer link.Close()
	if _, ok := link.(interface {
		Analysis(uint32, string, string) ([]byte, error)
	}); !ok {
		return false
	}
	if rbxAnalysisReady(id) {
		g.rbxRefresh(ctx, link, ip, id, tid, "")
	} else {
		g.rbxPrefetchTrack(ctx, link, ip, id, tid)
	}
	return true
}

func (g *tidalGateway) rbxRemoteHeader(ctx context.Context, ip, rbPath string) (compat.AudioInfo, error) {
	p := rbxPath(rbPath)
	if file, _ := g.s.rbxShareFile(rbPath); file != "" {
		return compat.AudioHeader(file)
	}
	// Try the computer's Pro DJ Link export without starting a staged copy.
	c := rbxNFS(net.ParseIP(ip))
	nfsCtx, cancel := context.WithTimeout(ctx, 350*time.Millisecond)
	defer cancel()
	for want := uint32(32 << 10); want <= 2<<20; want *= 4 {
		b, file, err := c.FetchPrefix(nfsCtx, rbxExport, p, want)
		if err != nil {
			break
		}
		info, err := rbxParsePrefix(p, b, int64(file.Size))
		// FLAC's STREAMINFO already gives both values even if the prefix
		// ends before a later metadata block after the cover art.
		if want < file.Size && info.Format == "flac" && info.SampleRate > 0 && info.Samples > 0 {
			return info, nil
		}
		if err == nil || want >= file.Size {
			return info, err
		}
	}
	remote := g.rbxFindSMB(ctx, rbPath)
	if remote == nil {
		return compat.AudioInfo{}, nil
	}
	smb, err := smbclient.Dial(ctx, remote.mount.smbURL(), remote.mount.Username, remote.mount.Password, nil)
	if err != nil {
		return compat.AudioInfo{}, err
	}
	defer smb.Close()
	f, err := smb.Share.Open(remote.path)
	if err != nil {
		return compat.AudioInfo{}, err
	}
	defer f.Close()
	var limit int64 = 32 << 10
	if compat.IsMP4AudioPath(p) {
		limit = 512 << 10
	}
	b, err := io.ReadAll(io.LimitReader(f, limit))
	if err != nil {
		return compat.AudioInfo{}, err
	}
	return rbxParsePrefix(p, b, remote.info.Size())
}

// rbxTrackFacts reads a track's metadata rows (kind 4 title, 7 artist, 2 album, 0xb
// length in seconds, 0xd tempo times 100, 0xf key).
func rbxTrackFacts(rows []prolink.RekordboxItem, id uint32, rbPath string) rekordbox.Track {
	t := rekordbox.Track{ID: id, Path: rbPath, Title: path.Base(rbxPath(rbPath))}
	for _, it := range rows {
		switch it.Kind & 0xff {
		case 4:
			t.Title = it.Label
		case 7:
			t.Artist = it.Label
		case 2:
			t.Album = it.Label
		case 0xb:
			t.Duration = float64(it.ID)
		case 0xd:
			t.BPM = float64(it.ID) / 100
		case 0xf:
			t.Key = it.Label
		}
	}
	return t
}

const rbxHeadBytes = 512 << 10

// rbxHeader takes the sample rate and length from the file's header: its first bytes
// (waited for while a copy runs), in a file of the real size so the header reads whole.
// Cover art before the audio (a FLAC PICTURE block, an MP3's ID3 tag) can be megabytes, so
// a header that does not read whole is read again from four times as many bytes.
func rbxHeader(file string, t *rekordbox.Track) {
	for want := int64(rbxHeadBytes); ; want *= 4 {
		info, size, err := rbxHead(file, want)
		if err == nil && info.SampleRate > 0 {
			rbxApplyHeader(t, info)
			return
		}
		if size <= 0 || want >= size {
			return
		}
	}
}

func rbxApplyHeader(t *rekordbox.Track, info compat.AudioInfo) {
	t.SampleRate, t.StartOffsetSamples = info.SampleRate, info.RekordboxOffset()
	if info.Duration > 0 {
		t.Duration = info.Duration
	}
	if info.Samples > 0 {
		t.SampleCount = info.Samples
	}
}

// rbxHead reads the header of file from its first want bytes.
func rbxHead(file string, want int64) (compat.AudioInfo, int64, error) {
	size := int64(0)
	src := file
	if cp := rbxRunning(file); cp != nil {
		size, src = cp.size, cp.tmp
		want = min(size, want)
		deadline := time.Now().Add(rbxProbeTime * 5)
		cp.mu.Lock()
		for cp.got < want && !cp.done && time.Now().Before(deadline) {
			cp.mu.Unlock()
			time.Sleep(50 * time.Millisecond)
			cp.mu.Lock()
		}
		cp.mu.Unlock()
	} else if st, err := os.Stat(file); err == nil {
		size = st.Size()
	}
	f, err := os.Open(src)
	if err != nil {
		if f, err = os.Open(file); err != nil {
			return compat.AudioInfo{}, size, err
		}
	}
	head := make([]byte, min(size, want))
	n, _ := f.ReadAt(head, 0)
	f.Close()
	info, err := rbxParsePrefix(file, head[:n], size)
	return info, size, err
}

func rbxParsePrefix(file string, head []byte, size int64) (compat.AudioInfo, error) {
	if compat.IsMP4AudioPath(file) {
		return compat.MP4AudioHeaderPrefix(bytes.NewReader(head), size)
	}
	tmp, err := os.CreateTemp("", "rbx-head-*"+filepath.Ext(file))
	if err != nil {
		return compat.AudioInfo{}, err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(head)
	if err == nil {
		err = tmp.Truncate(size)
	}
	tmp.Close()
	if err != nil {
		return compat.AudioInfo{}, err
	}
	return compat.AudioHeader(tmp.Name())
}

// rbxAnalysis is the track's rekordbox analysis over dbserver. rekordbox 7 answers 0x2c04
// with the tag's sections, each behind its little-endian length (padded; the section's own
// length cuts it), read as one analysis file; it has no PQTZ there (status 50), so the grid
// comes from 0x2204 (live probe, rbx-probe mac-run-4).
func rbxAnalysis(link rbxLink, id uint32) *rekordbox.Analysis {
	a, _ := rbxAnalysisWithSource(link, id)
	return a
}

func rbxAnalysisWithSource(link rbxLink, id uint32) (*rekordbox.Analysis, rbxFingerprint) {
	if m, ok := link.(interface {
		AnalysisOf(uint32) *rekordbox.Analysis
	}); ok {
		return m.AnalysisOf(id), rbxFingerprint{} // a player's medium: its ANLZ files
	}
	a := &rekordbox.Analysis{}
	l, ok := link.(interface {
		Analysis(uint32, string, string) ([]byte, error)
	})
	if !ok {
		return a, rbxFingerprint{}
	}
	for _, tf := range [][2]string{{"PQTZ", "DAT"}, {"PCO2", "EXT"}, {"PCOB", "DAT"}, {"PWV7", "2EX"}, {"PWV5", "EXT"}, {"PWAV", "DAT"}} {
		b, err := l.Analysis(id, tf[0], tf[1])
		if err != nil {
			continue
		}
		file := make([]byte, 28, 28+len(b))
		copy(file, "PMAI")
		binary.BigEndian.PutUint32(file[4:], 28)
		for len(b) >= 4+12 {
			n := uint64(binary.LittleEndian.Uint32(b))
			s := b[4:]
			if n > uint64(len(s)) {
				break
			}
			if own := uint64(binary.BigEndian.Uint32(s[8:])); own <= n {
				file = append(file, s[:own]...)
			}
			b = s[n:]
		}
		if len(file) == 28 {
			continue
		}
		binary.BigEndian.PutUint32(file[8:], uint32(len(file)))
		if s, err := rekordbox.ParseAnalysis(file); err == nil {
			a.Merge(s)
		}
	}
	edits, source := rbxReadSourceEdits(link, id, rbxFingerprint{})
	if len(a.Beats) == 0 {
		a.Beats = edits.Beats
	}
	// rekordbox 7 sends its PCO2 sections empty: the cues come only as the cue list.
	if len(a.Cues) == 0 {
		a.Merge(&rekordbox.Analysis{Cues: edits.Cues})
	}
	return a, source
}

type rbxFingerprint [2 * sha256.Size]byte

// Only successful, valid responses replace a field's previous fingerprint.
func rbxReadSourceEdits(link rbxLink, id uint32, source rbxFingerprint) (a rekordbox.Analysis, next rbxFingerprint) {
	next = source
	if l, ok := link.(interface{ BeatGrid(uint32) ([]byte, error) }); ok {
		if b, err := l.BeatGrid(id); err == nil && len(b) >= 36 && (len(b)-20)%16 == 0 {
			beats := rbxBeatGrid(b)
			if beats[0].BPM > 0 && beats[0].BPM < 499.5 {
				a.Beats = beats
				h := sha256.Sum256(b)
				copy(next[:sha256.Size], h[:])
			}
		}
	}
	if l, ok := link.(interface{ CuesExtended(uint32) ([]byte, error) }); ok {
		if b, err := l.CuesExtended(id); err == nil {
			if cues, valid := rbxParseCueList(b); valid {
				a.Cues = cues
				h := sha256.Sum256(b)
				copy(next[sha256.Size:], h[:])
			}
		}
	}
	return a, next
}

// rbxCueList reads 0x2b04's cues as the PCO2 entries of an export give them: per entry
// its little-endian size, the hot cue (0 a memory cue) at 4, 1 cue / 2 loop at 6, start
// and end in ms at 12 and 16, colour ID at 0x22, then the comment's size at 0x48 and its
// UTF-16LE text, the colour code and RGB after it (beat-link's CueList).
func rbxCueList(b []byte) []rekordbox.Cue {
	cues, _ := rbxParseCueList(b)
	return cues
}

func rbxParseCueList(b []byte) ([]rekordbox.Cue, bool) {
	var cues []rekordbox.Cue
	for len(b) >= 0x24 {
		n := int(binary.LittleEndian.Uint32(b))
		if n < 0x24 || n > len(b) {
			break
		}
		e := b[:n]
		b = b[n:]
		if e[6] == 0 && e[4] == 0 {
			continue
		}
		c := rekordbox.Cue{HotCue: uint32(e[4]), Loop: e[6] == 2, TimeMS: binary.LittleEndian.Uint32(e[12:]), EndMS: binary.LittleEndian.Uint32(e[16:]), ColorID: e[0x22], Extended: true}
		if c.TimeMS == 0xffffffff || c.Loop && c.EndMS == 0xffffffff {
			continue
		}
		if n > 0x49 {
			cs := int(binary.LittleEndian.Uint16(e[0x48:]))
			if cs >= 2 && 0x4a+cs <= n {
				u := make([]uint16, (cs-2)/2)
				for i := range u {
					u[i] = binary.LittleEndian.Uint16(e[0x4a+2*i:])
				}
				c.Name = string(utf16.Decode(u))
			}
			if q := 0x4e + cs; q+4 <= n {
				c.ColorCode = e[q]
				c.Color = [4]byte{255, e[q+1], e[q+2], e[q+3]}
			}
		}
		cues = append(cues, c)
	}
	return cues, len(b) == 0
}

// rbxBeatGrid reads 0x2204's grid: 20 bytes, then per beat 16 (little-endian beat in the
// bar, tempo times 100, time in ms).
func rbxBeatGrid(b []byte) []rekordbox.Beat {
	var beats []rekordbox.Beat
	for p := 20; p+16 <= len(b); p += 16 {
		beats = append(beats, rekordbox.Beat{Number: binary.LittleEndian.Uint16(b[p:]), BPM: float64(binary.LittleEndian.Uint16(b[p+2:])) / 100, TimeMS: binary.LittleEndian.Uint32(b[p+4:])})
	}
	return beats
}
