//go:build !windows

package components_test

import (
	"context"
	"io"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/gameap/daemon/internal/app/components"
	"github.com/gameap/daemon/internal/app/contracts"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A command killed because its context ran out must not look like a command
// that exited on its own. os/exec reports the kill as exit code -1, and callers
// that pass the code straight through would read it as "the game server is not
// running" and restart a healthy server.
func TestExecWithWriterArgs_ContextDeadlineIsAnError(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	code, err := components.ExecWithWriterArgs(
		ctx,
		[]string{"sleep", "5"},
		io.Discard,
		contracts.ExecutorOptions{WorkDir: t.TempDir()},
	)

	require.Error(t, err)
	assert.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Equal(t, -1, code)
}

func TestExecWithWriterArgs_ExitCodeIsReportedWithoutError(t *testing.T) {
	code, err := components.ExecWithWriterArgs(
		context.Background(),
		[]string{"sh", "-c", "exit 3"},
		io.Discard,
		contracts.ExecutorOptions{WorkDir: t.TempDir()},
	)

	require.NoError(t, err)
	assert.Equal(t, 3, code)
}

// A command that exits on its own before its context ends was not cut short,
// even if the context ends while a process it left behind still holds its
// output, which is read for the output wait delay. Its exit code is reported,
// whether it failed or succeeded: an installation reports how its after
// install script exited, and not that the script was interrupted.
func TestExecWithWriterArgs_DeadlinePassingWhileTheOutputIsReadKeepsTheExitCode(t *testing.T) {
	const (
		delay   = 2 * time.Second
		timeout = 500 * time.Millisecond
	)

	components.SetOutputWaitDelay(t, delay)

	for _, tt := range []struct {
		name string
		exit int
	}{
		{name: "failed", exit: 7},
		{name: "succeeded", exit: 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Cleanup(func() { killProcessesLeftIn(t, dir) })

			ctx, cancel := context.WithTimeout(context.Background(), timeout)
			defer cancel()

			out := components.NewSafeBuffer()

			code, err := components.ExecWithWriterArgs(
				ctx,
				[]string{"/bin/sh", "-c", "sleep 30 & echo $! > background.pid\n" +
					"echo the files are missing >&2\n" +
					"exit " + strconv.Itoa(tt.exit) + "\n"},
				out,
				contracts.ExecutorOptions{WorkDir: dir},
			)

			require.ErrorIs(t, ctx.Err(), context.DeadlineExceeded, "the deadline passed while the output was read")
			require.NoError(t, err)
			assert.Equal(t, tt.exit, code)
			assert.Contains(t, out.String(), "the files are missing\n")
			assert.Contains(t, out.String(), components.OutputLeftBehind())
		})
	}
}

// A context that has ended before the command starts keeps it from starting,
// which is reported as an interruption, as a context that ends while the
// command runs is.
func TestExecWithWriterArgs_ContextThatEndedBeforeTheStartIsAnError(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	dir := t.TempDir()

	code, err := components.ExecWithWriterArgs(
		ctx,
		[]string{"/bin/sh", "-c", "echo started > started"},
		io.Discard,
		contracts.ExecutorOptions{WorkDir: dir},
	)

	require.ErrorIs(t, err, context.Canceled)
	assert.Contains(t, err.Error(), "command interrupted")
	assert.Equal(t, -1, code)
	assert.NoFileExists(t, filepath.Join(dir, "started"))
}
