package archive

import (
	"cmp"
	"context"
	"io"
	"maps"
	"os"
	"path"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/pkg/errors"

	"github.com/gameap/daemon/internal/app/fsutil"
	"github.com/gameap/daemon/internal/app/osowner"
	pb "github.com/gameap/gameap/pkg/proto"
)

const (
	defaultFilePerm os.FileMode = 0o644
	defaultDirPerm  os.FileMode = 0o755

	// ownerDirAccess is what the owner of a directory needs to put entries
	// into it.
	ownerDirAccess os.FileMode = 0o700
)

// sink places extracted entries under the destination inside the root,
// applying the conflict policy, permission rules, ownership and limits.
type sink struct {
	// ctx stops the removal of a tree an entry takes the place of, see
	// fsutil.RemoveAll.
	ctx  context.Context
	root *os.Root
	// tenant is the one the destination is written for, see
	// fsutil.Confined.Tenant.
	tenant fsutil.Tenant
	dest   string
	policy pb.ArchiveConflictPolicy
	// preserveFiles and preserveDirs take the permission bits of file and of
	// directory entries from the archive.
	preserveFiles bool
	preserveDirs  bool
	mode          os.FileMode // when != 0 overrides file permissions from the archive
	owner         osowner.Options
	acc           *accumulator
	skipped       []string
	links         []createdLink

	// mergeLinkedDirs lets a directory entry that meets a symlink go on through
	// it, as long as the root follows the link to a directory. Without it the
	// link is an entry in the way like any other and falls to the policy.
	mergeLinkedDirs bool
	// skipUnsafeLinks leaves out a symlink entry whose target is not confined
	// to the destination instead of failing the run, and records it.
	skipUnsafeLinks bool
	unsafeLinks     []SkippedLink
	// skipUnfollowed leaves out an entry whose way leads through a symlink of
	// the destination the root does not follow, instead of failing the run,
	// and records the link in unfollowed.
	skipUnfollowed bool
	unfollowed     []UnfollowedLink
	// stripAbsolute takes off the front of an absolute entry name what makes
	// it absolute, the way GNU tar does, instead of refusing it, and records
	// what it took off in stripped. See stripAbsolute.
	stripAbsolute bool
	stripped      []string
	// windows reads entry names and symlink targets with the path rules of
	// Windows, the system the archive is unpacked on then. See stripAbsolute
	// and linkTarget.
	windows bool
	// keepTimes gives files and directories the times their entries record.
	// A file takes them once it is written, a directory once the run is
	// through, see applyDirTimes: every entry created in it changes its time.
	// dirTimes holds them by physical path, as dirModes does.
	keepTimes bool
	dirTimes  map[string]entryTimes
	// stored holds what each file the run placed is, by its physical path,
	// once it is made: a hardlink entry of a tar is a copy of one of them,
	// see extractTarHardlink.
	stored map[string]fileKey
	// keepDirs fails the run where an entry that is not a directory meets a
	// directory, instead of taking the directory and all below it away.
	keepDirs bool
	// applyDestMode gives the destination the mode of the entry the archive has
	// for it, "./". Without it that entry is passed over.
	applyDestMode bool
	// destMode, where set, is told that mode instead of the destination being
	// given it, see TreeOptions.DestMode.
	destMode func(perm os.FileMode)
	// dirModes holds the directories whose owner the archive keeps from writing
	// into them, and the mode each of them is to end up with, and a destination
	// opened to its owner for the run, see openDest, with the mode it had. They
	// are noted by their physical path: an archive can name a directory in more
	// than one way. See setDirMode and physical.
	dirModes map[string]os.FileMode
	// undoCreated notes in created, in the order they come, the entries the
	// run puts where nothing stood, for removeCreated to take away again. They
	// are noted by their physical path as well.
	undoCreated bool
	created     []string
	// entryDir is the directory physicalEntry was asked about last, and what
	// it resolved to: the entries of an archive come directory by directory.
	entryDir entryDir

	// placed is told of every file the run creates, see TreeOptions.Placed.
	placed func(os.FileInfo)

	// hook is called at the points of a file entry hookPoint names. Tests
	// change the tree then.
	hook func(at hookPoint, target string)
}

// hookPoint is a moment in the placing of a file entry, see sink.hook.
type hookPoint int

const (
	// roomMade is when nothing stands under the name of the file any more,
	// and the file is not created yet.
	roomMade hookPoint = iota
	// fileWritten is when the file is written, and not given its mode and its
	// owner yet.
	fileWritten
)

type entryDir struct {
	known    bool
	name     string
	physical string
}

// entryTimes are the times an entry records. A zero time is one it does not
// record, and is left as it is.
type entryTimes struct {
	access   time.Time
	modified time.Time
}

// recordedTimes are the times of an entry that are given to what it creates.
// A time before 1970 is not, nor is 1970 itself, as go-getter had it: an
// archive written without times has zeros for them.
func recordedTimes(access, modified time.Time) entryTimes {
	var times entryTimes

	if access.Unix() > 0 {
		times.access = access
	}

	if modified.Unix() > 0 {
		times.modified = modified
	}

	return times
}

func (t entryTimes) zero() bool {
	return t.access.IsZero() && t.modified.IsZero()
}

// unfollowedLinkError tells of a symlink of the destination the root does not
// follow, standing where an entry needs a directory: it leads out of the
// destination, or nowhere.
type unfollowedLinkError struct {
	link string
	err  error
}

func (e *unfollowedLinkError) Error() string {
	return strconv.Quote(e.link) + " is a symlink that is not followed inside the destination: " + e.err.Error()
}

func (e *unfollowedLinkError) Unwrap() error {
	return e.err
}

// sourceError marks an error of the archive itself, see IsSourceError.
type sourceError struct {
	error
}

func (e sourceError) Unwrap() error {
	return e.error
}

func (e sourceError) Cause() error {
	return e.error
}

// IsSourceError reports whether err, returned by ExtractTree, comes from the
// archive rather than from the tree it is unpacked into: the format of the
// archive is not known, it cannot be read, or it has entries that cannot be
// placed inside the destination. Another archive may well do where this one
// does not. Any other error comes from the destination, which another archive
// meets as well.
func IsSourceError(err error) bool {
	var source sourceError

	return errors.As(err, &source)
}

