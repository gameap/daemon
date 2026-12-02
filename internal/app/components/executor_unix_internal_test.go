//go:build linux || darwin

package components

import (
	"os/exec"
	"os/user"
	"testing"

	"github.com/gameap/daemon/internal/app/contracts"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A command run as a user starts a session of its own, which has no
// controlling terminal. What that keeps such a command from doing is tested as
// root on Linux, by
// TestExecWithWriterArgsAsRoot_CommandOfAnotherUserHasNoControllingTerminal;
// this holds the setting where no test runs as root, macOS among them.
func TestSetCMDSysProcCredential_CommandStartsASessionOfItsOwn(t *testing.T) {
	current, err := user.Current()
	require.NoError(t, err)

	cmd, err := setCMDSysProcCredential(
		&exec.Cmd{},
		contracts.ExecutorOptions{UID: current.Uid, GID: current.Gid},
	)
	require.NoError(t, err)

	require.NotNil(t, cmd.SysProcAttr)
	require.NotNil(t, cmd.SysProcAttr.Credential)
	assert.True(t, cmd.SysProcAttr.Setsid)
}
