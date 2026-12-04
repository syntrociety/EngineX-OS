package compat

import (
	"encoding/binary"
	"fmt"
	"io"
	"math"
	"os"
	"strings"

	"github.com/Cd1s/EngineX-OS/internal/audioheader"
)

type AudioInfo struct {
	SampleRate, Channels, BitDepth, Bitrate int
	Samples                                 uint64
	Duration                                float64
	Format                                  string
	StartOffsetSamples                      int    `json:",omitempty"`
	RekordboxOffsetSamples                  int    `json:",omitempty"`
	OffsetClass                             string `json:",omitempty"`
}

// RekordboxOffset is how many samples a rekordbox position is ahead of the same sound in
// Engine's decode of this file. The USB import, the Link fill and a CDJ's shadow copy all
// subtract it, and nothing else: one file has one grid whichever way it reaches the deck.
func (i AudioInfo) RekordboxOffset() int {
	if i.Format == "mp3" {
		return i.RekordboxOffsetSamples
	}
	return i.StartOffsetSamples // AAC: the priming Engine's decoder trims
}

// AudioHeader visits only container headers. Large FLAC pictures and WAV data
// chunks are skipped with Seek; neither decoded audio nor pictures enter memory.
func AudioHeader(path string) (AudioInfo, error) {
	f, e := os.Open(path)
	if e != nil {
		return AudioInfo{}, e
	}
	defer f.Close()
	return AudioHeaderFile(f, path)
}

// AudioHeaderFile parses container headers from an already-open file handle.
func AudioHeaderFile(f *os.File, nameHint string) (AudioInfo, error) {
	st, e := f.Stat()
	if e != nil {
		return AudioInfo{}, e
	}
	if nameHint == "" {
		nameHint = f.Name()
	}
	return AudioHeaderReader(f, st.Size(), nameHint)
}

// AudioHeaderReader parses container headers from r (of declared total size) using
// bounded random reads.
func AudioHeaderReader(r io.ReaderAt, size int64, nameHint string) (AudioInfo, error) {
	sr := io.NewSectionReader(r, 0, size)
	baseOff, e := audioheader.SkipID3Seeker(sr, size)
	if e != nil {
		return AudioInfo{}, e
	}
	if size-baseOff < 12 {
		lower := strings.ToLower(nameHint)
		if strings.HasSuffix(lower, ".wav") || strings.HasSuffix(lower, ".wave") || strings.HasSuffix(lower, ".flac") || strings.HasSuffix(lower, ".aif") || strings.HasSuffix(lower, ".aiff") || strings.HasSuffix(lower, ".aifc") {
			return AudioInfo{}, fmt.Errorf("invalid WAV/FLAC/AIFF magic")
		}
		if strings.HasSuffix(lower, ".mp3") {
			return AudioInfo{}, fmt.Errorf("mp3: file too short")
		}
		return AudioInfo{}, nil
	}
	var b [12]byte
	if _, e = r.ReadAt(b[:], baseOff); e != nil {
		return AudioInfo{}, e
	}
	switch {
	case string(b[:4]) == "fLaC":
		return flacHeader(r, baseOff, size, nameHint)
	case (string(b[:4]) == "RIFF" || string(b[:4]) == "RF64") && string(b[8:12]) == "WAVE":
		return wavHeader(r, baseOff, size)
	case string(b[:4]) == "FORM" && (string(b[8:12]) == "AIFF" || string(b[8:12]) == "AIFC"):
		return aiffHeader(r, baseOff, size, string(b[8:12]) == "AIFC")
	default:
		lower := strings.ToLower(nameHint)
		if (IsMP4AudioPath(lower) || strings.HasSuffix(lower, ".aac")) && string(b[4:8]) == "ftyp" {
			// Leave export timing available when the MP4 header is unreadable.
			// The Link prefix reader still needs the error to request more bytes.
			info, _ := mp4AudioHeader(r, baseOff, size)
			return info, nil
		}
		if strings.HasSuffix(lower, ".wav") || strings.HasSuffix(lower, ".wave") || strings.HasSuffix(lower, ".flac") || strings.HasSuffix(lower, ".aif") || strings.HasSuffix(lower, ".aiff") || strings.HasSuffix(lower, ".aifc") {
			return AudioInfo{}, fmt.Errorf("invalid WAV/FLAC/AIFF magic")
		}
		if strings.HasSuffix(lower, ".mp3") {
			mp3, err := audioheader.ReadMP3(sr, size)
			if err != nil {
				return AudioInfo{}, err
			}
			return AudioInfo{
				SampleRate:             mp3.SampleRate,
				Channels:               mp3.Channels,
				Bitrate:                mp3.Bitrate,
				Samples:                mp3.Samples,
				Duration:               mp3.Duration,
				Format:                 "mp3",
				StartOffsetSamples:     mp3.StartOffsetSamples,
				RekordboxOffsetSamples: mp3.RekordboxOffsetSamples,
				OffsetClass:            mp3.OffsetClass,
			}, nil
		}
		return AudioInfo{}, nil // exported metadata remains authoritative for other codecs
	}
}

