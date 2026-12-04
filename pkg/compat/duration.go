package compat

import (
	"encoding/binary"
	"errors"
	"io"
	"math"
	"os"
	"strings"

	"github.com/Cd1s/EngineX-OS/internal/audioheader"
)

// ErrRangeUnavailable reports that a partial reader does not hold a requested
// byte offset yet (for example, an unfetched HTTP byte range).
var ErrRangeUnavailable = errors.New("compat: byte range not fetched")

const (
	durationProbeMaxID3   = 16 << 20
	durationProbeChunk    = 96 << 10
	durationProbeMaxTail  = 256 << 10
	oggTailScanBytes      = 64 << 10
	minValidDurationSec   = 0.01
	maxValidDurationSec   = 86400
	id3v1TrailerBytes     = 128
	maxChainedID3SkipHint = 8
	mp3SyncScanBytes      = 64 << 10
	mp3FrameMask          = 0xfffe0c00
	mp3StrictPairMask     = 0xfffe0ccf
	mp3MinCBRProbeFrames  = 8
)

var mp3BitrateTab = [2][3][15]int{
	{
		{0, 32, 64, 96, 128, 160, 192, 224, 256, 288, 320, 352, 384, 416, 448},
		{0, 32, 48, 56, 64, 80, 96, 112, 128, 160, 192, 224, 256, 320, 384},
		{0, 32, 40, 48, 56, 64, 80, 96, 112, 128, 160, 192, 224, 256, 320},
	},
	{
		{0, 32, 48, 56, 64, 80, 96, 112, 128, 144, 160, 176, 192, 224, 256},
		{0, 8, 16, 24, 32, 40, 48, 56, 64, 80, 96, 112, 128, 144, 160},
		{0, 8, 16, 24, 32, 40, 48, 56, 64, 80, 96, 112, 128, 144, 160},
	},
}

var mp3FreqTab = [3]int{44100, 48000, 32000}

func decodeMP3FrameHeader(h uint32) (frameSize, spf, sampleRate, kbps int, ok bool) {
	if h&0xffe00000 != 0xffe00000 {
		return 0, 0, 0, 0, false
	}
	verBits := (h >> 19) & 3
	layerBits := (h >> 17) & 3
	bitrateIdx := (h >> 12) & 0xf
	srIdx := (h >> 10) & 3
	if verBits == 1 || layerBits == 0 || bitrateIdx == 0 || bitrateIdx == 0xf || srIdx == 3 {
		return 0, 0, 0, 0, false
	}
	var lsf, mpeg25 int
	switch verBits {
	case 3:
		lsf, mpeg25 = 0, 0
	case 2:
		lsf, mpeg25 = 1, 0
	default:
		lsf, mpeg25 = 1, 1
	}
	layer := int(4 - layerBits)
	sampleRate = mp3FreqTab[srIdx] >> (lsf + mpeg25)
	if sampleRate <= 0 {
		return 0, 0, 0, 0, false
	}
	kbps = mp3BitrateTab[lsf][layer-1][bitrateIdx]
	if kbps <= 0 {
		return 0, 0, 0, 0, false
	}
	padding := int((h >> 9) & 1)
	switch layer {
	case 1:
		frameSize = ((kbps*12000)/sampleRate + padding) * 4
		spf = 384
	case 2:
		frameSize = (kbps*144000)/sampleRate + padding
		spf = 1152
	default:
		frameSize = (kbps*144000)/(sampleRate<<lsf) + padding
		if lsf == 0 {
			spf = 1152
		} else {
			spf = 576
		}
	}
	if frameSize < 4 {
		return 0, 0, 0, 0, false
	}
	return frameSize, spf, sampleRate, kbps, true
}

func fillContiguous(r io.ReaderAt, dst []byte, off int64) int {
	filled := 0
	for filled < len(dst) {
		n, err := r.ReadAt(dst[filled:], off+int64(filled))
		if n > 0 {
			filled += n
		}
		if err == nil || errors.Is(err, io.EOF) {
			if n == 0 {
				break
			}
			continue
		}
		if !errors.Is(err, ErrRangeUnavailable) {
			break
		}
		progressed := false
		for step := min(4096, len(dst)-filled); step >= 1; step /= 4 {
			for filled < len(dst) {
				try := min(step, len(dst)-filled)
				sn, serr := r.ReadAt(dst[filled:filled+try], off+int64(filled))
				if sn > 0 {
					filled += sn
					progressed = true
				}
				if serr != nil {
					break
				}
			}
		}
		if !progressed || filled < len(dst) {
			break
		}
	}
	return filled
}

