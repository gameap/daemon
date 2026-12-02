//go:build linux || darwin

package fsutil

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A symlink that leads into a held game server directory is refused as the
// path of a change, wherever it stands above the directory, whether the daemon
// knows the game servers or not. One inside another game server the daemon
// knows leads nowhere out of it. Where it does not know that game server, the
// link is reached through the work directory, and followed from there.
func TestHoldServerDir_SymlinkIntoTheDirectory(t *testing.T) {
	t.Parallel()

	workDir := confineTree(t)
	require.NoError(t, os.Symlink("servers/a/sub", filepath.Join(workDir, "shortcut")))
	require.NoError(t, os.Symlink("../servers/a", filepath.Join(workDir, "steamcmd", "server")))
	require.NoError(t, os.Symlink("../a/own.txt", filepath.Join(workDir, "servers", "b", "escape")))

	release, err := HoldServerDir(context.Background(), workDir, "servers/a", nil)
	require.NoError(t, err)
	t.Cleanup(release)

	confiners := map[string]struct {
		opts       []ConfineOption
		escapeHeld bool
	}{
		"known_server_dirs":    {opts: []ConfineOption{WithServerDirs(serverDirs{"servers/a", "servers/b"})}},
		"no_known_server_dirs": {escapeHeld: true},
	}

	for name, tt := range confiners {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			confiner := NewConfiner(workDir, tt.opts...)

			for _, p := range []string{"shortcut", "shortcut/inner.txt", "steamcmd/server/own.txt"} {
				_, err := confiner.ResolveChange(p, TargetEntry)
				require.ErrorIs(t, err, ErrServerDirHeld, p)
				assert.Contains(t, err.Error(), heldPhrase, p)

				_, err = confiner.ResolveChange(p, TargetTree)
				require.ErrorIs(t, err, ErrServerDirHeld, p)
				assert.Contains(t, err.Error(), heldPhrase, p)
			}

			placed, err := confiner.ResolveChange("servers/b/escape", TargetEntry)
			if tt.escapeHeld {
				require.ErrorIs(t, err, ErrServerDirHeld)
				assert.Contains(t, err.Error(), heldPhrase)

				return
			}

			require.NoError(t, err)
			assert.Equal(t, "servers/b", placed.Scope)
			require.NoError(t, placed.Close())
		})
	}
}

// What a change reaches through a held directory it leaves alone is not held:
// a link that leads out of it is no way into it.
func TestHoldServerDir_LinkOutOfTheDirectory(t *testing.T) {
	t.Parallel()

	workDir := confineTree(t)
	require.NoError(t, os.Symlink("../../steamcmd", filepath.Join(workDir, "servers", "a", "tools")))

	release, err := HoldServerDir(context.Background(), workDir, "servers/a", nil)
	require.NoError(t, err)
	t.Cleanup(release)

	placed, err := NewConfiner(workDir).ResolveChange("steamcmd/steamcmd.sh", TargetEntry)
	require.NoError(t, err)
	assert.Equal(t, ".", placed.Scope)
	require.NoError(t, placed.Close())
}
