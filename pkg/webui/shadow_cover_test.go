package webui

import (
	"bytes"
	"crypto/sha1"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Cd1s/EngineX-OS/internal/migration"
	"github.com/Cd1s/EngineX-OS/internal/testlibrary"
	"github.com/Cd1s/EngineX-OS/pkg/enginedb"
	"github.com/Cd1s/EngineX-OS/pkg/rbstate"
)

// 2026-11-29: the other deck's silent copy of a track showed no cover. Engine takes a local
// file's cover from its tags, and the copy of a track whose cover lives in the source's library
// (Artwork folder, rekordbox export) had none. The source serves the cover it shows
// (/peer/decks/{n}/art) and the copy carries it in its tags before Engine first sees it.
func TestShadowCopyCarriesTheSourceCover(t *testing.T) {
	shadowBeaconOn = false
	data := t.TempDir()
	shadowDataRoot = data
	defer func() { shadowDataRoot, shadowBeaconOn = "/data", true }()
	audio := append([]byte{0xFF, 0xFB, 0x90, 0x00}, bytes.Repeat([]byte{0}, 413)...)
	os.MkdirAll(filepath.Join(data, migration.DataName+"/Stream"), 0o755)
	os.WriteFile(filepath.Join(data, migration.DataName+"/Stream/a.mp3"), audio, 0o644)
	lib := filepath.Join(data, "AppDataUser/AIR Music Technology/Engine/Engine Library")
	os.MkdirAll(filepath.Join(lib, "Database2"), 0o755)
	dbFile, _, seedDB := testlibrary.Create(t)
	track, beats, overview := validTestPerformanceBlobs(128.0)
	qc := func(b []byte) []byte { c, _ := enginedb.QCompress(b); return c }
	img := image.NewRGBA(image.Rect(0, 0, 16, 16))
	img.Set(1, 1, color.RGBA{R: 200, A: 255})
	var pic bytes.Buffer
	jpeg.Encode(&pic, img, nil)
	sum := sha1.Sum([]byte("cover of a.mp3"))
	res, err := seedDB.Exec(`INSERT INTO AlbumArt (hash, albumArt) VALUES (?, NULL)`, sum[:])
	if err != nil {
		t.Fatal(err)
	}
	artID, _ := res.LastInsertId()
	if _, err := seedDB.Exec(`INSERT INTO Track (path, filename, bpmAnalyzed, isAnalyzed, albumArtId) VALUES ('../../../../`+migration.DataName+`/Stream/a.mp3', 'a.mp3', 128.0, 1, ?)`, artID); err != nil {
		t.Fatal(err)
	}
	if _, err := seedDB.Exec(`UPDATE PerformanceData SET trackData=?, overviewWaveFormData=?, beatData=?`, qc(track), qc(overview), qc(beats)); err != nil {
		t.Fatal(err)
	}
	dbBytes, err := os.ReadFile(dbFile)
	if err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(lib, "Database2", "m.db"), dbBytes, 0o644)
	os.MkdirAll(filepath.Join(lib, "Artwork"), 0o755)
	os.WriteFile(filepath.Join(lib, "Artwork", base64.RawURLEncoding.EncodeToString(sum[:])+".jpg"), pic.Bytes(), 0o644)

	a := httptest.NewServer(New(Config{UIDir: t.TempDir(), StateDir: t.TempDir()}, nil))
	defer a.Close()
	body := `[{"deck":2,"net":"net://u/(Unknown)/` + migration.DataName + `/Stream/a.mp3","playing":true,"positionMs":1000}]`
	if resp, err := http.Post(a.URL+"/v1/enginex/decks", "application/json", strings.NewReader(body)); err != nil || resp.StatusCode != 200 {
		t.Fatalf("post: %v %v", resp, err)
	}
	var peer struct{ Decks []deckState }
	resp, _ := http.Get(a.URL + "/peer/decks")
	json.NewDecoder(resp.Body).Decode(&peer)
	resp.Body.Close()
	if len(peer.Decks) != 1 || peer.Decks[0].Key == "" {
		t.Fatalf("peer decks: %+v", peer.Decks)
	}
	art, err := http.Get(a.URL + "/peer/decks/2/art?key=" + url.QueryEscape(peer.Decks[0].Key))
	if err != nil {
		t.Fatal(err)
	}
	served, _ := io.ReadAll(art.Body)
	art.Body.Close()
	if art.StatusCode != http.StatusOK || !bytes.Equal(served, pic.Bytes()) {
		t.Fatalf("the source served its cover with %d (%d bytes)", art.StatusCode, len(served))
	}

	dirB := t.TempDir()
	bs := New(Config{UIDir: filepath.Join(dirB, "ui"), StateDir: t.TempDir()}, nil)
	bs.shadow.dataRoot = t.TempDir()
	b := httptest.NewServer(bs)
	defer b.Close()
	roleBefore := fourDeckRolePath
	fourDeckRolePath = filepath.Join(t.TempDir(), "role")
	defer func() { fourDeckRolePath = roleBefore }()
	os.WriteFile(fourDeckRolePath, []byte("13\n"), 0o644)
	os.MkdirAll(filepath.Join(dirB, "ui"), 0o755)
	uiPost(t, b.URL, "fourDeckWaveform=1&shadowMode=engine")
	u, _ := url.Parse(a.URL)
	bs.shadow.mu.Lock()
	bs.shadow.peerPort, _ = strconv.Atoi(u.Port())
	bs.shadow.peers["127.0.0.1"] = time.Now()
	bs.shadow.mu.Unlock()
	deadline := time.Now().Add(3 * time.Second)
	for {
		bs.shadowPollPeers()
		if _, decks := shadowGetJSON(t, b.URL+"/v1/enginex/shadow"); len(decks) == 1 && decks[0].Path != "" {
			got, _ := os.ReadFile(decks[0].Path)
			if !bytes.HasPrefix(got, []byte("ID3")) || !bytes.Contains(got, []byte("APIC")) || !bytes.Contains(got, pic.Bytes()) || !bytes.HasSuffix(got, audio) {
				t.Fatalf("the copy %s carries no cover (%d bytes, ID3 %v)", decks[0].Path, len(got), bytes.HasPrefix(got, []byte("ID3")))
			}
			// The source's library is only read: Engine's live m.db has no other writer (§3.2).
			if now, err := os.ReadFile(filepath.Join(lib, "Database2", "m.db")); err != nil || !bytes.Equal(now, dbBytes) {
				t.Fatalf("serving the cover changed the source's m.db (err %v)", err)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the peer's track was never copied")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// Round 3 (review Finding 2): the source's cover of a track on a rekordbox stick lives only in the
// export: the stick's library row has the 20-byte hash, there is no Artwork file, and the browse table
// names the picture as it is on the stick. The source serves that picture for its peer's copy, and
// reads the stick's library only.
func TestOwnCoverOfARekordboxStickIsTheExportsPicture(t *testing.T) {
	media := t.TempDir()
	stick := filepath.Join(media, "RBSTICK")
	lib := filepath.Join(stick, "Engine Library")
	dbDir := filepath.Join(lib, "Database2")
	for _, d := range []string{dbDir, filepath.Join(stick, "Contents"), filepath.Join(stick, ".PIONEER", "Artwork", "00001")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	track := filepath.Join(stick, "Contents", "a.mp3")
	os.WriteFile(track, append([]byte{0xFF, 0xFB, 0x90, 0x64}, make([]byte, 413)...), 0o644)
	img := image.NewRGBA(image.Rect(0, 0, 20, 20))
	img.Set(2, 2, color.RGBA{G: 200, A: 255})
	var pic bytes.Buffer
	jpeg.Encode(&pic, img, nil)
	os.WriteFile(filepath.Join(stick, ".PIONEER", "Artwork", "00001", "a1.jpg"), pic.Bytes(), 0o644)
	const export = "/PIONEER/Artwork/00001/a1.jpg"
	dbFile, _, seed := testlibrary.Create(t)
	res, err := seed.Exec(`INSERT INTO AlbumArt (hash, albumArt) VALUES (?, NULL)`, rbstate.DirectArtworkHash(export))
	if err != nil {
		t.Fatal(err)
	}
	artID, _ := res.LastInsertId()
	res, err = seed.Exec(`INSERT INTO Track (path, filename, albumArtId) VALUES ('../Contents/a.mp3', 'a.mp3', ?)`, artID)
	if err != nil {
		t.Fatal(err)
	}
	trackID, _ := res.LastInsertId()
	dbBytes, err := os.ReadFile(dbFile)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(dbDir, "m.db"), dbBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	snap := rbstate.New("11111111-2222-3333-4444-555555555555")
	snap.Commit, snap.Applied, snap.Mode, snap.Stamp = 3, 1700000123, rbstate.ModeOnDemand, "stamp"
	snap.Tracks["contents/a.mp3"] = &rbstate.Track{Key: "contents/a.mp3", EngineID: trackID, Rel: "Contents/a.mp3", ArtworkPath: export}
	if err = snap.Save(dbDir); err != nil {
		t.Fatal(err)
	}
	if err = rbstate.SaveBrowseIndex(dbDir, snap); err != nil {
		t.Fatal(err)
	}
	s := New(Config{UIDir: t.TempDir(), StateDir: t.TempDir()}, nil)
	s.shadow.mediaRoot = media
	got, err := s.ownCover(t.Context(), deckState{Path: track})
	if err != nil || !bytes.Equal(got, pic.Bytes()) {
		t.Fatalf("the cover of a rekordbox stick's track: %d bytes, err %v", len(got), err)
	}
	if now, err := os.ReadFile(filepath.Join(dbDir, "m.db")); err != nil || !bytes.Equal(now, dbBytes) {
		t.Fatalf("serving the cover changed the stick's m.db (err %v)", err)
	}
	if entries, _ := os.ReadDir(filepath.Join(lib, "Artwork")); len(entries) != 0 {
		t.Fatalf("serving the cover wrote %d Artwork files", len(entries))
	}
}
