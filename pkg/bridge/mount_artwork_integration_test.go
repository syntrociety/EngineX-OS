//go:build integration && linux

package bridge

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/Cd1s/EngineX-OS/pkg/rbstate"
)

// TestWriteArtworkStick writes the artwork stick's export (six lists, 22 covers per 24 tracks) into ENGINEX_ARTWORK_STICK_OUT, for the deck-speed replica that copies it onto
// a filesystem image and runs the real binary: ENGINEX_ARTWORK_STICK_TRACKS sets the tracks.
func TestWriteArtworkStick(t *testing.T) {
	out := os.Getenv("ENGINEX_ARTWORK_STICK_OUT")
	if out == "" {
		t.Skip("ENGINEX_ARTWORK_STICK_OUT not set")
	}
	n, _ := strconv.Atoi(os.Getenv("ENGINEX_ARTWORK_STICK_TRACKS"))
	if n <= 0 {
		n = 24
	}
	// The layout rekordbox writes (PIONEER/Artwork/00001/a<n>.jpg), under .PIONEER with ENGINEX_ARTWORK_STICK_HIDDEN=1.
	rekordboxArtworkStick(t, out, n, n*22/24, os.Getenv("ENGINEX_ARTWORK_STICK_HIDDEN") == "1")
}

// Run in a private mount namespace under /var/lock/enginex-heavy.lock on an approved ARM build host:
// ENGINEX_ARTWORK_IMAGES=1 go test -tags integration -run '^TestMountArtworkFilesystemImages$' -count=1 -v ./pkg/bridge.
// On each filesystem a stick in rekordbox's own layout (.PIONEER on HFS+, as the deck's) gets every cover
// through the browse table, nothing in Engine Library/Artwork, and an unchanged second insert is a bypass.
// The odd stick's covers (another case, NFD folder names, .PIONEER) open at the table's paths as written.
func TestMountArtworkFilesystemImages(t *testing.T) {
	if os.Getenv("ENGINEX_ARTWORK_IMAGES") != "1" {
		t.Skip("explicit filesystem-image opt-in required")
	}
	if os.Geteuid() != 0 {
		t.Fatal("filesystem images require root")
	}
	for _, tc := range []struct {
		name, fs, tool string
		tracks         int
		odd            bool // the export's paths with another case and NFC where the stick has NFD, under .PIONEER
	}{
		{"hfsplus-24", "hfsplus", "mkfs.hfsplus", 24, false},
		{"hfsplus-2400", "hfsplus", "mkfs.hfsplus", 2400, false},
		{"exfat-24", "exfat", "mkfs.exfat", 24, false},
		{"fat32-24", "vfat", "mkfs.vfat", 24, false},
		{"fat32-2400", "vfat", "mkfs.vfat", 2400, false},
		{"hfsplus-24-odd", "hfsplus", "mkfs.hfsplus", 24, true},
		{"exfat-24-odd", "exfat", "mkfs.exfat", 24, true},
		{"fat32-24-odd", "vfat", "mkfs.vfat", 24, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			defer SetPriorityDirForTest(t.TempDir())()
			t.Setenv(rbstate.StageEnv, filepath.Join(t.TempDir(), "stage"))
			root := t.TempDir()
			img, mount := filepath.Join(root, "stick.img"), filepath.Join(root, "stick")
			f, err := os.Create(img)
			if err != nil {
				t.Fatal(err)
			}
			if err = f.Truncate(128 << 20); err != nil {
				t.Fatal(err)
			}
			if err = f.Close(); err != nil {
				t.Fatal(err)
			}
			args := []string{img}
			if tc.fs == "vfat" {
				args = []string{"-F", "32", img}
			}
			if out, err := exec.Command(tc.tool, args...).CombinedOutput(); err != nil {
				t.Fatalf("format: %v %s", err, out)
			}
			if err = os.Mkdir(mount, 0700); err != nil {
				t.Fatal(err)
			}
			opts := "loop,rw"
			if tc.fs == "hfsplus" {
				opts += ",force"
			}
			if out, err := exec.Command("mount", "-t", tc.fs, "-o", opts, img, mount).CombinedOutput(); err != nil {
				t.Fatalf("mount: %v %s", err, out)
			}
			t.Cleanup(func() {
				if out, err := exec.Command("umount", mount).CombinedOutput(); err != nil {
					t.Errorf("unmount: %v %s", err, out)
				}
			})
			covers := tc.tracks * 22 / 24
			if tc.odd {
				artworkStick(t, mount, tc.tracks)
			} else {
				rekordboxArtworkStick(t, mount, tc.tracks, covers, tc.fs == "hfsplus")
			}
			if out, err := exec.Command("sync", "-f", mount).CombinedOutput(); err != nil {
				t.Fatalf("sync: %v %s", err, out)
			}
			began := time.Now()
			started := 0
			res := mountNow(t, mount, MountOptions{OnDemand: true, Deadline: time.Now().Add(hookLeft), StartBackground: func() error { started++; return nil }})
			elapsed := time.Since(began)
			if n := libraryRows(t, mount); n != tc.tracks {
				t.Fatalf("mount exposes %d tracks, want %d", n, tc.tracks)
			}
			checkCoverTable(t, mount, covers)
			began = time.Now()
			again := mountNow(t, mount, MountOptions{OnDemand: true, Deadline: time.Now().Add(hookLeft), StartBackground: func() error { started++; return nil }})
			t.Logf("ARTWORK_IMAGE fs=%s tracks=%d covers=%d mount=%s background=%v reinsert=%s bypassed=%v jobs=%d", tc.fs, tc.tracks, covers, elapsed, res.Background, time.Since(began), again.Bypassed, started)
			if !again.Bypassed || started != 0 {
				t.Fatalf("covers started a job or the unchanged insert was no bypass: %+v %+v, jobs=%d", res, again, started)
			}
		})
	}
}
