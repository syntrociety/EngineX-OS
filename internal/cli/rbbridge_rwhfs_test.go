package cli

import (
	"os"
	"strings"
	"testing"
)

// rwHFS: the kernel driver's read-write HFS+ mounts, which the hook never detaches lazily.
func TestRWHFSIsTheKernelDriversReadWriteMount(t *testing.T) {
	f := newFakeStick(t)
	info, err := os.ReadFile(mountinfoPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		fs   string
		rwHF bool
	}{
		{"hfsplusx /dev/sdz1 rw,force", true},
		{"hfsplus /dev/sdz1 rw", true},
		{"vfat /dev/sdz1 rw,utf8", false},
		{"exfat /dev/sdz1 rw", false},
	} {
		line := strings.Replace(string(info), "vfat /dev/sdz1 rw,utf8", c.fs, 1)
		if err := os.WriteFile(mountinfoPath, []byte(line), 0o644); err != nil {
			t.Fatal(err)
		}
		if got := rwHFS(f.mount); got != c.rwHF {
			t.Fatalf("%s: rwHFS %v, want %v", c.fs, got, c.rwHF)
		}
	}
	ro := strings.Replace(string(info), " rw,relatime shared:1 - vfat /dev/sdz1 rw,utf8", " ro,relatime shared:1 - hfsplus /dev/sdz1 ro", 1)
	if err := os.WriteFile(mountinfoPath, []byte(ro), 0o644); err != nil {
		t.Fatal(err)
	}
	if rwHFS(f.mount) {
		t.Fatal("a read-only HFS+ volume counted as read-write")
	}
	// Round 3 (review Finding 6): the driver turned the volume read-only (superblock "ro") while the
	// mount still says "rw".
	forced := strings.Replace(string(info), "vfat /dev/sdz1 rw,utf8", "hfsplus /dev/sdz1 ro", 1)
	if err := os.WriteFile(mountinfoPath, []byte(forced), 0o644); err != nil {
		t.Fatal(err)
	}
	if rwHFS(f.mount) {
		t.Fatal("an HFS+ volume read-only on its superblock counted as read-write")
	}
}
