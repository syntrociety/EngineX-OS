// Package deemixd is enginex-deemixd: it downloads directly from Deezer on the
// deck for a queue on 127.0.0.1:6595. enginex-suite runs Main.
package deemixd

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/Cd1s/EngineX-OS/internal/deezer"
	"github.com/Cd1s/EngineX-OS/internal/stems"
	"github.com/Cd1s/EngineX-OS/pkg/resourceguard"
)

var (
	applyDeemixResourceGuard = func(cfg resourceguard.Config) error {
		_, err := resourceguard.New(cfg).ApplyToProcess(0)
		return err
	}
	deemixListenAddr    = "127.0.0.1:6595"
	deemixNotifyContext = func() (context.Context, context.CancelFunc) {
		return signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	}
)

const (
	defaultStateDir    = "/data/enginex/state"
	defaultDownloadDir = "/data/enginex/Stream"
	sdDownloadDir      = "/media/enginex-sd-cache/Music/Stream"
	defaultRelay       = ""
	defaultPassword    = "change-me-in-config"
	maxJobs            = 200
	maxPending         = 20
	defaultMemLimit    = 48 << 20
)

type queueRequest struct {
	URL        string `json:"url"`
	Bitrate    int    `json:"bitrate"`
	Quality    string `json:"quality"`
	AllowLossy bool   `json:"allowLossy"`
}

type job struct {
	ID       string  `json:"id"`
	State    string  `json:"state"`
	Progress float64 `json:"progress"`
	Path     string  `json:"path,omitempty"`
	Error    string  `json:"error,omitempty"`
}

type downloadFunc func(context.Context, string, string, string, deezer.DownloadOptions) (string, error)

type daemon struct {
	stateDir, downloadDir string
	hc                    *http.Client
	download              downloadFunc
	ctx                   context.Context
	sem                   chan struct{}
	mu                    sync.Mutex
	jobs                  map[string]job
	order                 []string
	wg                    sync.WaitGroup
	cleaned               bool
}

func newDaemon(ctx context.Context, stateDir, downloadDir string) *daemon {
	return &daemon{stateDir: stateDir, downloadDir: downloadDir, ctx: ctx, download: downloadDirect}
}

func (d *daemon) httpClient() *http.Client {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.hc == nil {
		d.hc = &http.Client{Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	}
	return d.hc
}

// ensureActiveLocked allocates worker/queue state only when the first download is enqueued.
func (d *daemon) ensureActiveLocked() {
	if d.sem == nil {
		d.sem = make(chan struct{}, 1)
	}
	if d.jobs == nil {
		d.jobs = make(map[string]job)
	}
}

func (d *daemon) reset() {
	d.mu.Lock()
	if d.hc != nil {
		d.hc.CloseIdleConnections()
		d.hc = nil
	}
	d.sem = nil
	d.jobs = nil
	d.order = nil
	d.cleaned = false
	d.mu.Unlock()
}

func (d *daemon) activeAllocations() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.jobs != nil || d.sem != nil || d.hc != nil
}

// EmbeddedServer is an in-process deemixd instance managed by stream-sync.
// Worker/queue structures are allocated lazily on the first POST /api/queue
// request and released cleanly on Shutdown.
type EmbeddedServer struct {
	d         *daemon
	srv       *http.Server
	ln        net.Listener
	cancel    context.CancelFunc
	serveDone chan struct{}
	closeOnce sync.Once
	closeErr  error
}

