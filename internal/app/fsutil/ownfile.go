package fsutil

import (
	"io/fs"
	"os"
	"runtime"
	"time"

	"github.com/pkg/errors"
)

// The errors below start with the words the panel tells a request it refuses
// from a failure of the node by, see gameap-api internal/daemon/file_errors.go.

// ErrNotRegularFile is returned for an entry the daemon is asked to read or
// write for a tenant that is not a regular file. A device would be read or
// written through its driver, and a FIFO would hold the request up until
// somebody opens its other end.
var ErrNotRegularFile = errors.New("not a regular file: operation not permitted")

// ErrForeignHardLink is returned for a file with more names than the one it is
// asked for by, that is not the game server's own, see OpenOwnFile.
var ErrForeignHardLink = errors.New(
	"permission denied: it has more names than this one and does not belong to the game server user, " +
		"it may be a hard link to a file of the node",
)

// ErrForeignFile is returned for a file with no other name that is not the
// game server's own, see OpenOwnFile and ChmodInRoot.
var ErrForeignFile = errors.New(
	"permission denied: it does not belong to the game server user, it may be a file of the node",
)

// OpenOwnFile opens the regular file name of root for reading, following
// symlinks the way root does. It returns what the descriptor says of the file.
//
// The file is read for tenant, see Confined.Tenant, who may have put anything
// under its name. With fs.protected_hardlinks off, and on macOS at all times,
// the tenant can give any file of the node a name in its directory, and the
// daemon would read it with its own privileges. That name stays when the node
// puts a new file in place of its own, as it does with /etc/shadow on every
// change of a user: it is the only name left then of a file that holds what
// the one of the node did.
//
// A file of the game server user, who is not root, is read. Any other file is
// refused when it has more names than one, and, for a tenant other than root,
// when not everyone may read it: what anyone may read gives nothing of the
// node away. See foreign for a game server root runs.
//
// What is not a regular file is refused without being waited on. It is looked
// at before it is opened, so a device is not opened, and what was opened is
// looked at again: a FIFO put in its place in between is opened at once and
// told apart by its type.
func OpenOwnFile(root *os.Root, tenant Tenant, name string) (*os.File, os.FileInfo, error) {
	seen, err := root.Stat(name)
	if err != nil {
		return nil, nil, err
	}

	if !seen.Mode().IsRegular() {
		return nil, nil, NotRegular(name, seen.Mode())
	}

	file, err := openSource(root, name)
	if err != nil {
		return nil, nil, err
	}

	info, err := checkOwnEntry(root, tenant, file, name, false)
	if err != nil {
		_ = file.Close()

		return nil, nil, err
	}

	return file, info, nil
}

// OpenToAppend opens name of root, a regular file the daemon wrote for tenant,
// to read what it holds and append to it. Its name may
// be known to the tenant, who may have put anything in its place: no symlink is
// followed there, a file with more names than one is refused, the daemon's own
// has none, and so is one that is not the tenant's to change, see
// foreignToChange, which would be given to the tenant with all it holds. A
// FIFO is not waited on. It returns what the descriptor says of the file.
func OpenToAppend(root *os.Root, tenant Tenant, name string) (*os.File, os.FileInfo, error) {
	seen, err := root.Lstat(name)
	if err != nil {
		return nil, nil, err
	}

	if !seen.Mode().IsRegular() {
		return nil, nil, NotRegular(name, seen.Mode())
	}

	file, err := openNonblocking(root, name, os.O_RDWR|os.O_APPEND)
	if err != nil {
		return nil, nil, err
	}

	info, err := file.Stat()

	switch {
	case err != nil:
		err = errors.Wrapf(err, "failed to stat %q", name)
	case !info.Mode().IsRegular():
		err = NotRegular(name, info.Mode())
	case !os.SameFile(seen, info):
		err = errors.Errorf("%q was replaced while it was being opened", name)
	case hasOtherNames(info):
		err = errors.Errorf("%q has more names than this one, it is not the daemon's own", name)
	default:
		foreign, foreignErr := foreignToChange(root, tenant, info)
		err = refuseForeign(info, name, foreign, foreignErr)
	}

	if err != nil {
		_ = file.Close()

		return nil, nil, err
	}

	return file, info, nil
}

