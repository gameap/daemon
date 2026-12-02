//go:build linux || darwin || windows

package processmanager

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/gameap/daemon/internal/app/config"
	"github.com/gameap/daemon/internal/app/domain"
	"github.com/gameap/daemon/internal/app/fsutil"
	"github.com/pkg/errors"
)

const (
	// installNoNewPrivileges keeps every process of the installation container
	// from gaining privileges through a set-user-ID file or file capabilities.
	installNoNewPrivileges = "no-new-privileges"

	// installCapDropAll drops every capability the container engine grants by
	// default.
	installCapDropAll = "ALL"

	// installCapDropMknod and installCapDropSetfcap are what an installation
	// container that runs as root drops, see installUser.capDrop. Both engines
	// take the CAP_ form, and the Docker client sends no other.
	installCapDropMknod   = "CAP_MKNOD"
	installCapDropSetfcap = "CAP_SETFCAP"

	// installCleanupTimeout bounds the removal of the installation container
	// once the installation is over, cancelled or timed out included.
	installCleanupTimeout = time.Minute

	// installLogsTimeout bounds how long the output of an installation
	// container that has exited is still waited for.
	installLogsTimeout = time.Minute

	// maxMountPathLinks bounds the symlinks a mount path is followed through,
	// as the kernel bounds them.
	maxMountPathLinks = 40

	// lockedServerDirPerm is the mode of a server directory locked to root,
	// see containerInstall.lockServerDir.
	lockedServerDirPerm os.FileMode = 0o700
)

var (
	errUnsafeMountLayout = errors.New(
		"a user other than root can change which directory the path of the server directory leads to",
	)
	errMountSourceReplaced = errors.New(
		"the path leads to another directory than the server directory the installation opened",
	)
	errRootfulEngine = errors.New(
		"the daemon does not run as root and the container engine runs containers as root of the node, " +
			"so the daemon could not clear what root leaves in the server directory",
	)
	errRemappedEngine = errors.New(
		"the container engine remaps the users of containers (Docker's userns-remap), which is not supported: " +
			"the server directories belong to plain uids of the node, and a remapped container runs its users, " +
			"the game server user included, as other uids",
	)
	errMountPathLinks          = errors.New("too many symlinks on the way")
	errMountPathNotADir        = errors.New("not a directory")
	errMountPathNotAbsPath     = errors.New("not an absolute path")
	errMountPathOutsideWorkDir = errors.New("not inside the work directory")
	errMountPathReplaced       = errors.New("replaced while it was checked")
)

// engineUsers is what the container engine runs the users of its containers
// as on the node.
type engineUsers int

const (
	// nodeUsers: a user of a container is the user of the node with its uid,
	// root of a container is root of the node.
	nodeUsers engineUsers = iota
	// rootlessEngine: the engine runs as a user other than root, and root of a
	// container is that user.
	rootlessEngine
	// remappedUsers: the engine runs as root and runs the users of every
	// container as other uids of the node, as Docker's userns-remap does.
	remappedUsers
)

// installUser is who the installation container runs as.
type installUser struct {
	// spec is the user the container engine is given, "user[:group]".
	spec string
	// explicit is set when spec comes from docker_installation_user rather than
	// from the user the game server container runs as. setting is then where
	// it was found.
	explicit bool
	setting  containerConfigValue
	// root is set when spec names uid 0, by name or by number, see isUIDZero.
	root bool
	// named is set when spec names the user by a name other than root. Only
	// the image knows the uid behind it, and an image can give any name uid 0.
	named bool
	// imageRoot is set once the image is found to give the user named uid 0,
	// and imageUID holds the uid it gives once it is found to be another one,
	// see containerInstall.lookUpNamedUser.
	imageRoot bool
	imageUID  *int
	// uid and gid are the ids spec names by number, 0 for a name. The
	// installation script is owned by them in the container.
	uid int
	gid int
}

// resolveInstallUser picks the user of the installation container. Unless
// configured names one, that is uid:gid, the user the game server container
// runs as: the installation then can do nothing to the server directory that
// the game server could not do itself.
func resolveInstallUser(configured containerConfigValue, uid, gid string) installUser {
	if spec := strings.TrimSpace(configured.value); spec != "" {
		name, group, _ := strings.Cut(spec, ":")

		return installUser{
			spec:     spec,
			explicit: true,
			setting:  configured,
			root:     name == "root" || isUIDZero(name),
			named:    name != "root" && !isNumericID(name),
			uid:      numericID(name),
			gid:      numericID(group),
		}
	}

	return installUser{
		spec: uid + ":" + gid,
		root: isUIDZero(uid),
		uid:  numericID(uid),
		gid:  numericID(gid),
	}
}

// isUIDZero reports whether the container engines run id, a user given by
// number, as uid 0.
func isUIDZero(id string) bool {
	n, err := strconv.Atoi(id)

	return err == nil && wrapsToZero(n)
}

// wrapsToZero reports whether the container engines run uid n as uid 0: they
// take a uid as an int and pass it on as 32 bits, so 4294967296 is 0 as well.
func wrapsToZero(n int) bool {
	return int64(n)%(1<<32) == 0
}

// engineUID is the uid the container engines run uid n as: they pass it on as
// 32 bits, see wrapsToZero.
func engineUID(n int) int {
	return int(uint32(n))
}

// isNumericID reports whether the container engines take id as a number
// rather than as a name: whenever it is an int, a negative one included.
func isNumericID(id string) bool {
	_, err := strconv.Atoi(id)

	return err == nil
}

func numericID(id string) int {
	n, err := strconv.Atoi(id)
	if err != nil || n < 0 {
		return 0
	}

	return n
}

// capDrop lists the capabilities the container drops. A user other than root
// needs none of them to write the server directory it owns, and with them
// dropped nothing it runs can make a device node, give a file away or mark one
// set-user-ID for another user.
//
// Root keeps what package managers need to change owners and switch users,
// and drops what reaches past the container. The sweep comes only once the
// container is gone, and one that could not be removed may still run after
// it: a device node it made in the server directory would give the tenant the
// device once the directory is handed over, as the installer of the game files
// hands it over with device nodes as they are, see osowner.Handover. A file
// capability it set there would be gained by whoever runs the file in a game
// server container.
func (u installUser) capDrop() []string {
	if u.root {
		return []string{installCapDropMknod, installCapDropSetfcap}
	}

	return []string{installCapDropAll}
}

// who tells who the container runs as, and why, for a message.
func (u installUser) who() string {
	switch {
	case u.named:
		return fmt.Sprintf("as %q, a user the image may give uid 0, as %s in %s asks",
			u.spec, u.setting.key, u.setting.source)
	case u.explicit:
		return fmt.Sprintf("as root, as %s %q in %s asks", u.setting.key, u.spec, u.setting.source)
	default:
		return fmt.Sprintf("as root (%s), the user the game server container runs as", u.spec)
	}
}

