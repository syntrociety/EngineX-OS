package providers

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestWebDAVReviewFixRootConfinementAndRedirects(t *testing.T) {
	var escapedHits atomic.Int32
	var offOriginSawAuth atomic.Bool

	signedAudio := []byte("CLOUDREVE_SIGNED_AUDIO")
	signedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" || r.Header.Get("Referer") != "" {
			offOriginSawAuth.Store(true)
			http.Error(w, "leaked auth/referer", http.StatusBadRequest)
			return
		}
		if r.URL.Path != "/signed/blob" || r.URL.Query().Get("X-Amz-Signature") != "cloudreve-sig" {
			http.Error(w, "bad signed request", http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "audio/mpeg")
		_, _ = w.Write(signedAudio)
	}))
	defer signedSrv.Close()

	validAudio := []byte("VALID_ROOT_AUDIO")
	escapedAudio := []byte("ESCAPED_SECRET_AUDIO")

	webSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, pass, ok := r.BasicAuth()
		if !ok || user != "davuser" || pass != "davsecret" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/music/", "/music":
			if r.Method == "PROPFIND" {
				w.Header().Set("Content-Type", "application/xml")
				w.WriteHeader(http.StatusMultiStatus)
				fmt.Fprint(w, `<?xml version="1.0"?><D:multistatus xmlns:D="DAV:">
  <D:response><D:href>/music/</D:href><D:propstat><D:prop><D:resourcetype><D:collection/></D:resourcetype></D:prop></D:propstat></D:response>
  <D:response><D:href>/music/House/</D:href><D:propstat><D:prop><D:displayname>House</D:displayname><D:resourcetype><D:collection/></D:resourcetype></D:prop></D:propstat></D:response>
  <D:response><D:href>/secret/</D:href><D:propstat><D:prop><D:displayname>Leaked</D:displayname><D:resourcetype><D:collection/></D:resourcetype></D:prop></D:propstat></D:response>
</D:multistatus>`)
				return
			}
		case "/music/House/", "/music/House":
			if r.Method == "PROPFIND" {
				w.Header().Set("Content-Type", "application/xml")
				w.WriteHeader(http.StatusMultiStatus)
				fmt.Fprint(w, `<?xml version="1.0"?><D:multistatus xmlns:D="DAV:">
  <D:response><D:href>/music/House/</D:href><D:propstat><D:prop><D:resourcetype><D:collection/></D:resourcetype></D:prop></D:propstat></D:response>
  <D:response><D:href>/music/House/a.mp3</D:href><D:propstat><D:prop><D:contenttype>audio/mpeg</D:contenttype></D:prop></D:propstat></D:response>
  <D:response><D:href>/secret/escape.mp3</D:href><D:propstat><D:prop><D:contenttype>audio/mpeg</D:contenttype></D:prop></D:propstat></D:response>
</D:multistatus>`)
				return
			}
		case "/music/House/a.mp3":
			w.Header().Set("Content-Type", "audio/mpeg")
			_, _ = w.Write(validAudio)
			return
		case "/music/cloudreve.mp3":
			http.Redirect(w, r, signedSrv.URL+"/signed/blob?X-Amz-Signature=cloudreve-sig", http.StatusFound)
			return
		case "/music/redir-out.mp3":
			http.Redirect(w, r, "/secret/escape.mp3", http.StatusFound)
			return
		case "/music/propredir/", "/music/propredir":
			http.Redirect(w, r, "/secret/", http.StatusFound)
			return
		}

		if strings.HasPrefix(r.URL.Path, "/secret") || strings.HasPrefix(r.URL.Path, "/music2") {
			escapedHits.Add(1)
			if r.Method == "PROPFIND" {
				w.Header().Set("Content-Type", "application/xml")
				w.WriteHeader(http.StatusMultiStatus)
				fmt.Fprint(w, `<?xml version="1.0"?><D:multistatus xmlns:D="DAV:">
  <D:response><D:href>/secret/</D:href><D:propstat><D:prop><D:resourcetype><D:collection/></D:resourcetype></D:prop></D:propstat></D:response>
  <D:response><D:href>/secret/escape.mp3</D:href><D:propstat><D:prop><D:contenttype>audio/mpeg</D:contenttype></D:prop></D:propstat></D:response>
</D:multistatus>`)
				return
			}
			w.Header().Set("Content-Type", "audio/mpeg")
			_, _ = w.Write(escapedAudio)
			return
		}
		http.NotFound(w, r)
	}))
	defer webSrv.Close()

	p := NewSelfHostedProvider(NASConfig{
		Protocol: "webdav",
		URL:      webSrv.URL + "/music/",
		Username: "davuser",
		Password: "davsecret",
		Enabled:  true,
	}, nil)
	ctx := context.Background()

	// PROPFIND inside root omits out-of-root entries.
	lists, err := p.Playlists(ctx)
	if err != nil {
		t.Fatalf("Playlists: %v", err)
	}
	for _, pl := range lists {
		if strings.Contains(pl.ID, "/secret") || pl.Title == "Leaked" {
			t.Fatalf("Playlists exposed out-of-root collection %+v", pl)
		}
	}
	tracks, err := p.PlaylistTracks(ctx, "/music/House/")
	if err != nil {
		t.Fatalf("PlaylistTracks(/music/House/): %v", err)
	}
	for _, tr := range tracks {
		if strings.Contains(tr.ID, "/secret") {
			t.Fatalf("PlaylistTracks exposed out-of-root track %+v", tr)
		}
	}

	// Out-of-root playlist lookups and redirects fail without touching /secret or /music2.
	for _, badList := range []string{
		"../secret/",
		"/secret/",
		"/music2/",
		"/music/%2e%2e/secret/",
		"/music/propredir/",
		webSrv.URL + "/secret/",
	} {
		if got, err := p.PlaylistTracks(ctx, badList); err == nil {
			t.Fatalf("PlaylistTracks(%q) succeeded (%+v), want root confinement error", badList, got)
		}
	}

	// Out-of-root downloads, userinfo overrides, and same-origin escape redirects fail cleanly.
	destDir := t.TempDir()
	hostPort := strings.TrimPrefix(webSrv.URL, "http://")
	for _, badTrack := range []string{
		"../secret/escape.mp3",
		"/secret/escape.mp3",
		"/music2/escape.mp3",
		"/music/%2e%2e/secret/escape.mp3",
		"/music/%2e%2e%2fsecret/escape.mp3",
		"/music/redir-out.mp3",
		"http://evil:pw@" + hostPort + "/music/House/a.mp3",
		webSrv.URL + "/secret/escape.mp3",
	} {
		if gotPath, err := p.DownloadTrack(ctx, badTrack, destDir); err == nil {
			t.Fatalf("DownloadTrack(%q) escaped root to %q, want error", badTrack, gotPath)
		}
	}
	if got := escapedHits.Load(); got != 0 {
		t.Fatalf("out-of-root upstream handler received %d requests, want 0", got)
	}

	// Valid in-root download still works.
	savedValid, err := p.DownloadTrack(ctx, "/music/House/a.mp3", destDir)
	if err != nil {
		t.Fatalf("valid DownloadTrack: %v", err)
	}
	if b, err := os.ReadFile(savedValid); err != nil || !bytes.Equal(b, validAudio) {
		t.Fatalf("valid file = %q (%v), want %q", b, err, validAudio)
	}

	// Off-origin Cloudreve signed redirect still works with auth/Referer stripped.
	savedSigned, err := p.DownloadTrack(ctx, "/music/cloudreve.mp3", destDir)
	if err != nil {
		t.Fatalf("Cloudreve signed redirect DownloadTrack: %v", err)
	}
	if b, err := os.ReadFile(savedSigned); err != nil || !bytes.Equal(b, signedAudio) {
		t.Fatalf("signed file = %q (%v), want %q", b, err, signedAudio)
	}
	if offOriginSawAuth.Load() {
		t.Fatal("off-origin signed redirect received Authorization or Referer")
	}
}

