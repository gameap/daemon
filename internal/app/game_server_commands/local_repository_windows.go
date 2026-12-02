//go:build windows

package gameservercommands

import (
	"os"
)

// fileOwner tells nothing on Windows: who may change a file is up to its ACL,
// and the owner and the mode do not say.
func fileOwner(_ os.FileInfo) (uid, gid uint32, ok bool) {
	return 0, 0, false
}
