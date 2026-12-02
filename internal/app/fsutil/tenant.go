package fsutil

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/pkg/errors"

	"github.com/gameap/daemon/internal/app/osowner"
)

// ErrServerDirOwner is returned for a request confined to the directory of a
// game server that does not belong to the user the game server runs as, see
// WithServerTenants. The message goes on with whose the directory is, and how
// to set it right. It starts with the words the panel tells a request it
// refuses from a failure of the node by, see gameap-api
// internal/daemon/file_errors.go.
var ErrServerDirOwner = errors.New(
	"permission denied: the game server directory does not belong to the user the game server runs as",
)

// ServerDir is the directory of a game server, relative to the work directory,
// and the user the game server runs as. An empty User is the user the daemon
// runs as.
type ServerDir struct {
	Dir  string
	User string
}

// ServerTenantLister reports the directories of the game servers the node
// hosts and the users the game servers run as, both from one look at them.
type ServerTenantLister interface {
	ServerDirLister
	ServerTenants() []ServerDir
}

// WithServerTenants makes every game server directory a boundary, as
// WithServerDirs does, and the user the game server runs as the tenant of a
// request confined to its directory, see Confined.Tenant. It is for requests
// made for the tenants, those of the file manager: the directory of a game
// server is refused for them where it does not belong to that user, see
// ErrServerDirOwner. A directory the daemon holds for an installation is
// refused for them before that, with ErrServerDirHeld, see HoldServerDir. What
// the daemon does to a game server directory as a whole, installing or
// removing it, takes WithServerDirs: it is how such a directory is set right.
func WithServerTenants(lister ServerTenantLister) ConfineOption {
	return func(c *Confiner) {
		c.serverDirs = lister
		c.tenants = lister
	}
}

// Tenant is the user a game server runs as, the one a request confined to its
// directory is made for: whose files the request reads and changes there, see
// foreign.
//
// The zero Tenant is the one of a request no game server directory of a known
// user confines: the owner of the directory the request is confined to stands
// for the tenant then. The game servers of the node lie in directories of
// their own, and such a request is one of the node.
type Tenant struct {
	uid, gid uint32
	known    bool
	// daemon is set for the user of the daemon, which a game server runs as
	// when it is given no user of its own, and every game server does on a
	// daemon that is not root.
	daemon bool
}

// IsZero reports whether t is the zero Tenant.
func (t Tenant) IsZero() bool {
	return !t.known
}

// uidIn returns the user id of the tenant of a request confined to the
// directory root is opened at. The zero Tenant is the owner of that directory.
func (t Tenant) uidIn(root *os.Root) (uint32, error) {
	if t.known {
		return t.uid, nil
	}

	return dirOwner(root)
}

// tenantNamed returns the tenant of a game server that runs as the user name,
// looked up the way the installation looks it up to give the game server its
// files, see osowner.Resolved. A game server with no user of its own runs as
// the user of the daemon, and so does every game server on a daemon that is
// not root, which gives no files away.
func tenantNamed(name string) (Tenant, error) {
	uid, gid, ok, err := osowner.Resolve(osowner.Options{User: name})
	if err != nil {
		return Tenant{}, errors.WithMessagef(err, "failed to look up the user %q the game server runs as", name)
	}

	if !ok {
		return Tenant{uid: uint32(os.Geteuid()), gid: uint32(os.Getegid()), known: true, daemon: true}, nil
	}

	return Tenant{uid: uint32(uid), gid: uint32(gid), known: true}, nil
}

// MkdirAllFor creates the directory name of root, along with the directories
// on the way to it, where they are not there, as os.Root.MkdirAll does. The
// directories it creates are given to tenant on a daemon that is root: a
// directory of root's in one of the game server user would hold files of the
// node, see foreign, and the game server could not write to it. The zero
// Tenant gets none of them.
func MkdirAllFor(root *os.Root, tenant Tenant, name string, perm os.FileMode) error {
	if name == "." || name == "" || name == "/" {
		return nil
	}

	var created []string

	if tenant.ownsWhatIsMade() {
		missing, err := osowner.MissingSegmentsInRoot(root, name)
		if err != nil {
			return errors.WithMessagef(err, "failed to look at the directories on the way to %q", name)
		}

		created = missing
	}

	if err := root.MkdirAll(name, perm); err != nil {
		return errors.Wrapf(err, "failed to create directory %q", name)
	}

	for _, dir := range created {
		err := osowner.ApplyToPathInRoot(root, dir, osowner.Options{UID: int32(tenant.uid), GID: int32(tenant.gid)})
		if err != nil {
			return errors.WithMessagef(err, "failed to give directory %q to the game server user", dir)
		}
	}

	return nil
}

