package config

import (
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/gameap/daemon/internal/app/fsutil"
	"github.com/pkg/errors"
)

const stateDirPerm os.FileMode = 0o755

// geteuid, rootOnlyWritable and rootOnlyCreatable are variables so that tests
// can see what a daemon that runs as root does without being root.
var (
	geteuid           = os.Geteuid
	rootOnlyWritable  = fsutil.RootOnlyWritable
	rootOnlyCreatable = fsutil.RootOnlyCreatable
)

// isRootDaemon reports whether the daemon runs as root. It never does on
// Windows, where os.Geteuid returns -1.
func isRootDaemon() bool {
	return geteuid() == 0
}

// defaultStatePath returns the state_path of a daemon on goos that has none
// configured.
func defaultStatePath(goos string, getenv func(string) string) string {
	switch goos {
	case "windows":
		programData := getenv("ProgramData")
		if programData == "" {
			programData = `C:\ProgramData`
		}

		return strings.TrimRight(programData, `\/`) + `\gameap-daemon`
	case "darwin":
		return "/Library/Application Support/gameap-daemon"
	default:
		return "/var/lib/gameap-daemon"
	}
}

// StateDir returns the directory the daemon keeps the files it writes for
// itself in: state_path, or the default of the OS when it is not configured.
// Unlike work_path it holds nothing of the game servers, and on a daemon that
// runs as root nobody but root may change it. Windows does not use it yet.
func (cfg *Config) StateDir() string {
	if cfg.StatePath == "" {
		return defaultStatePath(runtime.GOOS, os.Getenv)
	}

	return cfg.StatePath
}

// EnsureStateSubdir makes sure the directory name exists in the state
// directory with the permissions perm, and returns its path. A missing state
// directory is created with the permissions 0755.
//
// On a daemon that runs as root both directories have to be root's alone, as
// fsutil.RootOnlyWritable tells, and nobody else may add an entry to the state
// directory either, sticky or not, or it fails: what the daemon keeps there, it
// acts on as root. A daemon that runs as another user creates them as its own
// and has no privileges for anyone to gain through them, so they are not
// checked.
func (cfg *Config) EnsureStateSubdir(name string, perm os.FileMode) (string, error) {
	if name == "." || filepath.Base(name) != name || !filepath.IsLocal(name) {
		return "", errors.WithMessagef(ErrInvalidStateSubdir, "%q", name)
	}

	stateDir := cfg.StateDir()

	if err := mkdirAllRootOnly(stateDir, stateDirPerm); err != nil {
		return "", stateDirError(stateDir, err)
	}

	dir := filepath.Join(stateDir, name)

	err := os.Mkdir(dir, perm)
	if err != nil && !errors.Is(err, fs.ErrExist) {
		return "", stateDirError(stateDir, errors.Wrapf(err, "failed to create %s", dir))
	}

	info, err := os.Lstat(dir)
	if err != nil {
		return "", errors.Wrapf(err, "failed to check %s", dir)
	}

	if !info.IsDir() {
		return "", errors.WithMessage(ErrNotADirectory, dir)
	}

	// The umask may have taken permissions away from a directory just created,
	// and one left from before may grant more than perm does.
	if info.Mode().Perm() != perm.Perm() {
		if err := os.Chmod(dir, perm); err != nil {
			return "", errors.Wrapf(err, "failed to set the permissions of %s", dir)
		}
	}

	if isRootDaemon() {
		if err := rootOnlyWritable(dir); err != nil {
			return "", errors.WithMessagef(err, "%s cannot be used", dir)
		}
	}

	return dir, nil
}

// stateDirError tells that the state directory stateDir cannot be used, and
// why. The defaults lie in directories of root, so a daemon that runs as
// another user, which keeps only the console files of systemd in the system
// scope there, is told to configure a state_path it can write to.
func stateDirError(stateDir string, err error) error {
	if !isRootDaemon() && errors.Is(err, fs.ErrPermission) {
		return errors.WithMessagef(
			err, "state_path %s cannot be used: a daemon that does not run as root needs state_path "+
				"set to a directory it can write to", stateDir,
		)
	}

	return errors.WithMessagef(err, "state_path %s cannot be used", stateDir)
}

// mkdirAllRootOnly makes sure the directory dir exists, and creates it with
// the permissions perm, along with the directories above it, when it is
// missing. On a daemon that runs as root it fails unless dir is root's alone,
// to the point that nobody else can add an entry to it (see
// fsutil.RootOnlyCreatable): the daemon creates what it keeps there as root.
//
// A root daemon creates the missing directories only below one that is root's
// alone in the same sense. Below a directory that someone else can add an
// entry to, a sticky one such as /tmp included, root would follow the symbolic
// links they put there, in advance or in the moment after the check, and
// create the directories, and change their permissions, where they chose.
func mkdirAllRootOnly(dir string, perm os.FileMode) error {
	info, err := os.Stat(dir)

	switch {
	case errors.Is(err, fs.ErrNotExist):
		if err := createDirAll(dir, perm); err != nil {
			return err
		}
	case err != nil:
		return errors.Wrapf(err, "failed to check %s", dir)
	case !info.IsDir():
		return errors.WithMessage(ErrNotADirectory, dir)
	}

	if isRootDaemon() {
		return rootOnlyCreatable(dir)
	}

	return nil
}

func createDirAll(dir string, perm os.FileMode) error {
	if isRootDaemon() {
		if err := rootOnlyCreatable(existingAncestor(dir)); err != nil {
			return errors.WithMessagef(err, "refusing to create %s", dir)
		}
	}

	if err := os.MkdirAll(dir, perm); err != nil {
		return errors.Wrapf(err, "failed to create %s", dir)
	}

	// The umask may have taken permissions away.
	if err := os.Chmod(dir, perm); err != nil {
		return errors.Wrapf(err, "failed to set the permissions of %s", dir)
	}

	return nil
}

// existingAncestor returns the closest directory above dir that exists.
func existingAncestor(dir string) string {
	for {
		parent := filepath.Dir(dir)
		if parent == dir {
			return dir
		}

		dir = parent

		if _, err := os.Lstat(dir); err == nil {
			return dir
		}
	}
}
