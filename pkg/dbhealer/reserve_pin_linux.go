//go:build linux

package dbhealer

import (
	"os"
	"sync"

	"golang.org/x/sys/unix"
)

var (
	ofdProbeOnce      sync.Once
	ofdProbeSupported bool
)

// ofdLockingSupportedByKernel probes F_OFD_GETLK once to confirm the running
// Linux kernel supports Open File Description locks (Linux >= 3.15) so closing
// an unrelated read descriptor cannot strip a same-process SQLite lock.
func ofdLockingSupportedByKernel() bool {
	ofdProbeOnce.Do(func() {
		f, err := os.Open("/dev/null")
		if err != nil {
			return
		}
		defer f.Close()
		lk := unix.Flock_t{
			Type:   unix.F_RDLCK,
			Whence: 0,
			Start:  0,
			Len:    1,
		}
		ofdProbeSupported = unix.FcntlFlock(f.Fd(), unix.F_OFD_GETLK, &lk) == nil
	})
	return ofdProbeSupported
}

// openInodePin opens path with O_PATH|O_CLOEXEC so the caller keeps a stable
// reference to the exact kernel inode for child /proc/self/fd reads and copies
// without ever closing a normal file descriptor in the parent process (which
// would strip same-process POSIX fcntl locks).
func openInodePin(path string) (*os.File, error) {
	fd, err := unix.Open(path, unix.O_PATH|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	return os.NewFile(uintptr(fd), path), nil
}

// checkReadablePath verifies read permission for path without opening a parent
// file descriptor that could drop POSIX fcntl locks on close.
func checkReadablePath(path string) error {
	if err := unix.Access(path, unix.R_OK); err != nil {
		return &os.PathError{Op: "open", Path: path, Err: err}
	}
	return nil
}
