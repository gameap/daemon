//go:build windows

package config

import (
	"os"

	"github.com/pkg/errors"
)

// openDirToList opens dir to read its entries. Windows has no FIFOs to wait
// on, and it is only called for a daemon that runs as root, which none does
// there.
func openDirToList(dir string) (*os.File, error) {
	f, err := os.Open(dir)
	if err != nil {
		return nil, errors.Wrap(err, "failed to open the directory")
	}

	return f, nil
}
