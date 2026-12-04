package analyzer

import (
	"testing"

	"github.com/Cd1s/EngineX-OS/internal/testlibrary"
)

// Engine 5.4.0 libraries are schema 3.0.3; unknown versions stay refused.
func TestLibraryOpensSchema303AndRefusesUnknown(t *testing.T) {
	p, _, db := testlibrary.Create(t)
	testlibrary.Schema303(t, db)
	l, err := OpenLibrary(p)
	if err != nil {
		t.Fatalf("3.0.3 refused: %v", err)
	}
	l.Close()
	for _, v := range [][3]int{{3, 0, 1}, {3, 0, 4}, {3, 1, 0}, {4, 0, 0}} {
		if _, err = db.Exec(`UPDATE Information SET schemaVersionMajor=?,schemaVersionMinor=?,schemaVersionPatch=?`, v[0], v[1], v[2]); err != nil {
			t.Fatal(err)
		}
		if l, err = OpenLibrary(p); err == nil {
			l.Close()
			t.Fatalf("schema %v accepted", v)
		}
	}
}
