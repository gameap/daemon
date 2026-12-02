// Package osowner resolves and applies file ownership for paths created by
// the daemon on behalf of API requests (file uploads, mkdir, etc).
//
// The daemon typically runs as root and writes files into game-server
// directories owned by an unprivileged user. Without chown, those files
// become readable only by root and the game server (running as e.g. gameap)
// cannot read them. This package wraps user.Lookup + Lchown with the
// existing isRootUser/Windows no-op build constraints.
//
// ApplyGroupSharedRecursiveInRoot covers a different case: a single directory
// shared by several su_users (the steamcmd directory, which steamcmd
// self-updates). It keeps the owner but adds setgid + group rwx so every
// su_user in the shared group can write there.
//
// Whatever changes a whole tree takes the *os.Root the caller opened that tree
// through, never its path. The trees in question are written by the tenants of
// the game servers, and a path is resolved anew by every call: a symlink put
// in place of the directory would hand the tree it names to the game server
// user.
package osowner

import (
	"errors"
	"os"
	"os/user"
	"path"
	"path/filepath"
	"strconv"
	"sync"

	log "github.com/sirupsen/logrus"
)

// Options carries the owner information sent over the wire from the API.
// User takes precedence; UID/GID are an escape hatch for callers that
// already know numeric IDs.
type Options struct {
	User string
	UID  int32
	GID  int32

	// Group is an optional group name used only by
	// ApplyGroupSharedRecursiveInRoot to override which group a shared tree
	// (e.g. the steamcmd directory) is shared with. Empty falls back to User's
	// primary group, then GID.
	Group string

	// resolved marks uid and gid as what User was looked up to, see Resolved.
	resolved bool
	uid      int
	gid      int
}

// IsZero reports whether no ownership info was supplied. Callers can short
// circuit on this before doing any work.
func (o Options) IsZero() bool {
	return o.User == "" && o.UID == 0 && o.GID == 0
}

// Resolve converts Options into numeric uid/gid. Returns ok=false when
// Options is zero or the daemon is not running as root (chown is a no-op
// for non-root daemons — same gate as the existing install_server.go path).
func Resolve(opts Options) (uid, gid int, ok bool, err error) {
	if opts.IsZero() {
		return 0, 0, false, nil
	}
	if !isRootUser() {
		return 0, 0, false, nil
	}

	if opts.resolved {
		return opts.uid, opts.gid, true, nil
	}

	if opts.User != "" {
		systemUser, lookupErr := user.Lookup(opts.User)
		if lookupErr != nil {
			return 0, 0, false, lookupErr
		}

		uid, err = strconv.Atoi(systemUser.Uid)
		if err != nil {
			return 0, 0, false, err
		}
		gid, err = strconv.Atoi(systemUser.Gid)
		if err != nil {
			return 0, 0, false, err
		}

		return uid, gid, true, nil
	}

	return int(opts.UID), int(opts.GID), true, nil
}

// Resolved looks the User of opts up once and returns Options that carry the
// uid and gid found, for a caller that applies them to many entries: Resolve
// looks a user given by name up anew every time, and a lookup may go as far as
// a directory service of the node. A user that is not there fails here, before
// anything is applied. Options that are applied nowhere, those without a User
// and any on a daemon that is not root, are returned as they are.
func Resolved(opts Options) (Options, error) {
	if opts.User == "" {
		return opts, nil
	}

	uid, gid, ok, err := Resolve(opts)
	if err != nil {
		return Options{}, err
	}
	if !ok {
		return opts, nil
	}

	opts.resolved = true
	opts.uid = uid
	opts.gid = gid

	return opts, nil
}

// ApplyToPath chowns a single path (Lchown — symlink-safe). No-op on
// daemon not running as root or when Options is zero.
func ApplyToPath(path string, opts Options) error {
	uid, gid, ok, err := Resolve(opts)
	if err != nil {
		return err
	}
	if !ok {
		return nil
	}

	return lchown(path, uid, gid)
}

