package bridge

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"log"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/Cd1s/EngineX-OS/pkg/compat"
	"github.com/Cd1s/EngineX-OS/pkg/rbstate"
	"github.com/Cd1s/EngineX-OS/pkg/rekordbox"
)

const CueQuiet = 5 * time.Second

var errNotQuiet = errors.New("writeback: m.db changed while it was read")
var cueEjectingDir = "/run"

// cueEjecting: the Eject's own pass is due on mount (the edisksd hook's flag).
func (w *CueWatcher) cueEjecting(mount string) bool {
	dir := w.ejectDir
	if dir == "" {
		dir = cueEjectingDir
	}
	h := fnv.New64a()
	_, _ = h.Write([]byte(mount))
	_, err := os.Lstat(filepath.Join(dir, fmt.Sprintf("enginex-rb-ejected-%016x", h.Sum64())))
	return err == nil
}

// The Eject's write-back skips a stick in sync (#321; right deck, 2026-11-30: the pass and the
// rb-bridge start before the unmount let Engine open the library again, and the Eject failed).
// After each pass the watcher leaves, for the edisksd hook, the m.db commit identity and the
// snapshot file its session last found in sync, while they are still what the stick holds, and
// removes the line otherwise. At an Eject the hook compares them with the stick
// (edisksd_hook.c cues_in_sync): a stick Engine has not written since needs no pass, and its
// unmount follows Engine's release at once.
const defaultCueInSyncDir = "/run/enginex"

// A stick no pass has seen yet gets one this long after it is first watched, unless an edit's
// pass comes first: it writes back what an earlier session left and records the stick in sync, so
// its first Eject runs no pass either (the deck's 6,013-track stick took 693 ms at its Eject).
const cueBaselineDelay = 20 * time.Second

var (
	cueInSyncMu  sync.RWMutex
	cueInSyncDir = defaultCueInSyncDir
)

// SetCueInSyncDirForTest redirects the in-sync lines to dir and returns the restore function.
func SetCueInSyncDirForTest(dir string) func() {
	cueInSyncMu.Lock()
	old := cueInSyncDir
	cueInSyncDir = dir
	cueInSyncMu.Unlock()
	return func() { SetCueInSyncDirForTest(old) }
}

func cueInSyncRoot() string {
	cueInSyncMu.RLock()
	defer cueInSyncMu.RUnlock()
	if cueInSyncDir == defaultCueInSyncDir && testing.Testing() {
		return filepath.Join(os.TempDir(), fmt.Sprintf("enginex-rb-in-sync-test-%d", os.Getpid()))
	}
	return cueInSyncDir
}

// cueInSyncPath is where the hook looks for mount's line: FNV-1a 64 of the mount path.
func cueInSyncPath(mount string) string {
	h := fnv.New64a()
	_, _ = h.Write([]byte(mount))
	return filepath.Join(cueInSyncRoot(), fmt.Sprintf("rb-cues-in-sync-%016x", h.Sum64()))
}

// cueInSyncLine is the line edisksd_hook.c cues_in_sync parses: keep the two in step.
func cueInSyncLine(mdb mdbCommitIdent, snap fileIdent) string {
	return fmt.Sprintf("enginex-cues-in-sync v1 mdb %d %d %d %d %d %d snap %d %d %d %d\n",
		mdb.file.dev, mdb.file.ino, mdb.file.size, mdb.file.mtimeNS, mdb.changeCounter, mdb.versionValid,
		snap.dev, snap.ino, snap.size, snap.mtimeNS)
}

// publishInSync writes mount's in-sync line when s last found the stick in sync and the stick still
// holds that m.db and snapshot, and removes the line otherwise.
func publishInSync(mount string, s *CueSession) {
	path := cueInSyncPath(mount)
	if mdb, snap, ok := s.cleanScan(); ok {
		dir := filepath.Join(mount, "Engine Library", "Database2")
		cur, curOK := readMDBCommitIdent(dir)
		curSnap, snapOK := statIdent(filepath.Join(dir, rbstate.SnapshotName))
		if curOK && snapOK && cur == mdb && curSnap == snap && writeInSyncLine(path, cueInSyncLine(mdb, snap)) == nil {
			return
		}
	}
	_ = os.Remove(path)
}

