// Package stems tunnels the native Engine 5.0.4 Stems child-process byte stream
// unchanged between the deck (stems-processor) and the renderer (legacy-stemsd).
package stems

import (
	"bufio"
	"cmp"
	"context"
	"crypto/subtle"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Protocol is the Engine child-process dialect carried in X-Stems-Protocol.
const Protocol = "engine-5.0.4"

// FramingHeader asks the renderer to wrap its reply in frames: 'D' + uint32
// big-endian length + Engine bytes, and a closing 'E' + length + "ok" or
// "failed" once the worker has exited. Unlike the X-Stems-Status trailer,
// the closing frame is ordinary body data, so edge proxies pass it on.
// Value 2 also asks for packed replies (pack.go); a renderer that packs
// answers 2, one that only frames answers 1. The relay forwards the value.
const FramingHeader = "X-Stems-Framing"

const maxFrame = 1 << 20

var startupTimeout = 30 * time.Second

// ErrUnreachable: Proxy could not connect and read nothing from Engine, so
// the caller may still serve the session another way.
var ErrUnreachable = errors.New("stems backend unreachable")

// ErrUnavailable: the backend answered 502/503/504 before any reply reached
// Engine. Whether Engine's stdin was touched is for the caller to tell.
var ErrUnavailable = errors.New("stems backend unavailable")

// Secret reads the renderer's internal bearer token (at least 24 characters).
func Secret(path string) (string, error) {
	b, e := os.ReadFile(path)
	if e != nil {
		return "", e
	}
	s := strings.TrimSpace(string(b))
	if len(s) < 24 {
		return "", errors.New("credential file must contain at least 24 characters")
	}
	return s, nil
}

// dialStems connects to the renderer; a variable so a test can stand its own connection in.
var dialStems = (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext

// Proxy streams in to the backend's /v1/engine and the reply to out. It needs a
// streaming HTTP/1.1 connection: the child speaks first. endpoint is a base URL
// (a path prefix such as https://relay.example/legacy is kept).
func Proxy(ctx context.Context, endpoint, secret string, in io.Reader, out io.Writer) error {
	return proxyWithEncode(ctx, endpoint, secret, EncodeAAC, in, out)
}

// ProxyAAC2 is Proxy with aac2 negotiation enabled (post-window zero-PCM ticks once the
// deck hook verifies renderer AAC packets, cutting Wi-Fi downlink by ~85%).
func ProxyAAC2(ctx context.Context, endpoint, secret string, in io.Reader, out io.Writer) error {
	return proxyWithEncode(ctx, endpoint, secret, EncodeAAC2, in, out)
}

func proxyWithEncode(ctx context.Context, endpoint, secret, wantEncode string, in io.Reader, out io.Writer) error {
	u, e := url.Parse(endpoint)
	if e != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil {
		return errors.New("invalid backend URL")
	}
	callerCtx := ctx
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	sess := &Session{}
	pipe := newPipeline(out)
	defer pipe.close()
	start := time.Now()
	link := dialHook() // #197: only with a hook to hand packets to is the renderer asked for Engine's encode
	defer func() {
		if link != nil {
			link.giveUp() // the helper is done with it; the hook has what it needs or encodes itself
		}
	}()
	up := newUploader(tap{in, sess.FeedIn}, pipe, uploadBuffer)
	defer up.stop()
	req, e := http.NewRequestWithContext(ctx, "POST", strings.TrimRight(endpoint, "/")+"/v1/engine", io.NopCloser(up))
	if e != nil {
		return e
	}
	req.Header.Set("Authorization", "Bearer "+secret)
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("X-Stems-Protocol", Protocol)
	req.Header.Set(FramingHeader, "2")
	if link != nil {
		req.Header.Set(EncodeHeader, wantEncode)
	}
	req.Close = true
	var conn atomic.Pointer[idleConn] // one request per Proxy (req.Close): its connection, for the journal's why
	tr := &http.Transport{DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
		c, err := dialStems(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		ic := &idleConn{Conn: c}
		conn.Store(ic)
		return ic, nil
	}, Proxy: nil, ForceAttemptHTTP2: false, ResponseHeaderTimeout: startupTimeout, DisableCompression: true}
	defer tr.CloseIdleConnections()
	var startupFired atomic.Bool
	startup := time.AfterFunc(startupTimeout, func() {
		startupFired.Store(true)
		cancel()
	})
	resp, e := tr.RoundTrip(req)
	startup.Stop()
	if e != nil {
		// A failed dial never started the upload, so Engine's stdin is untouched.
		if op := (*net.OpError)(nil); errors.As(e, &op) && op.Op == "dial" {
			return fmt.Errorf("%w: %v", ErrUnreachable, e)
		}
		var ne net.Error
		if callerCtx.Err() == nil && (startupFired.Load() || (errors.As(e, &ne) && ne.Timeout())) {
			return fmt.Errorf("%w: %v", ErrUnavailable, e)
		}
		return fmt.Errorf("backend connection: %w", e)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		if resp.StatusCode == http.StatusBadGateway || resp.StatusCode == http.StatusServiceUnavailable || resp.StatusCode == http.StatusGatewayTimeout || (resp.StatusCode >= 520 && resp.StatusCode <= 530) {
			// Busy renderer, relay without one, or offline Cloudflare tunnel: nothing reached Engine yet (#41, BH-GF2-7).
			return fmt.Errorf("%w: backend status %d", ErrUnavailable, resp.StatusCode)
		}
		return fmt.Errorf("backend status %d", resp.StatusCode)
	}
	if resp.Header.Get("X-Stems-Protocol") != Protocol {
		return errors.New("backend protocol mismatch")
	}
	sess.Packed = resp.Header.Get(FramingHeader) == "2"
	pipe.decide(sess.Packed)
	gotEncode := resp.Header.Get(EncodeHeader)
	if link != nil && sess.Packed && (gotEncode == EncodeAAC || (wantEncode == EncodeAAC2 && gotEncode == EncodeAAC2)) {
		if gotEncode == EncodeAAC2 {
			sess.AllowNoPCM = true
			pipe.aac2 = true
		}
		pipe.holdFor(link)
		defer link.close()
	} else if link != nil {
		link.giveUp() // an older renderer or relay: Engine encodes
		link = nil
	}
	// #197 round 4: a renderer that fails or stalls mid-way no longer loses the render (with Fallback set, as on a
	// deck): the deck's own separator takes the session over from the first frame the renderer had not returned.
	var stalled atomic.Bool
	stall := stallTimeout
	if Fallback != nil {
		go watchStall(ctx, pipe, stall, &stalled, cancel)
	}
	fallback := func(e error) error {
		why := uploadCause(e, conn.Load(), up)
		if stalled.Load() {
			why = fmt.Errorf("no stems from the renderer for %v", stall)
		}
		if Fallback == nil || callerCtx.Err() != nil {
			return why
		}
		at, ok := pipe.goLocal()
		if !ok {
			return why
		}
		if link != nil {
			link.giveUp() // the hook lets Engine encode from where the renderer's packets stop
		}
		up.toLocal()
		Fallback()
		fmt.Fprintf(os.Stderr, "remote stems: the renderer stopped at frame %d (%v); the deck separates the rest itself\n", at, why)
		select {
		case <-pipe.endedCh:
		case <-up.over:
		case <-callerCtx.Done():
		}
		if err := pipe.EngineComplete(); err != nil {
			return fmt.Errorf("the renderer stopped at frame %d (%v) and the deck could not finish the render: %w", at, why, err)
		}
		fmt.Fprintf(os.Stderr, "remote stems: ok %s, %.1fs%s; the deck separated frames %d on itself\n",
			sess, time.Since(start).Seconds(), link.result(), at)
		return nil
	}
	if f := resp.Header.Get(FramingHeader); f != "1" && f != "2" {
		// Older renderer or relay: only the trailer says whether it finished.
		_, e = io.Copy(pipe, resp.Body)
		if e == nil && resp.Trailer.Get("X-Stems-Status") != "ok" {
			e = errors.New("remote renderer did not finish successfully")
		}
		if e = cmp.Or(e, pipe.Complete()); e != nil {
			return fallback(e)
		}
		return nil
	}
	var aac func([]byte)
	if link != nil {
		aac = func(m []byte) { link.message(m); pipe.aacArrived() }
	}
	// #197 round 3: once Engine has every frame, the renderer's end (its last packets, final reply and closing
	// frame) gets endGrace and no more. A renderer that ends badly within it still fails the session, as before.
	late, grace := make(chan struct{}), endGrace
	go func() {
		select {
		case <-pipe.endedCh:
		case <-ctx.Done():
			return
		}
		t := time.NewTimer(grace)
		defer t.Stop()
		select {
		case <-t.C:
			close(late)
			cancel()
		case <-ctx.Done():
		}
	}()
	e = readFramesWith(resp.Body, pipe, sess, aac)
	if e == nil {
		e = pipe.Complete()
	}
	// Engine's journal keeps child stderr: frames, blocks and wall time show where a slow render spends it;
	// encode= says whether Engine wrote the renderer's packets (#197) or encoded the stems itself.
	if e != nil {
		select {
		case <-late:
			if errors.Is(e, context.Canceled) && callerCtx.Err() == nil && pipe.EngineComplete() == nil {
				fmt.Fprintf(os.Stderr, "remote stems: ok %s, %.1fs%s; Engine had every frame, the renderer's end did not come within %v\n",
					sess, time.Since(start).Seconds(), link.result(), grace)
				return nil
			}
		default:
		}
		return fallback(e)
	}
	fmt.Fprintf(os.Stderr, "remote stems: ok %s, %.1fs%s\n", sess, time.Since(start).Seconds(), link.result())
	return nil
}

// Fallback, when set, lets Proxy finish a render with the deck's own separator after the renderer failed or stalled
// mid-way (#197 round 4: a Stems job must never vanish); it runs once just before, and stemsproc puts the helper on
// the deck's background core there. Nil (renderers, tests): Proxy reports the failure as before.
var Fallback func()

// stallTimeout: a renderer that returns no stems for this long while it owes frames has stalled (#197 round 4). It
// matches the upload's write deadline, which ends the same wait when the renderer also stops taking the upload.
var stallTimeout = 30 * time.Second

// watchStall cancels the request once the renderer has returned nothing for stallTimeout while it owes frames.
func watchStall(ctx context.Context, pipe *pipeline, stall time.Duration, stalled *atomic.Bool, cancel func()) {
	t := time.NewTicker(min(time.Second, stall/4))
	defer t.Stop()
	seen, since := int64(-1), time.Now()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-t.C:
			if n, owes := pipe.progress(); n != seen || !owes {
				seen, since = n, now
			} else if now.Sub(since) >= stall {
				stalled.Store(true)
				cancel()
				return
			}
		}
	}
}

