//go:build linux

package processmanager

import (
	"context"
	"io"
	"io/fs"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/gameap/daemon/internal/app/domain"
	"github.com/gameap/daemon/pkg/logger"
	"github.com/pkg/errors"
	"golang.org/x/sys/unix"
)

// The console of a game server under the system scope is a pair of files its
// units are wired to: the log systemd appends the output of the game server
// to, and the FIFO of the socket unit, which systemd hands to the game server
// as its standard input. systemd opens the log with root's privileges on every
// start, before it switches to User=, and creates the FIFO itself. The daemon
// reads the one and writes the other for the console, as root too.
//
// Both used to be kept in <work_path>/.systemd-services. Where work_path
// belongs to the user the game servers run as, a tenant could put a link there
// in place of either file: systemd then appended the output of a game server
// to any file of the host, and the console wrote what a tenant typed into any
// file and read any file back. They are kept in <state_path>/systemd now,
// where nobody but root can put anything, and every open refuses a link and
// checks what it got: the log has to be a regular file and the input a FIFO,
// owned by root or the daemon and known by no other name.
//
// A game server can reopen its standard output and error, /dev/stdout and
// /dev/stderr, which lead to the log, only if its user may write to the log
// itself: systemd opens the log as root and hands the descriptor over. The
// daemon therefore gives the log in the state directory to the user the unit
// runs as, through its descriptor, and accepts that owner for it there. It
// makes a new log for every restart and every start of a service that is not
// running, see newLog, and for a start of a running service whose units now
// run the game server as another user, or whose log is not one newLog or
// systemd could have made for that user, see renewLogForTheUnit: whoever the
// log of the previous run belonged to keeps nothing of the new one. The
// directory stays root's alone, so nobody can put another file in its place.
// The input stays root's, as systemd makes it.
//
// A server whose units an older daemon wrote keeps its files in the work
// directory for a while: the log until systemd starts the service again, see
// moveConsoleLogs, and the input until the socket unit is written anew while
// it does not listen. Those
// files are reached through the work directory as an os.Root, checked the
// same way, and nothing is ever created there. They have to be as open as
// older daemons and systemd made them as well, see checkLegacyConsoleFile.
// Which of the two places a server uses is told by the state directory: only
// the daemon and systemd put files there, and only for units that point at
// them.

const (
	systemdStateSubdir                 = "systemd"
	systemdStateSubdirPerm os.FileMode = 0o700
	consoleLogPerm         os.FileMode = 0o600

	logFileSuffix   = ".log"
	stdinFileSuffix = ".stdin"

	// consoleOpenFlags go with every open of a console file. O_NONBLOCK keeps
	// the open of a FIFO from waiting: of one put in place of the log until
	// somebody writes to it, of the console input until its socket listens.
	consoleOpenFlags = unix.O_NOFOLLOW | unix.O_NONBLOCK | unix.O_NOCTTY | unix.O_CLOEXEC
)

// consoleFileKind is what a console file has to be.
type consoleFileKind int

const (
	consoleLog consoleFileKind = iota
	consoleInput
)

// consoleDirPath is the directory the units of the system scope are written
// to keep their console files in.
func (pm *SystemD) consoleDirPath() string {
	return filepath.Join(pm.cfg.StateDir(), systemdStateSubdir)
}

// consoleDir makes sure the directory of the console files exists and, on a
// daemon that runs as root, that nobody but root can change it.
func (pm *SystemD) consoleDir() (string, error) {
	dir, err := pm.cfg.EnsureStateSubdir(systemdStateSubdir, systemdStateSubdirPerm)
	if err != nil {
		return "", errors.WithMessage(err, "failed to prepare the directory of the console files")
	}

	return dir, nil
}

// consoleFileNames returns the names the console file with suffix may have for
// server: its XID, which units are named after, or its UUID, which units were
// named after before.
func consoleFileNames(server *domain.Server, suffix string) []string {
	names := []string{server.XID() + suffix}

	// The UUID comes from the panel, and only a single path element names a
	// file in the directory it is looked up in.
	uuid := server.UUID()
	if uuid != "" && uuid != server.XID() && !strings.ContainsAny(uuid, "/\x00") {
		names = append(names, uuid+suffix)
	}

	return names
}

