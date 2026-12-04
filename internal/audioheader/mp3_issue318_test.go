package audioheader

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

// #318 cells the click sets did not measure: Lavf-tagged MP3s (CBR Info and VBR Xing, 44.1 and
// 48 kHz) and VBR + ID3v2 at 44.1 kHz for LAME and Lavc. Each is a real fixture (FFmpeg / LAME
// output) with its 9-byte encoder field rewritten, or an ID3v2 tag put in front, in memory: the
// frame layout stays the encoder's. FFmpeg's mp3 muxer writes "Lavc…", "Lavf…" or "Lavf lame" in
// that field for the same Info/Xing frame, so all three take the Lavc offset (start_pad + 529);
// only a LAME-written frame is played by rekordbox (frame + start_pad + 529). id3: the file is
// tested with an ID3v2 tag (added when it has none) or without (taken off when it has one).

func fixtureWithEncoder(t *testing.T, name, from, to string, id3 bool) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	if from != to {
		if len(from) != 9 || len(to) != 9 || bytes.Count(b, []byte(from)) != 1 {
			t.Fatalf("%s: encoder field %q not found once", name, from)
		}
		b = bytes.Replace(b, []byte(from), []byte(to), 1)
	}
	has := bytes.HasPrefix(b, []byte("ID3"))
	switch {
	case id3 && !has:
		b = append(makeID3v2(4, 0, bytes.Repeat([]byte{0}, 2048)), b...)
	case !id3 && has: // the tag (synchsafe size, no footer in these fixtures) taken off
		n := int(b[6])<<21 | int(b[7])<<14 | int(b[8])<<7 | int(b[9])
		b = b[10+n:]
	}
	return b
}

func TestMP3RekordboxOffsetIssue318UntestedCells(t *testing.T) {
	cases := []struct {
		name, file, from, to string
		id3                  bool
		sr                   int
		tag                  string
		rb                   int
	}{
		// Lavf, CBR (Info) and VBR (Xing), 48 kHz, with and without ID3v2.
		{"lavf_cbr_info_48000", "08-lavc-cbr-info-48000-noid3.mp3", "Lavc61.19", "Lavf61.7.", false, 48000, "Info", 1105},
		{"lavf_cbr_info_48000_id3", "07-lavc-cbr-info-48000-id3.mp3", "Lavc61.19", "Lavf61.7.", true, 48000, "Info", 1105},
		{"lavf_vbr_xing_48000", "10-lavc-vbr-xing-48000-noid3.mp3", "Lavc61.19", "Lavf61.7.", false, 48000, "Xing", 1105},
		{"lavf_vbr_xing_48000_id3", "09-lavc-vbr-xing-48000-id3.mp3", "Lavc61.19", "Lavf61.7.", true, 48000, "Xing", 1105},
		// Lavf at 44.1 kHz: VBR (Xing) from FFmpeg's own file, CBR (Info) on LAME's frame layout.
		{"lavf_vbr_xing_44100", "03-lavc-vbr-xing-44100.mp3", "Lavc61.19", "Lavf61.7.", false, 44100, "Xing", 1105},
		{"lavc_vbr_xing_44100_noid3", "03-lavc-vbr-xing-44100.mp3", "Lavc61.19", "Lavc61.19", false, 44100, "Xing", 1105},
		{"lavf_cbr_info_44100", "01-lame-cbr-info-44100.mp3", "LAME3.100", "Lavf61.7.", false, 44100, "Info", 1105},
		{"lavf_lame_muxer_string_44100", "01-lame-cbr-info-44100.mp3", "LAME3.100", "Lavf lame", false, 44100, "Info", 1105},
		// 44.1 kHz VBR with ID3v2: Lavc 1105, LAME 2257, as without the tag.
		{"lavc_vbr_xing_44100_id3", "03-lavc-vbr-xing-44100.mp3", "Lavc61.19", "Lavc61.19", true, 44100, "Xing", 1105},
		{"lame_vbr_xing_44100", "03-lavc-vbr-xing-44100.mp3", "Lavc61.19", "LAME3.100", false, 44100, "Xing", 2257},
		{"lame_vbr_xing_44100_id3", "03-lavc-vbr-xing-44100.mp3", "Lavc61.19", "LAME3.100", true, 44100, "Xing", 2257},
		{"lame_cbr_info_44100_id3", "01-lame-cbr-info-44100.mp3", "LAME3.100", "LAME3.100", true, 44100, "Info", 2257},
		{"lavf_vbr_xing_44100_id3", "03-lavc-vbr-xing-44100.mp3", "Lavc61.19", "Lavf61.7.", true, 44100, "Xing", 1105},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b := fixtureWithEncoder(t, tc.file, tc.from, tc.to, tc.id3)
			if bytes.HasPrefix(b, []byte("ID3")) != tc.id3 {
				t.Fatalf("ID3v2 tag present %v, want %v", !tc.id3, tc.id3)
			}
			got, err := ReadMP3(bytes.NewReader(b), int64(len(b)))
			if err != nil {
				t.Fatalf("ReadMP3: %v", err)
			}
			if got.SampleRate != tc.sr || got.Tag != tc.tag || !got.LAMEApplied || got.EncoderDelay != 576 ||
				got.StartOffsetSamples != 2257 || got.RekordboxOffsetSamples != tc.rb || got.OffsetClass != "lame:2257" {
				t.Fatalf("MP3Info = %+v, want sr %d tag %s start 2257 rekordbox %d", got, tc.sr, tc.tag, tc.rb)
			}
		})
	}
}
