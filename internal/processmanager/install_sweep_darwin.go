//go:build darwin

package processmanager

import "golang.org/x/sys/unix"

// capabilitiesSupported is unset on macOS: files carry no capabilities there.
const capabilitiesSupported = false

// containerRootIsNodeRoot is unset on macOS: containers run in a virtual
// machine, and what root of a container writes to a directory of the node
// belongs to the user the virtual machine runs as.
const containerRootIsNodeRoot = false

// nodeProtectsHardLinks reports nothing protected on macOS: any user may give
// a file of someone else a name in a directory it may write.
func nodeProtectsHardLinks() bool {
	return false
}

// holdEntry opens name, an entry of dirfd, for reading. O_SYMLINK holds a
// symlink itself rather than what it leads to. Unlike a Linux path
// descriptor, an open reaches the entry, so the sweep removes a device node
// by name instead of holding it, and a socket cannot be held at all.
func holdEntry(dirfd int, name string) (int, error) {
	return unix.Openat(dirfd, name, unix.O_RDONLY|unix.O_SYMLINK|unix.O_NONBLOCK|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
}

func chmodHeld(fd int, mode uint32) error {
	return unix.Fchmod(fd, mode)
}

func chownHeld(fd, uid, gid int) error {
	return unix.Fchown(fd, uid, gid)
}

func hasCapabilities(int) (bool, error) {
	return false, nil
}

func dropCapabilities(int) error {
	return nil
}
