//go:build linux

package fsutil

import (
	"os"

	"github.com/pkg/errors"
	"golang.org/x/sys/unix"
)

// searchOnly opens a directory on the way to a path to look up the next
// component in, which needs no read permission on it.
const searchOnly = unix.O_PATH

func openNoSymlinks(name string, dir bool) (*os.File, error) {
	return openat2NoSymlinks(unix.AT_FDCWD, name, dir, 0)
}

func openAtNoSymlinks(dirfd int, rel string, dir bool) (*os.File, error) {
	return openat2NoSymlinks(dirfd, rel, dir, unix.RESOLVE_BENEATH)
}

// openat2NoSymlinks opens name with RESOLVE_NO_SYMLINKS, which has the kernel
// refuse a symlink in any component in one call. A kernel older than 5.6, or a
// seccomp filter, refuses openat2 itself, and the path is walked instead. So is
// one with a symlink in it, to tell which component that is: ELOOP, or ENOTDIR
// for a link in place of a directory opened with O_DIRECTORY.
func openat2NoSymlinks(dirfd int, name string, dir bool, resolve uint64) (*os.File, error) {
	flags := unix.O_RDONLY | unix.O_CLOEXEC | unix.O_NOFOLLOW | unix.O_DIRECTORY
	if !dir {
		flags = unix.O_RDONLY | unix.O_CLOEXEC | unix.O_NOFOLLOW | unix.O_NONBLOCK | unix.O_NOCTTY
	}

	how := unix.OpenHow{Flags: uint64(flags), Resolve: resolve | unix.RESOLVE_NO_SYMLINKS}

	for {
		fd, err := unix.Openat2(dirfd, name, &how)

		switch {
		case err == nil:
			return adopt(fd, name, dir)
		case errors.Is(err, unix.EINTR):
			continue
		case errors.Is(err, unix.ENOSYS), errors.Is(err, unix.EPERM),
			errors.Is(err, unix.ELOOP), errors.Is(err, unix.ENOTDIR):
			return walkNoSymlinks(dirfd, name, dir)
		default:
			return nil, errors.Wrapf(err, "failed to open %q", name)
		}
	}
}
