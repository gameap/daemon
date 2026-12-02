package fsutil

import (
	"context"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/pkg/errors"
)

// parentDirPerm is the mode of the directories OpenDir creates on the way to
// the one it was asked for. They stay with the daemon and have to be passable
// for the user the game server runs as.
const parentDirPerm os.FileMode = 0o755

// maxDirDepth bounds how many directories above the work directory, or one the
// node keeps for itself, are compared with the one OpenDir opened. Each takes
// three characters of a path that has to stay below PATH_MAX.
const maxDirDepth = 128

// ErrNotOwnDir is returned by OpenDir for a directory a game server cannot be
// given as its own. The message is completed with the reason.
var ErrNotOwnDir = errors.New("refused as the directory of a game server")

// OpenDir opens the directory dir names below workDir as the root everything
// done inside it goes through. A directory that is not there yet is created
// with perm, and the directories leading to it with 0755.
//
// The files of a game server belong to its tenant, and so does, where the work
// directory is owned by the user the servers run as, the name the directory
// itself is known by. Whoever opens that directory by its path follows a
// symlink put in its place wherever it leads, and whatever the daemon does next
// with its own privileges — unpacking an archive, changing owners — is done to
// the tree the link names. OpenDir reaches the directory through the work
// directory instead, and through every boundary enclosing it, one directory fd
// at a time: a link on the way is followed only as far as it stays inside the
// directory it stands in. One that leads out of the work directory is refused,
// and so is one that leads nowhere. The error names such a link.
//
// A link in place of the directory itself is followed the same way: an operator
// may keep a game server elsewhere in the work directory and link it in. What
// it leads to has to be a directory the game server can be given as its own,
// see checkOwnDir, and a link that leads nowhere is refused: both fail with
// ErrNotOwnDir. dir has to name a directory below the work directory, never the
// work directory itself.
//
// A work directory that is not there is created first, with 0755.
//
// The directory is a boundary of its own, next to the ones opts name.
func OpenDir(workDir, dir string, perm os.FileMode, opts ...ConfineOption) (*os.Root, error) {
	rel, err := ownDirRel(dir)
	if err != nil {
		return nil, err
	}

	// The installation created the work directory along with the directory of
	// the server before it was confined to it, and a node set up without one
	// relies on that. The path is the operator's: whatever links it runs
	// through are the node's, not a tenant's.
	if err := os.MkdirAll(workDir, parentDirPerm); err != nil {
		return nil, errors.Wrapf(err, "failed to create the work directory %q", workDir)
	}

	return openOwnDir(workDir, dir, rel, opts, func(root *os.Root, rel string) error {
		return errors.Wrapf(makeDir(root, rel, perm), "failed to create directory %q", dir)
	})
}

// OpenOwnDir opens, the way OpenDir does, the directory of a game server that
// has to be there already. Nothing is created, the work directory included: a
// directory that is not there fails with an error os.ErrNotExist matches. It
// is meant for what is done to a game server as it stands, removing it among
// them, see RemoveOwnDir.
func OpenOwnDir(workDir, dir string, opts ...ConfineOption) (*os.Root, error) {
	rel, err := ownDirRel(dir)
	if err != nil {
		return nil, err
	}

	return openOwnDir(workDir, dir, rel, opts, nil)
}