// StartEmbedded binds addr immediately and serves /healthz and /api/queue without
// eagerly allocating worker/queue state until a queue request arrives.
func StartEmbedded(addr, stateDir, downloadDir string) (*EmbeddedServer, error) {
	if addr == "" {
		addr = deemixListenAddr
	}
	absDir, err := filepath.Abs(downloadDir)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(absDir, 0o755); err != nil {
		return nil, err
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	d := newDaemon(ctx, stateDir, absDir)
	srv := &http.Server{
		Addr:              ln.Addr().String(),
		Handler:           d.routes(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	serveDone := make(chan struct{})
	go func() {
		defer close(serveDone)
		_ = srv.Serve(ln)
	}()
	return &EmbeddedServer{
		d:         d,
		srv:       srv,
		ln:        ln,
		cancel:    cancel,
		serveDone: serveDone,
	}, nil
}

// Addr returns the bound listener address.
func (e *EmbeddedServer) Addr() string {
	if e == nil || e.ln == nil {
		return ""
	}
	return e.ln.Addr().String()
}

// ActiveAllocations reports whether the lazy download queue/client has been allocated.
func (e *EmbeddedServer) ActiveAllocations() bool {
	if e == nil || e.d == nil {
		return false
	}
	return e.d.activeAllocations()
}

// Shutdown stops the listener, cancels active downloads, releases queue/HTTP buffers,
// and returns unused Go heap pages to the OS.
func (e *EmbeddedServer) Shutdown(ctx context.Context) error {
	if e == nil {
		return nil
	}
	e.closeOnce.Do(func() {
		e.cancel()
		e.closeErr = e.srv.Shutdown(ctx)
		<-e.serveDone
		e.d.wg.Wait()
		e.d.reset()
		debug.FreeOSMemory()
	})
	return e.closeErr
}

func preferredDownloadDir() string {
	if st, err := os.Stat(sdDownloadDir); err == nil && st.IsDir() {
		return sdDownloadDir
	}
	return defaultDownloadDir
}

// Main runs the daemon until SIGINT/SIGTERM.
func Main(args []string) error {
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	if os.Getenv("GOMEMLIMIT") == "" {
		prevLimit := debug.SetMemoryLimit(defaultMemLimit)
		defer debug.SetMemoryLimit(prevLimit)
	}
	fs := flag.NewFlagSet("enginex-deemixd", flag.ContinueOnError)
	downloadDir := fs.String("download-dir", preferredDownloadDir(), "directory for original FLAC/MP3 downloads")
	stateDir := fs.String("state-dir", defaultStateDir, "EngineX state directory")
	if err := fs.Parse(args); err != nil {
		return err
	}
	absDir, err := filepath.Abs(*downloadDir)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(absDir, 0755); err != nil {
		return err
	}
	ctx, stop := deemixNotifyContext()
	defer stop()
	d := newDaemon(ctx, *stateDir, absDir)
	srv := &http.Server{Addr: deemixListenAddr, Handler: d.routes(), ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 120 * time.Second}
	listener, err := net.Listen("tcp", srv.Addr)
	if errors.Is(err, syscall.EADDRINUSE) {
		// stream-sync already supervises a downloader here (#159). Exit 0 so
		// systemd's Restart=on-failure does not respawn this every 3 s.
		log.Printf("enginex-deemixd: %s already served; exiting", srv.Addr)
		return nil
	}
	if err != nil {
		return err
	}
	// Once we own the listening socket, isolate this daemon off audio cores.
	if err := applyDeemixResourceGuard(resourceguard.DefaultConfig()); err != nil {
		log.Printf("enginex-deemixd: resource guard: %v", err)
	}
	// Binding first ensures another live daemon cannot have its active partial
	// downloads removed by a second instance starting on the same directory.
	if err := cleanupPartials(absDir); err != nil {
		_ = listener.Close()
		return err
	}
	shutdownDone := make(chan struct{})
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdown)
		close(shutdownDone)
	}()
	log.Printf("enginex-deemixd listening on %s; downloads: %s", srv.Addr, absDir)
	if err := srv.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	<-shutdownDone
	// Shutdown has stopped handlers from adding jobs; cancelled workers must
	// finish their deferred file cleanup before the process exits.
	d.wg.Wait()
	return nil
}

func respond(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func (d *daemon) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { respond(w, 200, map[string]bool{"ok": true}) })
	mux.HandleFunc("POST /api/queue", d.enqueue)
	mux.HandleFunc("GET /api/queue/{id}", d.poll)
	return mux
}

