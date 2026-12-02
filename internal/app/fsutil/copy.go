package fsutil

import (
	"context"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"

	"github.com/pkg/errors"
)

// SymlinkAction selects how a symlink encountered during a copy is handled.
type SymlinkAction int

const (
	// SymlinkShallow recreates the symlink with the same target without
	// dereferencing or recursing into it. This is the zero value and matches
	// the default behaviour of the recursive-copy library this package replaced.
	SymlinkShallow SymlinkAction = iota
	// SymlinkDeep follows the symlink and copies the target's contents.
	SymlinkDeep
	// SymlinkSkip ignores symlinks entirely.
	SymlinkSkip
)

// CopyOptions tunes a copy operation.
type CopyOptions struct {
	Symlink SymlinkAction
	// AddPermission is OR'd into the mode of every copied regular file.
	AddPermission os.FileMode
	// Unfollowed is told of a symlink of the destination tree that a directory
	// of the copy meets and that dstRoot does not follow: one that leads out of
	// the root, or nowhere. The directory and all the copy has below it are
	// left out, and the copy goes on. Without Unfollowed the copy fails there.
	Unfollowed func(UnfollowedLink)
	// OwnFilesOnly fails the copy on a file of the source that may not be read
	// for SrcTenant, see OpenOwnFile, and gives a new file to DstTenant when
	// the one it copies is SrcTenant's, see giveCopy. It is for a copy made
	// for the tenants of the directories srcRoot and dstRoot are opened at.
	// The files of a repository of the operator may be hard links of root's.
	OwnFilesOnly bool
	// SrcTenant and DstTenant are the tenants of the directories srcRoot and
	// dstRoot are opened at, see Confined.Tenant. A directory the copy creates
	// is given to DstTenant, see MkdirAllFor. For the zero DstTenant, of a
	// request of the node, the directories and the new files the copy makes
	// stay the daemon's. A file that takes the place of one DstTenant may
	// change keeps the owner of that one, see KeepOwner, and one in place of
	// anything else is owned as a new file is.
	SrcTenant Tenant
	DstTenant Tenant
	// Placed is told of every regular file the copy writes, as its descriptor
	// describes it once it is written: what it is, not what stands under its
	// name by the time Placed is told.
	Placed func(fs.FileInfo)

	// written is called once a file is written next to its destination, before
	// it takes the place of what stands there. Tests change the tree then.
	written func(dst string)
	// maxListed bounds the entries the copy holds of the source directories it
	// is in, MaxListedEntries where it is 0. Tests lower it.
	maxListed int
}

// UnfollowedLink is a symlink of a destination tree that what was to be
// written below it was left out for: the root the tree is written through
// does not follow it, because it leads out of the root or nowhere. It is not
// taken away either, it is the tree's.
type UnfollowedLink struct {
	// Link is the symlink, relative to the root.
	Link string
	// Target is what the link leads to, as it is written.
	Target string
	// Entries is how many entries were left out for it.
	Entries int
	Reason  string
}

// A file is written under a name made of this, a random part and
// StagedFileSuffix until it is complete, see copier.file.
const copyFilePrefix = ".gameap-copy-"

// ErrCopyIntoItself is returned when the destination of a directory copy is
// the source directory or lies inside it. Such a copy never ends on its own:
// it keeps finding, and copying, what it has just written.
var ErrCopyIntoItself = errors.New("cannot copy a directory into itself")

// ErrCopySameFile is returned when a file would be copied onto itself: its
// destination is the same file under this or another name. Emptying the
// destination to write it would empty the source.
var ErrCopySameFile = errors.New("source and destination are the same file")

// sourceError marks a failure of a copy over its source tree, see
// IsSourceError.
type sourceError struct {
	error
}

func (e sourceError) Unwrap() error {
	return e.error
}

func (e sourceError) Cause() error {
	return e.error
}

// IsSourceError reports whether err, returned by CopyTree, is a failure over
// the source tree rather than over the destination: an entry of the source
// could not be looked at, listed, opened or read as a link. A failure to copy
// the content of a file is not told apart, it may be either side's.
func IsSourceError(err error) bool {
	var source sourceError

	return errors.As(err, &source)
}

func fromSource(err error) error {
	if err == nil {
		return nil
	}

	return sourceError{err}
}

