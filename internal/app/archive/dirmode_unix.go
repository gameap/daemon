//go:build linux || darwin

package archive

import (
	"os"
	"syscall"

	"github.com/gameap/daemon/internal/app/fsutil"
	"github.com/pkg/errors"
)

// chmodDir gives the directory name of root the mode perm through a descriptor
// of its own, see withDir.
func chmodDir(root *os.Root, name string, perm os.FileMode) error {
	return withDir(root, name, func(dir *os.File) error {
		return dir.Chmod(perm)
	}, func() error {
		return root.Chmod(name, perm)
	})
}

// setDirTimes gives the directory name of root the times through a descriptor
// of its own, see withDir.
func setDirTimes(root *os.Root, name string, times entryTimes) error {
	return withDir(root, name, func(dir *os.File) error {
		return fsutil.SetFileTimes(dir, times.access, times.modified)
	}, func() error {
		return root.Chtimes(name, times.access, times.modified)
	})
}

// withDir opens the directory name of root and hands it to change. The name is
// the tenant's to put something else under, and what is changed by it is
// whatever stands there by then: as long as fs.protected_hardlinks is off,
// that can be a hard link to a file of the node. Opened as a directory, it is
// one. A symlink is followed as far as the root follows it, as a change by
// name does.
//
// A directory its owner may not read is opened by root alone. A daemon that is
// not root, which changes nothing its user could not change itself, goes by
// the name then, with byName. Root never does.
func withDir(root *os.Root, name string, change func(*os.File) error, byName func() error) error {
	dir, err := root.OpenFile(name, os.O_RDONLY|syscall.O_DIRECTORY, 0)
	if errors.Is(err, os.ErrPermission) && os.Geteuid() != 0 {
		return byName()
	}

	if err != nil {
		return err
	}
	defer dir.Close()

	return change(dir)
}

// hardLinked reports whether info is of a file with more names than one.
func hardLinked(info os.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)

	return ok && !info.IsDir() && st.Nlink > 1
}

// fileKey tells a file from any other: all names of a file have the same.
type fileKey struct {
	dev, ino uint64
}

// keyOf returns the fileKey of the file info is of.
func keyOf(info os.FileInfo) (fileKey, bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fileKey{}, false
	}

	return fileKey{dev: uint64(st.Dev), ino: st.Ino}, true //nolint:unconvert // Dev is an int32 on darwin
}