func mp3NoXingDurationMS(r io.ReaderAt, size int64) int64 {
	sr := io.NewSectionReader(r, 0, size)
	baseOff, id3Err := audioheader.SkipID3Seeker(sr, size)
	if id3Err != nil || size <= baseOff+4 {
		return 0
	}
	audioEnd := size
	if size-baseOff > id3v1TrailerBytes {
		var tag [3]byte
		if _, err := r.ReadAt(tag[:], size-id3v1TrailerBytes); err == nil && string(tag[:]) == "TAG" {
			audioEnd = size - id3v1TrailerBytes
		}
	}
	winCap := int(min(audioEnd-baseOff, int64(mp3SyncScanBytes+2888)))
	win := make([]byte, winCap)
	winRead := fillContiguous(r, win, baseOff)
	win = win[:winRead]

	startOff := int64(-1)
	var firstHdr uint32
	for i := 0; i+4 <= len(win) && i < mp3SyncScanBytes; i++ {
		h1 := binary.BigEndian.Uint32(win[i : i+4])
		fs, _, _, _, ok := decodeMP3FrameHeader(h1)
		if !ok {
			continue
		}
		next := i + fs
		if next+4 <= len(win) {
			if i == 0 && baseOff+int64(next)+id3v1TrailerBytes == size && string(win[next:next+3]) == "TAG" {
				startOff, firstHdr = baseOff+int64(i), h1
				break
			}
			h2 := binary.BigEndian.Uint32(win[next : next+4])
			if _, _, _, _, ok2 := decodeMP3FrameHeader(h2); ok2 && (h1&mp3StrictPairMask) == (h2&mp3StrictPairMask) {
				startOff, firstHdr = baseOff+int64(i), h1
				break
			}
		} else if i == 0 && baseOff+int64(next) == audioEnd {
			startOff, firstHdr = baseOff+int64(i), h1
			break
		}
	}
	if startOff < 0 {
		return 0
	}

	const scanChunk = 16 << 10
	var (
		buf            [scanChunk]byte
		bufOff         = int64(-1)
		bufLen         = 0
		pos            = startOff
		frames         uint64
		totalSamples   uint64
		firstSR        int
		firstKbps      int
		sawVBR         bool
		partial        bool
		reachedEnd     bool
		stoppedInvalid bool
	)
	readSlice := func(off int64, need int) ([]byte, bool) {
		if off+int64(need) > audioEnd {
			return nil, false
		}
		if bufOff < 0 || off < bufOff || off+int64(need) > bufOff+int64(bufLen) {
			want := int(min(audioEnd-off, int64(scanChunk)))
			n := fillContiguous(r, buf[:want], off)
			bufOff = off
			bufLen = n
		}
		if off >= bufOff && off+int64(need) <= bufOff+int64(bufLen) {
			idx := int(off - bufOff)
			return buf[idx : idx+need], true
		}
		return nil, false
	}

	for pos+4 <= audioEnd {
		hdr, okRead := readSlice(pos, 4)
		if !okRead {
			partial = true
			break
		}
		if pos+id3v1TrailerBytes == size && string(hdr[:3]) == "TAG" {
			reachedEnd = true
			break
		}
		if string(hdr[:4]) == "APET" {
			if ape, okApe := readSlice(pos, 8); okApe && string(ape) == "APETAGEX" {
				reachedEnd = true
				break
			}
		}
		h := binary.BigEndian.Uint32(hdr)
		fs, spf, sr, kbps, ok := decodeMP3FrameHeader(h)
		if !ok || (frames > 0 && ((h&mp3FrameMask) != (firstHdr&mp3FrameMask) || sr != firstSR)) {
			stoppedInvalid = true
			break
		}
		if frames == 0 {
			firstSR = sr
			firstKbps = kbps
		} else if kbps != firstKbps {
			sawVBR = true
		}
		if pos+int64(fs) > audioEnd {
			if canReadAt(r, audioEnd-1) {
				reachedEnd = true
			} else {
				partial = true
			}
			break
		}
		frames++
		totalSamples += uint64(spf)
		pos += int64(fs)
		if pos+4 > audioEnd {
			if pos == audioEnd || canReadAt(r, audioEnd-1) {
				reachedEnd = true
			} else {
				partial = true
			}
			break
		}
	}
	if frames == 0 || firstSR <= 0 {
		return 0
	}
	// Exact frame count on a complete local/small file covers both CBR and VBR without Xing.
	if reachedEnd && !stoppedInvalid {
		return clampDurationMS(float64(totalSamples) / float64(firstSR))
	}
	// On bounded remote prefixes, refuse CBR extrapolation if any frame bitrate varied or too few frames were inspected.
	if sawVBR || stoppedInvalid || !partial || frames < mp3MinCBRProbeFrames || firstKbps <= 0 {
		return 0
	}
	audioBytes := audioEnd - startOff
	if audioBytes <= 0 {
		return 0
	}
	return clampDurationMS(float64(audioBytes) * 8.0 / float64(firstKbps*1000))
}

