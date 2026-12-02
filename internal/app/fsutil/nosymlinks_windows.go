//go:build windows

package fsutil

import (
	"os"

	"github.com/pkg/errors"
)

// openNoSymlinks opens name the way it did before symlinks were refused on
// Unix, following them. The os package offers no open that leaves a reparse
// point unfollowed, and refusing one in every component would take CreateFile
// with FILE_FLAG_OPEN_REPARSE_POINT for each of them. On Windows, a symlink
// takes a privilege that tenants are not given, and the directories a local
// repository lies in belong to the operator. A junction takes no privilege, so
// a repository must not lie below a directory a tenant can write to.
func openNoSymlinks(name string, dir bool) (*os.File, error) {
	file, err := os.Open(name)
	if err != nil {
		return nil, errors.Wrapf(err, "failed to open %q", name)
	}

	return checkOpened(file, name, dir)
}

// openInRootNoSymlinks leaves the links below the root to os.Root, which keeps
// them inside it, for the reasons openNoSymlinks gives.
func openInRootNoSymlinks(root *os.Root, rel string) (*os.File, error) {
	file, err := root.Open(rel)
	if err != nil {
		return nil, errors.Wrapf(err, "failed to open %q", rel)
	}

	return checkOpened(file, rel, false)
}

func checkOpened(file *os.File, name string, dir bool) (*os.File, error) {
	info, err := file.Stat()
	if err != nil {
		_ = file.Close()

		return nil, errors.Wrapf(err, "failed to stat %q", name)
	}

	switch {
	case dir && !info.IsDir():
		_ = file.Close()

		return nil, errors.Errorf("%q is not a directory", name)
	case !dir && !info.Mode().IsRegular():
		_ = file.Close()

		return nil, errors.Errorf("%q is not a regular file", name)
	}

	return file, nil
}
