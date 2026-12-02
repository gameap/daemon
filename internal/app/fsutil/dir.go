package fsutil

import (
	"io"
	"io/fs"
	"os"
	"path"
	"slices"
	"strings"

	"github.com/pkg/errors"
)

// A directory is opened by its name in many places: to read its entries, to
// act on it through its descriptor, and as the root of what is done inside
// it. Where the name is a tenant's, the tenant can put a FIFO under it, also
// in the moment between a look at the name and the open. Opening a FIFO waits
// until somebody opens its other end, which the tenant decides: a request of
// the node waiting there waits for good, and so does whatever waits on it.
// Every such open is therefore one of a directory, which the system refuses
// for anything else at once, without opening it. See openDirIn, openRootIn
// and openRootAt.

// MaxListedEntries is how many entries of a directory are read, and how many
// of the directories it is in a walk of this package or of the archives holds
// in all. A directory is read whole, and sorted, before the walk goes into it,
// and its entries are held until the walk is done with it, while a tenant can
// put as many entries into every directory on the way as its disk holds: a
// listing of 1023 directories one in the other, each with 400 names, took
// 1 GiB. An entry read takes about 300 bytes on Linux, 530 with a name of 255
// bytes.
const MaxListedEntries = 100_000

// listBatch is how many entries of a directory are read at a time: a directory
// that holds more than are left of MaxListedEntries is not read to its end.
const listBatch = 1024

// ErrTooWide is what reading a directory fails with, or a walk tells of, where
// its entries, with those the walk holds of the directories it is in, are more
// than MaxListedEntries, see Listings.
var ErrTooWide = errors.Errorf(
	"the tree is too wide: no directory is read whose entries, with those of the directories the walk is in, "+
		"are more than %d", MaxListedEntries,
)

// ReadDir reads the directory name of root and returns its entries sorted by
// name, as fs.ReadDir does. A symlink is followed the way root follows it.
//
// What is not a directory is refused at once, see openDirIn. seen, when given,
// is what name was found to be before: the directory read has to be that one,
// and another one put under the name in between is refused as well.
//
// What the entries tell of themselves is taken through the directory read, not
// by their names.
//
// A directory of more than MaxListedEntries entries is not read to its end: it
// fails with ErrTooWide.
func ReadDir(root *os.Root, name string, seen os.FileInfo) ([]os.DirEntry, error) {
	return readDir(root, name, seen, MaxListedEntries)
}

// readDir is ReadDir for a directory of no more than limit entries.
func readDir(root *os.Root, name string, seen os.FileInfo, limit int) ([]os.DirEntry, error) {
	dir, err := openDirIn(root, name)
	if err != nil {
		return nil, err
	}
	defer dir.Close()

	if seen != nil {
		opened, err := dir.Stat()
		if err != nil {
			return nil, errors.Wrapf(err, "failed to stat directory %q", name)
		}

		if !os.SameFile(seen, opened) {
			return nil, errors.Errorf("directory %q was replaced while it was being opened", name)
		}
	}

	var entries []os.DirEntry

	for {
		batch, err := dir.ReadDir(listBatch)
		entries = append(entries, batch...)

		if len(entries) > limit {
			return nil, errors.WithMessagef(ErrTooWide, "directory %q", ShortPath(name))
		}

		if err != nil {
			if errors.Is(err, io.EOF) {
				err = nil
			}

			slices.SortFunc(entries, func(a, b os.DirEntry) int {
				return strings.Compare(a.Name(), b.Name())
			})

			return entries, err
		}
	}
}

// Listings are the entries a walk holds of the directories it is in: each is
// read whole and sorted, see ReadDir, and gone through one entry after the
// other, the directories among them walked first. A directory is read only
// within what is left of MaxListedEntries, and one that holds more fails with
// ErrTooWide. The zero value is ready to use.
type Listings struct {
	held int
	// max is the bound, MaxListedEntries where it is 0.
	max int
}

// Read reads the directory name of root as ReadDir does, within what is left
// of the bound, and holds its entries, those read before an error among them,
// until they are given to Release.
func (l *Listings) Read(root *os.Root, name string, seen os.FileInfo) ([]os.DirEntry, error) {
	bound := l.max
	if bound <= 0 {
		bound = MaxListedEntries
	}

	entries, err := readDir(root, name, seen, bound-l.held)
	l.held += len(entries)

	return entries, err
}

// Release lets go of entries, which Read returned.
func (l *Listings) Release(entries []os.DirEntry) {
	l.held -= len(entries)
}