// CopyInRoot copies src to dst where both are paths relative to the same root.
func CopyInRoot(root *os.Root, src, dst string, opts CopyOptions) error {
	return CopyTree(root, src, root, dst, opts)
}

// CopyTree copies srcRoot:src into dstRoot:dst. Directories are merged into an
// existing destination, as by the recursive-copy library this package
// replaced. A regular file takes the place of what stands under its name,
// a symlink included, and is never written through it, see copier.file.
//
// A directory is merged through a symlink of the destination only as far as
// dstRoot follows it. One it does not follow fails the copy, or, with
// opts.Unfollowed, leaves the directory out, see CopyOptions.
//
// A directory is not copied into itself, and no file onto itself: the copy
// fails with ErrCopyIntoItself or ErrCopySameFile. A directory MaxTreeDepth
// levels below src, or with a path longer than MaxTreePath, fails it with
// ErrTooDeep, and one whose entries, with those of the source directories the
// copy is in, are more than MaxListedEntries with ErrTooWide, see Listings.
//
// A copy that fails has written what it got to, and is not taken back.
// IsSourceError tells a failure over the source tree from one over the
// destination.
func CopyTree(srcRoot *os.Root, src string, dstRoot *os.Root, dst string, opts CopyOptions) error {
	info, err := srcRoot.Lstat(src)
	if err != nil {
		return fromSource(errors.Wrap(err, "failed to stat copy source"))
	}

	if err := refuseOverlap(info, dstRoot, dst); err != nil {
		return errors.WithMessagef(err, "failed to copy %q to %q", src, dst)
	}

	_, dstErr := dstRoot.Lstat(dst)

	c := &copier{srcRoot: srcRoot, dstRoot: dstRoot, opts: opts, listings: Listings{max: opts.maxListed}}

	err = c.entry(src, dst, info)
	// A refused copy leaves nothing behind, as long as all of it is its own.
	// The tenant may have put a tree of its own into the destination meanwhile,
	// which goes with it, see RemoveAll.
	if errors.Is(err, ErrCopyIntoItself) && errors.Is(dstErr, os.ErrNotExist) {
		_ = RemoveAll(context.Background(), dstRoot, dst)
	}

	return err
}

// refuseOverlap rejects, before anything is written, the copy of a directory
// to itself or to one of the directories its destination is created in. The
// two are compared as directories, not by name: they are named through
// different roots, and one directory can be spelled in more than one way.
//
// A destination whose path leads into the source from outside of dstRoot, or
// through a link, is not seen from here; copier.dir stops that copy as soon as
// it reaches the destination. A file is compared with its destination where it
// is written, see copier.file.
func refuseOverlap(src fs.FileInfo, dstRoot *os.Root, dst string) error {
	if !src.IsDir() {
		return nil
	}

	for dir := dst; ; dir = path.Dir(dir) {
		if info, err := dstRoot.Stat(dir); err == nil && os.SameFile(src, info) {
			return ErrCopyIntoItself
		}

		if dir == "." || dir == "/" {
			return nil
		}
	}
}

// Copy copies absolute src to absolute dst. It is a convenience for trusted,
// operator-controlled callers (game-server installation, test fixtures): only
// the top-level destination container is created with os.MkdirAll, while every
// recursive read and write — where symlink-escape risk lives — stays confined
// to an os.Root.
func Copy(src, dst string, opts CopyOptions) error {
	info, err := os.Lstat(src)
	if err != nil {
		return errors.Wrap(err, "failed to stat copy source")
	}

	if info.IsDir() {
		srcRoot, err := openRootAt(src)
		if err != nil {
			return errors.Wrap(err, "failed to open source root")
		}
		defer srcRoot.Close()

		if err := os.MkdirAll(dst, 0o755); err != nil {
			return errors.Wrap(err, "failed to create destination directory")
		}

		dstRoot, err := openRootAt(dst)
		if err != nil {
			return errors.Wrap(err, "failed to open destination root")
		}
		defer dstRoot.Close()

		return CopyTree(srcRoot, ".", dstRoot, ".", opts)
	}

	srcRoot, err := openRootAt(filepath.Dir(src))
	if err != nil {
		return errors.Wrap(err, "failed to open source root")
	}
	defer srcRoot.Close()

	dstDir := filepath.Dir(dst)
	if err := os.MkdirAll(dstDir, 0o755); err != nil {
		return errors.Wrap(err, "failed to create destination directory")
	}

	dstRoot, err := openRootAt(dstDir)
	if err != nil {
		return errors.Wrap(err, "failed to open destination root")
	}
	defer dstRoot.Close()

	return CopyTree(srcRoot, filepath.Base(src), dstRoot, filepath.Base(dst), opts)
}

