package compat_test

import (
	"bytes"
	"encoding/binary"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/Cd1s/EngineX-OS/internal/testfixture"
	"github.com/Cd1s/EngineX-OS/pkg/compat"
)

type sparseReader struct {
	full   []byte
	ranges [][2]int64
}

func (s *sparseReader) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, compat.ErrRangeUnavailable
	}
	if off >= int64(len(s.full)) {
		return 0, io.EOF
	}
	wantEnd := off + int64(len(p))
	eof := false
	if wantEnd > int64(len(s.full)) {
		wantEnd = int64(len(s.full))
		eof = true
	}
	for _, r := range s.ranges {
		if off >= r[0] && wantEnd <= r[1] {
			n := copy(p, s.full[off:wantEnd])
			if eof {
				return n, io.EOF
			}
			return n, nil
		}
	}
	return 0, compat.ErrRangeUnavailable
}

func buildCBRMP3NoXing(frames, kbps, sr int) []byte {
	var bitrateIdx byte = 9 // 128 kbps
	frameLen := 417
	if kbps == 320 {
		bitrateIdx = 14
		frameLen = 1044
	}
	_ = sr // 44100 Hz
	var b bytes.Buffer
	hdr := [4]byte{0xff, 0xfb, (bitrateIdx << 4) | 0x00, 0x00}
	pad := make([]byte, frameLen-4)
	for range frames {
		b.Write(hdr[:])
		b.Write(pad)
	}
	return b.Bytes()
}

func buildID3Tag(payloadSize int) []byte {
	out := make([]byte, 10+payloadSize)
	copy(out[:3], "ID3")
	out[3] = 3
	out[6] = byte((payloadSize >> 21) & 0x7f)
	out[7] = byte((payloadSize >> 14) & 0x7f)
	out[8] = byte((payloadSize >> 7) & 0x7f)
	out[9] = byte(payloadSize & 0x7f)
	return out
}

func box(name string, payload []byte) []byte {
	out := make([]byte, 8+len(payload))
	binary.BigEndian.PutUint32(out[:4], uint32(len(out)))
	copy(out[4:8], name)
	copy(out[8:], payload)
	return out
}

func buildSyntheticM4A(moovAfterMdat bool, seconds int) []byte {
	ftyp := box("ftyp", []byte("M4A \x00\x00\x00\x00M4A mp42isom"))
	var mdhd [24]byte
	binary.BigEndian.PutUint32(mdhd[12:16], 44100)
	binary.BigEndian.PutUint32(mdhd[16:20], uint32(seconds*44100))
	var hdlr [16]byte
	copy(hdlr[8:12], "soun")
	var mp4a [28]byte
	binary.BigEndian.PutUint16(mp4a[16:18], 2)
	binary.BigEndian.PutUint32(mp4a[24:28], 44100<<16)
	stsdPayload := append(make([]byte, 8), box("mp4a", mp4a[:])...)
	stbl := box("stbl", box("stsd", stsdPayload))
	minf := box("minf", stbl)
	mdia := box("mdia", bytes.Join([][]byte{box("mdhd", mdhd[:]), box("hdlr", hdlr[:]), minf}, nil))
	moov := box("moov", box("trak", mdia))
	mdat := box("mdat", make([]byte, 160<<10))
	if moovAfterMdat {
		return bytes.Join([][]byte{ftyp, mdat, moov}, nil)
	}
	return bytes.Join([][]byte{ftyp, moov, mdat}, nil)
}

func buildOggPage(serial uint32, hdrType byte, granule int64, payload []byte) []byte {
	var page bytes.Buffer
	var h [27]byte
	copy(h[:4], "OggS")
	h[4] = 0
	h[5] = hdrType
	binary.LittleEndian.PutUint64(h[6:14], uint64(granule))
	binary.LittleEndian.PutUint32(h[14:18], serial)
	h[26] = 1
	page.Write(h[:])
	page.WriteByte(byte(len(payload)))
	page.Write(payload)
	return page.Bytes()
}