// WalkDir walks the tree of root at name the way fs.WalkDir walks a file
// system: fn is called for name and for everything below it, in lexical order,
// and once more, with the error, for a directory that cannot be read. Symlinks
// below name are not followed. Every directory is read with ReadDir, as the
// one the walk found it to be, see walkedAs: the walk does not go on into a
// FIFO or another directory put in its place meanwhile.
//
// A directory MaxTreeDepth levels below name, or with a path longer than
// MaxTreePath, is not read: fn is called for it with an error that is
// ErrTooDeep, as for one that cannot be read. Nor is one whose entries, with
// those of the directories the walk is in, are more than MaxListedEntries: fn
// is called for it with an error that is ErrTooWide, see Listings.
//
// start is what name was found to be, as Stat finds it, or nil to have it
// looked up.
func WalkDir(root *os.Root, name string, start os.FileInfo, fn fs.WalkDirFunc) error {
	if start == nil {
		info, err := root.Stat(name)
		if err != nil {
			return skipped(fn(name, nil, err))
		}

		start = info
	}

	return skipped(walkDir(root, name, fs.FileInfoToDirEntry(start), 0, fn))
}

// dirWalk is one walk of WalkDir.
type dirWalk struct {
	root     *os.Root
	fn       fs.WalkDirFunc
	listings *Listings
}

// skipped is what WalkDir returns for err, the one the walk ended with: as
// fs.WalkDir has it, a skip asked for of the walk as a whole ends it well.
func skipped(err error) error {
	if errors.Is(err, fs.SkipDir) || errors.Is(err, fs.SkipAll) {
		return nil
	}

	return err
}

// walkDir walks name, an entry of the tree of root described by entry, depth
// levels below where the walk started.
func walkDir(root *os.Root, name string, entry fs.DirEntry, depth int, fn fs.WalkDirFunc) error {
	return (&dirWalk{root: root, fn: fn, listings: &Listings{}}).walk(name, entry, depth)
}

func (w *dirWalk) walk(name string, entry fs.DirEntry, depth int) error {
	if err := w.fn(name, entry, nil); err != nil || !entry.IsDir() {
		if entry.IsDir() && errors.Is(err, fs.SkipDir) {
			return nil
		}

		return err
	}

	seen, err := walkedAs(entry)
	if err == nil && TooDeep(depth, name) {
		err = TooDeepError(name, depth)
	}

	var entries []os.DirEntry
	if err == nil {
		entries, err = w.listings.Read(w.root, name, seen)
		defer w.listings.Release(entries)
	}

	if err != nil {
		if err := w.fn(name, entry, err); err != nil {
			if errors.Is(err, fs.SkipDir) {
				return nil
			}

			return err
		}
	}

	for _, child := range entries {
		if err := w.walk(path.Join(name, child.Name()), child, depth+1); err != nil {
			if errors.Is(err, fs.SkipDir) {
				break
			}

			return err
		}
	}

	return nil
}

// openDirIn opens the directory name of root, to read its entries or to act on
// it through the descriptor. A symlink is followed the way root follows it.
//
// It is opened as a directory, see dirOpenFlags: the system refuses anything
// else at once, a FIFO among them, and does not open a device either.
func openDirIn(root *os.Root, name string) (*os.File, error) {
	return root.OpenFile(name, dirOpenFlags, 0)
}

// openRootIn opens the directory name of root as a root of its own.
//
// On Unix, Root.OpenRoot opens the last component of the name it is given with
// no more than O_NOFOLLOW, and looks at what it opened only once that is done:
// a FIFO there is waited on. The directory is therefore named the way only a
// directory can be opened by, see asDirectory. Symlinks are followed the way
// root follows them.
func openRootIn(root *os.Root, name string) (*os.Root, error) {
	opened, err := root.OpenRoot(asDirectory(name))
	if err != nil {
		return nil, spelledAs(err, name)
	}

	return opened, nil
}

// openRootAt is os.OpenRoot for the directory name, which may be one a tenant
// can put a FIFO under: see openRootIn. Symlinks are followed, as os.OpenRoot
// follows them.
func openRootAt(name string) (*os.Root, error) {
	opened, err := os.OpenRoot(asDirectory(name))
	if err != nil {
		return nil, spelledAs(err, name)
	}

	return opened, nil
}

// spelledAs gives err, which an open of the directory name by its spelling of
// asDirectory failed with, the name the directory was asked for by.
func spelledAs(err error, name string) error {
	var pathErr *os.PathError
	if errors.As(err, &pathErr) && pathErr.Path == asDirectory(name) {
		pathErr.Path = name
	}

	return err
}
