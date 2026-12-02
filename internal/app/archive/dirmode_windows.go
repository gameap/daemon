//go:build windows

package archive

import (
	"os"
)

// chmodDir gives the directory name of root the mode perm by its name. On
// Windows a mode sets no more than the read-only attribute.
func chmodDir(root *os.Root, name string, perm os.FileMode) error {
	return root.Chmod(name, perm)
}

// setDirTimes gives the directory name of root the times by its name: a
// handle of a directory os opens on Windows may not be given times, and the
// game server user owns no file there to have it given a second name.
func setDirTimes(root *os.Root, name string, times entryTimes) error {
	return root.Chtimes(name, times.access, times.modified)
}

// hardLinked reports false: the files of a game server are not handed to
// another user on Windows, see osowner.
func hardLinked(_ os.FileInfo) bool {
	return false
}

// fileKey tells a file from any other. The file information os gives on
// Windows has nothing to tell it by.
type fileKey struct{}

// keyOf returns no fileKey, see fileKey.
func keyOf(_ os.FileInfo) (fileKey, bool) {
	return fileKey{}, false
}