// OpenToRewrite opens the regular file name of root, seen there as seen, to be
// written anew in place for tenant: truncated, and written through the descriptor, as
// writing into it by its name did. A process that holds the file open goes on
// writing into the file the name leads to, as a game server does into its log,
// and the directory need not take a new name.
//
// No file, and no error, is returned for a file to be put a new file in place
// of instead, see PutFile: one that may not be opened for writing, one with
// more names than this one, which may be a file of the node or holds what it
// does for another name as well, one that is not the tenant's to change, see
// foreignToChange, which the node may map into a process still, one with the
// setuid or the setgid bit, which a root daemon would keep, and whatever the
// name leads to once opened, if that is not the file seen.
func OpenToRewrite(root *os.Root, tenant Tenant, name string, seen os.FileInfo) (*os.File, error) {
	if ok, err := rewritable(root, tenant, seen); err != nil || !ok {
		return nil, err
	}

	// What may not be opened for writing, a program being run among it, is
	// put a new file in place of, which tells why it cannot be if it cannot.
	file, err := openNonblocking(root, name, os.O_WRONLY)
	if err != nil {
		return nil, nil
	}

	info, err := file.Stat()
	if err != nil {
		_ = file.Close()

		return nil, errors.Wrapf(err, "failed to stat %q", name)
	}

	ok, err := rewritable(root, tenant, info)
	if err != nil || !ok || !os.SameFile(seen, info) {
		_ = file.Close()

		return nil, err
	}

	return file, nil
}

func rewritable(root *os.Root, tenant Tenant, info os.FileInfo) (bool, error) {
	if !info.Mode().IsRegular() || info.Mode()&(os.ModeSetuid|os.ModeSetgid) != 0 || hasOtherNames(info) {
		return false, nil
	}

	foreign, err := foreignToChange(root, tenant, info)
	if err != nil {
		return false, errors.WithMessage(err, "failed to tell whose the file is")
	}

	return !foreign, nil
}

// ChmodInRoot changes the mode of the regular file or directory name of root,
// following symlinks the way root does, through a descriptor of its own, for
// tenant, see changeOwnEntry.
func ChmodInRoot(root *os.Root, tenant Tenant, name string, mode os.FileMode) error {
	return changeOwnEntry(root, tenant, name, func(file *os.File) error {
		return errors.Wrapf(file.Chmod(mode), "failed to change the mode of %q", name)
	}, func() error {
		return root.Chmod(name, mode)
	})
}

// ChownInRoot changes the owner of the regular file or directory name of root,
// following symlinks the way root does, through a descriptor of its own, for
// tenant, see changeOwnEntry. Whose a file is decides whether it is refused,
// not whose it is to become: a file of root, given away to root, would
// otherwise pass with the group asked for.
func ChownInRoot(root *os.Root, tenant Tenant, name string, uid, gid int) error {
	return changeOwnEntry(root, tenant, name, func(file *os.File) error {
		return errors.Wrapf(file.Chown(uid, gid), "failed to change the owner of %q", name)
	}, func() error {
		return root.Chown(name, uid, gid)
	})
}

// TouchInRoot creates the file name of root when nothing stands under it, and
// sets the access and modification times of the regular file or directory
// standing there to now otherwise, through a descriptor of its own, for
// tenant, see changeOwnEntry. Symlinks are followed the way root follows them,
// also to a file that is not there yet.
func TouchInRoot(root *os.Root, tenant Tenant, name string) error {
	if runtime.GOOS == "windows" {
		return touchByName(root, name)
	}

	resolved, err := ResolveInRoot(root, name)
	if err != nil {
		return err
	}

	file, err := root.OpenFile(resolved, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o666)
	if err == nil {
		return errors.Wrapf(file.Close(), "failed to close %q", name)
	}

	if !errors.Is(err, os.ErrExist) {
		return err
	}

	return changeOwnEntry(root, tenant, resolved, touchFile, func() error {
		now := time.Now()

		return root.Chtimes(resolved, now, now)
	})
}