// endGrace is how long the renderer's end may come after Engine has every frame: as long as the hook waits for
// the last packets (se_wait_end_ms in tools/ui-mod/stems_encode.h), so neither cuts the other short.
var endGrace = 3 * time.Second

// uploadCause names what stopped the upload when it stopped first: the transport then closes the connection, and the
// reply's read only says "use of closed network connection", as in the first deck run with an 8 GB Mac (#197).
func uploadCause(e error, c *idleConn, up *uploader) error {
	if c != nil {
		if we := c.writeErr(); we != nil {
			return fmt.Errorf("%w (the upload stopped first: %v)", e, we)
		}
	}
	if ue := up.failure(); ue != nil {
		return fmt.Errorf("%w (the upload stopped first: %v)", e, ue)
	}
	return e
}

// readFrames unwraps a framed reply into out. It returns as soon as the
// renderer's closing frame confirms a session that is complete on the wire,
// without waiting for the HTTP response to end.
func readFrames(body io.Reader, out io.Writer, sess *Session) error {
	return readFramesWith(body, out, sess, nil)
}

// readFramesWith also takes the renderer's 'A' frames (#197) when the session asked for them; without aac such a
// frame is as unknown as before.
func readFramesWith(body io.Reader, out io.Writer, sess *Session, aac func([]byte)) error {
	br := bufio.NewReaderSize(body, 64<<10)
	var head [5]byte
	var buf []byte
	for {
		if _, e := io.ReadFull(br, head[:]); e != nil {
			return fmt.Errorf("renderer stream ended early: %w", e)
		}
		n := binary.BigEndian.Uint32(head[1:])
		if n > maxFrame {
			return errors.New("renderer frame too large")
		}
		if cap(buf) < int(n) {
			buf = make([]byte, n)
		}
		buf = buf[:n]
		if _, e := io.ReadFull(br, buf); e != nil {
			return fmt.Errorf("renderer stream ended early: %w", e)
		}
		switch head[0] {
		case 'D':
			sess.FeedOut(buf)
			if e := sess.Err(); e != nil {
				return e
			}
			if w, e := out.Write(buf); e != nil || w != len(buf) {
				return cmp.Or(e, io.ErrShortWrite)
			}
		case 'A': // #197: a message for the hook; never in Engine's stream
			if aac == nil {
				return errors.New("renderer sent an unknown frame")
			}
			aac(buf)
		case 'E':
			if string(buf) != "ok" {
				return fmt.Errorf("remote renderer %s", buf)
			}
			return sess.Complete()
		default:
			return errors.New("renderer sent an unknown frame")
		}
	}
}