// openConsoleFile opens the console file with suffix of server: the one in the
// state directory or, while there is none, the one an older daemon wired the
// units of server to in the work directory.
func (pm *SystemD) openConsoleFile(
	server *domain.Server, suffix string, flag int, kind consoleFileKind,
) (*os.File, error) {
	names := consoleFileNames(server, suffix)

	// Only the log in the state directory may belong to the user of the game
	// server, whom the daemon gives it to.
	var owners []uint32
	if kind == consoleLog {
		owners = logOwners(server)
	}

	var f *os.File

	open := func(owners []uint32) func(dir *os.File) error {
		return func(dir *os.File) error {
			var err error
			f, err = openFirstConsoleFile(dir, names, flag, kind, owners)

			return err
		}
	}

	// A FIFO in the state directory that nothing reads is left from a socket
	// that was stopped, and the input of a server whose socket an older daemon
	// wrote may still be listened on in the work directory.
	err := pm.inConsoleDir(open(owners))
	if !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, ErrServiceNotRunning) {
		return f, err
	}

	legacyErr := pm.inLegacyConsoleDir(open(nil))
	if errors.Is(legacyErr, fs.ErrNotExist) {
		return nil, err
	}

	if legacyErr != nil {
		return nil, legacyErr
	}

	if err := checkLegacyConsoleFile(f, kind); err != nil {
		_ = f.Close()

		return nil, err
	}

	return f, nil
}

// checkLegacyConsoleFile tells whether f, a console file of kind that
// checkConsoleFile let through from the directory in the work directory older
// daemons kept the console files in, may be used: the log only if its group
// and everyone else may read it, the input only if its group and everyone else
// may write to it, and either only with no access control list. Older daemons
// made their logs with os.Create, and systemd makes the logs of append: and
// file: as 0666 less the umask of the unit, 0644 by default, and the FIFO of
// ListenFIFO= as 0666: the files of older units are that open.
//
// The tenant of a game server may own the work directory, and so that
// directory, and can give a file of root a name there. checkConsoleFile
// refuses such a file while it has another name. Once root drops the other
// names, as passwd does when it renames a new /etc/shadow over the old one, or
// as log rotation does when it removes an old log, the name of the tenant is
// the only one: a file of root with one name, as the log of an older unit is.
// Reading such a file for the console, or writing to it, gives the tenant
// nothing only if the tenant may do so anyway. Linux checks a user of the
// group of a file against the permissions of the group alone, which can be
// narrower than those of the others, and an access control list can refuse a
// user what the permissions show.
func checkLegacyConsoleFile(f *os.File, kind consoleFileKind) error {
	info, err := f.Stat()
	if err != nil {
		return errors.Wrapf(err, "failed to check %s", f.Name())
	}

	need, what := os.FileMode(0o044), "readable by its group and by everyone, unlike the console logs"
	if kind == consoleInput {
		need, what = 0o022, "writable by its group and by everyone, unlike the console inputs"
	}

	if info.Mode().Perm()&need != need {
		return errors.WithMessagef(
			ErrConsoleFileRefused, "%s is not %s older daemons kept in the work directory", f.Name(), what,
		)
	}

	acl, err := hasAccessACL(f)
	if err != nil {
		return err
	}

	if acl {
		return errors.WithMessagef(
			ErrConsoleFileRefused,
			"%s has an access control list, unlike the console files older daemons kept in the work directory",
			f.Name(),
		)
	}

	return nil
}

// accessACLAttr is the extended attribute Linux keeps the access control list
// of a file in when the list has entries beyond the ones of the owner, the
// group and the others, which the permissions show.
const accessACLAttr = "system.posix_acl_access"

// hasAccessACL tells whether f has an access control list beyond its
// permissions. A file on a file system that keeps no such lists has none.
func hasAccessACL(f *os.File) (bool, error) {
	conn, err := f.SyscallConn()
	if err != nil {
		return false, errors.Wrapf(err, "failed to check %s", f.Name())
	}

	var attrErr error

	err = conn.Control(func(fd uintptr) {
		_, attrErr = unix.Fgetxattr(int(fd), accessACLAttr, nil)
	})
	if err != nil {
		return false, errors.Wrapf(err, "failed to check %s", f.Name())
	}

	switch {
	case attrErr == nil:
		return true, nil
	case errors.Is(attrErr, unix.ENODATA), errors.Is(attrErr, unix.EOPNOTSUPP):
		return false, nil
	}

	return false, errors.Wrap(
		&fs.PathError{Op: "getxattr", Path: f.Name(), Err: attrErr}, "failed to check console file",
	)
}