func writeInSyncLine(path, line string) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	_, err = f.WriteString(line)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, path)
	}
	if err != nil {
		_ = os.Remove(tmp)
	}
	return err
}

func (w *CueWatcher) baselineDelay() time.Duration {
	if w.baseline > 0 {
		return w.baseline
	}
	return cueBaselineDelay
}

const (
	cueWatcherDefaultFallback  = 15 * time.Second
	cueWatcherDefaultReadiness = 60 * time.Second
)

type mountEntry struct {
	path string
	id   string
}

// CueWatcher writes a deck's cue edits back to the rekordbox sticks under a media root by
// itself, a quiet period after Engine's last write to a stick's m.db (#321).
type CueWatcher struct {
	quiet, retry time.Duration
	baseline     time.Duration // first pass of a stick no edit has triggered yet; 0: cueBaselineDelay
	// poll is how often active sticks' m.db are looked at: stopped when 0 rekordbox sticks
	// are mounted on Linux where /proc/self/mountinfo notifies mount/unmount via EPOLLPRI.
	poll            time.Duration
	rescanFallback  time.Duration
	readinessWindow time.Duration
	mediaRoot       string
	ejectDir        string
	mounts          func() []string
	mountsInfo      func() []mountEntry
	pass            func(context.Context, string, WriteBackOptions) (WriteBackResult, error)
	useMountWatch   bool
	mountEvents     <-chan struct{}
	wakeOnce        sync.Once
	wakeCh          chan struct{}
	mu              sync.Mutex
	sticks          map[string]*cueStick
	otherMounts     int
	pendingReady    map[string]time.Time
	settledOther    map[string]bool
}

type cueStick struct {
	identity  string
	viewUUID  string
	session   CueSession
	events    atomic.Uint64 // changes of m.db seen: a pass that saw one during its read is dropped
	state     string        // quietState at the last poll
	due       time.Time     // when the next pass starts; zero: none is due
	running   chan struct{} // closed when the pass in progress ends
	cancel    context.CancelFunc
	clearOnce sync.Once
}

func (st *cueStick) clearKeys() {
	if st == nil {
		return
	}
	st.clearOnce.Do(func() {
		st.session.keys.Clear()
	})
}

func NewCueWatcher(mediaRoot string) *CueWatcher {
	return &CueWatcher{
		quiet:           CueQuiet,
		retry:           15 * time.Second,
		poll:            time.Second,
		rescanFallback:  cueWatcherDefaultFallback,
		readinessWindow: cueWatcherDefaultReadiness,
		mediaRoot:       mediaRoot,
		ejectDir:        cueEjectingDir,
		useMountWatch:   true,
		pass:            WriteBackCues,
		mounts:          func() []string { return mediaMounts(mediaRoot) },
	}
}

func (w *CueWatcher) fallbackInterval() time.Duration {
	if w.rescanFallback > 0 {
		return w.rescanFallback
	}
	return cueWatcherDefaultFallback
}

func (w *CueWatcher) readinessDuration() time.Duration {
	if w.readinessWindow > 0 {
		return w.readinessWindow
	}
	fb := w.fallbackInterval()
	if fb < cueWatcherDefaultFallback {
		return min(cueWatcherDefaultReadiness, 8*fb)
	}
	return cueWatcherDefaultReadiness
}

func (w *CueWatcher) notifyCh() chan struct{} {
	w.wakeOnce.Do(func() {
		w.wakeCh = make(chan struct{}, 1)
	})
	return w.wakeCh
}

// Notify wakes the watcher to rescan mounted volumes for newly eligible exports or replacements.
func (w *CueWatcher) Notify() {
	select {
	case w.notifyCh() <- struct{}{}:
	default:
	}
}

