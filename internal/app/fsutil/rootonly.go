package fsutil

import (
	"fmt"
	"io/fs"
	"path"
	"strings"

	"github.com/pkg/errors"
)

// maxSymlinks is how many symbolic links a path may lead through before
// RootOnlyWritable gives up on it, the limit filepath.EvalSymlinks has.
const maxSymlinks = 255

const (
	groupWrite fs.FileMode = 0o020
	otherWrite fs.FileMode = 0o002
)

// NonRootWritableError reports an entry on the way to a path that a user other
// than root can change, and why.
type NonRootWritableError struct {
	// Path is the entry, with the symbolic links on the way to it resolved.
	Path string
	// Reason says who can change it: "owned by uid 1000", "writable by group
	// 1000", "writable by others" or "a symbolic link owned by uid 1000".
	Reason string
}

func (e *NonRootWritableError) Error() string {
	return e.Path + " is " + e.Reason
}

// RootOnlyWritable reports whether nobody but root can change what path names
// or the way it is reached. It returns a *NonRootWritableError naming the
// first entry that someone else can change.
//
// A daemon that runs as root decides with its own privileges what runs as
// root when it starts a program by its path, and what it writes when it
// writes below a directory. Whoever can change the program, a directory on the
// way to it or a symbolic link the path leads through decides that instead.
// The path is therefore looked up the way the kernel does, from / one entry at
// a time, and every directory it passes through has to be owned by root and
// writable neither by its group, unless that is root's group (gid 0), nor by
// others, unless it is a directory with the sticky bit, where only the owner
// of an entry may remove or rename it. The entry the path ends in is held to
// the same rules. A symbolic link is followed only when it is owned by root:
// who could have put it there is decided by the directory holding it, which
// has been checked by then. Resolving the path first and checking only where
// it ends up would let a tenant choose which of root's programs a link in its
// own directory runs, and with what file as its input.
//
// These are the rules of OpenSSH's safe_path, applied to the links as well.
// What passes cannot be changed by anyone but root, so the answer does not go
// stale between the check and the use, and the path can be used as it is.
// ACLs are not looked at.
//
// On Windows every path passes: there is no root, and who may change a path
// is a matter of its ACL.
func RootOnlyWritable(path string) error {
	return rootOnlyWritable(path)
}

// RootOnlyReachable is RootOnlyWritable for the way to path alone: the
// directories path is looked up through and the symbolic links it leads
// through are held to the same rules, the entry it ends in is not. It returns
// a *NonRootWritableError naming the first entry on the way that someone else
// can change.
//
// It is meant for a directory that root shares with others on purpose, such
// as the steamcmd directory a daemon that runs as root makes writable for the
// group of the game servers. What is in it is theirs to change, but nobody
// but root can put another directory in its place, which would have root act
// on that one instead. Only in a sticky directory others write to can the
// owner of an entry rename it, so there the entry has to be root's as well.
//
// On Windows every path passes, as with RootOnlyWritable.
func RootOnlyReachable(path string) error {
	return rootOnlyReachable(path)
}

// RootOnlyCreatable is RootOnlyWritable for a directory that root creates
// entries in: on top of its rules, the directory path ends in may not be
// writable by others even when it has the sticky bit. The sticky bit keeps
// others from renaming or removing the entries of root, not from adding their
// own first, such as a symbolic link under the name root is about to create a
// directory by, which root would then follow. It returns a
// *NonRootWritableError naming the first entry that someone else can change.
//
// On Windows every path passes, as with RootOnlyWritable.
func RootOnlyCreatable(path string) error {
	return rootOnlyCreatable(path)
}

// lastEntryRule is how resolveRootOnly treats the entry a path ends in.
type lastEntryRule int

const (
	// checkLastEntry holds the entry to the rules of the directories on the
	// way, as RootOnlyWritable does.
	checkLastEntry lastEntryRule = iota
	// placeLastEntry only requires that nobody but root can replace the
	// entry, as RootOnlyReachable does.
	placeLastEntry
	// createInLastEntry holds the entry to the rules of the directories on the
	// way, and does not let others write to it even with the sticky bit, as
	// RootOnlyCreatable does.
	createInLastEntry
)

// pathEntry is what lstat tells about a directory entry.
type pathEntry struct {
	mode fs.FileMode
	uid  uint32
	gid  uint32
}

// entryReader reads directory entries without following a symbolic link the
// name ends in.
type entryReader interface {
	lstat(name string) (pathEntry, error)
	readlink(name string) (string, error)
}