// logOwners returns the user the unit of server runs the game server as,
// whom the daemon gives its console log to, as the owner the log may have
// besides root and the daemon. It returns none when the user cannot be told:
// a log of that user is then refused, and says whose it is.
func logOwners(server *domain.Server) []uint32 {
	u, err := serverUser(server)
	if err != nil {
		return nil
	}

	return ownerIDs(u)
}

// ownerIDs returns the uid of u as the one owner a file the daemon gave to u
// may have besides root and the daemon, or none when it is not a number.
func ownerIDs(u *user.User) []uint32 {
	uid, err := strconv.ParseUint(u.Uid, 10, 32)
	if err != nil {
		return nil
	}

	return []uint32{uint32(uid)}
}

// inConsoleDir calls fn with the directory of the console files in the state
// directory.
func (pm *SystemD) inConsoleDir(fn func(dir *os.File) error) error {
	path, err := pm.consoleDir()
	if err != nil {
		return err
	}

	dir, err := os.Open(path)
	if err != nil {
		return errors.Wrapf(err, "failed to open %s", path)
	}
	defer func() { _ = dir.Close() }()

	return fn(dir)
}

// inLegacyConsoleDir calls fn with the directory older daemons kept the
// console files in. It is reached through the work directory as an os.Root, so
// a link in its place is followed only as long as it stays inside the work
// directory. Anything but a directory in its place counts as no directory, with
// fs.ErrNotExist.
func (pm *SystemD) inLegacyConsoleDir(fn func(dir *os.File) error) error {
	root, err := os.OpenRoot(pm.cfg.WorkDir())
	if err != nil {
		return errors.Wrapf(err, "failed to open the work directory %q", pm.cfg.WorkDir())
	}
	defer func() { _ = root.Close() }()

	// A tenant can put a FIFO in its place, and the open of one for reading
	// waits for a writer: every start of a stopped server on the node and every
	// console call that looks here would hang. O_DIRECTORY refuses anything but
	// a directory before opening it, and O_NONBLOCK keeps an open from waiting
	// in any case.
	dir, err := root.OpenFile(systemdFilesDir, os.O_RDONLY|unix.O_DIRECTORY|unix.O_NONBLOCK, 0)
	if errors.Is(err, unix.ENOTDIR) {
		return errors.WithMessagef(fs.ErrNotExist, "%s in the work directory is not a directory", systemdFilesDir)
	}

	if err != nil {
		return errors.Wrapf(err, "failed to open %s in the work directory", systemdFilesDir)
	}
	defer func() { _ = dir.Close() }()

	return fn(dir)
}

func openFirstConsoleFile(
	dir *os.File, names []string, flag int, kind consoleFileKind, owners []uint32,
) (*os.File, error) {
	var firstErr error

	for _, name := range names {
		f, err := openConsoleFileAt(dir, name, flag, 0, kind, owners)
		if !errors.Is(err, fs.ErrNotExist) {
			return f, err
		}

		if firstErr == nil {
			firstErr = err
		}
	}

	return nil, firstErr
}

// openConsoleFileAt opens name in dir and returns it if it is a console file
// of kind that belongs to root, the daemon or one of owners. A link in place of
// name is refused rather than followed.
func openConsoleFileAt(
	dir *os.File, name string, flag int, perm os.FileMode, kind consoleFileKind, owners []uint32,
) (*os.File, error) {
	path := filepath.Join(dir.Name(), name)

	conn, err := dir.SyscallConn()
	if err != nil {
		return nil, errors.Wrapf(err, "failed to open %s", path)
	}

	var (
		fd      int
		openErr error
	)

	err = conn.Control(func(dirfd uintptr) {
		fd, openErr = unix.Openat(int(dirfd), name, flag|consoleOpenFlags, uint32(perm.Perm()))
	})
	if err != nil {
		return nil, errors.Wrapf(err, "failed to open %s", path)
	}

	switch {
	case openErr == nil:
	case errors.Is(openErr, unix.ELOOP):
		return nil, errors.WithMessagef(ErrConsoleFileRefused, "%s is a symbolic link", path)
	case kind == consoleInput && errors.Is(openErr, unix.ENXIO):
		return nil, errors.WithMessagef(ErrServiceNotRunning, "nothing reads %s", path)
	default:
		return nil, errors.Wrap(&fs.PathError{Op: "open", Path: path, Err: openErr}, "failed to open console file")
	}

	f := os.NewFile(uintptr(fd), path)

	if err := checkConsoleFile(f, kind, owners); err != nil {
		_ = f.Close()

		return nil, err
	}

	return f, nil
}

