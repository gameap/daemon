//go:build !windows

package components_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/gameap/daemon/internal/app/components"
	"github.com/gameap/daemon/internal/app/contracts"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// outputWaitMargin is how much longer than the output wait delay a command may
// take in a test, on a slow or busy machine. The processes the tests leave
// behind hold the output for 30 seconds.
const outputWaitMargin = 5 * time.Second

// A command run into a buffer gets a pipe for its output. Whatever it writes to
// the descriptors it was given, and through /dev/stdout and /dev/stderr, which
// shell scripts open by path, reaches the buffer in the order it was written.
func TestExecWithWriterArgs_OutputReachesTheWriterHoweverItIsWritten(t *testing.T) {
	out := components.NewSafeBuffer()

	code, err := components.ExecWithWriterArgs(
		context.Background(),
		[]string{"/bin/sh", "-c", "set -e\n" +
			"echo to standard output\n" +
			"echo to standard error >&2\n" +
			"echo through /dev/stdout > /dev/stdout\n" +
			"echo through /dev/stderr >> /dev/stderr\n"},
		out,
		contracts.ExecutorOptions{WorkDir: t.TempDir()},
	)

	require.NoError(t, err)
	assert.Equal(t, 0, code, out.String())
	assert.Equal(
		t,
		"to standard output\nto standard error\nthrough /dev/stdout\nthrough /dev/stderr\n",
		out.String(),
	)
}

// What a command starts in the background inherits its output, and kept the
// command from returning until it exited. The output is now read for the output
// wait delay once the command has exited, and no longer after that: the command
// returns its exit code, and the output says why the rest of it is missing.
func TestExecWithWriterArgs_ProcessLeftBehindDoesNotHoldTheCommand(t *testing.T) {
	const delay = 2 * time.Second

	components.SetOutputWaitDelay(t, delay)

	dir := t.TempDir()
	t.Cleanup(func() { killProcessesLeftIn(t, dir) })

	out := components.NewSafeBuffer()
	started := time.Now()

	code, err := components.ExecWithWriterArgs(
		context.Background(),
		[]string{"/bin/sh", "-c", "( sleep 0.2; echo from the background; exec sleep 30 ) &\n" +
			"echo $! > background.pid\n" +
			"echo from the command\n" +
			"exit 3\n"},
		out,
		contracts.ExecutorOptions{WorkDir: dir},
	)

	elapsed := time.Since(started)

	require.NoError(t, err)
	assert.Equal(t, 3, code)
	assert.GreaterOrEqual(t, elapsed, delay, "the output is read for the delay after the command has exited")
	assert.Less(t, elapsed, delay+outputWaitMargin, "the process left behind does not hold the command")
	assert.Contains(t, out.String(), "from the command\n")
	assert.Contains(t, out.String(), "from the background\n", "what arrives within the delay is read")
	assert.Contains(t, out.String(), components.OutputLeftBehind())
}

// A context that ends kills the command, but not the processes the command has
// started, which still hold its output. The command returns the error of the
// context once the output has been read for the output wait delay.
func TestExecWithWriterArgs_ContextEndsWhileProcessesHoldTheOutput(t *testing.T) {
	const (
		delay   = 500 * time.Millisecond
		timeout = 300 * time.Millisecond
	)

	components.SetOutputWaitDelay(t, delay)

	dir := t.TempDir()
	t.Cleanup(func() { killProcessesLeftIn(t, dir) })

	out := components.NewSafeBuffer()
	started := time.Now()

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	code, err := components.ExecWithWriterArgs(
		ctx,
		[]string{"/bin/sh", "-c", "sleep 30 & echo $! > first.pid\n" +
			"sleep 30 & echo $! > second.pid\n" +
			"wait\n"},
		out,
		contracts.ExecutorOptions{WorkDir: dir},
	)

	elapsed := time.Since(started)

	require.Error(t, err)
	assert.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Equal(t, -1, code)
	assert.GreaterOrEqual(t, elapsed, timeout+delay)
	assert.Less(t, elapsed, timeout+delay+outputWaitMargin, "the processes left behind do not hold the command")
	assert.Contains(t, out.String(), components.OutputLeftBehind())
}

