package stems

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// #197: Engine's encode by the renderer. These tests cover the Go side: the renderer's records leave as 'A'
// frames only when the deck asked, the deck holds Engine's stems until the hook's check window and the packets
// covering it are queued, and every failure gives up without touching the stems Engine gets.

func aacSession(rate int) []byte {
	m := make([]byte, 40)
	m[0], m[1] = 'S', 1
	for i, v := range []uint32{uint32(rate), 8, 0x737, 640000, 1024, 1024} {
		binary.LittleEndian.PutUint32(m[4+4*i:], v)
	}
	copy(m[28:], "ff44-oct8")
	return m
}

func aacPacket(pts, dur int64, size int) []byte {
	m := make([]byte, 24+size)
	m[0] = 'P'
	binary.LittleEndian.PutUint32(m[4:], uint32(size))
	binary.LittleEndian.PutUint64(m[8:], uint64(pts))
	binary.LittleEndian.PutUint64(m[16:], uint64(dur))
	for i := range m[24:] {
		m[24+i] = byte(pts + int64(i))
	}
	return m
}

func aacEnd(frames uint64) []byte {
	m := make([]byte, 16)
	m[0], m[1] = 'E', 1
	binary.LittleEndian.PutUint64(m[8:], frames)
	return m
}

func record(m []byte) []byte { return append([]byte(fmt.Sprintf("aac=%d\n\n", len(m))), m...) }

func TestPackWriterSendsAACRecordsAsFrames(t *testing.T) {
	var out bytes.Buffer
	var got [][]byte
	pw := newPackWriter(frameWriter{&out})
	pw.aac = func(m []byte) error { got = append(got, append([]byte(nil), m...)); return nil }
	stems := make([]float32, 8*4)
	for i := range stems {
		stems[i] = float32(i) / 64
	}
	in := "session=FFFFFFFFFFFFFFFF\n\npreparing=ready\nnumReturnChannels=8\n\n"
	stream := append([]byte(in), record(aacSession(44100))...)
	stream = append(stream, []byte("returnFrames=4\n\n")...)
	stream = append(stream, f32s(stems)...)
	stream = append(stream, record(aacPacket(-1024, 1024, 37))...)
	stream = append(stream, []byte("returnFrames=0\n\n")...)
	for _, b := range stream { // one byte at a time: records may be cut anywhere
		if _, err := pw.Write([]byte{b}); err != nil {
			t.Fatal(err)
		}
	}
	if len(got) != 2 || !bytes.Equal(got[0], aacSession(44100)) || !bytes.Equal(got[1], aacPacket(-1024, 1024, 37)) {
		t.Fatalf("aac records %d", len(got))
	}
	if bytes.Contains(out.Bytes(), []byte("aac=")) {
		t.Fatal("an aac record reached Engine's stream")
	}
	// without the deck's request the same record is an error, as any unknown header with a payload would be
	plain := newPackWriter(io.Discard)
	if _, err := plain.Write(append([]byte(in), record(aacSession(44100))...)); err == nil {
		t.Fatal("aac record accepted without the request")
	}
}

// TestAACWorker is the fake worker of TestBackendSendsAACOnlyWhenAsked: a greeting, then two replies of 1024
// frames and, when enginex-stemsd set ENGINEX_STEMS_AAC=1, the records a real worker would add.
func TestAACWorker(t *testing.T) {
	if os.Args[len(os.Args)-1] != "aac-worker" {
		return
	}
	w := bufio.NewWriter(os.Stdout)
	aac := os.Getenv("ENGINEX_STEMS_AAC") == "1"
	w.WriteString("session=FFFFFFFFFFFFFFFF\n\npreparing=ready\n\npreparing=ready\nnumReturnChannels=8\n\n")
	if aac {
		w.Write(record(aacSession(44100)))
	}
	plane := make([]byte, 1024*8*4)
	for i := 0; i < 2; i++ {
		w.WriteString("returnFrames=1024\n\n")
		w.Write(plane)
		if aac {
			w.Write(record(aacPacket(int64(i-1)*1024, 1024, 100)))
		}
	}
	if aac {
		w.Write(record(aacEnd(2048)))
	}
	w.WriteString("returnFrames=0\n\n")
	w.Flush()
	io.Copy(io.Discard, os.Stdin)
	os.Exit(0)
}

