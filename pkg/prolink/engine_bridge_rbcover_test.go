package prolink_test

import (
	"bytes"
	"image"
	"image/jpeg"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Cd1s/EngineX-OS/internal/testfixture"
	"github.com/Cd1s/EngineX-OS/internal/testlibrary"
	"github.com/Cd1s/EngineX-OS/pkg/prolink"
	"github.com/Cd1s/EngineX-OS/pkg/rbstate"
)

// A rekordbox stick's cover lives only in its export (2026-11-29, covers read in place): the library row
// has the 20-byte hash, no Artwork file exists, and the mount's browse table maps the hash to the export's
// picture. The Pro DJ Link exporter serves that picture, the one Engine shows, and writes no Artwork file.
func TestEngineBridgeRekordboxStickCoverFromTheBrowseTable(t *testing.T) {
	bridgeNoStreams(t)
	_, root, db := testlibrary.Create(t)
	bridgeExec(t, db, `INSERT INTO Track(id,path,filename,length,albumArtId) VALUES(1,'../Music/a.wav','a.wav',4,7)`)
	beat, _, _, overview := bridgeEnginePerformance(t)
	bridgeExec(t, db, `UPDATE PerformanceData SET beatData=?,overviewWaveFormData=? WHERE trackId=1`, beat, overview)
	const src = "/PIONEER/Artwork/00042/rb-cover.jpg"
	bridgeExec(t, db, `INSERT INTO AlbumArt(id,hash) VALUES(7,?)`, rbstate.DirectArtworkHash(src))
	var cover bytes.Buffer
	if err := jpeg.Encode(&cover, image.NewRGBA(image.Rect(0, 0, 5, 5)), nil); err != nil {
		t.Fatal(err)
	}
	testfixture.Write(t, root, strings.TrimPrefix(src, "/"), cover.Bytes())
	s := rbstate.New("11111111-2222-3333-4444-555555555555")
	s.Commit, s.Applied, s.Mode, s.Stamp = 3, 1700000123, rbstate.ModeOnDemand, "stamp-rb"
	s.Tracks["music/a.wav"] = &rbstate.Track{Key: "music/a.wav", EngineID: 1, Rel: "Music/a.wav", ArtworkPath: src}
	dbDir := filepath.Join(root, "Engine Library", "Database2")
	if err := s.Save(dbDir); err != nil {
		t.Fatal(err)
	}
	if err := rbstate.SaveBrowseIndex(dbDir, s); err != nil {
		t.Fatal(err)
	}
	if err := prolink.SyncEngineToPioneerExport(root); err != nil {
		t.Fatal(err)
	}
	tr := bridgeReadLibrary(t, root).Tracks[0]
	if tr.ArtworkPath == "" {
		t.Fatal("the exporter found no cover for a rekordbox stick's track")
	}
	if art, err := os.ReadFile(filepath.Join(root, tr.ArtworkPath)); err != nil || !bytes.Equal(art, cover.Bytes()) {
		t.Fatalf("exported cover %s is not the export's picture: %v", tr.ArtworkPath, err)
	}
	if entries, _ := os.ReadDir(filepath.Join(root, "Engine Library", "Artwork")); len(entries) != 0 {
		t.Fatalf("the exporter wrote %d Artwork files", len(entries))
	}
}
