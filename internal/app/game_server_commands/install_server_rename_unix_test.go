//go:build linux || darwin

package gameservercommands

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gameap/daemon/internal/app/fsutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The tests of this file are about a tenant who can write to the directory the
// game server directories lie in, as on a node gameapctl has set up: it can
// rename what lies there as well as put a symlink in place of the directory of
// its game server, and the names the daemon knows the other directories by
// find them no longer.

// A directory reached through a symlink in place of the server directory has
// to belong to root or to the user the game server runs as: the directory of
// another game server, renamed aside so that its name leads nowhere, is the
// directory of another user still, which the installation would hand over.
func TestInstallatorAsRoot_TheDirOfAnotherGameServerRenamedAsideIsRefused(t *testing.T) {
	t.Parallel()

	for _, link := range []string{"another-server.old", "another-server.old/cfg"} {
		for kind, newInstallator := range installatorKinds {
			t.Run(link+"/"+kind, func(t *testing.T) {
				t.Parallel()

				stand := givenInstallStand(t)
				uid, _ := requireRootAndTenant(t, stand)
				other := uid + 1

				another := filepath.Join(stand.cfg.WorkPath, "another-server")
				require.NoError(t, os.MkdirAll(filepath.Join(another, "cfg"), 0o700))
				require.NoError(t, os.WriteFile(filepath.Join(another, "cfg", "server.cfg"), []byte("rcon_password b"), 0o600))
				require.NoError(t, filepath.WalkDir(another, func(name string, _ fs.DirEntry, err error) error {
					if err != nil {
						return err
					}

					return os.Lchown(name, other, other)
				}))

				in := newInstallator(stand.cfg, stand.executor, stand.output)
				in.confineOpts = []fsutil.ConfineOption{
					fsutil.WithServerDirs(knownServerDirs{"test-server", "another-server"}),
				}

				require.NoError(t, os.Rename(another, another+".old"))
				require.NoError(t, os.Remove(stand.serverDir))
				require.NoError(t, os.Symlink(link, stand.serverDir))

				err := in.Install(
					context.Background(), stand.server, []*installationRule{localArchiveRule(localRepositoryFixture(t, "game.tar.gz"))},
				)

				require.ErrorIs(t, err, fsutil.ErrNotOwnDir)
				assert.Contains(t, err.Error(), `failed to open server directory "test-server": `)
				assert.Contains(t, err.Error(), fmt.Sprintf(
					"a symlink stands in its place and leads to a directory of uid %d, "+
						"neither root nor the user the game server runs as, uid %d", other, uid,
				))
				assertInstalledSymlink(t, stand.serverDir, link)
				assert.NoFileExists(t, filepath.Join(stand.cfg.WorkPath, link, "game_file_from_tar_gz"))
				stand.assertOutsideUntouched(t)

				require.NoError(t, filepath.WalkDir(another+".old", func(name string, _ fs.DirEntry, err error) error {
					if err != nil {
						return err
					}

					got := ownershipOf(t, name)
					assert.Equal(t, other, got.uid, name)
					assert.Equal(t, other, got.gid, name)

					return nil
				}))
			})
		}
	}
}

// An operator who keeps the directory of a game server elsewhere in the work
// directory may give it to the user the game server runs as: a directory of
// that user's reached through a symlink is installed into, and handed over.
func TestInstallatorAsRoot_ServerDirLinkedToADirectoryOfTheGameServerUser(t *testing.T) {
	t.Parallel()

	for kind := range installatorKinds {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()

			stand := givenInstallStand(t)
			uid, gid := requireRootAndTenant(t, stand)

			moved := filepath.Join(stand.cfg.WorkPath, "storage", "moved")
			require.NoError(t, os.MkdirAll(moved, 0o755))
			require.NoError(t, os.Chown(moved, uid, gid))
			require.NoError(t, os.Remove(stand.serverDir))
			require.NoError(t, os.Symlink("storage/moved", stand.serverDir))

			require.NoError(t, stand.install(kind, localArchiveRule(localRepositoryFixture(t, "game.tar.gz"))))

			stand.assertOutsideUntouched(t)
			assertInstalledSymlink(t, stand.serverDir, "storage/moved")
			assertInstalledFile(t, filepath.Join(moved, "game_file_from_tar_gz"), "game_file_from_tar_gz\n", 0o644)
			assert.Equal(t, uid, ownershipOf(t, filepath.Join(moved, "game_file_from_tar_gz")).uid)
		})
	}
}

