//go:build windows

package fsutil

import (
	"os"
)

// parentsOf visits nothing on Windows, where a directory cannot be asked for
// the one above it, and a path is cleaned of ".." before it is looked up. A
// junction in place of the directory of a game server, which whoever may write
// to the directory holding it can make, is refused outright, see checkOwnDir.
// A symlink takes a privilege the users game servers run as are not given,
// unless the node is in developer mode.
func parentsOf(_ *os.Root, _ func(os.FileInfo) bool) error {
	return nil
}

// byItsName takes every directory for one reached by its name on Windows, where
// the directories above it are not looked at, see parentsOf.
func byItsName(_ *os.Root, _ string, _ os.FileInfo) bool {
	return true
}
