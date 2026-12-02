//go:build linux

package components_test

import (
	"context"
	"os"
	"os/user"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/gameap/daemon/internal/app/components"
	"github.com/gameap/daemon/internal/app/contracts"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A command run as another user opens its output by path as one run as the
// daemon does: through /dev/stderr, /dev/stdout and /proc/self/fd. Linux checks
// such an open against the owner and mode of the pipe, which the daemon makes:
// root and 0600, unless the pipe is given to the user. Scripts write their
// errors with `>> /dev/stderr`, and failed with "Permission denied" instead.
func TestExecWithWriterArgsAsRoot_CommandOfAnotherUserOpensItsOutputByPath(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("running a command as another user requires root")
	}

	for _, name := range []string{"nobody", "gameap"} {
		t.Run(name, func(t *testing.T) {
			account, err := user.Lookup(name)
			if err != nil {
				t.Skipf("the user %s is not there: %v", name, err)
			}

			out := components.NewSafeBuffer()

			code, err := components.ExecWithWriterArgs(
				context.Background(),
				[]string{"/bin/sh", "-c", "set -e\n" +
					"id -u\n" +
					"echo x through /dev/stderr >> /dev/stderr\n" +
					"echo y through /dev/stdout > /dev/stdout\n" +
					"exec 3>/proc/self/fd/1\n" +
					"echo z through /proc/self/fd/1 >&3\n"},
				out,
				contracts.ExecutorOptions{WorkDir: "/", UID: account.Uid, GID: account.Gid},
			)

			require.NoError(t, err)
			assert.Equal(t, 0, code, out.String())
			assert.Equal(
				t,
				account.Uid+"\nx through /dev/stderr\ny through /dev/stdout\nz through /proc/self/fd/1\n",
				out.String(),
			)
		})
	}
}

// Only a pipe the daemon makes for the output is given to the user a command
// runs as. A file given as the output goes to the command as it is, and keeps
// its owner.
func TestExecWithWriterArgsAsRoot_FileOutputKeepsItsOwner(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("running a command as another user requires root")
	}

	account, err := user.Lookup("nobody")
	if err != nil {
		t.Skipf("the user nobody is not there: %v", err)
	}

	path := filepath.Join(t.TempDir(), "output")
	file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0o600)
	require.NoError(t, err)
	defer file.Close()

	code, err := components.ExecWithWriterArgs(
		context.Background(),
		[]string{"/bin/sh", "-c", "id -u"},
		file,
		contracts.ExecutorOptions{WorkDir: "/", UID: account.Uid, GID: account.Gid},
	)

	require.NoError(t, err)
	assert.Equal(t, 0, code)

	info, err := os.Stat(path)
	require.NoError(t, err)
	stat, ok := info.Sys().(*syscall.Stat_t)
	require.True(t, ok)
	assert.Equal(t, uint32(0), stat.Uid, "the file is still root's")
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())

	content, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, account.Uid+"\n", string(content))
}