var trackPath = regexp.MustCompile(`^/(?:[a-z]{2}/)?track/([1-9][0-9]{0,19})/?$`)

func parseRequest(req queueRequest) (string, deezer.DownloadOptions, error) {
	u, err := url.Parse(req.URL)
	if err != nil || u.Scheme != "https" || (u.Host != "www.deezer.com" && u.Host != "deezer.com") || u.User != nil {
		return "", deezer.DownloadOptions{}, errors.New("url must be an HTTPS Deezer track URL")
	}
	m := trackPath.FindStringSubmatch(u.Path)
	if m == nil {
		return "", deezer.DownloadOptions{}, errors.New("url must identify a Deezer track")
	}
	bitrate := req.Bitrate
	switch strings.ToUpper(strings.TrimSpace(req.Quality)) {
	case "":
	case "FLAC":
		if bitrate == 0 {
			bitrate = 9
		} else if bitrate != 9 {
			return "", deezer.DownloadOptions{}, errors.New("quality and bitrate disagree")
		}
	case "MP3_320", "320":
		if bitrate == 0 {
			bitrate = 3
		} else if bitrate != 3 {
			return "", deezer.DownloadOptions{}, errors.New("quality and bitrate disagree")
		}
	case "MP3_128", "128":
		if bitrate == 0 {
			bitrate = 1
		} else if bitrate != 1 {
			return "", deezer.DownloadOptions{}, errors.New("quality and bitrate disagree")
		}
	case "MP3":
		if bitrate == 0 {
			bitrate = 3
		} else if bitrate != 1 && bitrate != 3 {
			return "", deezer.DownloadOptions{}, errors.New("quality and bitrate disagree")
		}
	default:
		return "", deezer.DownloadOptions{}, errors.New("unsupported quality")
	}
	if bitrate == 0 {
		bitrate = 9
	}
	if bitrate != 9 && bitrate != 3 && bitrate != 1 {
		return "", deezer.DownloadOptions{}, errors.New("bitrate must be 9, 3, or 1")
	}
	return m[1], deezer.DownloadOptions{Bitrate: bitrate, AllowLossy: req.AllowLossy}, nil
}

func (d *daemon) enqueue(w http.ResponseWriter, r *http.Request) {
	var req queueRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10))
	if err := dec.Decode(&req); err != nil {
		respond(w, 400, map[string]string{"error": "invalid JSON"})
		return
	}
	var extra any
	if dec.Decode(&extra) != io.EOF {
		respond(w, 400, map[string]string{"error": "expected one JSON object"})
		return
	}
	trackID, opts, err := parseRequest(req)
	if err != nil {
		respond(w, 400, map[string]string{"error": err.Error()})
		return
	}
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		respond(w, 500, map[string]string{"error": "cannot allocate job"})
		return
	}
	j := job{ID: hex.EncodeToString(nonce[:]), State: "downloading", Progress: 0.1}
	d.mu.Lock()
	d.ensureActiveLocked()
	cleanNeeded := !d.cleaned
	d.cleaned = true
	sem := d.sem
	pending := 0
	for _, x := range d.jobs {
		if x.State == "downloading" {
			pending++
		}
	}
	if pending >= maxPending {
		d.mu.Unlock()
		respond(w, 429, map[string]string{"error": "download queue full"})
		return
	}
	// Remove only terminal jobs, so all active IDs remain pollable.
	for len(d.jobs) >= maxJobs {
		for i, id := range d.order {
			if d.jobs[id].State != "downloading" {
				delete(d.jobs, id)
				d.order = append(d.order[:i], d.order[i+1:]...)
				break
			}
		}
	}
	d.jobs[j.ID] = j
	d.order = append(d.order, j.ID)
	d.mu.Unlock()
	if cleanNeeded {
		_ = cleanupPartials(d.downloadDir)
	}
	d.wg.Add(1)
	go func() { defer d.wg.Done(); d.run(j.ID, trackID, opts, sem) }()
	respond(w, http.StatusAccepted, j)
}

