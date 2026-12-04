package dbhealer

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// CopyReport is what CheckCopy found in a copied library.
type CopyReport struct {
	Dir     string `json:"dir"`
	Tracks  int    `json:"tracks"`
	Missing int    `json:"missing"`
}

// CheckCopy checks a library the mount hook copied to dir, a folder in a drive's root. This is the
// carry-over of the library Engine kept in /data for an HFS+ stick while it was read-only: if this
// passes, dir is renamed "Engine Library" (the drive has none), or its Database2 replaces the one in
// the drive's own Engine Library (the deck's copy of that library). m.db must pass integrity_check.
// Every local track's path must name a place on this drive, resolved as Engine will resolve it once
// the copy is in place: relative to the folder its Database2 is in then. That is the drive's own
// Engine Library when it has one, where Engine DJ Desktop keeps the audio ("Music/Artist/a.mp3"),
// and else dir itself ("../Music/a.mp3", see relocate.go). A library with local tracks of which none
// is found here is refused too: its paths were not made for this drive. A missing file alone is no
// reason to refuse, because it was just as missing in the read-only view.
func CheckCopy(dir string) (CopyReport, error) {
	r := CopyReport{Dir: dir}
	db, err := Open(filepath.Join(dir, "Database2", "m.db"), false) // writable: a WAL copied along is replayed into the copy
	if err != nil {
		return r, err
	}
	defer db.Close()
	var check string
	if err = db.QueryRow("PRAGMA integrity_check").Scan(&check); err != nil {
		return r, err
	}
	if check != "ok" {
		return r, fmt.Errorf("database integrity: %s", check)
	}
	rows, err := db.Query(`SELECT COALESCE(path,'') FROM Track WHERE COALESCE(streamingSource,'')='' AND COALESCE(path,'')<>''`)
	if err != nil {
		return r, err
	}
	defer rows.Close()
	root := filepath.Dir(dir)
	base := dir
	if st, e := os.Lstat(filepath.Join(root, "Engine Library")); e == nil && st.IsDir() {
		base = filepath.Join(root, "Engine Library")
	}
	for rows.Next() {
		var p string
		if err = rows.Scan(&p); err != nil {
			return r, err
		}
		file := filepath.Join(base, filepath.FromSlash(p))
		rel, e := filepath.Rel(root, file)
		if filepath.IsAbs(p) || e != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return r, fmt.Errorf("track path %q is not on this drive", p)
		}
		r.Tracks++
		if _, e := os.Stat(file); e != nil {
			r.Missing++
		}
	}
	if err = rows.Err(); err != nil {
		return r, err
	}
	if r.Tracks > 0 && r.Missing == r.Tracks {
		return r, fmt.Errorf("none of the %d tracks is on this drive", r.Tracks)
	}
	return r, nil
}