// copier carries one CopyTree call through the source tree.
type copier struct {
	srcRoot *os.Root
	dstRoot *os.Root
	opts    CopyOptions
	// dstTop is the directory the copy writes into, known once it is created.
	dstTop fs.FileInfo
	// depth is how many directories of the source the copy is in.
	depth int
	// listings are the entries of those directories.
	listings Listings
}

func (c *copier) entry(src, dst string, info fs.FileInfo) error {
	mode := info.Mode()

	switch {
	case mode&os.ModeSymlink != 0:
		return c.symlink(src, dst)
	case mode.IsDir():
		return c.dir(src, dst, info)
	case mode.IsRegular():
		return c.file(src, dst)
	default:
		// Sockets, fifos and device nodes are skipped: a running game server
		// keeps unix sockets in its work directory and copying them is both
		// impossible and unwanted.
		return nil
	}
}

func (c *copier) dir(src, dst string, info fs.FileInfo) error {
	// The destination turned up inside the source. Descending into it would
	// copy the copy, one level deeper each time, until the disk or the stack
	// gives out.
	if c.dstTop != nil && os.SameFile(info, c.dstTop) {
		return errors.WithMessagef(ErrCopyIntoItself, "source directory %q is the destination", src)
	}

	if TooDeep(c.depth, src, dst) {
		return fromSource(TooDeepError(src, c.depth))
	}

	c.depth++
	defer func() { c.depth-- }()

	if err := MkdirAllFor(c.dstRoot, c.opts.DstTenant, dst, dirPerm(info)); err != nil {
		if c.leaveOut(src, dst) {
			return nil
		}

		return err
	}

	if c.dstTop == nil {
		top, err := c.dstRoot.Stat(dst)
		if err != nil {
			return errors.Wrap(err, "failed to stat destination directory")
		}

		c.dstTop = top
	}

	// The source tree may be the tenant's, who can have put a FIFO or another
	// directory under the name since it was looked at.
	entries, err := c.listings.Read(c.srcRoot, src, info)
	defer c.listings.Release(entries)

	if errors.Is(err, ErrTooWide) {
		return fromSource(err)
	}

	if err != nil {
		return fromSource(errors.Wrap(err, "failed to read source directory"))
	}

	for _, entry := range entries {
		childSrc := path.Join(src, entry.Name())
		childDst := path.Join(dst, entry.Name())

		childInfo, err := c.srcRoot.Lstat(childSrc)
		if err != nil {
			return fromSource(errors.Wrap(err, "failed to stat directory entry"))
		}

		if err := c.entry(childSrc, childDst, childInfo); err != nil {
			return err
		}
	}

	return nil
}