// RemoveOwnDir removes the directory of a game server that OpenOwnDir opened as
// root, with everything in it, and closes root.
//
// What the directory holds is removed through root: it is the directory that
// was opened and checked, whatever its name leads to by now, and a symlink in
// it is removed as such, never followed. It is emptied only while its name
// stands for it rather than for a symlink to it: removing a game server takes
// such a link away, see RemoveOwnDirLink, never what it leads to. The directory
// itself is removed from the one holding it once it is empty, placed the way
// opts have it, and only while its name still stands for the directory that
// was emptied: whatever a tenant puts under the name meanwhile is left as it
// is.
//
// The directory is emptied the way RemoveAll takes a tree away, and ctx stops
// it the same way: once ctx is done, RemoveOwnDir fails with its error, and
// what was not reached yet stays. On Windows, ctx stops it between two of the
// entries the directory itself holds.
func RemoveOwnDir(ctx context.Context, workDir, dir string, root *os.Root, opts ...ConfineOption) error {
	placed, err := NewConfiner(workDir, opts...).Resolve(dir, TargetEntry)
	if err != nil {
		_ = root.Close()

		return explainLink(workDir, dir, errors.WithMessagef(err, "failed to place directory %q", dir))
	}
	defer placed.Close()

	if err := namedAs(placed, root); err != nil {
		_ = root.Close()

		return errors.WithMessagef(err, "directory %q was not emptied", dir)
	}

	emptied, err := emptyDir(ctx, root)

	// Before the directory itself is removed: Windows does not remove a
	// directory that is still open.
	_ = root.Close()

	if err != nil {
		return errors.WithMessagef(err, "failed to empty directory %q", dir)
	}

	return removeEmptied(placed, dir, emptied)
}

// removeEmptied removes the entry placed, under which dir stood when it was
// emptied, only while it still stands for that directory.
func removeEmptied(placed *Confined, dir string, emptied os.FileInfo) error {
	named, err := placed.Root.Lstat(placed.Rel)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}

	if err != nil {
		return errors.Wrapf(err, "failed to look at directory %q", dir)
	}

	if !named.IsDir() || !os.SameFile(named, emptied) {
		return errors.Errorf(
			"directory %q was replaced while it was being removed, what stands under its name now is left as it is", dir,
		)
	}

	return errors.Wrapf(placed.Root.Remove(placed.Rel), "failed to remove directory %q", dir)
}

// namedAs makes sure the entry placed stands for the directory root is opened
// at itself, not for a symlink to it.
func namedAs(placed *Confined, root *os.Root) error {
	opened, err := root.Stat(".")
	if err != nil {
		return errors.Wrap(err, "failed to stat the directory")
	}

	named, err := placed.Root.Lstat(placed.Rel)
	if err != nil {
		return errors.Wrap(err, "failed to look at the name of the directory")
	}

	if !named.IsDir() || !os.SameFile(named, opened) {
		return errors.New("its name no longer stands for it, a symlink or another directory has taken its place")
	}

	return nil
}

// OwnDirLink reports a symlink standing in place of the directory of a game
// server that leads to a directory the way OpenOwnDir follows it, inside the
// work directory, and what it leads to as it is written. Such a link is how an
// operator keeps a game server elsewhere in the work directory: removing the
// game server takes the link away, see RemoveOwnDirLink, and keeps what it
// leads to.
//
// A link that leads out of the work directory or nowhere is not reported:
// OpenOwnDir refuses it, and names it. Neither is a link the node configures
// for itself, the steamcmd or the tools directory (see WithReservedDirs):
// OpenOwnDir refuses what it leads to as a directory of the node.
func OwnDirLink(workDir, dir string, opts ...ConfineOption) (string, bool) {
	confiner := NewConfiner(workDir, opts...)

	placed, err := confiner.Resolve(dir, TargetEntry)
	if err != nil {
		return "", false
	}
	defer placed.Close()

	link, err := placed.Root.Lstat(placed.Rel)
	if err != nil || link.Mode()&os.ModeSymlink == 0 {
		return "", false
	}

	if info, err := placed.Root.Stat(placed.Rel); err != nil || !info.IsDir() {
		return "", false
	}

	for _, reserved := range confiner.reserved {
		if info, err := os.Lstat(filepath.Clean(reserved.path)); err == nil && os.SameFile(info, link) {
			return "", false
		}
	}

	target, err := placed.Root.Readlink(placed.Rel)
	if err != nil {
		target = "?"
	}

	return target, true
}

