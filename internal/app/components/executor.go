package components

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync/atomic"

	"github.com/gameap/daemon/internal/app/contracts"
	"github.com/gameap/daemon/internal/app/fsutil"
	"github.com/gameap/daemon/pkg/shellquote"
	"github.com/pkg/errors"
)

var ErrEmptyCommand = errors.New("empty command")
var ErrInvalidCommand = errors.New("invalid command")

// ErrPartialCredentials is returned for options that name the user a command
// runs as without its group, or the other way round. Credentials are applied
// only as a pair, so either one alone used to be dropped, and the command ran
// as the daemon itself: as root, where the daemon is root.
var ErrPartialCredentials = errors.New("uid and gid of a command have to be set together")

// ErrInvalidCredentials is returned by a daemon that runs as root for a uid or
// gid that is not written in decimal digits alone, or that does not fit in 32
// bits. The lookup that turns the uid into the user a command runs as reads
// other spellings as well, and some of them as another id: getpwuid_r takes
// "4294967296" for 0, which the check for programs run as root would not have
// taken for root. Leading zeros are allowed: every lookup reads them as the id
// the check reads, and an /etc/passwd edited by hand may write ids with them.
var ErrInvalidCredentials = errors.New("uid or gid of a command is not a decimal number that fits in 32 bits")

var invalidResult = -1

// geteuid is os.Geteuid, a variable so that tests can see what a root daemon
// refuses to run without being root.
var geteuid = os.Geteuid

type Executor struct {
	appendCommandAndExitCode bool
}

// NewExecutor returns a new executor.
// This configuration of executor will append command and exit code to the output.
func NewExecutor() *Executor {
	return &Executor{appendCommandAndExitCode: true}
}

// NewCleanExecutor returns a new executor.
// This configuration of executor will not append command and exit code to the output.
func NewCleanExecutor() *Executor {
	return &Executor{appendCommandAndExitCode: false}
}

func (e *Executor) Exec(ctx context.Context, command string, options contracts.ExecutorOptions) ([]byte, int, error) {
	return Exec(ctx, command, options)
}

func (e *Executor) ExecWithWriter(
	ctx context.Context,
	command string,
	out io.Writer,
	options contracts.ExecutorOptions,
) (int, error) {
	if e.appendCommandAndExitCode {
		_, _ = out.Write([]byte(fmt.Sprintf("%s# %s\n\n", options.WorkDir, redactCommand(command))))
	}

	result, err := ExecWithWriter(ctx, command, out, options)

	if e.appendCommandAndExitCode {
		_, _ = out.Write([]byte("\nExited with " + strconv.Itoa(result) + "\n"))
	}

	return result, err
}

func (e *Executor) ExecArgs(
	ctx context.Context, args []string, options contracts.ExecutorOptions,
) ([]byte, int, error) {
	return ExecArgs(ctx, args, options)
}

func (e *Executor) ExecWithWriterArgs(
	ctx context.Context,
	args []string,
	out io.Writer,
	options contracts.ExecutorOptions,
) (int, error) {
	if e.appendCommandAndExitCode {
		_, _ = out.Write([]byte(fmt.Sprintf("%s# %s\n\n", options.WorkDir, shellquote.Join(redactArgs(args)...))))
	}

	result, err := ExecWithWriterArgs(ctx, args, out, options)

	if e.appendCommandAndExitCode {
		_, _ = out.Write([]byte("\nExited with " + strconv.Itoa(result) + "\n"))
	}

	return result, err
}

func Exec(ctx context.Context, command string, options contracts.ExecutorOptions) ([]byte, int, error) {
	buf := NewSafeBuffer()
	exitCode, err := ExecWithWriter(ctx, command, buf, options)
	if err != nil {
		return nil, invalidResult, err
	}

	out, err := io.ReadAll(buf)
	if err != nil {
		return nil, invalidResult, err
	}

	return out, exitCode, nil
}

func ExecWithWriter(
	ctx context.Context, command string, out io.Writer, options contracts.ExecutorOptions,
) (int, error) {
	if command == "" {
		return invalidResult, ErrEmptyCommand
	}

	args, err := shellquote.Split(command)
	if err != nil {
		return invalidResult, err
	}

	return ExecWithWriterArgs(ctx, args, out, options)
}