func TestBackendSendsAACOnlyWhenAsked(t *testing.T) {
	for _, ask := range []bool{false, true} {
		b := &Backend{Worker: []string{os.Args[0], "-test.run=^TestAACWorker$", "--", "aac-worker"}, Slot: make(chan struct{}, 1)}
		srv := httptest.NewServer(b)
		req, _ := http.NewRequest("POST", srv.URL+"/v1/engine", strings.NewReader("numChannels=2\nsampleRate=44100\nmaxBlockSize=1024\n\naction=done\n\n"))
		req.Header.Set("X-Stems-Protocol", Protocol)
		req.Header.Set(FramingHeader, "2")
		if ask {
			req.Header.Set(EncodeHeader, EncodeAAC)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		if got := resp.Header.Get(EncodeHeader); (got == EncodeAAC) != ask {
			t.Fatalf("ask=%v: answer %q", ask, got)
		}
		kinds := map[byte]int{}
		var engine bytes.Buffer
		for {
			var head [5]byte
			if _, err := io.ReadFull(resp.Body, head[:]); err != nil {
				t.Fatalf("ask=%v: %v", ask, err)
			}
			body := make([]byte, binary.BigEndian.Uint32(head[1:]))
			io.ReadFull(resp.Body, body)
			kinds[head[0]]++
			if head[0] == 'D' {
				engine.Write(body)
			}
			if head[0] == 'E' {
				break
			}
		}
		resp.Body.Close()
		srv.Close()
		if ask && kinds['A'] != 4 || !ask && kinds['A'] != 0 {
			t.Fatalf("ask=%v: %d 'A' frames", ask, kinds['A'])
		}
		if bytes.Contains(engine.Bytes(), []byte("aac=")) || !bytes.HasSuffix(engine.Bytes(), []byte("returnFrames=0\n\n")) {
			t.Fatalf("ask=%v: Engine's stream changed", ask)
		}
	}
}

// hookPair is the hook's end of a SOCK_SEQPACKET pair and the helper's link on the other end.
func hookPair(t *testing.T) (*aacLink, *net.UnixConn) {
	t.Helper()
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_SEQPACKET, 0)
	if err != nil {
		t.Fatal(err)
	}
	conn := func(fd int) *net.UnixConn {
		f := os.NewFile(uintptr(fd), "seqpacket")
		c, err := net.FileConn(f)
		f.Close()
		if err != nil {
			t.Fatal(err)
		}
		return c.(*net.UnixConn)
	}
	return newLink(conn(fds[0])), conn(fds[1])
}

// readHook collects what the hook receives until the helper's end closes.
func readHook(c *net.UnixConn) chan [][]byte {
	done := make(chan [][]byte, 1)
	go func() {
		var got [][]byte
		b := make([]byte, 1<<17)
		for {
			n, err := c.Read(b)
			if err != nil || n == 0 {
				done <- got
				return
			}
			got = append(got, append([]byte(nil), b[:n]...))
		}
	}()
	return done
}

// engineSide plays Engine against a pipeline in AAC mode: blocks of a 1 kHz tone (or silence), the renderer's
// packed replies one block behind, and an 'A' packet after every reply. It returns Engine's stream after the greeting.
type aacRun struct {
	t      *testing.T
	p      *pipeline
	out    *bytes.Buffer
	render *packWriter
	link   *aacLink
	blocks [][]float32
	pts    int64
}

func newAACRun(t *testing.T, link *aacLink, packets bool) *aacRun {
	return newAACRunWith(t, link, packets, true)
}

// newAACRunWith: session false is a worker that never sends the session record (an older one, or one without PyAV).
func newAACRunWith(t *testing.T, link *aacLink, packets, session bool) *aacRun {
	r := &aacRun{t: t, out: &bytes.Buffer{}, link: link}
	r.p = newPipeline(r.out)
	r.p.holdFor(link)
	r.render = newPackWriter(r.p)
	r.render.aac = func(m []byte) error {
		if packets || m[0] != 'P' {
			link.message(m)
			r.p.aacArrived()
		}
		return nil
	}
	r.pts = -1024
	r.feed([]byte("numChannels=2\nsampleRate=44100\nmaxBlockSize=1024\n\n"))
	r.render.Write([]byte("session=FFFFFFFFFFFFFFFF\n\npreparing=ready\nnumReturnChannels=8\n\n"))
	if session {
		r.render.Write(record(aacSession(44100)))
	}
	return r
}

func (r *aacRun) feed(b []byte) {
	if _, err := r.p.fromEngine(b); err != nil {
		r.t.Fatal(err)
	}
}

func (r *aacRun) block(level float64) {
	x := make([]float32, 2*1024)
	n := len(r.blocks) * 1024
	for k := 0; k < 1024; k++ {
		v := float32(level * math.Sin(2*math.Pi*1000*float64(n+k)/44100))
		x[k], x[1024+k] = v, v/2
	}
	r.blocks = append(r.blocks, x)
	r.feed(append([]byte("action=block\nnumSamples=1024\n\n"), f32s(x)...))
}

