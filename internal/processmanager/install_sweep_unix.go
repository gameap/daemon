//go:build linux || darwin

package processmanager

import (
	"crypto/rand"
	"io"
	"os"

	"github.com/pkg/errors"
	"golang.org/x/sys/unix"
)

// maxSweepDepth bounds how deep the sweep descends: it holds directories open
// on every level, and the descriptors of the daemon are not the tree's to use
// up. A directory on that level is removed with everything below it, see
// removeTree.
const maxSweepDepth = 1024

// sweepListBatch bounds the names the sweep lists of a directory at once: a
// directory may hold any number, and the sweep keeps a batch on every level
// it is down.
const sweepListBatch = 32

// removeDirFlags open a directory removeTree empties. A symlink that stands in
// its place is not followed.
const removeDirFlags = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC

// maxMoveUpAttempts bounds the names a directory removeTree moves up is tried
// under, see moveUp.
const maxMoveUpAttempts = 8

var (
	errSweepTooDeep   = errors.New("the tree is nested too deep, the directory is removed with all it held")
	errTreeNotEmptied = errors.New("the directory could not be emptied")
	errNoNameToMoveUp = errors.New("found no free name to move the directory up under")
)

// sweepInstalledTree walks the server directory an installation container
// wrote into, and leaves it fit for the game server user: set-user-ID and
// set-group-ID bits are cleared and file capabilities removed, device nodes
// are removed, and with handOver set every entry is handed over to uid:gid.
// See planSweep for entries with more than one name, and sweepConfinedTree
// for a container that could make entries of one user alone.
//
// The tree belongs to the tenant, who can rename and replace entries while
// the walk goes on, and the walk changes them with the privileges of the
// daemon. It therefore follows no symlink and changes no entry by name: each
// one is held by a descriptor that refers to it alone, inspected through it
// and changed through it. A name swapped for something else is not followed to
// what it names now. Only a removal goes by name, and it takes nothing but that
// name from a directory of the tree.
//
// Holding entries keeps no one from moving them: a directory renamed, or
// exchanged with a symlink, just as the walk reaches it is passed over with
// all it holds. For a container that ran as root, and could leave set-user-ID
// files of root, the installation locks the server directory to root, see
// sweepLockedTree.
//
// The walk goes on past an entry it fails on, so that one stubborn entry
// leaves no part of the tree unchecked, and reports the failures at the end.
func sweepInstalledTree(serverDir *os.Root, uid, gid string, handOver bool) (sweepReport, error) {
	owner, err := parseFileOwner(uid, gid)
	if err != nil {
		return sweepReport{}, err
	}

	return sweepTree(serverDir, owner, handOver, maxSweepDepth)
}

// sweepConfinedTree is sweepInstalledTree, handing every entry over, for a
// server directory an installation container wrote into as containerUID, a
// user of the node other than root, with every capability dropped, on a node
// that does not protect hard links, see containerInstall.sweep. Such a
// container makes no entry of another user: an entry other than a directory
// of any other user than containerUID and uid was there before it ran, and
// keeps its owner, see sweepRule.foreign.
func sweepConfinedTree(serverDir *os.Root, uid, gid string, containerUID int) (sweepReport, error) {
	owner, err := parseFileOwner(uid, gid)
	if err != nil {
		return sweepReport{}, err
	}

	rule := sweepRule{owner: owner, handOver: true, confined: true, containerUID: containerUID}
	s := &treeSweeper{rule: rule, maxDepth: maxSweepDepth}

	return s.sweep(serverDir)
}

// sweepLockedTree is sweepInstalledTree, handing every entry over, for a server
// directory the installation locked to root, see containerInstall.lockServerDir.
// The server directory itself is left as it is, to be given back once the sweep
// is over: the sweep hands a directory over before it walks what it holds, and
// the game server user, as the owner of the server directory, could rename
// what the sweep has yet to reach.
//
// What it holds is what root left there, in a container or as the daemon, and
// may belong to any user: only an entry with more than one name keeps its
// owner.
func sweepLockedTree(serverDir *os.Root, uid, gid string) (sweepReport, error) {
	owner, err := parseFileOwner(uid, gid)
	if err != nil {
		return sweepReport{}, err
	}

	s := &treeSweeper{rule: sweepRule{owner: owner, handOver: true}, leaveTop: true, maxDepth: maxSweepDepth}

	return s.sweep(serverDir)
}

// sweepTree is sweepInstalledTree that descends maxDepth levels at most. A
// directory on that level is removed with everything below it, see tooDeep.
func sweepTree(serverDir *os.Root, owner fileOwner, handOver bool, maxDepth int) (sweepReport, error) {
	s := &treeSweeper{rule: sweepRule{owner: owner, handOver: handOver}, maxDepth: maxDepth}

	return s.sweep(serverDir)
}