func ExecArgs(ctx context.Context, args []string, options contracts.ExecutorOptions) ([]byte, int, error) {
	buf := NewSafeBuffer()
	exitCode, err := ExecWithWriterArgs(ctx, args, buf, options)
	if err != nil {
		return nil, invalidResult, err
	}

	out, err := io.ReadAll(buf)
	if err != nil {
		return nil, invalidResult, err
	}

	return out, exitCode, nil
}

// ExecWithWriterArgs runs args[0] with the remaining arguments in the work
// directory of options, as the user options name or as the daemon itself.
//
// A program named with a path separator is resolved against the work
// directory, and an absolute one is taken as it is. A bare name is looked up in
// PATH, and in the work directory first only for a command that sets
// SearchWorkDir.
//
// A command that runs as root, because the daemon is root and the command runs
// as the daemon itself or as uid 0, has to start a program that is root's
// alone: the program, every directory on the way to it and every symbolic link
// it is reached through must be beyond the reach of any other user (see
// fsutil.RootOnlyWritable). Otherwise whoever can change them runs code as
// root. Since nobody else can change them, what the check saw is what starts.
// Game server commands, which set SearchWorkDir, run the files of their tenant
// by design and are not checked.
//
//nolint:funlen
func ExecWithWriterArgs(
	ctx context.Context, args []string, out io.Writer, options contracts.ExecutorOptions,
) (int, error) {
	if len(args) == 0 {
		return invalidResult, ErrEmptyCommand
	}

	if (options.UID == "") != (options.GID == "") {
		return invalidResult, errors.WithMessagef(
			ErrPartialCredentials, "uid %q, gid %q", options.UID, options.GID,
		)
	}

	asRoot, err := runsAsRoot(options)
	if err != nil {
		return invalidResult, err
	}

	workDir := options.WorkDir
	_, err = os.Stat(workDir)
	if err != nil && options.FallbackWorkDir == "" {
		return invalidResult, errors.Wrapf(err, "invalid work directory %s", workDir)
	} else if err != nil && options.FallbackWorkDir != "" {
		_, err = os.Stat(options.FallbackWorkDir)
		if err != nil {
			return invalidResult, errors.Wrapf(err, "invalid fallback work directory %s", options.FallbackWorkDir)
		}

		workDir = options.FallbackWorkDir
	}

	path, argv0, err := findExecutable(args[0], workDir, options.SearchWorkDir)
	if err != nil {
		return invalidResult, err
	}

	if asRoot && !options.SearchWorkDir {
		if err := fsutil.RootOnlyWritable(path); err != nil {
			return invalidResult, errors.WithMessagef(err, "refusing to run %q as root", path)
		}
	}

	cmd := exec.CommandContext(ctx, path, args[1:]...)
	cmd.Args[0] = argv0
	cmd.Dir = workDir
	cmd.Stdout = out
	cmd.Stderr = out

	// Set environment variables
	if len(options.Env) > 0 {
		cmd.Env = os.Environ()
		for key, value := range options.Env {
			cmd.Env = append(cmd.Env, key+"="+value)
		}
	}

	if options.UID != "" && options.GID != "" {
		cmd, err = setCMDSysProcCredential(cmd, options)
		if err != nil {
			return invalidResult, err
		}
	}

	// exec.CommandContext calls Cancel, which kills the command, only while it
	// watches the context, and it stops watching once Wait has collected the
	// exit. runCommand has Wait collect the exit before it waits for the rest
	// of the output, so a context that ends while the output of a process the
	// command left behind is still read never calls Cancel. Whether the
	// context ended while the command ran is noted here, as the context alone
	// cannot tell once the command has exited. A kill counts unless it reports
	// os.ErrProcessDone, the rule os/exec uses. A command that exits in the
	// very moment its context ends, before Wait has collected it, is still
	// reported as interrupted: a kill reports os.ErrProcessDone only for a
	// command that Wait has collected.
	var interrupted atomic.Bool

	kill := cmd.Cancel
	cmd.Cancel = func() error {
		killErr := kill()
		if !errors.Is(killErr, os.ErrProcessDone) {
			interrupted.Store(true)
		}

		return killErr
	}

	var exitError *exec.ExitError

	err = runCommand(cmd)
	if err == nil {
		// The command ran to completion on its own, so its exit code is real
		// even if the deadline passed after Wait returned: while the output of
		// a process the command left behind was still read, for up to
		// outputWaitDelay, or in the moment before this check.
		return cmd.ProcessState.ExitCode(), nil
	}

	// A command killed because the context ran out looks like a command that
	// exited on a signal: exec.CommandContext kills the child, so Run reports an
	// ExitError with code -1. Reporting that as a plain exit code makes callers
	// read "the probe was cut short" as "the process is not running", so the
	// context error is returned instead and the result is left undetermined,
	// as it is for a command that a context which had already ended kept from
	// starting. A command that failed on its own keeps its exit code, as one
	// that succeeded does, even if the deadline passed after Wait had
	// collected its exit.
	if ctxErr := ctx.Err(); ctxErr != nil && (interrupted.Load() || errors.Is(err, ctxErr)) {
		return invalidResult, errors.Wrap(ctxErr, "command interrupted")
	}

	if !errors.As(err, &exitError) {
		return cmd.ProcessState.ExitCode(), errors.Wrap(err, "failed to execute command")
	}

	return exitError.ExitCode(), nil
}

