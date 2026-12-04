package deemixclient

import (
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf16"
)

// flacFile is a FLAC stream with the given metadata blocks (kind, data) and audio.
func flacFile(audio string, blocks ...flacMeta) []byte {
	b := []byte("fLaC")
	for i, blk := range blocks {
		kind := blk.kind
		if i == len(blocks)-1 {
			kind |= 0x80
		}
		b = append(b, kind, byte(len(blk.data)>>16), byte(len(blk.data)>>8), byte(len(blk.data)))
		b = append(b, blk.data...)
	}
	return append(b, audio...)
}

func vorbis(vendor string, fields ...string) []byte {
	b := binary.LittleEndian.AppendUint32(nil, uint32(len(vendor)))
	b = append(b, vendor...)
	b = binary.LittleEndian.AppendUint32(b, uint32(len(fields)))
	for _, f := range fields {
		b = binary.LittleEndian.AppendUint32(b, uint32(len(f)))
		b = append(b, f...)
	}
	return b
}

// A download has no tags: the copy Engine imports gets title, artist and
// album, the audio and the other metadata stay as they were, and the download
// itself is not touched.
func TestCopyTaggedFLAC(t *testing.T) {
	dir := t.TempDir()
	info := bytes.Repeat([]byte{7}, 34)
	src := filepath.Join(dir, "3123276661.flac")
	original := flacFile("AUDIO-FRAMES", flacMeta{0, info}, flacMeta{1, bytes.Repeat([]byte{0}, 8)}, flacMeta{4, vorbis("reference libFLAC")}, flacMeta{6, []byte("picture")})
	if err := os.WriteFile(src, original, 0o644); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(dir, "named.flac")
	tagged, err := CopyTagged(src, dst, "冲动的惩罚", "刀郎", "2002年的第一场雪")
	if err != nil || !tagged {
		t.Fatalf("CopyTagged = %v, %v", tagged, err)
	}
	got, err := os.ReadFile(dst)
	if err != nil {
		t.Fatal(err)
	}
	want := flacFile("AUDIO-FRAMES", flacMeta{0, info}, flacMeta{4, vorbis("EngineX", "TITLE=冲动的惩罚", "ARTIST=刀郎", "ALBUM=2002年的第一场雪")}, flacMeta{1, bytes.Repeat([]byte{0}, 8)}, flacMeta{6, []byte("picture")})
	if !bytes.Equal(got, want) {
		t.Fatalf("tagged copy:\n got %q\nwant %q", got, want)
	}
	if now, _ := os.ReadFile(src); !bytes.Equal(now, original) {
		t.Fatal("the download itself was rewritten")
	}
	// A file that says what it is needs no copy.
	if tagged, err = CopyTagged(dst, filepath.Join(dir, "again.flac"), "Other", "", ""); err != nil || tagged {
		t.Fatalf("a titled file was tagged again: %v, %v", tagged, err)
	}
	if _, err = os.Stat(filepath.Join(dir, "again.flac")); err == nil {
		t.Fatal("a copy was written for a file that needed none")
	}
}

func id3Frames(t *testing.T, file []byte) (version byte, frames map[string][]byte, rest []byte) {
	t.Helper()
	tag, _, err := readID3(bytes.NewReader(file))
	if err != nil {
		t.Fatal(err)
	}
	frames = map[string][]byte{}
	f := tag.frames
	for len(f) >= 10 && f[0] != 0 {
		size := int(binary.BigEndian.Uint32(f[4:8]))
		if tag.version == 4 {
			size = int(f[4])<<21 | int(f[5])<<14 | int(f[6])<<7 | int(f[7])
		}
		if size > len(f)-10 {
			t.Fatalf("frame %q says %d bytes, the tag has %d left: frames %q", f[:4], size, len(f)-10, frames)
		}
		frames[string(f[:4])] = f[10 : 10+size]
		f = f[10+size:]
	}
	return tag.version, frames, file[10+len(tag.frames):]
}

