//go:build linux || darwin

package osowner

import (
	"os"
)

// isRootUser tells by the effective uid, which is what changing owners takes,
// and not by the name of the user: a uid 0 account may go by another name, and
// the lookup of the name may fail.
func isRootUser() bool {
	return os.Geteuid() == 0
}

func lchown(path string, uid, gid int) error {
	return os.Lchown(path, uid, gid)
}