func extended80(b []byte) float64 {
	if len(b) < 10 || b[0]&0x80 != 0 {
		return 0
	}
	exp := int(binary.BigEndian.Uint16(b[:2]) & 0x7fff)
	mant := binary.BigEndian.Uint64(b[2:10])
	if exp == 0 && mant == 0 {
		return 0
	}
	if exp == 0x7fff {
		return math.NaN()
	}
	return math.Ldexp(float64(mant), exp-16383-63)
}

func aiffHeader(r io.ReaderAt, baseOff, size int64, aifc bool) (AudioInfo, error) {
	a := AudioInfo{Format: "aiff"}
	off := baseOff + 12
	gotComm, gotSSND := false, false
	var frames, ssndData uint64
	compressedCodec := false
	for off+8 <= size {
		var h [8]byte
		if _, e := r.ReadAt(h[:], off); e != nil {
			return a, e
		}
		n := uint64(binary.BigEndian.Uint32(h[4:]))
		name := string(h[:4])
		if n > uint64(size-off-8) {
			return a, fmt.Errorf("aiff: chunk %s exceeds file", name)
		}
		switch name {
		case "COMM":
			if n < 18 || (aifc && n < 22) {
				return a, fmt.Errorf("aiff: short COMM")
			}
			var b [22]byte
			if _, e := r.ReadAt(b[:min(n, 22)], off+8); e != nil {
				return a, e
			}
			if aifc {
				switch string(b[18:22]) {
				case "NONE", "twos", "sowt", "fl32", "FL32", "fl64", "FL64":
				default:
					compressedCodec = true
				}
			}
			a.Channels = int(binary.BigEndian.Uint16(b[:2]))
			frames = uint64(binary.BigEndian.Uint32(b[2:6]))
			a.BitDepth = int(binary.BigEndian.Uint16(b[6:8]))
			rate := extended80(b[8:18])
			if math.IsNaN(rate) || math.IsInf(rate, 0) || rate < 1 || rate > 768000 {
				return a, fmt.Errorf("aiff: invalid sample rate")
			}
			a.SampleRate = int(math.Round(rate))
			gotComm = true
		case "SSND":
			if n < 8 {
				return a, fmt.Errorf("aiff: short SSND")
			}
			var b [8]byte
			if _, e := r.ReadAt(b[:], off+8); e != nil {
				return a, e
			}
			skip := uint64(binary.BigEndian.Uint32(b[:4]))
			if 8+skip > n {
				return a, fmt.Errorf("aiff: SSND offset exceeds chunk")
			}
			ssndData = n - 8 - skip
			gotSSND = true
		}
		if gotComm && gotSSND {
			break
		}
		off += 8 + int64(n) + (int64(n) & 1)
	}
	if !gotComm || !gotSSND || a.Channels <= 0 || a.Channels > 16 || a.SampleRate <= 0 || a.SampleRate > 768000 || a.BitDepth <= 0 || a.BitDepth > 64 || frames == 0 {
		return a, fmt.Errorf("aiff: missing/invalid COMM or SSND")
	}
	if !compressedCodec {
		frameBytes := uint64(a.Channels) * uint64((a.BitDepth+7)/8)
		if frameBytes == 0 || ssndData < frameBytes || frames > ssndData/frameBytes {
			return a, fmt.Errorf("aiff: COMM frames exceed SSND data")
		}
	}
	a.Samples = frames
	a.Duration = float64(frames) / float64(a.SampleRate)
	if a.Duration > 1e7 {
		return a, fmt.Errorf("aiff: invalid duration")
	}
	a.Bitrate = int(uint64(a.SampleRate) * uint64(a.Channels) * uint64(a.BitDepth) / 1000)
	return a, nil
}

