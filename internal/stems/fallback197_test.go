package stems

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// #197 round 4, the maintainer's rule: a Stems job must never vanish. When the renderer fails or stalls once Engine's
// stream is committed to it, the deck's own separator finishes the same session, from the first frame the renderer
// had not returned; Engine gets every frame and its final reply, and the stems still sum to the track.

const fallbackBlock = 1024

// fallbackEngine is Engine's side: a mono track of blocks frames per block, the init header first and done last; its
// stdin stays open after done, as Engine keeps it.
func fallbackEngine(blocks int) ([]byte, []float32) {
	var b bytes.Buffer
	b.WriteString(fmt.Sprintf("numChannels=1\nsampleRate=44100\nmaxBlockSize=%d\n\n", fallbackBlock))
	var track []float32
	for i := 0; i < blocks; i++ {
		b.WriteString(fmt.Sprintf("action=block\nnumSamples=%d\n\n", fallbackBlock))
		for k := 0; k < fallbackBlock; k++ {
			n := i*fallbackBlock + k
			v := float32(0.3*math.Sin(2*math.Pi*220*float64(n)/44100) + 0.1*math.Sin(2*math.Pi*3000*float64(n)/44100))
			track = append(track, v)
			b.Write(binary.LittleEndian.AppendUint32(nil, math.Float32bits(v)))
		}
	}
	b.WriteString("action=done\n\n")
	return b.Bytes(), track
}

// fallbackWorker answers Engine's first block with silent vocals, bass and drums (melody is then the track), and
// then does what tail says: exit (the renderer died) or sleep (it stalled).
func fallbackWorker(width bool, tail string) []string {
	answer := ""
	if width {
		answer = fmt.Sprintf(`printf 'preparing=ready\n\npreparing=ready\nnumReturnChannels=4\n\n'
while IFS= read -r l && [ -n "$l" ]; do :; done
dd bs=%d count=1 iflag=fullblock >/dev/null 2>&1
printf 'returnFrames=%d\n\n'
dd if=/dev/zero bs=%d count=1 2>/dev/null
`, fallbackBlock*4, fallbackBlock, fallbackBlock*16)
	}
	return []string{"/bin/sh", "-c", "printf 'session=FFFFFFFFFFFFFFFF\\n\\n'\nwhile IFS= read -r l && [ -n \"$l\" ]; do :; done\n" + answer + tail}
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) Bytes() []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]byte(nil), s.b.Bytes()...)
}

// fallbackRun plays Engine against worker and checks that Engine got the whole session: every frame, four stems
// that sum to the track, the renderer's silent stems on the frames it returned, and the final reply.
func fallbackRun(t *testing.T, worker []string, blocks, fromRenderer int) {
	t.Helper()
	var guarded atomic.Int32
	old := Fallback
	Fallback = func() { guarded.Add(1) }
	t.Cleanup(func() { Fallback = old })
	s := httptest.NewServer(&Backend{Secret: secret, Worker: worker, Slot: make(chan struct{}, 1)})
	defer s.Close()
	engine, track := fallbackEngine(blocks)
	in, send := io.Pipe()
	defer send.Close()
	var out syncBuffer
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	done := make(chan error, 1)
	start := time.Now()
	go func() { done <- Proxy(ctx, s.URL, secret, in, &out) }()
	go send.Write(engine)
	if err := <-done; err != nil {
		t.Fatalf("after %.1f s the render failed: %v", time.Since(start).Seconds(), err)
	}
	if guarded.Load() != 1 {
		t.Fatalf("the deck's guard ran %d times", guarded.Load())
	}
	got := out.Bytes()
	var seen Session
	seen.FeedIn(engine)
	seen.FeedOut(got)
	if err := seen.Complete(); err != nil {
		t.Fatalf("Engine's session: %v", err)
	}
	head := strings.Index(string(got), "numReturnChannels=4\n\n")
	if head < 0 {
		t.Fatalf("no width header: %q", got[:min(len(got), 120)])
	}
	streams, _, last := engineReplies(t, got[head+len("numReturnChannels=4\n\n"):], 4, fallbackBlock)
	if last != 0 || len(streams[0]) != len(track) {
		t.Fatalf("Engine got %d of %d frames (last reply %d)", len(streams[0]), len(track), last)
	}
	for k, x := range track {
		if sum := streams[0][k] + streams[1][k] + streams[2][k] + streams[3][k]; math.Abs(float64(sum-x)) > 1e-5 {
			t.Fatalf("frame %d: the stems sum to %v, the track is %v", k, sum, x)
		}
		if k < fromRenderer && (streams[0][k] != 0 || streams[1][k] != 0 || streams[2][k] != 0) {
			t.Fatalf("frame %d came from the renderer and was replaced", k)
		}
	}
	local := false
	for k := fromRenderer; k < len(track); k++ {
		local = local || streams[0][k] != 0 || streams[1][k] != 0 || streams[2][k] != 0
	}
	if !local {
		t.Fatal("the deck's separator produced no stems after the renderer stopped")
	}
}

