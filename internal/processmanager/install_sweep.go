//go:build linux || darwin || windows

package processmanager

import (
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"

	"github.com/pkg/errors"
)

const (
	// maxListedEntries bounds the names one line of the sweep report lists.
	maxListedEntries = 20

	// maxReportedPath bounds the length of a path the sweep report tells.
	maxReportedPath = 256
)

// hardLinksProtected reports whether the node keeps a user from giving a file
// of someone else a name, see nodeProtectsHardLinks. Tests set it.
var hardLinksProtected = nodeProtectsHardLinks

// fileOwner is the user and group the files of a game server belong to.
type fileOwner struct {
	uid int
	gid int
}

func parseFileOwner(uid, gid string) (fileOwner, error) {
	u, err := strconv.Atoi(uid)
	if err != nil {
		return fileOwner{}, errors.Wrapf(err, "invalid uid: %s", uid)
	}

	g, err := strconv.Atoi(gid)
	if err != nil {
		return fileOwner{}, errors.Wrapf(err, "invalid gid: %s", gid)
	}

	return fileOwner{uid: u, gid: g}, nil
}

type entryKind int

const (
	entryOther entryKind = iota
	entryRegular
	entryDir
	entrySymlink
	entryDevice
)

// sweptEntry is what the sweep knows of one entry of the installed tree.
type sweptEntry struct {
	kind entryKind
	// setID is set for a set-user-ID or set-group-ID bit on a regular file or
	// a directory.
	setID bool
	// capabilities is set for a regular file that carries file capabilities.
	capabilities bool
	uid          int
	gid          int
	nlink        uint64
}

func (e sweptEntry) privileged() bool {
	return e.setID || e.capabilities
}

// sweepAction is what the sweep does to one entry.
type sweepAction struct {
	// remove unlinks the name the entry has in the tree.
	remove bool
	// keep leaves the entry as it is and lists it.
	keep bool
	// dropPrivileges clears the set-user-ID and set-group-ID bits and removes
	// file capabilities, keeping every other bit of the mode.
	dropPrivileges bool
	// chown hands the entry over to the game server user.
	chown bool
}

func (a sweepAction) needed() bool {
	return a.remove || a.keep || a.dropPrivileges || a.chown
}

// sweepRule is what the sweep goes by: who the files are handed over to, and
// which of them the installation container may have made.
type sweepRule struct {
	// owner is the game server user.
	owner fileOwner
	// handOver is set when the files are to be handed over to owner.
	handOver bool
	// confined is set where the installation container ran as containerUID, a
	// user of the node other than root, with every capability dropped: no
	// entry of another user than containerUID can be its making, see foreign.
	// Where it ran as root, it can have made an entry of any user. It is set
	// only on a node that does not protect hard links, see
	// containerInstall.sweep.
	confined     bool
	containerUID int
}

// foreign reports whether e, an entry other than a directory that does not
// belong to the game server user, may be an entry of the node, which the sweep
// neither changes nor hands over: a regular file, a symlink, a named pipe or a
// socket. One with more than one name can have the others outside the tree:
// an entry of the node the tenant linked into the server directory, as a pipe
// a process of root reads or a socket it listens on. After a confined
// container, so is one of any other user than the container ran as, whatever
// its number of names: the container could not have made it, so it was there
// before, and may be an entry of the node linked into the server directory
// whose names outside are gone, as one the node replaced by a rename. A
// directory has no names but its own, and is never foreign.
func (r sweepRule) foreign(e sweptEntry) bool {
	switch {
	case e.kind == entryDir, e.uid == r.owner.uid:
		return false
	case e.nlink > 1:
		return true
	default:
		return r.confined && e.uid != r.containerUID
	}
}

// planSweep decides what the sweep does to e by rule.
//
// A device node gives whoever may open it the device itself. No game installs
// one, and an installation container that ran as root can have made any, so
// it is removed.
//
// An entry that may be one of the node, see sweepRule.foreign, keeps its owner
// and its mode, and is listed: they are those of every name it has, and of
// what a process of the node may still have open, mapped or listening. A
// regular file that is set-user-ID or carries capabilities is removed instead,
// by the name it has in the tree alone: left there, it would run with the
// privileges of its owner for the tenant.
func planSweep(e sweptEntry, rule sweepRule) sweepAction {
	switch {
	case e.kind == entryDevice:
		return sweepAction{remove: true}
	case rule.foreign(e):
		switch {
		case e.privileged():
			return sweepAction{remove: true}
		case rule.handOver:
			return sweepAction{keep: true}
		default:
			return sweepAction{}
		}
	}

	return sweepAction{
		dropPrivileges: e.privileged(),
		chown:          rule.handOver && (e.uid != rule.owner.uid || e.gid != rule.owner.gid),
	}
}

// sweepHeadline is the first line of a sweep report: what the sweep checked.
type sweepHeadline string