// withoutRoot tells how a script that needs no root installs as the user the
// game server runs as. An empty server variable does not override a value
// found in another place, so the value has to go from where it was found.
func (u installUser) withoutRoot() string {
	advice := fmt.Sprintf("needs no root installs as the user the game server runs as once %s is removed from %s",
		u.setting.key, u.setting.source)

	if u.setting.source != containerConfigFromServerVars {
		advice += ", as an empty server variable does not override it"
	}

	return advice
}

func (u installUser) warnRoot(out io.Writer) {
	advice := "Give the game server a user other than root."
	if u.explicit {
		advice = "A script that " + u.withoutRoot() + "."
	}

	_, _ = fmt.Fprintf(out, "Warning: the installation container runs %s. %s\n", u.who(), advice)
}

// mayBeRoot reports whether the container may run as root of the node: as
// root, or as a user only the image knows the uid of. Without its
// capabilities root still owns most of the node.
func (u installUser) mayBeRoot() bool {
	return u.root || u.named
}

// runsAsNodeRoot reports whether the container runs as root of the node: as
// root, where containers run on the kernel of the node. A daemon that runs as
// root locks the server directory for it, see containerInstall.lockServerDir.
//
// A user given by name does where its image gives it uid 0, which is known
// once the container is created, see containerInstall.lookUpNamedUser. It
// runs with every capability dropped, and still as root of the node: it
// writes into whatever directory the game server user opened to others, and
// what it writes there belongs to root, set-user-ID bits included, as the
// owner of a file may set them without a capability.
func (u installUser) runsAsNodeRoot() bool {
	return (u.root || u.imageRoot) && containerRootIsNodeRoot
}

// nodeUID returns the uid of the node the container runs as, where that is a
// user other than root: the one spec gives by number, as the engines pass it
// on, or the one the image gives the name spec gives. Every file such a
// container makes belongs to that uid, see sweepConfinedTree. ok is unset for
// a container that may run as root, for a name the image has not been asked
// about, see containerInstall.lookUpNamedUser, and where containers do not run
// on the kernel of the node: what they make in a directory of the node
// belongs to whoever the virtual machine they run in runs as.
func (u installUser) nodeUID() (uid int, ok bool) {
	switch {
	case !containerRootIsNodeRoot || u.root || u.imageRoot:
		return 0, false
	case u.named:
		if u.imageUID == nil {
			return 0, false
		}

		return *u.imageUID, true
	}

	n, err := strconv.Atoi(u.name())
	if err != nil {
		return 0, false
	}

	return engineUID(n), true
}

// name is the user spec names, without the group.
func (u installUser) name() string {
	name, _, _ := strings.Cut(u.spec, ":")

	return name
}

// workDirHomeNote follows the command of a refusal that gives the work
// directory to root. gameapctl makes the work directory the home directory of
// the game server user, and once root owns it, the game servers can no longer
// create the directories they keep there. The README of the daemon has the
// steps under "Startup warnings", where the daemon warns about the same
// layout.
const workDirHomeNote = "where the work directory is also the home directory of the game server user, as " +
	"gameapctl sets it up, stop the game servers of that user and give it another home first, see " +
	`"Startup warnings" in the README of the daemon`

// rootLayout is what checkRootMountLayout found on the path of the server
// directory.
type rootLayout struct {
	// dirs are the directories to give to root, in the order the path passes
	// them.
	dirs []string
	// workDir is the work directory the path passes, without the symlinks
	// that lead to it.
	workDir string
}

// layoutRefusal tells why the path of the server directory must be one only
// root can change, and how to get there.
func (u installUser) layoutRefusal(found rootLayout) string {
	layout := "the work directory and every directory above the server directory belong to root and are " +
		"writable by no one else"
	if len(found.dirs) > 0 {
		layout += " (" + rootLayoutCommand(found.dirs)

		if slices.Contains(found.dirs, found.workDir) {
			layout += "; " + workDirHomeNote
		}

		layout += ")"
	}

	var remedy string

	switch {
	case u.named:
		remedy = "it is mounted once " + layout + ", or once " + u.setting.key + " in " + u.setting.source +
			" is a numeric uid:gid"
	case u.explicit:
		remedy = "a script that needs root, to install packages or change owners, installs only once " + layout +
			"; one that " + u.withoutRoot()
	default:
		remedy = "it is mounted once " + layout + ", or once the game server has a user other than root"
	}

	return "into an installation container that runs " + u.who() + ", because the container engine resolves " +
		"that path itself: " + remedy
}

// rootLayoutCommand is the command that gives dirs to root, for an operator to
// run as root. Every path is quoted for the shell: the names in it are not
// necessarily chosen by root.
//
// chmod takes write permission from group and others, and gives them search
// permission: the game server user goes through these directories to its
// server directory, and through the work directory to steamcmd_path where it
// lies there. gameapctl makes the work directory the home of that user with
// useradd -m, which leaves it 0700 on Debian 13 and the Red Hat family
// (CentOS, AlmaLinux, Rocky Linux, Fedora, Amazon Linux), and 0750 on Ubuntu
// 22.04 and later. Given to root with that mode, it would keep the game server
// user out of every game server below it.
//
// chown and chmod are not given the paths: they would look the names up again
// when the operator runs them, and act on whatever stands under them by then.
// The game server user can put a symlink in place of a directory of dirs that
// lies in a directory it may write, as the servers directory in a work
// directory it owns, or in a sticky directory such as /tmp that it owns the
// entry of, and have root give away whatever the link leads to and open it to
// every user to search. The shell goes to each directory with cd -P instead,
// /bin/pwd -P asks the system which directory the shell is in, as the pwd
// built into the shell may print the names it was given, and chown and chmod
// act on "." only where that is the directory named. Every step that fails
// ends the command. The group is given by number: macOS has no group named
// root.
func rootLayoutCommand(dirs []string) string {
	steps := make([]string, 0, len(dirs))
	for _, dir := range dirs {
		quoted := shellQuote(dir)

		steps = append(steps,
			"cd -P "+quoted+` && test "$(/bin/pwd -P)" = `+quoted+" && chown 0:0 . && chmod go-w,go+x .",
		)
	}

	return strings.Join(steps, " && ")
}

