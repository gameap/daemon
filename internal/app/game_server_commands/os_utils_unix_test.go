//go:build linux || darwin

package gameservercommands

import (
	"os"
	"os/exec"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Whether the daemon runs as root is told by the effective uid and not by the
// name of its user, which uid 0 need not go by.
func TestIsRootUser_FollowsTheEffectiveUID(t *testing.T) {
	t.Parallel()

	assert.Equal(t, os.Geteuid() == 0, isRootUser())
	assert.Equal(t, os.Geteuid() == 0, newInstallator(nil, nil, nil).isRoot(), "the installation asks the same")
}

// uidsApartEnv has the test binary check isRootUser in a process of its own:
// the check changes the uids of the whole process.
const uidsApartEnv = "GAMEAP_TEST_IS_ROOT_USER_UIDS_APART"

// The name of the user of a process goes by its real uid, and what the process
// may do by its effective one. A check by name took a daemon that runs as root
// under the name of another user for one that is not root, and ran what belongs
// to a game server as root.
func TestIsRootUserAsRoot_RealAndEffectiveUIDsApart(t *testing.T) {
	if os.Getenv(uidsApartEnv) != "" {
		checkIsRootUserWithUIDsApart(t)

		return
	}

	if os.Geteuid() != 0 {
		t.Skip("setting the uids of a process apart requires root")
	}

	t.Parallel()

	cmd := exec.Command(os.Args[0], "-test.run=^"+t.Name()+"$", "-test.v")
	cmd.Env = append(os.Environ(), uidsApartEnv+"=1")

	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", out)
	assert.Contains(t, string(out), "--- PASS: "+t.Name(), "the check has to run")
}

func checkIsRootUserWithUIDsApart(t *testing.T) {
	t.Helper()

	const nobody = 65534

	require.NoError(t, syscall.Setreuid(nobody, 0))
	assert.True(t, isRootUser(), "real uid %d, effective uid %d", os.Getuid(), os.Geteuid())

	require.NoError(t, syscall.Setreuid(0, nobody))
	assert.False(t, isRootUser(), "real uid %d, effective uid %d", os.Getuid(), os.Geteuid())
}
