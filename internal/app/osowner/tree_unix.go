//go:build linux || darwin

package osowner

import (
	"fmt"
	"io"
	"os"
	"path"
	"strings"
	"syscall"

	"github.com/pkg/errors"
	"golang.org/x/sys/unix"
)

// The trees changed here are written by the tenants of the game servers, while
// they are being changed. A name is no more than what the tenant had standing
// under it a moment ago: a file swapped for a hard link to a file of the node
// between a look at it and a chown by name hands that file to the game server
// user. Every entry is therefore opened from the directory holding it, without
// following it, looked at through the descriptor and changed through it.
//
// A file with more than one name may be a hard link to a file of the node, as
// long as fs.protected_hardlinks is off, and is left as it is unless it belongs
// to the user it is about to be given to already. So may a file with one name,
// once the node has put a new file in place of its own, see Handover. A device
// node is left as it is: it is not a file of the game server, and its owner
// decides who gets at the device.
//
// A regular file left as it is that runs with privileges, see privilegeOf, is
// taken away from the tree instead, by the name it has there: the directory it
// lies in goes to the user, who could run it. Its mode and owner are never
// changed: they are those of every other name it has. A directory is handed
// over after what it holds, so that no such file lies in a directory of the
// user while it is being taken away. It is taken away once the directory has
// been listed to the end: a listing that goes on past a name taken away from
// the directory may skip others on some file systems, see Go issue 20841, and
// an entry skipped there would be handed over with its directory unchecked.
//
// The tenant makes the tree, as deep as it likes and with as many entries. A
// walk holds a directory open on every level it is down, and lists each a
// batch of names at a time, see walkListBatch: it goes no deeper than
// maxWalkDepth, and fails at a directory on that level. It fails as well on
// an entry it cannot open, unless the entry is gone or was replaced since it
// was looked at, and on a directory it cannot list, rather than hand over the
// directory that holds what it has not looked at. Whatever a walk fails at, no
// directory that holds that entry has been changed: a directory of root's,
// which nobody else could get into, stays root's with all that lies below it.
// An entry replaced between the look at it and its open is left as it is, and
// told of as an entry a visit leaves alone, see openEntry: only whoever can
// write to the directory holding it can replace it, and nothing that stands
// under its name now is changed. A replacement made before the look is not
// seen: a directory swapped with a symlink and back while the walk lists the
// directory holding them may be met as the symlink under both names, and is
// then neither entered nor told of.
//
// A tree that is shared with a group, see groupShareTree, is one every user of
// the group can write to: one of them could keep it from being shared at all,
// for all of them, with a directory nested too deep. The walk that shares it
// leaves an entry it cannot go through as it is instead, tells of it, and goes
// on with the rest of the tree: a directory nested too deep or one it cannot
// open with all that lies in it, one it cannot list to its end with what it
// has not listed of it. The batches of names listed before that are shared by
// then, with what lies in them. Leaving an entry as it is gives the group
// nothing a share would not.

const (
	reasonHardLinked = "it has more names than this one, it may be a hard link to a file of the node"
	reasonDevice     = "it is a device node"
	reasonReplaced   = "it was replaced while it was being looked at"
	reasonNotWritten = "it belongs to another user and was not written by the daemon now, " +
		"and with hard links not protected on this node it may be a file of the node that has no other name left"
)

const (
	// maxWalkDepth bounds how deep a walk goes below the directory it starts
	// from: it holds a directory open on every level it is down, and the
	// descriptors of the daemon are not the tree's to use up. A directory on
	// that level fails the walk, see errTooDeep, or is left as it is by one
	// that goes on, see treeWalk.goesOn.
	maxWalkDepth = 1024

	// walkListBatch bounds the names a walk lists of a directory at once: a
	// directory may hold any number, and the walk keeps a batch on every
	// level it is down.
	walkListBatch = 32

	// maxPendingRemovals bounds the entries a walk has yet to take away, see
	// treeWalk.removeLater.
	maxPendingRemovals = 256

	// maxReportedPath bounds the length of a path a walk tells, see
	// walkedPath.String.
	maxReportedPath = 256
)

// errTooDeep fails a walk that meets a directory maxWalkDepth levels below the
// one it started from.
var errTooDeep = errors.Errorf("the tree is nested too deep: no directory %d levels down is listed", maxWalkDepth)

// lookedAt is called once an entry is looked at, before it is opened. Tests
// change the tree then; they do not run in parallel.
var lookedAt func(child string)

// listNames lists the next names of the directory dir, n of them at most, as
// os.File.Readdirnames does. Tests have it fail.
var listNames = (*os.File).Readdirnames

