//go:build linux || darwin

package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWarnAboutUnsafeLayoutAsRoot(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("only root can give a directory to another user")
	}

	base := givenRootOwnedBase(t)

	t.Run("layout of gameapctl", func(t *testing.T) {
		workPath := givenDir(t, base, "gameapctl", "srv", "gameap")
		servers := givenDir(t, workPath, "servers")
		steamcmd := givenDir(t, workPath, "steamcmd")
		for _, dir := range []string{workPath, servers, steamcmd} {
			require.NoError(t, os.Chown(dir, nobodyUID, nobodyUID))
		}
		hook := givenLog(t)

		WarnAboutUnsafeLayout(&Config{WorkPath: workPath, ToolsPath: workPath, SteamCMDPath: steamcmd})

		reason := ": " + workPath + " is owned by uid 65534"
		assert.Equal(t, []string{
			workPath + " (work_path, tools_path) can be changed by a user other than root" + reason,
			servers + " (the servers directory in work_path) can be changed by a user other than root" + reason,
			steamcmd + " (steamcmd_path) can be replaced by a user other than root" + reason,
			rootLayoutHint(true),
		}, warnings(hook))
	})

	t.Run("layout of root", func(t *testing.T) {
		workPath := givenDir(t, base, "root", "srv", "gameap")
		server := givenDir(t, workPath, "servers", "cs")
		require.NoError(t, os.Chown(server, nobodyUID, nobodyUID))
		tools := givenDir(t, base, "root", "var", "lib", "gameap-daemon", "tools")
		// What the daemon makes of the steamcmd directory it shares with the
		// group of the game servers.
		steamcmd := givenDir(t, base, "root", "srv", "steamcmd")
		require.NoError(t, os.Chown(steamcmd, 0, nobodyUID))
		require.NoError(t, os.Chmod(steamcmd, 0o775|os.ModeSetgid))
		hook := givenLog(t)

		WarnAboutUnsafeLayout(&Config{WorkPath: workPath, ToolsPath: tools, SteamCMDPath: steamcmd})

		assert.Empty(t, warnings(hook))
	})

	t.Run("work path writable by the group of the game servers", func(t *testing.T) {
		workPath := givenDir(t, base, "group", "srv", "gameap")
		require.NoError(t, os.Chown(workPath, 0, nobodyUID))
		require.NoError(t, os.Chmod(workPath, 0o775))
		hook := givenLog(t)

		WarnAboutUnsafeLayout(&Config{WorkPath: workPath, ToolsPath: filepath.Join(base, "group", "tools")})

		assert.Equal(t, []string{
			workPath + " (work_path) can be changed by a user other than root: " +
				workPath + " is writable by group 65534",
			rootLayoutHint(true),
		}, warnings(hook))
	})
}
