//go:build darwin

package fsutil

import (
	"github.com/pkg/errors"
	"golang.org/x/sys/unix"
)

// setImmutable makes the file name immutable, or mutable again: while it is,
// nobody may unlink or rename it. On macOS, its owner may make it so.
func setImmutable(name string, immutable bool) error {
	flags := 0
	if immutable {
		flags = unix.UF_IMMUTABLE
	}

	return errors.Wrap(unix.Chflags(name, flags), "failed to set the flags of the file")
}
