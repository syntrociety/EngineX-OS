package deemixclient

import (
	"bytes"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"os"
	"path/filepath"
	"testing"
)

func testCover(t *testing.T, asPNG bool) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 16, 16))
	img.Set(3, 3, color.RGBA{R: 200, A: 255})
	var b bytes.Buffer
	var err error
	if asPNG {
		err = png.Encode(&b, img)
	} else {
		err = jpeg.Encode(&b, img, nil)
	}
	if err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func mpegFrames(n int) []byte {
	var b []byte
	for i := 0; i < n; i++ {
		b = append(b, 0xFF, 0xFB, 0x90, 0x64) // MPEG-1 Layer III, 128 kbit/s, 44.1 kHz
		b = append(b, bytes.Repeat([]byte{0x55}, 413)...)
	}
	return b
}

func adtsFrames(n int) []byte {
	var b []byte
	for i := 0; i < n; i++ {
		b = append(b, 0xFF, 0xF1, 0x50, 0x80, 0x02, 0x1F, 0xFC) // ADTS: MPEG-4 AAC LC, layer bits 00
		b = append(b, bytes.Repeat([]byte{0x21}, 9)...)
	}
	return b
}

func id3v2(frames ...[]byte) []byte {
	var body []byte
	for _, f := range frames {
		body = append(body, f...)
	}
	n := len(body)
	return append([]byte{'I', 'D', '3', 3, 0, 0, byte(n >> 21 & 0x7F), byte(n >> 14 & 0x7F), byte(n >> 7 & 0x7F), byte(n & 0x7F)}, body...)
}

func id3TextFrame(id, text string) []byte {
	n := len(text) + 1
	return append([]byte{id[0], id[1], id[2], id[3], byte(n >> 24), byte(n >> 16), byte(n >> 8), byte(n), 0, 0, 0}, text...)
}

// Round 3 (review Finding 2): the silent copy's cover goes only into an MP3 or a FLAC, told by both the
// name it is published with and its content; every other file stays byte for byte as it was, an ADTS
// AAC stream above all (the same sync word as an MPEG frame: a tag in front damaged its audio), and a
// cover that does not decode is refused.
func TestEmbedPictureOnlyIntoAnMP3OrFLACItRecognises(t *testing.T) {
	jpg, pngPic := testCover(t, false), testCover(t, true)
	info := make([]byte, 34)
	flac := flacFile("AUDIO-FRAMES", flacMeta{0, info}, flacMeta{4, vorbis("reference libFLAC")})
	mp3 := mpegFrames(3)
	tagged := append(id3v2(id3TextFrame("TIT2", "Song")), mp3...)
	for _, c := range []struct {
		name, ext string
		audio     []byte
		cover     []byte
		embedded  string // "" left as it is, else the tag that must hold the picture
	}{
		{"mp3 frames", ".mp3", mp3, jpg, "APIC"},
		{"mp3 with an ID3 tag", ".mp3", tagged, jpg, "APIC"},
		{"mp3, a PNG cover", ".mp3", mp3, pngPic, "image/png"},
		{"flac", ".flac", flac, jpg, "flac"},
		{"ADTS AAC", ".aac", adtsFrames(4), jpg, ""},
		{"ADTS AAC behind an ID3 tag", ".aac", append(id3v2(id3TextFrame("TIT2", "Song")), adtsFrames(4)...), jpg, ""},
		{"ADTS AAC named .mp3", ".mp3", adtsFrames(4), jpg, ""},
		{"an MP3 published as .aac", ".aac", mp3, jpg, ""},
		{"a FLAC published as .mp3", ".mp3", flac, jpg, ""},
		{"WAV", ".wav", append([]byte("RIFF\x24\x00\x00\x00WAVEfmt "), make([]byte, 40)...), jpg, ""},
		{"AIFF", ".aiff", append([]byte("FORM\x00\x00\x00\x2eAIFFCOMM"), make([]byte, 40)...), jpg, ""},
		{"M4A", ".m4a", append([]byte("\x00\x00\x00\x20ftypM4A \x00\x00\x02\x00"), make([]byte, 40)...), jpg, ""},
		{"Ogg", ".ogg", append([]byte("OggS\x00\x02"), make([]byte, 40)...), jpg, ""},
		{"mp3, a cover that does not decode", ".mp3", mp3, append([]byte{0xFF, 0xD8, 0xFF, 0xE0}, bytes.Repeat([]byte{7}, 64)...), ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), ".fetch-copy")
			if err := os.WriteFile(path, c.audio, 0o644); err != nil {
				t.Fatal(err)
			}
			err := EmbedPicture(path, c.ext, c.cover)
			got, _ := os.ReadFile(path)
			if c.embedded == "" {
				if !bytes.Equal(got, c.audio) {
					t.Fatalf("the file was changed (%d bytes, was %d; err %v)", len(got), len(c.audio), err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Contains(got, c.cover) || !bytes.HasSuffix(got, c.audio[len(c.audio)-12:]) {
				t.Fatalf("no picture or damaged audio: %d bytes", len(got))
			}
			switch c.embedded {
			case "flac":
				if !bytes.HasPrefix(got, []byte("fLaC")) {
					t.Fatal("the FLAC lost its marker")
				}
			default:
				if !bytes.HasPrefix(got, []byte("ID3")) || !bytes.Contains(got, []byte(c.embedded)) {
					t.Fatalf("no %s in the ID3 tag", c.embedded)
				}
			}
			if kind, _ := coverAudioKind(path); kind == "" {
				t.Fatal("the tagged file is no longer recognised")
			}
		})
	}
}