func TestWebDAVReviewFixBoundedCacheWriteAndCleanup(t *testing.T) {
	hugeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/music/huge.mp3" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Length", "1073741825") // 1 GiB + 1 byte
		w.Header().Set("Content-Type", "audio/mpeg")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(bytes.Repeat([]byte("A"), 4096))
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		<-r.Context().Done()
	}))
	defer hugeSrv.Close()

	p := NewSelfHostedProvider(NASConfig{
		Protocol: "webdav",
		URL:      hugeSrv.URL + "/music/",
		Enabled:  true,
	}, nil)

	destDir := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
	defer cancel()

	start := time.Now()
	// The Link route's download: the limit is the caller's (webui passes 1 GiB).
	// An ordinary DownloadTrack has none; download_limit_test.go covers that.
	_, err := p.DownloadTrackLimited(ctx, "/music/huge.mp3", destDir, 1<<30)
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("expected DownloadTrackLimited to reject >1 GiB response")
	}
	if !strings.Contains(err.Error(), "exceeds maximum allowed size") {
		t.Fatalf("DownloadTrackLimited error = %v (after %v), want size-limit rejection", err, elapsed)
	}
	entries, rerr := os.ReadDir(destDir)
	if rerr != nil {
		t.Fatal(rerr)
	}
	if len(entries) != 0 {
		t.Fatalf("expected 0 partial files left in %s, got %v", destDir, entries)
	}
}
