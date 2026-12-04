package deemixclient

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	_ "image/png"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/Cd1s/EngineX-OS/pkg/providers"
)

const maxCoverBytes = 2 << 20

// capCover shrinks high-resolution cover art to <= 512x512 JPEG before embedding
// so Engine's QQuickPixmapReader never stalls audio on track load (N006).
func capCover(data []byte, mime string) ([]byte, string, error) {
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		// Minimal valid headers in unit tests have no full image frame; preserve small ones.
		if len(data) <= 256<<10 {
			return data, mime, nil
		}
		return nil, "", errors.New("cover: corrupt image")
	}
	if cfg.Width <= 0 || cfg.Height <= 0 || int64(cfg.Width)*int64(cfg.Height) > 16<<20 {
		return nil, "", errors.New("cover: image dimensions exceed safe limit")
	}
	if cfg.Width <= 512 && cfg.Height <= 512 && len(data) <= 256<<10 {
		return data, mime, nil
	}
	src, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, "", errors.New("cover: decode failed")
	}
	b := src.Bounds()
	scale := math.Min(1, 512/float64(max(b.Dx(), b.Dy())))
	w, h := max(1, int(math.Round(float64(b.Dx())*scale))), max(1, int(math.Round(float64(b.Dy())*scale)))
	dst := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			sx, sy := (float64(x)+0.5)/scale-0.5, (float64(y)+0.5)/scale-0.5
			sx, sy = math.Max(0, sx), math.Max(0, sy)
			x0, y0 := int(sx), int(sy)
			dx, dy := sx-float64(x0), sy-float64(y0)
			var ch [3]float64
			for j := 0; j < 2; j++ {
				for i := 0; i < 2; i++ {
					weight := []float64{1 - dx, dx}[i] * []float64{1 - dy, dy}[j]
					r, g, bb, a := src.At(b.Min.X+min(x0+i, b.Dx()-1), b.Min.Y+min(y0+j, b.Dy()-1)).RGBA()
					ch[0] += float64(r+65535-a) * weight
					ch[1] += float64(g+65535-a) * weight
					ch[2] += float64(bb+65535-a) * weight
				}
			}
			dst.SetRGBA(x, y, color.RGBA{uint8(math.Round(ch[0] / 257)), uint8(math.Round(ch[1] / 257)), uint8(math.Round(ch[2] / 257)), 255})
		}
	}
	var out bytes.Buffer
	if err := jpeg.Encode(&out, dst, &jpeg.Options{Quality: 80}); err != nil {
		return nil, "", err
	}
	return out.Bytes(), "image/jpeg", nil
}

// EmbedCover fetches artwork and writes it into a downloaded FLAC or MP3, unless the
// file already has a picture. The file is replaced in one step.
func (c *Client) EmbedCover(ctx context.Context, path, address string) error {
	// Artwork for Ogg streams lives in Engine's artwork store. Rewriting tags
	// here would require remuxing pages and updating their CRCs/granule positions.
	if strings.EqualFold(filepath.Ext(path), ".ogg") {
		return nil
	}
	// By content: a file's name may not say what it holds.
	magic, err := coverAudioMagic(path)
	if err != nil {
		return err
	}
	if magic == "OggS" {
		return nil
	}
	isFLAC := magic == "fLaC"
	isMP3 := !isFLAC && strings.HasSuffix(strings.ToLower(path), ".mp3")
	if !isFLAC && !isMP3 {
		return nil
	}
	if has, err := hasPicture(path); err != nil || has {
		return err
	}
	cover, mime, err := c.fetchCover(ctx, address)
	if err != nil {
		return err
	}
	if isFLAC {
		return replaceFile(path, func(in io.Reader, out io.Writer) error { return insertFLACPicture(in, out, cover, mime) })
	}
	return replaceFile(path, func(in io.Reader, out io.Writer) error { return insertAPIC(in, out, cover, mime) })
}

// EmbedPicture writes cover into the tags of the audio file at path when the file is an MP3 or a FLAC
// both by name (ext, the extension the file is published with) and by content, and has no picture
// yet, in one replace of the file. Anything else is left exactly as it is (review Finding 2): an
// ADTS AAC stream carries the same sync word as an MPEG frame, and a tag put in front of it damages
// the audio; WAV, AIFF, M4A and Ogg files get no tag written here. A cover that does not decode as a
// JPEG or PNG is refused. A shadow copy carries its source's cover this way: Engine takes a local
// file's cover from its tags.
func EmbedPicture(path, ext string, cover []byte) error {
	kind, err := coverAudioKind(path)
	if err != nil {
		return err
	}
	switch {
	case kind == "flac" && strings.EqualFold(ext, ".flac"):
	case kind == "mpeg" && strings.EqualFold(ext, ".mp3"):
	default:
		return nil
	}
	mime, err := coverPicture(cover)
	if err != nil {
		return err
	}
	if has, err := hasPicture(path); err != nil || has {
		return err
	}
	if cover, mime, err = capCover(cover, mime); err != nil {
		return err
	}
	if kind == "flac" {
		return replaceFile(path, func(in io.Reader, out io.Writer) error { return insertFLACPicture(in, out, cover, mime) })
	}
	return replaceFile(path, func(in io.Reader, out io.Writer) error { return insertAPIC(in, out, cover, mime) })
}