func wavHeader(r io.ReaderAt, baseOff, size int64) (AudioInfo, error) {
	a := AudioInfo{Format: "wav"}
	var data uint64
	var rfData uint64
	off := baseOff + 12
	gotFmt, gotData := false, false
	var blockAlign uint64
	for off+8 <= size {
		var h [8]byte
		if _, e := r.ReadAt(h[:], off); e != nil {
			return a, e
		}
		n := uint64(binary.LittleEndian.Uint32(h[4:]))
		name := string(h[:4])
		if name == "data" && n == 0xffffffff && rfData > 0 {
			n = rfData
		}
		if n > uint64(size-off-8) {
			return a, fmt.Errorf("wav: chunk %s exceeds file", name)
		}
		switch name {
		case "ds64":
			if n < 28 {
				return a, fmt.Errorf("wav: short ds64")
			}
			var b [28]byte
			if _, e := r.ReadAt(b[:], off+8); e != nil {
				return a, e
			}
			rfData = binary.LittleEndian.Uint64(b[8:])
		case "fmt ":
			if n < 16 {
				return a, fmt.Errorf("wav: short fmt")
			}
			b := make([]byte, min(n, 64))
			if _, e := r.ReadAt(b, off+8); e != nil {
				return a, e
			}
			tag := binary.LittleEndian.Uint16(b)
			a.Channels = int(binary.LittleEndian.Uint16(b[2:]))
			a.SampleRate = int(binary.LittleEndian.Uint32(b[4:]))
			a.Bitrate = int(uint64(binary.LittleEndian.Uint32(b[8:])) * 8 / 1000)
			a.BitDepth = int(binary.LittleEndian.Uint16(b[14:]))
			blockAlign = uint64(binary.LittleEndian.Uint16(b[12:]))
			if tag == 0xfffe {
				if n < 40 || binary.LittleEndian.Uint16(b[16:]) < 22 {
					return a, fmt.Errorf("wav: short extensible format")
				}
				tag = binary.LittleEndian.Uint16(b[24:])
				if v := int(binary.LittleEndian.Uint16(b[18:])); v > 0 {
					a.BitDepth = v
				}
			}
			if tag != 1 && tag != 3 {
				return a, fmt.Errorf("wav: unsupported format %#x", tag)
			}
			gotFmt = true
		case "data":
			data = n
			gotData = true
		}
		if gotFmt && gotData {
			break
		}
		off += 8 + int64(n) + (int64(n) & 1)
	}
	if !gotFmt || !gotData || a.Channels == 0 || a.SampleRate <= 0 || a.SampleRate > 768000 || a.BitDepth == 0 || blockAlign == 0 {
		return a, fmt.Errorf("wav: missing/invalid fmt or data")
	}
	a.Samples = data / blockAlign
	a.Duration = float64(a.Samples) / float64(a.SampleRate)
	return a, nil
}

func flacHeader(r io.ReaderAt, baseOff, size int64, nameHint string) (AudioInfo, error) {
	a := AudioInfo{Format: "flac"}
	off := baseOff + 4
	found := false
	for off+4 <= size {
		var h [4]byte
		if _, e := r.ReadAt(h[:], off); e != nil {
			return a, e
		}
		n := int64(h[1])<<16 | int64(h[2])<<8 | int64(h[3])
		if n > size-off-4 {
			return a, fmt.Errorf("flac: metadata exceeds file")
		}
		if h[0]&0x7f == 0 {
			if n != 34 {
				return a, fmt.Errorf("flac: invalid STREAMINFO")
			}
			var b [34]byte
			if _, e := r.ReadAt(b[:], off+4); e != nil {
				return a, e
			}
			v := binary.BigEndian.Uint64(b[10:])
			a.SampleRate = int(v >> 44)
			a.Channels = int(v>>41&7) + 1
			a.BitDepth = int(v>>36&31) + 1
			a.Samples = v & 0xfffffffff
			if a.SampleRate == 0 || a.SampleRate > 768000 {
				return a, fmt.Errorf("flac: invalid sample rate")
			}
			a.Duration = float64(a.Samples) / float64(a.SampleRate)
			if a.Duration > 1e7 {
				return a, fmt.Errorf("flac: invalid duration")
			}
			found = true
		}
		off += 4 + n
		if h[0]&0x80 != 0 {
			if !found {
				return a, fmt.Errorf("flac: missing STREAMINFO")
			}
			if a.Duration > 0 {
				a.Bitrate = int(float64(size-off) * 8 / a.Duration / 1000)
			}
			return a, nil
		}
	}
	return a, fmt.Errorf("flac: truncated metadata %s", strings.TrimSpace(nameHint))
}
