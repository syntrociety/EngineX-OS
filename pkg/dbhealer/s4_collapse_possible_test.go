package dbhealer

import (
	"context"
	"testing"

	"github.com/Cd1s/EngineX-OS/internal/testlibrary"
)

// #336 S4: a snapshot too small to collapse needs no look at the rows at all, so a library
// without playlists whose snapshot had none either is not judged as a changed one on every
// insert.
func TestS4CollapsePossible(t *testing.T) {
	big := dbSnapshotMeta{UUID: "u", Tracks: 30, Playlists: 4, PlaylistEntities: 30}
	for _, tc := range []struct {
		name string
		prev dbSnapshotMeta
		uuid string
		want bool
	}{
		{"a populated snapshot", big, "u", true},
		{"another library", big, "v", false},
		{"a snapshot without playlists", dbSnapshotMeta{UUID: "u", Tracks: 30}, "u", false},
		{"a small snapshot", dbSnapshotMeta{UUID: "u", Tracks: 10, Playlists: 4, PlaylistEntities: 30}, "u", false},
	} {
		if got := collapsePossible(tc.prev, tc.uuid); got != tc.want {
			t.Errorf("%s: collapsePossible=%v, want %v", tc.name, got, tc.want)
		}
	}
}

// The row lookup that rules a collapse out answers for the rows that are there, whichever
// of the two tables has them.
func TestS4LibraryHasPlaylists(t *testing.T) {
	_, _, db := testlibrary.Create(t)
	ctx := context.Background()
	if has, err := libraryHasPlaylists(ctx, db); err != nil || has {
		t.Fatalf("empty library: has=%v err=%v", has, err)
	}
	if _, err := db.Exec("INSERT INTO Playlist(title,parentListId,isPersisted,nextListId,lastEditTime,isExplicitlyExported) VALUES('Set',0,1,0,1700000000,1)"); err != nil {
		t.Fatal(err)
	}
	if has, err := libraryHasPlaylists(ctx, db); err != nil || !has {
		t.Fatalf("one playlist: has=%v err=%v", has, err)
	}
}
