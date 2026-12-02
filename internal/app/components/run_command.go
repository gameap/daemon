package components

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"time"

	"github.com/pkg/errors"
)

// outputWaitDelay bounds how long the output of a command is still read once
// the command has exited, on its own or killed because its context ended.
//
// What the command starts inherits its output, and the output ends only when
// the last process holding it has exited: `./server &` or `sleep 1000 &` in a
// script would keep the command running for as long as that process runs. Its
// context could not end it either, since it kills the command alone.
var outputWaitDelay = 10 * time.Second

// outputLeftBehind is the line runCommand adds to the output of a command that
// has exited while a process it started still holds its output.
const outputLeftBehind = "\nThe command has exited, but a process it started still held its output %s later: " +
	"that output is no longer read\n"

// runCommand runs cmd as cmd.Run does. When cmd writes its standard output and
// standard error to one writer that is not a file, as every command run into a
// buffer does, the output goes through a pipe made here instead of in os/exec:
//
//   - the pipe is given to the user cmd runs as (see giveOutputPipe), so that
//     the command can open /dev/stdout and /dev/stderr by path, as a command
//     run as the daemon itself can;
//   - once cmd has exited, its output is read for outputWaitDelay at most.
//     Then the pipe is closed: a process cmd left behind gets EPIPE or SIGPIPE
//     when it writes again, and a line in the output says that its output is
//     no longer read. That alone is no error, where os/exec would return
//     ErrWaitDelay.
//
// The errors are those of cmd.Run: a failure to write to the writer is
// returned only for a command that has otherwise succeeded.
func runCommand(cmd *exec.Cmd) error {
	out := cmd.Stdout
	if _, isFile := out.(*os.File); out == nil || isFile || !interfaceEqual(out, cmd.Stderr) {
		return cmd.Run()
	}

	pr, pw, err := os.Pipe()
	if err != nil {
		return errors.Wrap(err, "failed to create a pipe for the output of the command")
	}

	giveOutputPipe(cmd, pw)

	cmd.Stdout = pw
	cmd.Stderr = pw

	err = cmd.Start()

	// From here on only the command, and what inherits the write end from it,
	// hold the write end: the output ends once they all have closed it.
	_ = pw.Close()

	if err != nil {
		_ = pr.Close()

		return err
	}

	copied := make(chan error, 1)

	go func() {
		_, copyErr := io.Copy(out, pr)
		// A copy that stopped on an error of the writer leaves nobody to read
		// the pipe: the command gets EPIPE instead of blocking once it is full.
		_ = pr.Close()
		copied <- copyErr
	}()

	err = cmd.Wait()

	timer := time.NewTimer(outputWaitDelay)
	defer timer.Stop()

	var copyErr error

	select {
	case copyErr = <-copied:
	case <-timer.C:
		// The command has exited: what still holds the write end is a process
		// it left behind.
		_ = pr.Close()

		// The copy may also have reached the end of the output just in time.
		copyErr = <-copied
		if errors.Is(copyErr, os.ErrClosed) {
			copyErr = nil

			_, _ = fmt.Fprintf(out, outputLeftBehind, outputWaitDelay)
		}
	}

	if err == nil {
		err = copyErr
	}

	return err
}

// interfaceEqual compares two writers as os/exec does to tell whether standard
// output and standard error go to the same one, without panicking on a type
// that cannot be compared.
func interfaceEqual(a, b any) bool {
	defer func() {
		_ = recover()
	}()

	return a == b
}
