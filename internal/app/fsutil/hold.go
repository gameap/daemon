package fsutil

import (
	"context"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/pkg/errors"
)

// ErrServerDirHeld is returned for a change to the files of a game server
// directory the daemon holds, see HoldServerDir, and for any request made for
// the tenants into such a directory, reading included, see WithServerTenants.
// The panel maps a message that holds "is being installed" to 409 Conflict,
// see gameap-api internal/daemon/file_errors.go: keep those words in it.
var ErrServerDirHeld = errors.New(
	"the game server directory is being installed, try again once the installation is over",
)

// held records the game server directories the daemon holds and the changes
// it makes through placed paths. It is one for the whole process: the handlers
// of the requests of the panel and the installations that hold a directory
// share nothing else.
var held = &holdRecord{ended: make(chan struct{})}

type holdRecord struct {
	mu      sync.Mutex
	dirs    []*heldDir
	changes []*change
	// ended is closed, and replaced, whenever a change ends.
	ended chan struct{}
}

// heldDir is a game server directory, spelled the way RootRel spells it, in a
// work directory.
type heldDir struct {
	workDir string
	dir     string
}

// change is a change going on through a placed path.
type change struct {
	workDir string
	placed  *Confined
	// link is set where the last component of the path is a symlink, which
	// the operation may follow inside its root.
	link bool
}

// HoldServerDir holds dir, a game server directory relative to workDir, until
// release is called: meanwhile a change that would reach into it through
// ResolveChange is refused with ErrServerDirHeld, and so is every request made
// for the tenants that would enter it, reading included, see tenantIn, unless
// it is confined to another directory and refused as outside it first. A
// change that has begun already is waited for, as long as ctx lasts; waiting,
// if set, is called before that. A read that has begun already is not.
//
// An installation that ran in a container sweeps the server directory once the
// container is gone, and the file manager of the panel works in the directory
// as root as well. A file it moved from a directory the sweep had not reached
// yet into one the sweep had passed would stay unchecked. Nor does the file
// manager read there meanwhile by a path that leads into it: the directory may
// be locked to root for the installation, and the rule that the directory of a
// game server belongs to the user it runs as would refuse it with advice to
// give it to that user while the installation goes on. What reads a directory
// that holds dir goes on through the root it opened there: a copy reads dir by
// the rules of the node, while an archive, which enters every game server
// directory on its way through Resolve, is refused.
func HoldServerDir(ctx context.Context, workDir, dir string, waiting func()) (release func(), err error) {
	rel, err := RootRel(dir)
	if err != nil {
		return nil, err
	}

	h := &heldDir{workDir: filepath.Clean(workDir), dir: rel}

	held.mu.Lock()
	held.dirs = append(held.dirs, h)
	held.mu.Unlock()

	var once sync.Once

	release = func() { once.Do(func() { held.release(h) }) }

	if err = held.await(ctx, h, waiting); err != nil {
		release()

		return nil, err
	}

	return release, nil
}

// ResolveChange places p like Resolve, for an operation that changes what p
// names or what lies below it. A change that would reach into a game server
// directory the daemon holds is refused with ErrServerDirHeld, see
// HoldServerDir. The change counts as going on until the Confined is closed.
func (c *Confiner) ResolveChange(p string, target Target) (*Confined, error) {
	// A held directory is a boundary of every change, whether the daemon knows
	// its game server or not: a path that leads into it through links is
	// placed in it, and is refused as such. For a request made for the tenants
	// it is one of every request, see heldTenants.
	placer := *c
	placer.serverDirs = heldAlongside{known: c.serverDirs, held: held.dirsIn(c.workDir)}

	placed, err := placer.Resolve(p, target)
	if err != nil {
		return nil, err
	}

	if err = held.begin(c.workDir, placed); err != nil {
		_ = placed.Close()

		return nil, err
	}

	return placed, nil
}

// heldAlongside lists the held directories next to the game server directories
// the daemon knows.
type heldAlongside struct {
	known ServerDirLister
	held  []string
}

func (l heldAlongside) ServerDirs() []string {
	var dirs []string
	if l.known != nil {
		dirs = l.known.ServerDirs()
	}

	return append(slices.Clip(dirs), l.held...)
}