func dirStatIdent(path string) string {
	st, err := os.Stat(path)
	if err != nil {
		return ""
	}
	var dev, ino uint64
	if sys, ok := st.Sys().(*syscall.Stat_t); ok && sys != nil {
		dev = uint64(sys.Dev)
		ino = uint64(sys.Ino)
	}
	return fmt.Sprintf("dev:%x:%x", dev, ino)
}

func viewUUID(mount string) string {
	h, err := rbstate.ReadHeader(filepath.Join(mount, "Engine Library", "Database2"))
	if err != nil {
		return ""
	}
	return h.LibraryUUID
}

func (w *CueWatcher) listMounts() []mountEntry {
	if w.mountsInfo != nil {
		return w.mountsInfo()
	}
	if w.mounts != nil {
		raw := w.mounts()
		out := make([]mountEntry, 0, len(raw))
		for _, m := range raw {
			out = append(out, mountEntry{path: m, id: dirStatIdent(m)})
		}
		return out
	}
	if w.mediaRoot != "" {
		return mediaMountEntries(w.mediaRoot)
	}
	return nil
}

func (w *CueWatcher) lookupStickIdentity(mount string) (identity string, view string, found bool) {
	for _, ent := range w.listMounts() {
		if ent.path == mount {
			view = viewUUID(mount)
			return ent.id + "\x00" + view, view, true
		}
	}
	view = viewUUID(mount)
	return dirStatIdent(mount) + "\x00" + view, view, false
}

const cueWatcherSettleBatch = 256

func rekordboxStick(mount string) bool {
	r, err := compat.NewResolver(mount)
	if err != nil {
		return false
	}
	files, err := FindSources(r, mount)
	return err == nil && len(files) > 0
}

func needsInitialSettle(mount string) bool {
	dbDir := filepath.Join(mount, "Engine Library", "Database2")
	head, err := rbstate.ReadHeader(dbDir)
	if err != nil || !head.Pending.None() || head.AllSettled || head.DjayOneLibrary {
		return false
	}
	snap, err := rbstate.Load(dbDir)
	if err != nil || !snap.Header.Pending.None() {
		return false
	}
	for _, tr := range snap.Tracks {
		if !tr.Native && tr.Synced == nil && tr.EngineID > snap.Header.SettleCursor {
			return true
		}
	}
	return false
}

func quietState(mount string) string {
	dir := filepath.Join(mount, "Engine Library", "Database2")
	var b strings.Builder
	for _, n := range []string{"m.db", "m.db-journal", "m.db-wal"} {
		if st, err := os.Stat(filepath.Join(dir, n)); err == nil {
			fmt.Fprintf(&b, "%s:%d:%d;", n, st.Size(), st.ModTime().UnixNano())
		}
	}
	return b.String()
}

func journalBusy(mount string) bool {
	st, err := os.Stat(filepath.Join(mount, "Engine Library", "Database2", "m.db-journal"))
	return err == nil && st.Size() > 0
}

func isStockEngineMount(mount string) bool {
	st, err := os.Stat(filepath.Join(mount, "Engine Library", "Database2"))
	if err != nil || !st.IsDir() {
		return false
	}
	for _, name := range []string{"PIONEER", ".PIONEER", "pioneer", ".pioneer"} {
		if _, err := os.Stat(filepath.Join(mount, name)); err == nil || !errors.Is(err, os.ErrNotExist) {
			return false
		}
	}
	return true
}