type treeSweeper struct {
	rule sweepRule
	// leaveTop leaves the server directory itself as it is, see
	// sweepLockedTree.
	leaveTop bool
	maxDepth int
	report   sweepReport
	firstErr error
}

func (s *treeSweeper) sweep(serverDir *os.Root) (sweepReport, error) {
	top, err := serverDir.Open(".")
	if err != nil {
		return sweepReport{}, errors.Wrap(err, "failed to open the server directory")
	}
	defer top.Close()

	s.report = sweepReport{swept: true}
	s.entry(int(top.Fd()), ".", sweptTop(), 0)

	return s.report, s.err()
}

func (s *treeSweeper) fail(rel *sweptPath, err error) {
	s.report.failed.add(rel)

	if s.firstErr == nil {
		s.firstErr = errors.WithMessage(err, rel.String())
	}
}

func (s *treeSweeper) err() error {
	if s.firstErr == nil {
		return nil
	}

	return errors.WithMessagef(s.firstErr, "%d entries could not be checked, the first is", s.report.failed.count)
}

// entry sweeps name, an entry of the directory dirfd is open at, and rel is its
// path in the tree.
func (s *treeSweeper) entry(dirfd int, name string, rel *sweptPath, depth int) {
	var st unix.Stat_t
	if err := unix.Fstatat(dirfd, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		if !errors.Is(err, unix.ENOENT) {
			s.fail(rel, errors.Wrap(err, "failed to stat"))
		}

		return
	}

	named := statEntry(&st, false)

	// A device node is not opened, as that would run its driver.
	if named.kind == entryDevice {
		s.remove(dirfd, name, rel, &s.report.devicesRemoved)

		return
	}

	holdAnyway := named.kind == entryDir || (capabilitiesSupported && named.kind == entryRegular)
	if !holdAnyway && !planSweep(named, s.rule).needed() {
		return
	}

	fd, err := holdEntry(dirfd, name)
	if err != nil {
		switch {
		case errors.Is(err, unix.ENOENT):
		case errors.Is(err, unix.ENXIO), errors.Is(err, unix.EOPNOTSUPP):
			s.report.notHeld.add(rel)
		default:
			s.fail(rel, errors.Wrap(err, "failed to open"))
		}

		return
	}
	defer unix.Close(fd)

	s.held(dirfd, fd, name, rel, depth)
}

// held sweeps the entry fd holds, which stood under name in dirfd.
func (s *treeSweeper) held(dirfd, fd int, name string, rel *sweptPath, depth int) {
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		s.fail(rel, errors.Wrap(err, "failed to stat"))

		return
	}

	capabilities := false

	if capabilitiesSupported && statMode(&st)&unix.S_IFMT == unix.S_IFREG {
		var err error
		if capabilities, err = hasCapabilities(fd); err != nil {
			s.fail(rel, err)

			return
		}
	}

	e := statEntry(&st, capabilities)
	action := planSweep(e, s.rule)

	switch {
	case action.remove && e.kind == entryDevice:
		s.remove(dirfd, name, rel, &s.report.devicesRemoved)

		return
	case action.remove:
		s.remove(dirfd, name, rel, s.report.foreignRemoved(e))

		return
	case action.keep:
		s.report.foreignKept(e).add(rel)

		return
	}

	if e.kind == entryDir && depth >= s.maxDepth {
		s.tooDeep(dirfd, fd, name, rel)

		return
	}

	if depth > 0 || !s.leaveTop {
		s.change(fd, rel, e, statMode(&st), action)
	}

	// A directory that could not be changed is still descended into: what lies
	// below it is no less to be checked.
	if e.kind == entryDir {
		s.descend(fd, rel, depth)
	}
}

// tooDeep removes name, the directory fd holds in dirfd, with everything below
// it, and fails the sweep. Nothing below it is checked, and nothing unchecked
// may stay: a root installation container may have left a set-user-ID file
// there, and no permission keeps the tenant from it, as the file manager of
// the daemon reaches any depth with the privileges of the daemon. Locking the
// directory would not help for the same reason.
func (s *treeSweeper) tooDeep(dirfd, fd int, name string, rel *sweptPath) {
	if err := removeTree(dirfd, fd, name); err != nil {
		s.fail(rel, errors.WithMessage(err, "the tree is nested too deep, and the directory could not be removed"))

		return
	}

	s.report.tooDeep.add(rel)
	s.fail(rel, errSweepTooDeep)
}