func buildSyntheticOggVorbis(seconds, sampleRate int) []byte {
	var idPayload [30]byte
	copy(idPayload[:7], "\x01vorbis")
	binary.LittleEndian.PutUint32(idPayload[12:16], uint32(sampleRate))
	serial := uint32(0x12345678)
	p0 := buildOggPage(serial, 0x02, 0, idPayload[:])
	mid := make([]byte, 120<<10)
	pLast := buildOggPage(serial, 0x04, int64(seconds*sampleRate), []byte("end"))
	return bytes.Join([][]byte{p0, mid, pLast}, nil)
}

func TestAudioDurationFromReaderFormatsAndRangeHints(t *testing.T) {
	// 1. CBR MP3 without Xing (320 kbps, 600 frames ~ 15.67s)
	cbrMP3 := buildCBRMP3NoXing(600, 320, 44100)
	gotCBR := compat.AudioDurationFromReader(bytes.NewReader(cbrMP3), int64(len(cbrMP3)), "/music/cbr.mp3")
	if gotCBR < 15600 || gotCBR > 15750 {
		t.Fatalf("CBR MP3 duration = %d ms, want ~15673 ms", gotCBR)
	}

	// 2. CBR MP3 with >96 KiB ID3v2 prefix requires one NextRangeHint jump.
	bigMP3 := append(buildID3Tag(140<<10), buildCBRMP3NoXing(1200, 128, 44100)...)
	sr := &sparseReader{full: bigMP3, ranges: [][2]int64{{0, 96 << 10}}}
	if ms := compat.AudioDurationFromReader(sr, int64(len(bigMP3)), "big.mp3"); ms != 0 {
		t.Fatalf("prefix inside ID3v2 unexpectedly decoded %d ms", ms)
	}
	off, n, ok := compat.NextRangeHint(sr, int64(len(bigMP3)), "big.mp3")
	if !ok || off != 10+(140<<10) {
		t.Fatalf("NextRangeHint(ID3v2) = (%d, %d, %v), want off=%d", off, n, ok, 10+(140<<10))
	}
	sr.ranges = append(sr.ranges, [2]int64{off, min(int64(len(bigMP3)), off+n)})
	gotBig := compat.AudioDurationFromReader(sr, int64(len(bigMP3)), "big.mp3")
	if gotBig < 31200 || gotBig > 31500 {
		t.Fatalf("ID3v2-jumped CBR MP3 duration = %d ms, want ~31347 ms", gotBig)
	}

	// 3. Xing MP3 fixture via AudioDurationFile.
	xingPath := filepath.Join("..", "..", "internal", "audioheader", "testdata", "01-lame-cbr-info-44100.mp3")
	if _, err := os.Stat(xingPath); err == nil {
		if ms := compat.AudioDurationFile(xingPath); ms <= 0 {
			t.Fatalf("AudioDurationFile(%s) = %d, want > 0", xingPath, ms)
		}
	}

	// 4. FLAC with un-fetched picture/metadata block beyond prefix still returns duration.
	baseFLAC := testfixture.FLAC()
	// Clear last-metadata bit on STREAMINFO (offset 4) and append a large PADDING block header whose body goes past 96 KiB.
	paddedFLAC := append([]byte(nil), baseFLAC[:42]...)
	paddedFLAC[4] &= 0x7f
	padHdr := [4]byte{0x81, 0x03, 0x00, 0x00} // last block = PADDING, 196608 bytes
	paddedFLAC = append(paddedFLAC, padHdr[:]...)
	paddedFLAC = append(paddedFLAC, make([]byte, 196608)...)
	flacPrefix := &sparseReader{full: paddedFLAC, ranges: [][2]int64{{0, 96 << 10}}}
	if ms := compat.AudioDurationFromReader(flacPrefix, int64(len(paddedFLAC)), "track.flac"); ms != 2000 {
		t.Fatalf("FLAC prefix duration = %d ms, want 2000", ms)
	}
	// Verify compat.AudioHeader on truncated local file still errors as required.
	brokenPath := filepath.Join(t.TempDir(), "broken.flac")
	if err := os.WriteFile(brokenPath, baseFLAC[:60], 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := compat.AudioHeader(brokenPath); err == nil {
		t.Fatal("AudioHeader accepted truncated local FLAC")
	}

	// 5. WAV and AIFF headers.
	wavBytes := testfixture.WAV(false)
	if ms := compat.AudioDurationFromReader(bytes.NewReader(wavBytes), int64(len(wavBytes)), "track.wav"); ms != 2000 {
		t.Fatalf("WAV duration = %d ms, want 2000", ms)
	}

	// 6. M4A fast-start and trailing moov via NextRangeHint.
	m4aFast := buildSyntheticM4A(false, 42)
	if ms := compat.AudioDurationFromReader(bytes.NewReader(m4aFast), int64(len(m4aFast)), "fast.m4a"); ms != 42000 {
		t.Fatalf("fast M4A duration = %d ms, want 42000", ms)
	}
	m4aTail := buildSyntheticM4A(true, 95)
	srM4A := &sparseReader{full: m4aTail, ranges: [][2]int64{{0, 96 << 10}}}
	if ms := compat.AudioDurationFromReader(srM4A, int64(len(m4aTail)), "tail.m4a"); ms != 0 {
		t.Fatalf("prefix M4A before moov unexpectedly gave %d", ms)
	}
	off, n, ok = compat.NextRangeHint(srM4A, int64(len(m4aTail)), "tail.m4a")
	if !ok {
		t.Fatal("NextRangeHint(M4A tail moov) = false, want true")
	}
	srM4A.ranges = append(srM4A.ranges, [2]int64{off, min(int64(len(m4aTail)), off+n)})
	if ms := compat.AudioDurationFromReader(srM4A, int64(len(m4aTail)), "tail.m4a"); ms != 95000 {
		t.Fatalf("tail M4A duration = %d ms, want 95000", ms)
	}

	// 7. Ogg Vorbis with tail jump.
	ogg := buildSyntheticOggVorbis(123, 44100)
	srOgg := &sparseReader{full: ogg, ranges: [][2]int64{{0, 96 << 10}}}
	off, n, ok = compat.NextRangeHint(srOgg, int64(len(ogg)), "song.ogg")
	if !ok {
		t.Fatal("NextRangeHint(Ogg tail) = false, want true")
	}
	srOgg.ranges = append(srOgg.ranges, [2]int64{off, min(int64(len(ogg)), off+n)})
	if ms := compat.AudioDurationFromReader(srOgg, int64(len(ogg)), "song.ogg"); ms != 123000 {
		t.Fatalf("Ogg duration = %d ms, want 123000", ms)
	}

	// 8. VBR MP3 without Xing/VBRI must stay 0 on partial range probe (avoid CBR bitrate guess),
	// then return exact frame-counted duration once full file is available locally.
	vbr320 := buildCBRMP3NoXing(120, 320, 44100) // ~3.13s at 320k
	vbr128 := buildCBRMP3NoXing(480, 128, 44100) // ~12.54s at 128k (total ~15.67s, NOT 320k CBR ~6.6s)
	vbrNoXing := append(append([]byte(nil), vbr320...), vbr128...)
	vbrSparse := &sparseReader{full: vbrNoXing, ranges: [][2]int64{{0, 140 << 10}}}
	if ms := compat.AudioDurationFromReader(vbrSparse, int64(len(vbrNoXing)), "vbr.mp3"); ms != 0 {
		t.Fatalf("partial no-Xing VBR MP3 guessed %d ms, want 0", ms)
	}
	vbrPath := filepath.Join(t.TempDir(), "vbr-noxing.mp3")
	if err := os.WriteFile(vbrPath, vbrNoXing, 0o600); err != nil {
		t.Fatal(err)
	}
	if ms := compat.AudioDurationFile(vbrPath); ms < 15600 || ms > 15750 {
		t.Fatalf("AudioDurationFile(vbr-noxing.mp3) = %d ms, want ~15673 ms", ms)
	}
}
