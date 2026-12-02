//go:build windows

package processmanager

import (
	"os"

	"github.com/pkg/errors"
)

// fileOwnersKnown is unset on Windows: access to a file is granted by its ACL,
// not by a uid that owns it.
const fileOwnersKnown = false

var errMountDirUnsupported = errors.New("the owners of directories are not known on Windows")

// mountDir is never opened on Windows, see fileOwnersKnown.
type mountDir struct{}

// mountEntryID tells nothing on Windows: no entry is held, see mountDir.
type mountEntryID struct{}

func mountEntryOf(info os.FileInfo) mountEntry {
	return mountEntry{uid: -1, mode: info.Mode()}
}

// fileOwnerOf is never called on Windows: a daemon there is not root, and
// locks no server directory.
func fileOwnerOf(os.FileInfo) (fileOwner, error) {
	return fileOwner{}, errMountDirUnsupported
}

func openMountDir(string) (*mountDir, mountEntry, error) {
	return nil, mountEntry{}, errMountDirUnsupported
}

func (*mountDir) lookup(string) (mountEntry, error) {
	return mountEntry{}, errMountDirUnsupported
}

func (*mountDir) enter(string) (*mountDir, mountEntry, error) {
	return nil, mountEntry{}, errMountDirUnsupported
}

func (*mountDir) close() {}