// The steamcmd and the tools directory are known by what their paths led to
// when the daemon named them, as it does when it starts: renamed aside, they
// are refused as the directory of a game server all the same.
func TestInstallator_AReservedDirRenamedAsideIsRefused(t *testing.T) {
	t.Parallel()

	tests := []struct {
		// renamed is the reserved directory renamed aside, and link the target
		// of the link in place of the server directory, relative to the work
		// directory.
		renamed   string
		link      string
		wantError string
	}{
		{renamed: "steamcmd", link: "steamcmd.old", wantError: "it is %s/steamcmd or holds it, a directory of the node"},
		{renamed: "tools", link: "tools.old", wantError: "it is %s/tools or holds it, a directory of the node"},
		{
			renamed: "steamcmd", link: "steamcmd.old/linux32",
			wantError: "a symlink stands in its place and leads into %s/steamcmd, a directory of the node",
		},
	}

	for _, tt := range tests {
		for kind, newInstallator := range installatorKinds {
			t.Run(tt.link+"/"+kind, func(t *testing.T) {
				t.Parallel()

				stand := givenInstallStand(t)
				stand.cfg.SteamCMDPath = filepath.Join(stand.cfg.WorkPath, "steamcmd")
				stand.cfg.ToolsPath = filepath.Join(stand.cfg.WorkPath, "tools")

				for _, dir := range []string{"steamcmd/linux32", "tools/bin"} {
					require.NoError(t, os.MkdirAll(filepath.Join(stand.cfg.WorkPath, dir), 0o755))
				}

				in := newInstallator(stand.cfg, stand.executor, stand.output)
				in.confineOpts = []fsutil.ConfineOption{
					fsutil.WithServerDirs(knownServerDirs{"test-server"}),
					fsutil.WithReservedDirs(stand.cfg.SteamCMDPath, stand.cfg.ToolsPath),
				}

				renamed := filepath.Join(stand.cfg.WorkPath, tt.renamed)
				require.NoError(t, os.Rename(renamed, renamed+".old"))
				require.NoError(t, os.Remove(stand.serverDir))
				require.NoError(t, os.Symlink(tt.link, stand.serverDir))

				err := in.Install(
					context.Background(), stand.server, []*installationRule{localArchiveRule(localRepositoryFixture(t, "game.tar.gz"))},
				)

				require.ErrorIs(t, err, fsutil.ErrNotOwnDir)
				assert.Contains(t, err.Error(), strings.ReplaceAll(tt.wantError, "%s", stand.cfg.WorkPath))
				assertInstalledSymlink(t, stand.serverDir, tt.link)
				assert.NoFileExists(t, filepath.Join(stand.cfg.WorkPath, tt.link, "game_file_from_tar_gz"))
				stand.assertOutsideUntouched(t)
			})
		}
	}
}

// A symlink in place of the server directory that leads back to the directory
// holding it leads to the directories of the other game servers, whatever
// names they have by then.
func TestInstallator_ServerDirLinkedBackToTheDirectoryHoldingIt(t *testing.T) {
	t.Parallel()

	for kind, newInstallator := range installatorKinds {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()

			stand := givenInstallStand(t)
			servers := filepath.Join(stand.cfg.WorkPath, "servers")
			require.NoError(t, os.MkdirAll(filepath.Join(servers, "neighbour.old"), 0o755))

			stand.server = givenServerInDir(t, "servers/test-server")
			stand.serverDir = filepath.Join(servers, "test-server")
			require.NoError(t, os.Symlink(".", stand.serverDir))

			in := newInstallator(stand.cfg, stand.executor, stand.output)
			in.confineOpts = []fsutil.ConfineOption{
				fsutil.WithServerDirs(knownServerDirs{"servers/test-server", "servers/neighbour"}),
			}

			err := in.Install(
				context.Background(), stand.server, []*installationRule{localArchiveRule(localRepositoryFixture(t, "game.tar.gz"))},
			)

			require.ErrorIs(t, err, fsutil.ErrNotOwnDir)
			assert.Contains(t, err.Error(), "a symlink stands in its place and leads back to the directory holding it, or above")
			assertInstalledSymlink(t, stand.serverDir, ".")
			assert.NoFileExists(t, filepath.Join(servers, "game_file_from_tar_gz"))
			stand.assertOutsideUntouched(t)
		})
	}
}
