//go:build darwin

package fsutil

import (
	"os"

	"golang.org/x/sys/unix"
)

// searchOnly opens a directory on the way to a path to look up the next
// component in, which needs no read permission on it.
const searchOnly = unix.O_SEARCH

// The path is walked one component at a time. O_NOFOLLOW_ANY would refuse a
// symlink in any component in one call, as openat2 does on Linux, but a refusal
// would be walked again to name the link: the walk costs a few calls more only.

func openNoSymlinks(name string, dir bool) (*os.File, error) {
	return walkNoSymlinks(unix.AT_FDCWD, name, dir)
}

func openAtNoSymlinks(dirfd int, rel string, dir bool) (*os.File, error) {
	return walkNoSymlinks(dirfd, rel, dir)
}