// Skipped is an entry of a tree that was left as it was, or taken away from the
// tree where Removed is set, see Handover.
type Skipped struct {
	// Name is the path of the entry relative to the root of the tree. A path
	// longer than 256 bytes is told by the names it starts with, the name of
	// the entry and its depth.
	Name   string
	Reason string
	// Removed is set for a file that was taken away from the tree by the name
	// it had there.
	Removed bool
}

// MaxReported bounds the entries a Report names.
const MaxReported = 20

// Report tells of the entries of a tree that a change of the whole tree left
// as they were, or took away, see Skipped: how many there were, and the first
// MaxReported of them in the order they were met. The tenant can make a tree
// of any number of such entries, and no path is kept for each.
type Report struct {
	Skipped []Skipped
	// Count is how many entries there were, those in Skipped among them.
	Count int
}

// ApplyRecursiveInRoot chowns the directory root is opened at and all entries
// below it (a symlink is given the owner, never what it leads to). Every entry
// is changed through a descriptor of its own, see tree_unix.go. A file with
// more than one name that belongs to someone else, and a device node, are left
// as they are and logged, and so is, where hard links are not protected, any
// other entry of someone else's that is no directory and no symlink, see
// Handover. A file left as it is that runs with privileges is removed from the
// tree instead, and logged. No-op when chown is not applicable (non-root
// daemon, empty Options, Windows).
//
// The tree is walked no deeper than 1024 levels. A directory on that level,
// an entry that cannot be opened, unless it is gone or was replaced since it
// was looked at, and a directory that cannot be listed fail the change, and so
// do more than 256 entries to remove at once. No directory that holds the
// entry it failed at has been changed then: a directory is changed after what
// it holds. An entry replaced between the look at it and its open is left as it
// is, and logged. A directory that a process of the user keeps swapping with a
// symlink may be met as the symlink each time: it is then never entered, what
// lies in it stays as it is, and nothing is logged.
func ApplyRecursiveInRoot(root *os.Root, opts Options) error {
	report, err := ApplyRecursiveInRootReporting(root, opts, Handover{HardLinksProtected: HardLinksProtected()})
	logSkipped(report, "Owner left as it was", "Owner left as it was, or removed")

	return err
}

// ApplyRecursiveInRootReporting is ApplyRecursiveInRoot returning what it left
// as it was, or removed, instead of logging it. handover says which entries
// the tree may be given with. A change that fails reports what it met before.
func ApplyRecursiveInRootReporting(root *os.Root, opts Options, handover Handover) (Report, error) {
	uid, gid, ok, err := Resolve(opts)
	if err != nil {
		return Report{}, err
	}
	if !ok {
		return Report{}, nil
	}

	return chownTree(root, uid, gid, handover)
}

// Handover says which entries of a tree are given to the user the tree is
// handed to, see ApplyRecursiveInRootReporting.
//
// The tree is written by the tenant of a game server, who can give a file of
// the node a name in it where hard links are not protected: on macOS at all
// times, and on Linux with fs.protected_hardlinks off. As long as the file has
// its name in the node as well, it has more names than one and is left as it
// is. Once the node puts a new file in place of its own, as it does with
// /etc/shadow on every change of a user, the name of the tenant is the only one
// left: a file with one name that holds what the one of the node did. Where
// hard links are not protected, a file is therefore given away only when it is
// known to be no such file: it is the caller's, written into the tree now, or
// it belongs to the user already. A directory cannot be given a second name,
// and a symlink gives nothing but itself away: both are given to the user. Any
// other entry is left as it is, and reported.
//
// Where hard links are protected, the tenant can give a name only to a file it
// owns or may read and write, and every file with one name is given away.
//
// A regular file left as it is keeps its mode, while the directory it lies in
// goes to the user, who can run it from then on, also where a directory of
// root's kept the user from it before. One that is set-user-ID, set-group-ID
// with group execute, or carries file capabilities would run with the
// privileges of its owner, its group or its capabilities then. Such a file is
// taken away from the tree, by the name it has there alone, and reported as
// removed: its mode and owner are those of every other name it has, which keep
// it. A directory is given away after what it holds. A file that is given
// away loses these privileges as it changes hands: a chown takes them away on
// Linux and macOS.
type Handover struct {
	// Written are the files the caller wrote into the tree.
	Written *Written
	// HardLinksProtected is set where the node protects hard links, see
	// HardLinksProtected. The zero value takes it that the node does not.
	HardLinksProtected bool
}