// checkConsoleFile tells whether f is what the console file of kind has to be:
// the log a regular file, the input a FIFO, made by root, as systemd does, or
// by the daemon, or given to one of owners, and with no other name. A hard link
// would give a tenant the file it leads to: its name is the tenant's while its
// content is not.
func checkConsoleFile(f *os.File, kind consoleFileKind, owners []uint32) error {
	info, err := f.Stat()
	if err != nil {
		return errors.Wrapf(err, "failed to check %s", f.Name())
	}

	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return errors.WithMessagef(ErrConsoleFileRefused, "%s cannot be checked", f.Name())
	}

	switch {
	case kind == consoleLog && !info.Mode().IsRegular():
		return errors.WithMessagef(ErrConsoleFileRefused, "%s is not a regular file", f.Name())
	case kind == consoleInput && info.Mode().Type() != fs.ModeNamedPipe:
		return errors.WithMessagef(ErrConsoleFileRefused, "%s is not a FIFO", f.Name())
	case st.Uid != 0 && st.Uid != uint32(geteuid()) && !slices.Contains(owners, st.Uid):
		return errors.WithMessagef(ErrConsoleFileRefused, "%s is owned by uid %d", f.Name(), st.Uid)
	case st.Nlink != 1:
		return errors.WithMessagef(ErrConsoleFileRefused, "%s has %d names", f.Name(), st.Nlink)
	}

	return nil
}

// unlinkConsoleFile removes name from dir. A missing name is fine, and a
// directory is left alone.
func unlinkConsoleFile(dir *os.File, name string) error {
	path := filepath.Join(dir.Name(), name)

	conn, err := dir.SyscallConn()
	if err != nil {
		return errors.Wrapf(err, "failed to remove %s", path)
	}

	var unlinkErr error

	err = conn.Control(func(dirfd uintptr) {
		unlinkErr = unix.Unlinkat(int(dirfd), name, 0)
	})
	if err != nil {
		return errors.Wrapf(err, "failed to remove %s", path)
	}

	if unlinkErr != nil && !errors.Is(unlinkErr, unix.ENOENT) {
		return errors.Wrap(&fs.PathError{Op: "unlink", Path: path, Err: unlinkErr}, "failed to remove console file")
	}

	return nil
}

// resetLog gives server a new, empty console log before it starts, see newLog.
// The log of a running service is left alone: the service keeps appending to
// the file it was started with, possibly one in the work directory, and a log
// made in the state directory now would hide it from the console.
func (pm *SystemD) resetLog(ctx context.Context, server *domain.Server) error {
	if pm.isUserScope() {
		return pm.resetWorkDirLog(server)
	}

	serviceStatus, err := pm.status(ctx, pm.resolveServiceName(server), io.Discard)
	if err != nil {
		return errors.WithMessage(err, "failed to get service status")
	}

	if serviceStatus == domain.SuccessResult {
		return nil
	}

	return pm.newLog(ctx, server)
}