// shellQuote quotes s as one word of a POSIX shell. A word of characters the
// shell gives no meaning to is left as it is.
func shellQuote(s string) string {
	plain := s != "" && !strings.ContainsFunc(s, func(r rune) bool {
		return (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && !strings.ContainsRune("@%+=:,./_-", r)
	})
	if plain {
		return s
	}

	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// chmodMode spells the permission bits of mode the way chmod takes them, the
// set-user-ID, set-group-ID and sticky bits included.
func chmodMode(mode os.FileMode) string {
	bits := uint32(mode.Perm())

	for flag, bit := range map[os.FileMode]uint32{os.ModeSetuid: 0o4000, os.ModeSetgid: 0o2000, os.ModeSticky: 0o1000} {
		if mode&flag != 0 {
			bits |= bit
		}
	}

	return fmt.Sprintf("%04o", bits)
}

// checkEngine refuses a container that may run as root where root of a
// container is root of the node and the daemon is not. Such a daemon can
// neither clear the set-user-ID bits of the files root leaves in the server
// directory nor remove them from directories of root, and the tenant would
// keep them. An engine that runs rootless, or remaps the users of its
// containers, runs root of a container as another user.
func (u installUser) checkEngine(askEngine func() (engineUsers, error)) error {
	if !containerRootIsNodeRoot || os.Geteuid() == 0 {
		return nil
	}

	users, err := askEngine()
	if err != nil {
		return err
	}

	if users == nodeUsers {
		return errors.WithMessagef(errRootfulEngine, "refusing to run the installation container %s: %s",
			u.who(), u.engineRefusal())
	}

	return nil
}

// checkRemappedEngine refuses, for a daemon that runs as root, an engine that
// remaps the users of its containers, whoever the installation container would
// run as: the game server user would run as another uid of the node, which
// can write nothing into the server directory the daemon hands it, and root,
// as an unprivileged uid of the node, could not enter the server directory the
// daemon locks for it. Such an installation would fail once the container
// starts, with an error of the engine or of the script that tells nothing of
// why. An engine that runs rootless is left alone.
func checkRemappedEngine(askEngine func() (engineUsers, error)) error {
	if !containerRootIsNodeRoot || os.Geteuid() != 0 {
		return nil
	}

	users, err := askEngine()
	if err != nil {
		return err
	}

	if users == remappedUsers {
		return errors.WithMessage(errRemappedEngine, "refusing to run the installation container")
	}

	return nil
}

// engineRefusal tells how an installation checkEngine refuses runs after all:
// by a daemon that runs as root, or as a user that is not root.
func (u installUser) engineRefusal() string {
	switch {
	case u.named:
		return "it runs once the daemon runs as root, or once " + u.setting.key + " in " + u.setting.source +
			" is a numeric uid:gid"
	case u.explicit:
		return "a script that needs root, to install packages or change owners, runs once the daemon runs as " +
			"root; one that " + u.withoutRoot()
	default:
		return "it runs once the daemon runs as root, or once the game server has a user other than root"
	}
}

// containerInstall is what a docker and a podman installation share around
// the container they run: the server directory it mounts, the user it runs as
// and the owner its files are handed to.
type containerInstall struct {
	// serverDir is the server directory, opened through the confinement of
	// the work directory. It is the directory the container must mount and
	// the one the sweep walks once the container is gone.
	serverDir *os.Root
	// source is the path the container engine is given to mount.
	source string
	// containerName is the name the installation container is created under,
	// see installContainerName.
	containerName string
	user          installUser
	// ownerUID and ownerGID are the ids of the user the game server runs as.
	ownerUID string
	ownerGID string
	// out is the output of the installation.
	out io.Writer
	// lock is what the server directory was before it was locked to root, nil
	// while it is not locked, see lockServerDir and lockLeftToRoot.
	lock *serverDirLock
	// started is set once the container may have started: a locked server
	// directory is then given back only by a sweep that checked it all.
	started bool
	// release lets changes to the server directory be made again.
	release func()
}

// serverDirLock is the owner and the mode the server directory had before
// lockServerDir or lockLeftToRoot gave it to root.
type serverDirLock struct {
	owner fileOwner
	mode  os.FileMode
	// beforeHandOver is set for a server directory locked as it belonged to
	// root, to be checked before the container starts, see lockLeftToRoot.
	beforeHandOver bool
	// quiet is set for such a directory that held nothing: unless the check
	// finds something, there is nothing to tell of it.
	quiet bool
	// checked is set once a check of what the directory holds began: it is
	// then given back only by a check that succeeded.
	checked bool
}

// openContainerInstall prepares the installation of server by a container
// that runs as configuredUser, or as uid:gid, the user of the game server
// container, when configuredUser is empty. askEngine asks the engine what it
// runs the users of its containers as on the node, see prepare.
//
// The server directory is held until the installation is closed: the file
// manager of the panel, uploads and archives change nothing in it meanwhile,
// and a change they have begun is waited for. They work as root, and the sweep
// would miss a file they moved from a directory it had not reached yet into
// one it had passed. Nor do they read by a path that leads into it, refused
// before the owner of the directory is looked at: it may be locked to root
// meanwhile, and the refusal of a directory of root's would advise to give it
// to the game server user while the installation goes on. A copy of a
// directory that holds it still reads it, see fsutil.HoldServerDir.
func openContainerInstall(
	ctx context.Context,
	cfg *config.Config,
	server *domain.Server,
	confineOpts []fsutil.ConfineOption,
	configuredUser containerConfigValue,
	uid, gid string,
	askEngine func() (engineUsers, error),
	out io.Writer,
) (*containerInstall, error) {
	release, err := fsutil.HoldServerDir(ctx, cfg.WorkDir(), server.Dir(), func() {
		_, _ = io.WriteString(out, "Waiting for the file operations going on in the server directory to end...\n")
	})
	if err != nil {
		return nil, errors.WithMessage(err, "failed to hold the server directory for the installation")
	}

	serverDir, err := openServerDir(cfg, server, confineOpts)
	if err != nil {
		release()

		return nil, errors.WithMessage(err, "failed to open server directory inside the work directory")
	}

	inst := &containerInstall{
		serverDir:     serverDir,
		source:        server.WorkDir(cfg),
		containerName: installContainerName(server),
		user:          resolveInstallUser(configuredUser, uid, gid),
		ownerUID:      uid,
		ownerGID:      gid,
		out:           out,
		release:       release,
	}

	if err = inst.prepare(ctx, cfg.WorkDir(), askEngine); err != nil {
		inst.close()

		return nil, err
	}

	return inst, nil
}

// installContainerName is the name the installation container of server is
// created under, by Docker and by Podman. An installation removes a container
// of that name an earlier one left before it creates its own, and the output
// of one that leaves the server directory locked names it, see tellLocked.
func installContainerName(server *domain.Server) string {
	return "gameap-install-" + server.XID()
}

// prepare readies the server directory for the container to mount, or
// refuses to have it mounted. A refused installation changes no owner: the
// server directory is handed over or locked last. The engine is asked once at
// most: by a daemon that runs as root whether it remaps the users of its
// containers, see checkRemappedEngine, and by any other, for a container that
// may run as root, whether root of a container is root of the node, see
// installUser.checkEngine.
func (ci *containerInstall) prepare(
	ctx context.Context, workDir string, askEngine func() (engineUsers, error),
) error {
	if err := removeLegacyInstallScript(ctx, ci.serverDir); err != nil {
		_, _ = fmt.Fprintf(ci.out, "Warning: %s\n", err)
	}

	if err := checkRemappedEngine(askEngine); err != nil {
		return err
	}

	if ci.user.root {
		ci.user.warnRoot(ci.out)
	}

	if ci.user.mayBeRoot() {
		if found, err := checkRootMountLayout(workDir, ci.source); err != nil {
			return errors.WithMessagef(err, "refusing to mount %s %s", ci.source, ci.user.layoutRefusal(found))
		}

		if err := ci.user.checkEngine(askEngine); err != nil {
			return err
		}
	}

	switch {
	case os.Geteuid() != 0:
		// A daemon that is not root can give nothing to another user.
		return nil
	case ci.user.runsAsNodeRoot():
		return ci.lockServerDir()
	default:
		return ci.handOverServerDir()
	}
}

// handOverServerDir gives the server directory itself to the game server
// user, as the sweep does once the container is gone. A container that runs
// as that user could write nothing into a directory of root.
//
// One that belongs to root is locked instead, and handed over once what it
// holds has been checked, see lockLeftToRoot.
func (ci *containerInstall) handOverServerDir() error {
	owner, err := parseFileOwner(ci.ownerUID, ci.ownerGID)
	if err != nil {
		return err
	}

	if containerRootIsNodeRoot && owner.uid != 0 {
		current, err := ci.serverDirOwner()
		if err != nil {
			return err
		}

		if current.uid == 0 {
			return ci.lockLeftToRoot()
		}
	}

	if err = ci.serverDir.Chown(".", owner.uid, owner.gid); err != nil {
		return errors.Wrapf(err, "failed to hand the server directory over to %s:%s", ci.ownerUID, ci.ownerGID)
	}

	return nil
}

func (ci *containerInstall) serverDirOwner() (fileOwner, error) {
	info, err := ci.serverDir.Stat(".")
	if err != nil {
		return fileOwner{}, errors.Wrap(err, "failed to stat the server directory")
	}

	return fileOwnerOf(info)
}

// lockServerDir gives the server directory itself to root, with mode 0700, for
// a container that runs as root of the node. Otherwise the game server user
// owns it: the sweep of an earlier installation, or the installer of the game
// files, handed it over. Its owner may rename whatever it holds, a directory
// of root included, and a directory moved out of the way of the sweep keeps
// the set-user-ID files root left in it, see sweepInstalledTree. Locked, the
// server directory lets no other user enter it, run what root leaves there or
// rename what it holds, until the sweep has checked it all, see unlock: from
// before the container is created, or for a user given by name, from when the
// image tells it runs as root, before the container starts.
//
// The mode and the owner it had are noted first: an installation that ends
// before the container starts gives them back, see close.
func (ci *containerInstall) lockServerDir() error {
	if err := ci.lockToRoot(); err != nil {
		return err
	}

	ci.lock.beforeHandOver = false

	_, _ = fmt.Fprintf(ci.out,
		"Locked the server directory for the container that runs as root: it belongs to root with mode %s "+
			"until what the container leaves in it has been checked.\n",
		chmodMode(lockedServerDirPerm),
	)

	return nil
}

// lockLeftToRoot locks a server directory that belongs to root for a container
// that does not run as root, to be checked before it is handed over, see
// checkLeftToRoot. Root left it to root: the daemon, which makes a server
// directory as root, or an installation that ran as root and left it locked,
// as one whose check failed, whose container may still have been running, or
// that the daemon did not see to its end. What it holds may be set-user-ID
// files of root that were never checked, and handed over, the directory would
// let the game server user run them.
//
// The check waits for the container to be created: a container of an earlier
// installation of the server, which the installation removes first, may still
// have been writing into the directory until then, and the engine creates no
// container under the name of one that is still there.
func (ci *containerInstall) lockLeftToRoot() error {
	empty, err := isEmptyDir(ci.serverDir)
	if err != nil {
		return err
	}

	if err = ci.lockToRoot(); err != nil {
		return err
	}

	ci.lock.beforeHandOver = true
	ci.lock.quiet = empty

	if !empty {
		_, _ = fmt.Fprintf(ci.out,
			"Locked the server directory, which belongs to root, with mode %s: it may hold what an installation "+
				"that ran as root left in it, and is handed over to the game server user once that has been "+
				"checked.\n",
			chmodMode(lockedServerDirPerm),
		)
	}

	return nil
}

// lockToRoot notes the owner and the mode the server directory has, unless it
// is locked already, and locks it.
func (ci *containerInstall) lockToRoot() error {
	if ci.lock == nil {
		info, err := ci.serverDir.Stat(".")
		if err != nil {
			return errors.Wrap(err, "failed to stat the server directory")
		}

		owner, err := fileOwnerOf(info)
		if err != nil {
			return err
		}

		ci.lock = &serverDirLock{owner: owner, mode: info.Mode()}
	}

	return ci.relock()
}

func isEmptyDir(root *os.Root) (bool, error) {
	dir, err := root.Open(".")
	if err != nil {
		return false, errors.Wrap(err, "failed to open the server directory")
	}
	defer dir.Close()

	_, err = dir.Readdirnames(1)

	switch {
	case errors.Is(err, io.EOF):
		return true, nil
	case err != nil:
		return false, errors.Wrap(err, "failed to list the server directory")
	}

	return false, nil
}

// relock gives the server directory to root, and then takes every permission
// from everyone else: until root owns it, its owner could give them back.
func (ci *containerInstall) relock() error {
	if err := ci.serverDir.Chown(".", 0, 0); err != nil {
		return errors.Wrap(err, "failed to give the server directory to root")
	}

	if err := ci.serverDir.Chmod(".", lockedServerDirPerm); err != nil {
		return errors.Wrapf(err, "failed to change the mode of the server directory to %s",
			chmodMode(lockedServerDirPerm))
	}

	return nil
}

// unlock gives the locked server directory to the game server user, with the
// mode it had before it was locked, once the sweep, which ended with
// sweepErr, has checked everything below it. It stays locked where the sweep
// failed or the container may still be running: what is left there may be
// set-user-ID files of root. The output then tells so, and how an operator
// gives it back once they have checked it. unlock returns sweepErr, or why
// the server directory could not be given back.
func (ci *containerInstall) unlock(sweepErr error, mayStillRun bool) error {
	switch {
	case sweepErr != nil:
		ci.tellLocked("the check of what the installation container left in it failed")

		return sweepErr
	case mayStillRun:
		ci.tellLocked("the installation container may still be running")

		return nil
	}

	return ci.handBack(false)
}

// handBack gives the locked server directory to the game server user, with
// the mode it had before it was locked, and tells so unless quiet is set.
func (ci *containerInstall) handBack(quiet bool) error {
	mode := ci.lock.mode

	owner, err := parseFileOwner(ci.ownerUID, ci.ownerGID)
	if err == nil {
		err = ci.giveBack(owner, mode)
	}

	if err != nil {
		ci.tellLocked("it could not be given back")

		return errors.WithMessage(err, "failed to unlock the server directory")
	}

	ci.lock = nil

	if !quiet {
		_, _ = fmt.Fprintf(ci.out, "Unlocked the server directory: it belongs to %s:%s with mode %s.\n",
			ci.ownerUID, ci.ownerGID, chmodMode(mode))
	}

	return nil
}

// giveBack gives the server directory to owner with mode. The mode is set
// first: the server directory stays root's until the owner is changed, and
// where that fails, it stays locked to root. Linux keeps the set-group-ID bit
// of a directory that changes owner.
func (ci *containerInstall) giveBack(owner fileOwner, mode os.FileMode) error {
	if err := ci.serverDir.Chmod(".", mode); err != nil {
		return errors.Wrapf(err, "failed to change the mode of the server directory to %s", chmodMode(mode))
	}

	if err := ci.serverDir.Chown(".", owner.uid, owner.gid); err != nil {
		return errors.Wrapf(err, "failed to give the server directory to %d:%d", owner.uid, owner.gid)
	}

	return nil
}

// tellLocked writes that the server directory stays locked, and why. The next
// installation by an installation container checks it before it hands it
// over, whoever that container runs as. The installer of the game files does
// not: where the game has installation rules, files from a repository or from
// Steam, it hands the directory to the game server user before the
// installation container is created, by the rules of osowner.Handover. That
// hand-over gives the directory itself last, and the mode an archive has for
// it after that, takes from the files it gives what would run them with
// privileges, as a change of owner does, and removes such a file it keeps. It
// leaves device nodes as they are, which no installation container of this
// daemon can make, see installUser.capDrop, but one an earlier daemon left may
// still be there; and a container that may still run goes on writing into the
// directory once it is handed over.
//
// The output names the installation container, and has the operator make sure
// first that it no longer runs: until it stops, it may write into the
// directory, set-user-ID files of root included where it runs as root, and
// nothing checks what it writes there once the directory is given back.
//
// The command that gives the directory back acts on ".", in the directory the
// shell has gone to with cd -P and /bin/pwd -P has shown, as the refusal of
// fsutil does: given the path, chown and chmod would act on whatever stands
// under the names on the way by then, and whoever can write to the directory
// that holds the server directory can put a symlink to a directory of the node
// in its place. chown and chmod run only where test finds the shell in the
// server directory, by the path the daemon knows it by, as in the refusal:
// where cd -P failed, on a typo or on what was left in place of the
// directory, the shell is still where root was, its home say, and where a
// symlink in its place led elsewhere, the shell is there. chown would give
// that directory to the game server user.
func (ci *containerInstall) tellLocked(why string) {
	dir := shellQuote(ci.source)

	_, _ = fmt.Fprintf(ci.out,
		"The server directory stays locked to root, as %s: the game server cannot use it until an installation "+
			"container checks it again, or until an operator checks what it holds and gives it back as root. "+
			"First make sure that the installation container, %s, no longer runs: it may write into the directory "+
			"until it stops. "+
			"Make sure it is the directory of this game server: cd -P %s && /bin/pwd -P goes to it and prints "+
			`where that is. From there, give it back: test "$(/bin/pwd -P)" = %s && chown %s . && chmod %s .`+"\n"+
			"An installation or update of a game with installation rules, files from a repository or from Steam, "+
			"hands the directory to the game server user without this check: the files it gives lose their "+
			"set-user-ID bit, a set-group-ID bit their group may run them with and their file capabilities, the "+
			"files it keeps are removed where they have any of these, device nodes stay as they are, and an "+
			"installation container that still runs goes on writing into the directory: check it before that.\n",
		why, ci.containerName, dir, dir, shellQuote(ci.ownerUID+":"+ci.ownerGID), chmodMode(ci.lock.mode),
	)
}

// containerCreated readies the server directory once the container has been
// created, before anything is copied into it and before it starts. A user
// given by name is looked up in the image, see lookUpNamedUser, and a server
// directory locked as it belonged to root is checked and handed over, see
// checkLeftToRoot, unless the container runs as root of the node.
func (ci *containerInstall) containerCreated(ctx context.Context, archive containerArchive) error {
	if os.Geteuid() != 0 {
		return nil
	}

	if ci.user.named && containerRootIsNodeRoot {
		if err := ci.lookUpNamedUser(ctx, archive); err != nil {
			return err
		}
	}

	if ci.lock != nil && ci.lock.beforeHandOver {
		return ci.checkLeftToRoot()
	}

	return nil
}

// lookUpNamedUser learns the uid a user given by name runs as from the image,
// see imageUser. One the image gives uid 0 runs as root of the node, see
// runsAsNodeRoot, and the server directory is locked for it as for root. Any
// other uid is noted for the sweep, see installUser.nodeUID. A name the image
// gives no uid is refused: the engine would refuse to start the container.
func (ci *containerInstall) lookUpNamedUser(ctx context.Context, archive containerArchive) error {
	name := ci.user.name()

	uid, root, err := imageUser(ctx, archive, name)
	if err != nil {
		return errors.WithMessagef(err,
			"refusing to run the installation container %s, as its uid is not known: it runs once %s in %s "+
				"is a numeric uid:gid",
			ci.user.who(), ci.user.setting.key, ci.user.setting.source,
		)
	}

	if !root {
		// A uid field that is not an int counts as root, see uidFieldIsRoot.
		if n, convErr := strconv.Atoi(uid); convErr == nil {
			ci.user.imageUID = new(engineUID(n))
		}

		_, _ = fmt.Fprintf(ci.out, "The image gives the user %q uid %s.\n", name, uid)

		return nil
	}

	ci.user.imageRoot = true

	_, _ = fmt.Fprintf(ci.out,
		"Warning: the image gives the user %q uid 0: the installation container runs as root of the node, "+
			"with every capability dropped, as %s in %s asks.\n",
		name, ci.user.setting.key, ci.user.setting.source,
	)

	return ci.lockServerDir()
}

// checkLeftToRoot checks what the server directory, locked as it belonged to
// root, holds, and hands it to the game server user with the mode it had,
// see lockLeftToRoot. Where the check fails, it stays locked and the
// installation fails: the container could write nothing into it.
func (ci *containerInstall) checkLeftToRoot() error {
	ci.lock.checked = true

	report, err := ci.sweepLocked()
	quiet := ci.lock.quiet && err == nil && report.empty()

	if !quiet {
		report.write(ci.out, sweptBeforeTheContainer, ci.ownerUID+":"+ci.ownerGID, true)
	}

	if err != nil {
		ci.tellLocked("the check of what it held before the installation failed")

		return errors.WithMessage(err, "failed to check the files the server directory held before the installation")
	}

	return ci.handBack(quiet)
}

// containerStarts tells the installation that the container may run from now
// on, whatever its start request ends with.
func (ci *containerInstall) containerStarts() {
	ci.started = true
}

// close ends the installation, after the sweep. A locked server directory
// that was neither checked nor seen by a container that started gets its
// owner and mode back: nothing ran that could have left anything in it, and
// a lock an earlier installation left stays. A locked one that was not given
// back otherwise stays locked, see unlock and checkLeftToRoot: the container
// may have run, or what it holds failed the check.
func (ci *containerInstall) close() {
	if ci.lock != nil && !ci.started && !ci.lock.checked {
		err := ci.giveBack(ci.lock.owner, ci.lock.mode)

		switch {
		case err != nil:
			_, _ = fmt.Fprintf(ci.out, "Warning: %s, the server directory stays locked to root\n", err)
		case ci.lock.beforeHandOver && !ci.lock.quiet:
			_, _ = fmt.Fprintf(ci.out,
				"The server directory stays root's, with mode %s: the installation ended before what it holds "+
					"was checked.\n",
				chmodMode(ci.lock.mode),
			)
		}
	}

	_ = ci.serverDir.Close()
	ci.release()
}

// checkMountSource makes sure the path the container engine is given leads to
// the server directory the installation opened. A symlink put in place of the
// directory, or of one above it, would have the engine mount whatever the
// link names, and the sweep would then walk a directory the container never
// saw.
//
// The engine resolves the path once more when it starts the container, so the
// check narrows the window rather than closes it. For a container that may run
// as root, checkRootMountLayout has closed it: nobody but root can change the
// path then. Any other container runs as the user the game server runs as,
// which gains nothing from a mount it could reach as itself, or as a uid the
// operator named in docker_installation_user: a mount redirected to a
// directory of that uid elsewhere on the node would have the container read
// and write there. That holds where containers run on the kernel of the node.
// On macOS, the virtual machine they run in reaches the directories of the
// node it shares with the access of the user that runs it, whoever the
// container runs as, and a mount redirected into one of them gives any such
// container, the one of the game server user included, what that user may
// reach there. To redirect it, a process of the game server user has to
// replace a directory on the path at that moment, which takes one on the node
// itself: a node that runs its game servers in containers has none, as a game
// server container sees its own server directory alone.
func (ci *containerInstall) checkMountSource() error {
	opened, err := ci.serverDir.Stat(".")
	if err != nil {
		return errors.Wrap(err, "failed to stat the server directory")
	}

	// Why the path leads nowhere is not told: it may lead through a symlink of
	// the tenant, and the daemon looks where the link names as root.
	named, err := os.Stat(ci.source)
	if err != nil || !os.SameFile(opened, named) {
		return errors.Wrapf(errMountSourceReplaced, "refusing to mount %s", ci.source)
	}

	return nil
}

// scriptArchive packs the installation script for the container to receive.
func (ci *containerInstall) scriptArchive(script string) (*bytes.Reader, error) {
	archive, err := installScriptArchive(script, ci.user.uid, ci.user.gid)
	if err != nil {
		return nil, err
	}

	return bytes.NewReader(archive.Bytes()), nil
}

// finish sweeps the server directory once the installation container is
// gone, whatever became of it: a container that failed, timed out or was
// cancelled had as much time to leave something behind as one that succeeded.
// A locked server directory is then given back, see unlock. finish returns
// what the installation ends with, runErr first. A container that exited with
// success and could not be removed fails nothing: it runs no more, and the
// next installation removes it.
func (ci *containerInstall) finish(runErr, removeErr error) error {
	ci.containerStarts()

	mayStillRun := false

	switch {
	case removeErr == nil:
	case runErr == nil:
		_, _ = fmt.Fprintf(ci.out,
			"Warning: %s, the container has exited and the next installation removes it\n", removeErr)
	default:
		mayStillRun = true

		_, _ = fmt.Fprintf(ci.out,
			"Warning: %s, the server directory is checked while it may still be running\n", removeErr)
	}

	err := ci.sweep()
	if ci.lock != nil {
		err = ci.unlock(err, mayStillRun)
	}

	if runErr == nil {
		return err
	}

	if err != nil {
		_, _ = fmt.Fprintf(ci.out, "Warning: %s\n", err)
	}

	return runErr
}

// sweep walks the server directory, see sweepInstalledTree. Ownership is
// handed over only by a daemon that runs as root: no other user can give a
// file away, and one that tried would fail an installation that the
// container finished.
//
// A locked server directory is locked again first: root in the container may
// have changed its owner or its mode. The sweep leaves it locked, see
// sweepLockedTree.
//
// After a container that ran as a user of the node other than root, on a node
// that does not protect hard links, an entry other than a directory of any
// other user than that one and the game server user keeps its owner: the
// container could not have made it, and it may be an entry of the node the
// game server user gave a name in the server directory, see
// sweepConfinedTree. Where hard links are protected, the game server user can
// give a name only to a file it owns or may read and write, and such an entry
// is handed over as any other: files an earlier daemon or installation left
// to root, and files of a user the game server ran as before, have the game
// server user own them again.
//
// Where containers do not run on the kernel of the node, as on macOS, the
// confined rule does not apply, see installUser.nodeUID: what a container
// makes in the server directory belongs to the user the virtual machine runs
// as, which the daemon does not know. Only an entry with more than one name
// keeps its owner there.
func (ci *containerInstall) sweep() error {
	handOver := os.Geteuid() == 0
	containerUID, confined := ci.user.nodeUID()
	confined = confined && handOver && !hardLinksProtected()

	var (
		report sweepReport
		err    error
	)

	switch {
	case ci.lock != nil:
		report, err = ci.sweepLocked()
	case confined:
		report, err = sweepConfinedTree(ci.serverDir, ci.ownerUID, ci.ownerGID, containerUID)
	default:
		report, err = sweepInstalledTree(ci.serverDir, ci.ownerUID, ci.ownerGID, handOver)
	}

	report.write(ci.out, sweptAfterTheContainer, ci.ownerUID+":"+ci.ownerGID, handOver)

	if report.otherKept.count > 0 {
		ci.tellKeptForeign()
	}

	if err != nil {
		return errors.WithMessage(err, "failed to check the files the installation left in the server directory")
	}

	return nil
}

// tellKeptForeign tells why the sweep left files of other users to them, see
// sweep, and how an operator gives the game server user the ones that are its
// own: what an earlier daemon or an installation that ran as root left there,
// or what a user the game server ran as before owns. Until then the game
// server, and an installation that rewrites them, cannot write them.
//
// The tree is the tenant's. Its game server, in a container as well, can
// replace any directory in it by a symlink to a directory of the node, and a
// command that names a file by its path follows that symlink, chown -h
// included: -h spares the last name alone. The operator picks a file by its
// inode number instead, through find, which follows no symlink and runs chown
// -h in the directory it holds, with the game server stopped, so that it
// renames no other file into the place of the one find found.
func (ci *containerInstall) tellKeptForeign() {
	dir := shellQuote(ci.source)

	_, _ = fmt.Fprintf(ci.out,
		"Hard links are not protected on this node (fs.protected_hardlinks is not 1), so a file of another user "+
			"may be a file of the node the game server user gave a name in the server directory.\n"+
			"With the game server stopped, find lists every file the game server user does not own, its inode "+
			"number first, and follows no symlink: find %s ! -type d ! -user %s -ls\n"+
			"A chown of the path of such a file would follow a directory on it that the game server user replaced "+
			"by a symlink, so an operator who has checked them gives the game server user the ones that are its own "+
			"by inode number, through find: find %s -inum <inode> -execdir chown -h %s {} +\n",
		dir, shellQuote(ci.ownerUID), dir, shellQuote(ci.ownerUID+":"+ci.ownerGID),
	)
}

// sweepLocked locks the server directory again, as root in the container may
// have changed its owner or its mode, and sweeps what it holds, see
// sweepLockedTree. Where the lock fails, the sweep still clears what it can,
// and the server directory is not given back: the error is returned.
func (ci *containerInstall) sweepLocked() (sweepReport, error) {
	lockErr := ci.relock()

	report, err := sweepLockedTree(ci.serverDir, ci.ownerUID, ci.ownerGID)
	if lockErr != nil {
		return report, errors.WithMessage(lockErr, "failed to lock the server directory again before checking it")
	}

	return report, err
}

// removeInstallContainer removes the installation container with a context of
// its own: the context of the installation may be what ended it, and a
// container left running would go on writing into the server directory.
func removeInstallContainer(ctx context.Context, remove func(context.Context) error) error {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), installCleanupTimeout)
	defer cancel()

	if err := remove(cleanupCtx); err != nil {
		return errors.WithMessage(err, "failed to remove the installation container")
	}

	return nil
}