// heldTenants adds to servers, the game servers the daemon knows in workDir,
// every directory there the daemon holds and knows by no such name, as the
// directory of a game server of no user of its own. A held directory is thus a
// boundary of every request made for the tenants, whether the daemon knows its
// game server or not, and a path that leads into it is refused, see
// holdRecord.refuse. It stops being one once it is released.
func heldTenants(workDir string, servers []ServerDir) []ServerDir {
	for _, dir := range held.dirsIn(workDir) {
		known := slices.ContainsFunc(servers, func(server ServerDir) bool {
			name, err := RootRel(server.Dir)

			return err == nil && name == dir
		})

		if !known {
			servers = append(slices.Clip(servers), ServerDir{Dir: dir})
		}
	}

	return servers
}

// refuse returns ErrServerDirHeld where a game server directory of workDir,
// known by names, is held or lies in a directory that is.
func (r *holdRecord) refuse(workDir string, names []string) error {
	workDir = filepath.Clean(workDir)

	r.mu.Lock()
	defer r.mu.Unlock()

	for _, h := range r.dirs {
		if h.workDir != workDir {
			continue
		}

		if slices.ContainsFunc(names, func(name string) bool { return within(name, h.dir) }) {
			return errors.Wrapf(ErrServerDirHeld, "%s", h.dir)
		}
	}

	return nil
}

func (r *holdRecord) dirsIn(workDir string) []string {
	workDir = filepath.Clean(workDir)

	r.mu.Lock()
	defer r.mu.Unlock()

	var dirs []string

	for _, h := range r.dirs {
		if h.workDir == workDir {
			dirs = append(dirs, h.dir)
		}
	}

	return dirs
}

func (r *holdRecord) begin(workDir string, placed *Confined) error {
	info, err := placed.Root.Lstat(placed.Rel)

	ch := &change{
		workDir: filepath.Clean(workDir),
		placed:  placed,
		link:    err == nil && info.Mode()&os.ModeSymlink != 0,
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	if i := slices.IndexFunc(r.dirs, func(h *heldDir) bool { return h.touchedBy(ch) }); i >= 0 {
		return errors.Wrapf(ErrServerDirHeld, "%s", r.dirs[i].dir)
	}

	r.changes = append(r.changes, ch)
	placed.release = func() { r.end(ch) }

	return nil
}

func (r *holdRecord) end(ch *change) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.changes = slices.DeleteFunc(r.changes, func(c *change) bool { return c == ch })

	close(r.ended)
	r.ended = make(chan struct{})
}

func (r *holdRecord) release(h *heldDir) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.dirs = slices.DeleteFunc(r.dirs, func(d *heldDir) bool { return d == h })
}

// await waits until no change that has begun reaches into h.
func (r *holdRecord) await(ctx context.Context, h *heldDir, waiting func()) error {
	for told := false; ; told = true {
		r.mu.Lock()
		busy := slices.ContainsFunc(r.changes, h.touchedBy)
		ended := r.ended
		r.mu.Unlock()

		if !busy {
			return nil
		}

		if !told && waiting != nil {
			waiting()
		}

		select {
		case <-ended:
		case <-ctx.Done():
			return errors.Wrapf(ctx.Err(), "gave up waiting for the changes going on in %s", h.dir)
		}
	}
}

// touchedBy reports whether ch may change what lies in h, or the way to it: the
// entry it names is h, lies in h or holds h, or the root it goes through is
// opened in h. A symlink in the last component of a path placed above h may
// lead into it, as the operation follows it inside its root.
func (h *heldDir) touchedBy(ch *change) bool {
	if ch.workDir != h.workDir {
		return false
	}

	placed := ch.placed
	at := path.Join(placed.Scope, placed.Rel)

	switch {
	case within(at, h.dir), within(h.dir, at):
		return true
	case slices.ContainsFunc(placed.known, func(name string) bool { return within(name, h.dir) }):
		return true
	default:
		return ch.link && within(h.dir, placed.Scope)
	}
}

// within reports whether name is dir or lies below it. Letter case is not told
// apart, see belowFold.
func within(name, dir string) bool {
	return dir == "." || strings.EqualFold(name, dir) || belowFold(name, dir)
}