// Output larger than a pipe holds is read while the command runs, and arrives
// whole and in order.
func TestExecWithWriterArgs_OutputLargerThanThePipeBufferArrivesWhole(t *testing.T) {
	out := components.NewSafeBuffer()

	code, err := components.ExecWithWriterArgs(
		context.Background(),
		[]string{"/bin/sh", "-c", "seq 1 100000; seq 100001 200000 >&2"},
		out,
		contracts.ExecutorOptions{WorkDir: t.TempDir()},
	)

	var want strings.Builder
	for i := 1; i <= 200000; i++ {
		want.WriteString(strconv.Itoa(i))
		want.WriteByte('\n')
	}

	got := out.String()

	require.NoError(t, err)
	assert.Equal(t, 0, code)
	require.Equal(t, want.Len(), len(got), "the whole output arrives")
	assert.True(t, want.String() == got, "the output arrives in order")
}

var errWriterFailed = errors.New("the writer failed")

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) {
	return 0, errWriterFailed
}

// A writer that fails ends the copy of the output, as in os/exec: its error is
// returned for a command that has otherwise succeeded, and a command that goes
// on writing gets EPIPE or SIGPIPE instead of blocking on a full pipe.
func TestExecWithWriterArgs_WriterThatFails(t *testing.T) {
	t.Run("command_that_succeeds", func(t *testing.T) {
		code, err := components.ExecWithWriterArgs(
			context.Background(),
			[]string{"/bin/sh", "-c", "echo output"},
			failingWriter{},
			contracts.ExecutorOptions{WorkDir: t.TempDir()},
		)

		require.ErrorIs(t, err, errWriterFailed)
		assert.Equal(t, 0, code)
	})

	t.Run("command_that_fails", func(t *testing.T) {
		code, err := components.ExecWithWriterArgs(
			context.Background(),
			[]string{"/bin/sh", "-c", "echo output; exit 3"},
			failingWriter{},
			contracts.ExecutorOptions{WorkDir: t.TempDir()},
		)

		require.NoError(t, err)
		assert.Equal(t, 3, code)
	})

	t.Run("command_that_writes_on", func(t *testing.T) {
		started := time.Now()

		code, err := components.ExecWithWriterArgs(
			context.Background(),
			[]string{"/bin/sh", "-c", "seq 1 2000000"},
			failingWriter{},
			contracts.ExecutorOptions{WorkDir: t.TempDir()},
		)

		require.NoError(t, err, "the command fails on the closed pipe")
		assert.NotEqual(t, 0, code)
		assert.Less(t, time.Since(started), outputWaitMargin)
	})
}

// A file given as the output goes to the command as it is, as it always did:
// the command writes to the file itself, and nothing waits for the output of a
// process the command leaves behind.
func TestExecWithWriterArgs_FileOutputIsHandedToTheCommand(t *testing.T) {
	components.SetOutputWaitDelay(t, time.Minute)

	dir := t.TempDir()
	t.Cleanup(func() { killProcessesLeftIn(t, dir) })

	file, err := os.Create(filepath.Join(dir, "output"))
	require.NoError(t, err)
	defer file.Close()

	started := time.Now()

	code, err := components.ExecWithWriterArgs(
		context.Background(),
		[]string{"/bin/sh", "-c", "sleep 30 & echo $! > background.pid\n" +
			"if [ -f /dev/stdout ]; then echo a regular file; fi\n"},
		file,
		contracts.ExecutorOptions{WorkDir: dir},
	)

	elapsed := time.Since(started)

	require.NoError(t, err)
	assert.Equal(t, 0, code)
	assert.Less(t, elapsed, outputWaitMargin, "nothing waits for the output of the process left behind")

	content, err := os.ReadFile(file.Name())
	require.NoError(t, err)
	assert.Equal(t, "a regular file\n", string(content), "the standard output of the command is the file")
}

// killProcessesLeftIn kills the processes whose ids the commands of a test
// wrote into the .pid files in dir.
func killProcessesLeftIn(t *testing.T, dir string) {
	t.Helper()

	files, err := filepath.Glob(filepath.Join(dir, "*.pid"))
	if err != nil {
		t.Errorf("failed to find the processes left behind: %v", err)

		return
	}

	for _, file := range files {
		content, err := os.ReadFile(file)
		if err != nil {
			t.Errorf("failed to read the id of a process left behind: %v", err)

			continue
		}

		pid, err := strconv.Atoi(strings.TrimSpace(string(content)))
		if err != nil {
			t.Errorf("invalid id of a process left behind in %s: %v", file, err)

			continue
		}

		_ = syscall.Kill(pid, syscall.SIGKILL)
	}
}