// rescan watches the rekordbox sticks mounted now (cleaning what a cut pass left on each new
// one) and forgets any gone or mount/view-replaced stick. Unresolved non-stock mounts get a
// finite readiness window keyed by mount identity before fallback rescans stop permanently.
func (w *CueWatcher) rescan() {
	type otherEntry struct {
		key   string
		stock bool
	}
	now := map[string]string{}
	views := map[string]string{}
	var others []otherEntry
	for _, ent := range w.listMounts() {
		if rekordboxStick(ent.path) {
			vu := viewUUID(ent.path)
			now[ent.path] = ent.id + "\x00" + vu
			views[ent.path] = vu
		} else {
			others = append(others, otherEntry{
				key:   ent.path + "\x00" + ent.id,
				stock: isStockEngineMount(ent.path),
			})
		}
	}
	w.forget(now)
	nowTime := time.Now()
	win := w.readinessDuration()
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(others) > 0 || len(w.pendingReady) > 0 || len(w.settledOther) > 0 {
		if w.pendingReady == nil {
			w.pendingReady = map[string]time.Time{}
		}
		if w.settledOther == nil {
			w.settledOther = map[string]bool{}
		}
		seenOther := make(map[string]bool, len(others))
		pendingCount := 0
		for _, o := range others {
			seenOther[o.key] = true
			if o.stock {
				w.settledOther[o.key] = true
				delete(w.pendingReady, o.key)
				continue
			}
			if w.settledOther[o.key] {
				continue
			}
			deadline, ok := w.pendingReady[o.key]
			if !ok {
				w.pendingReady[o.key] = nowTime.Add(win)
				pendingCount++
				continue
			}
			if !nowTime.Before(deadline) {
				delete(w.pendingReady, o.key)
				w.settledOther[o.key] = true
				continue
			}
			pendingCount++
		}
		for k := range w.pendingReady {
			if !seenOther[k] {
				delete(w.pendingReady, k)
			}
		}
		for k := range w.settledOther {
			if !seenOther[k] {
				delete(w.settledOther, k)
			}
		}
		w.otherMounts = pendingCount
		if len(w.pendingReady) == 0 {
			w.pendingReady = nil
		}
		if len(w.settledOther) == 0 {
			w.settledOther = nil
		}
	} else {
		w.otherMounts = 0
	}
	if len(now) > 0 && w.sticks == nil {
		w.sticks = map[string]*cueStick{}
	}
	for mount, id := range now {
		if w.sticks[mount] == nil {
			// A new session vouches for nothing yet; its first pass (cueBaselineDelay) does.
			_ = os.Remove(cueInSyncPath(mount))
			due := time.Now().Add(w.baselineDelay())
			if needsInitialSettle(mount) {
				due = time.Now().Add(w.quiet)
			}
			w.sticks[mount] = &cueStick{
				identity: id,
				viewUUID: views[mount],
				session:  CueSession{keys: newKeyCache()},
				state:    quietState(mount),
				due:      due,
			}
			keys := w.sticks[mount].session.keys
			go func(mount string, keys *rekordbox.KeyCache) {
				if n := CleanWriteBackLeftoversWithKeys(mount, keys); n > 0 {
					log.Printf("rb-bridge: removed %d temporary files a cut write-back left on %s", n, mount)
				}
			}(mount, keys)
		}
	}
}

// forget stops watching the sticks keep does not match by mount path and mount/view identity.
func (w *CueWatcher) forget(keep map[string]string) {
	type forgotten struct {
		mount string
		stick *cueStick
		done  <-chan struct{}
	}
	var gone []forgotten
	emptyAfterForget := false
	w.mu.Lock()
	for mount, st := range w.sticks {
		wantID, ok := keep[mount]
		if !ok || st.identity != wantID {
			if st.cancel != nil {
				st.cancel()
			}
			delete(w.sticks, mount)
			gone = append(gone, forgotten{mount: mount, stick: st, done: st.running})
		}
	}
	if len(gone) > 0 && len(w.sticks) == 0 {
		w.sticks = nil
		emptyAfterForget = true
	}
	w.mu.Unlock()
	for _, item := range gone {
		if item.done != nil {
			<-item.done
		}
		item.stick.clearKeys()
		_ = os.Remove(cueInSyncPath(item.mount))
	}
	if emptyAfterForget {
		debug.FreeOSMemory()
	}
}