// RemoveOwnDirLink removes the symlink OwnDirLink reported as such, never
// following it, and only while it is still a symlink: whatever a tenant puts
// under the name meanwhile is left as it is.
func RemoveOwnDirLink(workDir, dir string, opts ...ConfineOption) error {
	placed, err := NewConfiner(workDir, opts...).Resolve(dir, TargetEntry)
	if err != nil {
		return explainLink(workDir, dir, errors.WithMessagef(err, "failed to place directory %q", dir))
	}
	defer placed.Close()

	link, err := placed.Root.Lstat(placed.Rel)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}

	if err != nil {
		return errors.Wrapf(err, "failed to look at directory %q", dir)
	}

	if link.Mode()&os.ModeSymlink == 0 {
		return errors.Errorf(
			"symlink %q was replaced while it was being removed, what stands under its name now is left as it is", dir,
		)
	}

	return errors.Wrapf(placed.Root.Remove(placed.Rel), "failed to remove symlink %q", dir)
}

// emptyDir removes everything the directory root is opened at holds, see
// removeEntries, and returns what the directory is. The tenant can put as many
// entries into the directory, and as deep, as its disk holds.
func emptyDir(ctx context.Context, root *os.Root) (os.FileInfo, error) {
	info, err := root.Stat(".")
	if err != nil {
		return nil, errors.Wrap(err, "failed to stat the directory")
	}

	if err := removeEntries(ctx, root); err != nil {
		return nil, err
	}

	return info, nil
}

// OpenExistingDir opens, the way OpenDir does, a directory that has to be
// there already. It is meant for a directory of the node rather than one of a
// game server, and the refusals of checkOwnDir do not apply: it may be the work
// directory itself, or what any symlink in its place leads to inside the work
// directory.
func OpenExistingDir(workDir, dir string, opts ...ConfineOption) (*os.Root, error) {
	return openDir(workDir, dir, opts, nil)
}

// ownDirRel returns dir relative to the work directory, refusing the work
// directory itself.
func ownDirRel(dir string) (string, error) {
	rel, err := RootRel(dir)
	if err != nil {
		return "", err
	}

	// The work directory holds every game server, and what is done inside the
	// directory opened here is done to all of them: a game server whose
	// directory is not set has none, not the work directory.
	if rel == "." {
		return "", errors.WithMessagef(ErrNotOwnDir, "directory %q names the work directory itself", dir)
	}

	return rel, nil
}

// openOwnDir opens dir, rel relative to the work directory, and makes sure it
// can be the directory of a game server.
func openOwnDir(
	workDir, dir, rel string, opts []ConfineOption, prepare func(root *os.Root, rel string) error,
) (*os.Root, error) {
	root, err := openDir(workDir, dir, opts, prepare)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			if refused := danglingInPlace(workDir, dir, rel); refused != nil {
				return nil, refused
			}
		}

		return nil, err
	}

	if err := checkOwnDir(workDir, rel, root, opts); err != nil {
		_ = root.Close()

		return nil, errors.WithMessagef(err, "directory %q", dir)
	}

	return root, nil
}

// danglingInPlace refuses, naming it, a symlink that stands in place of the
// directory and leads nowhere, for which opening dir failed as for a directory
// that is not there. Such a directory is not missing: a removal that takes it
// for one leaves the link behind, and an installation cannot create the
// directory in its place. The error does not match os.ErrNotExist.
//
// A directory on the way that is not there, a link to nowhere among them,
// still fails as missing: nothing of the game server is there.
func danglingInPlace(workDir, dir, rel string) error {
	work, err := openRootAt(workDir)
	if err != nil {
		return nil
	}
	defer work.Close()

	named, err := work.Lstat(rel)
	// Windows reports a junction as irregular rather than as a symlink.
	if err != nil || named.Mode()&(os.ModeSymlink|os.ModeIrregular) == 0 {
		return nil
	}

	target, err := work.Readlink(rel)
	if err != nil {
		target = "?"
	}

	return errors.WithMessagef(
		ErrNotOwnDir,
		"directory %q: symlink %q -> %q stands in its place and leads nowhere",
		dir, filepath.Join(workDir, filepath.FromSlash(rel)), target,
	)
}