// removeTree removes name, the directory fd holds in dirfd, with everything
// below it. However deep and wide the tree is, it holds a few descriptors and
// a few names at a time: instead of going down, it flattens the tree, moving
// the directories it finds one level down up into the directory it removes,
// see emptyTree. It follows no symlink, and opens no entry but a directory.
func removeTree(dirfd, fd int, name string) error {
	top, err := unix.Openat(fd, ".", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return errors.Wrap(err, "failed to open the directory")
	}

	defer func() { _ = unix.Close(top) }()

	if err = emptyTree(top); err != nil {
		return err
	}

	if err = unix.Unlinkat(dirfd, name, unix.AT_REMOVEDIR); err != nil && !errors.Is(err, unix.ENOENT) {
		return errors.Wrap(err, "failed to remove the directory")
	}

	return nil
}

// emptyTree removes everything below the directory top is open at. Each pass
// removes every entry top holds, a directory that holds something once what
// it holds is gone or moved up into top, see clearEntry. A directory nested n
// levels below top is in top after n passes at most. The removal takes from
// no directory but top and the ones it finds there, and moves into no other
// than top, wherever the tenant moves directories meanwhile.
func emptyTree(top int) error {
	for {
		found, changed := false, false

		err := eachDirName(top, func(_ int, name string) error {
			found = true

			cleared, err := clearEntry(top, name)
			changed = changed || cleared

			return err
		})

		switch {
		case err != nil:
			return err
		case !found:
			return nil
		case !changed:
			return errTreeNotEmptied
		}
	}
}

// clearEntry removes name from top, as it stands: a symlink put in place of a
// directory is not followed. A directory that holds something is flattened
// first, see flattenDir. It reports whether anything changed.
func clearEntry(top int, name string) (bool, error) {
	err := unix.Unlinkat(top, name, unix.AT_REMOVEDIR)

	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, unix.ENOENT):
		return false, nil
	case errors.Is(err, unix.ENOTDIR):
		return true, removeEntry(top, name)
	case !errors.Is(err, unix.ENOTEMPTY) && !errors.Is(err, unix.EEXIST):
		return false, errors.Wrapf(err, "failed to remove the directory %s", name)
	}

	dir, err := unix.Openat(top, name, removeDirFlags, 0)

	switch {
	case errors.Is(err, unix.ENOENT):
		return false, nil
	case errors.Is(err, unix.ENOTDIR), errors.Is(err, unix.ELOOP):
		return true, removeEntry(top, name)
	case err != nil:
		return false, errors.Wrapf(err, "failed to open the directory %s", name)
	}

	defer func() { _ = unix.Close(dir) }()

	changed, err := flattenDir(dir, top)
	if err != nil {
		return changed, err
	}

	err = unix.Unlinkat(top, name, unix.AT_REMOVEDIR)

	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, unix.ENOENT), errors.Is(err, unix.ENOTEMPTY), errors.Is(err, unix.EEXIST):
		// What the directory still holds is left to the next pass.
		return changed, nil
	default:
		return changed, errors.Wrapf(err, "failed to remove the directory %s", name)
	}
}

// flattenDir moves the directories that the directory dir is open at holds up
// into top, and removes every other entry it holds. It reports whether it
// changed anything.
func flattenDir(dir, top int) (bool, error) {
	changed := false

	err := eachDirName(dir, func(_ int, name string) error {
		var st unix.Stat_t
		if err := unix.Fstatat(dir, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			if errors.Is(err, unix.ENOENT) {
				return nil
			}

			return errors.Wrapf(err, "failed to stat %s", name)
		}

		if statMode(&st)&unix.S_IFMT != unix.S_IFDIR {
			changed = true

			return removeEntry(dir, name)
		}

		moved, err := moveUp(dir, name, top)
		changed = changed || moved

		return err
	})

	return changed, err
}

// moveUp moves name, a directory in dir, into top under a name of its own. The
// name is random, so that the tenant cannot have an entry ready under it.
func moveUp(dir int, name string, top int) (bool, error) {
	for range maxMoveUpAttempts {
		err := unix.Renameat(dir, name, top, ".removed-"+rand.Text())

		switch {
		case err == nil:
			return true, nil
		case errors.Is(err, unix.ENOENT):
			return false, nil
		case errors.Is(err, unix.EEXIST), errors.Is(err, unix.ENOTEMPTY),
			errors.Is(err, unix.ENOTDIR), errors.Is(err, unix.EISDIR):
		default:
			return false, errors.Wrapf(err, "failed to move the directory %s up", name)
		}
	}

	return false, errors.Wrapf(errNoNameToMoveUp, "%s", name)
}