type tap struct {
	r io.Reader
	f func([]byte)
}

func (t tap) Read(p []byte) (int, error) {
	n, e := t.r.Read(p)
	if n > 0 {
		t.f(p[:n])
	}
	return n, e
}

type frameWriter struct{ w io.Writer }

func (f frameWriter) frame(kind byte, p []byte) error {
	b := make([]byte, 5+len(p))
	b[0] = kind
	binary.BigEndian.PutUint32(b[1:], uint32(len(p)))
	copy(b[5:], p)
	_, e := f.w.Write(b)
	return e
}

func (f frameWriter) Write(p []byte) (int, error) {
	for done := 0; done < len(p); {
		n := min(len(p)-done, maxFrame)
		if e := f.frame('D', p[done:done+n]); e != nil {
			return done, e
		}
		done += n
	}
	return len(p), nil
}

// Enforce inactivity bounds even while an HTTP upload body remains open. The deadlines are
// minutes long, so they are refreshed once a second, not on every call.
type idleConn struct {
	net.Conn
	rd, wr time.Time // when each deadline was last set; Read and Write each run on one goroutine
	werr   atomic.Pointer[error]
}

// writeErr is the first write that failed, as a stalled renderer's 30 s write deadline.
func (c *idleConn) writeErr() error {
	if p := c.werr.Load(); p != nil {
		return *p
	}
	return nil
}

