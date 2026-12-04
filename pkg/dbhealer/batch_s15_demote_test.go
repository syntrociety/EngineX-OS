package dbhealer

import (
	"testing"

	"github.com/Cd1s/EngineX-OS/internal/testlibrary"
)

func TestBatchS15OnlyPlaylistExplicitlyDemoted(t *testing.T) {
	_, mount, db := testlibrary.Create(t)
	mustExec(t, db, "INSERT INTO Track(id,path,filename,isAnalyzed) VALUES(1,'../Music/song.mp3','song.mp3',0)")
	mustExec(t, db, "INSERT INTO Playlist(id,title,parentListId,isPersisted,isExplicitlyExported,nextListId) VALUES(1,'Set',0,1,1,0)")
	mustExec(t, db, "INSERT INTO PlaylistEntity(id,listId,trackId,databaseUuid,nextEntityId) SELECT 1,1,1,uuid,0 FROM Information")
	mustExec(t, db, "UPDATE Playlist SET isPersisted=0,isExplicitlyExported=0 WHERE id=1")
	var before, after string
	const flags = "SELECT printf('%d/%d',isPersisted,isExplicitlyExported) FROM Playlist WHERE id=1"
	if err := db.QueryRow(flags).Scan(&before); err != nil {
		t.Fatal(err)
	}
	if _, err := HealMountDataOnly(mount, 0); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(flags).Scan(&after); err != nil {
		t.Fatal(err)
	}
	if before != "0/0" || after != before {
		t.Fatalf("intentional last-playlist demotion: %s -> %s", before, after)
	}
}
