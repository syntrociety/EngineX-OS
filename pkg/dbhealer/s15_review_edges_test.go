package dbhealer

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Cd1s/EngineX-OS/internal/testlibrary"
)

const reviewTrack = "INSERT INTO Track(id,path,filename,isAnalyzed) VALUES(1,'../Music/song.mp3','song.mp3',0)"

func reviewFlags(t *testing.T, db *sql.DB, id int) string {
	t.Helper()
	var flags string
	if err := db.QueryRow("SELECT printf('%d/%d',isPersisted,isExplicitlyExported) FROM Playlist WHERE id=?", id).Scan(&flags); err != nil {
		t.Fatal(err)
	}
	return flags
}

func TestReviewS15StockDemotion(t *testing.T) {
	_, mount, db := testlibrary.Create(t)
	mustExec(t, db, reviewTrack)
	mustExec(t, db, `INSERT INTO Playlist(id,title,parentListId,isPersisted,isExplicitlyExported,nextListId) VALUES
		(1,'Folder',0,1,1,4),(2,'Included',1,1,0,3),(3,'Explicit',1,1,1,0),(4,'Live',0,1,1,0);
		INSERT INTO PlaylistEntity(id,listId,trackId,databaseUuid,nextEntityId)
		SELECT id,id,1,(SELECT uuid FROM Information),0 FROM Playlist WHERE id IN (2,3);
		UPDATE Playlist SET isPersisted=0,isExplicitlyExported=0 WHERE id=1;`)
	state := func() string {
		return fmt.Sprint(reviewFlags(t, db, 1), " ", reviewFlags(t, db, 2), " ", reviewFlags(t, db, 3), " ", reviewFlags(t, db, 4))
	}
	before := state()
	if before != "0/0 0/0 0/1 1/1" {
		t.Fatalf("stock demotion produced %s", before)
	}
	if _, err := HealMountDataOnly(mount, 0); err != nil {
		t.Fatal(err)
	}
	if after := state(); after != before {
		t.Fatalf("stock-demoted tree and live sibling: %s -> %s", before, after)
	}
}

func TestReviewS15NullListID(t *testing.T) {
	_, mount, db := testlibrary.Create(t)
	mustExec(t, db, reviewTrack)
	mustExec(t, db, `UPDATE Information SET id=9;
		INSERT INTO Playlist(id,title,parentListId,isPersisted,isExplicitlyExported,nextListId) VALUES(1,'Live',0,1,1,0);
		INSERT INTO PlaylistEntity(id,listId,trackId,databaseUuid,nextEntityId)
		SELECT 1,NULL,1,uuid,0 FROM Information;`)
	report, healErr := HealMountDataOnly(mount, 0)
	var id int
	if err := db.QueryRow("SELECT id FROM Information").Scan(&id); err != nil {
		t.Fatal(err)
	}
	if healErr != nil || !report.Healthy || id != 1 {
		t.Fatalf("healthy=%v Information.id=%d error=%v", report.Healthy, id, healErr)
	}
}

func TestReviewS15HistoryScope(t *testing.T) {
	path, mount, _ := testlibrary.Create(t)
	history, err := sql.Open("sqlite", filepath.Join(filepath.Dir(path), "hm.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer history.Close()
	ddl, err := os.ReadFile("../../docs/re-report/ENGINE-5.0.4-hm.db-schema.sql")
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, history, strings.ReplaceAll(string(ddl), "CREATE TABLE sqlite_sequence(name,seq);", ""))
	mustExec(t, history, "INSERT INTO Information(uuid,schemaVersionMajor,schemaVersionMinor,schemaVersionPatch) VALUES('hm',3,0,2)")
	mustExec(t, history, reviewTrack)
	mustExec(t, history, `INSERT INTO Playlist(id,title,parentListId,isPersisted,isExplicitlyExported,nextListId) VALUES(1,'History only',0,0,0,0);
		INSERT INTO PlaylistEntity(id,listId,trackId,databaseUuid,nextEntityId) VALUES(1,1,1,'hm',0);`)
	report, err := HealMountDataOnly(mount, 0)
	if err != nil {
		t.Fatal(err)
	}
	if got := reviewFlags(t, history, 1); got != "0/0" {
		t.Fatalf("hm.db flags=%s report=%+v", got, report)
	}
	for _, w := range report.Warnings {
		if strings.Contains(w, "restored persistence flags") {
			t.Fatalf("unexpected history persistence warning: %q", w)
		}
	}
}

func TestReviewS15HistoryScopeFullHeal(t *testing.T) {
	path, mount, _ := testlibrary.Create(t)
	history, err := sql.Open("sqlite", filepath.Join(filepath.Dir(path), "hm.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer history.Close()
	ddl, err := os.ReadFile("../../docs/re-report/ENGINE-5.0.4-hm.db-schema.sql")
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, history, strings.ReplaceAll(string(ddl), "CREATE TABLE sqlite_sequence(name,seq);", ""))
	mustExec(t, history, "INSERT INTO Information(uuid,schemaVersionMajor,schemaVersionMinor,schemaVersionPatch) VALUES('hm',3,0,2)")
	mustExec(t, history, reviewTrack)
	mustExec(t, history, `INSERT INTO Playlist(id,title,parentListId,isPersisted,isExplicitlyExported,nextListId) VALUES(1,'History only',0,0,0,0);
		INSERT INTO PlaylistEntity(id,listId,trackId,databaseUuid,nextEntityId) VALUES(1,1,1,'hm',0);`)
	report, err := HealMount(mount, 0)
	if err != nil {
		t.Fatal(err)
	}
	if got := reviewFlags(t, history, 1); got != "0/0" {
		t.Fatalf("full heal changed hm.db flags=%s report=%+v", got, report)
	}
	for _, w := range report.Warnings {
		if strings.Contains(w, "restored persistence flags") {
			t.Fatalf("unexpected full-heal history persistence warning: %q", w)
		}
	}
}

func TestReviewS15HistoryScopeExplicitRecovery(t *testing.T) {
	path, mount, _ := testlibrary.Create(t)
	history, err := sql.Open("sqlite", filepath.Join(filepath.Dir(path), "hm.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer history.Close()
	ddl, err := os.ReadFile("../../docs/re-report/ENGINE-5.0.4-hm.db-schema.sql")
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, history, strings.ReplaceAll(string(ddl), "CREATE TABLE sqlite_sequence(name,seq);", ""))
	mustExec(t, history, "INSERT INTO Information(uuid,schemaVersionMajor,schemaVersionMinor,schemaVersionPatch) VALUES('hm',3,0,2)")
	mustExec(t, history, reviewTrack)
	mustExec(t, history, `INSERT INTO Playlist(id,title,parentListId,isPersisted,isExplicitlyExported,nextListId) VALUES(1,'History only',0,0,0,0);
		INSERT INTO PlaylistEntity(id,listId,trackId,databaseUuid,nextEntityId) VALUES(1,1,1,'hm',0);`)
	report, err := HealMountWithOptions(context.Background(), mount, MountOptions{
		DataOnly:                 true,
		RecoverStrippedPlaylists: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := reviewFlags(t, history, 1); got != "0/0" {
		t.Fatalf("explicit recovery changed hm.db flags=%s report=%+v", got, report)
	}
	for _, w := range report.Warnings {
		if strings.Contains(w, "restored persistence flags") {
			t.Fatalf("unexpected explicit-recovery history persistence warning: %q", w)
		}
	}
}
