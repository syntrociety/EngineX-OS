package rbstate

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func coverSnapshot(paths ...string) *Snapshot {
	s := New("11111111-2222-3333-4444-555555555555")
	s.Commit, s.Applied, s.Mode, s.Stamp = 7, 1700000123, ModeOnDemand, "stamp-abc"
	for i, p := range paths {
		key := "contents/" + string(rune('a'+i)) + ".mp3"
		s.Tracks[key] = &Track{Key: key, EngineID: int64(i + 1), Rel: "Contents/x.mp3", ArtworkPath: p}
	}
	return s
}

func browseRows(t *testing.T, dbDir string) (resolved bool, art map[string]string) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dbDir, BrowseIndexName))
	if err != nil {
		t.Fatal(err)
	}
	art = map[string]string{}
	for _, line := range strings.Split(string(raw), "\n") {
		if line == "R\t1" {
			resolved = true
		}
		if f := strings.SplitN(line, "\t", 3); len(f) == 3 && f[0] == "A" {
			art[f[1]] = f[2]
		}
	}
	return resolved, art
}

// Round 3 (review Finding 4): the hook opens a cover's table path exactly, one open, so the mount writes
// each as it is on the stick: the hidden or lowercase export folder, another case, NFD names. A cover
// whose folder is not on the stick keeps the export's path (the hook finds nothing there either). A table outside a stick's Database2 keeps the export's
// own paths and no R row (a table from an older build reads the same way). Each folder's names are checked
// once, so a picture missing from a folder that is there keeps its row: the hook finds no file and Engine
// shows the placeholder, as it does for a stock library without the file.
func TestSaveBrowseIndexWritesEachCoverAsItIsOnTheStick(t *testing.T) {
	mount := t.TempDir()
	dbDir := filepath.Join(mount, "Engine Library", "Database2")
	for _, p := range []string{dbDir, filepath.Join(mount, ".pioneer", "aRTWORK", "Café"), filepath.Join(mount, ".pioneer", "aRTWORK", "00001")} {
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{".pioneer/aRTWORK/Café/C00.JPG", ".pioneer/aRTWORK/00001/a1.jpg", ".pioneer/aRTWORK/00001/a2.jpg"} {
		if err := os.WriteFile(filepath.Join(mount, f), []byte{0xFF, 0xD8, 0xFF}, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	odd, plain, plain2, gone := "/PIONEER/Artwork/Café/c00.jpg", "/PIONEER/Artwork/00001/a1.jpg", "/PIONEER/Artwork/00001/a2.jpg", "/PIONEER/Artwork/00099/a9.jpg"
	s := coverSnapshot(odd, plain, plain2, gone)
	if err := SaveBrowseIndex(dbDir, s); err != nil {
		t.Fatal(err)
	}
	resolved, art := browseRows(t, dbDir)
	if !resolved {
		t.Fatal("a table on a stick has no R row")
	}
	want := map[string]string{
		DirectArtworkStem(odd):    "/.pioneer/aRTWORK/Café/C00.JPG",
		DirectArtworkStem(plain):  "/.pioneer/aRTWORK/00001/a1.jpg",
		DirectArtworkStem(plain2): "/.pioneer/aRTWORK/00001/a2.jpg",
		DirectArtworkStem(gone):   gone,
	}
	if len(art) != len(want) {
		t.Fatalf("cover rows %v, want %v", art, want)
	}
	for stem, p := range want {
		if art[stem] != p {
			t.Fatalf("cover %s: row %q, want %q", stem, art[stem], p)
		}
		if _, err := os.Stat(filepath.Join(mount, p)); err != nil && p != gone {
			t.Fatalf("row %q does not open as written: %v", p, err)
		}
	}
	elsewhere := t.TempDir()
	if err := SaveBrowseIndex(elsewhere, s); err != nil {
		t.Fatal(err)
	}
	if resolved, art := browseRows(t, elsewhere); resolved || art[DirectArtworkStem(odd)] != odd || len(art) != 4 {
		t.Fatalf("a table outside a stick: resolved=%v rows=%v", resolved, art)
	}
}

// Round 3 (review Finding 7): the suite's lookup reads the table and the snapshot only when one of them
// changed, keeps one library per stick (two sticks read in turn do not evict each other) and sees a
// table replaced by one of the same size.
func TestBrowseArtworkPathReadsNoFileWhileNothingChanged(t *testing.T) {
	dirs := []string{t.TempDir(), t.TempDir()}
	for i, dir := range dirs {
		s := coverSnapshot("/PIONEER/Artwork/00001/a" + string(rune('1'+i)) + ".jpg")
		if err := s.Save(dir); err != nil {
			t.Fatal(err)
		}
		if err := SaveBrowseIndex(dir, s); err != nil {
			t.Fatal(err)
		}
	}
	stem := func(i int) string {
		return DirectArtworkStem("/PIONEER/Artwork/00001/a" + string(rune('1'+i)) + ".jpg")
	}
	before := browseArtReads
	for n := 0; n < 1000; n++ {
		i := n % 2
		if p, ok := BrowseArtworkPath(dirs[i], stem(i)); !ok || !strings.HasSuffix(p, ".jpg") {
			t.Fatalf("lookup %d: %q %v", n, p, ok)
		}
	}
	if got := browseArtReads - before; got != 2 {
		t.Fatalf("1,000 lookups on two unchanged sticks read their tables %d times, want 2", got)
	}
	s := coverSnapshot("/PIONEER/Artwork/00001/b1.jpg") // the same length as a1.jpg
	if err := SaveBrowseIndex(dirs[0], s); err != nil {
		t.Fatal(err)
	}
	if _, ok := BrowseArtworkPath(dirs[0], stem(0)); ok {
		t.Fatal("a replaced table was not read again")
	}
	if p, ok := BrowseArtworkPath(dirs[0], DirectArtworkStem("/PIONEER/Artwork/00001/b1.jpg")); !ok || p != "/PIONEER/Artwork/00001/b1.jpg" {
		t.Fatalf("the new table's cover: %q %v", p, ok)
	}
}
