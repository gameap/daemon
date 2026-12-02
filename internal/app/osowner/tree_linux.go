//go:build linux

package osowner

import (
	"bytes"
	"os"

	"github.com/pkg/errors"
	"golang.org/x/sys/unix"
)

const capabilityXattr = "security.capability"

// hasCapabilities reports whether the regular file open at fd carries file
// capabilities, which a process that runs it gains. A file system that keeps
// no extended attributes carries none.
func hasCapabilities(fd int) (bool, error) {
	_, err := unix.Fgetxattr(fd, capabilityXattr, nil)

	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, unix.ENODATA), errors.Is(err, unix.EOPNOTSUPP):
		return false, nil
	default:
		return false, errors.Wrap(err, "failed to read the file capabilities")
	}
}

// nodeProtectsHardLinks reports whether fs.protected_hardlinks is on.
func nodeProtectsHardLinks() bool {
	value, err := os.ReadFile("/proc/sys/fs/protected_hardlinks")

	return err == nil && string(bytes.TrimSpace(value)) == "1"
}

// openLink opens the symlink or socket child of the directory at dirfd itself.
// O_PATH opens any entry without following it or touching what it is.
func openLink(dirfd int, child string, _ uint32) (int, string, error) {
	fd, err := openat(dirfd, child, unix.O_PATH|unix.O_NOFOLLOW)

	return fd, "", err
}

// fchown changes the owner of what fd refers to. An O_PATH descriptor takes
// fchownat with an empty path; a symlink keeps the owner to itself.
func fchown(fd, uid, gid int) error {
	return unix.Fchownat(fd, "", uid, gid, unix.AT_EMPTY_PATH)
}

// modeOf returns the type and mode bits of st, which Linux keeps in 32 bits.
func modeOf(st *unix.Stat_t) uint32 {
	return st.Mode
}