// ownsWhatIsMade reports whether a directory created for t, and a copy of a
// file of a tenant written for t, see giveCopy, are given to t: the daemon is
// root, t is known and is not root.
func (t Tenant) ownsWhatIsMade() bool {
	return t.known && t.uid != 0 && os.Geteuid() == 0 && runtime.GOOS != "windows"
}

// tenantIn returns the tenant of the game server directory dir is opened at,
// placed as scope and known to the daemon by names, see WithServerTenants. The
// directory is refused when it does not belong to the tenant.
//
// That is what the directory of a game server is: the installation gives it to
// the user the game server runs as. One of another user, root among them, is
// one the tenant can have put in its place where the directories of the game
// servers lie in one the user they run as can write to: a directory the daemon
// created for the tenant once, say, with a hard link to a file of the node in
// it. The tenant of a request is taken from the configuration, not from the
// owner of the directory: what the tenant can put in place of the directory
// does not change whose the files in it are.
//
// A directory reached through a symlink, in place of a name the daemon knows
// it by or on the way to one, is held against the directories no game server
// may have, as the installation holds it, see ownDirRules: whoever can put the
// link there can lead it to a directory of the tenant's that holds the
// directories of other game servers, or the work directory.
//
// A directory the daemon holds for an installation, see HoldServerDir, is
// refused with ErrServerDirHeld before any of that, on Windows too, reading
// included: its owner may be the lock of root the installation holds it with,
// and the refusal of a directory of another user would advise to set right an
// owner that is as it should be until the installation is over.
func (b bounds) tenantIn(dir *os.Root, scope string, names []string) (Tenant, error) {
	if !b.tenants {
		return Tenant{}, nil
	}

	if err := held.refuse(b.workDir, names); err != nil {
		return Tenant{}, err
	}

	if !b.madeForTenants() {
		return Tenant{}, nil
	}

	user, err := b.userOf(scope, names)
	if err != nil {
		return Tenant{}, err
	}

	tenant, err := b.lookup(user)
	if err != nil {
		return Tenant{}, err
	}

	if err := b.linkedOwnDir(dir, names, tenant); err != nil {
		return Tenant{}, err
	}

	info, err := dir.Stat(".")
	if err != nil {
		return Tenant{}, errors.Wrapf(err, "failed to stat game server directory %q", scope)
	}

	if owner, _, ok := ownerOf(info); ok && owner != tenant.uid {
		return Tenant{}, b.notTenants(scope, user, owner, tenant)
	}

	return tenant, nil
}

// madeForTenants reports whether the requests b confines are made for the users
// the game servers run as, see WithServerTenants. Windows tells no owner of a
// directory, and its requests keep the rules of the node.
func (b bounds) madeForTenants() bool {
	return b.tenants && runtime.GOOS != "windows"
}

// forTenants reports whether the requests b confines are made for the tenants
// of the game server directories, see WithServerTenants, and one of the
// boundaries named is such a directory. On Windows too, where such a request
// keeps the rules of the node otherwise: it is confined to the directory all
// the same.
func (b bounds) forTenants(named []boundary) bool {
	return b.tenants && slices.ContainsFunc(named, func(bound boundary) bool { return bound.server })
}

// linkedOwnDir refuses the game server directory dir is opened at, known to the
// daemon by names, when a symlink leads to it under one of them and it is a
// directory no game server may have, see ownDirRules. A directory reached by
// each of its names is taken as it is. The refusal starts with the words the
// panel tells a request it refuses by, see ErrServerDirOwner.
func (b bounds) linkedOwnDir(dir *os.Root, names []string, tenant Tenant) error {
	work, err := openRootAt(b.workDir)
	if err != nil {
		return errors.Wrap(err, "work directory unavailable")
	}
	defer work.Close()

	rules := ownDirRules{
		workDir:  b.workDir,
		servers:  b.servers,
		reserved: b.reserved,
		tenant:   func() (Tenant, error) { return tenant, nil },
	}

	for _, name := range names {
		if err := rules.check(work, name, dir, true); err != nil {
			return errors.WithMessagef(err, "permission denied: game server directory %q", name)
		}
	}

	return nil
}

// userOf returns the user the game servers known by names run as. Game servers
// that share one directory and run as different users have no tenant there.
func (b bounds) userOf(scope string, names []string) (string, error) {
	var users []string

	for i, name := range b.servers {
		if slices.Contains(names, name) && !slices.Contains(users, b.users[i]) {
			users = append(users, b.users[i])
		}
	}

	switch len(users) {
	case 1:
		return users[0], nil
	case 0:
		return "", errors.Errorf("no game server is known by the directory %q", scope)
	default:
		quoted := make([]string, 0, len(users))
		for _, user := range users {
			quoted = append(quoted, fmt.Sprintf("%q", user))
		}

		return "", errors.Errorf(
			"game server directory %q is the directory of game servers that run as different users, %s",
			scope, strings.Join(quoted, " and "),
		)
	}
}