// checkRootMountLayout is the condition the server directory is mounted into a
// root installation container on. The container engine is given the path of
// the directory and resolves it itself, as root, when it starts the container.
// A symlink put in place of the server directory, or of a directory above it,
// at that moment mounts whatever it names, and root in the container writes
// there as root of the node. Only a path that nobody but root can change leads
// to the server directory however late the engine resolves it: every
// directory it passes through belongs to root and nobody else may write it.
//
// The daemon's own user counts as root here. A daemon that does not run as
// root reaches the container engine as that user, so the user can do whatever
// a root container can already.
//
// Every directory on the way that fails the condition is reported, and the
// ones to give to root are returned. None are returned where the walk stopped
// short of the server directory: the directories past that point are unknown.
func checkRootMountLayout(workDir, source string) (rootLayout, error) {
	if !fileOwnersKnown {
		return rootLayout{}, nil
	}

	if !filepath.IsAbs(workDir) {
		return rootLayout{}, errors.Wrapf(errMountPathNotAbsPath, "%s", workDir)
	}

	// source is the work directory joined with the path of the server
	// directory in it. The walk takes the steps the engine takes to resolve
	// it, and checks the work directory on its own on the way.
	workDir = filepath.Clean(workDir)

	rel, err := filepath.Rel(workDir, source)
	if err != nil || !filepath.IsLocal(rel) {
		return rootLayout{}, errors.Wrapf(errMountPathOutsideWorkDir, "%s", source)
	}

	walk, err := newMountPathWalk()
	if err != nil {
		return rootLayout{}, err
	}
	defer walk.close()

	if err = walk.follow(workDir); err != nil {
		return rootLayout{}, errors.WithMessagef(err, "failed to resolve the work directory %s", workDir)
	}

	found := rootLayout{workDir: walk.cur}

	walk.checkHere()

	if err = walk.follow(rel); err != nil {
		if len(walk.unsafe) == 0 {
			return rootLayout{}, errors.WithMessagef(err, "failed to resolve %s", source)
		}

		walk.stop(fmt.Sprintf("the rest of the path could not be checked: %v", err))
	}

	found.dirs, err = walk.verdict()

	return found, err
}

