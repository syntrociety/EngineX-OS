// Package cli holds the command lines of rb-bridge, engine-guardian and
// stream-sync. The standalone commands and the enginex-suite multi-call binary
// that the player runs share them, so the two cannot drift apart.
package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/Cd1s/EngineX-OS/pkg/bridge"
	"github.com/Cd1s/EngineX-OS/pkg/djay"
	"github.com/Cd1s/EngineX-OS/pkg/enginedb"
	"github.com/Cd1s/EngineX-OS/pkg/prolink"
	"github.com/Cd1s/EngineX-OS/pkg/rbstate"
	"github.com/Cd1s/EngineX-OS/pkg/resourceguard"
)

var syncDjayFunc = syncDjayLibrary

var applyRBBridgeResourceGuard = func(cfg resourceguard.Config) error {
	_, err := resourceguard.New(cfg).ApplyToProcess(0)
	return err
}

// RBBridge converts one mounted export, or listens for Pro DJ Link.
//
// --watch is retired. It rescanned every mount and wrote m.db while Engine had
// it open (SQLITE_BUSY, and on real media corruption). The edisksd mount hook
// runs --mount-path before Engine sees the volume. The units baked into the
// player's read-only /etc still pass --watch, so it exits at once instead of
// failing, and systemd does not restart it.
func RBBridge(args []string, stdout io.Writer) error {
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	defer applyDefaultMemLimit(defaultMemLimitBytes)()
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	return rbBridgeCtx(ctx, args, stdout)
}

