package main

import (
	"bytes"
	"io"
	"testing"

	"github.com/Cd1s/EngineX-OS/internal/stems"
)

// The null worker is a worker as far as Engine's dialect goes: every input frame comes back, as four
// stems, after the held-back start, and the session closes with returnFrames=0.
func TestNullWorkerCompletesASession(t *testing.T) {
	for _, ch := range []string{"1", "2"} {
		in := "numChannels=" + ch + "\nsampleRate=8000\nmaxBlockSize=256\n\n"
		pcm := bytes.Repeat([]byte{0, 0, 0x80, 0x3f}, 256*int(ch[0]-'0'))
		for i := 0; i < 40; i++ { // 40 blocks = 1.28 s; the first 0.5 s come back empty
			in += "action=block\nnumSamples=256\n\n" + string(pcm)
		}
		in += "action=done\n\n"
		var out bytes.Buffer
		if err := nullWorker(bytes.NewReader([]byte(in)), &out, 0.5); err != nil && err != io.EOF {
			t.Fatal(err)
		}
		s := &stems.Session{}
		s.FeedIn([]byte(in))
		s.FeedOut(out.Bytes())
		if err := s.Complete(); err != nil {
			t.Fatalf("%s channels: %v (%s)", ch, err, s)
		}
	}
}
