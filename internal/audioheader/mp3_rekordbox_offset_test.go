package audioheader

import (
	"bufio"
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestMP3RekordboxOffsetAcrossEncodersAndTags(t *testing.T) {
	cases := []struct {
		file      string
		sr        int
		tag       string
		enc       string
		wantStart int
		wantRB    int
		wantClass string
	}{
		{"01-lame-cbr-info-44100.mp3", 44100, "Info", "LAME3.100", 2257, 2257, "lame:2257"},
		{"01-lame-cbr-info-48000.mp3", 48000, "Info", "LAME3.100", 2257, 2257, "lame:2257"},
		{"03-lavc-vbr-xing-44100.mp3", 44100, "Xing", "Lavc61.19", 2257, 1105, "lame:2257"},
		{"04-xing-only-44100.mp3", 44100, "Xing", "", 1152, 1152, "xing:1152"},
		{"04-xing-only-48000.mp3", 48000, "Xing", "", 1152, 1152, "xing:1152"},
		{"05-headerless-lame-44100.mp3", 44100, "", "", 0, 0, ""},
		{"05-headerless-lame-48000.mp3", 48000, "", "", 0, 0, ""},
		{"06-headerless-shine-44100.mp3", 44100, "", "", 0, 0, ""},
		{"07-lavc-cbr-info-48000-id3.mp3", 48000, "Info", "Lavc61.19", 2257, 1105, "lame:2257"},
		{"08-lavc-cbr-info-48000-noid3.mp3", 48000, "Info", "Lavc61.19", 2257, 1105, "lame:2257"},
		{"09-lavc-vbr-xing-48000-id3.mp3", 48000, "Xing", "Lavc61.19", 2257, 1105, "lame:2257"},
		{"10-lavc-vbr-xing-48000-noid3.mp3", 48000, "Xing", "Lavc61.19", 2257, 1105, "lame:2257"},
	}

	globbed, err := filepath.Glob(filepath.Join("testdata", "*.mp3"))
	if err != nil {
		t.Fatal(err)
	}
	if len(globbed) != len(cases) {
		t.Fatalf("testdata/*.mp3 has %d fixtures, test table covers %d", len(globbed), len(cases))
	}
	seen := make(map[string]MP3Info, len(cases))
	for _, tc := range cases {
		t.Run(tc.file, func(t *testing.T) {
			got, err := OpenMP3(filepath.Join("testdata", tc.file))
			if err != nil {
				t.Fatalf("OpenMP3(%s): %v", tc.file, err)
			}
			if got.SampleRate != tc.sr || got.Tag != tc.tag || got.Encoder != tc.enc ||
				got.StartOffsetSamples != tc.wantStart || got.RekordboxOffsetSamples != tc.wantRB ||
				got.OffsetClass != tc.wantClass {
				t.Fatalf("unexpected MP3Info for %s: %+v (want sr=%d tag=%q enc=%q start=%d rb=%d class=%q)",
					tc.file, got, tc.sr, tc.tag, tc.enc, tc.wantStart, tc.wantRB, tc.wantClass)
			}
		})
		got, err := OpenMP3(filepath.Join("testdata", tc.file))
		if err != nil {
			t.Fatalf("OpenMP3(%s): %v", tc.file, err)
		}
		seen[tc.file] = got
	}

	// ID3v2 presence must not change parsed offsets or encoder metadata on Lavc CBR Info or VBR Xing.
	for _, pair := range [][2]string{
		{"07-lavc-cbr-info-48000-id3.mp3", "08-lavc-cbr-info-48000-noid3.mp3"},
		{"09-lavc-vbr-xing-48000-id3.mp3", "10-lavc-vbr-xing-48000-noid3.mp3"},
	} {
		a, b := seen[pair[0]], seen[pair[1]]
		if a.SampleRate != b.SampleRate || a.Tag != b.Tag || a.Encoder != b.Encoder ||
			a.LAMEApplied != b.LAMEApplied || a.EncoderDelay != b.EncoderDelay || a.EndPadding != b.EndPadding ||
			a.StartOffsetSamples != b.StartOffsetSamples || a.RekordboxOffsetSamples != b.RekordboxOffsetSamples ||
			a.OffsetClass != b.OffsetClass {
			t.Fatalf("ID3v2 invariance failed between %s (%+v) and %s (%+v)", pair[0], a, pair[1], b)
		}
	}

	// Synthetic streams: LAME3.100 Xing plays header frame (2257); Lavf61.7. Info/Xing skips it (1105).
	for _, tc := range []struct {
		name   string
		tag    string
		enc    string
		wantRB int
	}{
		{"synthetic_lame_xing", "Xing", "LAME3.100", 2257},
		{"synthetic_lavf_info", "Info", "Lavf61.7.", 1105},
		{"synthetic_lavf_xing", "Xing", "Lavf61.7.", 1105},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stream := buildXingLAMEStream(1, 0, 9, 0, tc.tag, tc.enc, 576, 1344)
			got, err := ReadMP3(bytes.NewReader(stream), int64(len(stream)))
			if err != nil {
				t.Fatalf("ReadMP3(%s): %v", tc.name, err)
			}
			if got.StartOffsetSamples != 2257 || got.RekordboxOffsetSamples != tc.wantRB {
				t.Fatalf("%s: StartOffsetSamples=%d RekordboxOffsetSamples=%d, want (2257, %d)",
					tc.name, got.StartOffsetSamples, got.RekordboxOffsetSamples, tc.wantRB)
			}
		})
	}
}

func TestAnalyzerTrimStaysTheDecoderStart(t *testing.T) {
	paths, err := filepath.Glob(filepath.Join("testdata", "*.mp3"))
	if err != nil {
		t.Fatal(err)
	}
	if len(paths) != 12 {
		t.Fatalf("expected 12 MP3 fixtures, got %d", len(paths))
	}
	for _, path := range paths {
		t.Run(filepath.Base(path), func(t *testing.T) {
			info, err := OpenMP3(path)
			if err != nil {
				t.Fatalf("OpenMP3: %v", err)
			}
			f, err := os.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			br := bufio.NewReaderSize(f, 8192)
			if err := SkipID3(br); err != nil {
				t.Fatalf("SkipID3: %v", err)
			}
			if got := PeekMP3StartOffset(br); got != info.StartOffsetSamples {
				t.Fatalf("PeekMP3StartOffset = %d, OpenMP3 StartOffsetSamples = %d", got, info.StartOffsetSamples)
			}
		})
	}
}