// verdict is what a visit decided about an entry it did not change: reason
// says why. With remove set, the entry is taken away from the tree by the name
// it has there, see treeWalk.removeLater.
type verdict struct {
	reason string
	remove bool
}

// visitFunc changes the entry at fd, described by st and named name relative
// to the root, or returns a verdict that says why it did not.
type visitFunc func(fd int, st *unix.Stat_t, name *walkedPath) (verdict, error)

// walkedPath is the path of an entry relative to the directory a walk starts
// from: its name, and the path of the directory that holds it, which the paths
// of the other entries there share. It is spelled out only for what is told.
type walkedPath struct {
	dir   *walkedPath
	name  string
	depth int
}

func (p *walkedPath) child(name string) *walkedPath {
	return &walkedPath{dir: p, name: name, depth: p.depth + 1}
}

// String spells the path out. One longer than maxReportedPath is told by the
// names it starts with, its own name and its depth instead: the tenant names
// every directory on the way.
func (p *walkedPath) String() string {
	if p.dir == nil {
		return p.name
	}

	names := make([]string, p.depth)
	length := -1

	for q := p; q.dir != nil; q = q.dir {
		names[q.depth-1] = q.name
		length += len(q.name) + 1
	}

	if length <= maxReportedPath {
		return strings.Join(names, "/")
	}

	var head strings.Builder

	for _, name := range names[:p.depth-1] {
		if head.Len()+len(name)+1 > maxReportedPath/2 {
			break
		}

		head.WriteString(name)
		head.WriteString("/")
	}

	return fmt.Sprintf("%s.../%s (%d levels down)", head.String(), p.name, p.depth)
}

// pendingRemoval is an entry a walk is to take away, see treeWalk.removeLater.
type pendingRemoval struct {
	name   *walkedPath
	id     fileID
	kind   uint32
	reason string
}

type treeWalk struct {
	visit  visitFunc
	report Report
	// goesOn has the walk leave an entry it cannot go through as it is, tell
	// of it in the report and go on, see walkTreeGoingOn. visit takes nothing
	// away on such a walk.
	goesOn bool
	// pending are the entries to take away from the directories being listed,
	// those of the deepest last.
	pending []pendingRemoval
}

// errLeftAsItIs tells the walk of a directory it could not list to its end,
// on a walk that goes on, that the directory is left as it is.
var errLeftAsItIs = errors.New("left as it is")

// walkTree visits the directory root is opened at and every entry below it,
// each directory after what it holds. The entries visit leaves alone or takes
// away are reported, see Report, and so are those replaced since they were
// looked at, which are left as they are, see openEntry. An error of visit, an
// entry that cannot be opened, unless it is gone or was replaced, a directory
// that cannot be listed and one nested too deep, see maxWalkDepth, end the
// walk with an error.
func walkTree(root *os.Root, visit visitFunc) (Report, error) {
	return (&treeWalk{visit: visit}).run(root)
}

// walkTreeGoingOn is walkTree for a walk that leaves an entry it cannot open,
// a directory it cannot list to its end and one nested too deep as they are,
// and goes on: they are reported among the entries left alone, and visit sees
// none of them. Nor does it see what lies in an entry it cannot open or in one
// nested too deep, or what a directory it cannot list to its end holds beyond
// the batches of names listed before the listing failed: those are visited,
// with what lies in them, as for any directory. An error of visit still ends
// the walk, and so does a directory root is opened at that cannot be opened or
// listed. visit takes nothing away.
func walkTreeGoingOn(root *os.Root, visit visitFunc) (Report, error) {
	return (&treeWalk{visit: visit, goesOn: true}).run(root)
}

func (w *treeWalk) run(root *os.Root) (Report, error) {
	dir, err := root.OpenFile(".", os.O_RDONLY|syscall.O_DIRECTORY, 0)
	if err != nil {
		return Report{}, errors.Wrap(err, "failed to open the directory")
	}
	defer dir.Close()

	var st unix.Stat_t
	if err := unix.Fstat(int(dir.Fd()), &st); err != nil {
		return Report{}, errors.Wrap(err, "failed to stat the directory")
	}

	top := &walkedPath{name: "."}

	if err := w.dir(dir, top); err != nil {
		return w.report, err
	}

	v, err := w.visit(int(dir.Fd()), &st, top)
	if err != nil {
		return w.report, err
	}

	if v.reason != "" {
		w.report.add(top, v.reason, false)
	}

	return w.report, nil
}

