package stemsproc

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Cd1s/EngineX-OS/internal/stems"
	"github.com/Cd1s/EngineX-OS/pkg/resourceguard"
)

// The LAN renderer's worker is this test binary answering with LocalRender.
func TestMain(m *testing.M) {
	if os.Getenv("STEMS_TEST_WORKER") == "1" {
		if err := stems.LocalRender(os.Stdin, os.Stdout); err != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// engineInput is what Engine writes to the child: init, blocks, done.
func engineInput(blocks int) string {
	in := "numChannels=2\nsampleRate=44100\nmaxBlockSize=1024\n\n"
	for b := 0; b < blocks; b++ {
		pcm := make([]byte, 2*1024*4)
		for k := 0; k < 2*1024; k++ {
			binary.LittleEndian.PutUint32(pcm[k*4:], math.Float32bits(float32(0.4*math.Sin(float64(b*1024+k)/7))))
		}
		in += "action=block\nnumSamples=1024\n\n" + string(pcm)
	}
	return in + "action=done\n\n"
}

func checkSession(t *testing.T, in string, out []byte) {
	t.Helper()
	s := &stems.Session{}
	s.FeedIn([]byte(in))
	s.FeedOut(out)
	if err := s.Complete(); err != nil {
		t.Fatalf("Engine session: %v (%d bytes out)", err, len(out))
	}
}

func noLocal(t *testing.T) func(io.Reader, io.Writer) error {
	return func(io.Reader, io.Writer) error { t.Fatal("rendered locally"); return nil }
}

// Standalone deck, home computer found: the session is rendered there.
func TestOffloadsToLANRenderer(t *testing.T) {
	exe, _ := os.Executable()
	t.Setenv("STEMS_TEST_WORKER", "1")
	var sessions atomic.Int32
	b := &stems.Backend{Worker: []string{exe}, Slot: make(chan struct{}, 1), Log: os.Stderr}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/engine" {
			sessions.Add(1)
		}
		b.ServeHTTP(w, r)
	}))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	in := engineInput(12)
	var out bytes.Buffer
	find := func(context.Context) (stems.LANState, bool) {
		return stems.LANState{Endpoint: srv.URL, Backend: stems.Neural}, true
	}
	if err := run(ctx, stems.Client{Source: "standalone"}, find, noLocal(t), strings.NewReader(in), &out); err != nil {
		t.Fatal(err)
	}
	if sessions.Load() != 1 {
		t.Fatalf("%d LAN sessions", sessions.Load())
	}
	checkSession(t, in, out.Bytes())
}

// Relay down and no home computer: the deck renders the untouched stream itself.
func TestFallsBackToLocalRender(t *testing.T) {
	l, _ := net.Listen("tcp", "127.0.0.1:0")
	dead := "http://" + l.Addr().String()
	l.Close()
	in := engineInput(3)
	var out bytes.Buffer
	asked := false
	find := func(context.Context) (stems.LANState, bool) { asked = true; return stems.LANState{}, false }
	client := stems.Client{Endpoint: dead, Secret: "pw", Source: "test relay"}
	if err := run(context.Background(), client, find, stems.LocalRender, strings.NewReader(in), &out); err != nil {
		t.Fatal(err)
	}
	if !asked {
		t.Fatal("LAN not tried after the relay was unreachable")
	}
	checkSession(t, in, out.Bytes())
}

// gated releases its input only once opened, like Engine waiting for the greeting.
type gated struct {
	open chan struct{}
	r    io.Reader
}

func (g gated) Read(p []byte) (int, error) {
	<-g.open
	return g.r.Read(p)
}