// newLog puts a new, empty console log in the state directory in place of the
// log of server, for systemd to open for the game server it starts next. It
// gives the log to the user the unit runs the game server as, and removes the
// logs older units pointed at.
//
// The log of the previous run is removed without being opened. It may belong
// to the user the game server ran as before, who can give it names of its own,
// keep it open or hold a lease on it, and such a lease makes an open for
// writing fail for as long as that user keeps taking it again. None of that
// reaches the new log, which the daemon makes itself, with the permissions
// 0600, in a directory nobody but root can change.
//
// A log that cannot be given away stays root's, with a warning, and the server
// starts all the same: it writes to the log through the descriptors systemd
// hands it, and only cannot reopen /dev/stdout and /dev/stderr.
func (pm *SystemD) newLog(ctx context.Context, server *domain.Server) error {
	// The user buildServiceConfig writes into the unit, with the primary group
	// of the user as Group=.
	runAs, err := serverUser(server)
	if err != nil {
		return errors.WithMessage(err, "failed to find the user the game server runs as")
	}

	err = pm.inConsoleDir(func(dir *os.File) error {
		name := server.XID() + logFileSuffix

		if err := removeLog(dir, name); err != nil {
			return err
		}

		f, err := openConsoleFileAt(
			dir, name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, consoleLogPerm, consoleLog, ownerIDs(runAs),
		)
		if err != nil {
			return err
		}
		defer func() { _ = f.Close() }()

		if err := giveToUser(f, runAs.Uid, runAs.Gid); err != nil {
			logger.WithError(ctx, err).Warn(
				"the console log stays root's: the game server cannot reopen /dev/stdout and /dev/stderr",
			)
		}

		return nil
	})
	if err != nil {
		return err
	}

	pm.removeStaleConsoleFiles(ctx, server, logFileSuffix)

	return nil
}

// removeLog removes the console log name from dir, if there is one, without
// opening it. Anything in its place but a regular file is refused and left
// where it is: nobody but root can put a file into dir.
func removeLog(dir *os.File, name string) error {
	path := filepath.Join(dir.Name(), name)

	st, err := statConsoleFileAt(dir, name)

	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case err != nil:
		return err
	case st.Mode&unix.S_IFMT == unix.S_IFLNK:
		return errors.WithMessagef(ErrConsoleFileRefused, "%s is a symbolic link", path)
	case st.Mode&unix.S_IFMT != unix.S_IFREG:
		return errors.WithMessagef(ErrConsoleFileRefused, "%s is not a regular file", path)
	}

	return unlinkConsoleFile(dir, name)
}

// statConsoleFileAt tells what name in dir is without opening it, and without
// following a link in its place.
func statConsoleFileAt(dir *os.File, name string) (*unix.Stat_t, error) {
	path := filepath.Join(dir.Name(), name)

	conn, err := dir.SyscallConn()
	if err != nil {
		return nil, errors.Wrapf(err, "failed to check %s", path)
	}

	var (
		st      unix.Stat_t
		statErr error
	)

	err = conn.Control(func(dirfd uintptr) {
		statErr = unix.Fstatat(int(dirfd), name, &st, unix.AT_SYMLINK_NOFOLLOW)
	})
	if err != nil {
		return nil, errors.Wrapf(err, "failed to check %s", path)
	}

	if statErr != nil {
		return nil, errors.Wrap(&fs.PathError{Op: "lstat", Path: path, Err: statErr}, "failed to check console file")
	}

	return &st, nil
}

// renewLogForTheUnit puts a new log in place of the log of server, see
// newLog, unless that log may go on to the user the units, just written anew
// and loaded, run the game server as. sameUser tells that the unit ran the
// game server as that user before it was written anew, see unitRunsAs.
//
// A start leaves the log of a running service alone, see resetLog, and
// systemctl start does nothing to that service. The units written anew apply
// all the same to every start systemd makes on its own from then on: once the
// game server ends or crashes and systemd brings it back, and when a start
// arrives while systemd waits to restart it. Where the su_user of the server
// changed, systemd would then hand the new user the log of the previous one,
// who may keep a name of that log, or a descriptor to it, and read and write
// the output of the new user through it. The log is therefore kept only when
// the unit runs as the same user as before and the log is a regular file with
// one name of root, of the daemon or of that user, as newLog and systemd make
// it. The running game server keeps writing to the file it has, which the
// console no longer shows. A missing log is left missing: systemd makes it for
// the run it starts, in a directory nobody but root can enter.
//
// For a service that was not running, resetLog made the log before the units
// were loaded, and a start of the previous units in between, as the socket of
// an older unit can make, hands it to the previous user: where the user
// changed, the log is made again. The log is looked at without being opened,
// for the reasons newLog gives.
func (pm *SystemD) renewLogForTheUnit(ctx context.Context, server *domain.Server, sameUser bool) error {
	runAs, err := serverUser(server)
	if err != nil {
		return errors.WithMessage(err, "failed to find the user the game server runs as")
	}

	keep := false

	err = pm.inConsoleDir(func(dir *os.File) error {
		st, err := statConsoleFileAt(dir, server.XID()+logFileSuffix)

		switch {
		case errors.Is(err, fs.ErrNotExist):
			keep = true
		case err != nil:
			return err
		default:
			keep = sameUser && logMadeFor(st, runAs)
		}

		return nil
	})
	if err != nil {
		return err
	}

	if keep {
		return nil
	}

	return pm.newLog(ctx, server)
}

