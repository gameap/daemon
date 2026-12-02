//go:build linux || darwin

package processmanager

import (
	"os"
	"syscall"

	"github.com/pkg/errors"
	"golang.org/x/sys/unix"
)

// fileOwnersKnown is set where a file tells the uid of its owner.
const fileOwnersKnown = true

var errFileOwnerUnknown = errors.New("the system does not tell the owner of the file")

// mountDirFlags open a directory the mount path walk holds. Nothing but a
// directory is opened: a symlink put in its place is not followed, and a fifo
// does not keep the open waiting for a writer.
const mountDirFlags = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_NONBLOCK | unix.O_CLOEXEC

// mountDir is a directory the mount path walk holds open, see
// mountPathWalk.guard.
type mountDir struct {
	fd int
}

// mountEntryID is the device and inode of an entry.
type mountEntryID struct {
	dev uint64
	ino uint64
}

// fileOwnerOf returns the user and the group that own the file info tells of.
func fileOwnerOf(info os.FileInfo) (fileOwner, error) {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fileOwner{}, errors.Wrapf(errFileOwnerUnknown, "%s", info.Name())
	}

	return fileOwner{uid: int(stat.Uid), gid: int(stat.Gid)}, nil
}

// mountEntryOf returns what the mount path walk takes from info.
func mountEntryOf(info os.FileInfo) mountEntry {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return mountEntry{uid: -1, mode: info.Mode()}
	}

	return mountEntry{uid: int64(stat.Uid), mode: info.Mode(), id: mountEntryID{widen(stat.Dev), widen(stat.Ino)}}
}

// openMountDir opens the directory at path.
func openMountDir(path string) (*mountDir, mountEntry, error) {
	fd, err := unix.Open(path, mountDirFlags, 0)
	if err != nil {
		return nil, mountEntry{}, errors.Wrap(err, "failed to open")
	}

	return statMountDir(fd)
}

// lookup returns what stands under name in d, a symlink rather than what it
// leads to. Nothing is opened.
func (d *mountDir) lookup(name string) (mountEntry, error) {
	var st unix.Stat_t
	if err := unix.Fstatat(d.fd, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return mountEntry{}, errors.Wrap(err, "failed to stat")
	}

	return mountEntryOfStat(&st), nil
}

// enter opens name, a directory of d.
func (d *mountDir) enter(name string) (*mountDir, mountEntry, error) {
	fd, err := unix.Openat(d.fd, name, mountDirFlags, 0)
	if err != nil {
		return nil, mountEntry{}, errors.Wrap(err, "failed to open")
	}

	return statMountDir(fd)
}

func (d *mountDir) close() {
	_ = unix.Close(d.fd)
}

// statMountDir takes fd as a mountDir, and closes it where it cannot tell what
// fd is open at.
func statMountDir(fd int) (*mountDir, mountEntry, error) {
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		_ = unix.Close(fd)

		return nil, mountEntry{}, errors.Wrap(err, "failed to stat")
	}

	return &mountDir{fd: fd}, mountEntryOfStat(&st), nil
}

func mountEntryOfStat(st *unix.Stat_t) mountEntry {
	mode := statMode(st)
	fileMode := os.FileMode(mode & 0o777)

	switch mode & unix.S_IFMT {
	case unix.S_IFDIR:
		fileMode |= os.ModeDir
	case unix.S_IFLNK:
		fileMode |= os.ModeSymlink
	case unix.S_IFREG:
	default:
		fileMode |= os.ModeIrregular
	}

	if mode&unix.S_ISVTX != 0 {
		fileMode |= os.ModeSticky
	}

	return mountEntry{uid: int64(st.Uid), mode: fileMode, id: mountEntryID{widen(st.Dev), widen(st.Ino)}}
}
