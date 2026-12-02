package fsutil

import (
	"os"
	"path/filepath"

	"github.com/pkg/errors"
)

// ErrSymlinkInPath is returned by OpenFileNoSymlinks and OpenRootNoSymlinks for
// a path that leads through a symlink.
var ErrSymlinkInPath = errors.New("symlinks are not followed on the way to it")

// OpenFileNoSymlinks opens the regular file name for reading. No symlink is
// followed on the way to it, in any component of the path.
//
// A local repository is a path the operator configures, and the daemon reads it
// with its own privileges. Whoever can write to a directory on the way can put
// a symlink there, and the daemon would read, and hand to a game server, any
// file of the node the link names. Something else than a regular file is
// refused as well: a FIFO would hold the installation up, a device would be
// read from.
func OpenFileNoSymlinks(name string) (*os.File, error) {
	return openNoSymlinks(filepath.Clean(name), false)
}

// OpenInRootNoSymlinks opens the regular file name inside root for reading,
// with no symlink followed in any component below the root, see
// OpenFileNoSymlinks. os.Root follows a link as long as it stays inside the
// root, which leads a tenant's link to any file of the game server, also one
// the request has no business with.
func OpenInRootNoSymlinks(root *os.Root, name string) (*os.File, error) {
	rel, err := RootRel(name)
	if err != nil {
		return nil, err
	}

	return openInRootNoSymlinks(root, rel)
}

// OpenRootNoSymlinks opens the directory name as a root, with no symlink
// followed on the way to it, see OpenFileNoSymlinks.
//
// os.OpenRoot follows the links of the path it is given, so the directory is
// opened without them first, and the root has to stand in that very directory.
// One put on the way in between is refused, and so is a FIFO, without being
// waited on, see openRootAt.
func OpenRootNoSymlinks(name string) (*os.Root, error) {
	name = filepath.Clean(name)

	dir, err := openNoSymlinks(name, true)
	if err != nil {
		return nil, err
	}
	// Holding it open keeps its identity from being given to another one.
	defer dir.Close()

	want, err := dir.Stat()
	if err != nil {
		return nil, errors.Wrapf(err, "failed to stat directory %q", name)
	}

	root, err := openRootAt(name)
	if err != nil {
		return nil, errors.Wrapf(err, "failed to open directory %q", name)
	}

	got, err := root.Stat(".")
	if err != nil {
		_ = root.Close()

		return nil, errors.Wrapf(err, "failed to stat directory %q", name)
	}

	if !os.SameFile(want, got) {
		_ = root.Close()

		return nil, errors.Errorf("directory %q was replaced while it was being opened", name)
	}

	return root, nil
}
