//go:build linux

package fsutil

import (
	"os"

	"github.com/pkg/errors"
	"golang.org/x/sys/unix"
)

// fsImmutableFl is FS_IMMUTABLE_FL of linux/fs.h, which golang.org/x/sys/unix
// does not export.
const fsImmutableFl = 0x00000010

// setImmutable makes the file name immutable, or mutable again: while it is,
// nobody may unlink or rename it, root among them. On Linux, that takes
// CAP_LINUX_IMMUTABLE and a file system that keeps the flag.
func setImmutable(name string, immutable bool) error {
	file, err := os.Open(name)
	if err != nil {
		return errors.Wrap(err, "failed to open the file")
	}
	defer file.Close()

	flags, err := unix.IoctlGetUint32(int(file.Fd()), unix.FS_IOC_GETFLAGS)
	if err != nil {
		return errors.Wrap(err, "failed to get the flags of the file")
	}

	if immutable {
		flags |= fsImmutableFl
	} else {
		flags &^= fsImmutableFl
	}

	if err := unix.IoctlSetPointerInt(int(file.Fd()), unix.FS_IOC_SETFLAGS, int(flags)); err != nil {
		return errors.Wrap(err, "failed to set the flags of the file")
	}

	return nil
}