func rbBridgeCtx(ctx context.Context, args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("rb-bridge", flag.ContinueOnError)
	mount := fs.String("mount-path", "", "mounted USB/export root")
	importPath := fs.String("import-path", "", "finish the first import a --mount-path run left on this volume, after its mount (#301)")
	remount := fs.String("remount", "", "after the deck UI ejects this volume to publish its import, mount it again through edisksd (#301)")
	link := fs.Bool("prolink", false, "listen for Rekordbox / Pro DJ Link announcements and player status")
	bind := fs.String("bind", "0.0.0.0", "IPv4 address for Pro DJ Link listeners")
	full := fs.Bool("full", false, "with --mount-path: read every file for cues and waveforms, even if unchanged")
	migrateArt := fs.Bool("migrate-artwork", false, "retired; exits at once (a mount gives covers the hash Engine Link serves)")
	writebackCues := fs.Bool("writeback-cues", false, "with --mount-path: write modified Engine Hot Cues, Memory Cues, and Loops back to the Rekordbox stick")
	onEject := fs.Bool("on-eject", false, "with --writeback-cues: invoked by the eject hook before unmounting")
	dryRun := fs.Bool("dry-run", false, "with --writeback-cues: report tracks and fields that would be written back without modifying the stick")
	smart := fs.Uint("smart-match", 0, "optional recommendation playlist relative to this Rekordbox track ID")
	defaultStateFile := "/tmp/enginex-prolink.json"
	if env := os.Getenv("ENGINEX_PROLINK_STATE"); env != "" {
		defaultStateFile = env
	}
	stateFile := fs.String("state-file", defaultStateFile, "path to write Pro DJ Link snapshot state JSON")
	anlzRoot := fs.String("anlz-root", "/media", "root directory to scan for Rekordbox ANLZ analysis files")
	mediaCache := fs.String("media-cache", prolink.SharedMediaCacheDir(), "tmpfs directory for loaded Pioneer track metadata and ANLZ display cache (#59)")
	uiSettings := fs.String("ui-settings", "/data/enginex/ui/settings.conf", "deck settings; prolink_share=1 (or legacy prolink_export=1) enables Pro DJ Link")
	pruneRGB := fs.String("prune-rgb-overviews", "", "Database2 directory of a library Engine does not have open: remove the RGB overview files that are not its tracks' own")
	watch := fs.Bool("watch", false, "retired; exits at once")
	fs.String("watch-roots", "", "retired")
	fs.Duration("poll-interval", 0, "retired")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *watch {
		log.Print("rb-bridge: --watch is retired; the mount hook imports each volume before Engine opens it")
		return nil
	}
	if fs.NArg() != 0 {
		return fmt.Errorf("unexpected positional arguments")
	}
	if *pruneRGB != "" {
		_ = applyRBBridgeResourceGuard(resourceguard.MountConfig())
		n, err := enginedb.PruneRGBOverviews(context.Background(), *pruneRGB, filepath.Join(*pruneRGB, "m.db"))
		if n > 0 {
			log.Printf("rb-bridge: %d stale RGB overviews removed from %s", n, *pruneRGB)
		}
		return err
	}
	if *smart > 0xffffffff {
		return fmt.Errorf("smart-match track ID exceeds uint32")
	}
	if *importPath != "" || *remount != "" {
		if *remount != "" {
			return runRemount(ctx, *remount)
		}
		importSettings = *uiSettings
		return runImportJob(ctx, *importPath)
	}
	if !*link && *mount == "" {
		fs.Usage()
		return fmt.Errorf("specify --mount-path or --prolink")
	}
	var ip net.IP
	if *link {
		if ip = net.ParseIP(*bind); ip == nil || ip.To4() == nil {
			return fmt.Errorf("bind must be IPv4")
		}
	}
	var mu sync.Mutex
	enc := json.NewEncoder(stdout)
	emit := func(v any) { mu.Lock(); defer mu.Unlock(); _ = enc.Encode(v) }
	if *migrateArt {
		return nil
	}
	if *mount != "" && *writebackCues {
		_ = applyRBBridgeResourceGuard(resourceguard.MountConfig())
		if *onEject && !*dryRun {
			// stream-sync's watcher keeps the stick's keys and what it has read (#321).
			if r, err, ok := finalWriteBack(ctx, *mount); ok {
				if err != nil {
					return err
				}
				emit(r)
				return nil
			}
		}
		r, err := bridge.WriteBackCues(ctx, *mount, bridge.WriteBackOptions{OnEject: *onEject, DryRun: *dryRun})
		if err != nil {
			return err
		}
		emit(r)
		return nil
	}
	if *mount != "" {
		_ = applyRBBridgeResourceGuard(resourceguard.MountConfig())
		rep := newDriveReporter(*mount)
		rep.Start()
		started := false
		opts := bridge.MountOptions{
			Full:       *full,
			OnDemand:   rbOnDemandEnabled(),
			SmartMatch: uint32(*smart),
			Settings:   *uiSettings,
			Publish:    takePublishMark(*mount),
			Progress:   func(done, total int) { rep.Report(done, total, false) },
			// Before the window does anything that can take long: a window the hook kills has
			// still left the job running (the 2026-11-24 deck test).
			StartBackground: func() error {
				if started {
					return nil
				}
				started = true
				return startImport(*mount) // it reports from here on
			},
		}
		// The hook says how long it lets this run live: the only clock the window plans with.
		if raw := os.Getenv("ENGINEX_HOOK_REMAINING_MS"); raw != "" {
			if ms, parseErr := strconv.ParseInt(raw, 10, 64); parseErr == nil && ms > 0 {
				opts.Deadline = time.Now().Add(time.Duration(ms) * time.Millisecond)
			}
		}
		r, err := bridge.ConvertAtMount(ctx, *mount, opts)
		if err != nil {
			rep.Fail(err)
			return err
		}
		if !r.Background {
			rep.Done()
		}
		if r.Bypassed {
			snapPath := filepath.Join(*mount, "Engine Library", "Database2", rbstate.SnapshotName)
			if _, serr := os.Stat(snapPath); errors.Is(serr, os.ErrNotExist) {
				_ = syncDjayFunc(*mount)
			}
		}
		emit(r)
	}
	if !*link {
		return nil
	}

	opts := prolinkRunOpts{
		BindIP:          ip,
		StateFile:       *stateFile,
		AnlzRoot:        *anlzRoot,
		MediaCacheDir:   *mediaCache,
		UISettings:      *uiSettings,
		Emit:            emit,
		RunCacheCleanup: true,
	}
	return runProlinkLoop(ctx, opts)
}

