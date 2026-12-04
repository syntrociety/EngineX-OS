package leave

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestDeckLockFallsBackToRunDirOnNoSpaceOrReadOnly(t *testing.T) {
	for _, simErr := range []error{syscall.ENOSPC, syscall.EDQUOT, syscall.EROFS} {
		t.Run(simErr.Error(), func(t *testing.T) {
			root := t.TempDir()
			if err := os.MkdirAll(filepath.Join(root, "data"), 0o755); err != nil {
				t.Fatal(err)
			}
			origOpen := openFile
			t.Cleanup(func() { openFile = origOpen })
			openFile = func(name string, flag int, perm os.FileMode) (*os.File, error) {
				if name == filepath.Join(root, "data", journalName+".lock") {
					return nil, &os.PathError{Op: "open", Path: name, Err: simErr}
				}
				return origOpen(name, flag, perm)
			}
			d := Deck{Root: root}
			unlock, err := d.lock(true)
			if err != nil {
				t.Fatalf("d.lock fallback failed on %v: %v", simErr, err)
			}
			defer unlock()
			if _, err := os.Stat(filepath.Join(root, "run", "enginex-leave.lock")); err != nil {
				t.Fatalf("expected run lock file to exist: %v", err)
			}
		})
	}

	root := t.TempDir()
	origOpen := openFile
	t.Cleanup(func() { openFile = origOpen })
	openFile = func(name string, flag int, perm os.FileMode) (*os.File, error) {
		return nil, &os.PathError{Op: "open", Path: name, Err: syscall.EACCES}
	}
	if _, err := (Deck{Root: root}).lock(true); !errors.Is(err, syscall.EACCES) {
		t.Fatalf("expected EACCES not to fall back, got %v", err)
	}
}