// mountEntry is what the mount path walk takes from an entry on the way.
type mountEntry struct {
	uid  int64
	mode os.FileMode
	// id tells the entry from any other, where the system tells it.
	id mountEntryID
}

// mountPathWalk follows a host path the way the kernel does when the container
// engine mounts it, and checks every directory it looks an entry up in.
type mountPathWalk struct {
	links int
	// unsafe are the directories a user other than root can change, in the
	// order the walk met them.
	unsafe []unsafeMountDir
	// stopped tells why the walk ended short of the end of the path.
	stopped string

	top mountEntry
	// cur is the directory the walk stands in, and curEntry what it is.
	cur      string
	curEntry mountEntry
	// guarded holds cur open once the walk has met a directory a user other
	// than root can change, see guard.
	guarded *mountDir
}

type unsafeMountDir struct {
	path   string
	reason string
	// sticky is set for a sticky directory: the entry of another user it holds
	// needs another owner, not the directory.
	sticky bool
}

func newMountPathWalk() (*mountPathWalk, error) {
	top := string(filepath.Separator)

	info, err := os.Lstat(top)
	if err != nil {
		return nil, errors.Wrapf(err, "failed to stat %s", top)
	}

	entry := mountEntryOf(info)

	return &mountPathWalk{top: entry, cur: top, curEntry: entry}, nil
}