// file copies the regular file src to dst.
//
// The destination tree may be written by a tenant while the copy runs, and
// what stands under the name of the destination is the tenant's. The file is
// therefore put in its place with PutFile, given its mode through its
// descriptor. The mode is the one of the file opened: the entry looked at
// before may have been another one.
func (c *copier) file(src, dst string) error {
	if err := c.ensureParent(dst); err != nil {
		return err
	}

	srcFile, err := openSource(c.srcRoot, src)
	if err != nil {
		return fromSource(errors.Wrap(err, "failed to open source file"))
	}
	defer srcFile.Close()

	srcInfo, err := srcFile.Stat()
	if err != nil {
		return fromSource(errors.Wrap(err, "failed to stat source file"))
	}

	// Something else was put in place of the file since it was looked at. It is
	// skipped like any other entry that is not a regular file.
	if !srcInfo.Mode().IsRegular() {
		return nil
	}

	if c.opts.OwnFilesOnly {
		if _, err := checkOwnEntry(c.srcRoot, c.opts.SrcTenant, srcFile, src, false); err != nil {
			return fromSource(err)
		}
	}

	// A link in the destination tree, a link the source was reached through or
	// a second name of the same file lead back to what is being read. The copy
	// would replace the source with itself.
	if dstInfo, err := c.dstRoot.Stat(dst); err == nil && os.SameFile(srcInfo, dstInfo) {
		return errors.WithMessagef(ErrCopySameFile, "failed to copy %q to %q", src, dst)
	}

	replaced, _ := c.dstRoot.Lstat(dst)
	perm := (srcInfo.Mode() | c.opts.AddPermission).Perm()

	return PutFile(c.dstRoot, dst, copyFilePrefix, perm, func(out *os.File) error {
		if _, err := io.Copy(out, srcFile); err != nil {
			return errors.Wrap(err, "failed to copy file contents")
		}

		// The exact source mode: creating the file is subject to the umask,
		// which would otherwise strip the executable bit from game-server
		// scripts.
		if err := out.Chmod(perm); err != nil {
			return errors.Wrap(err, "failed to set destination file mode")
		}

		// What stands under the name gives its owner only where it is a file
		// the tenant of the destination may change, see KeepOwner. A copy in
		// place of anything else, a symlink or a file another copy gave
		// another game server user among them, is owned as a new file is.
		kept := replaced != nil && KeepOwner(c.dstRoot, c.opts.DstTenant, out, replaced)
		if !kept && c.opts.OwnFilesOnly {
			// A copy of the tenant's file is the tenant's: a private one of
			// root's in the directory of the game server user would not be
			// read for the tenant.
			giveCopy(c.srcRoot, c.opts.SrcTenant, c.opts.DstTenant, out, srcInfo)
		}

		if c.opts.Placed != nil {
			placed, err := out.Stat()
			if err != nil {
				return errors.Wrap(err, "failed to stat destination file")
			}

			c.opts.Placed(placed)
		}

		if c.opts.written != nil {
			c.opts.written(dst)
		}

		return nil
	})
}

func (c *copier) symlink(src, dst string) error {
	switch c.opts.Symlink {
	case SymlinkSkip:
		return nil
	case SymlinkDeep:
		target, err := c.srcRoot.Stat(src)
		if err != nil {
			return fromSource(errors.Wrap(err, "failed to stat symlink target"))
		}

		switch {
		case target.IsDir():
			return c.dir(src, dst, target)
		case target.Mode().IsRegular():
			return c.file(src, dst)
		default:
			return nil
		}
	default: // SymlinkShallow
		linkTarget, err := c.srcRoot.Readlink(src)
		if err != nil {
			return fromSource(errors.Wrap(err, "failed to read symlink"))
		}

		if err := c.ensureParent(dst); err != nil {
			return err
		}

		_ = c.dstRoot.Remove(dst)

		if err := c.dstRoot.Symlink(linkTarget, dst); err != nil {
			return errors.Wrap(err, "failed to create symlink")
		}

		return nil
	}
}

// leaveOut reports whether dst could not be made a directory for a symlink on
// the way to it that the destination root does not follow, and tells
// opts.Unfollowed of the link and of how much of the source is left out then.
func (c *copier) leaveOut(src, dst string) bool {
	if c.opts.Unfollowed == nil {
		return false
	}

	link, target, reason, found := linkNotFollowed(c.dstRoot, dst, true)
	if !found {
		return false
	}

	c.opts.Unfollowed(UnfollowedLink{
		Link:    link,
		Target:  target,
		Entries: countEntries(c.srcRoot, src, &c.listings),
		Reason:  reason.Error(),
	})

	return true
}

// countEntries counts name and the entries below it in root, as far as it can
// read them. What it reads counts against listings, those the copy holds of
// the directories it is in, see Listings.
func countEntries(root *os.Root, name string, listings *Listings) int {
	info, err := root.Stat(name)
	if err != nil {
		return 0
	}

	count := 0

	walk := &dirWalk{root: root, listings: listings, fn: func(_ string, _ fs.DirEntry, err error) error {
		if err == nil {
			count++
		}

		return nil
	}}

	_ = walk.walk(name, fs.FileInfoToDirEntry(info), 0)

	return count
}

func (c *copier) ensureParent(name string) error {
	return MkdirAllFor(c.dstRoot, c.opts.DstTenant, path.Dir(name), 0o755)
}

func dirPerm(info fs.FileInfo) os.FileMode {
	if perm := info.Mode().Perm(); perm != 0 {
		return perm
	}

	return 0o755
}