// #41: a busy relay (503) before Engine sent anything falls back, and bytes a
// given-up upload read later still reach the next renderer in order.
func TestBusyRelayFallsBackWithoutSplittingTheStream(t *testing.T) {
	relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if neuralHealth(w, r) { // free when asked, taken when the session arrives
			return
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer relay.Close()
	in := engineInput(3)
	g := gated{open: make(chan struct{}), r: strings.NewReader(in)}
	var out bytes.Buffer
	find := func(context.Context) (stems.LANState, bool) { return stems.LANState{}, false }
	local := func(r io.Reader, w io.Writer) error {
		close(g.open)
		return stems.LocalRender(r, w)
	}
	client := stems.Client{Endpoint: relay.URL, Secret: "pw", Source: "test relay"}
	if err := run(context.Background(), client, find, local, g, &out); err != nil {
		t.Fatal(err)
	}
	checkSession(t, in, out.Bytes())
}

// A renderer that read only the greeting may be replaced; once the stream is
// past the replay window it may not.
func TestMuxReplaysPrefixUntilCommitted(t *testing.T) {
	data := bytes.Repeat([]byte("x"), replayLimit+10)
	m := newStdinMux(bytes.NewReader(data))
	v1 := m.view()
	buf := make([]byte, 100)
	if _, err := v1.Read(buf); err != nil {
		t.Fatal(err)
	}
	if !v1.replayable() {
		t.Fatal("not replayable after the greeting")
	}
	v1.abandon()
	v2 := m.view()
	got, err := io.ReadAll(io.LimitReader(v2, replayLimit))
	if err != nil || !bytes.Equal(got, data[:replayLimit]) {
		t.Fatalf("replay differs: %d bytes, %v", len(got), err)
	}
	if v2.replayable() {
		_, _ = v2.Read(buf)
	}
	if v2.replayable() {
		t.Fatal("still replayable past the window")
	}
}

func TestRelayAuthOrStatusFailureFallsBackToLANAndLocal(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound, http.StatusInternalServerError} {
		relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if neuralHealth(w, r) { // the session itself is what fails
				return
			}
			w.WriteHeader(status)
		}))
		defer relay.Close()

		in := engineInput(2)
		var out bytes.Buffer
		askedLAN := false
		find := func(context.Context) (stems.LANState, bool) {
			askedLAN = true
			return stems.LANState{}, false
		}
		client := stems.Client{Endpoint: relay.URL, Secret: "stale-password", Source: "deemix-config"}
		if err := run(context.Background(), client, find, stems.LocalRender, strings.NewReader(in), &out); err != nil {
			t.Fatalf("status %d aborted stems instead of falling back: %v", status, err)
		}
		if !askedLAN {
			t.Fatalf("status %d skipped LAN fallback", status)
		}
		checkSession(t, in, out.Bytes())
	}
}