func clampDurationMS(sec float64) int64 {
	if math.IsNaN(sec) || math.IsInf(sec, 0) || sec < minValidDurationSec || sec > maxValidDurationSec {
		return 0
	}
	return int64(math.Round(sec * 1000))
}

// AudioDurationFile returns the duration in milliseconds of the audio file at path,
// or 0 if its headers do not carry a valid duration.
func AudioDurationFile(path string) int64 {
	f, err := os.Open(path)
	if err != nil {
		return 0
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return 0
	}
	return AudioDurationFromReader(f, st.Size(), path)
}

// AudioDurationFromReader inspects audio container headers in r (of total byte size)
// and returns the duration in milliseconds, or 0 if unavailable.
//
// In addition to AudioHeaderReader's Xing/VBRI/FLAC/WAV/AIFF/M4A checks, it verifies
// consecutive MP3 frames before falling back to CBR size/bitrate on partial streams
// (leaving VBR unknown until local full-file frame counting) and inspects page 0 + tail
// granule_position for Ogg Vorbis/Opus files.
func AudioDurationFromReader(r io.ReaderAt, size int64, nameHint string) int64 {
	if r == nil || size <= 0 {
		return 0
	}
	lower := strings.ToLower(nameHint)
	if strings.HasSuffix(lower, ".ogg") {
		return clampDurationMS(oggDurationSeconds(r, size))
	}

	info, err := AudioHeaderReader(r, size, nameHint)
	if (err == nil || (info.Format == "flac" && errors.Is(err, ErrRangeUnavailable))) && info.Duration > 0 {
		return clampDurationMS(info.Duration)
	}
	if err == nil && info.Format == "mp3" && info.Duration == 0 && info.Bitrate > 0 {
		return mp3NoXingDurationMS(r, size)
	}
	return 0
}

func oggPage0Info(r io.ReaderAt, size int64) (sampleRate uint32, preSkip uint64, serial uint32, ok bool) {
	if size < 35 {
		return 0, 0, 0, false
	}
	headLen := int(min(size, 4096))
	head := make([]byte, headLen)
	if n, err := r.ReadAt(head, 0); err != nil && n < 35 {
		return 0, 0, 0, false
	}
	if string(head[:4]) != "OggS" || head[4] != 0 || head[5]&0x02 == 0 {
		return 0, 0, 0, false
	}
	nsegs := int(head[26])
	hdrEnd := 27 + nsegs
	if len(head) <= hdrEnd {
		return 0, 0, 0, false
	}
	serial = binary.LittleEndian.Uint32(head[14:18])
	payload := head[hdrEnd:]
	if len(payload) >= 16 && string(payload[:7]) == "\x01vorbis" {
		sr := binary.LittleEndian.Uint32(payload[12:16])
		if sr >= 8000 && sr <= 384000 {
			return sr, 0, serial, true
		}
		return 0, 0, 0, false
	}
	if len(payload) >= 19 && string(payload[:8]) == "OpusHead" {
		pre := uint64(binary.LittleEndian.Uint16(payload[10:12]))
		return 48000, pre, serial, true
	}
	return 0, 0, 0, false
}

func oggDurationSeconds(r io.ReaderAt, size int64) float64 {
	sr, preSkip, serial, ok := oggPage0Info(r, size)
	if !ok {
		return 0
	}
	tailStart := max(int64(0), size-oggTailScanBytes)
	tailLen := int(size - tailStart)
	tail := make([]byte, tailLen)
	if n, err := r.ReadAt(tail, tailStart); err != nil && n < tailLen {
		return 0
	}
	for i := len(tail) - 27; i >= 0; i-- {
		if tail[i] != 'O' || tail[i+1] != 'g' || tail[i+2] != 'g' || tail[i+3] != 'S' {
			continue
		}
		if tail[i+4] != 0 || tail[i+5] > 0x07 {
			continue
		}
		if binary.LittleEndian.Uint32(tail[i+14:i+18]) != serial {
			continue
		}
		if 27+int(tail[i+26]) > len(tail)-i {
			continue
		}
		granule := int64(binary.LittleEndian.Uint64(tail[i+6 : i+14]))
		if granule <= 0 {
			continue
		}
		samples := uint64(granule)
		if samples > preSkip {
			samples -= preSkip
		}
		return float64(samples) / float64(sr)
	}
	return 0
}