func (c *idleConn) Read(p []byte) (int, error) {
	if now := time.Now(); now.Sub(c.rd) >= time.Second {
		c.rd = now
		c.SetReadDeadline(now.Add(10 * time.Minute))
	}
	return c.Conn.Read(p)
}
func (c *idleConn) Write(p []byte) (int, error) {
	if now := time.Now(); now.Sub(c.wr) >= time.Second {
		c.wr = now
		c.SetWriteDeadline(now.Add(uploadWriteIdle))
	}
	n, err := c.Conn.Write(p)
	if err != nil {
		c.werr.CompareAndSwap(nil, &err)
	}
	return n, err
}

// uploadWriteIdle bounds one write of the upload: a renderer that takes nothing for this long is given up.
var uploadWriteIdle = 30 * time.Second

// uploadBuffer bounds what the deck keeps for the network when the renderer is slow: about 20 s of packed audio.
const uploadBuffer = 4 << 20

var (
	// Engine's init header has uploadHeaderRead (provisional until timed on real
	// decks, #243). After it, every uploadProgressRead must bring in at least
	// uploadProgressFloor of its length in audio. The upload as a whole has no
	// bound of its own: the worker takes the next blocks only when it has
	// separated the last, so the upload lasts as long as the rendering, and a
	// 30-minute bound cut slow renderers on long tracks. The job has 6 hours.
	uploadHeaderRead   = 30 * time.Second
	uploadProgressRead = 5 * time.Minute
	uploadIdleRead     = 120 * time.Second
	uploadDrainRead    = 10 * time.Minute
)

const uploadProgressFloor = 0.1 // of real time

type idleBody struct {
	r          io.Reader
	c          *http.ResponseController
	tracker    UploadTracker
	timer      *time.Timer
	mu         sync.Mutex
	uploadDone bool
	stopped    bool
	inited     bool    // the init header has arrived
	audio      float64 // seconds of audio received
	mark       float64 // audio at the last progress check
}

