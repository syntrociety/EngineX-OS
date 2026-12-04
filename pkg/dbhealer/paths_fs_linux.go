//go:build linux

package dbhealer

import "golang.org/x/sys/unix"

const (
	// Kernel filesystem magics that never support hard links or symbolic links.
	fsMagicMSDOS = 0x4d44
	fsMagicEXFAT = 0x2011bab0
)

// mountSupportsLinksOrSymlinks reports whether the filesystem mounted at mount
// may support hard links or symbolic links. FUSE and unknown filesystems return
// true conservatively.
func mountSupportsLinksOrSymlinks(mount string) bool {
	var st unix.Statfs_t
	if err := unix.Statfs(mount, &st); err != nil {
		return true
	}
	switch uint64(st.Type) & 0xffffffff {
	case fsMagicMSDOS, fsMagicEXFAT:
		return false
	default:
		return true
	}
}