func canReadAt(r io.ReaderAt, off int64) bool {
	if off < 0 {
		return false
	}
	var b [1]byte
	n, err := r.ReadAt(b[:], off)
	return err == nil && n == 1
}

// NextRangeHint suggests at most one bounded follow-up byte range [start, start+length-1]
// when a prefix read did not reach the metadata needed for AudioDurationFromReader
// (for example, an ID3v2 tag larger than the prefix, a trailing MP4 moov box, or an
// Ogg file tail).
func NextRangeHint(r io.ReaderAt, size int64, nameHint string) (start, length int64, ok bool) {
	if r == nil || size <= 0 {
		return 0, 0, false
	}
	var off int64
	for count := 0; count < maxChainedID3SkipHint && off+10 <= size; count++ {
		if !canReadAt(r, off) {
			break
		}
		var h [10]byte
		if _, err := r.ReadAt(h[:], off); err != nil {
			break
		}
		if string(h[:3]) != "ID3" || h[3] < 2 || h[3] > 4 {
			break
		}
		if (h[6]|h[7]|h[8]|h[9])&0x80 != 0 {
			break
		}
		n := int64(h[6])<<21 | int64(h[7])<<14 | int64(h[8])<<7 | int64(h[9])
		if n > durationProbeMaxID3 {
			break
		}
		next := off + 10 + n
		if h[5]&0x10 != 0 && h[3] == 4 {
			next += 10
		}
		if next >= size {
			break
		}
		off = next
	}
	if off > 0 && off < size && off <= durationProbeMaxID3 && !canReadAt(r, off) {
		return off, min(size-off, durationProbeChunk), true
	}

	lower := strings.ToLower(nameHint)
	if IsMP4AudioPath(lower) || strings.HasSuffix(lower, ".aac") {
		var hdr [12]byte
		if off+12 <= size && canReadAt(r, off+11) && func() bool { _, e := r.ReadAt(hdr[:], off); return e == nil }() && string(hdr[4:8]) == "ftyp" {
			pos := off
			for n := 0; pos <= size-8 && n < 4096; n++ {
				if !canReadAt(r, pos+7) {
					break
				}
				var b [16]byte
				if _, err := r.ReadAt(b[:8], pos); err != nil {
					break
				}
				boxSize, head := uint64(binary.BigEndian.Uint32(b[:4])), int64(8)
				switch boxSize {
				case 0:
					boxSize = uint64(size - pos)
				case 1:
					if pos > size-16 || !canReadAt(r, pos+15) {
						boxSize = 0
						break
					}
					if _, err := r.ReadAt(b[8:], pos+8); err != nil {
						boxSize = 0
						break
					}
					boxSize, head = binary.BigEndian.Uint64(b[8:]), 16
				}
				if boxSize < uint64(head) || boxSize > uint64(size-pos) {
					break
				}
				end := pos + int64(boxSize)
				kind := string(b[4:8])
				if kind == "moov" {
					dataStart := pos + head
					if (!canReadAt(r, dataStart) || !canReadAt(r, end-1)) && end > dataStart {
						return dataStart, min(end-dataStart, durationProbeMaxTail), true
					}
					return 0, 0, false
				}
				if kind == "mdat" && end < size && !canReadAt(r, end) {
					return end, min(size-end, durationProbeMaxTail), true
				}
				pos = end
			}
			if size > durationProbeChunk {
				tStart := max(int64(0), size-(128<<10))
				if !canReadAt(r, tStart) {
					return tStart, min(size-tStart, durationProbeMaxTail), true
				}
			}
		}
	}

	if strings.HasSuffix(lower, ".ogg") && size > durationProbeChunk {
		if _, _, _, ok := oggPage0Info(r, size); ok {
			tStart := max(int64(0), size-oggTailScanBytes)
			if !canReadAt(r, tStart) || !canReadAt(r, size-1) {
				return tStart, size - tStart, true
			}
		}
	}
	return 0, 0, false
}
