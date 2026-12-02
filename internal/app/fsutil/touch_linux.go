package fsutil

import (
	"os"
	"time"
	"unsafe"

	"github.com/pkg/errors"
	"golang.org/x/sys/unix"
)

// touchFile sets the access and modification times of file to now. utimensat
// given no path changes the file the descriptor is open at, and given no times
// sets both to now: futimens(3) is made of it.
func touchFile(file *os.File) error {
	_, _, errno := unix.Syscall6(unix.SYS_UTIMENSAT, file.Fd(), 0, 0, 0, 0, 0)
	if errno != 0 {
		return errors.Wrapf(errno, "failed to set the times of %q", file.Name())
	}

	return nil
}

// SetFileTimes sets the access and modification times of file through its
// descriptor, see touchFile. A zero time leaves that one as it is.
func SetFileTimes(file *os.File, atime, mtime time.Time) error {
	times := [2]unix.Timespec{timespec(atime), timespec(mtime)}

	_, _, errno := unix.Syscall6(
		unix.SYS_UTIMENSAT, file.Fd(), 0, uintptr(unsafe.Pointer(&times)), 0, 0, 0, //nolint:gosec // futimens(3)
	)
	if errno != 0 {
		return errors.Wrapf(errno, "failed to set the times of %q", file.Name())
	}

	return nil
}

func timespec(t time.Time) unix.Timespec {
	if t.IsZero() {
		return unix.Timespec{Sec: unix.UTIME_OMIT, Nsec: unix.UTIME_OMIT}
	}

	return unix.NsecToTimespec(t.UnixNano())
}
