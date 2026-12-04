package stems

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"sync"
	"testing"
	"time"
)

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) count(sub string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return bytes.Count(l.b.Bytes(), []byte(sub))
}

// pipeListener serves connections handed to it, here the server ends of net.Pipe.
type pipeListener struct {
	ch   chan net.Conn
	done chan struct{}
	once *sync.Once
}

func newPipeListener() pipeListener {
	return pipeListener{make(chan net.Conn, 1), make(chan struct{}), new(sync.Once)}
}

func (l pipeListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.ch:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}
func (l pipeListener) Close() error   { l.once.Do(func() { close(l.done) }); return nil }
func (l pipeListener) Addr() net.Addr { return &net.TCPAddr{} }

// #197: Engine's feed must not wait for the network or for a busy renderer. The renderer here
// greets, then stops reading its upload (a worker separating a 10 s window does exactly that,
// and its receive window closes). The connection is a net.Pipe, which holds no bytes at all, so
// any unread upload blocks the sender at once. The deck still answers every block Engine sends,
// for as many blocks as its upload buffer holds, instead of stalling Engine as soon as the
// transport cannot write (it used to read Engine's stdin only when the transport asked for body).
func TestEngineFeedDoesNotWaitForTheUpload(t *testing.T) {
	release := make(chan struct{})
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := http.NewResponseController(w).EnableFullDuplex(); err != nil {
			t.Error(err)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("X-Stems-Protocol", Protocol)
		w.Header().Set(FramingHeader, "2")
		w.WriteHeader(200)
		fw := frameWriter{w}
		fw.frame('D', []byte("session=FFFFFFFFFFFFFFFF\n\n"))
		http.NewResponseController(w).Flush()
		// Engine's init header comes first; the worker answers it, then reads no more.
		var init []byte
		for one := make([]byte, 1); !bytes.HasSuffix(init, []byte("\n\n")); {
			if _, err := io.ReadFull(r.Body, one); err != nil {
				return
			}
			init = append(init, one...)
		}
		fw.frame('D', []byte("preparing=ready\n\npreparing=ready\nnumReturnChannels=4\n\n"))
		http.NewResponseController(w).Flush()
		<-release
		io.Copy(io.Discard, r.Body)
	})}
	l := newPipeListener()
	go srv.Serve(l)
	defer srv.Close()
	defer close(release)
	prev := dialStems
	dialStems = func(context.Context, string, string) (net.Conn, error) {
		client, server := net.Pipe()
		l.ch <- server
		return client, nil
	}
	defer func() { dialStems = prev }()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	stdin, feed := io.Pipe()
	var out lockedBuffer
	proxyDone := make(chan error, 1)
	go func() { proxyDone <- Proxy(ctx, "http://renderer.test", "", stdin, &out) }()
	defer func() { cancel(); feed.Close(); <-proxyDone }()

	waitFor := func(what string, ok func() bool) {
		t.Helper()
		for deadline := time.Now().Add(10 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for %s", what)
			}
		}
	}
	waitFor("the renderer's greeting", func() bool { return out.count("session=") > 0 })

	const blocks = 1500 // 3 MB of packed upload: the deck's upload buffer holds 4 MB
	go func() {
		feed.Write([]byte("numChannels=1\nsampleRate=44100\nmaxBlockSize=1024\n\n"))
		for deadline := time.Now().Add(10 * time.Second); out.count("numReturnChannels=4") == 0; time.Sleep(5 * time.Millisecond) {
			if time.Now().After(deadline) { // the test's own wait below reports it
				return
			}
		}
		blk := append([]byte("action=block\nnumSamples=1024\n\n"), make([]byte, 1024*4)...)
		for i := 0; i < blocks; i++ {
			if _, err := feed.Write(blk); err != nil {
				return
			}
		}
	}()
	waitFor("a reply to every block while the renderer reads nothing", func() bool { return out.count("returnFrames=0\n\n") >= blocks })
}