// logMadeFor tells whether st is a log systemd may hand to a game server that
// runs as u: a regular file with one name of root, of the daemon or of u.
func logMadeFor(st *unix.Stat_t, u *user.User) bool {
	if st.Mode&unix.S_IFMT != unix.S_IFREG || st.Nlink != 1 {
		return false
	}

	return st.Uid == 0 || st.Uid == uint32(geteuid()) || slices.Contains(ownerIDs(u), st.Uid)
}

// resetWorkDirLog empties the console log the user scope keeps in the work
// directory, creating it if it is missing.
func (pm *SystemD) resetWorkDirLog(server *domain.Server) error {
	logFile := pm.logFile(server)

	_, err := os.Stat(logFile)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return errors.Wrap(err, "failed to stat log file")
	}

	if errors.Is(err, os.ErrNotExist) {
		err = os.MkdirAll(filepath.Dir(logFile), 0755)
		if err != nil {
			return errors.Wrap(err, "failed to create directory")
		}
	}

	f, err := os.Create(logFile)
	if err != nil {
		return errors.Wrap(err, "failed to create file")
	}

	return errors.Wrap(f.Close(), "failed to close file")
}

// removeStdin removes the stdin FIFO of server, so that the socket unit
// creates it anew when it starts.
func (pm *SystemD) removeStdin(ctx context.Context, server *domain.Server) error {
	if pm.isUserScope() {
		err := os.Remove(pm.stdinFile(server))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return errors.Wrapf(err, "failed to remove stdin FIFO %s", pm.stdinFile(server))
		}

		return nil
	}

	err := pm.inConsoleDir(func(dir *os.File) error {
		return unlinkConsoleFile(dir, server.XID()+stdinFileSuffix)
	})
	if err != nil {
		return errors.WithMessage(err, "failed to remove stdin FIFO")
	}

	pm.removeStaleConsoleFiles(ctx, server, stdinFileSuffix)

	return nil
}

// removeStaleConsoleFiles removes the console files with suffix of server that
// units written before may have pointed at: the one named after the UUID in
// the state directory and both in the work directory. Once the units are
// written anew nothing uses them, so a failure is only reported.
func (pm *SystemD) removeStaleConsoleFiles(ctx context.Context, server *domain.Server, suffix string) {
	names := consoleFileNames(server, suffix)

	err := pm.inConsoleDir(func(dir *os.File) error {
		for _, name := range names[1:] {
			if err := unlinkConsoleFile(dir, name); err != nil {
				return err
			}
		}

		return nil
	})
	if err != nil {
		logger.WithError(ctx, err).Warn("failed to remove a stale console file")
	}

	err = pm.inLegacyConsoleDir(func(dir *os.File) error {
		for _, name := range names {
			if err := unlinkConsoleFile(dir, name); err != nil {
				return err
			}
		}

		return nil
	})
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		logger.WithError(ctx, err).Warn("failed to remove a console file left in the work directory")
	}
}

// openLog opens the console log of server for reading.
func (pm *SystemD) openLog(server *domain.Server) (*os.File, error) {
	if pm.isUserScope() {
		f, err := os.Open(pm.resolveLogFile(server))
		if err != nil {
			return nil, errors.Wrap(err, "failed to open log file")
		}

		return f, nil
	}

	return pm.openConsoleFile(server, logFileSuffix, os.O_RDONLY, consoleLog)
}

// openInput opens the console input of server for writing.
func (pm *SystemD) openInput(server *domain.Server) (*os.File, error) {
	if pm.isUserScope() {
		f, err := os.OpenFile(pm.resolveStdinFile(server), os.O_WRONLY, 0)
		if err != nil {
			return nil, errors.Wrap(err, "failed to open stdin FIFO")
		}

		return f, nil
	}

	return pm.openConsoleFile(server, stdinFileSuffix, os.O_WRONLY, consoleInput)
}