func (w *mountPathWalk) close() {
	if w.guarded != nil {
		w.guarded.close()
	}
}

// follow walks the components of p from the directory the walk stands in.
func (w *mountPathWalk) follow(p string) error {
	queue := strings.Split(filepath.ToSlash(p), "/")

	for len(queue) > 0 && w.stopped == "" {
		name := queue[0]
		queue = queue[1:]

		switch {
		case name == "" || name == ".":
		case w.guarded != nil:
			w.stepGuarded(name)
		default:
			target, err := w.step(name)
			if err != nil {
				return err
			}

			queue = append(target, queue...)
		}
	}

	return nil
}

// step looks name up in the directory the walk stands in, which nobody but
// root has been able to change so far, and returns the components of the
// symlink it finds there: they are followed as the kernel follows them.
func (w *mountPathWalk) step(name string) ([]string, error) {
	if name == ".." {
		// cur holds no symlink, so its parent is the lexical one.
		parent := filepath.Dir(w.cur)

		info, err := os.Lstat(parent)
		if err != nil {
			return nil, errors.Wrapf(err, "failed to stat %s", parent)
		}

		w.cur, w.curEntry = parent, mountEntryOf(info)

		return nil, nil
	}

	next := filepath.Join(w.cur, name)

	info, err := os.Lstat(next)
	if err != nil {
		return nil, errors.Wrapf(err, "failed to stat %s", next)
	}

	child := mountEntryOf(info)

	if w.check(w.cur, w.curEntry, &child) {
		w.guard()
		w.stepGuarded(name)

		return nil, nil
	}

	if child.mode&os.ModeSymlink != 0 {
		if w.links++; w.links > maxMountPathLinks {
			return nil, errors.Wrapf(errMountPathLinks, "%s", next)
		}

		target, err := os.Readlink(next)
		if err != nil {
			return nil, errors.Wrapf(err, "failed to read the symlink %s", next)
		}

		if filepath.IsAbs(target) {
			w.cur, w.curEntry = string(filepath.Separator), w.top
		}

		return strings.Split(filepath.ToSlash(target), "/"), nil
	}

	if !child.mode.IsDir() {
		return nil, errors.Wrapf(errMountPathNotADir, "%s", next)
	}

	w.cur, w.curEntry = next, child

	return nil, nil
}