// dir visits the entries of the directory open as dir, named name, a batch of
// names at a time as it lists them, and takes away those visit says are not to
// stay once it has listed them all. On a walk that goes on, a directory below
// the top that cannot be listed to its end is reported, once the entries
// listed before have been visited, and dir returns errLeftAsItIs.
func (w *treeWalk) dir(dir *os.File, name *walkedPath) error {
	dirfd := int(dir.Fd())
	start := len(w.pending)

	for {
		children, err := listNames(dir, walkListBatch)

		for _, child := range children {
			if err := w.entry(dirfd, child, name.child(child)); err != nil {
				return err
			}
		}

		if errors.Is(err, io.EOF) {
			break
		}

		if err != nil {
			if w.goesOn && name.dir != nil {
				w.report.add(name, "it could not be listed to its end: "+err.Error(), false)

				return errLeftAsItIs
			}

			return errors.Wrapf(err, "failed to list %q", name)
		}
	}

	pending := w.pending[start:]
	w.pending = w.pending[:start]

	defer clear(pending)

	for _, entry := range pending {
		if err := w.remove(dirfd, entry); err != nil {
			return err
		}
	}

	return nil
}

func (w *treeWalk) entry(dirfd int, child string, name *walkedPath) error {
	fd, st, reason, err := openEntry(dirfd, child)

	switch {
	// Taken away meanwhile: there is nothing left to change.
	case errors.Is(err, unix.ENOENT):
		return nil
	case err != nil && w.goesOn:
		w.report.add(name, "it could not be opened: "+err.Error(), false)

		return nil
	case err != nil:
		return errors.Wrapf(err, "failed to open %q", name)
	case reason != "":
		w.report.add(name, reason, false)

		return nil
	}

	if st.Mode&unix.S_IFMT == unix.S_IFDIR {
		sub := os.NewFile(uintptr(fd), child)
		defer sub.Close()

		if name.depth >= maxWalkDepth {
			if w.goesOn {
				w.report.add(name, errTooDeep.Error(), false)

				return nil
			}

			return errors.WithMessagef(errTooDeep, "directory %q", name)
		}

		if err := w.dir(sub, name); err != nil {
			if errors.Is(err, errLeftAsItIs) {
				return nil
			}

			return err
		}
	} else {
		defer unix.Close(fd)
	}

	v, err := w.visit(fd, &st, name)

	switch {
	case err != nil:
		return err
	case v.remove:
		return w.removeLater(name, &st, v.reason)
	case v.reason != "":
		w.report.add(name, v.reason, false)
	}

	return nil
}

// removeLater has the entry st describes, named name, taken away for reason
// once the directory that holds it has been listed to the end, see
// treeWalk.dir. A walk that would have more entries than maxPendingRemovals to
// take away fails.
func (w *treeWalk) removeLater(name *walkedPath, st *unix.Stat_t, reason string) error {
	if len(w.pending) == maxPendingRemovals {
		return errors.Errorf(
			"%q is not to stay, and %d other entries in the directories that hold it wait to be removed: %s",
			name, maxPendingRemovals, reason,
		)
	}

	w.pending = append(w.pending, pendingRemoval{
		name: name, id: idOfStat(st), kind: modeOf(st) & unix.S_IFMT, reason: reason,
	})

	return nil
}

// remove takes the entry away from the tree by its name in the directory at
// dirfd, and reports it. A name that no longer stands for that entry is left
// as it is: the entry is not taken away then, and is reported as replaced.
func (w *treeWalk) remove(dirfd int, entry pendingRemoval) error {
	var named unix.Stat_t

	err := fstatat(dirfd, entry.name.name, &named)
	if errors.Is(err, unix.ENOENT) {
		return nil
	}

	if err != nil {
		return errors.Wrapf(err, "failed to look at %q again before it is removed", entry.name)
	}

	if idOfStat(&named) != entry.id || modeOf(&named)&unix.S_IFMT != entry.kind {
		w.report.add(entry.name, reasonReplaced, false)

		return nil
	}

	if err := unlinkat(dirfd, entry.name.name); err != nil && !errors.Is(err, unix.ENOENT) {
		return errors.Wrapf(err, "failed to remove %q, which is not to stay: %s", entry.name, entry.reason)
	}

	w.report.add(entry.name, entry.reason, true)

	return nil
}

// add counts an entry, and keeps it while the report names fewer than
// MaxReported.
func (r *Report) add(name fmt.Stringer, reason string, removed bool) {
	r.Count++

	if len(r.Skipped) < MaxReported {
		r.Skipped = append(r.Skipped, Skipped{Name: name.String(), Reason: reason, Removed: removed})
	}
}