// openDir places dir and opens the root standing in it. prepare, when given,
// is called for a directory the placement did not open, with the root
// enclosing it.
func openDir(
	workDir, dir string, opts []ConfineOption, prepare func(root *os.Root, rel string) error,
) (*os.Root, error) {
	confiner := NewConfiner(workDir, append(slices.Clip(opts), WithRoot(dir))...)

	placed, err := confiner.Resolve(dir, TargetTree)
	if err != nil {
		return nil, explainLink(workDir, dir, err)
	}

	if placed.Rel == "." {
		return placed.Root, nil
	}
	defer placed.Close()

	if prepare != nil {
		if err := prepare(placed.Root, placed.Rel); err != nil {
			return nil, explainLink(workDir, dir, err)
		}
	}

	// Whatever stands under the name by now may be the tenant's: a FIFO there
	// is refused rather than waited on, see openRootIn.
	root, err := openRootIn(placed.Root, placed.Rel)
	if err != nil {
		return nil, explainLink(workDir, dir, errors.Wrapf(err, "failed to open directory %q", dir))
	}

	return root, nil
}

// explainLink names, in front of err, the symlink that kept dir from being
// reached inside the work directory, if there is one. An operator who keeps
// the game servers on another disk and links them in learns what to change.
//
// A bind mount is advised on Linux alone, which has them and namei, and only
// where nobody but root can write to a directory on the way: mount follows a
// symlink in place of the mount point, or of a directory on the way to it,
// and whoever can put one there would have the tree mounted over a directory
// of the node.
func explainLink(workDir, dir string, err error) error {
	rel, relErr := RootRel(dir)
	if relErr != nil {
		return err
	}

	link, target, found := unfollowedLink(workDir, rel)
	if !found {
		return err
	}

	advice := "Give the directory its real path inside the work directory"
	if runtime.GOOS == "linux" {
		advice += ", or mount it there with a bind mount where every directory on the way to it is root's and " +
			"only root can write to it, as namei -l shows: mount follows a symlink in its place or on the way"
	}

	return errors.WithMessagef(
		err,
		"symlink %q -> %q is not followed: a symlink is followed only as a relative path that stays inside "+
			"the work directory %q. %s",
		filepath.Join(workDir, filepath.FromSlash(link)), target, workDir, advice,
	)
}

// unfollowedLink looks for the first symlink on the way to rel, rel itself
// included, that an os.Root opened at workDir does not follow: one that leads
// out of the work directory or is absolute. It returns the link, relative to
// the work directory, and what it leads to.
func unfollowedLink(workDir, rel string) (link, target string, found bool) {
	work, err := openRootAt(workDir)
	if err != nil {
		return "", "", false
	}
	defer work.Close()

	link, target, _, found = linkNotFollowed(work, rel, false)

	return link, target, found
}

// linkNotFollowed looks for the first symlink on the way to rel, rel itself
// included, that root does not follow: one that leads out of the root or is
// absolute, and with dangling also one that leads nowhere. It returns the link,
// relative to the root, what it leads to as it is written ("?" when that
// cannot be read), and why it is not followed.
func linkNotFollowed(root *os.Root, rel string, dangling bool) (link, target string, reason error, found bool) {
	passed := "."

	for _, name := range strings.Split(rel, "/") {
		passed = path.Join(passed, name)

		info, err := root.Lstat(passed)
		if err != nil {
			return "", "", nil, false
		}

		// Windows reports a junction as irregular rather than as a symlink.
		if info.Mode()&(os.ModeSymlink|os.ModeIrregular) == 0 {
			continue
		}

		_, reason = root.Stat(passed)
		if reason == nil || (!dangling && errors.Is(reason, os.ErrNotExist)) {
			continue
		}

		target, err = root.Readlink(passed)
		if err != nil {
			target = "?"
		}

		return passed, target, reason, true
	}

	return "", "", nil, false
}

