//go:build windows

package fsutil

import (
	"os"
	"syscall"
	"time"

	"github.com/pkg/errors"
)

// hasOtherNames reports no file as having other names: the file information
// os gives on Windows does not count them.
func hasOtherNames(_ os.FileInfo) bool {
	return false
}

// ownerOf reports no owner: the file information os gives on Windows has none,
// and the game server user, who has full control of the work directory, owns
// no file there.
func ownerOf(_ os.FileInfo) (uid, gid uint32, ok bool) {
	return 0, 0, false
}

// touchFile sets the access and modification times of file to now.
func touchFile(file *os.File) error {
	now := syscall.NsecToFiletime(time.Now().UnixNano())

	return errors.Wrapf(
		syscall.SetFileTime(syscall.Handle(file.Fd()), nil, &now, &now),
		"failed to set the times of %q", file.Name(),
	)
}

// SetFileTimes sets the access and modification times of file through its
// handle. A zero time leaves that one as it is. Set on the handle, a time is
// kept when the handle is closed, as the times of an archive unpacker are.
func SetFileTimes(file *os.File, atime, mtime time.Time) error {
	return errors.Wrapf(
		syscall.SetFileTime(syscall.Handle(file.Fd()), nil, filetime(atime), filetime(mtime)),
		"failed to set the times of %q", file.Name(),
	)
}

func filetime(t time.Time) *syscall.Filetime {
	if t.IsZero() {
		return nil
	}

	ft := syscall.NsecToFiletime(t.UnixNano())

	return &ft
}
