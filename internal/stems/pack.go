package stems

// Packed sessions (X-Stems-Framing: 2) cross the network as int16: Engine's
// blocks on the way up, and three of the four stems on the way down. The deck
// rebuilds the fourth, melody, as Engine's own float32 input minus the other
// three, so the four Engine receives still sum to its input exactly. Uploads
// carry half the bytes and downloads 3/8.

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"
)

// packScale maps ±2.0 to int16: a stem may peak a little above its input.
const packScale = 16384

// packSamples rounds each float32 to int16 at packScale, half away from zero, clamped. Written
// without calls: q is a float32 times a power of two, so q+0.5 is exact and the truncation below
// equals math.Round followed by the clamp.
func packSamples(dst, src []byte) {
	le := binary.LittleEndian
	for len(src) >= 4 && len(dst) >= 2 {
		q := float64(math.Float32frombits(le.Uint32(src))) * packScale
		var v int16
		switch {
		case q >= math.MaxInt16:
			v = math.MaxInt16
		case q <= math.MinInt16:
			v = math.MinInt16
		case q >= 0:
			v = int16(q + 0.5)
		default:
			v = int16(q - 0.5)
		}
		le.PutUint16(dst, uint16(v))
		src, dst = src[4:], dst[2:]
	}
}

func unpackSample(b []byte) float32 { return float32(int16(binary.LittleEndian.Uint16(b))) / packScale }

func unpackSamples(dst, src []byte) []byte {
	for i := 0; i*2 < len(src); i++ {
		dst = binary.LittleEndian.AppendUint32(dst, math.Float32bits(unpackSample(src[i*2:])))
	}
	return dst
}

// unpackWriter restores the deck's int16 blocks to float32 for the worker.
type unpackWriter struct {
	w        io.Writer
	s        stream
	channels int
	cur      []byte
	want     int
	err      error
}

func newUnpackWriter(w io.Writer) *unpackWriter {
	u := &unpackWriter{w: w}
	u.s.keep = true
	u.s.data = func(b []byte) {
		if u.cur = append(u.cur, b...); len(u.cur) == u.want && u.err == nil {
			_, u.err = u.w.Write(unpackSamples(make([]byte, 0, u.want*2), u.cur))
		}
	}
	return u
}

func (u *unpackWriter) Write(b []byte) (int, error) {
	e := u.s.feed(b, func(f map[string]string) (int64, error) {
		if _, err := u.w.Write(u.s.raw); err != nil {
			return 0, err
		}
		if u.channels == 0 {
			c, err := count(f, "numChannels", 8)
			if err != nil || c == 0 {
				return 0, errors.New("stems pack: bad init header")
			}
			u.channels = int(c)
			return 0, nil
		}
		if f["action"] != "block" {
			return 0, nil
		}
		n, err := count(f, "numSamples", 1<<20)
		if err != nil {
			return 0, err
		}
		u.want, u.cur = int(n)*u.channels*2, u.cur[:0]
		return int64(u.want), nil
	})
	return len(b), cmpErr(e, u.err)
}

// packWriter rewrites the worker's replies before they leave the renderer. With aac set (#197), the worker's
// "aac=<n>" records (engine_aac.py) leave as aac(record) instead: 'A' frames, never in Engine's stream.
type packWriter struct {
	w          io.Writer
	s          stream
	planes     int // numReturnChannels: four stems per input channel
	cur        []byte
	want       int
	err        error
	aac        func([]byte) error
	inAAC      bool
	allowNoPCM bool
}

func newPackWriter(w io.Writer) *packWriter {
	p := &packWriter{w: w}
	p.s.keep = true
	p.s.data = func(b []byte) {
		p.cur = append(p.cur, b...)
		if len(p.cur) == p.want && p.err == nil && p.inAAC {
			p.err, p.inAAC = p.aac(p.cur), false
		} else if len(p.cur) == p.want && p.err == nil {
			// Stems are stem-major planes: the first 3/4 are vocals, bass, drums.
			out := make([]byte, p.want*3/8)
			packSamples(out, p.cur[:p.want*3/4])
			_, p.err = p.w.Write(out)
		}
	}
	return p
}

func (p *packWriter) Write(b []byte) (int, error) {
	e := p.s.feed(b, func(f map[string]string) (int64, error) {
		if v, ok := f["aac"]; ok {
			n, err := strconv.Atoi(v)
			if p.aac == nil || err != nil || n < 16 || n > maxFrame || len(f) != 1 {
				return 0, fmt.Errorf("stems pack: bad aac record %q", v)
			}
			p.want, p.cur, p.inAAC = n, p.cur[:0], true
			return int64(n), nil
		}
		if v, ok := f["numReturnChannels"]; ok {
			n, err := strconv.Atoi(v)
			if err != nil || n <= 0 || n > 64 || n%4 != 0 {
				return 0, fmt.Errorf("stems pack: bad numReturnChannels %q", v)
			}
			p.planes = n
		}
		if _, err := p.w.Write(p.s.raw); err != nil {
			return 0, err
		}
		v, ok := f["returnFrames"]
		if !ok {
			return 0, nil
		}
		n, err := count(f, "returnFrames", 1<<20)
		if err != nil || p.planes == 0 {
			return 0, fmt.Errorf("stems pack: bad returnFrames %q", v)
		}
		if f["pcm"] == "0" {
			if !p.allowNoPCM || p.aac == nil {
				return 0, errors.New("stems pack: unexpected pcm=0")
			}
			p.want, p.cur = 0, p.cur[:0]
			return 0, nil
		}
		p.want, p.cur = int(n)*p.planes*4, p.cur[:0]
		return int64(p.want), nil
	})
	return len(b), cmpErr(e, p.err)
}