func TestProxyFinishesTheRenderOnTheDeckWhenTheRendererDies(t *testing.T) {
	fallbackRun(t, fallbackWorker(true, "exit 1\n"), 40, fallbackBlock)
}

func TestProxyFinishesTheRenderOnTheDeckWhenTheRendererStalls(t *testing.T) {
	old := stallTimeout
	stallTimeout = 300 * time.Millisecond
	t.Cleanup(func() { stallTimeout = old })
	fallbackRun(t, fallbackWorker(true, "exec cat >/dev/null\n"), 40, fallbackBlock) // takes the upload, returns nothing
}

// The renderer died before it said how wide its replies are: the deck says it and separates the whole track.
func TestProxyFinishesTheRenderOnTheDeckWhenTheRendererDiesBeforeItsFirstStems(t *testing.T) {
	fallbackRun(t, fallbackWorker(false, "exit 1\n"), 12, 0)
}

// The audio the deck keeps for this is bounded: with maxInFlight seconds unanswered, the deck stops reading Engine
// until the renderer answers.
func TestDeckKeepsAtMostMaxInFlightSecondsForTheRenderer(t *testing.T) {
	old := maxInFlight
	maxInFlight = 0.5 // 22050 frames
	t.Cleanup(func() { maxInFlight = old })
	engine, _ := fallbackEngine(200)
	src := &countingReader{r: bytes.NewReader(engine)}
	p := newPipeline(io.Discard)
	u := newUploader(src, p, 4<<20)
	defer u.stop()
	defer p.close()
	go io.Copy(io.Discard, u) // the transport takes everything; the renderer answers nothing yet
	for until := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
		p.mu.Lock()
		ready := p.eng.Channels > 0
		p.mu.Unlock()
		if ready || time.Now().After(until) {
			break
		}
	}
	if _, err := p.Write([]byte("session=x\n\npreparing=ready\nnumReturnChannels=4\n\n")); err != nil {
		t.Fatal(err)
	}
	settle := func() int64 {
		for last, i := int64(-1), 0; i < 100; i++ {
			time.Sleep(20 * time.Millisecond)
			if n := src.n.Load(); n == last {
				return n
			} else {
				last = n
			}
		}
		return src.n.Load()
	}
	perFrame := int64(len(engine)) / (200 * fallbackBlock)
	bound := int64(22050+fallbackBlock)*perFrame + 64<<10 // the bound, one block and one read ahead
	if n := settle(); n > bound || n >= int64(len(engine)) {
		t.Fatalf("the deck read %d of Engine's %d bytes with nothing answered (bound %d)", n, len(engine), bound)
	}
	before := src.n.Load()
	p.mu.Lock()
	owed := p.inFlight()
	p.mu.Unlock()
	reply := append([]byte(fmt.Sprintf("returnFrames=%d\n\n", owed)), make([]byte, owed*3*2)...)
	if _, err := p.Write(reply); err != nil {
		t.Fatal(err)
	}
	if n := settle(); n <= before {
		t.Fatalf("the renderer answered all %d frames and the deck still read nothing more (%d)", owed, n)
	}
}

type countingReader struct {
	r io.Reader
	n atomic.Int64
}

func (c *countingReader) Read(b []byte) (int, error) {
	n, err := c.r.Read(b)
	c.n.Add(int64(n))
	return n, err
}

// #197 round 4: the renderer's log tells its own write timeout (a deck that took no stems for responseWriteIdle)
// from a deck that hung up; round 3 called both "the deck closed the connection".
func TestRendererLogsADeckThatTookNoStems(t *testing.T) {
	old := responseWriteIdle
	responseWriteIdle = 200 * time.Millisecond
	t.Cleanup(func() { responseWriteIdle = old })
	b, s := protocolBackend(t, "")
	log := &syncLog{}
	b.Log = log
	in, send := io.Pipe()
	defer send.Close()
	req, err := http.NewRequest("POST", s.URL+"/v1/engine", in)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+secret)
	req.Header.Set("X-Stems-Protocol", Protocol)
	req.Header.Set(FramingHeader, "2")
	go func() {
		send.Write([]byte("numChannels=2\nsampleRate=44100\nmaxBlockSize=4096\n\n"))
		block := append([]byte("action=block\nnumSamples=4096\n\n"), make([]byte, 4096*2*2)...) // packed int16
		for i := 0; i < 4000; i++ {
			if _, err := send.Write(block); err != nil {
				return
			}
		}
	}()
	resp, err := s.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close() // and never read: the stems pile up until the renderer's write times out
	until := time.Now().Add(15 * time.Second)
	for !strings.Contains(log.String(), "renderer session") && time.Now().Before(until) {
		time.Sleep(10 * time.Millisecond)
	}
	if got := log.String(); !strings.Contains(got, "renderer session ended: the deck took no stems for 200ms") {
		t.Fatalf("log: %q", got)
	}
}
