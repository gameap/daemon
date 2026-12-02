//go:build linux || darwin

package fsutil

import (
	"context"
	"crypto/rand"
	"io"
	"os"
	"path"
	"strings"

	"github.com/pkg/errors"
	"golang.org/x/sys/unix"
)

// movedUpPrefix starts the name a directory nested too deep is given in the
// top directory of a removal, see treeRemover.moveUp.
const movedUpPrefix = ".gameap-removed-"

// maxListings bounds how many times in a row treeRemover lists a directory
// from its start because the listing before took something away, see
// treeRemover.empty. On ext4 and on APFS, a directory of 100000 names was
// emptied by its first listing, and the second found nothing.
const maxListings = 4

// refusedRetries bounds how many times treeRemover.remove takes an entry away
// anew: one unlinkat refused as a directory that is none by the time it is
// looked at, and one whose name stands for another entry by the time it is
// opened, or removed once emptied. Swapped for something else in between, it
// goes as such. A file the system refuses to unlink with EPERM, as an
// immutable one, looks like the first, and its refusal stands once the retries
// are spent. The bound is the entry's own: the removal of one below it that
// ends this way ends the removal, and is not taken for a change of the entry.
const refusedRetries = 16

// errChanged ends the removal of an entry whose name stood for another one
// each time it was taken away anew, see refusedRetries.
var errChanged = errors.New("the entry changed while it was being removed")

// treeRemover takes a tree away through descriptors, never by a path, see
// RemoveAll. It lists a directory one name at a time and takes away every
// entry as it lists it: a directory once it has emptied it the same way,
// anything else at once. On every level it is down it holds the directory
// open, with the buffer the os package lists it through, and the name of the
// entry it is in.
//
// A listing that goes on past names taken away from the directory may skip
// others on some file systems, see Go issue 20841. A directory is therefore
// listed anew from its start for as long as the listing before took something
// away, and removed only then, but listed no more than maxListings times in a
// row: what a process of the tenant keeps putting into it is left there, and
// removing it fails with ENOTEMPTY, as with os.Root.RemoveAll. A process that
// puts names into a directory faster than they are taken away can keep a
// single listing going, as it keeps os.Root.RemoveAll going: ctx stops the
// removal, see stopped.
//
// A directory MaxTreeDepth levels below the top one is not opened: it is moved
// up into the top one, see moveUp, and taken away from there with what lies in
// it. The top directory is listed anew for what was moved up into it as many
// times as that takes. However deep the tree, the removal is never more than
// MaxTreeDepth levels down.
type treeRemover struct {
	// ctx stops the removal, see stopped.
	ctx context.Context
	// top is the descriptor of the top directory of the removal, the one its
	// listing in hand goes through.
	top int
	// at is the path of the directory holding the top one, or of the top one
	// itself where it is only emptied, for the messages.
	at string
	// names are those of the directories below at the removal is in, the
	// deepest last.
	names []string
	// removed counts the entries taken away.
	removed int
	// movedUp counts the directories moved up into the top one.
	movedUp int
	// maxDepth is MaxTreeDepth where it is 0. Tests lower it, to no less than
	// 2: a directory moved up has to land above the level it was moved from.
	maxDepth int
	// lookedAt is called with the name of an entry once it is found to be a
	// directory, before it is opened. Tests change the tree then.
	lookedAt func(name string)
	// refused is called with the name of an entry unlinkat refused, before it
	// is looked at. Tests change the tree then.
	refused func(name string)
	// listed is called with the path of a directory, the way a message tells
	// it, once a listing of it has come to its end. Tests change the tree
	// then.
	listed func(dir string)
}

func removeAll(ctx context.Context, root *os.Root, name string) error {
	return (&treeRemover{}).removeIn(ctx, root, name)
}

// removeEntries takes away everything the directory root is opened at holds,
// the way RemoveAll takes a tree away. What a process of the tenant keeps
// putting into the directory itself is left there once the directory has been
// listed maxListings times in a row: removing it fails then.
func removeEntries(ctx context.Context, root *os.Root) error {
	return (&treeRemover{}).emptyRoot(ctx, root)
}