// answer replies to block i: vocals and bass a share of the input, drums silent, melody the rest (rebuilt here).
func (r *aacRun) answer(i int) {
	x := r.blocks[i]
	var v []float32
	for s := 0; s < 4; s++ {
		for c := 0; c < 2; c++ {
			for k := 0; k < 1024; k++ {
				v = append(v, x[c*1024+k]*[]float32{0.5, 0.3, 0, 0.2}[s])
			}
		}
	}
	if _, err := r.render.Write(append([]byte("returnFrames=1024\n\n"), f32s(v)...)); err != nil {
		r.t.Fatal(err)
	}
	r.render.Write(record(aacPacket(r.pts, 1024, 64)))
	r.pts += 1024
}

// framesWithEngine counts the stems frames Engine has received so far.
func (r *aacRun) framesWithEngine() int {
	n := 0
	s := stream{}
	s.feed(r.out.Bytes(), func(f map[string]string) (int64, error) {
		if v, ok := f["returnFrames"]; ok {
			k, _ := strconv.Atoi(v)
			n += k
			return int64(k) * 8 * 4, nil
		}
		return 0, nil
	})
	return n
}

func TestPipelineHoldsStemsUntilTheCheckWindowIsQueued(t *testing.T) {
	link, hook := hookPair(t)
	got := readHook(hook)
	r := newAACRun(t, link, true)
	const blocks = 3 * 44100 / 1024 // three seconds
	held := 0
	for i := 0; i < blocks; i++ {
		r.block(0.5)
		if i >= 1 {
			r.answer(i - 1)
		}
		if r.framesWithEngine() == 0 {
			held = i
		}
	}
	// the window is the first 2 s: Engine got nothing until the window's stems (87 blocks) and the packets covering
	// it (but for the encoder's lookahead) were queued; the replies here run one block behind
	if want := (2*44100 + 1023) / 1024; held < want-1 || held > want+2 {
		t.Fatalf("stems released after block %d, want about %d", held, want)
	}
	r.feed([]byte("action=done\n\n"))
	r.answer(blocks - 1)
	r.render.Write(record(aacEnd(uint64(blocks * 1024))))
	r.render.Write([]byte("returnFrames=0\n\n"))
	if err := r.p.Complete(); err != nil {
		t.Fatal(err)
	}
	if n := r.framesWithEngine(); n != blocks*1024 {
		t.Fatalf("Engine got %d frames, want %d", n, blocks*1024)
	}
	link.close()
	link.giveUp()
	msgs := <-got
	// S, then packets and the window, then the rest of the packets and E; the window is what Engine received
	var win []byte
	kinds := ""
	for _, m := range msgs {
		if kinds == "" || kinds[len(kinds)-1] != m[0] {
			kinds += string(m[0])
		}
		if m[0] == 'W' {
			win = append(win, m[16:]...)
		}
	}
	if !strings.HasPrefix(kinds, "SPW") || !strings.HasSuffix(kinds, "PE") {
		t.Fatalf("hook got %q", kinds)
	}
	if len(win) != 2*44100*32 {
		t.Fatalf("window %d bytes", len(win))
	}
	streams, _, _ := engineReplies(t, r.out.Bytes()[bytes.Index(r.out.Bytes(), []byte("returnFrames=")):], 8, 1024)
	for k := 0; k < 2*44100; k += 997 {
		for c := 0; c < 8; c++ {
			w := math.Float32frombits(binary.LittleEndian.Uint32(win[(k*8+c)*4:]))
			if w != streams[c][k] {
				t.Fatalf("window frame %d plane %d: %v, Engine got %v", k, c, w, streams[c][k])
			}
		}
	}
}

func TestPipelineGivesUpOnSilenceAndOnMissingPackets(t *testing.T) {
	for _, tc := range []struct {
		name    string
		level   float64
		packets bool
	}{{"silence", 0, true}, {"no packets", 0.5, false}} {
		link, hook := hookPair(t)
		got := readHook(hook)
		r := newAACRun(t, link, tc.packets)
		const blocks = 3 * 44100 / 1024
		for i := 0; i < blocks; i++ {
			r.block(tc.level)
			if i >= 1 {
				r.answer(i - 1)
			}
		}
		if r.framesWithEngine() != 0 {
			t.Fatalf("%s: stems released early", tc.name)
		}
		r.feed([]byte("action=done\n\n"))
		r.answer(blocks - 1)
		r.render.Write([]byte("returnFrames=0\n\n"))
		if err := r.p.Complete(); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if n := r.framesWithEngine(); n != blocks*1024 {
			t.Fatalf("%s: Engine got %d frames", tc.name, n)
		}
		select {
		case <-got: // the helper gave up: the hook sees the connection end and encodes with Engine
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: link still open", tc.name)
		}
		if !strings.Contains(link.result(), "encode=engine") {
			t.Fatalf("%s: %q", tc.name, link.result())
		}
	}
}

