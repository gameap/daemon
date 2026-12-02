//go:build darwin

package osowner

import (
	"golang.org/x/sys/unix"
)

const reasonSocket = "it is a socket, which macOS does not open"

// nodeProtectsHardLinks reports false: macOS lets anyone give a file of anyone
// a name.
func nodeProtectsHardLinks() bool {
	return false
}

// hasCapabilities reports false: a file grants no capabilities on macOS.
func hasCapabilities(int) (bool, error) {
	return false, nil
}

// openLink opens the symlink or socket child of the directory at dirfd itself.
// O_SYMLINK opens a link instead of what it leads to. A socket cannot be
// opened at all, and is left alone rather than changed by its name.
func openLink(dirfd int, child string, typ uint32) (int, string, error) {
	if typ == unix.S_IFSOCK {
		return -1, reasonSocket, nil
	}

	fd, err := openat(dirfd, child, unix.O_RDONLY|unix.O_SYMLINK|unix.O_NONBLOCK|unix.O_NOCTTY)

	return fd, "", err
}

func fchown(fd, uid, gid int) error {
	return unix.Fchown(fd, uid, gid)
}

// modeOf returns the type and mode bits of st, which macOS keeps in 16 bits.
func modeOf(st *unix.Stat_t) uint32 {
	return uint32(st.Mode)
}