type prolinkRunOpts struct {
	BindIP          net.IP
	StateFile       string
	AnlzRoot        string
	MediaCacheDir   string
	UISettings      string
	EnabledCheck    func() bool
	Emit            func(any)
	OnDevice        func(prolink.Device)
	RunCacheCleanup bool
	DeferOnBusy     bool
	StateWritten    *atomic.Bool
}

func runProlinkLoop(ctx context.Context, opts prolinkRunOpts) error {
	discovery := prolink.NewDiscovery()
	discovery.SetIgnoreLocal(true) // never cache the deck's own export
	if opts.AnlzRoot != "" {
		discovery.SetANLZRoot(opts.AnlzRoot)
	}
	if opts.MediaCacheDir != "" {
		enabledFn := opts.EnabledCheck
		if enabledFn == nil {
			settingsPath := opts.UISettings
			enabledFn = func() bool { return prolinkSettingOn(settingsPath) }
		}
		discovery.SetMediaCache(&prolink.MediaCache{Dir: opts.MediaCacheDir, Enabled: enabledFn})
	}

	var stateMu sync.Mutex
	writeState := func(path string, snap prolink.Snapshot) {
		stateMu.Lock()
		defer stateMu.Unlock()
		dir := filepath.Dir(path)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return
		}
		tmp, err := os.CreateTemp(dir, ".prolink-*.tmp")
		if err != nil {
			return
		}
		defer os.Remove(tmp.Name())
		data, err := json.MarshalIndent(snap, "", "  ")
		if err != nil {
			tmp.Close()
			return
		}
		if _, err := tmp.Write(data); err != nil {
			tmp.Close()
			return
		}
		if err := tmp.Close(); err != nil {
			return
		}
		_ = os.Chmod(tmp.Name(), 0o644)
		if os.Rename(tmp.Name(), path) == nil && opts.StateWritten != nil {
			opts.StateWritten.Store(true)
		}
	}

	loopCtx, loopCancel := context.WithCancel(ctx)
	defer loopCancel()
	if opts.RunCacheCleanup {
		_ = applyRBBridgeResourceGuard(resourceguard.DefaultConfig())
		go watchProlinkCacheCleanup(loopCtx)
	}
	// Packets arrive many times a second; snapshot at most every 500 ms and only when something changed.
	// Stay parked with zero timers when no Pro DJ Link peers have been seen recently.
	var dirty, verbose atomic.Bool
	var lastVerbose atomic.Int64
	if opts.UISettings != "" {
		verbose.Store(settingOn(opts.UISettings, "verbose_log"))
	}
	lastVerbose.Store(time.Now().UnixNano())
	devices := linkLog{seen: map[string]time.Time{}}
	packetWake := make(chan struct{}, 1)
	var snapWG sync.WaitGroup
	snapWG.Add(1)
	go func() {
		defer snapWG.Done()
		var tick *time.Ticker
		var tickC <-chan time.Time
		defer func() {
			if tick != nil {
				tick.Stop()
			}
		}()
		stopTick := func() {
			if tick != nil {
				tick.Stop()
				tick = nil
				tickC = nil
			}
		}
		ensureTick := func() {
			if tick == nil && (dirty.Load() || devices.hasAny()) {
				tick = time.NewTicker(500 * time.Millisecond)
				tickC = tick.C
			}
		}
		for {
			select {
			case <-loopCtx.Done():
				if opts.StateFile != "" && dirty.Swap(false) {
					writeState(opts.StateFile, prolink.BuildSnapshot(discovery.Devices(time.Now())))
				}
				return
			case <-packetWake:
				ensureTick()
			case now := <-tickC:
				if opts.UISettings != "" {
					verbose.Store(settingOn(opts.UISettings, "verbose_log"))
				}
				if devices.expire(log.Print, now) {
					dirty.Store(true) // publish removals even when no more packets arrive
				}
				if opts.StateFile != "" && dirty.Swap(false) {
					writeState(opts.StateFile, prolink.BuildSnapshot(discovery.Devices(now)))
				}
				if !devices.hasAny() && !dirty.Load() {
					stopTick()
				}
			}
		}
	}()
	err := discovery.Listen(loopCtx, opts.BindIP, func(d prolink.Device) {
		now := time.Now()
		if opts.UISettings != "" {
			if nowNs, prevNs := now.UnixNano(), lastVerbose.Load(); nowNs-prevNs >= int64(2*time.Second) && lastVerbose.CompareAndSwap(prevNs, nowNs) {
				verbose.Store(settingOn(opts.UISettings, "verbose_log"))
			}
		}
		if verbose.Load() && opts.Emit != nil {
			opts.Emit(d)
		}
		if opts.OnDevice != nil {
			opts.OnDevice(d)
		}
		devices.packet(log.Print, d, now)
		dirty.Store(true)
		select {
		case packetWake <- struct{}{}:
		default:
		}
	})
	loopCancel()
	snapWG.Wait()
	if errors.Is(err, context.Canceled) && ctx.Err() != nil {
		return nil
	}
	if opts.DeferOnBusy && errors.Is(err, syscall.EADDRINUSE) {
		return err
	}
	return err
}

