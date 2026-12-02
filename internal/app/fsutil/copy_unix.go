//go:build linux || darwin

package fsutil

import (
	"os"
	"syscall"
)

// openSource opens a file of the source tree for reading, see openNonblocking.
func openSource(root *os.Root, name string) (*os.File, error) {
	return openNonblocking(root, name, os.O_RDONLY)
}

// openNonblocking opens name of root with flag. O_NONBLOCK keeps a FIFO put in
// place of the file from holding the open up: it is opened at once, and told
// apart by its type. A regular file is used in blocking mode, as any other: a
// file system may answer a read with EAGAIN otherwise.
func openNonblocking(root *os.Root, name string, flag int) (*os.File, error) {
	file, err := root.OpenFile(name, flag|syscall.O_NONBLOCK|syscall.O_NOCTTY, 0)
	if err != nil {
		return nil, err
	}

	if info, err := file.Stat(); err == nil && info.Mode().IsRegular() {
		if err := syscall.SetNonblock(int(file.Fd()), false); err != nil {
			_ = file.Close()

			return nil, err
		}
	}

	return file, nil
}

// KeepOwner gives out the owner and the group of replaced, the regular file of
// root out takes the place of, see PutFile: writing into that file used to
// keep them. A file that is not tenant's to change is none to go by, see
// foreignToChange: it may be a file of anyone's, who would be given what the
// tenant wrote. out stays the daemon's then, and also where the daemon may not
// give it away. It reports whether out was given them: a caller that has an
// owner for a new file gives it that one otherwise, see copier.file.
func KeepOwner(root *os.Root, tenant Tenant, out *os.File, replaced os.FileInfo) bool {
	st, ok := replaced.Sys().(*syscall.Stat_t)
	if !ok || !replaced.Mode().IsRegular() {
		return false
	}

	if foreign, err := foreignToChange(root, tenant, replaced); err != nil || foreign {
		return false
	}

	return out.Chown(int(st.Uid), int(st.Gid)) == nil
}
