package main

// -loopback gives the probe a renderer of its own, so a deck can time its stems-processor with nothing else
// installed (no Python, no second computer): the real stems.Backend over HTTP on 127.0.0.1, packing and framing
// included, whose worker is this binary again with -null-worker. The null worker keeps the shape of the real one
// (the first `latency` seconds come back empty, as with the 10 s window; after that every block gets up to
// maxBlockSize frames and four stems) but separates nothing, so what the probe times is the deck's side.

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"

	"github.com/Cd1s/EngineX-OS/internal/stems"
)

const loopbackSecret = "stems-probe-loopback-0123456789abcdef"

// startLoopback serves the instant renderer and returns the environment that points a client at it.
func startLoopback(latency float64) (env []string, stop func(), err error) {
	self, err := os.Executable()
	if err != nil {
		return nil, nil, err
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, nil, err
	}
	b := &stems.Backend{Secret: loopbackSecret, Worker: []string{self, "-null-worker", "-latency", strconv.FormatFloat(latency, 'f', -1, 64)},
		Slot: make(chan struct{}, 1), Name: stems.Neural, Log: io.Discard}
	srv := &http.Server{Handler: b}
	go srv.Serve(l)
	return []string{"ENGINEX_STEMS_URL=http://" + l.Addr().String(), "ENGINEX_STEMS_TOKEN=" + loopbackSecret}, func() { srv.Close() }, nil
}

func readHeader(r *bufio.Reader) (map[string]string, error) {
	f := map[string]string{}
	for {
		l, err := r.ReadString('\n')
		if err != nil {
			return nil, err
		}
		if l = strings.TrimRight(l, "\r\n"); l == "" {
			if len(f) == 0 {
				continue
			}
			return f, nil
		}
		k, v, _ := strings.Cut(l, "=")
		f[k] = v
	}
}

// nullWorker speaks Engine's child dialect as tools/stems/worker.py does and returns the input as four stems.
func nullWorker(in io.Reader, out io.Writer, latency float64) error {
	r, w := bufio.NewReaderSize(in, 64<<10), bufio.NewWriterSize(out, 64<<10)
	w.WriteString("session=FFFFFFFFFFFFFFFF\n\n")
	w.Flush()
	init, err := readHeader(r)
	if err != nil {
		return err
	}
	ch, _ := strconv.Atoi(init["numChannels"])
	rate, _ := strconv.ParseFloat(init["sampleRate"], 64)
	maxBlock, _ := strconv.Atoi(init["maxBlockSize"])
	if ch < 1 || ch > 2 || rate < 8000 || maxBlock < 1 {
		return errors.New("null worker: bad init header")
	}
	fmt.Fprintf(w, "preparing=ready\n\npreparing=ready\nnumReturnChannels=%d\n\n", 4*ch)
	w.Flush()
	lag := int(latency * rate)
	queue := make([][]byte, ch) // each channel's frames still to be returned, float32
	received, sent := 0, 0
	reply := func(n int) {
		fmt.Fprintf(w, "returnFrames=%d\n\n", n)
		for stem := 0; stem < 4; stem++ {
			for c := 0; c < ch; c++ {
				w.Write(queue[c][:n*4])
			}
		}
		for c := range queue {
			queue[c] = queue[c][n*4:]
		}
		sent += n
		w.Flush()
	}
	for {
		f, err := readHeader(r)
		if err != nil {
			return err
		}
		switch f["action"] {
		case "block":
			n, err := strconv.Atoi(f["numSamples"])
			if err != nil || n < 0 || n > maxBlock {
				return errors.New("null worker: bad block")
			}
			for c := 0; c < ch; c++ {
				blk := make([]byte, n*4)
				if _, err := io.ReadFull(r, blk); err != nil {
					return err
				}
				queue[c] = append(queue[c], blk...)
			}
			received += n
			reply(max(0, min(maxBlock, received-lag-sent)))
		case "done":
			for len(queue[0]) > 0 {
				reply(min(maxBlock, len(queue[0])/4))
			}
			reply(0)
			return nil
		default:
			return errors.New("null worker: unknown action")
		}
	}
}
