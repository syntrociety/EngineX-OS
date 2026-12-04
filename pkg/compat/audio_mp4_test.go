package compat_test

import (
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"

	"github.com/Cd1s/EngineX-OS/pkg/compat"
)

// #318: the priming Engine's decoder (libavformat) trims from an AAC .m4a, as the rekordbox
// offset of its grid. rekordbox reads neither iTunSMPB nor the edit list and plays the priming.

type m4aEdit struct {
	dur, mediaTime    int64
	rateInt, rateFrac int16
}

func m4aBox(name string, parts ...[]byte) []byte {
	b := make([]byte, 8)
	copy(b[4:], name)
	for _, part := range parts {
		b = append(b, part...)
	}
	binary.BigEndian.PutUint32(b, uint32(len(b)))
	return b
}

func m4aElst(version byte, edits ...m4aEdit) []byte {
	body := make([]byte, 8)
	body[0] = version
	binary.BigEndian.PutUint32(body[4:], uint32(len(edits)))
	for _, e := range edits {
		if version == 0 {
			b := make([]byte, 12)
			binary.BigEndian.PutUint32(b[0:], uint32(e.dur))
			binary.BigEndian.PutUint32(b[4:], uint32(int32(e.mediaTime)))
			binary.BigEndian.PutUint16(b[8:], uint16(e.rateInt))
			binary.BigEndian.PutUint16(b[10:], uint16(e.rateFrac))
			body = append(body, b...)
		} else {
			b := make([]byte, 20)
			binary.BigEndian.PutUint64(b[0:], uint64(e.dur))
			binary.BigEndian.PutUint64(b[8:], uint64(e.mediaTime))
			binary.BigEndian.PutUint16(b[16:], uint16(e.rateInt))
			binary.BigEndian.PutUint16(b[18:], uint16(e.rateFrac))
			body = append(body, b...)
		}
	}
	return m4aBox("elst", body)
}

// m4aFile is a 60 s AAC track: the mdhd time scale, the mp4a sample rate, an elst box or none,
// an iTunSMPB value or none.
func m4aFile(scale, rate uint32, elst []byte, itunSMPB string) []byte {
	mdhd := make([]byte, 24)
	binary.BigEndian.PutUint32(mdhd[12:], scale)
	binary.BigEndian.PutUint32(mdhd[16:], scale*60)
	hdlr := make([]byte, 24)
	copy(hdlr[8:], "soun")
	stsd, mp4a := make([]byte, 8), make([]byte, 28)
	stsd[7], mp4a[17], mp4a[19] = 1, 2, 16
	binary.BigEndian.PutUint32(mp4a[24:], rate<<16)
	var trak [][]byte
	if elst != nil {
		trak = append(trak, m4aBox("edts", elst))
	}
	trak = append(trak, m4aBox("mdia", m4aBox("mdhd", mdhd), m4aBox("hdlr", hdlr),
		m4aBox("minf", m4aBox("stbl", m4aBox("stsd", stsd, m4aBox("mp4a", mp4a))))))
	moov := [][]byte{m4aBox("trak", trak...)}
	if itunSMPB != "" {
		item := m4aBox("----", m4aBox("mean", make([]byte, 4), []byte("com.apple.iTunes")),
			m4aBox("name", make([]byte, 4), []byte("iTunSMPB")), m4aBox("data", make([]byte, 8), []byte(itunSMPB)))
		moov = append(moov, m4aBox("udta", m4aBox("meta", make([]byte, 4), m4aBox("ilst", item))))
	}
	return append(append(m4aBox("ftyp", []byte("M4A \x00\x00\x00\x00")), m4aBox("moov", moov...)...), m4aBox("mdat", make([]byte, 1024))...)
}