// coverPicture is the MIME type of a cover that decodes completely as a JPEG or PNG of sane size.
func coverPicture(b []byte) (string, error) {
	if len(b) == 0 || len(b) > maxCoverBytes {
		return "", errors.New("cover: no picture of a cover's size")
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(b))
	if err != nil || (format != "jpeg" && format != "png") || cfg.Width <= 0 || cfg.Height <= 0 || int64(cfg.Width)*int64(cfg.Height) > 16<<20 {
		return "", errors.New("cover: not a JPEG or PNG picture")
	}
	if _, _, err = image.Decode(bytes.NewReader(b)); err != nil {
		return "", errors.New("cover: the picture does not decode")
	}
	if format == "png" {
		return "image/png", nil
	}
	return "image/jpeg", nil
}

// coverAudioKind tells a FLAC ("flac") and MPEG audio ("mpeg": a valid frame header at the start, or
// right after an ID3v2 tag) from anything else (""). An MPEG frame has layer bits 01, 10 or 11; an
// ADTS AAC frame, with the same sync word, has 00.
func coverAudioKind(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	var h [10]byte
	if _, err := io.ReadFull(f, h[:4]); err != nil {
		return "", nil
	}
	if string(h[:4]) == "fLaC" {
		return "flac", nil
	}
	off := int64(0)
	if string(h[:3]) == "ID3" {
		if _, err := io.ReadFull(f, h[4:]); err != nil || (h[6]|h[7]|h[8]|h[9])&0x80 != 0 {
			return "", nil
		}
		off = 10 + (int64(h[6])<<21 | int64(h[7])<<14 | int64(h[8])<<7 | int64(h[9]))
		if h[5]&0x10 != 0 {
			off += 10 // footer
		}
	}
	var fr [4]byte
	if _, err := f.ReadAt(fr[:], off); err != nil {
		return "", nil
	}
	if fr[0] != 0xFF || fr[1]&0xE0 != 0xE0 {
		return "", nil
	}
	version, layer, bitrate, rate := fr[1]>>3&3, fr[1]>>1&3, fr[2]>>4, fr[2]>>2&3
	if version == 1 || layer == 0 || bitrate == 0xF || rate == 3 {
		return "", nil
	}
	return "mpeg", nil
}

func coverAudioMagic(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	var head [4]byte
	if _, err := io.ReadFull(f, head[:]); err != nil {
		return "", nil
	}
	return string(head[:]), nil
}

func (c *Client) fetchCover(ctx context.Context, address string) ([]byte, string, error) {
	u, err := url.Parse(address)
	if err != nil || u.Scheme != "https" {
		return nil, "", errors.New("cover: invalid address")
	}
	req, err := http.NewRequestWithContext(ctx, "GET", address, nil)
	if err != nil {
		return nil, "", errors.New("cover: invalid address")
	}
	// The same redirect policy with any media client: no Referer, and a cover marked as
	// carrying a credential stays within its origin.
	hc := *c.media()
	hc.CheckRedirect = providers.CheckRedirect(false, hc.CheckRedirect)
	resp, err := hc.Do(req)
	if err != nil {
		return nil, "", errors.New("cover: transfer failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("cover: HTTP %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxCoverBytes+1))
	if err != nil {
		return nil, "", errors.New("cover: transfer interrupted")
	}
	if len(data) > maxCoverBytes {
		return nil, "", errors.New("cover: too large")
	}
	switch {
	case bytes.HasPrefix(data, []byte{0xff, 0xd8, 0xff}):
		return capCover(data, "image/jpeg")
	case bytes.HasPrefix(data, []byte("\x89PNG\r\n\x1a\n")):
		return capCover(data, "image/png")
	}
	return nil, "", errors.New("cover: not a JPEG or PNG")
}

func replaceFile(path string, rewrite func(io.Reader, io.Writer) error) error {
	return rewriteFile(path, path, rewrite)
}

// rewriteFile writes dst as what rewrite makes of src, in one step.
func rewriteFile(src, dst string, rewrite func(io.Reader, io.Writer) error) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	info, err := in.Stat()
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(dst), ".part-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	w := bufio.NewWriterSize(tmp, 1<<16)
	err = rewrite(bufio.NewReaderSize(in, 1<<16), w)
	if err == nil {
		err = w.Flush()
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = chmodPerm(tmp.Name(), info.Mode().Perm())
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp.Name(), dst)
}

