package stems

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// #197 round 3: the first deck run with an 8 GB Mac sat at 97 % for 32 s. Engine had its stems; it waited for the
// renderer's own final reply, which a renderer short of memory sent late. Engine now ends once every frame is back.
func TestPipelineEndsEngineOnceEveryFrameIsBack(t *testing.T) {
	var out bytes.Buffer
	p := newPipeline(&out)
	p.unpacked()
	p.Write([]byte("session=x\n\n"))
	p.fromEngine([]byte("numChannels=1\nsampleRate=44100\nmaxBlockSize=4\n\n"))
	p.Write([]byte("numReturnChannels=4\n\n"))
	p.fromEngine(append([]byte("action=block\nnumSamples=4\n\n"), make([]byte, 16)...))
	p.fromEngine([]byte("action=done\n\n"))
	if p.EngineComplete() == nil {
		t.Fatal("Engine was ended before its frames came back")
	}
	p.Write(append([]byte("returnFrames=4\n\n"), make([]byte, 64)...))
	if err := p.EngineComplete(); err != nil {
		t.Fatalf("every frame is back, yet Engine still waits for the renderer: %v", err)
	}
	if p.Complete() == nil {
		t.Fatal("the renderer's own final reply has not come yet")
	}
	n := out.Len()
	p.Write([]byte("returnFrames=0\n\n")) // the renderer's final reply, late
	if err := p.Complete(); err != nil {
		t.Fatal(err)
	}
	if out.Len() != n {
		t.Fatalf("Engine got more after its final reply: %q", out.Bytes()[n:])
	}
	if _, err := p.Write(append([]byte("returnFrames=1\n\n"), make([]byte, 16)...)); err == nil {
		t.Fatal("frames after the end went unnoticed")
	}
}

// The renderer returns every frame and then stalls before its final reply, as the Mac mini did: the deck gives it
// endGrace, then Engine has a whole session and the helper reports success.
func TestProxyDoesNotWaitForAStalledRendererOnceEngineHasEveryFrame(t *testing.T) {
	grace := endGrace
	endGrace = 200 * time.Millisecond
	t.Cleanup(func() { endGrace = grace })
	worker := []string{"/bin/sh", "-c", `
printf 'session=FFFFFFFFFFFFFFFF\n\n'
while IFS= read -r l && [ -n "$l" ]; do :; done
printf 'preparing=ready\n\npreparing=ready\nnumReturnChannels=4\n\n'
while IFS= read -r l && [ -n "$l" ]; do :; done
dd bs=16 count=1 >/dev/null 2>&1
printf 'returnFrames=4\n\n'
dd if=/dev/zero bs=64 count=1 2>/dev/null
exec sleep 20
`}
	s := httptest.NewServer(&Backend{Secret: secret, Worker: worker, Slot: make(chan struct{}, 1)})
	defer s.Close()
	in, send := io.Pipe()
	defer send.Close()
	var out bytes.Buffer
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	done := make(chan error, 1)
	start := time.Now()
	go func() { done <- Proxy(ctx, s.URL, secret, in, &out) }()
	engine := append([]byte("numChannels=1\nsampleRate=44100\nmaxBlockSize=4\n\naction=block\nnumSamples=4\n\n"), make([]byte, 16)...)
	engine = append(engine, "action=done\n\n"...)
	send.Write(engine) // and stdin stays open, as Engine keeps it
	if err := <-done; err != nil || time.Since(start) > 5*time.Second {
		t.Fatalf("after %.1f s: %v", time.Since(start).Seconds(), err)
	}
	var seen Session
	seen.FeedIn(engine)
	seen.FeedOut(out.Bytes())
	if err := seen.Complete(); err != nil || seen.FramesOut != 4 {
		t.Fatalf("Engine's session: %v, %d frames", err, seen.FramesOut)
	}
}

// A renderer that stops taking the upload: the transport closes the connection and the reply's read only says "use
// of closed network connection"; the helper's error now names the write that timed out.
func TestProxyNamesWhyTheUploadStopped(t *testing.T) {
	idle := uploadWriteIdle
	uploadWriteIdle = 200 * time.Millisecond
	t.Cleanup(func() { uploadWriteIdle = idle })
	release := make(chan struct{})
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Stems-Protocol", Protocol)
		w.Header().Set(FramingHeader, "2")
		w.WriteHeader(http.StatusOK)
		br := bufio.NewReader(r.Body)
		for l, err := br.ReadString('\n'); err == nil && l != "\n"; l, err = br.ReadString('\n') {
		} // Engine's init header, as a renderer reads it before it answers
		greeting := "session=FFFFFFFFFFFFFFFF\n\npreparing=ready\nnumReturnChannels=4\n\n"
		frame := binary.BigEndian.AppendUint32([]byte{'D'}, uint32(len(greeting)))
		w.Write(append(frame, greeting...))
		w.(http.Flusher).Flush()
		<-release // and then never reads the upload again
	}))
	defer s.Close()
	defer close(release)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	err := Proxy(ctx, s.URL, secret, &endlessEngine{}, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "the upload stopped first: write tcp") || !strings.Contains(err.Error(), "i/o timeout") {
		t.Fatalf("got %v", err)
	}
}

// endlessEngine is Engine sending 4096-frame mono blocks without end.
type endlessEngine struct {
	pending []byte
	started bool
}

func (e *endlessEngine) Read(b []byte) (int, error) {
	if len(e.pending) == 0 {
		if !e.started {
			e.started = true
			e.pending = []byte("numChannels=1\nsampleRate=44100\nmaxBlockSize=4096\n\n")
		} else {
			e.pending = append([]byte("action=block\nnumSamples=4096\n\n"), make([]byte, 4096*4)...)
		}
	}
	n := copy(b, e.pending)
	e.pending = e.pending[n:]
	return n, nil
}