// notTenants returns ErrServerDirOwner for the game server directory placed as
// scope, which belongs to owner rather than to tenant, the user the game
// server runs as.
//
// The directory may be the one of another game server the tenant moved into
// its place, whose files chown -R would give to the tenant, and installing the
// game server again would remove, or hand over as well. Installing again is
// advised for a directory of root's alone, which is what the daemon and the
// operator leave there: the directory of another user is not one to remove or
// to hand over. What in it is not the tenant's is looked at before chown -R.
//
// An installation in a container that runs as root leaves the directory locked
// to root where it could not check what the container left there, where the
// container may still be running, or where it could not give the directory
// back, and its output tells so. Neither chown -R nor an installation of the
// game files, which hands the directory over before any container is removed,
// is the way to give such a directory back: the advice for a directory of
// root's therefore sends the operator to that output first.
//
// Whoever can write to a directory on the way to it can put a symlink in its
// place, or another directory in place of one on the way, once it was looked
// at: a command given its path looks the names up again, and follows what
// stands under them by then. The advice has the shell go to it with cd -P
// instead, and /bin/pwd -P tell which directory the shell is in, which it asks
// the system for: find and chown -R act on "." from there. That holds for a
// directory a symlink leads to as well. The pwd built into bash does not do:
// cd -P there looks the names up once to tell where it goes and once more to
// go there, and pwd -P prints the first, looked up again, not the directory
// the shell is in.
//
// chown -R runs only where test finds the shell in dir, the path the daemon
// knows the directory by. Run anywhere else, it would hand that directory to
// the tenant: where cd -P failed, the shell is still wherever root was, its
// home say, and where a symlink in place of the directory led elsewhere, the
// shell is there. dir is not resolved: what a symlink in its place, or on the
// way, leads to is not what the test may pass for.
//
// /bin/pwd -P rules out a symlink only. Whoever can write to the directory that
// holds the server directory can also rename the directory of another game
// server to its name, and /bin/pwd -P prints the same path for that one: the
// advice has the operator compare it with the directories of the other game
// servers first where owner runs one of them.
func (b bounds) notTenants(scope, user string, owner uint32, tenant Tenant) error {
	dir := filepath.Join(b.workDir, filepath.FromSlash(scope))
	quoted := ShellQuote(dir)

	check := fmt.Sprintf("it is the directory of this game server: cd -P %s && /bin/pwd -P goes to it and prints "+
		"where that is. That rules out a symlink only: a directory of another game server moved here under this "+
		"name prints the same path. Where uid %d runs another game server, compare with ls -ld %s/* first",
		quoted, owner, ShellQuote(filepath.Dir(dir)))
	fix := fmt.Sprintf(
		"from there, see what in it is not of uid %d with: find . ! -user %d, and run: "+
			`test "$(/bin/pwd -P)" = %s && chown -R %d:%d .`,
		tenant.uid, tenant.uid, quoted, tenant.uid, tenant.gid,
	)

	runsAs := fmt.Sprintf("%s, uid %d", user, tenant.uid)
	advice := "Make sure " + check + ". Then, " + fix

	switch {
	case tenant.daemon:
		runsAs = fmt.Sprintf("the user of the daemon, uid %d", tenant.uid)
	case owner == 0:
		advice = lockedByAnInstallation + " Otherwise, make sure " + check +
			". Then install the game server again, or, " + fix
	}

	return errors.WithStack(&serverDirOwnerError{
		detail: fmt.Sprintf("%q belongs to uid %d, and the game server runs as %s. %s", scope, owner, runsAs, advice),
	})
}

// lockedByAnInstallation is the advice of the refusal of a directory of root's
// for one an installation in a container left locked, see notTenants.
const lockedByAnInstallation = "Where the output of an installation in a container says that it stays locked " +
	"to root, make sure that container no longer runs, check what the directory holds, and give it back with " +
	"the command that output gives."

// serverDirOwnerError is ErrServerDirOwner, with what tells the case apart
// after it.
type serverDirOwnerError struct {
	detail string
}

func (e *serverDirOwnerError) Error() string {
	return ErrServerDirOwner.Error() + ": " + e.detail
}

func (e *serverDirOwnerError) Unwrap() error {
	return ErrServerDirOwner
}

// ShellQuote quotes s as one word of a POSIX shell, for a command the daemon
// tells an operator to run as root: the names in a path are not necessarily
// chosen by root. A word of characters the shell gives no meaning to is left
// as it is.
func ShellQuote(s string) string {
	plain := s != "" && !strings.ContainsFunc(s, func(r rune) bool {
		return (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && !strings.ContainsRune("@%+=:,./_-", r)
	})
	if plain {
		return s
	}

	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