// fromSource marks err as an error of the archive itself.
func fromSource(err error) error {
	if err == nil {
		return nil
	}

	return sourceError{err}
}

// createdLink records a symlink this run put on disk so its target can be
// checked again once the archive can no longer move anything.
//
// The link is found again by where it was stored, not by the name it came
// under: a later entry may point a symlink on the way elsewhere, and the name
// then leads to a link of the server.
type createdLink struct {
	name   string      // the name it came under, relative to the root
	path   string      // the physical path it was stored at
	target string      // literal target as it came out of the archive
	info   os.FileInfo // the link itself, to tell it from what takes its place
}

// safeEntryName validates an archive entry name and returns its path relative
// to the root (dest-prefixed). ok=false means the entry is a "." artifact and
// should be skipped silently. Absolute names and names escaping the
// destination through ".." are rejected (zip-slip); os.Root remains the hard
// boundary against symlink escapes below. With stripAbsolute, an absolute name
// is made relative first, and refused only when it escapes all the same.
//
// A name more than fsutil.MaxTreeDepth levels down, or longer than
// fsutil.MaxTreePath, is refused as well: the directories on the way to an
// entry are looked up and created one at a time, each by its path from the
// root, and an entry 4000 levels down took 35 s.
func (s *sink) safeEntryName(name string) (target string, ok bool, err error) {
	// Windows-produced archives may use backslashes as separators; normalize
	// so ".." segments hidden behind them are caught too.
	clean := strings.ReplaceAll(name, `\`, "/")

	// Before the name is cleaned: "/../x" cleans to "/x", and stripped of its
	// slash would no longer show that it leaves the destination.
	if s.stripAbsolute {
		var prefix string

		clean, prefix = stripAbsolute(clean, s.windows)
		if prefix != "" && !slices.Contains(s.stripped, prefix) {
			s.stripped = append(s.stripped, prefix)
		}
	}

	clean = path.Clean(clean)
	if clean == "." {
		return "", false, nil
	}

	if path.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, "../") {
		return "", false, fromSource(errors.Errorf("archive entry %q escapes the destination", name))
	}

	if strings.Count(clean, "/") >= fsutil.MaxTreeDepth {
		return "", false, fromSource(errors.Errorf(
			"archive entry %q is nested more than %d levels deep", fsutil.ShortPath(clean), fsutil.MaxTreeDepth,
		))
	}

	if len(clean) > fsutil.MaxTreePath {
		return "", false, fromSource(errors.Errorf(
			"archive entry %q has a path longer than %d bytes", fsutil.ShortPath(clean), fsutil.MaxTreePath,
		))
	}

	return path.Join(s.dest, clean), true, nil
}

// stripAbsolute takes off the front of name, with slashes for separators, what
// makes it absolute, and returns the rest along with what it took off: the
// leading slashes, and on Windows a volume name before them, a drive letter or
// the host and share of a UNC path. GNU tar unpacks such a name below the
// directory it unpacks into, and so do the tools that wrote archives for the
// daemon before.
func stripAbsolute(name string, windows bool) (rest, prefix string) {
	rest = name

	if windows {
		volume := windowsVolume(rest)
		rest, prefix = rest[len(volume):], volume
	}

	if trimmed := strings.TrimLeft(rest, "/"); trimmed != rest {
		rest, prefix = trimmed, prefix+"/"
	}

	return rest, prefix
}

// windowsVolume returns the volume name a Windows path, with slashes for
// separators, starts with: "C:" for a drive letter, "//host/share" for a UNC
// path, "//?/C:" for a device path.
func windowsVolume(name string) string {
	if len(name) >= 2 && name[1] == ':' && ('a' <= name[0]|0x20 && name[0]|0x20 <= 'z') {
		return name[:2]
	}

	if !strings.HasPrefix(name, "//") {
		return ""
	}

	host, rest, found := strings.Cut(name[2:], "/")
	if host == "" {
		return ""
	}

	if !found {
		return name
	}

	share, _, _ := strings.Cut(rest, "/")

	return name[:2+len(host)+1+len(share)]
}

func (s *sink) resolveConflict(target string, isDir bool) (skip, existed bool, err error) {
	existing, lstatErr := s.root.Lstat(target)
	if lstatErr != nil {
		if errors.Is(lstatErr, os.ErrNotExist) {
			return false, false, nil
		}

		if s.mergeLinkedDirs {
			if linkErr := s.linkOnTheWay(path.Dir(target)); linkErr != nil {
				return false, false, linkErr
			}
		}

		return false, false, errors.Wrapf(lstatErr, "failed to stat %q", target)
	}

	// An existing directory merging with a directory entry is not a conflict.
	if isDir && existing.IsDir() {
		return false, true, nil
	}

	if isDir && s.mergeLinkedDirs && existing.Mode()&os.ModeSymlink != 0 {
		return false, true, s.linkedDir(target)
	}

	switch s.policy {
	case pb.ArchiveConflictPolicy_ARCHIVE_CONFLICT_POLICY_SKIP:
		return true, true, nil
	case pb.ArchiveConflictPolicy_ARCHIVE_CONFLICT_POLICY_OVERWRITE:
		// What makes room may be a link the directory resolved last was
		// reached through.
		s.entryDir = entryDir{}

		if existing.IsDir() {
			if s.keepDirs {
				return false, true, errors.Errorf(
					"%q is a directory, and the archive has an entry under that name that is not one", target,
				)
			}

			removed := s.physical(target)

			// The tree is the tenant's, as deep and as wide as the tenant made
			// it: see fsutil.RemoveAll.
			if err := fsutil.RemoveAll(s.ctx, s.root, target); err != nil {
				return false, true, errors.WithMessagef(err, "failed to remove %q", target)
			}

			// The directories below went with it, and so do the modes noted
			// for them. Where the removal fails the notes stay: what is left
			// of the directories still gets its modes.
			s.forgetDirModes(removed)

			return false, false, nil
		}

		if err := s.root.Remove(target); err != nil {
			return false, true, errors.Wrapf(err, "failed to remove %q", target)
		}

		return false, false, nil
	default: // UNSPECIFIED and ERROR both fail fast, per the proto contract
		return false, true, errors.Errorf("destination entry %q already exists", target)
	}
}

// linkedDir reports why the symlink standing at target cannot take the place
// of a directory: the root does not follow it, or it leads to something else.
func (s *sink) linkedDir(target string) error {
	info, err := s.root.Stat(target)
	if err != nil {
		return &unfollowedLinkError{link: target, err: err}
	}

	if !info.IsDir() {
		return errors.Errorf("%q is a symlink that does not lead to a directory", target)
	}

	return nil
}

// linkOnTheWay names the first symlink on the way to dir that cannot take the
// place of a directory. The root refuses such a path as a whole, which does not
// say where on it the link stands.
func (s *sink) linkOnTheWay(dir string) error {
	passed := "."

	for _, name := range strings.Split(dir, "/") {
		passed = path.Join(passed, name)

		info, err := s.root.Lstat(passed)
		if err != nil {
			return nil
		}

		if info.Mode()&os.ModeSymlink == 0 {
			continue
		}

		if err := s.linkedDir(passed); err != nil {
			return err
		}
	}

	return nil
}

// leaveOut reports whether err tells of a symlink of the destination the run
// does not unpack through, and notes the entry as left out for it then.
func (s *sink) leaveOut(err error) bool {
	if !s.skipUnfollowed {
		return false
	}

	var unfollowed *unfollowedLinkError
	if !errors.As(err, &unfollowed) {
		return false
	}

	for i := range s.unfollowed {
		if s.unfollowed[i].Link == unfollowed.link {
			s.unfollowed[i].Entries++

			return true
		}
	}

	target, readErr := s.root.Readlink(unfollowed.link)
	if readErr != nil {
		target = "?"
	}

	s.unfollowed = append(s.unfollowed, UnfollowedLink{
		Link:    unfollowed.link,
		Target:  target,
		Entries: 1,
		Reason:  unfollowed.err.Error(),
	})

	return true
}

func (s *sink) filePerm(archiveMode os.FileMode) os.FileMode {
	if s.mode != 0 {
		return s.mode
	}
	if s.preserveFiles && archiveMode.Perm() != 0 {
		return archiveMode.Perm()
	}

	return defaultFilePerm
}

func (s *sink) dirPerm(archiveMode os.FileMode) os.FileMode {
	if s.preserveDirs && archiveMode.Perm() != 0 {
		return archiveMode.Perm()
	}

	return defaultDirPerm
}

func (s *sink) putDir(name string, archiveMode os.FileMode, times entryTimes) error {
	err := s.placeDir(name, archiveMode, times)
	if s.leaveOut(err) {
		return nil
	}

	return err
}

func (s *sink) placeDir(name string, archiveMode os.FileMode, times entryTimes) error {
	target, ok, err := s.safeEntryName(name)
	if err != nil {
		return err
	}
	if !ok {
		return s.placeDest(archiveMode, times)
	}

	// Looked at before the conflict is resolved: a directory that replaces a
	// file is no more new to the destination than a file that does.
	fresh := s.undoCreated && s.absent(target)

	skip, existed, err := s.resolveConflict(target, true)
	if err != nil {
		return err
	}
	if skip {
		s.skipped = append(s.skipped, name)

		return nil
	}

	// A symlink of the tree, or one the archive made, may lead to the
	// destination itself: the entry is then one for the destination, and the
	// mode it has is told as the one of "./" is.
	if existed && s.destMode != nil {
		dest, err := s.isDest(target)
		if err != nil {
			return err
		}

		if dest {
			if err := s.placeDest(archiveMode, times); err != nil {
				return err
			}

			return s.acc.addEntry(name, 0)
		}
	}

	perm := s.dirPerm(archiveMode)

	// The directories on the way are only implied by this entry and get the
	// default mode, not the one the archive has for the directory itself.
	if err := s.ensureParent(target); err != nil {
		return err
	}

	if err := s.mkdirAll(target, perm|ownerDirAccess, fresh); err != nil {
		return err
	}

	// A directory that was there keeps its mode unless the permissions of the
	// archive are asked for and the entry has some: the default is for a
	// directory that is created.
	if !existed || (s.preserveDirs && archiveMode.Perm() != 0) {
		if err := s.setDirMode(target, perm); err != nil {
			return err
		}
	}

	if err := osowner.ApplyToPathInRoot(s.root, target, s.owner); err != nil {
		return errors.Wrapf(err, "failed to apply owner to %q", target)
	}

	s.noteDirTimes(target, times)

	return s.acc.addEntry(name, 0)
}

// placeDest deals with an entry an archive has for the destination itself:
// "./", or the name of a directory that is the destination, see isDest. The
// destination takes the times of the entry and, without destMode, its mode.
// With destMode the mode is told instead, see openDest. The owner is not given
// either way: the destination is the caller's to hand over.
func (s *sink) placeDest(archiveMode os.FileMode, times entryTimes) error {
	if !s.applyDestMode {
		return nil
	}

	s.noteDirTimes(s.dest, times)

	// An entry without permission bits records none, here as in dirPerm.
	if !s.preserveDirs || archiveMode.Perm() == 0 {
		return nil
	}

	if s.destMode == nil {
		return s.setDirMode(s.dest, archiveMode.Perm())
	}

	s.destMode(archiveMode.Perm())

	return s.openDest()
}

// isDest reports whether the directory at target is the destination itself,
// the same device and inode: whatever names lead to it, the entry is one for
// the destination then.
func (s *sink) isDest(target string) (bool, error) {
	dest, err := s.root.Stat(s.dest)
	if err != nil {
		return false, errors.Wrapf(err, "failed to stat directory %q", s.dest)
	}

	info, err := s.root.Stat(target)
	if err != nil {
		return false, errors.Wrapf(err, "failed to stat directory %q", target)
	}

	return os.SameFile(dest, info), nil
}

// openDest opens the destination to its owner for the rest of the run where
// the tar lists it and its mode is told rather than given, see
// TreeOptions.DestMode. A destination its owner may not write into, as one an
// earlier tar listed with 0555, is given its mode with the access of its owner
// added, nothing for anyone else, and is held to its mode as setDirMode holds
// a directory: it takes it back once the run is through, whether the run goes
// through or not. A daemon that is not root could not unpack the entries after
// this one into it otherwise.
//
// A destination open to its owner already, as one locked to root with 0700,
// is left as it is.
func (s *sink) openDest() error {
	info, err := s.root.Stat(s.dest)
	if err != nil {
		return errors.Wrapf(err, "failed to stat directory %q", s.dest)
	}

	mode := info.Mode() & (os.ModePerm | os.ModeSetuid | os.ModeSetgid | os.ModeSticky)
	if mode&ownerDirAccess == ownerDirAccess {
		return nil
	}

	return s.setDirMode(s.dest, mode)
}

// noteDirTimes notes the times the entry of the directory at target records,
// for applyDirTimes.
func (s *sink) noteDirTimes(target string, times entryTimes) {
	if !s.keepTimes || times.zero() {
		return
	}

	if s.dirTimes == nil {
		s.dirTimes = make(map[string]entryTimes)
	}

	s.dirTimes[s.physical(target)] = times
}

// applyDirTimes gives the directories the times their entries record, the
// deepest first, once nothing is written into them any more. What stands
// where a directory was noted is given them only while it is a directory, and
// through a descriptor of its own, see setDirTimes: a symlink is never
// touched, nor a file a symlink put there since leads to.
func (s *sink) applyDirTimes() error {
	dirs := slices.SortedFunc(maps.Keys(s.dirTimes), func(a, b string) int {
		return cmp.Or(cmp.Compare(dirDepth(b), dirDepth(a)), cmp.Compare(a, b))
	})

	for _, dir := range dirs {
		held, err := s.heldDir(dir)
		if err != nil {
			return err
		}
		if !held {
			continue
		}

		if err := setDirTimes(s.root, dir, s.dirTimes[dir]); err != nil {
			return errors.Wrapf(err, "failed to set the times of directory %q", dir)
		}
	}

	return nil
}

// setDirMode gives the directory at target the mode perm.
//
// A mode that keeps the owner of the directory from writing into it is not
// applied right away. The entries of the directory come after its own, and a
// daemon that is not root could no longer create them: the directory stays
// open to its owner, and to nobody the mode does not name, until applyDirModes
// settles it.
//
// The mode an archive has for a directory last is the one it ends up with,
// under whichever of its names the entries come.
func (s *sink) setDirMode(target string, perm os.FileMode) error {
	held := perm&ownerDirAccess != ownerDirAccess

	// The path is resolved only where there is a note to take or to drop: the
	// directories of an archive that closes none of them cost nothing more.
	var dir string

	if held || len(s.dirModes) > 0 {
		dir = s.physical(target)
		delete(s.dirModes, dir)
	}

	if err := chmodDir(s.root, target, perm|ownerDirAccess); err != nil {
		return errors.Wrapf(err, "failed to chmod directory %q", target)
	}

	if !held {
		return nil
	}

	if s.dirModes == nil {
		s.dirModes = make(map[string]os.FileMode)
	}

	s.dirModes[dir] = perm

	return nil
}

// physical returns the path of what target names with every symlink on the
// way to it, and the one it may end in, resolved.
//
// The notes the sink keeps for later go by it. An entry reaches a directory
// through whatever links stand in the tree, and a later entry may take such a
// link away or point it elsewhere: the name the first entry came under then
// leads to nothing, or to another directory. The physical path goes on naming
// the same one. It is also one for all the names of a directory, which is how
// two entries about the same directory are found to be.
//
// A path that does not resolve is returned as it is: what it leads to is for
// the root to say.
func (s *sink) physical(target string) string {
	resolved, err := s.resolveLinkTarget(".", target)
	if err != nil {
		return target
	}

	return resolved
}

// physicalEntry is physical for an entry that is not followed itself: a file,
// or a symlink the archive stores.
func (s *sink) physicalEntry(target string) string {
	dir := path.Dir(target)

	if !s.entryDir.known || s.entryDir.name != dir {
		s.entryDir = entryDir{known: true, name: dir, physical: s.physical(dir)}
	}

	return path.Join(s.entryDir.physical, path.Base(target))
}

// below reports whether name is dir or lies inside it. Both are paths relative
// to the root, and "." holds them all.
func below(dir, name string) bool {
	return dir == "." || name == dir || strings.HasPrefix(name, dir+"/")
}

// applyDirModes gives the directories the modes setDirMode held back, the
// deepest first: a directory is reached through the ones above it, and one of
// those may be about to become impassable.
//
// It goes through all of them whatever becomes of one, and returns the first
// error. The modes stay noted: see openDirModes.
func (s *sink) applyDirModes() error {
	dirs := slices.SortedFunc(maps.Keys(s.dirModes), func(a, b string) int {
		return cmp.Or(cmp.Compare(dirDepth(b), dirDepth(a)), cmp.Compare(a, b))
	})

	var firstErr error

	for _, dir := range dirs {
		held, err := s.heldDir(dir)
		if err != nil && firstErr == nil {
			firstErr = err
		}
		if !held {
			continue
		}

		if err := chmodDir(s.root, dir, s.dirModes[dir]); err != nil && firstErr == nil {
			firstErr = errors.Wrapf(err, "failed to chmod directory %q", dir)
		}
	}

	return firstErr
}

// openDirModes takes back what applyDirModes did, the shallowest directory
// first: each is opened to its owner again the way setDirMode leaves it, for
// what is in it to be taken away.
func (s *sink) openDirModes() {
	dirs := slices.SortedFunc(maps.Keys(s.dirModes), func(a, b string) int {
		return cmp.Or(cmp.Compare(dirDepth(a), dirDepth(b)), cmp.Compare(a, b))
	})

	for _, dir := range dirs {
		if held, _ := s.heldDir(dir); held {
			_ = chmodDir(s.root, dir, s.dirModes[dir]|ownerDirAccess)
		}
	}
}

// heldDir reports whether a directory stands where a mode was noted for one.
// What stands there by now need not be the directory the mode was noted for: a
// run that failed has taken away what it created, and the owner of the tree may
// have put something else in its place, or in the place of one on the way to
// it. Nothing is to be done about such a path.
//
// A path that cannot be looked at is another matter: the directory may well be
// there and go without its mode, and that is returned as an error.
func (s *sink) heldDir(dir string) (bool, error) {
	info, err := s.root.Lstat(dir)

	switch {
	case err == nil:
		return info.IsDir(), nil
	case errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR):
		return false, nil
	default:
		return false, errors.Wrapf(err, "failed to stat directory %q", dir)
	}
}

// forgetDirModes drops the modes held back, and the times noted, for the
// directory with the physical path dir and for the ones below it, which have
// been taken away.
func (s *sink) forgetDirModes(dir string) {
	for held := range s.dirModes {
		if below(dir, held) {
			delete(s.dirModes, held)
		}
	}

	for noted := range s.dirTimes {
		if below(dir, noted) {
			delete(s.dirTimes, noted)
		}
	}
}

// dirDepth is the number of directories on the way from the root to target,
// target included.
func dirDepth(target string) int {
	if target == "." {
		return 0
	}

	return strings.Count(target, "/") + 1
}

func (s *sink) putFile(name string, archiveMode os.FileMode, times entryTimes, r io.Reader) error {
	err := s.placeFile(name, archiveMode, times, r)
	if s.leaveOut(err) {
		return skipEntry(r)
	}

	return err
}

// skipEntry consumes what is left of the body of an entry that is not placed:
// a sequential reader has to get past it to the next one.
func skipEntry(r io.Reader) error {
	_, err := io.Copy(io.Discard, r)

	return fromSource(errors.Wrap(err, "failed to skip archive entry"))
}

func (s *sink) placeFile(name string, archiveMode os.FileMode, times entryTimes, r io.Reader) error {
	target, ok, err := s.safeEntryName(name)
	if err != nil {
		return err
	}
	if !ok {
		// A "." entry still has to be consumed by sequential readers; the
		// caller passes the reader and drains it here.
		return skipEntry(r)
	}

	fresh := s.undoCreated && s.absent(target)

	skip, _, err := s.resolveConflict(target, false)
	if err != nil {
		return err
	}
	if skip {
		s.skipped = append(s.skipped, name)

		return skipEntry(r)
	}

	perm := s.filePerm(archiveMode)

	if err := s.ensureParent(target); err != nil {
		return err
	}

	if s.hook != nil {
		s.hook(roomMade, target)
	}

	// The file is created anew where resolveConflict has made room: whatever
	// turns up under its name meanwhile is not written into. That may be a
	// hard link to a file of the node, or a FIFO that would hold the run up.
	out, err := s.root.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			return errors.Wrapf(err, "failed to create file %q, something was put under its name meanwhile", target)
		}

		return errors.Wrapf(err, "failed to create file %q", target)
	}

	if fresh {
		s.created = append(s.created, s.physicalEntry(target))
	}

	body := &entryReader{r: r}
	n, copyErr := io.Copy(out, io.LimitReader(body, s.acc.bytesLeft()+1))

	if s.hook != nil {
		s.hook(fileWritten, target)
	}

	// The mode, the owner and the times are given through the file itself: its
	// name is the tenant's to put something else under by now. OpenFile
	// applies umask; chmod for the exact requested permissions. Nothing is
	// written into the file once it has its times.
	var settleErr error
	if copyErr == nil {
		settleErr = s.settleFile(out, target, perm, times)
	}

	closeErr := out.Close()

	if copyErr != nil {
		_ = s.root.Remove(target)

		if body.err != nil {
			return fromSource(errors.Wrapf(copyErr, "failed to read archive entry %q", name))
		}

		return errors.Wrapf(copyErr, "failed to write file %q", target)
	}
	if closeErr != nil {
		_ = s.root.Remove(target)

		return errors.Wrapf(closeErr, "failed to close file %q", target)
	}

	if err := s.acc.addEntry(name, n); err != nil {
		_ = s.root.Remove(target)

		return err
	}

	return settleErr
}

// entryReader is the body of an entry, keeping the error reading it failed
// with: a copy that fails is the fault of the archive or of the destination,
// and only the reader can tell which.
type entryReader struct {
	r   io.Reader
	err error
}

func (e *entryReader) Read(p []byte) (int, error) {
	n, err := e.r.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		e.err = err
	}

	return n, err
}

// settleFile gives the file at hand, written at target, its mode, its owner and
// the times of its entry, and notes what it is for the hardlink entries of a
// tar that copy it, see stored.
func (s *sink) settleFile(out *os.File, target string, perm os.FileMode, times entryTimes) error {
	if err := out.Chmod(perm); err != nil {
		return errors.Wrapf(err, "failed to chmod file %q", target)
	}

	if err := osowner.ApplyToFile(out, s.owner); err != nil {
		return errors.WithMessagef(err, "failed to apply owner to %q", target)
	}

	if s.keepTimes && !times.zero() {
		if err := fsutil.SetFileTimes(out, times.access, times.modified); err != nil {
			return errors.WithMessagef(err, "failed to set the times of file %q", target)
		}
	}

	if s.stored == nil && s.placed == nil {
		return nil
	}

	info, err := out.Stat()
	if err != nil {
		return errors.Wrapf(err, "failed to stat file %q", target)
	}

	if s.placed != nil {
		s.placed(info)
	}

	if key, ok := keyOf(info); ok && s.stored != nil {
		s.stored[s.physicalEntry(target)] = key
	}

	return nil
}

// maxSymlinkResolveHops bounds symlink expansion while validating a link
// target. It matches os.Root's own rootMaxSymlinks, so a target accepted here
// is one os.Root will also agree to resolve later.
const maxSymlinkResolveHops = 8

func (s *sink) withinDest(resolved string) bool {
	if s.dest == "." {
		return resolved != ".." && !strings.HasPrefix(resolved, "../")
	}

	return resolved == s.dest || strings.HasPrefix(resolved, s.dest+"/")
}

// resolveLinkTarget resolves linkTarget, with slashes for separators, the way
// the system would: relative to the directory holding the link, expanding any
// path component that is itself a symlink already present under the root.
//
// Resolving lexically is not enough on Unix. An archive can first store
// dst/a/b/l with target "../..", which cleans to dst and is accepted, and then
// store dst/esc with target "a/b/l/../../../x". That cleans to dst/x —
// apparently inside the destination — while the kernel walks it to three levels
// above the work directory, leaving an escaping symlink on disk for whatever
// reads that tree without os.Root.
//
// On Windows it is the lexical path that counts, see resolveOnWindows.
func (s *sink) resolveLinkTarget(linkDir, linkTarget string) (string, error) {
	if s.windows {
		return s.resolveOnWindows(linkDir, linkTarget)
	}

	cur := linkDir
	pending := strings.Split(linkTarget, "/")
	hops := 0

	for len(pending) > 0 {
		part := pending[0]
		pending = pending[1:]

		switch part {
		case "", ".":
			continue
		case "..":
			// Above the root there is nothing of the destination left: the
			// root is the directory the request is confined to.
			if cur == "." {
				return "", errors.New("symlink target escapes the destination")
			}
			cur = path.Dir(cur)

			continue
		}

		next := part
		if cur != "." {
			next = path.Join(cur, part)
		}

		info, statErr := s.root.Lstat(next)
		if statErr != nil || info.Mode()&os.ModeSymlink == 0 {
			// Missing entries resolve literally: the archive may create them
			// later, and a dangling link is not by itself an escape.
			cur = next

			continue
		}

		hops++
		if hops > maxSymlinkResolveHops {
			return "", errors.New("symlink target crosses too many links")
		}

		nested, err := s.crossedLinkTarget(next)
		if err != nil {
			return "", err
		}

		// The kernel replaces the link with its target resolved from the
		// directory holding it, so cur stays put and the target is spliced in
		// front of what is left to walk.
		pending = append(strings.Split(nested, "/"), pending...)
	}

	return cur, nil
}

// resolveOnWindows is resolveLinkTarget by the path rules of Windows.
//
// Windows cleans a path lexically before it follows the links on it, and does
// so again with the target of every link it meets: the target takes the place
// of the link in the path, and the ".." in it, as in the rest of the path, take
// off the name before them as written. "l\..\..\x" is "..\x" whatever l leads
// to, and os.Root resolves names the same way there. Resolved the way Unix
// does, that target would seem to stay inside when l leads deep enough.
func (s *sink) resolveOnWindows(linkDir, linkTarget string) (string, error) {
	joined := path.Join(linkDir, linkTarget)
	hops := 0

walk:
	for {
		if joined == ".." || strings.HasPrefix(joined, "../") {
			return "", errors.New("symlink target escapes the destination")
		}

		parts := strings.Split(joined, "/")
		cur := "."

		for i, part := range parts {
			next := path.Join(cur, part)

			info, statErr := s.root.Lstat(next)
			if statErr != nil || info.Mode()&os.ModeSymlink == 0 {
				cur = next

				continue
			}

			hops++
			if hops > maxSymlinkResolveHops {
				return "", errors.New("symlink target crosses too many links")
			}

			nested, err := s.crossedLinkTarget(next)
			if err != nil {
				return "", err
			}

			joined = path.Join(append([]string{cur, nested}, parts[i+1:]...)...)

			continue walk
		}

		return cur, nil
	}
}

// crossedLinkTarget reads the target of the symlink name a target resolved
// through crosses, as linkTarget reads the one of an entry. A link that leads
// elsewhere than to a place relative to the directory holding it is not
// followed: where it leads is none of the destination.
func (s *sink) crossedLinkTarget(name string) (string, error) {
	nested, err := s.root.Readlink(name)
	if err != nil {
		return "", errors.Wrapf(err, "failed to read symlink %q", name)
	}

	nested, unplaced := s.linkTarget(nested)
	if unplaced != nil {
		return "", errors.New(unplaced.crossed)
	}

	return nested, nil
}

// unplacedTarget is a kind of symlink target that leads elsewhere than to a
// place relative to the directory holding the link, see linkTarget.
type unplacedTarget struct {
	own     string // why the target of an entry is refused
	crossed string // why a target is refused that crosses a link with it
}

var (
	absoluteTarget = &unplacedTarget{
		own:     "absolute symlink target",
		crossed: "symlink target crosses an absolute symlink",
	}
	volumeTarget = &unplacedTarget{
		own:     "symlink target names a volume",
		crossed: "symlink target crosses a symlink to a volume",
	}
	streamTarget = &unplacedTarget{
		own:     "symlink target names a file stream",
		crossed: "symlink target crosses a symlink to a file stream",
	}
)

// linkTarget reads target, the target of a symlink, by the path rules of the
// system the archive is unpacked on, and returns it with slashes for
// separators. A target that does not lead to a place relative to the directory
// holding the link is refused, and what kind it is returned.
//
// On Unix that is an absolute one; "\" is a character of a name there, and
// "..\x" one name. Windows takes "\" for a separator, as safeEntryName does
// with entry names, and has more ways to name a place of its own: a volume
// name, a drive letter also before a relative path ("C:x" is relative to the
// current directory of drive C), the host and share of a UNC path, a device
// path ("\\?\", "\\.\"); a leading separator, which starts at the root of the
// drive; and a colon in a name, which names a stream of a file, or a drive.
// None of these is found inside the destination, so any is refused.
func (s *sink) linkTarget(target string) (string, *unplacedTarget) {
	if !s.windows {
		if path.IsAbs(target) {
			return "", absoluteTarget
		}

		return target, nil
	}

	normalized := strings.ReplaceAll(target, `\`, "/")

	switch {
	case windowsVolume(normalized) != "":
		return "", volumeTarget
	case strings.HasPrefix(normalized, "/"):
		return "", absoluteTarget
	case strings.Contains(normalized, ":"):
		return "", streamTarget
	}

	return normalized, nil
}

// checkLinkTarget reports whether the symlink stored at linkPath with the given
// literal target stays inside the destination.
//
// The directory holding the link is resolved first: os.Root creates the link in
// the directory linkPath resolves to, so a parent component that is itself a
// symlink moves the link — and with it what every ".." in its target pops off.
// An archive storing "s -> ." and then "s/l -> ../x" has os.Root put l next to
// s instead of below it, which turns a target the lexical path says is inside
// the destination into one that leaves it.
func (s *sink) checkLinkTarget(linkPath, linkTarget string) error {
	target, unplaced := s.linkTarget(linkTarget)
	if unplaced != nil {
		return errors.New(unplaced.own)
	}

	linkDir, err := s.resolveLinkTarget(".", path.Dir(linkPath))
	if err != nil {
		return err
	}

	resolved, err := s.resolveLinkTarget(linkDir, target)
	if err != nil {
		return err
	}
	if !s.withinDest(resolved) {
		return errors.New("symlink target escapes the destination")
	}

	return nil
}

// revalidateLinks checks every symlink this run created once more, against the
// finished tree.
//
// checkLinkTarget can only see the tree as it stands when the entry arrives. A
// later entry can turn a component an earlier target resolved through into a
// symlink of its own — either by being stored after it or by replacing a
// directory under the overwrite policy — so two links that are each confined on
// their own combine into one that is not.
//
// A link that fails invalidates the whole run, so every link it created is
// removed: the checks are order dependent, and dropping only the offenders
// would leave the links validated before them resting on a tree that changed
// underneath.
func (s *sink) revalidateLinks() error {
	for _, l := range s.links {
		if !s.linkStays(l) {
			continue
		}

		if err := s.checkLinkTarget(l.path, l.target); err != nil {
			s.removeCreatedLinks()

			return fromSource(errors.Wrapf(err, "symlink %q", l.name))
		}
	}

	return nil
}

func (s *sink) removeCreatedLinks() {
	for _, l := range s.links {
		if s.linkStays(l) {
			_ = s.root.Remove(l.path)
		}
	}
}

// linkStays reports whether the link l is still where it was stored. A later
// entry may have taken it away again (an overwritten directory takes its whole
// subtree with it), and whatever sits there now belongs to that entry, not to
// this one.
func (s *sink) linkStays(l createdLink) bool {
	info, err := s.root.Lstat(l.path)

	return err == nil && info.Mode()&os.ModeSymlink != 0 && os.SameFile(info, l.info)
}

func (s *sink) putSymlink(name, linkTarget string) error {
	err := s.placeSymlink(name, linkTarget)
	if s.leaveOut(err) {
		return nil
	}

	return err
}

func (s *sink) placeSymlink(name, linkTarget string) error {
	target, ok, err := s.safeEntryName(name)
	if err != nil {
		return err
	}
	if !ok {
		return nil
	}

	if err := s.checkLinkTarget(target, linkTarget); err != nil {
		if s.skipUnsafeLinks {
			s.unsafeLinks = append(s.unsafeLinks, SkippedLink{Name: name, Target: linkTarget, Reason: err.Error()})

			return nil
		}

		return fromSource(errors.Wrapf(err, "archive entry %q", name))
	}

	fresh := s.undoCreated && s.absent(target)

	skip, _, err := s.resolveConflict(target, false)
	if err != nil {
		return err
	}
	if skip {
		s.skipped = append(s.skipped, name)

		return nil
	}

	if err := s.ensureParent(target); err != nil {
		return err
	}

	if err := s.root.Symlink(linkTarget, target); err != nil {
		return errors.Wrapf(err, "failed to create symlink %q", target)
	}

	stored := s.physicalEntry(target)

	if fresh {
		s.created = append(s.created, stored)
	}

	// A link that cannot be told apart later is not checked again either, and
	// does not stay.
	info, err := s.root.Lstat(stored)
	if err != nil {
		_ = s.root.Remove(stored)

		return errors.Wrapf(err, "failed to stat symlink %q", target)
	}

	s.links = append(s.links, createdLink{name: target, path: stored, target: linkTarget, info: info})

	if err := osowner.ApplyToPathInRoot(s.root, target, s.owner); err != nil {
		return errors.Wrapf(err, "failed to apply owner to %q", target)
	}

	return s.acc.addEntry(name, 0)
}

func (s *sink) ensureParent(target string) error {
	parent := path.Dir(target)
	if parent == "." || parent == "/" {
		return nil
	}

	return s.mkdirAll(parent, defaultDirPerm, s.undoCreated)
}

// mkdirAll creates dir and the directories on the way to it. With undo, the
// ones that were not there are noted for removeCreated.
func (s *sink) mkdirAll(dir string, perm os.FileMode, undo bool) error {
	created, err := mkdirAllOwned(s.root, dir, perm, s.owner)
	if undo {
		// Each directory created lies in the one created before it, and is
		// resolved from there rather than from the root again: resolved from
		// the root, an entry 1023 levels down whose directories the archive
		// does not list took 215 s.
		var physical string

		for i, segment := range created {
			if i == 0 {
				physical = s.physical(segment)
			} else if resolved, resolveErr := s.resolveLinkTarget(physical, path.Base(segment)); resolveErr == nil {
				physical = resolved
			} else {
				physical = segment
			}

			s.created = append(s.created, physical)
		}
	}

	if err == nil || !s.mergeLinkedDirs {
		return err
	}

	if linkErr := s.linkOnTheWay(dir); linkErr != nil {
		return linkErr
	}

	return err
}

// mkdirAllOwned creates rel and applies perm and the owner to exactly the
// directories it had to create, leaving pre-existing (often shared) parents
// alone. Without the owner, a game server running as an unprivileged su_user
// cannot traverse into the tree the daemon just unpacked for it.
//
// The directories are created one at a time, and each takes its mode before
// the next is created in it. Creating a directory is subject to the umask of
// the daemon, which would otherwise decide who gets into a directory an entry
// only implies, and one that keeps the owner from writing (0200) would leave
// the daemon unable to create the next directory on the way.
//
// It returns the directories that were not there before, the shallowest first,
// also when it fails: some of them may have been created by then.
func mkdirAllOwned(root *os.Root, rel string, perm os.FileMode, owner osowner.Options) ([]string, error) {
	missing, err := osowner.MissingSegmentsInRoot(root, rel)
	if err != nil {
		return nil, errors.Wrapf(err, "failed to inspect directory %q", rel)
	}

	created := make([]string, 0, len(missing))

	for _, segment := range missing {
		if err := root.Mkdir(segment, perm); err != nil {
			return created, errors.Wrapf(err, "failed to create directory %q", segment)
		}

		created = append(created, segment)

		if err := chmodDir(root, segment, perm); err != nil {
			return created, errors.Wrapf(err, "failed to chmod directory %q", segment)
		}

		if err := osowner.ApplyToPathInRoot(root, segment, owner); err != nil {
			return created, errors.Wrapf(err, "failed to apply owner to %q", segment)
		}
	}

	// What was there is not looked into above: a file, or a symlink the root
	// does not follow, where a directory is wanted still fails here.
	if err := root.MkdirAll(rel, perm); err != nil {
		return created, errors.Wrapf(err, "failed to create directory %q", rel)
	}

	return created, nil
}

// absent reports whether nothing stands at target.
func (s *sink) absent(target string) bool {
	_, err := s.root.Lstat(target)

	return errors.Is(err, os.ErrNotExist)
}

// removeCreated takes away what the run put where nothing stood before, the
// last entry first: a directory is empty by the time its turn comes. What does
// not go stays, such as a directory somebody else has written into meanwhile.
//
// The entries are taken away where they were created. The name one of them
// came under may lead elsewhere by now, to what the run never touched: a later
// entry may have replaced a link on the way.
//
// An entry the run replaced is not among them. What stood under its name is
// gone, and taking the entry away as well would leave nothing there at all.
func (s *sink) removeCreated() {
	for _, target := range slices.Backward(s.created) {
		_ = s.root.Remove(target)
	}

	s.created = nil
}

// Extract unpacks archive_path into destination. See the package doc for the
// confinement model and safeEntryName for the zip-slip rules.
func Extract(
	ctx context.Context,
	workDir string,
	p *pb.ExtractArchiveParams,
	progress ProgressFunc,
	confineOpts ...fsutil.ConfineOption,
) (*Result, error) {
	if err := ctx.Err(); err != nil {
		return nil, errors.Wrap(err, "extract archive canceled")
	}

	confiner := fsutil.NewConfiner(workDir, confineOpts...)

	// The archive file and the tree it is unpacked into are placed separately:
	// they need not belong to the same game server directory.
	archive, err := confiner.Resolve(p.GetArchivePath(), fsutil.TargetEntry)
	if err != nil {
		return nil, err
	}
	defer archive.Close()

	archiveRel := archive.Rel

	dest, err := confiner.ResolveChange(p.GetDestination(), fsutil.TargetTree)
	if err != nil {
		return nil, err
	}
	defer dest.Close()

	root, destRel := dest.Root, dest.Rel

	if err := prepareDestination(root, destRel, p); err != nil {
		return nil, err
	}

	// The archive is read for the tenant, who may have named a FIFO or a hard
	// link to an archive of the node.
	archiveFile, archiveInfo, err := fsutil.OpenOwnFile(archive.Root, archive.Tenant, archiveRel)
	if err != nil {
		return nil, errors.WithMessagef(err, "failed to open archive %q", p.GetArchivePath())
	}
	defer archiveFile.Close()

	// The proto lets the request leave the format unset and expects the daemon
	// to work it out from the content or the file name.
	format := p.GetFormat()
	if format == pb.ArchiveFormat_ARCHIVE_FORMAT_UNSPECIFIED {
		if format, err = detectFormat(archiveFile, archiveRel); err != nil {
			return nil, err
		}
	}

	class, err := classify(format)
	if err != nil {
		return nil, err
	}

	s := &sink{
		ctx:           ctx,
		root:          root,
		tenant:        dest.Tenant,
		dest:          destRel,
		policy:        p.GetConflictPolicy(),
		preserveFiles: p.GetPreservePermissions(),
		preserveDirs:  p.GetPreservePermissions(),
		mode:          os.FileMode(p.GetMode()).Perm(),
		owner:         ownerOptions(p.GetOwnerUser(), p.GetOwnerUid(), p.GetOwnerGid()),
		acc:           newAccumulator(p.GetMaxTotalBytes(), p.GetMaxFiles(), progress),
		windows:       runtime.GOOS == "windows",
	}

	extractErr := extractEntries(ctx, archiveFile, archiveRel, class, format, s)

	// Symlink confinement is only settled once the archive can no longer move
	// anything, so it is decided here — including for a run that failed, which
	// leaves its partial tree behind and must not leave an escaping link in it.
	linkErr := s.revalidateLinks()

	// After the links: taking one away needs a directory that can be written
	// to. A run that failed settles the modes as well, so that no directory is
	// left more open to its owner than the archive has it.
	modeErr := s.applyDirModes()

	if extractErr != nil {
		return nil, extractErr
	}
	if linkErr != nil {
		return nil, linkErr
	}
	if modeErr != nil {
		return nil, modeErr
	}

	return &Result{
		FilesProcessed: s.acc.files,
		BytesProcessed: s.acc.bytes,
		// The proto defines archive_size as the source archive when extracting.
		ArchiveSize: archiveInfo.Size(),
		Skipped:     s.skipped,
		Format:      format,
	}, nil
}

func prepareDestination(root *os.Root, destRel string, p *pb.ExtractArchiveParams) error {
	info, err := root.Stat(destRel)
	switch {
	case err == nil:
		if !info.IsDir() {
			return errors.Errorf("destination %q is not a directory", p.GetDestination())
		}

		return nil
	case errors.Is(err, os.ErrNotExist):
		if !p.GetCreateDestination() {
			return errors.Errorf(
				"destination %q does not exist and create_destination is disabled", p.GetDestination(),
			)
		}

		owner := ownerOptions(p.GetOwnerUser(), p.GetOwnerUid(), p.GetOwnerGid())
		if _, err := mkdirAllOwned(root, destRel, defaultDirPerm, owner); err != nil {
			return errors.Wrapf(err, "failed to create destination %q", p.GetDestination())
		}

		return nil
	default:
		return errors.Wrapf(err, "failed to stat destination %q", p.GetDestination())
	}
}