func (d *daemon) poll(w http.ResponseWriter, r *http.Request) {
	d.mu.Lock()
	var j job
	var ok bool
	if d.jobs != nil {
		j, ok = d.jobs[r.PathValue("id")]
	}
	d.mu.Unlock()
	if !ok {
		respond(w, 404, map[string]string{"error": "unknown job"})
		return
	}
	respond(w, 200, j)
}

func (d *daemon) run(id, trackID string, opts deezer.DownloadOptions, sem chan struct{}) {
	ctx, cancel := context.WithTimeout(d.ctx, 10*time.Minute)
	defer cancel()
	var path string
	var err error
	select {
	case sem <- struct{}{}:
		defer func() { <-sem }()
		path, err = d.fetch(ctx, trackID, opts)
	case <-ctx.Done():
		err = ctx.Err()
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.jobs == nil {
		return
	}
	j := d.jobs[id]
	if err != nil {
		j.State = "error"
		// URL errors can contain signed media URLs or Deezer API tokens.
		var ue *url.Error
		if errors.As(err, &ue) {
			j.Error = "network request failed"
		} else {
			j.Error = err.Error()
		}
	} else {
		j.State = "completed"
		j.Progress = 1
		j.Path = path
	}
	d.jobs[id] = j
}

func (d *daemon) fetch(ctx context.Context, trackID string, opts deezer.DownloadOptions) (string, error) {
	arl, err := d.credentials(ctx)
	if err != nil {
		return "", err
	}
	if st, err := os.Stat(d.downloadDir); err != nil || !st.IsDir() {
		return "", errors.New("download directory unavailable")
	}
	f, err := os.CreateTemp(d.downloadDir, ".deemix-"+trackID+"-*.part")
	if err != nil {
		return "", err
	}
	tmp := f.Name()
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return "", err
	}
	defer os.Remove(tmp)
	format, err := d.download(ctx, arl, trackID, tmp, opts)
	if err != nil {
		return "", err
	}
	if format != "flac" && format != "mp3" {
		return "", errors.New("unsupported downloaded audio format")
	}
	st, err := os.Stat(tmp)
	if err != nil {
		return "", err
	}
	if st.Size() == 0 {
		return "", errors.New("download produced empty audio")
	}
	if err := os.Chmod(tmp, 0644); err != nil {
		// FAT/exFAT may expose permissions from the mount mask and reject
		// chmod. Accept that only when the file is already player-readable.
		st, statErr := os.Stat(tmp)
		if (!errors.Is(err, syscall.EPERM) && !errors.Is(err, syscall.EOPNOTSUPP)) || statErr != nil || st.Mode().Perm()&0444 != 0444 {
			return "", err
		}
	}
	path := filepath.Join(d.downloadDir, trackID+"."+format)
	if err := os.Rename(tmp, path); err != nil {
		return "", err
	}
	return path, nil
}

func downloadDirect(ctx context.Context, arl, trackID, dst string, opts deezer.DownloadOptions) (string, error) {
	session, err := deezer.Login(ctx, arl)
	if err != nil {
		return "", err
	}
	return session.DownloadTrack(ctx, trackID, dst, opts)
}

func readObject(path string) (map[string]json.RawMessage, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return make(map[string]json.RawMessage), nil
	}
	if err != nil {
		return nil, err
	}
	var obj map[string]json.RawMessage
	if json.Unmarshal(b, &obj) != nil || obj == nil {
		return nil, fmt.Errorf("invalid state JSON: %s", filepath.Base(path))
	}
	return obj, nil
}