func (b *idleBody) Read(p []byte) (int, error) {
	b.mu.Lock()
	if b.stopped {
		b.mu.Unlock()
		return 0, io.ErrClosedPipe
	}
	if b.uploadDone {
		b.c.SetReadDeadline(time.Now().Add(uploadDrainRead))
	} else {
		b.c.SetReadDeadline(time.Now().Add(uploadIdleRead))
	}
	b.mu.Unlock()
	n, err := b.r.Read(p)
	if n > 0 {
		initialized := b.tracker.init
		complete := b.tracker.Feed(p[:n])
		b.mu.Lock()
		b.audio = b.tracker.Audio()
		if !b.stopped {
			if complete {
				b.uploadDone = true
				b.timer.Stop()
				b.c.SetReadDeadline(time.Now().Add(uploadDrainRead))
			} else if !initialized && b.tracker.init {
				b.inited = true
				b.timer.Reset(uploadProgressRead)
			}
		}
		b.mu.Unlock()
	}
	return n, err
}

func (b *idleBody) touchDrain() {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.uploadDone && !b.stopped {
		b.c.SetReadDeadline(time.Now().Add(uploadDrainRead))
	}
}

// expire runs when the timer fires. Before the init header that is the end.
// After it the job goes on while audio keeps arriving: trickled bytes, empty
// or tiny blocks and a worker that stopped reading bring none.
func (b *idleBody) expire(cancel func()) {
	b.mu.Lock()
	keep := b.uploadDone || b.stopped // it fired as the upload ended
	if !keep && b.inited && b.audio-b.mark >= uploadProgressFloor*uploadProgressRead.Seconds() {
		b.mark, keep = b.audio, true
		b.timer.Reset(uploadProgressRead)
	}
	b.mu.Unlock()
	if keep {
		return
	}
	cancel() // Also interrupts a blocked write to worker stdin.
	b.stop()
}

func (b *idleBody) stop() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.stopped {
		return
	}
	b.stopped = true
	b.c.SetReadDeadline(time.Now())
}

// Backend serves /v1/engine. An empty Secret serves LAN callers without a
// credential (a home renderer found by discovery); others are refused. A
// nonempty Secret is required from every caller.
type Backend struct {
	Secret string
	Worker []string
	Slot   chan struct{}
	Log    io.Writer
	Name   string // separator reported by /healthz: hpss (default) or htdemucs
	// MinFree: a session starts only with this much memory available (#197 round 3: an 8 GB Mac mini swapped and
	// stalled a render). Short of it the deck hears "busy" before any stems and renders elsewhere, complete. 0: off.
	MinFree uint64
}
type flushWriter struct {
	w    http.ResponseWriter
	body *idleBody
}

// responseWriteIdle bounds one write of the stems to the deck: a deck that takes none for this long is given up.
var responseWriteIdle = 30 * time.Second