func TestMP4PrimingIssue318EdgeCases(t *testing.T) {
	const itunes2112 = " 00000000 00000840 000001C0 0000000000279F00" // iTunes: 2112 priming
	empty := func(dur int64) m4aEdit { return m4aEdit{dur, -1, 1, 0} }
	play := func(mt int64) m4aEdit { return m4aEdit{44100 * 60, mt, 1, 0} }
	cases := []struct {
		name  string
		data  []byte
		rate  int
		prime int
	}{
		// The first edit empty (a lead-in), the next one plays from media_time: libavformat steps
		// over the empty edit and trims media_time all the same.
		{"empty_first_edit_then_1024_v0", m4aFile(44100, 44100, m4aElst(0, empty(4410), play(1024)), ""), 44100, 1024},
		{"empty_first_edit_then_2112_v1", m4aFile(44100, 44100, m4aElst(1, empty(4410), play(2112)), ""), 44100, 2112},
		{"two_empty_edits_then_1024", m4aFile(44100, 44100, m4aElst(0, empty(100), empty(200), play(1024)), ""), 44100, 1024},
		{"empty_first_edit_48000", m4aFile(48000, 48000, m4aElst(0, empty(4800), m4aEdit{48000 * 60, 1024, 1, 0}), ""), 48000, 1024},
		{"empty_first_edit_scaled_mdhd", m4aFile(24000, 48000, m4aElst(0, empty(2400), m4aEdit{24000 * 60, 512, 1, 0}), ""), 48000, 1024},
		// What must stay 0: a remux (media_time 0, after an empty edit too), empty edits only, a
		// rate other than 1.0 on the edit that plays, more empty edits than any encoder writes.
		{"remux_media_time_zero", m4aFile(44100, 44100, m4aElst(0, play(0)), ""), 44100, 0},
		{"empty_first_edit_then_media_time_zero", m4aFile(44100, 44100, m4aElst(0, empty(4410), play(0)), ""), 44100, 0},
		{"empty_edits_only", m4aFile(44100, 44100, m4aElst(0, empty(4410), empty(4410)), ""), 44100, 0},
		{"empty_edit_alone_v1", m4aFile(44100, 44100, m4aElst(1, empty(4410)), ""), 44100, 0},
		{"empty_first_edit_then_half_rate", m4aFile(44100, 44100, m4aElst(0, empty(4410), m4aEdit{44100, 1024, 0, 0x7fff}), ""), 44100, 0},
		{"nine_empty_edits_then_1024", m4aFile(44100, 44100, m4aElst(0, empty(1), empty(1), empty(1), empty(1), empty(1), empty(1), empty(1), empty(1), empty(1), play(1024)), ""), 44100, 0},
		{"empty_first_edit_truncated_second", m4aFile(44100, 44100, func() []byte {
			b := m4aElst(0, empty(4410), play(1024))
			binary.BigEndian.PutUint32(b, uint32(len(b)-12)) // the box ends after the empty edit
			return b[:len(b)-12]
		}(), ""), 44100, 0},
		// iTunes M4A: iTunSMPB wins over the edit list, whatever the edit list says, at 44.1
		// and 48 kHz; an iTunSMPB of zero priming leaves the edit list to say it.
		{"itunes_44100_itunsmpb_over_elst", m4aFile(44100, 44100, m4aElst(0, play(2112)), itunes2112), 44100, 2112},
		{"itunes_48000_itunsmpb_over_other_elst", m4aFile(48000, 48000, m4aElst(0, m4aEdit{48000 * 60, 1024, 1, 0}), itunes2112), 48000, 2112},
		{"itunes_48000_itunsmpb_over_empty_first_elst", m4aFile(48000, 48000, m4aElst(0, empty(4800), m4aEdit{48000 * 60, 1024, 1, 0}), itunes2112), 48000, 2112},
		{"itunes_48000_no_elst", m4aFile(48000, 48000, nil, itunes2112), 48000, 2112},
		{"itunsmpb_zero_priming_falls_back_to_elst", m4aFile(48000, 48000, m4aElst(0, empty(4800), m4aEdit{48000 * 60, 1024, 1, 0}), " 00000000 00000000 00000000 0000000000000000"), 48000, 1024},
		// FFmpeg AAC at 48 kHz: priming in the edit list only.
		{"ffmpeg_48000_elst_only", m4aFile(48000, 48000, m4aElst(0, m4aEdit{48000 * 60, 1024, 1, 0}), ""), 48000, 1024},
	}
	dir := t.TempDir()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := filepath.Join(dir, tc.name+".m4a")
			if err := os.WriteFile(p, tc.data, 0o600); err != nil {
				t.Fatal(err)
			}
			got, err := compat.AudioHeader(p)
			if err != nil {
				t.Fatal(err)
			}
			if got.Format != "aac" || got.SampleRate != tc.rate || got.StartOffsetSamples != tc.prime || got.RekordboxOffset() != tc.prime {
				t.Fatalf("AudioHeader = %+v, want rate %d priming %d", got, tc.rate, tc.prime)
			}
			// The trackData sample count stays the container's: priming only shifts positions.
			if got.Samples != uint64(tc.rate)*60 {
				t.Fatalf("Samples = %d, want %d", got.Samples, tc.rate*60)
			}
			// Link and a CDJ's copy read the same header through the prefix reader.
			pref, err := compat.MP4AudioHeaderPrefix(bytes.NewReader(tc.data), int64(len(tc.data)))
			if err != nil || pref.StartOffsetSamples != tc.prime {
				t.Fatalf("MP4AudioHeaderPrefix = %+v, %v; want priming %d", pref, err, tc.prime)
			}
		})
	}
}
