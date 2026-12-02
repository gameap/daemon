//go:build linux || darwin

package config

import (
	"os"

	"github.com/pkg/errors"
	"golang.org/x/sys/unix"
)

// openDirToList opens dir to read its entries. Anything but a directory is
// refused with ENOTDIR before it is opened, and the open never waits.
func openDirToList(dir string) (*os.File, error) {
	f, err := os.OpenFile(dir, os.O_RDONLY|unix.O_DIRECTORY|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, errors.Wrap(err, "failed to open the directory")
	}

	return f, nil
}
