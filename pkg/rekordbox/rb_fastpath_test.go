package rekordbox

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/Cd1s/EngineX-OS/internal/testfixture"
)

func pageSHA256List(t *testing.T, path string) [][32]byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile(%s): %v", path, err)
	}
	if len(b)%sqlcipherPageSize != 0 {
		t.Fatalf("%s length %d is not a multiple of %d", path, len(b), sqlcipherPageSize)
	}
	out := make([][32]byte, len(b)/sqlcipherPageSize)
	for i := range out {
		out[i] = sha256.Sum256(b[i*sqlcipherPageSize : (i+1)*sqlcipherPageSize])
	}
	return out
}

func countChangedCipherPages(a, b [][32]byte) int {
	n := min(len(a), len(b))
	changed := max(len(a), len(b)) - n
	for i := 0; i < n; i++ {
		if a[i] != b[i] {
			changed++
		}
	}
	return changed
}

func TestReadPDBTracksByIDMatchesFullParsePDBForSelectedTracks(t *testing.T) {
	dir := t.TempDir()
	pdbPath := filepath.Join(dir, "export.pdb")
	if err := os.WriteFile(pdbPath, testfixture.LargePDBLists(50, 4), 0o644); err != nil {
		t.Fatal(err)
	}

	full, err := ReadPDB(pdbPath)
	if err != nil {
		t.Fatalf("ReadPDB: %v", err)
	}
	wantIDs := map[uint32]bool{1: true, 27: true, 50: true}
	partial, err := ReadPDBTracksByID(pdbPath, wantIDs)
	if err != nil {
		t.Fatalf("ReadPDBTracksByID: %v", err)
	}
	if len(partial.Playlists) != 0 {
		t.Fatalf("ReadPDBTracksByID returned %d playlists, want 0", len(partial.Playlists))
	}
	if len(partial.Tracks) != len(wantIDs) {
		t.Fatalf("got %d tracks, want %d", len(partial.Tracks), len(wantIDs))
	}
	fullByID := map[uint32]Track{}
	for _, tr := range full.Tracks {
		fullByID[tr.ID] = tr
	}
	for _, tr := range partial.Tracks {
		want, ok := fullByID[tr.ID]
		if !ok {
			t.Fatalf("unexpected track ID %d", tr.ID)
		}
		if !reflect.DeepEqual(tr, want) {
			t.Fatalf("track %d mismatch:\ngot:  %+v\nwant: %+v", tr.ID, tr, want)
		}
	}
}