func TestCopyTaggedMP3(t *testing.T) {
	dir := t.TempDir()
	audio := []byte{0xff, 0xfb, 0x90, 0x00, 'm', 'p', '3'}
	// No tag at all: a new ID3v2.3 tag, text in UTF-16 with a byte order mark.
	src := filepath.Join(dir, "1578206552.mp3")
	os.WriteFile(src, audio, 0o644)
	dst := filepath.Join(dir, "named.mp3")
	if tagged, err := CopyTagged(src, dst, "冲动的惩罚", "刀郎", ""); err != nil || !tagged {
		t.Fatalf("CopyTagged = %v, %v", tagged, err)
	}
	file, _ := os.ReadFile(dst)
	version, frames, rest := id3Frames(t, file)
	text := func(b []byte) string {
		if len(b) < 3 || b[0] != 1 || b[1] != 0xff || b[2] != 0xfe {
			t.Fatalf("text frame %x is not UTF-16 with a byte order mark", b)
		}
		u := make([]uint16, (len(b)-3)/2)
		for i := range u {
			u[i] = binary.LittleEndian.Uint16(b[3+2*i:])
		}
		return string(utf16.Decode(u))
	}
	if version != 3 || text(frames["TIT2"]) != "冲动的惩罚" || text(frames["TPE1"]) != "刀郎" || frames["TALB"] != nil || !bytes.Equal(rest, audio) {
		t.Fatalf("version %d frames %q rest %q", version, frames, rest)
	}
	// An ID3v2.4 tag with a picture only: the frames are added in UTF-8, the picture stays.
	var withPicture bytes.Buffer
	if err := insertAPIC(bytes.NewReader(append([]byte{'I', 'D', '3', 4, 0, 0, 0, 0, 0, 0}, audio...)), &withPicture, []byte("jpeg"), "image/jpeg"); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(src, withPicture.Bytes(), 0o644)
	if tagged, err := CopyTagged(src, dst, "Love", "SDM", "OCHO"); err != nil || !tagged {
		t.Fatalf("CopyTagged = %v, %v", tagged, err)
	}
	file, _ = os.ReadFile(dst)
	version, frames, rest = id3Frames(t, file)
	if version != 4 || string(frames["TIT2"]) != "\x03Love" || string(frames["TPE1"]) != "\x03SDM" || string(frames["TALB"]) != "\x03OCHO" || !bytes.HasSuffix(frames["APIC"], []byte("jpeg")) || !bytes.Equal(rest, audio) {
		t.Fatalf("version %d frames %q rest %q", version, frames, rest)
	}
	// It has a title now, and other formats are not tagged: no copy.
	for name, data := range map[string][]byte{"titled.mp3": file, "spotify-x.ogg": []byte("OggS-vorbis"), "1.mp4": []byte("\x00\x00\x00\x20ftypM4A ")} {
		p := filepath.Join(dir, name)
		os.WriteFile(p, data, 0o644)
		out := filepath.Join(dir, "out-"+name)
		if tagged, err := CopyTagged(p, out, "Title", "Artist", ""); err != nil || tagged {
			t.Fatalf("%s: tagged %v, %v", name, tagged, err)
		}
		if _, err := os.Stat(out); err == nil {
			t.Fatalf("%s: a copy was written", name)
		}
	}
	if left, _ := filepath.Glob(filepath.Join(dir, ".part-*")); len(left) != 0 {
		t.Fatalf("temporary files left: %s", strings.Join(left, ", "))
	}
}

