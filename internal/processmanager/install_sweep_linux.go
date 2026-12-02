//go:build linux

package processmanager

import (
	"bytes"
	"os"
	"strconv"

	"github.com/pkg/errors"
	"golang.org/x/sys/unix"
)

// protectedHardLinksSysctl tells whether the kernel keeps a user from giving
// a file of someone else a name, see nodeProtectsHardLinks.
const protectedHardLinksSysctl = "/proc/sys/fs/protected_hardlinks"

// nodeProtectsHardLinks reports whether fs.protected_hardlinks is 1: a user
// can then give a name only to a file it owns or may read and write, and to no
// set-user-ID one. A value that cannot be read protects nothing.
func nodeProtectsHardLinks() bool {
	value, err := os.ReadFile(protectedHardLinksSysctl)

	return err == nil && string(bytes.TrimSpace(value)) == "1"
}

// capabilitiesSupported is set where a file can carry capabilities that a
// process executing it gains.
const capabilitiesSupported = true

// containerRootIsNodeRoot is set where containers run on the kernel of the
// node: unless the engine maps it to another user, root of a container is
// root of the node, and only a daemon that runs as root can sweep what it
// leaves.
const containerRootIsNodeRoot = true

const capabilityXattr = "security.capability"

// holdEntry opens name, an entry of dirfd, as a path descriptor. Whatever the
// entry is, opening it this way runs nothing, the driver of a device node
// included, and a symlink is held itself rather than followed.
func holdEntry(dirfd int, name string) (int, error) {
	return unix.Openat(dirfd, name, unix.O_PATH|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
}

// heldPath names the entry fd holds: the link in /proc leads to that very
// entry, whatever the tree calls it by now.
func heldPath(fd int) string {
	return "/proc/self/fd/" + strconv.Itoa(fd)
}

// chmodHeld goes through /proc, as fchmod refuses a path descriptor. It is
// never called for a symlink.
func chmodHeld(fd int, mode uint32) error {
	return unix.Fchmodat(unix.AT_FDCWD, heldPath(fd), mode, 0)
}

func chownHeld(fd, uid, gid int) error {
	return unix.Fchownat(fd, "", uid, gid, unix.AT_EMPTY_PATH)
}

// hasCapabilities reports whether the regular file fd holds carries file
// capabilities. Executing such a file grants them like a set-user-ID bit
// grants its owner, and a root installation container may set them.
func hasCapabilities(fd int) (bool, error) {
	_, err := unix.Getxattr(heldPath(fd), capabilityXattr, nil)

	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, unix.ENODATA), errors.Is(err, unix.EOPNOTSUPP):
		return false, nil
	default:
		return false, errors.Wrap(err, "failed to read the file capabilities")
	}
}

func dropCapabilities(fd int) error {
	if err := unix.Removexattr(heldPath(fd), capabilityXattr); err != nil && !errors.Is(err, unix.ENODATA) {
		return errors.Wrap(err, "failed to remove the file capabilities")
	}

	return nil
}
