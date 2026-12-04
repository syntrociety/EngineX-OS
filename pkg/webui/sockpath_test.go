package webui

import (
	"os"
	"path/filepath"
	"testing"
)

// shortSockPath is a path for a Unix socket that fits a sockaddr_un (108 bytes on Linux, 104 on
// macOS) however long TMPDIR is. t.TempDir() puts the test's name and a counter under TMPDIR, and
// a test run from a deep build directory binds nothing there ("invalid argument").
func shortSockPath(t *testing.T, name string) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "enx")
	if err != nil {
		return filepath.Join(t.TempDir(), name)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return filepath.Join(dir, name)
}