// A new enginex-stemsd running a worker without the encoder (an older worker such as the #197 reporter's demucs-mlx
// one, or no PyAV) sends stems with no session record before them; an encoder that stops sends its end record
// before the window is covered. Either way no packets are coming: Engine gets its stems at once and encodes them,
// instead of waiting up to aacWindowWait for them.
func TestPipelineDoesNotWaitForPacketsThatNeverCome(t *testing.T) {
	for _, tc := range []struct {
		name    string
		session bool
	}{{"no session record", false}, {"end record before the window", true}} {
		t.Run(tc.name, func(t *testing.T) {
			link, hook := hookPair(t)
			got := readHook(hook)
			r := newAACRunWith(t, link, false, tc.session)
			if tc.session {
				end := aacEnd(0)
				end[1] = 0 // the worker's encoder failed
				r.render.Write(record(end))
			}
			const blocks = 8 // far less than the 2 s window: a held pipeline would still give Engine nothing
			for i := 0; i < blocks; i++ {
				r.block(0.5)
				if i >= 1 {
					r.answer(i - 1)
				}
			}
			if r.framesWithEngine() == 0 {
				t.Fatalf("%s: Engine's stems wait for packets that never come", tc.name)
			}
			select {
			case <-got: // the helper gave up: the hook sees the connection end and encodes with Engine from frame 0
			case <-time.After(5 * time.Second):
				t.Fatalf("%s: link still open", tc.name)
			}
			r.feed([]byte("action=done\n\n"))
			r.answer(blocks - 1)
			r.render.Write([]byte("returnFrames=0\n\n"))
			if err := r.p.Complete(); err != nil {
				t.Fatalf("%s: %v", tc.name, err)
			}
			if n := r.framesWithEngine(); n != blocks*1024 {
				t.Fatalf("%s: Engine got %d frames", tc.name, n)
			}
			if !strings.Contains(link.result(), "encode=engine") {
				t.Fatalf("%s: %q", tc.name, link.result())
			}
		})
	}
}

// Proxy asks for the encode only when the hook is there; an older renderer's silence changes nothing.
func TestProxyAsksForTheEncodeOnlyWithAHook(t *testing.T) {
	var mu sync.Mutex
	asked := map[string]bool{}
	renderer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		asked[strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/"), "/v1/engine")] = r.Header.Get(EncodeHeader) == EncodeAAC
		mu.Unlock()
		w.Header().Set("X-Stems-Protocol", Protocol)
		w.Header().Set(FramingHeader, "2")
		w.WriteHeader(200)
		w.(http.Flusher).Flush()
		io.Copy(io.Discard, r.Body)
	}))
	defer renderer.Close()
	name := fmt.Sprintf("@enginex-stems-aac.test-%d", os.Getpid())
	old := hookAddr
	defer func() { hookAddr = old }()
	hookAddr = func() string { return name }
	run := func(c string) {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		Proxy(ctx, renderer.URL+"/"+c, "secret-secret-secret-secret", strings.NewReader("numChannels=2\nsampleRate=44100\nmaxBlockSize=1024\n\naction=done\n\n"), io.Discard)
	}
	run("no-hook")
	l, err := net.ListenUnix("unixpacket", &net.UnixAddr{Name: name, Net: "unixpacket"})
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	accepted := make(chan *net.UnixConn, 1)
	go func() {
		c, err := l.AcceptUnix()
		if err == nil {
			accepted <- c
		}
	}()
	run("hook")
	mu.Lock()
	defer mu.Unlock()
	if asked["no-hook"] || !asked["hook"] {
		t.Fatalf("asked %v", asked)
	}
	select {
	case c := <-accepted: // the renderer did not answer the header: the helper closed the link at once
		c.SetReadDeadline(time.Now().Add(2 * time.Second))
		if n, err := c.Read(make([]byte, 64)); err == nil && n > 0 {
			t.Fatal("the helper sent messages without a renderer that encodes")
		}
		c.Close()
	case <-time.After(2 * time.Second):
		t.Fatal("the helper did not connect to the hook")
	}
}