func TestDefaultFindLANToleratesWiFiHealthLatency(t *testing.T) {
	stateFile := filepath.Join(t.TempDir(), stems.LANStateName)

	b := &stems.Backend{Slot: make(chan struct{}, 1), Name: "htdemucs"}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			// Simulate 802.11 Wi-Fi power-save / DTIM wake latency (~500 ms) on PRIME GO.
			time.Sleep(500 * time.Millisecond)
		}
		b.ServeHTTP(w, r)
	}))
	defer srv.Close()

	if err := os.WriteFile(stateFile, []byte(`{"endpoint":"`+srv.URL+`","online":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	st, ok := findLANAt(context.Background(), stateFile)
	if endpoint := st.Endpoint; !ok || endpoint != srv.URL {
		t.Fatalf("findLANAt over simulated 500 ms Wi-Fi = (%q, %v), want (%q, true)", endpoint, ok, srv.URL)
	}
}

// neuralHealth answers a relay's health question as a free renderer with the
// neural model, and reports whether r was that question.
func neuralHealth(w http.ResponseWriter, r *http.Request) bool {
	if r.URL.Path != "/healthz/stems" {
		return false
	}
	io.WriteString(w, `{"ok":true,"backend":"htdemucs"}`)
	return true
}

// The deck's own separator measured better than a renderer's hpss (#238): a
// renderer gets the track only when it offers the neural model. One that
// offers hpss, or does not say what it offers, is not even sent the session.
func TestOnlyANeuralRendererGetsTheTrack(t *testing.T) {
	exe, _ := os.Executable()
	t.Setenv("STEMS_TEST_WORKER", "1")
	for _, tc := range []struct {
		name, relay, lan string // what each offers; "-" is none, "?" does not say, "502" a relay without Stems
		sessions         int32  // sessions the renderers must see
	}{
		{"relay htdemucs", "htdemucs", "-", 1},
		{"relay hpss", "hpss", "-", 0},
		{"relay does not say", "?", "-", 0},
		{"LAN htdemucs", "-", "htdemucs", 1},
		{"LAN hpss", "-", "hpss", 0},
		{"relay hpss, LAN htdemucs", "hpss", "htdemucs", 1},
		// A backend installed with --stems none: its relay has no enginex-stemsd behind it.
		{"relay without Stems", "502", "-", 0},
		{"relay without Stems, LAN htdemucs", "502", "htdemucs", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var sessions atomic.Int32
			renderer := func(offers string) string {
				b := &stems.Backend{Worker: []string{exe}, Slot: make(chan struct{}, 1), Log: os.Stderr}
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if offers == "502" { // what enginex-relay answers with no enginex-stemsd (cmd/enginex-relay/stems.go)
						if r.URL.Path == "/v1/engine" {
							sessions.Add(1)
						}
						w.WriteHeader(http.StatusBadGateway)
						io.WriteString(w, `{"ok":false,"error":"stems backend unreachable"}`)
						return
					}
					switch r.URL.Path {
					case "/healthz/stems":
						if offers == "?" {
							io.WriteString(w, `{"ok":true}`)
						} else {
							io.WriteString(w, `{"ok":true,"backend":"`+offers+`"}`)
						}
						return
					case "/v1/engine":
						sessions.Add(1)
					}
					b.ServeHTTP(w, r)
				}))
				t.Cleanup(srv.Close)
				return srv.URL
			}
			client := stems.Client{Source: "standalone"}
			if tc.relay != "-" {
				client = stems.Client{Endpoint: renderer(tc.relay), Secret: "pw", Source: "test relay"}
			}
			find := func(context.Context) (stems.LANState, bool) { return stems.LANState{}, false }
			if tc.lan != "-" {
				st := stems.LANState{Endpoint: renderer(tc.lan), Backend: tc.lan}
				find = func(context.Context) (stems.LANState, bool) { return st, true }
			}
			rendered := false
			local := func(r io.Reader, w io.Writer) error {
				rendered = true
				return stems.LocalRender(r, w)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			in := engineInput(4)
			var out bytes.Buffer
			if err := run(ctx, client, find, local, strings.NewReader(in), &out); err != nil {
				t.Fatal(err)
			}
			if got := sessions.Load(); got != tc.sessions || rendered != (tc.sessions == 0) {
				t.Fatalf("%d renderer sessions (want %d), rendered on the deck: %v", got, tc.sessions, rendered)
			}
			checkSession(t, in, out.Bytes())
		})
	}
}

func TestReadStemsTarget(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "missing.conf")
	envFor := func(p string) func(string) string {
		return func(k string) string {
			if k == "ENGINEX_UI_SETTINGS" {
				return p
			}
			return ""
		}
	}
	if got := readStemsTarget(envFor(missing)); got != stemsTargetAuto {
		t.Fatalf("missing file = %q, want auto", got)
	}
	conf := filepath.Join(dir, "settings.conf")
	if err := os.WriteFile(conf, []byte("lang=en\nwaveform=denon\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := readStemsTarget(envFor(conf)); got != stemsTargetAuto {
		t.Fatalf("missing key = %q, want auto", got)
	}
	for _, want := range []string{"auto", "lan", "server", "local"} {
		if err := os.WriteFile(conf, []byte("lang=en\nstems_target="+want+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := readStemsTarget(envFor(conf)); got != want {
			t.Fatalf("readStemsTarget(%s) = %q, want %q", want, got, want)
		}
	}
	for _, invalid := range []string{"", "cloud", "LOCAL", "lan "} {
		if err := os.WriteFile(conf, []byte("stems_target="+invalid+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		got := readStemsTarget(envFor(conf))
		want := stemsTargetAuto
		if invalid == "lan " {
			want = stemsTargetLAN
		}
		if got != want {
			t.Fatalf("readStemsTarget(%q) = %q, want %q", invalid, got, want)
		}
	}
}

func TestRunTargetSelection(t *testing.T) {
	exe, _ := os.Executable()
	t.Setenv("STEMS_TEST_WORKER", "1")

	newServer := func(t *testing.T, offers string, hits, sessions *atomic.Int32) string {
		t.Helper()
		b := &stems.Backend{Worker: []string{exe}, Slot: make(chan struct{}, 1), Name: offers, Log: os.Stderr}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if hits != nil {
				hits.Add(1)
			}
			switch r.URL.Path {
			case "/healthz/stems":
				io.WriteString(w, `{"ok":true,"backend":"`+offers+`"}`)
				return
			case "/v1/engine":
				if sessions != nil {
					sessions.Add(1)
				}
			}
			b.ServeHTTP(w, r)
		}))
		t.Cleanup(srv.Close)
		return srv.URL
	}

	deadEndpoint := func(t *testing.T) string {
		t.Helper()
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		addr := "http://" + l.Addr().String()
		l.Close()
		return addr
	}

	type testCase struct {
		name           string
		target         string
		serverMode     string // "none", "dead", "hpss", "htdemucs"
		lanMode        string // "none", "hpss", "htdemucs"
		wantServerHits bool
		wantServerSess int32
		wantLANFound   bool
		wantLANSess    int32
		wantLocal      bool
	}
	cases := []testCase{
		{name: "auto prefers server over lan", target: "auto", serverMode: "htdemucs", lanMode: "htdemucs", wantServerHits: true, wantServerSess: 1, wantLANFound: false, wantLANSess: 0, wantLocal: false},
		{name: "auto falls back from unreachable server to lan", target: "auto", serverMode: "dead", lanMode: "htdemucs", wantServerHits: false, wantServerSess: 0, wantLANFound: true, wantLANSess: 1, wantLocal: false},
		{name: "auto falls back to local when both unavailable", target: "auto", serverMode: "dead", lanMode: "none", wantServerHits: false, wantServerSess: 0, wantLANFound: true, wantLANSess: 0, wantLocal: true},
		{name: "lan skips configured server and uses lan", target: "lan", serverMode: "htdemucs", lanMode: "htdemucs", wantServerHits: false, wantServerSess: 0, wantLANFound: true, wantLANSess: 1, wantLocal: false},
		{name: "lan skips server and falls back to local when lan absent", target: "lan", serverMode: "htdemucs", lanMode: "none", wantServerHits: false, wantServerSess: 0, wantLANFound: true, wantLANSess: 0, wantLocal: true},
		{name: "lan skips server and falls back to local when lan hpss", target: "lan", serverMode: "htdemucs", lanMode: "hpss", wantServerHits: false, wantServerSess: 0, wantLANFound: true, wantLANSess: 0, wantLocal: true},
		{name: "server skips lan and uses server", target: "server", serverMode: "htdemucs", lanMode: "htdemucs", wantServerHits: true, wantServerSess: 1, wantLANFound: false, wantLANSess: 0, wantLocal: false},
		{name: "server unconfigured skips lan and falls back to local", target: "server", serverMode: "none", lanMode: "htdemucs", wantServerHits: false, wantServerSess: 0, wantLANFound: false, wantLANSess: 0, wantLocal: true},
		{name: "server hpss skips lan and falls back to local", target: "server", serverMode: "hpss", lanMode: "htdemucs", wantServerHits: true, wantServerSess: 0, wantLANFound: false, wantLANSess: 0, wantLocal: true},
		{name: "server unreachable skips lan and falls back to local", target: "server", serverMode: "dead", lanMode: "htdemucs", wantServerHits: false, wantServerSess: 0, wantLANFound: false, wantLANSess: 0, wantLocal: true},
		{name: "local skips server and lan directly", target: "local", serverMode: "htdemucs", lanMode: "htdemucs", wantServerHits: false, wantServerSess: 0, wantLANFound: false, wantLANSess: 0, wantLocal: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var serverHits, serverSess, lanCalls, lanSess atomic.Int32
			client := stems.Client{Source: "standalone"}
			switch tc.serverMode {
			case "dead":
				client = stems.Client{Endpoint: deadEndpoint(t), Secret: "pw", Source: "test relay"}
			case "hpss", "htdemucs":
				client = stems.Client{Endpoint: newServer(t, tc.serverMode, &serverHits, &serverSess), Secret: "pw", Source: "test relay"}
			}

			var lanURL string
			if tc.lanMode == "hpss" || tc.lanMode == "htdemucs" {
				lanURL = newServer(t, tc.lanMode, nil, &lanSess)
			}
			find := func(context.Context) (stems.LANState, bool) {
				lanCalls.Add(1)
				if lanURL == "" {
					return stems.LANState{}, false
				}
				return stems.LANState{Endpoint: lanURL, Backend: tc.lanMode}, true
			}

			var localCalled atomic.Bool
			local := func(r io.Reader, w io.Writer) error {
				localCalled.Store(true)
				return stems.LocalRender(r, w)
			}

			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			in := engineInput(4)
			var out bytes.Buffer
			if err := runTarget(ctx, tc.target, client, find, local, strings.NewReader(in), &out); err != nil {
				t.Fatalf("runTarget(%s): %v", tc.target, err)
			}
			if got := serverHits.Load() > 0; got != tc.wantServerHits {
				t.Fatalf("serverHits=%d (any=%v), want any=%v", serverHits.Load(), got, tc.wantServerHits)
			}
			if serverSess.Load() != tc.wantServerSess {
				t.Fatalf("serverSessions=%d, want %d", serverSess.Load(), tc.wantServerSess)
			}
			if got := lanCalls.Load() > 0; got != tc.wantLANFound {
				t.Fatalf("lanCalls=%d (called=%v), want called=%v", lanCalls.Load(), got, tc.wantLANFound)
			}
			if lanSess.Load() != tc.wantLANSess {
				t.Fatalf("lanSessions=%d, want %d", lanSess.Load(), tc.wantLANSess)
			}
			if localCalled.Load() != tc.wantLocal {
				t.Fatalf("localCalled=%v, want %v", localCalled.Load(), tc.wantLocal)
			}
			checkSession(t, in, out.Bytes())
		})
	}
}

func TestMainHonorsStemsTargetSetting(t *testing.T) {
	exe, _ := os.Executable()
	t.Setenv("STEMS_TEST_WORKER", "1")
	const secret = "stems-target-main-test-secret"

	var serverHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serverHits.Add(1)
		if neuralHealth(w, r) {
			return
		}
		(&stems.Backend{Secret: secret, Worker: []string{exe}, Slot: make(chan struct{}, 1), Name: stems.Neural, Log: os.Stderr}).ServeHTTP(w, r)
	}))
	defer srv.Close()

	var lanHits, lanCalls atomic.Int32
	lanSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lanHits.Add(1)
		(&stems.Backend{Worker: []string{exe}, Slot: make(chan struct{}, 1), Name: stems.Neural, Log: os.Stderr}).ServeHTTP(w, r)
	}))
	defer lanSrv.Close()

	prevLanFinder := lanFinder
	lanFinder = func(context.Context) (stems.LANState, bool) {
		lanCalls.Add(1)
		return stems.LANState{Endpoint: lanSrv.URL, Backend: stems.Neural}, true
	}
	t.Cleanup(func() { lanFinder = prevLanFinder })

	t.Setenv("ENGINEX_STEMS_URL", srv.URL)
	t.Setenv("ENGINEX_STEMS_TOKEN", secret)
	confPath := filepath.Join(t.TempDir(), "settings.conf")
	t.Setenv("ENGINEX_UI_SETTINGS", confPath)

	// local mode skips both configured server and LAN finder, and applies resource guard.
	if err := os.WriteFile(confPath, []byte("stems_target=local\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	in := engineInput(6)
	code, out, guards := mainSession(t, in)
	if code != 0 {
		t.Fatalf("Main(local) exited %d", code)
	}
	checkSession(t, in, out)
	if serverHits.Load() != 0 || lanCalls.Load() != 0 || lanHits.Load() != 0 {
		t.Fatalf("local mode touched remotes: serverHits=%d lanCalls=%d lanHits=%d", serverHits.Load(), lanCalls.Load(), lanHits.Load())
	}
	if len(guards) != 1 || guards[0] != resourceguard.DefaultConfig() {
		t.Fatalf("local mode resource guard = %+v, want [%+v]", guards, resourceguard.DefaultConfig())
	}

	// lan mode skips server completely and uses LAN renderer without local resource guard.
	if err := os.WriteFile(confPath, []byte("stems_target=lan\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, out, guards = mainSession(t, in)
	if code != 0 {
		t.Fatalf("Main(lan) exited %d", code)
	}
	checkSession(t, in, out)
	if serverHits.Load() != 0 || lanCalls.Load() != 1 || lanHits.Load() == 0 {
		t.Fatalf("lan mode unexpected hits: serverHits=%d lanCalls=%d lanHits=%d", serverHits.Load(), lanCalls.Load(), lanHits.Load())
	}
	if len(guards) != 0 {
		t.Fatalf("lan mode unexpectedly applied resource guard: %+v", guards)
	}
}