func TestPreparedOneLibraryMatchesFullReadAndRewritesOnlyChangedPages(t *testing.T) {
	ctx := context.Background()
	src := filepath.Join("testdata", "sqlcipher4_onelibrary.db")
	raw, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "exportLibrary.db")

	// Expand a multi-page encrypted copy by padding extra content rows into a temporary copy
	// using UpdateOneLibraryAllKeys helpers first so untouched data spans many pages.
	seedPath := filepath.Join(dir, "seed.db")
	if err := os.WriteFile(seedPath, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	plainSeed, err := decryptSQLCipher4ToTemp(ctx, seedPath, []byte(oneLibraryPassphrase))
	if err != nil {
		t.Fatalf("decrypt seed: %v", err)
	}
	defer os.Remove(plainSeed)

	salt, err := ReadSQLCipherSalt(seedPath)
	if err != nil {
		t.Fatal(err)
	}
	sdb, err := sql.Open("sqlite", (&url.URL{Scheme: "file", Path: plainSeed}).String())
	if err != nil {
		t.Fatal(err)
	}
	for id := 1000; id < 1120; id++ {
		if _, err := sdb.Exec(`INSERT INTO content(content_id, title, bpmx100, length, path, samplingRate, djComment) VALUES(?, ?, ?, ?, ?, ?, ?)`,
			id,
			"Bulk Track Title Padding String For Multiple SQLite BTree Leaf Pages",
			12800,
			240,
			filepath.ToSlash(testfixture.LargeTrackPath(id)),
			44100,
			"Consistent metadata padding comment string so content occupies many 4096-byte pages",
		); err != nil {
			sdb.Close()
			t.Fatalf("insert padding track %d: %v", id, err)
		}
	}
	if err := sdb.Close(); err != nil {
		t.Fatal(err)
	}
	inF, err := os.Open(plainSeed)
	if err != nil {
		t.Fatal(err)
	}
	st, err := inF.Stat()
	if err != nil {
		inF.Close()
		t.Fatal(err)
	}
	var encBuf bytes.Buffer
	if err := EncryptSQLCipher4(ctx, inF, st.Size(), &encBuf, salt, []byte(oneLibraryPassphrase)); err != nil {
		inF.Close()
		t.Fatal(err)
	}
	inF.Close()
	if err := os.WriteFile(dbPath, encBuf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	if binary.BigEndian.Uint16(encBuf.Bytes()[16:18]) == 4096 {
		t.Fatal("fixture unexpectedly appears unencrypted")
	}

	kc := &KeyCache{}
	defer kc.Clear()

	fullLib, err := ReadSQLiteKeys(ctx, dbPath, nil, kc)
	if err != nil {
		t.Fatalf("ReadSQLiteKeys: %v", err)
	}
	prep, decDur, err := PrepareOneLibrary(ctx, dbPath, kc)
	if err != nil {
		t.Fatalf("PrepareOneLibrary: %v", err)
	}
	defer prep.Close()
	if decDur < 0 {
		t.Fatalf("negative decrypt duration: %v", decDur)
	}
	wantIDs := map[uint32]bool{101: true, 1050: true}
	partLib, err := prep.ReadTracksByID(ctx, wantIDs)
	if err != nil {
		t.Fatalf("ReadTracksByID: %v", err)
	}
	if len(partLib.Tracks) != 2 {
		t.Fatalf("got %d tracks, want 2", len(partLib.Tracks))
	}
	fullByID := map[uint32]Track{}
	for _, tr := range fullLib.Tracks {
		fullByID[tr.ID] = tr
	}
	for _, tr := range partLib.Tracks {
		want, ok := fullByID[tr.ID]
		if !ok {
			t.Fatalf("missing ID %d in full read", tr.ID)
		}
		if !reflect.DeepEqual(tr, want) {
			t.Fatalf("track %d mismatch:\ngot:  %+v\nwant: %+v", tr.ID, tr, want)
		}
	}

	cues := map[uint32][]Cue{
		101: {{HotCue: 1, TimeMS: 12000, Name: "Cue1", Color: [4]byte{255, 0x30, 0x5a, 0xff}, ColorCode: 1}},
	}
	outPrep := filepath.Join(dir, "out-prep.db")
	updPrep, err := prep.UpdateAndWrite(ctx, cues, nil, nil, outPrep)
	if err != nil {
		t.Fatalf("UpdateAndWrite: %v", err)
	}
	outFull := filepath.Join(dir, "out-full.db")
	if _, err := UpdateOneLibraryAllKeys(ctx, dbPath, cues, nil, nil, outFull, kc); err != nil {
		t.Fatalf("UpdateOneLibraryAllKeys: %v", err)
	}

	// Verify decrypted content from incremental write matches UpdateOneLibraryAllKeys identically.
	gotLib, err := ReadSQLiteWholeKeys(ctx, outPrep, kc)
	if err != nil {
		t.Fatalf("ReadSQLiteWholeKeys(outPrep): %v", err)
	}
	wantLib, err := ReadSQLiteWholeKeys(ctx, outFull, kc)
	if err != nil {
		t.Fatalf("ReadSQLiteWholeKeys(outFull): %v", err)
	}
	if !reflect.DeepEqual(gotLib, wantLib) {
		t.Fatal("incremental OneLibrary rewrite diverged from full rewrite")
	}
	if updPrep.Decrypt != 0 {
		t.Fatalf("UpdateAndWrite reported Decrypt=%v, want 0", updPrep.Decrypt)
	}

	origPages := pageSHA256List(t, dbPath)
	prepPages := pageSHA256List(t, outPrep)
	if len(origPages) < 8 {
		t.Fatalf("expected multi-page DB >= 8 pages, got %d", len(origPages))
	}
	changed := countChangedCipherPages(origPages, prepPages)
	if changed >= len(prepPages)/2 {
		t.Fatalf("incremental write changed %d/%d pages, want < half", changed, len(prepPages))
	}
}
