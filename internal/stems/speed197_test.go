package stems

import (
	"bytes"
	"encoding/binary"
	"io"
	"math"
	"math/rand"
	"runtime"
	"testing"
)

// countingWriter records every Write, as the syscalls Engine's pipe would see.
type countingWriter struct {
	writes []int
	all    bytes.Buffer
}

func (c *countingWriter) Write(b []byte) (int, error) {
	c.writes = append(c.writes, len(b))
	return c.all.Write(b)
}

// #197: every reply to Engine is one write. The reply used to be a header write and one write
// per plane (nine for stereo, eight of them empty while the renderer is still separating its
// first window), each a syscall and a wake-up for Engine.
func TestPipelineRepliesInOneWrite(t *testing.T) {
	var out countingWriter
	p := newPipeline(&out)
	p.unpacked()
	feed := func(b []byte) {
		if _, err := p.fromEngine(b); err != nil {
			t.Fatal(err)
		}
	}
	const block, planes = 8, 8 // stereo: eight return planes
	if _, err := p.Write([]byte("session=FFFFFFFFFFFFFFFF\n\n")); err != nil {
		t.Fatal(err)
	}
	feed([]byte("numChannels=2\nsampleRate=44100\nmaxBlockSize=8\n\n"))
	if _, err := p.Write([]byte("preparing=ready\n\npreparing=ready\nnumReturnChannels=8\n\n")); err != nil {
		t.Fatal(err)
	}
	out.writes = nil
	blockMsg := append([]byte("action=block\nnumSamples=8\n\n"), make([]byte, block*2*4)...)

	// Nothing separated yet: the reply is the header alone.
	feed(blockMsg)
	if len(out.writes) != 1 || out.writes[0] != len("returnFrames=0\n\n") {
		t.Fatalf("an empty reply took writes %v, want one of %d bytes", out.writes, len("returnFrames=0\n\n"))
	}

	// The renderer returns 8 frames: header and eight planes in a single write.
	out.writes = nil
	reply := append([]byte("returnFrames=8\n\n"), make([]byte, 8*planes*4)...)
	if _, err := p.Write(reply); err != nil {
		t.Fatal(err)
	}
	out.writes = nil
	feed(blockMsg)
	want := len("returnFrames=8\n\n") + 8*planes*4
	if len(out.writes) != 1 || out.writes[0] != want {
		t.Fatalf("a full reply took writes %v, want one of %d bytes", out.writes, want)
	}
}

// refPack is packSamples as it was before #197: math.Round, then clamp.
func refPack(dst, src []byte) {
	for i := 0; i*4 < len(src); i++ {
		f := float64(math.Float32frombits(binary.LittleEndian.Uint32(src[i*4:])))
		q := math.Round(f * packScale)
		q = math.Max(math.MinInt16, math.Min(math.MaxInt16, q))
		binary.LittleEndian.PutUint16(dst[i*2:], uint16(int16(q)))
	}
}

// The call-free packSamples rounds exactly as math.Round did: half away from zero, clamped,
// including the values next to every rounding boundary and the clamp.
func TestPackSamplesMatchesMathRound(t *testing.T) {
	var vals []float32
	for _, q := range []float64{0, 0.25, 0.5, 1, 1.5, 2.5, 100.5, 32766.5, 32767, 32767.5, 40000, 1e30} {
		for _, s := range []float64{1, -1} {
			f := float32(s * q / packScale)
			vals = append(vals, f, math.Nextafter32(f, 0), math.Nextafter32(f, 10), math.Nextafter32(f, -10))
		}
	}
	vals = append(vals, float32(math.Inf(1)), float32(math.Inf(-1)), float32(math.Copysign(0, -1)), math.SmallestNonzeroFloat32)
	r := rand.New(rand.NewSource(197))
	for len(vals) < 200000 {
		vals = append(vals, float32((r.Float64()*2-1)*2.1))
	}
	src := f32s(vals)
	got, want := make([]byte, len(vals)*2), make([]byte, len(vals)*2)
	packSamples(got, src)
	refPack(want, src)
	for i := range vals {
		if got[2*i] != want[2*i] || got[2*i+1] != want[2*i+1] {
			t.Fatalf("sample %d (%v): packed %x, math.Round gives %x", i, vals[i], got[2*i:2*i+2], want[2*i:2*i+2])
		}
	}
}

// A packed block costs little garbage: the queue reuses its memory as Engine takes frames and the
// upload buffer is reused. (Each block used to allocate its input copy, grown planes and a fresh
// upstream slice, tens of kilobytes that the collector then had to chase.)
func TestPipelinePackedBlockAllocatesLittle(t *testing.T) {
	p := newPipeline(io.Discard)
	p.Write([]byte("session=FFFFFFFFFFFFFFFF\n\n"))
	p.fromEngine([]byte("numChannels=1\nsampleRate=44100\nmaxBlockSize=1024\n\n"))
	p.Write([]byte("preparing=ready\n\npreparing=ready\nnumReturnChannels=4\n\n"))
	blk := append([]byte("action=block\nnumSamples=1024\n\n"), make([]byte, 1024*4)...)
	rep := append([]byte("returnFrames=1024\n\n"), make([]byte, 1024*3*2)...)
	step := func() {
		if _, err := p.fromEngine(blk); err != nil {
			t.Fatal(err)
		}
		if _, err := p.Write(rep); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 100; i++ { // warm up: capacities settle
		step()
	}
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	const blocks = 500
	for i := 0; i < blocks; i++ {
		step()
	}
	runtime.ReadMemStats(&after)
	if per := (after.TotalAlloc - before.TotalAlloc) / blocks; per > 8192 {
		t.Fatalf("%d bytes allocated per block, want under %d", per, 8192)
	}
}
