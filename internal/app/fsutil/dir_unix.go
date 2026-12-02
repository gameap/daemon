//go:build linux || darwin

package fsutil

import (
	"io/fs"
	"os"
	"syscall"
)

// dirOpenFlags open a directory, see openDirIn. With O_DIRECTORY the system
// refuses what is not a directory before it is opened. O_NONBLOCK would keep
// a FIFO from being waited on all the same.
const dirOpenFlags = os.O_RDONLY | syscall.O_DIRECTORY | syscall.O_NONBLOCK

// walkedAs returns what the walk found entry, a directory, to be, see WalkDir.
// The entries of a directory opened through a root are looked at through it as
// it is read.
func walkedAs(entry fs.DirEntry) (os.FileInfo, error) {
	return entry.Info()
}

// asDirectory spells name so that only a directory can be opened by it: "." is
// looked up in what name leads to, which has to be a directory for that, and
// the system refuses anything else on the way, without opening it. os.Root
// keeps a trailing "." of the name it is given, and resolves the name before
// it as a directory, with O_DIRECTORY, following symlinks the way it follows
// them.
func asDirectory(name string) string {
	if name == "" {
		return name
	}

	return name + "/."
}