// removeIn takes away name of root, see RemoveAll.
func (r *treeRemover) removeIn(ctx context.Context, root *os.Root, name string) error {
	name = strings.TrimRight(name, "/")
	if base := path.Base(name); base == "." || base == ".." {
		return &os.PathError{Op: "RemoveAll", Path: name, Err: unix.EINVAL}
	}

	r.ctx = ctx
	r.at = path.Dir(name)

	parent, err := openDirIn(root, r.at)

	switch {
	case errors.Is(err, os.ErrNotExist):
		return nil
	case err != nil:
		return errors.Wrapf(err, "failed to open the directory holding %q", name)
	}
	defer parent.Close()

	return r.remove(int(parent.Fd()), path.Base(name), 0)
}

// emptyRoot takes away everything the directory root is opened at holds.
func (r *treeRemover) emptyRoot(ctx context.Context, root *os.Root) error {
	dir, err := openDirIn(root, ".")
	if err != nil {
		return errors.Wrap(err, "failed to open the directory")
	}

	r.ctx = ctx
	r.at = "."

	return r.empty(dir, 0)
}

// remove takes away the entry name of the directory at dirfd, depth levels
// below the top one, with all that lies in it.
func (r *treeRemover) remove(dirfd int, name string, depth int) error {
	retries := 0

	for {
		err := ignoringEINTR(func() error { return unix.Unlinkat(dirfd, name, 0) })

		switch {
		case err == nil:
			r.removed++

			return nil
		case errors.Is(err, unix.ENOENT):
			return nil
		// A directory is refused with EISDIR, or with EPERM on macOS. EPERM and
		// EACCES refuse a directory the daemon may not write to as well: what
		// lies in one below it may still go.
		case !errors.Is(err, unix.EISDIR) && !errors.Is(err, unix.EPERM) && !errors.Is(err, unix.EACCES):
			return errors.Wrapf(err, "failed to remove %q", r.path(name))
		}

		if r.refused != nil {
			r.refused(name)
		}

		var st unix.Stat_t

		statErr := ignoringEINTR(func() error { return unix.Fstatat(dirfd, name, &st, unix.AT_SYMLINK_NOFOLLOW) })
		isDir := statErr == nil && st.Mode&unix.S_IFMT == unix.S_IFDIR

		switch {
		case errors.Is(statErr, unix.ENOENT):
			return nil
		// Refused as a directory, and something else by now: the directory was
		// swapped for it in between, see refusedRetries.
		case statErr == nil && !isDir && !errors.Is(err, unix.EACCES) && retries < refusedRetries:
			retries++

			continue
		case !isDir:
			return errors.Wrapf(err, "failed to remove %q", r.path(name))
		case depth >= r.depthBound():
			return r.moveUp(dirfd, name)
		}

		if r.lookedAt != nil {
			r.lookedAt(name)
		}

		again, err := r.removeDir(dirfd, name, depth)

		switch {
		case !again:
			return err
		case retries == refusedRetries:
			return errors.WithMessagef(errChanged, "failed to remove %q", r.path(name))
		}

		retries++
	}
}

// removeDir empties the directory name of the one at dirfd, depth levels below
// the top one, and removes it. It reports whether the entry is to be taken
// away anew: its name stands for another one by now.
func (r *treeRemover) removeDir(dirfd int, name string, depth int) (bool, error) {
	fd, err := openat(dirfd, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW)

	switch {
	case errors.Is(err, unix.ENOENT):
		return false, nil
	// Another entry put in its place since it was looked at.
	case errors.Is(err, unix.ENOTDIR), errors.Is(err, unix.ELOOP):
		return true, nil
	case err != nil:
		// An empty directory goes even where it cannot be opened, as with
		// os.RemoveAll.
		if rmErr := r.rmdir(dirfd, name); rmErr == nil || errors.Is(rmErr, unix.ENOENT) {
			return false, nil
		}

		return false, errors.Wrapf(err, "failed to open %q", r.path(name))
	}

	r.names = append(r.names, name)
	err = r.empty(os.NewFile(uintptr(fd), name), depth)
	r.names = r.names[:len(r.names)-1]

	if err != nil {
		return false, err
	}

	err = r.rmdir(dirfd, name)

	switch {
	case err == nil, errors.Is(err, unix.ENOENT):
		return false, nil
	// Another entry put in its place while it was emptied.
	case errors.Is(err, unix.ENOTDIR):
		return true, nil
	// ENOTEMPTY among them: the directory was filled again since it was
	// listed last, see maxListings.
	default:
		return false, errors.Wrapf(err, "failed to remove %q", r.path(name))
	}
}