// tick notes each m.db change, and starts the passes that are due.
func (w *CueWatcher) tick(ctx context.Context, now time.Time) {
	w.mu.Lock()
	needRescan := false
	for mount, st := range w.sticks {
		if viewUUID(mount) != st.viewUUID {
			needRescan = true
			continue
		}
		if state := quietState(mount); state != st.state {
			st.state = state
			st.events.Add(1)
			st.due = now.Add(w.quiet)
		}
		if st.running == nil && !st.due.IsZero() && !st.due.After(now) {
			st.due = time.Time{}
			pctx, cancel := context.WithCancel(ctx)
			st.running, st.cancel = make(chan struct{}), cancel
			go w.run(pctx, mount, st, st.running)
		}
	}
	w.mu.Unlock()
	if needRescan {
		w.Notify()
	}
}

func (w *CueWatcher) run(ctx context.Context, mount string, st *cueStick, done chan struct{}) {
	retry := w.cueEjecting(mount) || journalBusy(mount)
	var moreSettle bool
	if !retry {
		ev0, q0 := st.events.Load(), quietState(mount)
		res, err := w.pass(ctx, mount, WriteBackOptions{Session: &st.session, SettleBatch: cueWatcherSettleBatch, Settled: func() error {
			time.Sleep(100 * time.Millisecond)
			if w.cueEjecting(mount) {
				return errVolumeBusy
			}
			if st.events.Load() != ev0 || quietState(mount) != q0 {
				return errNotQuiet
			}
			return nil
		}})
		moreSettle = err == nil && res.PendingSettle > 0
		publishInSync(mount, &st.session)
		switch {
		case err == nil, ctx.Err() != nil, errors.Is(err, errUnownedClusters):
		case errors.Is(err, errNotQuiet):
			retry = true
			log.Printf("rb-bridge: cue write-back on %s dropped: Engine wrote m.db while it was read", mount)
		case errors.Is(err, errVolumeBusy), errors.Is(err, errConverting):
			retry = true
		default:
			log.Printf("rb-bridge: cue write-back on %s: %v", mount, err)
		}
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	close(done)
	if st.running == done {
		st.running, st.cancel = nil, nil
	}
	if moreSettle && st.due.IsZero() {
		st.due = time.Now().Add(w.quiet)
	} else if retry && st.due.IsZero() {
		st.due = time.Now().Add(w.retry)
	}
}

// exclusive runs a pass of its own on mount, with the stick's session and keys, once any
// active watcher pass (cancelled) or replaced stick identity has ended.
func (w *CueWatcher) exclusive(ctx context.Context, mount string, opts WriteBackOptions) (WriteBackResult, error) {
	for {
		curID, curView, knownMount := w.lookupStickIdentity(mount)
		w.mu.Lock()
		st := w.sticks[mount]
		if st != nil && ((knownMount && st.identity != curID) || curView != st.viewUUID) {
			if st.cancel != nil {
				st.cancel()
			}
			delete(w.sticks, mount)
			done := st.running
			w.mu.Unlock()
			if done != nil {
				<-done
			}
			st.clearKeys()
			w.Notify()
			continue
		}
		if st == nil {
			w.mu.Unlock()
			res, err := w.pass(ctx, mount, opts)
			publishInSync(mount, opts.Session)
			if !opts.OnEject && rekordboxStick(mount) {
				w.Notify()
			}
			return res, err
		}
		done := st.running
		if done == nil {
			done = make(chan struct{})
			st.running, st.due = done, time.Time{}
			w.mu.Unlock()
			opts.Session = &st.session
			res, err := w.pass(ctx, mount, opts)
			publishInSync(mount, opts.Session)
			w.mu.Lock()
			close(done)
			if st.running == done {
				st.running = nil
			}
			w.mu.Unlock()
			return res, err
		}
		if st.cancel != nil {
			st.cancel()
		}
		w.mu.Unlock()
		select {
		case <-done:
		case <-ctx.Done():
			return WriteBackResult{}, ctx.Err()
		}
	}
}

// Final is the Eject's pass.
func (w *CueWatcher) Final(ctx context.Context, mount string) (WriteBackResult, error) {
	return w.exclusive(ctx, mount, WriteBackOptions{OnEject: true})
}

func (w *CueWatcher) Pass(ctx context.Context, mount string) (WriteBackResult, error) {
	return w.exclusive(ctx, mount, WriteBackOptions{})
}

func (w *CueWatcher) hasSticks() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.sticks) > 0
}