// findExecutable returns the absolute path of the program name stands for, and
// the argv[0] to start it with: a bare name as it is, the way a shell passes
// it, and the path otherwise.
func findExecutable(name, workDir string, searchWorkDir bool) (string, string, error) {
	bare := filepath.Base(name) == name

	if bare && !searchWorkDir {
		path, err := lookPathInPATH(name)

		return path, name, err
	}

	path := name
	if !filepath.IsAbs(path) {
		path = filepath.Join(workDir, name)
	}

	_, err := os.Stat(path)

	switch {
	case err == nil:
	case bare && errors.Is(err, os.ErrNotExist):
		path, err = lookPathInPATH(name)

		return path, name, err
	default:
		return "", "", errors.Wrap(&exec.Error{Name: name, Err: err}, "executable file not found")
	}

	// The file was found relative to the working directory of the daemon, and
	// exec would look for a relative path in the work directory of the command.
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", "", errors.Wrapf(err, "failed to make path %q absolute", path)
	}

	return abs, abs, nil
}

// lookPathInPATH finds a bare program name in the absolute entries of PATH.
//
// exec.LookPath alone would not do. On Windows it searches the daemon's own
// working directory before PATH and returns a hit there, flagged with
// exec.ErrDot, instead of the program PATH provides, and on Unix the first hit
// in a relative PATH entry is returned the same way. Such a hit names a file
// relative to wherever the daemon happens to run, never what the command asked
// for. Each absolute PATH entry is therefore joined with the name and checked
// on its own, which keeps the PATHEXT handling of LookPath and never yields a
// relative result.
func lookPathInPATH(name string) (string, error) {
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		if !filepath.IsAbs(dir) {
			continue
		}

		path, err := exec.LookPath(filepath.Join(dir, name))
		if err == nil {
			return path, nil
		}
	}

	return "", errors.Wrap(&exec.Error{Name: name, Err: exec.ErrNotFound}, "executable file not found")
}

// runsAsRoot reports whether a command run with options runs as root: the
// daemon is root, and the command runs either as the daemon itself or as a
// user with uid 0.
//
// A daemon that runs as root takes the uid and the gid only in decimal digits
// that fit in 32 bits, so that the user the uid names here is the user the
// command is started as. It fails with ErrInvalidCredentials otherwise.
func runsAsRoot(options contracts.ExecutorOptions) (bool, error) {
	if geteuid() != 0 {
		return false, nil
	}

	if options.UID == "" {
		return true, nil
	}

	uid, err := parseID(options.UID)
	if err != nil {
		return false, errors.WithMessagef(err, "uid %q", options.UID)
	}

	if _, err := parseID(options.GID); err != nil {
		return false, errors.WithMessagef(err, "gid %q", options.GID)
	}

	return uid == 0, nil
}

// parseID reads id as the lookups of a user read a uid they are given: the cgo
// and macOS ones with strconv.Atoi and a cast to the 32-bit uid_t, the one of a
// build without cgo by finding the passwd entry that writes the id the same
// way, whose uid setCMDSysProcCredential then parses as this does. On decimal
// digits that fit in 32 bits, the only ids ParseUint takes, none of them reads
// another id than this.
func parseID(id string) (uint32, error) {
	v, err := strconv.ParseUint(id, 10, 32)
	if err != nil {
		return 0, ErrInvalidCredentials
	}

	return uint32(v), nil
}
