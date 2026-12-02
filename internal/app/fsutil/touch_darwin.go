package fsutil

import (
	"os"
	"time"

	"github.com/pkg/errors"
	"golang.org/x/sys/unix"
)

// touchFile sets the access and modification times of file to now.
func touchFile(file *os.File) error {
	return errors.Wrapf(unix.Futimes(int(file.Fd()), nil), "failed to set the times of %q", file.Name())
}

// SetFileTimes sets the access and modification times of file through its
// descriptor. A zero time leaves that one as it is: futimes(2) sets both, the
// one left is given what the file has.
func SetFileTimes(file *os.File, atime, mtime time.Time) error {
	if atime.IsZero() || mtime.IsZero() {
		var st unix.Stat_t
		if err := unix.Fstat(int(file.Fd()), &st); err != nil {
			return errors.Wrapf(err, "failed to stat %q", file.Name())
		}

		if atime.IsZero() {
			atime = time.Unix(st.Atim.Unix())
		}

		if mtime.IsZero() {
			mtime = time.Unix(st.Mtim.Unix())
		}
	}

	times := []unix.Timeval{unix.NsecToTimeval(atime.UnixNano()), unix.NsecToTimeval(mtime.UnixNano())}

	return errors.Wrapf(unix.Futimes(int(file.Fd()), times), "failed to set the times of %q", file.Name())
}
