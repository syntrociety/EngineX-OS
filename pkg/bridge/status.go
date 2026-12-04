package bridge

import (
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
)

func roURI(p string) string { return (&url.URL{Scheme: "file", Path: p, RawQuery: "mode=ro"}).String() }

// openRO opens an SQLite file read-only.
func openRO(p string, busyMS int) (*sql.DB, error) {
	return sql.Open("sqlite", roURI(p)+fmt.Sprintf("&_pragma=busy_timeout(%d)&_pragma=query_only(1)", busyMS))
}

// LibraryHasFile reports whether the stick's library has a track whose file is called name: a
// remount waits while a deck holds Engine's copy of one (#301). By name only, since a remount too
// many only waits; true when it cannot tell.
func LibraryHasFile(mount, name string) bool {
	p := filepath.Join(mount, databaseSubdir, "m.db")
	if _, err := os.Stat(p); errors.Is(err, os.ErrNotExist) {
		return false
	}
	db, err := openRO(p, 1500)
	if err != nil {
		return true
	}
	defer db.Close()
	var has bool
	err = db.QueryRow(`SELECT EXISTS(SELECT 1 FROM Track WHERE filename=?)`, name).Scan(&has)
	return err != nil || has
}