// checkOwnDir makes sure that root, opened at rel below workDir, stands in a
// directory a game server can be given as its own.
//
// The placement follows a symlink in the last component of rel as long as it
// stays inside the work directory. Whoever can put one in place of the
// directory of a game server can lead the installation to any directory the
// work directory holds, though: the steamcmd or the tools directory, the
// directory of another game server or the one they all lie in. The
// installation unpacks into that tree with the privileges of the daemon and
// ends by handing it to the game server user. What the name leads to is
// therefore looked at once the directory is open: it has to be the directory
// opened, not one put there in between, and it is held against the
// directories the node keeps for other purposes.
//
// A directory reached without a link may still be one the node has under
// another name, by a mount or by the operator's configuration, and is held
// against them the same way. They are compared as directories: a directory
// has as many names as there are ways to it.
//
// A symlink in place of the directory, or one on the way to it, may lead below
// one of them as well: into the steamcmd or the tools directory, or into the
// directory of another game server. The installation would hand that part of
// the files of the node, or of the other game server, to the user of this game
// server. A directory reached through a symlink is therefore held against the
// directories above it, which are taken from the system, see ownDirRules. One
// the operator configures inside another by its name is reached without one.
//
// Whoever can put such a link there can rename the directories it leads to as
// well: the one of another game server, or the steamcmd directory, under a
// name the daemon does not know it by. A directory reached through a symlink
// therefore has to belong, along with every directory above it up to the work
// directory, to root or to the user the game server runs as, see
// WithServerUser: the directories of game servers that run as other users are
// refused under any name. The steamcmd and the tools directory are known by
// what their paths led to when they were named as well, see WithReservedDirs.
func checkOwnDir(workDir, rel string, root *os.Root, opts []ConfineOption) error {
	work, err := openRootAt(workDir)
	if err != nil {
		return errors.Wrap(err, "work directory unavailable")
	}
	defer work.Close()

	confiner := NewConfiner(workDir, opts...)

	rules := ownDirRules{
		workDir:  workDir,
		servers:  confiner.serverNames(),
		reserved: confiner.reserved,
		tenant:   func() (Tenant, error) { return confiner.lookup(confiner.serverUser) },
	}

	return rules.check(work, rel, root, false)
}

// ownDirRules tell whether a directory can be the directory of a game server,
// see checkOwnDir.
type ownDirRules struct {
	workDir string
	// servers are the directories of the game servers the daemon knows,
	// relative to the work directory.
	servers  []string
	reserved []reservedDir
	// tenant returns the user the game server runs as. It is asked only about
	// a directory reached through a symlink.
	tenant func() (Tenant, error)
}

// check makes sure that root, opened at rel of the work directory work is
// opened at, stands in a directory a game server can be given as its own. With
// linkedOnly, a directory rel leads to without a symlink on the way is taken
// as it is.
func (r ownDirRules) check(work *os.Root, rel string, root *os.Root, linkedOnly bool) error {
	opened, err := root.Stat(".")
	if err != nil {
		return errors.Wrap(err, "failed to stat the directory")
	}

	named, err := work.Lstat(rel)
	if err != nil {
		return errors.Wrap(err, "failed to look at the name of the directory")
	}

	// Windows reports a junction as irregular rather than as a symlink.
	if named.Mode()&os.ModeIrregular != 0 {
		return errors.WithMessage(ErrNotOwnDir, "a symlink stands in its place")
	}

	linked := named.Mode()&os.ModeSymlink != 0
	if linked {
		if named, err = work.Stat(rel); err != nil {
			return errors.Wrap(err, "failed to follow the symlink standing in its place")
		}
	}

	if !os.SameFile(named, opened) {
		return errors.WithMessage(ErrNotOwnDir, "it was replaced while it was being opened")
	}

	throughLink := linked || !byItsName(work, rel, opened)
	if linkedOnly && !throughLink {
		return nil
	}

	notAbove, err := r.notIt(work, rel, opened, linked)
	if err != nil || !throughLink {
		return err
	}

	how := "a symlink on the way to it leads"
	if linked {
		how = "a symlink stands in its place and leads"

		if err := holdsItsName(work, rel, opened); err != nil {
			return err
		}
	}

	return r.above(work, root, opened, notAbove, how)
}