// A frame's own last byte can be zero: UTF-16 text ends in one. The writer cut
// every zero from the end of the tag as padding, so the frame added behind it
// started inside the old frame's body and could not be read. The frames are
// now walked: what is added goes behind the last whole frame, the padding
// goes, and the audio stays byte for byte.
func TestCopyTaggedKeepsEveryByte(t *testing.T) {
	dir := t.TempDir()
	audio := []byte{0xff, 0xfb, 0x90, 0x00, 'm', 'p', '3', 0, 0}
	artist := id3Frame(3, "TPE1", id3Text(3, "DJ")) // 01 ff fe 'D' 00 'J' 00
	for name, padding := range map[string]int{"no padding": 0, "padding": 64} {
		frames := append(append([]byte{}, artist...), bytes.Repeat([]byte{0}, padding)...)
		src := filepath.Join(dir, "in.mp3")
		os.WriteFile(src, append(append(append([]byte{'I', 'D', '3', 3, 0, 0}, synchsafe(len(frames))...), frames...), audio...), 0o644)
		dst := filepath.Join(dir, "out.mp3")
		os.Remove(dst)
		if tagged, err := CopyTagged(src, dst, "Song", "ignored: the file has an artist", ""); err != nil || !tagged {
			t.Fatalf("%s: CopyTagged = %v, %v", name, tagged, err)
		}
		file, _ := os.ReadFile(dst)
		version, got, rest := id3Frames(t, file)
		if version != 3 || !bytes.Equal(got["TPE1"], id3Text(3, "DJ")) || !bytes.Equal(got["TIT2"], id3Text(3, "Song")) {
			t.Fatalf("%s: frames %q", name, got)
		}
		if !bytes.Equal(rest, audio) {
			t.Fatalf("%s: audio %x, want %x", name, rest, audio)
		}
	}
	// The cover writer shares the code.
	var out bytes.Buffer
	in := append(append(append([]byte{'I', 'D', '3', 3, 0, 0}, synchsafe(len(artist))...), artist...), audio...)
	if err := insertAPIC(bytes.NewReader(in), &out, []byte("jpeg"), "image/jpeg"); err != nil {
		t.Fatal(err)
	}
	if _, got, rest := id3Frames(t, out.Bytes()); !bytes.Equal(got["TPE1"], id3Text(3, "DJ")) || !bytes.HasSuffix(got["APIC"], []byte("jpeg")) || !bytes.Equal(rest, audio) {
		t.Fatalf("cover: frames %q rest %x", got, rest)
	}
	// A frame that runs past its tag is not written behind: no file at all.
	broken := append([]byte{'I', 'D', '3', 3, 0, 0, 0, 0, 0, 12}, append([]byte("TPE1\x00\x00\x00\x63\x00\x00ab"), audio...)...)
	src := filepath.Join(dir, "broken.mp3")
	os.WriteFile(src, broken, 0o644)
	if tagged, err := CopyTagged(src, filepath.Join(dir, "broken-out.mp3"), "Song", "", ""); err == nil {
		t.Fatalf("a broken tag was written to: tagged %v", tagged)
	}
	if _, err := os.Stat(filepath.Join(dir, "broken-out.mp3")); err == nil {
		t.Fatal("a file was left for a broken tag")
	}

	// FLAC: the audio and every other block come through unchanged, zeros included.
	info := bytes.Repeat([]byte{7}, 34)
	flacAudio := "\xff\xf8AUDIO\x00\x00\x00"
	src = filepath.Join(dir, "in.flac")
	os.WriteFile(src, flacFile(flacAudio, flacMeta{0, info}, flacMeta{4, vorbis("libFLAC", "ARTIST=DJ\x00")}, flacMeta{1, bytes.Repeat([]byte{0}, 16)}), 0o644)
	dst := filepath.Join(dir, "out.flac")
	if tagged, err := CopyTagged(src, dst, "Song", "DJ", ""); err != nil || !tagged {
		t.Fatalf("FLAC: CopyTagged = %v, %v", tagged, err)
	}
	file, _ := os.ReadFile(dst)
	want := flacFile(flacAudio, flacMeta{0, info}, flacMeta{4, vorbis("EngineX", "TITLE=Song", "ARTIST=DJ")}, flacMeta{1, bytes.Repeat([]byte{0}, 16)})
	if !bytes.Equal(file, want) {
		t.Fatalf("FLAC copy:\n got %q\nwant %q", file, want)
	}
}