func (w *CueWatcher) hasOtherMounts() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.otherMounts > 0
}

func (w *CueWatcher) Run(ctx context.Context) error {
	wakeCh := w.notifyCh()
	evCh := w.mountEvents
	stopWatch := func() {}
	if evCh == nil && w.useMountWatch {
		evCh, stopWatch = watchMountChanges(ctx)
	}
	defer stopWatch()
	defer w.forget(nil)

	fbInterval := w.fallbackInterval()

	var ticker, fbTicker *time.Ticker
	var tickC, fbC <-chan time.Time
	syncTicker := func() {
		needTick := evCh == nil || w.hasSticks()
		if needTick && ticker == nil {
			ticker = time.NewTicker(w.poll)
			tickC = ticker.C
		} else if !needTick && ticker != nil {
			ticker.Stop()
			ticker = nil
			tickC = nil
		}
		needFallback := evCh != nil && w.hasOtherMounts()
		if needFallback && fbTicker == nil {
			fbTicker = time.NewTicker(fbInterval)
			fbC = fbTicker.C
		} else if !needFallback && fbTicker != nil {
			fbTicker.Stop()
			fbTicker = nil
			fbC = nil
		}
	}
	defer func() {
		if ticker != nil {
			ticker.Stop()
		}
		if fbTicker != nil {
			fbTicker.Stop()
		}
	}()

	w.rescan()
	if w.hasSticks() {
		w.tick(ctx, time.Now())
	}
	syncTicker()

	for {
		select {
		case <-ctx.Done():
			return nil
		case _, ok := <-evCh:
			if !ok {
				evCh = nil
				syncTicker()
				continue
			}
			w.rescan()
			if w.hasSticks() {
				w.tick(ctx, time.Now())
			}
			syncTicker()
		case <-wakeCh:
			w.rescan()
			if w.hasSticks() {
				w.tick(ctx, time.Now())
			}
			syncTicker()
		case <-fbC:
			w.rescan()
			if w.hasSticks() {
				w.tick(ctx, time.Now())
			}
			syncTicker()
		case now := <-tickC:
			if evCh == nil {
				w.rescan()
			}
			w.tick(ctx, now)
			syncTicker()
		}
	}
}

// mediaMountEntries lists active read-write mounts right under root with kernel/stat identity.
func mediaMountEntries(root string) []mountEntry {
	b, _ := os.ReadFile("/proc/self/mountinfo")
	cleanRoot := filepath.Clean(root)
	var order []string
	byPath := map[string]mountEntry{}
	for _, line := range strings.Split(string(b), "\n") {
		f := strings.Fields(line)
		if len(f) < 6 || !slices.Contains(strings.Split(f[5], ","), "rw") {
			continue
		}
		mount := unescapeMountinfo(f[4])
		if filepath.Dir(mount) != cleanRoot {
			continue
		}
		if _, seen := byPath[mount]; !seen {
			order = append(order, mount)
		}
		byPath[mount] = mountEntry{
			path: mount,
			id:   fmt.Sprintf("mid:%s:%s:%s:%s", f[0], f[2], f[3], dirStatIdent(mount)),
		}
	}
	out := make([]mountEntry, 0, len(order))
	for _, m := range order {
		out = append(out, byPath[m])
	}
	return out
}

// mediaMounts lists the read-write mounts right under root.
func mediaMounts(root string) []string {
	entries := mediaMountEntries(root)
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		out = append(out, e.path)
	}
	return out
}

func unescapeMountinfo(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) && s[i+1] >= '0' && s[i+1] <= '3' {
			b.WriteByte((s[i+1]-'0')<<6 | (s[i+2]-'0')<<3 | (s[i+3] - '0'))
			i += 3
			continue
		}
		b.WriteByte(s[i])
	}
	return b.String()
}