// empty takes away everything the directory open as dir holds, depth levels
// below the top one, and closes dir. It lists the directory anew for as long
// as the listing before took something away, see maxListings.
func (r *treeRemover) empty(dir *os.File, depth int) error {
	for listings := 1; ; listings++ {
		if err := r.stopped("."); err != nil {
			_ = dir.Close()

			return err
		}

		if depth == 0 {
			r.top = int(dir.Fd())
		}

		movedUp := r.movedUp

		again, err := r.pass(dir, depth)

		if err == nil && r.listed != nil {
			r.listed(r.path("."))
		}

		// What was moved up landed in the top directory, which is listed anew
		// for it.
		if depth == 0 && r.movedUp != movedUp {
			listings = 0
		}

		if err != nil || !again || listings == maxListings {
			_ = dir.Close()

			return err
		}

		fd, err := openat(int(dir.Fd()), ".", unix.O_RDONLY|unix.O_DIRECTORY)
		name := dir.Name()
		_ = dir.Close()

		switch {
		// Removed meanwhile, with all it held.
		case errors.Is(err, unix.ENOENT):
			return nil
		case err != nil:
			return errors.Wrapf(err, "failed to open %q again", r.path("."))
		}

		dir = os.NewFile(uintptr(fd), name)
	}
}

// pass lists the directory open as dir, depth levels below the top one, to its
// end, one name at a time, and takes away every entry it lists. It reports
// whether it took any away: the directory is to be listed again then.
func (r *treeRemover) pass(dir *os.File, depth int) (bool, error) {
	dirfd := int(dir.Fd())
	removed := r.removed

	for {
		names, err := dir.Readdirnames(1)

		switch {
		case errors.Is(err, io.EOF):
			return r.removed != removed, nil
		// Removed meanwhile, with all it held.
		case errors.Is(err, unix.ENOENT):
			return false, nil
		case err != nil:
			return false, errors.Wrapf(err, "failed to list %q", r.path("."))
		}

		if err := r.stopped(names[0]); err != nil {
			return false, err
		}

		if err := r.remove(dirfd, names[0], depth+1); err != nil {
			return false, err
		}
	}
}

// moveUp moves the directory name of the one at dirfd, the deepest level the
// removal goes down to, into the top directory, under a new name nobody can
// know beforehand. It is taken away from there.
func (r *treeRemover) moveUp(dirfd int, name string) error {
	err := ignoringEINTR(func() error { return unix.Renameat(dirfd, name, r.top, movedUpPrefix+rand.Text()) })

	switch {
	case err == nil:
		r.removed++
		r.movedUp++

		return nil
	case errors.Is(err, unix.ENOENT):
		return nil
	default:
		return errors.Wrapf(err, "failed to move %q up into the top directory of the removal", r.path(name))
	}
}

// rmdir removes the empty directory name of the one at dirfd.
func (r *treeRemover) rmdir(dirfd int, name string) error {
	err := ignoringEINTR(func() error { return unix.Unlinkat(dirfd, name, unix.AT_REMOVEDIR) })
	if err == nil {
		r.removed++
	}

	return err
}

// stopped returns the error of ctx once ctx is done, naming the entry name of
// the directory the removal is in, the one it would list or take away next.
func (r *treeRemover) stopped(name string) error {
	if err := r.ctx.Err(); err != nil {
		return errors.Wrapf(err, "the removal stopped at %q", r.path(name))
	}

	return nil
}

func (r *treeRemover) depthBound() int {
	if r.maxDepth > 0 {
		return r.maxDepth
	}

	return MaxTreeDepth
}

// path spells the entry name of the directory the removal is in, the way a
// message tells it, see ShortPath.
func (r *treeRemover) path(name string) string {
	return ShortPath(path.Join(r.at, path.Join(r.names...), name))
}

// ignoringEINTR calls call again for as long as a signal interrupts it, as the
// os package does.
func ignoringEINTR(call func() error) error {
	for {
		err := call()
		if !errors.Is(err, unix.EINTR) {
			return err
		}
	}
}