func (f *flushWriter) Write(p []byte) (int, error) {
	http.NewResponseController(f.w).SetWriteDeadline(time.Now().Add(responseWriteIdle))
	f.body.touchDrain()
	n, e := f.w.Write(p)
	if e == nil {
		e = http.NewResponseController(f.w).Flush()
	}
	return n, e
}
func (b *Backend) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	ip := net.ParseIP(host)
	if b.Secret == "" {
		if !lanIP(ip) {
			http.Error(w, "LAN only", http.StatusForbidden)
			return
		}
	} else if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+b.Secret)) != 1 {
		// A configured credential applies to every caller, LAN or not.
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if r.Method == "GET" && r.URL.Path == "/healthz" {
		name, separator := cmp.Or(b.Name, "hpss"), "spectral-hpss-approximation"
		if name != "hpss" {
			separator = name
		}
		device, _ := os.Hostname()
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"ok": true, "protocol": Protocol, "separator": separator,
			"backend": name, "device": device, "sessions": cap(b.Slot), "busy": len(b.Slot) >= cap(b.Slot),
			"aac2": true, "encode": []string{EncodeAAC2, EncodeAAC}})
		return
	}
	if r.Method != "POST" || r.URL.Path != "/v1/engine" {
		http.NotFound(w, r)
		return
	}
	if r.Header.Get("X-Stems-Protocol") != Protocol {
		http.Error(w, "protocol required", 400)
		return
	}
	select {
	case b.Slot <- struct{}{}:
		defer func() { <-b.Slot }()
	default:
		http.Error(w, "renderer busy", http.StatusServiceUnavailable)
		return
	}
	if b.MinFree > 0 {
		if free, known := availableMemory(); known && free < b.MinFree {
			if b.Log != nil {
				fmt.Fprintf(b.Log, "renderer busy: %.2f GB of memory free, a render needs %.2f GB\n", float64(free)/(1<<30),
					float64(b.MinFree)/(1<<30))
			}
			http.Error(w, "renderer busy: low memory", http.StatusServiceUnavailable)
			return
		}
	}
	if err := http.NewResponseController(w).EnableFullDuplex(); err != nil {
		http.Error(w, "full duplex required", 500)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 6*time.Hour)
	defer cancel()
	cmd := exec.CommandContext(ctx, b.Worker[0], b.Worker[1:]...)
	stdin, e := cmd.StdinPipe()
	if e != nil {
		http.Error(w, "worker pipe", 500)
		return
	}
	stdout, e := cmd.StdoutPipe()
	if e != nil {
		stdin.Close()
		http.Error(w, "worker pipe", 500)
		return
	}
	cmd.Stderr = b.Log
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("X-Stems-Protocol", Protocol)
	w.Header().Set("Connection", "close")
	w.Header().Set("Trailer", "X-Stems-Status")
	framing := r.Header.Get(FramingHeader)
	framed := framing == "1" || framing == "2"
	if framed {
		w.Header().Set(FramingHeader, framing)
	}
	// #197: the deck asked for Engine's encode too; the worker sends it when it can (engine_aac.py).
	enc := r.Header.Get(EncodeHeader)
	aac := framing == "2" && (enc == EncodeAAC || enc == EncodeAAC2)
	if aac {
		w.Header().Set(EncodeHeader, enc)
		mode := "1"
		if enc == EncodeAAC2 {
			mode = "2"
		}
		cmd.Env = append(os.Environ(), "ENGINEX_STEMS_AAC="+mode)
	}
	if e = cmd.Start(); e != nil {
		stdin.Close()
		http.Error(w, "worker unavailable", 500)
		return
	}
	w.WriteHeader(200)
	http.NewResponseController(w).Flush()
	// A body error must terminate the worker; a normal EOF is how Engine ends a session.
	done := make(chan error, 1)
	body := &idleBody{r: r.Body, c: http.NewResponseController(w), tracker: UploadTracker{Packed: framing == "2"}}
	body.timer = time.AfterFunc(uploadHeaderRead, func() { body.expire(cancel) })
	defer body.timer.Stop()
	go func() {
		var dst io.Writer = stdin
		if framing == "2" {
			dst = newUnpackWriter(stdin)
		}
		_, err := io.Copy(dst, body)
		stdin.Close()
		if err != nil {
			cancel()
		}
		done <- err
	}()
	var dst io.Writer = &flushWriter{w: w, body: body}
	if framed {
		dst = frameWriter{dst}
	}
	if framing == "2" {
		pw := newPackWriter(dst)
		if aac {
			fw := dst.(frameWriter)
			pw.aac = func(m []byte) error { return fw.frame('A', m) }
			pw.allowNoPCM = enc == EncodeAAC2
		}
		dst = pw
	}
	_, copyErr := io.Copy(dst, stdout)
	if copyErr != nil {
		cancel()
	}
	e = cmd.Wait()
	http.NewResponseController(w).SetWriteDeadline(time.Now().Add(responseWriteIdle))
	status := "failed"
	if e == nil && copyErr == nil {
		status = "ok"
	}
	if framed {
		frameWriter{&flushWriter{w: w}}.frame('E', []byte(status))
	}
	w.Header().Set("X-Stems-Status", status)
	cancel()
	body.stop()
	r.Body.Close()
	<-done
	if e != nil && b.Log != nil {
		var ne net.Error
		if copyErr != nil && (errors.Is(copyErr, os.ErrDeadlineExceeded) || errors.As(copyErr, &ne) && ne.Timeout()) {
			// #197 round 4: this server's own write deadline: the deck took none of the stems for that long.
			fmt.Fprintf(b.Log, "renderer session ended: the deck took no stems for %v, so the worker was stopped\n", responseWriteIdle)
		} else if copyErr != nil || r.Context().Err() != nil {
			// The deck went first (it may have finished the render with Engine's own encode) and this server stopped
			// the worker: nothing else killed it (#197 round 3: "signal: killed" was read as an out-of-memory kill).
			fmt.Fprintln(b.Log, "renderer session ended: the deck closed the connection, so the worker was stopped")
		} else {
			fmt.Fprintln(b.Log, "renderer session failed:", e)
		}
	}
}