// notIt refuses opened, the directory rel of work leads to, when it is one no
// game server may have, or holds one: the work directory, a directory of the
// node, or that of another game server. It returns the directories opened may
// not lie in either, for what is reached through a symlink, see above.
func (r ownDirRules) notIt(work *os.Root, rel string, opened os.FileInfo, linked bool) ([]ownDirPlace, error) {
	if info, err := work.Stat("."); err == nil && os.SameFile(info, opened) {
		return nil, errors.WithMessage(ErrNotOwnDir, "it is the work directory")
	}

	if holds(opened, r.workDir) {
		return nil, errors.WithMessage(ErrNotOwnDir, "the work directory lies in it")
	}

	var notAbove []ownDirPlace

	// The installation hands the whole tree to the user of the game server, so
	// a directory holding one the node keeps for itself is refused as well.
	for _, reserved := range r.reserved {
		if reserved.heldBy(opened) {
			return nil, errors.WithMessagef(ErrNotOwnDir, "it is %s or holds it, a directory of the node", reserved.path)
		}

		for _, dir := range reserved.dirs() {
			notAbove = append(notAbove, ownDirPlace{dir: dir, what: reserved.path + ", a directory of the node"})
		}
	}

	for _, name := range r.servers {
		if name == rel {
			continue
		}

		info := dirAt(work, name)
		if info != nil && os.SameFile(info, opened) {
			return nil, errors.WithMessagef(ErrNotOwnDir, "it is the directory of another game server, %q", name)
		}

		// A link in place of the directory may lead to the one the directories
		// of the game servers lie in. A game server the operator nests in
		// another is reached without one.
		if linked && holds(opened, filepath.Join(r.workDir, filepath.FromSlash(name))) {
			return nil, errors.WithMessagef(
				ErrNotOwnDir, "a symlink stands in its place and leads to where another game server, %q, lies", name,
			)
		}

		if info != nil && !below(rel, name) {
			notAbove = append(notAbove, ownDirPlace{
				dir: info, what: fmt.Sprintf("the directory of another game server, %q", name),
			})
		}
	}

	return notAbove, nil
}

// ownDirPlace is a directory the directory of a game server may not lie in,
// and what it is.
type ownDirPlace struct {
	dir  os.FileInfo
	what string
}

// above refuses opened, the directory root is opened at and a symlink leads
// to the way how tells, when one of places is found above it, or when it, or
// a directory above it, belongs to another user than root and the one the game
// server runs as. The directories above it are taken from the system, see
// parentsOf, as far as the work directory work is opened at, which holds every
// game server.
func (r ownDirRules) above(work, root *os.Root, opened os.FileInfo, places []ownDirPlace, how string) error {
	workDir, err := work.Stat(".")
	if err != nil {
		return errors.Wrap(err, "failed to stat the work directory")
	}

	tenant, err := r.tenant()
	if err != nil {
		return err
	}

	if err := tenant.mayHaveLinked(opened, how+" to"); err != nil {
		return err
	}

	var refused error

	err = parentsOf(root, func(dir os.FileInfo) bool {
		if os.SameFile(dir, workDir) {
			return false
		}

		for _, p := range places {
			if os.SameFile(dir, p.dir) {
				refused = errors.WithMessagef(ErrNotOwnDir, "%s into %s", how, p.what)

				return false
			}
		}

		refused = tenant.mayHaveLinked(dir, how+" into")

		return refused == nil
	})
	if err != nil {
		return errors.WithMessage(err, "failed to look at the directories above it")
	}

	return refused
}

// mayHaveLinked refuses dir, a directory a symlink leads to or into the way how
// tells, unless it belongs to root or to t. A directory of another user is not
// one a tenant who can put a symlink there may have its game server given: a
// directory of another game server, whatever name it has by then. Where the
// system tells no owner, nothing is refused.
func (t Tenant) mayHaveLinked(dir os.FileInfo, how string) error {
	owner, _, ok := ownerOf(dir)
	if !ok || owner == 0 || owner == t.uid {
		return nil
	}

	return errors.WithMessagef(
		ErrNotOwnDir, "%s a directory of uid %d, neither root nor the user the game server runs as, uid %d",
		how, owner, t.uid,
	)
}

