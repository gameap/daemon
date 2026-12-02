//go:build windows

package fsutil

import (
	"io/fs"
	"os"
)

// dirOpenFlags open a directory, see openDirIn. Windows has no FIFO a tenant
// could put in place of a directory, and os passes no O_DIRECTORY on there.
const dirOpenFlags = os.O_RDONLY

// walkedAs returns nil: the walk reads every directory as it finds it, see
// WalkDir. What a directory read on Windows tells of an entry does not tell
// one directory from another on every file system, a FAT one has no file IDs,
// and os.SameFile would take each for another directory. Nor is there a FIFO
// to put in place of a directory.
func walkedAs(fs.DirEntry) (os.FileInfo, error) {
	return nil, nil
}

// asDirectory returns name as it is. os.Root on Windows opens what it opens as
// a root as a directory, and has no FIFO to wait on there.
func asDirectory(name string) string {
	return name
}