// HardLinksProtected reports whether the node keeps a user from giving a file
// of someone else a name: on Linux, whether fs.protected_hardlinks is 1. A
// value that cannot be read, macOS and Windows protect nothing.
func HardLinksProtected() bool {
	return hardLinksProtected()
}

// hardLinksProtected is HardLinksProtected. Tests set it.
var hardLinksProtected = nodeProtectsHardLinks

// Written holds the files a caller wrote into a tree, by what they are, not by
// their names, see Handover. It is safe for concurrent use.
type Written struct {
	mu    sync.Mutex
	files map[fileID]struct{}
}

// NewWritten returns an empty Written.
func NewWritten() *Written {
	return &Written{files: make(map[fileID]struct{})}
}

// Add notes the file info is of. info has to come from the descriptor the file
// was written through: what stands under its name may be another file by then.
// A nil Written notes nothing.
func (w *Written) Add(info os.FileInfo) {
	id, ok := idOf(info)
	if w == nil || !ok {
		return
	}

	w.mu.Lock()
	defer w.mu.Unlock()

	w.files[id] = struct{}{}
}

// ApplyToFile chowns the open file f through its descriptor: whatever its name
// leads to by now is not touched. Same gate as ApplyToPath.
func ApplyToFile(f *os.File, opts Options) error {
	uid, gid, ok, err := Resolve(opts)
	if err != nil {
		return err
	}
	if !ok {
		return nil
	}

	return chownFile(f, uid, gid)
}

// logSkipped logs the entries report names, each as what unless it was removed,
// and how many more there were, as rest.
func logSkipped(report Report, what, rest string) {
	for _, entry := range report.Skipped {
		if entry.Removed {
			log.WithField("entry", entry.Name).Warn("Removed: " + entry.Reason)

			continue
		}

		log.WithField("entry", entry.Name).Warn(what + ": " + entry.Reason)
	}

	if more := report.Count - len(report.Skipped); more > 0 {
		log.Warn(rest + ": " + strconv.Itoa(more) + " more entries")
	}
}

// resolveGroupID converts Options into the numeric gid that a shared tree
// should be group-accessible by. Returns ok=false when the daemon is not
// running as root (chmod/chown of a root-owned tree needs root — same gate
// as Resolve) or when no group can be determined.
func resolveGroupID(opts Options) (gid int, ok bool, err error) {
	if !isRootUser() {
		return 0, false, nil
	}

	if opts.Group != "" {
		grp, lookupErr := user.LookupGroup(opts.Group)
		if lookupErr != nil {
			return 0, false, lookupErr
		}

		gid, err = strconv.Atoi(grp.Gid)
		if err != nil {
			return 0, false, err
		}

		return gid, true, nil
	}

	if opts.resolved {
		return opts.gid, true, nil
	}

	if opts.User != "" {
		systemUser, lookupErr := user.Lookup(opts.User)
		if lookupErr != nil {
			return 0, false, lookupErr
		}

		gid, err = strconv.Atoi(systemUser.Gid)
		if err != nil {
			return 0, false, err
		}

		return gid, true, nil
	}

	if opts.GID != 0 {
		return int(opts.GID), true, nil
	}

	return 0, false, nil
}