// touchByName is TouchInRoot on Windows, where a file has no second name a
// tenant could give it, nor an owner of the game server user.
func touchByName(root *os.Root, name string) error {
	if _, err := root.Stat(name); errors.Is(err, os.ErrNotExist) {
		file, err := root.Create(name)
		if err != nil {
			return err
		}

		return errors.Wrapf(file.Close(), "failed to close %q", name)
	}

	now := time.Now()

	return root.Chtimes(name, now, now)
}

// changeOwnEntry opens the regular file or directory name of root and hands it
// to change. A file that is not tenant's to change is refused, see
// foreignToChange.
//
// On Windows, and on a daemon that is not root when the entry may not be
// opened, byName changes it instead: a mode of 0 on a file of its own keeps a
// daemon that is not root from opening it, and that daemon changes nothing
// then its user could not change itself. On Windows the game server user owns
// no file and gives none a second name.
func changeOwnEntry(
	root *os.Root, tenant Tenant, name string, change func(*os.File) error, byName func() error,
) error {
	if runtime.GOOS == "windows" {
		return byName()
	}

	seen, err := root.Stat(name)
	if err != nil {
		return err
	}

	if !seen.Mode().IsRegular() && !seen.IsDir() {
		return NotRegular(name, seen.Mode())
	}

	file, err := openSource(root, name)
	if err != nil {
		if errors.Is(err, os.ErrPermission) && os.Geteuid() != 0 {
			return byName()
		}

		return err
	}
	defer file.Close()

	info, err := checkOwnEntry(root, tenant, file, name, true)
	if err != nil {
		return err
	}

	foreign, err := foreignToChange(root, tenant, info)
	if err := refuseForeign(info, name, foreign, err); err != nil {
		return err
	}

	return change(file)
}

// checkOwnEntry looks at file, opened at name of root for tenant, through its
// descriptor, see OpenOwnFile. A directory passes only when dirOK.
func checkOwnEntry(root *os.Root, tenant Tenant, file *os.File, name string, dirOK bool) (os.FileInfo, error) {
	info, err := file.Stat()
	if err != nil {
		return nil, errors.Wrapf(err, "failed to stat %q", name)
	}

	if !info.Mode().IsRegular() && !(dirOK && info.IsDir()) {
		return nil, NotRegular(name, info.Mode())
	}

	foreign, err := foreignFile(root, tenant, info)
	if err := refuseForeign(info, name, foreign, err); err != nil {
		return nil, err
	}

	return info, nil
}

// CheckOwnFile returns an error for the file name of root info is of when it
// may not be read for tenant, see OpenOwnFile.
func CheckOwnFile(root *os.Root, tenant Tenant, info os.FileInfo, name string) error {
	foreign, err := foreignFile(root, tenant, info)

	return refuseForeign(info, name, foreign, err)
}

// refuseForeign returns the error refusing the file name info is of when it is
// foreign, or the error telling whose it is failed with.
func refuseForeign(info os.FileInfo, name string, foreign bool, err error) error {
	switch {
	case err != nil:
		return errors.WithMessagef(err, "failed to tell whose %q is", name)
	case !foreign:
		return nil
	case hasOtherNames(info):
		return errors.WithMessagef(ErrForeignHardLink, "%q is refused", name)
	default:
		return errors.WithMessagef(ErrForeignFile, "%q is refused", name)
	}
}

// foreignFile reports whether info, of a file of root, is not tenant's to
// read, see foreign.
func foreignFile(root *os.Root, tenant Tenant, info os.FileInfo) (bool, error) {
	return foreign(root, tenant, info, true)
}

// foreignToChange reports whether info, of a file of root, is not tenant's to
// give another mode, owner, times or content, see foreign. Anyone may read a
// library the node put a new file in place of, and its processes may map it
// still: made writable for the tenant, or given to the tenant, it would let the
// tenant change what they run.
func foreignToChange(root *os.Root, tenant Tenant, info os.FileInfo) (bool, error) {
	return foreign(root, tenant, info, false)
}