func TestAAC2PostWindowOmitsPCMWhenHookVerifies(t *testing.T) {
	link, hook := hookPair(t)
	done := make(chan struct{})
	go func() {
		defer close(done)
		b := make([]byte, 1<<17)
		replied := false
		for {
			n, err := hook.Read(b)
			if err != nil || n == 0 {
				return
			}
			// Reply "V" as soon as the last check-window ('W' with flags=1) arrives.
			if !replied && b[0] == 'W' && b[1] == 1 {
				replied = true
				_, _ = hook.Write([]byte("V"))
			}
		}
	}()
	r := newAACRun(t, link, true)
	r.p.aac2 = true
	r.render.allowNoPCM = true

	const totalBlocks = 5 * 44100 / 1024
	const pcmBlocks = 3 * 44100 / 1024
	for i := 0; i < totalBlocks; i++ {
		r.block(0.5)
		if i >= 1 {
			if i-1 < pcmBlocks {
				r.answer(i - 1)
			} else {
				// Post-window aac2: AAC packet + zero-PCM tick header (no PCM bytes).
				r.render.Write(record(aacPacket(r.pts, 1024, 64)))
				r.pts += 1024
				if _, err := r.render.Write([]byte("returnFrames=1024\npcm=0\n\n")); err != nil {
					t.Fatalf("block %d pcm=0 failed: %v", i-1, err)
				}
			}
		}
	}
	r.feed([]byte("action=done\n\n"))
	r.render.Write(record(aacPacket(r.pts, 1024, 64)))
	r.pts += 1024
	if _, err := r.render.Write([]byte("returnFrames=1024\npcm=0\n\n")); err != nil {
		t.Fatalf("final block pcm=0 failed: %v", err)
	}
	r.render.Write(record(aacEnd(uint64(totalBlocks * 1024))))
	r.render.Write([]byte("returnFrames=0\n\n"))
	if err := r.p.Complete(); err != nil {
		t.Fatal(err)
	}
	if got := r.framesWithEngine(); got != totalBlocks*1024 {
		t.Fatalf("Engine got %d frames, want %d", got, totalBlocks*1024)
	}
	link.close()
	link.giveUp()
	<-done
	if !strings.Contains(link.result(), "encode=renderer") {
		t.Fatalf("unexpected verdict result: %q", link.result())
	}
}

func TestAAC2RejectsNoPCMWhenHookFails(t *testing.T) {
	link, hook := hookPair(t)
	go func() {
		b := make([]byte, 1<<17)
		for {
			n, err := hook.Read(b)
			if err != nil || n == 0 {
				return
			}
			if b[0] == 'W' && b[1] == 1 {
				_, _ = hook.Write([]byte("Fdecoder mismatch"))
				return
			}
		}
	}()
	r := newAACRun(t, link, true)
	r.p.aac2 = true
	r.render.allowNoPCM = true

	const pcmBlocks = 3 * 44100 / 1024
	for i := 0; i < pcmBlocks+2; i++ {
		r.block(0.5)
		if i >= 1 && i-1 < pcmBlocks {
			r.answer(i - 1)
		}
	}
	r.render.Write(record(aacPacket(r.pts, 1024, 64)))
	r.pts += 1024
	_, err := r.render.Write([]byte("returnFrames=1024\npcm=0\n\n"))
	if err == nil {
		t.Fatal("expected pcm=0 to fail when hook rejected AAC check")
	}
	link.close()
	link.giveUp()
}

func TestBackendAdvertisesAndNegotiatesAAC2(t *testing.T) {
	b := &Backend{
		Worker: []string{os.Args[0], "-test.run=^TestAACWorker$", "--", "aac-worker"},
		Slot:   make(chan struct{}, 1),
		Name:   Neural,
	}
	srv := httptest.NewServer(b)
	defer srv.Close()

	offer, err := (Client{Endpoint: srv.URL}).Probe(context.Background())
	if err != nil {
		t.Fatalf("Probe: %v", err)
	}
	if offer.Backend != Neural || !offer.AAC2 {
		t.Fatalf("unexpected offer: %+v", offer)
	}

	req, _ := http.NewRequest("POST", srv.URL+"/v1/engine", strings.NewReader("numChannels=2\nsampleRate=44100\nmaxBlockSize=1024\n\naction=done\n\n"))
	req.Header.Set("X-Stems-Protocol", Protocol)
	req.Header.Set(FramingHeader, "2")
	req.Header.Set(EncodeHeader, EncodeAAC2)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if got := resp.Header.Get(EncodeHeader); got != EncodeAAC2 {
		t.Fatalf("EncodeHeader = %q, want %q", got, EncodeAAC2)
	}
	io.Copy(io.Discard, resp.Body)
}
