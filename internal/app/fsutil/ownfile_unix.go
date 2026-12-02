//go:build linux || darwin

package fsutil

import (
	"os"
	"syscall"
)

// hasOtherNames reports whether info is of a file with more names than one.
func hasOtherNames(info os.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)

	return ok && st.Nlink > 1
}

// ownerOf returns the user and the group the file info is of belongs to.
func ownerOf(info os.FileInfo) (uid, gid uint32, ok bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, 0, false
	}

	return st.Uid, st.Gid, true
}