// resolveRootOnly looks name up from / one entry at a time, checking each with
// rootOnlyEntry, and returns where it ends. name is absolute and
// slash-separated: only Unix has a root to check for. last tells how the entry
// name ends in, once the links are followed, is checked.
func resolveRootOnly(r entryReader, name string, last lastEntryRule) (string, error) {
	resolved := "/"

	entry, err := r.lstat(resolved)
	if err != nil {
		return "", errors.Wrapf(err, "failed to check %s", name)
	}

	if err := rootOnlyEntry(resolved, entry); err != nil {
		return "", err
	}

	pending := strings.Split(name, "/")
	linksLeft := maxSymlinks

	for len(pending) > 0 {
		elem := pending[0]
		pending = pending[1:]

		switch elem {
		case "", ".":
			continue
		case "..":
			// Every directory above the resolved one has been checked on the way
			// down to it.
			resolved = path.Dir(resolved)

			continue
		}

		next := path.Join(resolved, elem)

		entry, err := r.lstat(next)
		if err != nil {
			return "", errors.Wrapf(err, "failed to check %s", name)
		}

		if entry.mode&fs.ModeSymlink == 0 {
			if last == placeLastEntry && endsHere(pending) {
				err = rootOnlyPlace(r, resolved, next, entry)
			} else {
				err = rootOnlyEntry(next, entry)
			}

			if err != nil {
				return "", err
			}

			resolved = next

			continue
		}

		if entry.uid != 0 {
			return "", &NonRootWritableError{
				Path:   next,
				Reason: fmt.Sprintf("a symbolic link owned by uid %d", entry.uid),
			}
		}

		linksLeft--
		if linksLeft < 0 {
			return "", errors.Errorf("%s leads through more than %d symbolic links", name, maxSymlinks)
		}

		target, err := r.readlink(next)
		if err != nil {
			return "", errors.Wrapf(err, "failed to read the symbolic link %s", next)
		}

		if path.IsAbs(target) {
			resolved = "/"
		}

		pending = append(strings.Split(target, "/"), pending...)
	}

	if last == createInLastEntry {
		// resolved has passed rootOnlyEntry on the way, / and a directory the
		// path went up into with ".." included.
		if err := rootOnlyEntries(r, resolved); err != nil {
			return "", err
		}
	}

	return resolved, nil
}

// rootOnlyEntry tells whether an entry other than a symbolic link can be
// changed by root alone.
func rootOnlyEntry(name string, entry pathEntry) error {
	switch {
	case entry.uid != 0:
		return &NonRootWritableError{Path: name, Reason: fmt.Sprintf("owned by uid %d", entry.uid)}
	case entry.mode&otherWrite != 0 && !isStickyDir(entry.mode):
		return &NonRootWritableError{Path: name, Reason: "writable by others"}
	case entry.mode&groupWrite != 0 && entry.gid != 0:
		return &NonRootWritableError{Path: name, Reason: fmt.Sprintf("writable by group %d", entry.gid)}
	}

	return nil
}

// rootOnlyPlace tells whether nobody but root can replace the entry name in
// the directory dir, which has passed rootOnlyEntry on the way. Such a
// directory lets others write to it only when it is sticky, and there the
// owner of an entry may rename or remove it.
func rootOnlyPlace(r entryReader, dir, name string, entry pathEntry) error {
	parent, err := r.lstat(dir)
	if err != nil {
		return errors.Wrapf(err, "failed to check %s", dir)
	}

	if isStickyDir(parent.mode) && parent.mode&(groupWrite|otherWrite) != 0 && entry.uid != 0 {
		return &NonRootWritableError{Path: name, Reason: fmt.Sprintf("owned by uid %d", entry.uid)}
	}

	return nil
}

// rootOnlyEntries tells whether nobody but root can add an entry to the
// directory dir, which has passed rootOnlyEntry: that leaves a directory with
// the sticky bit that others can write to.
func rootOnlyEntries(r entryReader, dir string) error {
	entry, err := r.lstat(dir)
	if err != nil {
		return errors.Wrapf(err, "failed to check %s", dir)
	}

	if entry.mode&otherWrite != 0 {
		return &NonRootWritableError{Path: dir, Reason: "writable by others"}
	}

	return nil
}

// endsHere reports whether nothing but "." and empty elements are left of a
// path, so that the element just taken from it is the entry the path ends in,
// unless that is a symbolic link.
func endsHere(pending []string) bool {
	for _, elem := range pending {
		if elem != "" && elem != "." {
			return false
		}
	}

	return true
}

func isStickyDir(mode fs.FileMode) bool {
	return mode.IsDir() && mode&fs.ModeSticky != 0
}