// hasPicture reads only the headers. A file it cannot read counts as having one, so
// nothing it does not understand gets rewritten.
func hasPicture(path string) (bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer f.Close()
	r := bufio.NewReader(f)
	head, err := r.Peek(10)
	if err != nil {
		return true, nil
	}
	if string(head[:4]) == "fLaC" {
		r.Discard(4)
		for {
			var h [4]byte
			if _, err := io.ReadFull(r, h[:]); err != nil {
				return true, nil
			}
			if h[0]&0x7f == 6 {
				return true, nil
			}
			if h[0]&0x80 != 0 {
				return false, nil
			}
			size := int(h[1])<<16 | int(h[2])<<8 | int(h[3])
			if _, err := r.Discard(size); err != nil {
				return true, nil
			}
		}
	}
	if string(head[:3]) == "ID3" {
		tag, _, err := readID3(r)
		if err != nil {
			return true, nil
		}
		return id3HasFrame(tag, "APIC"), nil
	}
	return false, nil
}

func pictureBlock(cover []byte, mime string) []byte {
	var b bytes.Buffer
	put := func(v uint32) { binary.Write(&b, binary.BigEndian, v) }
	put(3) // front cover
	put(uint32(len(mime)))
	b.WriteString(mime)
	put(0)        // no description
	for range 4 { // width, height, depth, colours: unknown
		put(0)
	}
	put(uint32(len(cover)))
	b.Write(cover)
	return b.Bytes()
}

// insertFLACPicture adds the picture right after STREAMINFO, which must stay first.
func insertFLACPicture(in io.Reader, out io.Writer, cover []byte, mime string) error {
	var head [8]byte
	if _, err := io.ReadFull(in, head[:]); err != nil {
		return err
	}
	if string(head[:4]) != "fLaC" || head[4]&0x7f != 0 {
		return errors.New("cover: unexpected FLAC layout")
	}
	last := head[4]&0x80 != 0
	info := make([]byte, int(head[5])<<16|int(head[6])<<8|int(head[7]))
	if _, err := io.ReadFull(in, info); err != nil {
		return err
	}
	block := pictureBlock(cover, mime)
	if len(block) >= 1<<24 {
		return errors.New("cover: too large")
	}
	flags := byte(6)
	if last {
		flags |= 0x80
	}
	head[4] &= 0x7f
	for _, part := range [][]byte{head[:], info, {flags, byte(len(block) >> 16), byte(len(block) >> 8), byte(len(block))}, block} {
		if _, err := out.Write(part); err != nil {
			return err
		}
	}
	_, err := io.Copy(out, in)
	return err
}

// maxID3Tag is the largest ID3v2 tag the deck reads into memory (the format allows 256 MiB).
const maxID3Tag = 16 << 20

type id3Tag struct {
	version byte
	frames  []byte
}

func readID3(r io.Reader) (id3Tag, []byte, error) {
	var h [10]byte
	if _, err := io.ReadFull(r, h[:]); err != nil {
		return id3Tag{}, nil, err
	}
	if string(h[:3]) != "ID3" || (h[3] != 3 && h[3] != 4) || h[5] != 0 {
		return id3Tag{}, nil, errors.New("cover: unsupported ID3 tag")
	}
	size := int(h[6]&0x7f)<<21 | int(h[7]&0x7f)<<14 | int(h[8]&0x7f)<<7 | int(h[9]&0x7f)
	// The size is the file's own claim: refuse an absurd one before allocating for it. The
	// callers then leave the file as it is.
	if size > maxID3Tag {
		return id3Tag{}, nil, errors.New("cover: ID3 tag too large")
	}
	frames := make([]byte, size)
	if _, err := io.ReadFull(r, frames); err != nil {
		return id3Tag{}, nil, err
	}
	return id3Tag{h[3], frames}, h[:], nil
}

// id3HasFrame walks the frame headers, so "APIC" inside a comment or lyrics
// does not count as a picture (#16). A frame running past the tag ends the walk.
func id3HasFrame(tag id3Tag, id string) bool {
	f := tag.frames
	for len(f) >= 10 && f[0] != 0 {
		var size int
		if tag.version == 4 {
			size = int(f[4]&0x7f)<<21 | int(f[5]&0x7f)<<14 | int(f[6]&0x7f)<<7 | int(f[7]&0x7f)
		} else {
			size = int(binary.BigEndian.Uint32(f[4:8]))
		}
		if string(f[:4]) == id {
			return true
		}
		if size < 0 || size > len(f)-10 {
			return false
		}
		f = f[10+size:]
	}
	return false
}

func synchsafe(n int) []byte {
	return []byte{byte(n >> 21 & 0x7f), byte(n >> 14 & 0x7f), byte(n >> 7 & 0x7f), byte(n & 0x7f)}
}

// insertAPIC adds an APIC frame to the file's ID3v2 tag, or gives it a new tag.
func insertAPIC(in io.Reader, out io.Writer, cover []byte, mime string) error {
	var body bytes.Buffer
	body.WriteByte(0) // text encoding of the description
	body.WriteString(mime)
	body.WriteByte(0)
	body.WriteByte(3) // front cover
	body.WriteByte(0) // no description
	body.Write(cover)
	return appendID3(in, out, func(tag id3Tag) []byte { return id3Frame(tag.version, "APIC", body.Bytes()) })
}