// guard opens the directory the walk stands in, which a user other than root
// can change, so that whatever the walk meets from here on may be the
// tenant's. The walk then looks entries up only through the directories it
// holds open, and follows no symlink: one the tenant put on the way would have
// the walk, which runs as root, tell what lies where the link leads and name
// directories there to give to root. The path of the directory itself is one
// nobody but root can change.
func (w *mountPathWalk) guard() {
	dir, entry, err := openMountDir(w.cur)
	if err == nil {
		dir, entry, err = holdMountDir(dir, entry, w.curEntry)
	}

	if err != nil {
		w.stop(fmt.Sprintf("%q could not be opened (%v)", w.cur, err))

		return
	}

	w.guarded, w.curEntry = dir, entry
}

// stepGuarded looks name up in the directory the walk holds open, and goes
// into it where it is a directory.
func (w *mountPathWalk) stepGuarded(name string) {
	if w.guarded == nil {
		return
	}

	if name == ".." {
		w.stop(fmt.Sprintf("%q leads out of a directory a user other than root can change",
			w.cur+string(filepath.Separator)+name))

		return
	}

	next := filepath.Join(w.cur, name)

	child, err := w.guarded.lookup(name)
	if err != nil {
		w.stop(fmt.Sprintf("%q could not be checked (%v)", next, err))

		return
	}

	w.check(w.cur, w.curEntry, &child)

	switch {
	case child.mode&os.ModeSymlink != 0:
		w.stop(fmt.Sprintf("%q is a symlink below a directory a user other than root can change, "+
			"which the check does not follow", next))

		return
	case !child.mode.IsDir():
		w.stop(fmt.Sprintf("%q is not a directory", next))

		return
	}

	dir, entry, err := w.guarded.enter(name)
	if err == nil {
		dir, entry, err = holdMountDir(dir, entry, child)
	}

	if err != nil {
		w.stop(fmt.Sprintf("%q could not be opened (%v)", next, err))

		return
	}

	w.guarded.close()
	w.guarded, w.cur, w.curEntry = dir, next, entry
}