// foreign reports whether info, of a file of root, is not tenant's to read,
// when toRead, or to change otherwise. The tenant is the user the game server
// runs as, see Confined.Tenant: what the tenant puts in place of the directory
// of the game server changes nothing about whose a file is. For the zero
// Tenant, of a request of the node, it is the owner of the directory root is
// opened at.
//
// A file of the game server user, who is not root, is the tenant's by any
// number of names. A file of anyone else is not when it has more names than
// one: it may be a file of the node the tenant gave a name. With one name it
// may be a file of the node the node put a new file in place of, see
// OpenOwnFile: it is the tenant's to read when anyone may read it, and never to
// change. A game server root runs has the run of the node anyway: a file with
// one name is its tenant's, and so is one of a request of the node in a
// directory of root's, of the node itself. A directory is the tenant's: the
// tenant can give no directory of the node a name.
//
// On Windows a file has no owner, nor a second name the tenant could give it:
// every file is the tenant's.
func foreign(root *os.Root, tenant Tenant, info os.FileInfo, toRead bool) (bool, error) {
	uid, _, ok := ownerOf(info)
	if !ok || info.IsDir() {
		return false, nil
	}

	tenantUID, err := tenant.uidIn(root)
	if err != nil {
		return false, err
	}

	switch {
	case tenantUID != 0 && uid == tenantUID:
		return false, nil
	case hasOtherNames(info):
		return true, nil
	case tenantUID == 0:
		return false, nil
	default:
		return !toRead || info.Mode().Perm()&0o004 == 0, nil
	}
}

// giveCopy gives out, the file a copy writes for src, to dstTenant, the tenant
// of the directory out is written in, as MkdirAllFor gives it the directories
// the copy makes there. It does so when src, a file of srcRoot read for
// srcTenant, is the game server user's, see gameServersOwn, and dstTenant is
// given what is made for it, see ownsWhatIsMade. A file out takes the place of
// gives no owner but by KeepOwner.
//
// out stays the daemon's otherwise, and is never given to the owner of src: a
// file of another game server user in the directory of this one would be a
// file that user could change, a script this game server runs among them, and
// one of a game server user in a directory of the node, which a request of the
// node writes in, one the game server could.
func giveCopy(srcRoot *os.Root, srcTenant, dstTenant Tenant, out *os.File, src os.FileInfo) {
	if !dstTenant.ownsWhatIsMade() {
		return
	}

	uid, _, ok := ownerOf(src)
	if !ok {
		return
	}

	if own, err := gameServersOwn(srcRoot, srcTenant, uid); err != nil || !own {
		return
	}

	_ = out.Chown(int(dstTenant.uid), int(dstTenant.gid))
}

// gameServersOwn reports whether uid, the owner of a file of root, is the game
// server user: tenant, who is not root, see foreign. Root's files are never the
// game server's.
func gameServersOwn(root *os.Root, tenant Tenant, uid uint32) (bool, error) {
	if uid == 0 {
		return false, nil
	}

	tenantUID, err := tenant.uidIn(root)

	return err == nil && tenantUID == uid, err
}

// dirOwner returns the user id of the owner of the directory root is opened at.
func dirOwner(root *os.Root) (uint32, error) {
	dir, err := root.Stat(".")
	if err != nil {
		return 0, errors.Wrap(err, "failed to stat the directory it is reached in")
	}

	uid, _, ok := ownerOf(dir)
	if !ok {
		return 0, errors.New("the directory it is reached in has no owner")
	}

	return uid, nil
}

// NotRegular returns, for the entry name with mode that is not a regular file,
// ErrNotRegularFile telling what it is instead.
func NotRegular(name string, mode fs.FileMode) error {
	kind := "irregular"

	switch {
	case mode.IsDir():
		kind = "a directory"
	case mode&fs.ModeSymlink != 0:
		kind = "a symlink"
	case mode&fs.ModeNamedPipe != 0:
		kind = "a FIFO"
	case mode&fs.ModeSocket != 0:
		kind = "a socket"
	case mode&fs.ModeDevice != 0:
		kind = "a device"
	}

	return errors.WithMessagef(ErrNotRegularFile, "%q is %s", name, kind)
}
