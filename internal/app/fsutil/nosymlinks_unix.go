//go:build linux || darwin

package fsutil

import (
	"os"
	"strings"

	"github.com/pkg/errors"
	"golang.org/x/sys/unix"
)

func openInRootNoSymlinks(root *os.Root, rel string) (*os.File, error) {
	dir, err := root.Open(".")
	if err != nil {
		return nil, errors.Wrap(err, "failed to open the root")
	}
	defer dir.Close()

	return openAtNoSymlinks(int(dir.Fd()), rel, false)
}

// walkNoSymlinks opens name relative to dirfd one component at a time, each one
// from the directory before it and none of them through a symlink. dir says
// whether name has to be a directory or a regular file. dirfd stays open.
//
// The directories on the way are opened for search only, as resolving the path
// at once would pass them: one the daemon may pass but not list, such as a
// home directory with 0711, is no obstacle.
func walkNoSymlinks(dirfd int, name string, dir bool) (*os.File, error) {
	fd, owned, rest := dirfd, false, name

	if strings.HasPrefix(name, "/") {
		root, err := openat(unix.AT_FDCWD, "/", searchOnly|unix.O_DIRECTORY)
		if err != nil {
			return nil, errors.Wrapf(err, "failed to open / on the way to %q", name)
		}

		fd, owned, rest = root, true, strings.TrimLeft(name, "/")
	}

	components := []string{"."}
	if rest != "" {
		components = strings.Split(rest, "/")
	}

	for i, component := range components {
		flags := searchOnly | unix.O_NOFOLLOW | unix.O_DIRECTORY

		switch {
		case i < len(components)-1:
		case dir:
			flags = unix.O_RDONLY | unix.O_NOFOLLOW | unix.O_DIRECTORY
		default:
			flags = unix.O_RDONLY | unix.O_NOFOLLOW | unix.O_NONBLOCK | unix.O_NOCTTY
		}

		next, err := openat(fd, component, flags)
		if err != nil {
			err = refusal(fd, component, err, name)
		}

		if owned {
			_ = unix.Close(fd)
		}

		if err != nil {
			return nil, err
		}

		fd, owned = next, true
	}

	return adopt(fd, name, dir)
}

// refusal tells why component, an entry of the directory at fd, could not be
// opened on the way to name. A link refused with O_NOFOLLOW comes back as ELOOP
// in the last component and as ENOTDIR in any other, the same as a file there.
func refusal(fd int, component string, err error, name string) error {
	var st unix.Stat_t
	if unix.Fstatat(fd, component, &st, unix.AT_SYMLINK_NOFOLLOW) == nil && st.Mode&unix.S_IFMT == unix.S_IFLNK {
		return errors.WithMessagef(ErrSymlinkInPath, "%q is a symlink on the way to %q", component, name)
	}

	return errors.Wrapf(err, "failed to open %q on the way to %q", component, name)
}

// adopt hands fd, opened at name, over to an *os.File once it is found to be
// what was asked for.
func adopt(fd int, name string, dir bool) (*os.File, error) {
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		_ = unix.Close(fd)

		return nil, errors.Wrapf(err, "failed to stat %q", name)
	}

	switch typ := st.Mode & unix.S_IFMT; {
	case dir && typ != unix.S_IFDIR:
		_ = unix.Close(fd)

		return nil, errors.Errorf("%q is not a directory", name)
	case !dir && typ != unix.S_IFREG:
		_ = unix.Close(fd)

		return nil, errors.Errorf("%q is not a regular file", name)
	}

	// O_NONBLOCK only kept a FIFO from holding the open up.
	if !dir {
		if err := unix.SetNonblock(fd, false); err != nil {
			_ = unix.Close(fd)

			return nil, errors.Wrapf(err, "failed to make %q blocking", name)
		}
	}

	return os.NewFile(uintptr(fd), name), nil
}

// openat opens name relative to dirfd, close-on-exec. An open interrupted by a
// signal is tried again, as the os package does.
func openat(dirfd int, name string, flags int) (int, error) {
	for {
		fd, err := unix.Openat(dirfd, name, flags|unix.O_CLOEXEC, 0)
		if !errors.Is(err, unix.EINTR) {
			return fd, err
		}
	}
}