// linkLog puts in the journal when a Pro DJ Link device appears and when it has
// been silent for 10 s. Every packet (about 14 a second with a computer on the
// link) goes there only with verbose_log=1 in the deck settings.
type linkLog struct {
	mu   sync.Mutex
	seen map[string]time.Time
}

func (l *linkLog) hasAny() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.seen) > 0
}

func (l *linkLog) packet(logf func(...any), d prolink.Device, now time.Time) {
	key := fmt.Sprintf("%s player %d %q", d.Address, d.Number, d.Name)
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, ok := l.seen[key]; !ok {
		logf("rb-bridge: Pro DJ Link device seen: " + key)
	}
	l.seen[key] = now
}

func (l *linkLog) expire(logf func(...any), now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	changed := false
	for key, at := range l.seen {
		if now.Sub(at) > prolink.DeviceTimeout {
			logf("rb-bridge: Pro DJ Link device lost: " + key)
			delete(l.seen, key)
			changed = true
		}
	}
	return changed
}

// prolinkSettingOn reports whether Pro DJ Link is enabled in settings.conf,
// honouring both the current key (prolink_share=1) and the legacy 5.3.0.4 key
// (prolink_export=1).
func prolinkSettingOn(path string) bool {
	return settingOn(path, "prolink_share") || settingOn(path, "prolink_export")
}

// settingOn reports whether key=1 is in a key=value settings file.
func settingOn(path, key string) bool {
	b, _ := os.ReadFile(path)
	for _, line := range strings.Split(string(b), "\n") {
		if strings.TrimSpace(line) == key+"=1" {
			return true
		}
	}
	return false
}

// syncDjayLibrary discovers and logs Algoriddim djay libraries on a mounted volume.
func syncDjayLibrary(mountPoint string) error {
	libs, err := djay.Discover(mountPoint)
	if err != nil {
		return err
	}
	if len(libs) == 0 {
		return nil
	}
	totalTracks := 0
	totalPlaylists := 0
	for _, lib := range libs {
		totalTracks += len(lib.Tracks)
		totalPlaylists += len(lib.Playlists)
	}
	log.Printf("rb-bridge: discovered %d djay libraries with %d playlists and %d tracks on %s", len(libs), totalPlaylists, totalTracks, mountPoint)
	return nil
}