func (d *daemon) credentials(ctx context.Context) (string, error) {
	ownerPath := filepath.Join(d.stateDir, "deezer-owner.json")
	obj, err := readObject(ownerPath)
	if err != nil {
		return "", err
	}
	var arl string
	if raw, ok := obj["ARL"]; ok {
		if json.Unmarshal(raw, &arl) != nil {
			return "", errors.New("invalid ARL in deezer-owner.json")
		}
	}
	arl = strings.TrimSpace(arl)
	if arl != "" {
		if !deezer.ValidARL(arl) {
			return "", errors.New("invalid ARL in deezer-owner.json")
		}
		return arl, nil
	}
	cfg, err := readObject(filepath.Join(d.stateDir, "deemix-config.json"))
	if err != nil {
		return "", err
	}
	relay, password := defaultRelay, defaultPassword
	for _, key := range []string{"deemixUrl", "relayUrl"} {
		if raw, ok := cfg[key]; ok {
			var s string
			if json.Unmarshal(raw, &s) != nil {
				return "", fmt.Errorf("invalid %s in deemix-config.json", key)
			}
			if s != "" {
				relay = s
			}
		}
	}
	if raw, ok := cfg["deemixPassword"]; ok {
		var s string
		if json.Unmarshal(raw, &s) != nil {
			return "", errors.New("invalid deemixPassword in deemix-config.json")
		}
		if s != "" {
			password = s
		}
	}
	u, err := url.Parse(relay)
	if err != nil || u.Host == "" || u.User != nil {
		return "", errors.New("invalid deemixUrl")
	}
	if !stems.ValidEndpoint(relay) {
		return "", errors.New("deemixUrl must use HTTPS or a private LAN address")
	}
	u.Path = strings.TrimRight(u.Path, "/") + "/api/config"
	u.RawPath = ""
	u.RawQuery = "secrets=1"
	u.Fragment = ""
	req, err := http.NewRequestWithContext(ctx, "GET", u.String(), nil)
	if err != nil {
		return "", errors.New("invalid relay request")
	}
	req.Header.Set("X-Deemix-Password", password)
	resp, err := d.httpClient().Do(req)
	if err != nil {
		return "", errors.New("credential relay connection failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return "", fmt.Errorf("credential relay: HTTP %d", resp.StatusCode)
	}
	var result struct {
		Config struct {
			ARL    string `json:"deezerArl"`
			UserID string `json:"deezerUserId"`
		} `json:"config"`
	}
	if json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&result) != nil || !deezer.ValidARL(result.Config.ARL) {
		return "", errors.New("credential relay returned no valid deezerArl")
	}
	// Re-read before publishing to preserve fields written by stream-sync while
	// the relay request was in flight, including a newly supplied local ARL.
	obj, err = readObject(ownerPath)
	if err != nil {
		return "", err
	}
	var current string
	if raw, ok := obj["ARL"]; ok {
		_ = json.Unmarshal(raw, &current)
	}
	if deezer.ValidARL(strings.TrimSpace(current)) {
		return strings.TrimSpace(current), nil
	}
	obj["ARL"], _ = json.Marshal(result.Config.ARL)
	userRaw, hasUser := obj["UserID"]
	if (!hasUser || string(userRaw) == `""` || string(userRaw) == "null") && result.Config.UserID != "" {
		obj["UserID"], _ = json.Marshal(result.Config.UserID)
	}
	b, err := json.MarshalIndent(obj, "", "  ")
	if err != nil {
		return "", err
	}
	if err := writeAtomic(ownerPath, b); err != nil {
		return "", err
	}
	return result.Config.ARL, nil
}

func writeAtomic(path string, b []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".deezer-owner-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	if _, err = f.Write(b); err != nil {
		return err
	}
	if err = f.Sync(); err != nil {
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

var partialName = regexp.MustCompile(`^\.deemix-[1-9][0-9]{0,19}-[A-Za-z0-9]+\.part$`)

func cleanupPartials(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !partialName.MatchString(entry.Name()) || !entry.Type().IsRegular() {
			continue
		}
		if err := os.Remove(filepath.Join(dir, entry.Name())); err != nil {
			return err
		}
	}
	return nil
}
