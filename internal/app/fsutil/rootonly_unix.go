//go:build linux || darwin

package fsutil

import (
	"os"
	"path/filepath"
	"syscall"

	"github.com/pkg/errors"
)

func rootOnlyWritable(name string) error {
	return checkRootOnly(name, checkLastEntry)
}

func rootOnlyReachable(name string) error {
	return checkRootOnly(name, placeLastEntry)
}

func rootOnlyCreatable(name string) error {
	return checkRootOnly(name, createInLastEntry)
}

func checkRootOnly(name string, last lastEntryRule) error {
	abs, err := filepath.Abs(name)
	if err != nil {
		return errors.Wrapf(err, "failed to make %s absolute", name)
	}

	_, err = resolveRootOnly(osEntryReader{}, abs, last)

	return err
}

type osEntryReader struct{}

func (osEntryReader) lstat(name string) (pathEntry, error) {
	info, err := os.Lstat(name)
	if err != nil {
		return pathEntry{}, err
	}

	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return pathEntry{}, errors.Errorf("the owner of %s is not known", name)
	}

	return pathEntry{mode: info.Mode(), uid: stat.Uid, gid: stat.Gid}, nil
}

func (osEntryReader) readlink(name string) (string, error) {
	return os.Readlink(name)
}