// openEntry opens child, an entry of the directory at dirfd, without following
// it and without what opening it would set off: a FIFO is not waited on, a
// device is not opened at all. The entry is looked at first to tell how to
// open it, and what was opened has to be what was looked at. An entry replaced
// in between, one whose open fails for what stands under its name now or that
// is not what was opened, is no error: reasonReplaced tells of it.
func openEntry(dirfd int, child string) (int, unix.Stat_t, string, error) {
	var seen unix.Stat_t
	if err := fstatat(dirfd, child, &seen); err != nil {
		return -1, seen, "", err
	}

	if lookedAt != nil {
		lookedAt(child)
	}

	var (
		fd  int
		err error
	)

	switch seen.Mode & unix.S_IFMT {
	case unix.S_IFDIR:
		fd, err = openat(dirfd, child, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW)
	case unix.S_IFREG, unix.S_IFIFO:
		fd, err = openat(dirfd, child, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_NOCTTY)
	case unix.S_IFLNK, unix.S_IFSOCK:
		var reason string
		if fd, reason, err = openLink(dirfd, child, modeOf(&seen)&unix.S_IFMT); reason != "" {
			return -1, seen, reason, nil
		}
	default:
		return -1, seen, reasonDevice, nil
	}

	if err != nil {
		// A link or a file put in place of a directory, or a link in place of
		// a file: something else than what was looked at.
		if errors.Is(err, unix.ELOOP) || errors.Is(err, unix.ENOTDIR) {
			return -1, seen, reasonReplaced, nil
		}

		return -1, seen, "", err
	}

	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		_ = unix.Close(fd)

		return -1, st, "", errors.Wrap(err, "failed to stat it")
	}

	if st.Mode&unix.S_IFMT != seen.Mode&unix.S_IFMT || st.Ino != seen.Ino || st.Dev != seen.Dev {
		_ = unix.Close(fd)

		return -1, st, reasonReplaced, nil
	}

	return fd, st, "", nil
}

// hardLinkedTo reports whether st is a file with more than one name that does
// not belong to uid. A directory has a name in each of its entries.
func hardLinkedTo(st *unix.Stat_t, uid int) bool {
	return st.Mode&unix.S_IFMT != unix.S_IFDIR && st.Nlink > 1 && (uid < 0 || int64(st.Uid) != int64(uid))
}

// leftAlone returns why the entry st is not given to uid, see Handover, or
// nothing when it is.
func (h Handover) leftAlone(st *unix.Stat_t, uid int) string {
	if hardLinkedTo(st, uid) {
		return reasonHardLinked
	}

	if h.HardLinksProtected || int64(st.Uid) == int64(uid) || h.Written.holds(idOfStat(st)) {
		return ""
	}

	switch modeOf(st) & unix.S_IFMT {
	case unix.S_IFDIR, unix.S_IFLNK:
		return ""
	default:
		return reasonNotWritten
	}
}

// fileID tells a file apart from every other one of the node while it exists.
type fileID struct {
	dev, ino uint64
}

// holds reports whether the file id is one noted by Add. A nil Written holds
// none.
func (w *Written) holds(id fileID) bool {
	if w == nil {
		return false
	}

	w.mu.Lock()
	defer w.mu.Unlock()

	_, ok := w.files[id]

	return ok
}

// idOf returns what tells the file info is of apart, see fileID.
func idOf(info os.FileInfo) (fileID, bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fileID{}, false
	}

	return fileID{dev: uint64(st.Dev), ino: st.Ino}, true //nolint:unconvert // Dev is an int32 on darwin
}

func idOfStat(st *unix.Stat_t) fileID {
	return fileID{dev: uint64(st.Dev), ino: st.Ino} //nolint:unconvert // Dev is an int32 on darwin
}

func chownTree(root *os.Root, uid, gid int, handover Handover) (Report, error) {
	return walkTree(root, func(fd int, st *unix.Stat_t, name *walkedPath) (verdict, error) {
		if reason := handover.leftAlone(st, uid); reason != "" {
			privilege, err := privilegeOf(fd, st)
			if err != nil {
				return verdict{}, errors.WithMessagef(err, "failed to look at %q", name)
			}

			if privilege != "" {
				return verdict{reason: removedReason(privilege, reason), remove: true}, nil
			}

			return verdict{reason: reason}, nil
		}

		if err := fchown(fd, uid, gid); err != nil {
			return verdict{}, errors.Wrapf(err, "failed to change the owner of %q", name)
		}

		return verdict{}, nil
	})
}

