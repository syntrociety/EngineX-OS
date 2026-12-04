package bridge

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/Cd1s/EngineX-OS/internal/testfixture"
	"github.com/Cd1s/EngineX-OS/pkg/rbstate"
)

// The rekordbox Three Folders start with the row the deck's UI hook shows as Engine's own Stems
// list (rbstate.StemsRowTitle, tools/ui-mod/stems_folder_row.h; maintainer, 2026-11-30).

func withFolderStemsRow(t *testing.T, on bool) {
	t.Helper()
	was := rbstate.FolderStemsRow
	rbstate.FolderStemsRow = on
	t.Cleanup(func() { rbstate.FolderStemsRow = was })
}

func TestStemsRowFirstInEachOfTheThreeFolders(t *testing.T) {
	withFolderStemsRow(t, true)
	pdb, one := twoLibraries()
	v := mustView(t, rbstate.LayoutFolders, pdbLib(pdb), oneLib(one))
	want := []string{
		"merged/",
		"stems/merged",
		"merged/Folder/",
		"merged/Folder/Mix [contents/a.mp3 contents/b.mp3]",
		"merged/Folder/Only [contents/c.mp3]",
		"merged/PDB only [contents/b.mp3]",
		"device/",
		"stems/device",
		"device/Folder/",
		"device/Folder/Mix [contents/a.mp3 contents/b.mp3]",
		"device/PDB only [contents/b.mp3]",
		"onelibrary/",
		"stems/onelibrary",
		"onelibrary/Folder/",
		"onelibrary/Folder/Mix [contents/a.mp3]",
		"onelibrary/Folder/Only [contents/c.mp3]",
	}
	if got := listsOf(v); !reflect.DeepEqual(got, want) {
		t.Fatalf("lists:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	byKey := map[string]ViewList{}
	for _, l := range v.Lists {
		byKey[l.Key] = l
	}
	for _, folder := range []string{viewMerged, viewDevice, viewOneLibrary} {
		row, ok := byKey[stemsRowKey(folder)]
		if !ok || row.Parent != folder || row.After != "" || row.Name != rbstate.StemsRowTitle || row.Folder || len(row.Tracks) != 0 {
			t.Fatalf("%s: Stems row %+v", folder, row)
		}
		// The folder's own first list now comes after it.
		if next := byKey[folder+"\x00Folder"]; next.After != stemsRowKey(folder) {
			t.Fatalf("%s: first list after %q, want the Stems row", folder, next.After)
		}
	}
}

func TestStemsRowOnlyInTheThreeFolders(t *testing.T) {
	withFolderStemsRow(t, true)
	pdb, one := twoLibraries()
	views := map[string]*View{"one library": mustView(t, rbstate.LayoutFolders, oneLib(one))}
	for _, layout := range []string{rbstate.LayoutMerged, rbstate.LayoutDevice, rbstate.LayoutOneLibrary} {
		views[layout] = mustView(t, layout, pdbLib(pdb), oneLib(one))
	}
	for name, v := range views {
		for _, l := range v.Lists {
			if l.Name == rbstate.StemsRowTitle || strings.HasPrefix(l.Key, "stems\x00") {
				t.Fatalf("%s has a Stems row: %+v", name, l)
			}
		}
	}
}

// Where the hook does not run (arm64, AZ04) the folders stay as they were.
func TestNoStemsRowWithoutTheHook(t *testing.T) {
	withFolderStemsRow(t, false)
	pdb, one := twoLibraries()
	for _, l := range mustView(t, rbstate.LayoutFolders, pdbLib(pdb), oneLib(one)).Lists {
		if l.Name == rbstate.StemsRowTitle {
			t.Fatalf("Stems row without the hook: %+v", l)
		}
	}
}

// No rekordbox list is mistaken for the Stems row, nor its key for theirs: a folder called "stems"
// holding a list called "merged", or a list spelled like the row's title without the joiner.
func TestStemsRowKeyAndTitleAreOwn(t *testing.T) {
	withFolderStemsRow(t, true)
	pdb, one := twoLibraries()
	pdb.Playlists = append(pdb.Playlists, pdb.Playlists[0], pdb.Playlists[0])
	pdb.Playlists[3].ID, pdb.Playlists[3].Name = 30, "stems"
	pdb.Playlists[4].ID, pdb.Playlists[4].ParentID, pdb.Playlists[4].Name, pdb.Playlists[4].Folder = 31, 30, "merged", false
	one.Playlists = append(one.Playlists, one.Playlists[1])
	one.Playlists[3].ID, one.Playlists[3].Name = 40, "Stems" // in OneLibrary's Folder
	v := mustView(t, rbstate.LayoutFolders, pdbLib(pdb), oneLib(one))
	seen, rows := map[string]bool{}, 0
	for _, l := range v.Lists {
		if seen[l.Key] {
			t.Fatalf("key %q twice", l.Key)
		}
		seen[l.Key] = true
		if l.Name == rbstate.StemsRowTitle {
			rows++
			if !strings.HasPrefix(l.Key, "stems\x00") {
				t.Fatalf("a rekordbox list became the Stems row: %+v", l)
			}
		}
	}
	if rows != 3 || !seen["onelibrary\x00Folder\x00Stems"] || !seen["device\x00stems\x00merged"] {
		t.Fatalf("%d Stems rows; the lists Stems and stems/merged kept: %v", rows, seen)
	}
}

// The stamp of the three folders changes with the rows, so a library an older bridge built (no
// Stems rows) is built again once; other layouts keep their stamps.
func TestStampOfTheThreeFoldersNamesTheStemsRow(t *testing.T) {
	files := []rbstate.FileSig{{Rel: "PIONEER/rekordbox/export.pdb", Size: 1, MTimeNS: 2}}
	withFolderStemsRow(t, false)
	before := map[string]string{}
	for _, layout := range []string{rbstate.LayoutFolders, rbstate.LayoutMerged, rbstate.LayoutDevice, rbstate.LayoutOneLibrary} {
		before[layout] = rbstate.Stamp(layout, files, "")
	}
	rbstate.FolderStemsRow = true
	for layout, old := range before {
		now := rbstate.Stamp(layout, files, "")
		if (now != old) != (layout == rbstate.LayoutFolders) {
			t.Fatalf("%s: stamp %q, before %q", layout, now, old)
		}
	}
	if rbstate.Stamp(rbstate.LayoutFolders, nil, "") != "" {
		t.Fatal("no inputs: no stamp")
	}
}

// stemsRows checks m.db: n rows titled rbstate.StemsRowTitle, each the first list (no sibling's
// nextListId points at it) of a different top folder, with no entries.
func stemsRows(t *testing.T, mount string, n int) {
	t.Helper()
	rows := query(t, mount, `SELECT p.id, f.title, f.parentListId,
		(SELECT count(*) FROM PlaylistEntity e WHERE e.listId = p.id),
		(SELECT count(*) FROM Playlist s WHERE s.parentListId = p.parentListId AND s.nextListId = p.id)
		FROM Playlist p JOIN Playlist f ON f.id = p.parentListId WHERE p.title = ? ORDER BY f.title`, rbstate.StemsRowTitle)
	if len(rows) != n {
		t.Fatalf("%d Stems rows, want %d: %v", len(rows), n, rows)
	}
	folders := map[string]bool{}
	for _, r := range rows {
		if r[2] != "0" || r[3] != "0" || r[4] != "0" || folders[r[1]] {
			t.Fatalf("Stems row %v: want one per top folder, no entries, first in its folder", r)
		}
		folders[r[1]] = true
	}
	if n > 0 && !reflect.DeepEqual(folders, map[string]bool{"Device Library": true, "Merged Library": true, "OneLibrary": true}) {
		t.Fatalf("folders %v", folders)
	}
	if extra := query(t, mount, `SELECT count(*) FROM Playlist WHERE title = ? AND parentListId = 0`, rbstate.StemsRowTitle); extra[0][0] != "0" {
		t.Fatalf("a Stems row at the root: %v", extra)
	}
}

// twoLibraryStick: the Device Library fixture and a OneLibrary of the same two tracks.
func twoLibraryStick(t *testing.T) (mount, settings string) {
	t.Helper()
	base := t.TempDir()
	t.Setenv(rbstate.StageEnv, filepath.Join(base, "stage"))
	mount = filepath.Join(base, "stick")
	testfixture.LargeExport(t, mount, 2)
	fix3WritePlainOneLibrary(t, mount)
	return mount, filepath.Join(base, "settings")
}

// insert is the stick put in: the mount window, the job's staging, its remount.
func insert(t *testing.T, mount, settings string) {
	t.Helper()
	mountNow(t, mount, MountOptions{Settings: settings})
	stageAll(t, mount)
	mountNow(t, mount, MountOptions{Settings: settings, Publish: true})
}

func setView(t *testing.T, settings, layout string) {
	t.Helper()
	if err := os.WriteFile(settings, []byte("rb_library_view="+layout+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

// On the stick: written with the three folders, gone with them when the view setting changes, back
// when it changes back, and kept across an unchanged re-insert.
func TestStemsRowsFollowTheViewSetting(t *testing.T) {
	withFolderStemsRow(t, true)
	mount, settings := twoLibraryStick(t)
	setView(t, settings, rbstate.LayoutFolders)
	insert(t, mount, settings)
	stemsRows(t, mount, 3)
	if res := mountNow(t, mount, MountOptions{Settings: settings}); res.PlaylistsChanged { // the stick again, nothing changed
		t.Fatalf("an unchanged re-insert rewrote the lists: %+v", res)
	}
	stemsRows(t, mount, 3)
	setView(t, settings, rbstate.LayoutMerged)
	insert(t, mount, settings)
	stemsRows(t, mount, 0)
	setView(t, settings, rbstate.LayoutFolders)
	insert(t, mount, settings)
	stemsRows(t, mount, 3)
}

// A library an older bridge built has no Stems rows; the next insert writes them.
func TestOlderLibraryGetsItsStemsRows(t *testing.T) {
	withFolderStemsRow(t, false)
	mount, settings := twoLibraryStick(t)
	insert(t, mount, settings)
	stemsRows(t, mount, 0)
	lists := query(t, mount, `SELECT count(*) FROM Playlist`)[0][0]
	rbstate.FolderStemsRow = true
	insert(t, mount, settings)
	stemsRows(t, mount, 3)
	if now := query(t, mount, `SELECT count(*) FROM Playlist`)[0][0]; now == lists {
		t.Fatalf("playlists %s before and after", now)
	}
}