// ApplyGroupSharedRecursiveInRoot makes the directory root is opened at and
// everything under it accessible to the resolved group: directories get the
// setgid bit plus group rwx (so entries created later inherit the group), files
// and FIFOs get group rw and lose the setuid and setgid bits, symlinks only
// get the group. File owner (user) is preserved — only the group is changed.
// Entries are changed through descriptors of their own, and the tree is
// walked as by ApplyRecursiveInRoot. A file with more than one name and a
// device node are left as they are and logged. No-op when not applicable
// (non-root daemon, no resolvable group, Windows).
//
// Every user of the group can write to the tree, and could keep all of it from
// being shared where an entry the walk cannot go through failed the change. A
// directory on the 1024th level and an entry that cannot be opened are
// therefore left as they are, with all that lies in them, and so is a
// directory that cannot be listed to its end, with what was not listed of it:
// what was is shared. They are logged as well, and the change goes on with the
// rest of the tree. It fails where the directory root is opened at cannot be
// listed, or an entry cannot be changed.
func ApplyGroupSharedRecursiveInRoot(root *os.Root, opts Options) error {
	report, err := ApplyGroupSharedRecursiveInRootReporting(root, opts)
	logSkipped(report, "Group left as it was", "Group left as it was")

	return err
}

// ApplyGroupSharedRecursiveInRootReporting is ApplyGroupSharedRecursiveInRoot
// returning what it left as it was instead of logging it.
func ApplyGroupSharedRecursiveInRootReporting(root *os.Root, opts Options) (Report, error) {
	gid, ok, err := resolveGroupID(opts)
	if err != nil {
		return Report{}, err
	}
	if !ok {
		return Report{}, nil
	}

	return groupShareTree(root, gid)
}

// MissingSegments returns the path prefixes that do not exist on disk yet,
// from the shallowest missing ancestor down to target itself. Callers
// invoke this BEFORE MkdirAll, then chown the returned paths after
// MkdirAll succeeds — this preserves ownership of parents that already
// existed (often shared, e.g. a Node WorkPath).
func MissingSegments(target string) ([]string, error) {
	target = filepath.Clean(target)
	if _, err := os.Lstat(target); err == nil {
		return nil, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}

	var missing []string
	for p := target; p != "." && p != "/" && p != filepath.Dir(p); p = filepath.Dir(p) {
		if _, err := os.Lstat(p); err == nil {
			break
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		missing = append([]string{p}, missing...)
	}

	return missing, nil
}

// MissingSegmentsInRoot is the os.Root-confined counterpart of MissingSegments.
// rel must be a clean, slash-separated root-relative path ("." allowed). It
// returns the rel prefixes that do not exist yet, shallowest first, so callers
// can chown only the directories they are about to create and leave the
// ownership of pre-existing (often shared) parents untouched.
func MissingSegmentsInRoot(root *os.Root, rel string) ([]string, error) {
	rel = path.Clean(rel)
	if rel == "." || rel == "/" {
		return nil, nil
	}
	if _, err := root.Lstat(rel); err == nil {
		return nil, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}

	var missing []string
	for p := rel; p != "." && p != "/" && p != path.Dir(p); p = path.Dir(p) {
		if _, err := root.Lstat(p); err == nil {
			break
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		missing = append([]string{p}, missing...)
	}

	return missing, nil
}

// ApplyToPathInRoot chowns a single rel path inside root. A symlink is given
// the owner itself, and the entry is changed through a descriptor of its own,
// as by ApplyRecursiveInRoot. An entry that ApplyRecursiveInRoot leaves as it
// is fails here. No-op when chown is not applicable (non-root daemon, empty
// Options, Windows) — same gate as ApplyToPath.
func ApplyToPathInRoot(root *os.Root, rel string, opts Options) error {
	uid, gid, ok, err := Resolve(opts)
	if err != nil {
		return err
	}
	if !ok {
		return nil
	}

	return chownInRoot(root, rel, uid, gid)
}