// privilegeOf tells what the regular file st describes, open at fd, runs with
// beyond the rights of whoever runs it: the user it belongs to, when it is
// set-user-ID, its group, when it is set-group-ID and its group may run it,
// and capabilities, when it carries some. Nothing is told of any other entry.
func privilegeOf(fd int, st *unix.Stat_t) (string, error) {
	mode := modeOf(st)
	if mode&unix.S_IFMT != unix.S_IFREG {
		return "", nil
	}

	switch {
	case mode&unix.S_ISUID != 0:
		return "it is set-user-ID", nil
	case mode&(unix.S_ISGID|unix.S_IXGRP) == unix.S_ISGID|unix.S_IXGRP:
		return "it is set-group-ID", nil
	}

	capabilities, err := hasCapabilities(fd)
	if err != nil {
		return "", err
	}

	if capabilities {
		return "it has file capabilities", nil
	}

	return "", nil
}

// removedReason says why a file the hand-over would leave as it is, for kept,
// was taken away instead: it runs with privilege.
func removedReason(privilege, kept string) string {
	return privilege + " and is not given away, as " + kept +
		". The directory it lies in goes to the user, who could run it: only this name of it is removed"
}

// groupShareTree shares the tree root is opened at with the group gid, see
// ApplyGroupSharedRecursiveInRoot. Every user of the group can write to the
// tree: the walk goes on past what it cannot go through, see walkTreeGoingOn.
func groupShareTree(root *os.Root, gid int) (Report, error) {
	return walkTreeGoingOn(root, func(fd int, st *unix.Stat_t, name *walkedPath) (verdict, error) {
		if hardLinkedTo(st, -1) {
			return verdict{reason: reasonHardLinked}, nil
		}

		var mode uint32

		switch st.Mode & unix.S_IFMT {
		case unix.S_IFDIR:
			mode = modeOf(st)&0o7777 | unix.S_ISGID | 0o070
		case unix.S_IFREG, unix.S_IFIFO:
			// Whoever may write to a file must not have it run as someone else.
			mode = modeOf(st)&0o777 | 0o060
		}

		if mode != 0 {
			if err := unix.Fchmod(fd, mode); err != nil {
				return verdict{}, errors.Wrapf(err, "failed to change the mode of %q", name)
			}
		}

		if err := fchown(fd, -1, gid); err != nil {
			return verdict{}, errors.Wrapf(err, "failed to change the group of %q", name)
		}

		return verdict{}, nil
	})
}

// chownInRoot gives the entry rel of root the owner, the way chownTree does for
// every entry of a tree the caller wrote nothing into. An entry chownTree
// leaves as it is fails here.
func chownInRoot(root *os.Root, rel string, uid, gid int) error {
	rel = path.Clean(rel)

	child := path.Base(rel)
	if child == ".." {
		return errors.Errorf("%q leads out of the root", rel)
	}

	dir, err := root.OpenFile(path.Dir(rel), os.O_RDONLY|syscall.O_DIRECTORY, 0)
	if err != nil {
		return errors.Wrapf(err, "failed to open the directory of %q", rel)
	}
	defer dir.Close()

	fd, st, reason, err := openEntry(int(dir.Fd()), child)
	if err != nil {
		return errors.WithMessagef(err, "failed to open %q", rel)
	}

	if reason != "" {
		return errors.Errorf("the owner of %q is left as it is: %s", rel, reason)
	}
	defer unix.Close(fd)

	if reason := (Handover{HardLinksProtected: HardLinksProtected()}).leftAlone(&st, uid); reason != "" {
		return errors.Errorf("the owner of %q is left as it is: %s", rel, reason)
	}

	return errors.Wrapf(fchown(fd, uid, gid), "failed to change the owner of %q", rel)
}

func chownFile(f *os.File, uid, gid int) error {
	return errors.Wrapf(f.Chown(uid, gid), "failed to change the owner of %q", f.Name())
}

func fstatat(dirfd int, name string, st *unix.Stat_t) error {
	for {
		err := unix.Fstatat(dirfd, name, st, unix.AT_SYMLINK_NOFOLLOW)
		if !errors.Is(err, unix.EINTR) {
			return err
		}
	}
}

// openat opens name relative to dirfd, close-on-exec. An open interrupted by a
// signal is tried again, as the os package does.
func openat(dirfd int, name string, flags int) (int, error) {
	for {
		fd, err := unix.Openat(dirfd, name, flags|unix.O_CLOEXEC, 0)
		if !errors.Is(err, unix.EINTR) {
			return fd, err
		}
	}
}

func unlinkat(dirfd int, name string) error {
	for {
		err := unix.Unlinkat(dirfd, name, 0)
		if !errors.Is(err, unix.EINTR) {
			return err
		}
	}
}