const (
	sweptAfterTheContainer  sweepHeadline = "Checked the files the installation left in the server directory."
	sweptBeforeTheContainer sweepHeadline = "Checked the files the server directory held before the installation " +
		"container started."
)

// sweepReport is what a sweep did, for the installation output. Paths are
// relative to the server directory. However many entries the tree holds, it
// keeps a count and the paths of the first few of each kind, see sweptList.
type sweepReport struct {
	// swept is unset where the system has nothing to sweep.
	swept bool

	handedOver        int
	privilegesDropped sweptList
	devicesRemoved    sweptList
	// sharedRemoved and sharedKept are entries of other users with more than
	// one name, see sweepRule.foreign. otherRemoved and otherKept are the ones
	// with none outside the tree that a confined container could not have
	// made.
	sharedRemoved sweptList
	sharedKept    sweptList
	otherRemoved  sweptList
	otherKept     sweptList
	notHeld       sweptList
	tooDeep       sweptList
	failed        sweptList
}

func (r *sweepReport) write(out io.Writer, headline sweepHeadline, owner string, handOver bool) {
	if !r.swept {
		return
	}

	_, _ = fmt.Fprintln(out, headline)

	if handOver {
		_, _ = fmt.Fprintf(out, "Handed %d entries over to %s.\n", r.handedOver, owner)
	} else {
		_, _ = fmt.Fprintln(out, "Owners are left as the container set them: the daemon does not run as root.")
	}

	writeEntries(out, "Cleared set-user-ID and set-group-ID bits and file capabilities of", r.privilegesDropped)
	writeEntries(out, "Removed device nodes", r.devicesRemoved)
	writeEntries(out,
		"Removed set-user-ID files and files with capabilities that have more names, possibly outside the tree,",
		r.sharedRemoved,
	)
	writeEntries(out,
		"Left their owner to files that have more names, possibly outside the tree,",
		r.sharedKept,
	)
	writeEntries(out,
		"Removed set-user-ID files and files with capabilities of other users, which the installation container "+
			"could not have made,",
		r.otherRemoved,
	)
	writeEntries(out,
		"Left their owner to files of other users, which the installation container could not have made,",
		r.otherKept,
	)
	writeEntries(out, "Left as they are, the system does not let them be opened,", r.notHeld)
	writeEntries(out, "Removed, with all they held, directories nested too deep to check,", r.tooDeep)
	writeEntries(out, "Failed to check", r.failed)
}

// empty reports whether the sweep met nothing to tell of: it handed no entry
// over and listed none.
func (r *sweepReport) empty() bool {
	lists := []sweptList{
		r.privilegesDropped, r.devicesRemoved, r.sharedRemoved, r.sharedKept, r.otherRemoved, r.otherKept,
		r.notHeld, r.tooDeep, r.failed,
	}

	return r.handedOver == 0 && !slices.ContainsFunc(lists, func(l sweptList) bool { return l.count > 0 })
}

func writeEntries(out io.Writer, what string, entries sweptList) {
	if entries.count == 0 {
		return
	}

	line := strings.Join(entries.paths, ", ")
	if rest := entries.count - len(entries.paths); rest > 0 {
		line += fmt.Sprintf(" and %d more", rest)
	}

	_, _ = fmt.Fprintf(out, "%s %d entries: %s\n", what, entries.count, line)
}

// sweptList is one kind of entries the sweep met: how many, and the paths of
// the first maxListedEntries, the ones the report names. The tenant can make
// a tree of any number of entries, nested as deep as the sweep goes, and the
// daemon does not keep a path for each.
type sweptList struct {
	count int
	paths []string
}

func (l *sweptList) add(p *sweptPath) {
	l.count++

	if len(l.paths) < maxListedEntries {
		l.paths = append(l.paths, p.String())
	}
}

// sweptPath is the path of an entry in the tree: its name, and the path of
// the directory that holds it, which the paths of its other entries share.
type sweptPath struct {
	dir   *sweptPath
	name  string
	depth int
}

// sweptTop is the path of the server directory itself.
func sweptTop() *sweptPath {
	return &sweptPath{name: "."}
}

func (p *sweptPath) child(name string) *sweptPath {
	return &sweptPath{dir: p, name: name, depth: p.depth + 1}
}

// String spells the path out. One longer than maxReportedPath is told by the
// name of the entry and its depth instead: the tenant names every directory
// on the way.
func (p *sweptPath) String() string {
	if p.dir == nil {
		return p.name
	}

	length := -1
	for q := p; q.dir != nil; q = q.dir {
		if length += len(q.name) + 1; length > maxReportedPath {
			return fmt.Sprintf(".../%s (%d levels down)", p.name, p.depth)
		}
	}

	names := make([]string, p.depth)
	for q := p; q.dir != nil; q = q.dir {
		names[q.depth-1] = q.name
	}

	return strings.Join(names, "/")
}