func removeEntry(dirfd int, name string) error {
	if err := unix.Unlinkat(dirfd, name, 0); err != nil && !errors.Is(err, unix.ENOENT) {
		return errors.Wrapf(err, "failed to remove %s", name)
	}

	return nil
}

// eachDirName calls each with every name the directory fd is open at lists,
// and the descriptor it lists them through, which is its own and leaves the
// offset of fd alone. It lists a few names at a time, as a directory may hold
// any number, and stops at the first error each returns.
func eachDirName(fd int, each func(dirfd int, name string) error) error {
	dirfd, err := unix.Openat(fd, ".", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return errors.Wrap(err, "failed to open the directory")
	}

	dir := os.NewFile(uintptr(dirfd), ".")
	defer dir.Close()

	for {
		names, err := dir.Readdirnames(sweepListBatch)

		for _, name := range names {
			if eachErr := each(dirfd, name); eachErr != nil {
				return eachErr
			}
		}

		switch {
		case errors.Is(err, io.EOF):
			return nil
		case err != nil:
			return errors.Wrap(err, "failed to list the directory")
		}
	}
}

// change applies action to the entry fd holds. The owner is changed even where
// the privileges could not be dropped: a file handed over to the game server
// user runs as that user at most.
func (s *treeSweeper) change(fd int, rel *sweptPath, e sweptEntry, mode uint32, action sweepAction) {
	if action.dropPrivileges {
		if err := dropPrivileges(fd, e, mode); err != nil {
			s.fail(rel, err)
		} else {
			s.report.privilegesDropped.add(rel)
		}
	}

	if action.chown {
		if err := chownHeld(fd, s.rule.owner.uid, s.rule.owner.gid); err != nil {
			s.fail(rel, errors.Wrap(err, "failed to change the owner"))
		} else {
			s.report.handedOver++
		}
	}
}

func dropPrivileges(fd int, e sweptEntry, mode uint32) error {
	if e.setID {
		if err := chmodHeld(fd, mode&0o7777&^(unix.S_ISUID|unix.S_ISGID)); err != nil {
			return errors.Wrap(err, "failed to clear the set-user-ID and set-group-ID bits")
		}
	}

	if e.capabilities {
		return dropCapabilities(fd)
	}

	return nil
}

// descend sweeps the entries of the directory fd holds.
func (s *treeSweeper) descend(fd int, rel *sweptPath, depth int) {
	err := eachDirName(fd, func(dirfd int, name string) error {
		s.entry(dirfd, name, rel.child(name), depth+1)

		return nil
	})
	if err != nil {
		s.fail(rel, err)
	}
}

// foreignRemoved is the list of a file the sweep removes as it may be a file
// of the node, see sweepRule.foreign, and foreignKept the one of an entry it
// leaves to its owner for that.
func (r *sweepReport) foreignRemoved(e sweptEntry) *sweptList {
	if e.nlink > 1 {
		return &r.sharedRemoved
	}

	return &r.otherRemoved
}

func (r *sweepReport) foreignKept(e sweptEntry) *sweptList {
	if e.nlink > 1 {
		return &r.sharedKept
	}

	return &r.otherKept
}

// remove unlinks name from dirfd and counts rel in removed.
func (s *treeSweeper) remove(dirfd int, name string, rel *sweptPath, removed *sweptList) {
	if err := unix.Unlinkat(dirfd, name, 0); err != nil {
		if !errors.Is(err, unix.ENOENT) {
			s.fail(rel, errors.Wrap(err, "failed to remove"))
		}

		return
	}

	removed.add(rel)
}

func statEntry(st *unix.Stat_t, capabilities bool) sweptEntry {
	mode := statMode(st)

	e := sweptEntry{
		uid:   int(st.Uid),
		gid:   int(st.Gid),
		nlink: widen(st.Nlink),
	}

	switch mode & unix.S_IFMT {
	case unix.S_IFREG:
		e.kind = entryRegular
		e.capabilities = capabilities
	case unix.S_IFDIR:
		e.kind = entryDir
	case unix.S_IFLNK:
		e.kind = entrySymlink
	case unix.S_IFCHR, unix.S_IFBLK:
		e.kind = entryDevice
	default:
		e.kind = entryOther
	}

	if e.kind == entryRegular || e.kind == entryDir {
		e.setID = mode&(unix.S_ISUID|unix.S_ISGID) != 0
	}

	return e
}

func statMode(st *unix.Stat_t) uint32 {
	return uint32(widen(st.Mode))
}

// widen converts a field of unix.Stat_t, whose type differs between systems
// and architectures.
func widen[T ~uint16 | ~uint32 | ~uint64 | ~int32](v T) uint64 {
	return uint64(v)
}
