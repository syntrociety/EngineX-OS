package providers

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Cd1s/EngineX-OS/internal/testsmb"
)

// The size limit belongs to the Link route, where another unit asks this deck to
// fetch a track (webui passes it through DownloadTrackLimited). The DJ's own WebDAV,
// Subsonic, Plex and SMB servers have none, as before deck share: a recorded set or
// a high-resolution file above 1 GiB is an ordinary track. bedace2d made 1 GiB the
// default for every download.

const overOneGiB = (1 << 30) + 1

// oversizeServer answers every GET with a body that says it is one byte over 1 GiB,
// sends 64 KiB of it and drops the connection. A download with a 1 GiB limit refuses
// it from the header alone; one without a limit starts reading.
func oversizeServer(t *testing.T, sent *atomic.Int64) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "audio/flac")
		w.Header().Set("Content-Length", "1073741825")
		w.WriteHeader(http.StatusOK)
		n, _ := w.Write(make([]byte, 64<<10))
		sent.Add(int64(n))
		// Returning short of Content-Length makes net/http close the connection.
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestSelfHostedOrdinaryDownloadHasNoSizeLimit(t *testing.T) {
	cases := []struct{ proto, path, id string }{
		{"webdav", "/music/", "/music/long-set.flac"},
		{"subsonic", "", "tr-1"},
		{"plex", "", "/library/parts/7/file.flac"},
	}
	for _, c := range cases {
		t.Run(c.proto, func(t *testing.T) {
			var sent atomic.Int64
			srv := oversizeServer(t, &sent)
			p := NewSelfHostedProvider(NASConfig{Protocol: c.proto, URL: srv.URL + c.path, Username: "u", Password: "p", Token: "t", Enabled: true}, nil)
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()

			// The ordinary download reads the body: it ends on the dropped connection,
			// not on a size limit.
			dest := t.TempDir()
			_, err := p.DownloadTrack(ctx, c.id, dest)
			if errors.Is(err, ErrDownloadTooLarge) {
				t.Fatalf("an ordinary %s download above 1 GiB was refused by a size limit: %v", c.proto, err)
			}
			if err == nil || !errors.Is(err, io.ErrUnexpectedEOF) {
				t.Fatalf("ordinary %s download: err = %v, want the dropped connection (unexpected EOF)", c.proto, err)
			}
			if sent.Load() == 0 {
				t.Fatalf("ordinary %s download never read the body", c.proto)
			}
			if left, _ := os.ReadDir(dest); len(left) != 0 {
				t.Fatalf("a failed download left files behind: %v", left)
			}

			// The Link route's explicit limit still refuses the same track.
			_, err = p.DownloadTrackLimited(ctx, c.id, dest, 1<<30)
			if !errors.Is(err, ErrDownloadTooLarge) {
				t.Fatalf("%s DownloadTrackLimited(1 GiB): err = %v, want ErrDownloadTooLarge", c.proto, err)
			}
			if left, _ := os.ReadDir(dest); len(left) != 0 {
				t.Fatalf("a refused download left files behind: %v", left)
			}
		})
	}
}

// A provider has no limit until SetMaxDownloadBytes gives it one, and 0 takes it away.
func TestSelfHostedDownloadLimitIsOptIn(t *testing.T) {
	body := strings.Repeat("A", 8192)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// No Content-Length: only the copy can tell how long the body is.
		w.Header().Set("Content-Type", "audio/mpeg")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		io.WriteString(w, body)
	}))
	defer srv.Close()
	p := NewSelfHostedProvider(NASConfig{Protocol: "webdav", URL: srv.URL + "/dav/", Enabled: true}, nil)
	if got := p.maxDownloadLimit(); got != 0 {
		t.Fatalf("a new provider has a download limit of %d bytes, want none", got)
	}
	ctx := context.Background()
	dest := t.TempDir()
	p.SetMaxDownloadBytes(4096)
	if _, err := p.DownloadTrack(ctx, "/dav/a.mp3", dest); !errors.Is(err, ErrDownloadTooLarge) {
		t.Fatalf("with a 4096-byte limit: err = %v, want ErrDownloadTooLarge", err)
	}
	p.SetMaxDownloadBytes(0)
	file, err := p.DownloadTrack(ctx, "/dav/a.mp3", dest)
	if err != nil {
		t.Fatalf("with the limit removed: %v", err)
	}
	if b, _ := os.ReadFile(file); string(b) != body {
		t.Fatalf("downloaded %d bytes, want %d", len(b), len(body))
	}
	if _, err := p.DownloadTrackLimited(ctx, "/dav/a.mp3", dest, 4096); !errors.Is(err, ErrDownloadTooLarge) {
		t.Fatalf("DownloadTrackLimited(4096): err = %v, want ErrDownloadTooLarge", err)
	}
}

// The real thing, once: a track of 1 GiB + 1 MiB downloads in full from a WebDAV
// server and from a real smbd. It writes more than 2 GiB under TMPDIR, so it runs
// only with ENGINEX_BIG_DOWNLOAD_TEST=1.
func TestSelfHostedDownloadsATrackAboveOneGiB(t *testing.T) {
	if os.Getenv("ENGINEX_BIG_DOWNLOAD_TEST") != "1" {
		t.Skip("set ENGINEX_BIG_DOWNLOAD_TEST=1 (writes over 2 GiB under TMPDIR)")
	}
	const size = (1 << 30) + (1 << 20)
	sparse := func(t *testing.T, name string) {
		t.Helper()
		f, err := os.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		// A hole, with a marker at the very end to prove the tail arrived.
		if _, err := f.WriteAt([]byte("tail"), size-4); err != nil {
			t.Fatal(err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
	}
	check := func(t *testing.T, file string, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("download: %v", err)
		}
		f, err := os.Open(file)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		st, _ := f.Stat()
		tail := make([]byte, 4)
		f.ReadAt(tail, size-4)
		if st.Size() != size || string(tail) != "tail" {
			t.Fatalf("downloaded %d bytes ending %q, want %d ending \"tail\"", st.Size(), tail, size)
		}
		t.Logf("downloaded %d bytes (1 GiB + 1 MiB)", st.Size())
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	t.Run("webdav", func(t *testing.T) {
		root := t.TempDir()
		sparse(t, filepath.Join(root, "long-set.wav"))
		srv := httptest.NewServer(http.StripPrefix("/music/", http.FileServer(http.Dir(root))))
		defer srv.Close()
		p := NewSelfHostedProvider(NASConfig{Protocol: "webdav", URL: srv.URL + "/music/", Enabled: true}, nil)
		file, err := p.DownloadTrack(ctx, "/music/long-set.wav", t.TempDir())
		check(t, file, err)
	})
	t.Run("smb", func(t *testing.T) {
		s := testsmb.Start(t)
		sparse(t, filepath.Join(s.Root, "long-set.wav"))
		p := NewSelfHostedProvider(NASConfig{Protocol: "smb", URL: s.URL, Username: s.User, Password: s.Password, Enabled: true}, nil)
		file, err := p.DownloadTrack(ctx, "long-set.wav", t.TempDir())
		check(t, file, err)
	})
}