// holdsItsName refuses opened, the directory the symlink in place of rel of
// work leads to, when it is the directory the symlink lies in or one above it:
// one that holds the directories of other game servers, under whatever names a
// tenant who can put the symlink there has given them.
func holdsItsName(work *os.Root, rel string, opened os.FileInfo) error {
	refused := errors.WithMessage(
		ErrNotOwnDir, "a symlink stands in its place and leads back to the directory holding it, or above",
	)

	workDir, err := work.Stat(".")
	if err != nil {
		return errors.Wrap(err, "failed to stat the work directory")
	}

	parent, err := openRootIn(work, path.Dir(rel))
	if err != nil {
		return errors.Wrap(err, "failed to open the directory holding it")
	}
	defer parent.Close()

	holding, err := parent.Stat(".")
	if err != nil {
		return errors.Wrap(err, "failed to stat the directory holding it")
	}

	switch {
	case os.SameFile(holding, opened):
		return refused
	case os.SameFile(holding, workDir):
		return nil
	}

	found := false

	err = parentsOf(parent, func(dir os.FileInfo) bool {
		found = os.SameFile(dir, opened)

		return !found && !os.SameFile(dir, workDir)
	})
	if err != nil {
		return errors.WithMessage(err, "failed to look at the directories above the one holding it")
	}

	if found {
		return refused
	}

	return nil
}

// reservedDir is a directory of the node that is no game server directory, see
// WithReservedDirs.
type reservedDir struct {
	path string
	// named are the directory path led to when it was named, and every one
	// above it, the nearest first.
	named []os.FileInfo
}

// heldBy reports whether dir is the reserved directory or one above it, as its
// path leads to it now or as it led when it was named.
func (r reservedDir) heldBy(dir os.FileInfo) bool {
	return holds(dir, r.path) || slices.ContainsFunc(r.named, func(info os.FileInfo) bool {
		return os.SameFile(info, dir)
	})
}

// dirs returns the reserved directory as its path leads to it now and as it
// led when it was named.
func (r reservedDir) dirs() []os.FileInfo {
	var found []os.FileInfo

	if info, err := os.Stat(r.path); err == nil && info.IsDir() {
		found = append(found, info)
	}

	if len(r.named) > 0 {
		found = append(found, r.named[0])
	}

	return found
}

// holds reports whether dir is the directory p leads to or one of those above
// it. What cannot be looked at holds nothing: the check is there for mounts and
// for what the operator has configured, never the only thing between a tenant
// and the node.
func holds(dir os.FileInfo, p string) bool {
	return slices.ContainsFunc(dirAndAbove(p), func(info os.FileInfo) bool {
		return os.SameFile(info, dir)
	})
}

// dirAndAbove returns the directory p leads to and every one above it, the
// nearest first. They are taken from the system one ".." at a time rather than
// from the name, which may run through a symlink of the node. A path that
// leads to no directory has none.
func dirAndAbove(p string) []os.FileInfo {
	below, err := os.Stat(p)
	if err != nil || !below.IsDir() {
		return nil
	}

	found := []os.FileInfo{below}

	for range maxDirDepth {
		p += string(filepath.Separator) + ".."

		above, err := os.Stat(p)
		// The root of a file system is its own parent.
		if err != nil || os.SameFile(above, below) {
			break
		}

		found = append(found, above)
		below = above
	}

	return found
}

// makeDir creates rel inside root unless something stands there already. What
// that is, is left to whoever opens it next.
func makeDir(root *os.Root, rel string, perm os.FileMode) error {
	if parent := path.Dir(rel); parent != "." {
		if err := root.MkdirAll(parent, parentDirPerm); err != nil {
			return err
		}
	}

	if err := root.Mkdir(rel, perm); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}

	return nil
}