// holdMountDir takes dir, which the walk opened by name and got describes, as
// the directory to hold when it is the one want describes, found by that name
// a moment before. Otherwise it is closed: the name may lead elsewhere by now.
func holdMountDir(dir *mountDir, got, want mountEntry) (*mountDir, mountEntry, error) {
	if got.id != want.id {
		dir.close()

		return nil, mountEntry{}, errMountPathReplaced
	}

	return dir, got, nil
}

// checkHere checks the directory the walk stands in for what it is on its own,
// not for an entry it holds.
func (w *mountPathWalk) checkHere() {
	if w.stopped == "" {
		w.check(w.cur, w.curEntry, nil)
	}
}

func (w *mountPathWalk) stop(why string) {
	w.stopped = why
}

// check records dir, holding child, when a user other than root can change
// it, see mountDirRisk, and reports whether one can.
func (w *mountPathWalk) check(dir string, entry mountEntry, child *mountEntry) bool {
	reason, sticky := mountDirRisk(entry, child)
	if reason == "" {
		return false
	}

	if !slices.ContainsFunc(w.unsafe, func(u unsafeMountDir) bool { return u.path == dir }) {
		w.unsafe = append(w.unsafe, unsafeMountDir{path: dir, reason: reason, sticky: sticky})
	}

	return true
}

// verdict returns the directories the walk found to give to root, and an
// error that tells what is wrong with each one it found. Where the walk
// stopped short, no directory is returned: those past that point are unknown,
// and a command that gave only the ones before it to root would not do.
func (w *mountPathWalk) verdict() ([]string, error) {
	if len(w.unsafe) == 0 && w.stopped == "" {
		return nil, nil
	}

	dirs := make([]string, 0, len(w.unsafe))
	reasons := make([]string, 0, len(w.unsafe)+1)

	for _, u := range w.unsafe {
		reasons = append(reasons, fmt.Sprintf("%q %s", u.path, u.reason))

		if !u.sticky {
			dirs = append(dirs, u.path)
		}
	}

	if w.stopped != "" {
		reasons = append(reasons, w.stopped)
		dirs = nil
	}

	return dirs, errors.Wrap(errUnsafeMountLayout, strings.Join(reasons, ", "))
}

// mountDirRisk tells why a user other than root can change the directory dir
// describes, holding child, or returns "" when nobody can: who may write a
// directory can put anything in place of its entries. In a directory with the
// sticky bit others may create entries but not replace one they do not own,
// so it passes for a child that belongs to root. child is nil for a directory
// that is checked on its own.
func mountDirRisk(dir mountEntry, child *mountEntry) (reason string, sticky bool) {
	if !isTrustedOwner(dir.uid) {
		return fmt.Sprintf("belongs to uid %d", dir.uid), false
	}

	if dir.mode.Perm()&0o022 == 0 {
		return "", false
	}

	sticky = dir.mode&os.ModeSticky != 0
	if sticky && child != nil && isTrustedOwner(child.uid) {
		return "", false
	}

	return fmt.Sprintf("is writable by group or others (%s)", dir.mode.Perm()), sticky
}

func isTrustedOwner(uid int64) bool {
	return uid == 0 || uid == int64(os.Geteuid())
}