// moveConsoleLogs points the units an older daemon wrote at logs in the state
// directory.
//
// Those units append the output of the game server to a file in the work
// directory, and systemd opens it with root's privileges on every start of the
// service, including the restarts it makes on its own after a crash, which a
// tenant can bring about at will. A server kept running through the upgrade
// would leave that open until it is started again through the daemon. After
// the daemon-reload systemd uses the new path the next time it starts the
// service. A running process keeps the file it has, and the console keeps
// reading that one until systemd creates the new one.
//
// A unit is told to be moved only once systemd has loaded it anew: until a
// daemon-reload succeeds, systemd goes on with the paths in the work
// directory, and the error names the units that wait for it. Where the state
// directory cannot be used, no unit is rewritten, and the error names the
// units that still have their console logs in the work directory.
func (pm *SystemD) moveConsoleLogs(ctx context.Context) error {
	if pm.isUserScope() {
		return nil
	}

	entries, err := os.ReadDir(pm.servicesDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}

	if err != nil {
		return errors.Wrapf(err, "failed to list %s", pm.servicesDir)
	}

	dir := pm.consoleDirPath()

	var (
		moved, left []string
		dirErr      error
	)

	for _, entry := range entries {
		name := entry.Name()
		if !entry.Type().IsRegular() || !strings.HasPrefix(name, servicePrefix) || !strings.HasSuffix(name, ".service") {
			continue
		}

		path := filepath.Join(pm.servicesDir, name)

		unit, err := os.ReadFile(path)
		if err != nil {
			logger.WithError(ctx, errors.Wrapf(err, "failed to read %s", path)).Warn("failed to move a console log")

			continue
		}

		rewritten, changed := moveUnitOutput(string(unit), dir)
		if !changed {
			continue
		}

		if dirErr == nil && len(moved) == 0 {
			_, dirErr = pm.consoleDir()
		}

		if dirErr != nil {
			left = append(left, name)

			continue
		}

		if err := writeFileAtomic(path, []byte(rewritten), 0o644); err != nil {
			logger.WithError(ctx, err).Warn("failed to move a console log")

			continue
		}

		moved = append(moved, name)
	}

	if dirErr != nil {
		return errors.WithMessagef(
			dirErr, "did not rewrite %s to put the console logs into %s, so systemd still writes them into the work directory",
			strings.Join(left, ", "), dir,
		)
	}

	if len(moved) == 0 {
		return nil
	}

	if err := pm.reloadUnits(ctx); err != nil {
		return errors.WithMessagef(
			err, "rewrote %s to put the console logs into %s, but systemd still writes them into the work directory",
			strings.Join(moved, ", "), dir,
		)
	}

	for _, name := range moved {
		logger.Infof(ctx, "The console log of %s is moved to %s", name, dir)
	}

	return nil
}

// moveUnitOutput makes the StandardOutput= and StandardError= lines of unit
// that write to a file outside dir append to the file of the same name in dir.
func moveUnitOutput(unit, dir string) (string, bool) {
	lines := strings.SplitAfter(unit, "\n")
	changed := false

	for i, line := range lines {
		body, newline := strings.CutSuffix(line, "\n")

		key, value, found := strings.Cut(body, "=")
		if !found || (key != "StandardOutput" && key != "StandardError") {
			continue
		}

		path, ok := unitOutputPath(value)
		if !ok || filepath.Dir(path) == dir {
			continue
		}

		name := filepath.Base(path)
		if name == "." || name == string(filepath.Separator) {
			continue
		}

		lines[i] = key + "=append:" + escapeSpecifiers(filepath.Join(dir, name))
		if newline {
			lines[i] += "\n"
		}

		changed = true
	}

	return strings.Join(lines, ""), changed
}

// unitOutputPath returns the file a value of StandardOutput= or
// StandardError= writes to, if it writes to one.
func unitOutputPath(value string) (string, bool) {
	for _, prefix := range []string{"file:", "append:", "truncate:"} {
		if path, ok := strings.CutPrefix(value, prefix); ok {
			return strings.ReplaceAll(path, "%%", "%"), true
		}
	}

	return "", false
}