func TestTagInPlaceFLACAndMP3(t *testing.T) {
	dir := t.TempDir()
	info := bytes.Repeat([]byte{7}, 34)

	// 1. FLAC with no Vorbis title gets tagged in place, preserves picture block, audio, and mode, and is idempotent.
	flacPath := filepath.Join(dir, "1095824092.flac")
	origFLAC := flacFile("FLAC-AUDIO-BYTES", flacMeta{0, info}, flacMeta{4, vorbis("libFLAC")}, flacMeta{6, []byte("jpeg-pic")})
	if err := os.WriteFile(flacPath, origFLAC, 0o640); err != nil {
		t.Fatal(err)
	}
	tagged, err := TagInPlace(flacPath, "夜のダンス — テスト", "周杰伦", "十一月的萧邦")
	if err != nil || !tagged {
		t.Fatalf("TagInPlace FLAC = %v, %v; want true, nil", tagged, err)
	}
	st, err := os.Stat(flacPath)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o640 {
		t.Fatalf("FLAC mode = %o, want 0640", st.Mode().Perm())
	}
	gotFLAC, err := os.ReadFile(flacPath)
	if err != nil {
		t.Fatal(err)
	}
	wantFLAC := flacFile("FLAC-AUDIO-BYTES", flacMeta{0, info}, flacMeta{4, vorbis("EngineX", "TITLE=夜のダンス — テスト", "ARTIST=周杰伦", "ALBUM=十一月的萧邦")}, flacMeta{6, []byte("jpeg-pic")})
	if !bytes.Equal(gotFLAC, wantFLAC) {
		t.Fatalf("TagInPlace FLAC content mismatch:\n got %q\nwant %q", gotFLAC, wantFLAC)
	}
	// Idempotency: second call does not rewrite.
	tagged, err = TagInPlace(flacPath, "Other Title", "Other Artist", "Other Album")
	if err != nil || tagged {
		t.Fatalf("second TagInPlace FLAC = %v, %v; want false, nil", tagged, err)
	}
	if after, _ := os.ReadFile(flacPath); !bytes.Equal(after, wantFLAC) {
		t.Fatal("idempotent TagInPlace modified FLAC")
	}

	// 2. MP3 without ID3 tag gets UTF-16 CJK ID3v2.3 tags in place and is idempotent.
	mp3Path := filepath.Join(dir, "3366746041.mp3")
	audio := []byte{0xff, 0xfb, 0x90, 0x00, 'm', 'p', '3'}
	if err := os.WriteFile(mp3Path, audio, 0o644); err != nil {
		t.Fatal(err)
	}
	tagged, err = TagInPlace(mp3Path, "冲动的惩罚", "刀郎", "2002年的第一场雪")
	if err != nil || !tagged {
		t.Fatalf("TagInPlace MP3 = %v, %v; want true, nil", tagged, err)
	}
	gotMP3, err := os.ReadFile(mp3Path)
	if err != nil {
		t.Fatal(err)
	}
	ver, frames, rest := id3Frames(t, gotMP3)
	if ver != 3 || !bytes.Equal(frames["TIT2"], id3Text(3, "冲动的惩罚")) || !bytes.Equal(frames["TPE1"], id3Text(3, "刀郎")) || !bytes.Equal(frames["TALB"], id3Text(3, "2002年的第一场雪")) || !bytes.Equal(rest, audio) {
		t.Fatalf("TagInPlace MP3: ver=%d frames=%q rest=%x", ver, frames, rest)
	}
	tagged, err = TagInPlace(mp3Path, "Ignored", "Ignored", "")
	if err != nil || tagged {
		t.Fatalf("second TagInPlace MP3 = %v, %v; want false, nil", tagged, err)
	}

	// 3. Unsupported format (.ogg) returns (false, nil) untouched.
	oggPath := filepath.Join(dir, "spotify-abc.ogg")
	origOgg := []byte("OggS-raw-vorbis")
	if err := os.WriteFile(oggPath, origOgg, 0o644); err != nil {
		t.Fatal(err)
	}
	tagged, err = TagInPlace(oggPath, "Some Title", "Some Artist", "")
	if err != nil || tagged {
		t.Fatalf("TagInPlace OGG = %v, %v; want false, nil", tagged, err)
	}
	if after, _ := os.ReadFile(oggPath); !bytes.Equal(after, origOgg) {
		t.Fatal("OGG file was modified")
	}

	// No temp files left behind.
	if left, _ := filepath.Glob(filepath.Join(dir, ".*.tag.tmp")); len(left) != 0 {
		t.Fatalf("tag temp files left: %s", strings.Join(left, ", "))
	}
	if left, _ := filepath.Glob(filepath.Join(dir, ".part-*")); len(left) != 0 {
		t.Fatalf("part temp files left: %s", strings.Join(left, ", "))
	}
}
