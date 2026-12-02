//go:build windows

package fsutil

import (
	"os"
)

func openSource(root *os.Root, name string) (*os.File, error) {
	return root.Open(name)
}

func openNonblocking(root *os.Root, name string, flag int) (*os.File, error) {
	return root.OpenFile(name, flag, 0)
}

// KeepOwner does nothing, and reports so: the files of a game server are not
// given owners on Windows.
func KeepOwner(_ *os.Root, _ Tenant, _ *os.File, _ os.FileInfo) bool {
	return false
}
