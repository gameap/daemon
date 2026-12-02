//go:build linux || darwin

package fsutil

import (
	"os"

	"github.com/pkg/errors"
	"golang.org/x/sys/unix"
)

// parentsOf calls visit with every directory above the one root is opened at,
// the nearest first, until visit returns false, the root of the file system is
// reached or maxDirDepth directories are visited. Each is taken as ".." of the
// one below it, from the directory in hand rather than by a name: what a name
// leads to can change while the walk lasts, a directory does not move away from
// its descriptor.
func parentsOf(root *os.Root, visit func(os.FileInfo) bool) error {
	cur, err := root.Open(".")
	if err != nil {
		return errors.Wrap(err, "failed to open the directory")
	}
	defer func() { _ = cur.Close() }()

	below, err := cur.Stat()
	if err != nil {
		return errors.Wrap(err, "failed to stat the directory")
	}

	for range maxDirDepth {
		fd, err := openat(int(cur.Fd()), "..", searchOnly|unix.O_DIRECTORY)
		if err != nil {
			return errors.Wrap(err, "failed to open the directory above")
		}

		parent := os.NewFile(uintptr(fd), "..")

		above, err := parent.Stat()
		if err != nil {
			_ = parent.Close()

			return errors.Wrap(err, "failed to stat the directory above")
		}

		_ = cur.Close()
		cur = parent

		// The root of a file system is its own parent.
		if os.SameFile(above, below) || !visit(above) {
			return nil
		}

		below = above
	}

	return nil
}

// byItsName reports whether rel of work leads to the directory opened without
// a symlink on the way, each directory taken from the one before it.
func byItsName(work *os.Root, rel string, opened os.FileInfo) bool {
	dir, err := work.Open(".")
	if err != nil {
		return false
	}
	defer func() { _ = dir.Close() }()

	named, err := openAtNoSymlinks(int(dir.Fd()), rel, true)
	if err != nil {
		return false
	}
	defer func() { _ = named.Close() }()

	info, err := named.Stat()

	return err == nil && os.SameFile(info, opened)
}
