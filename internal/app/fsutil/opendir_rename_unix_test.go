//go:build linux || darwin

package fsutil

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The tests of this file are about a tenant who can write to the directory the
// game servers lie in, as on a node gameapctl has set up: it can rename what
// lies there as well as put a symlink in place of the directory of its game
// server, and the names the daemon knows the other directories by find them no
// longer.

// ownDirOpeners are the two ways the directory of a game server is opened: for
// its installation, and as it stands, for its removal.
var ownDirOpeners = map[string]func(workDir string, opts ...ConfineOption) (*os.Root, error){
	"open_dir": func(workDir string, opts ...ConfineOption) (*os.Root, error) {
		return OpenDir(workDir, "servers/a", 0o755, opts...)
	},
	"open_own_dir": func(workDir string, opts ...ConfineOption) (*os.Root, error) {
		return OpenOwnDir(workDir, "servers/a", opts...)
	},
}

// givenThirdUser gives the trees to a user who is neither root nor the one the
// game server of the test runs as, and returns that user and the tenant of the
// game server. A run as root gives them away; any other run has its own user
// for the third one, and another for the tenant.
func givenThirdUser(t *testing.T, trees ...string) (uint32, Tenant) {
	t.Helper()

	if os.Geteuid() != 0 {
		uid := uint32(os.Geteuid())

		return uid, Tenant{uid: uid + 1, gid: uid + 1, known: true}
	}

	for _, tree := range trees {
		require.NoError(t, filepath.WalkDir(tree, func(name string, _ fs.DirEntry, err error) error {
			if err != nil {
				return err
			}

			return os.Lchown(name, 1001, 1001)
		}))
	}

	return 1001, Tenant{uid: 1002, gid: 1002, known: true}
}

// The directory of another game server renamed aside is known to the daemon by
// no name, and a link in place of the directory of a game server is led there.
// What tells it apart is whose it is: a directory reached through a symlink
// has to belong to root or to the user the game server runs as.
func TestOpenDir_TheDirOfAnotherGameServerRenamedAsideIsRefused(t *testing.T) {
	t.Parallel()

	for _, link := range []string{"b.old", "b.old/cfg"} {
		for openName, open := range ownDirOpeners {
			t.Run(link+"/"+openName, func(t *testing.T) {
				t.Parallel()

				workDir := confineTree(t)
				b := filepath.Join(workDir, "servers", "b")
				require.NoError(t, os.Mkdir(filepath.Join(b, "cfg"), 0o755))

				third, tenant := givenThirdUser(t, b)

				require.NoError(t, os.Rename(b, b+".old"))

				serverDir := filepath.Join(workDir, "servers", "a")
				require.NoError(t, os.RemoveAll(serverDir))
				require.NoError(t, os.Symlink(link, serverDir))

				root, err := open(
					workDir,
					WithServerDirs(serverDirs{"servers/a", "servers/b"}),
					WithServerUser("gs-a"), withUsers(map[string]Tenant{"gs-a": tenant}),
				)

				require.ErrorIs(t, err, ErrNotOwnDir)
				assert.Contains(t, err.Error(), fmt.Sprintf(
					"a symlink stands in its place and leads to a directory of uid %d, "+
						"neither root nor the user the game server runs as, uid %d", third, tenant.uid,
				))
				assert.Nil(t, root)
				assertSymlink(t, serverDir, link)
			})
		}
	}
}

// A directory reached through a symlink is held against its owner along with
// every directory above it, as far as the work directory: one of the user of
// the game server's in a directory of another user is that user's to rename.
func TestOpenDir_ADirectoryInOneOfAnotherUserReachedThroughALinkIsRefused(t *testing.T) {
	t.Parallel()

	if os.Geteuid() != 0 {
		t.Skip("giving the directories to other users requires root")
	}

	for openName, open := range ownDirOpeners {
		t.Run(openName, func(t *testing.T) {
			t.Parallel()

			workDir := confineTree(t)
			outer := filepath.Join(workDir, "outer")
			inner := filepath.Join(outer, "inner")
			require.NoError(t, os.MkdirAll(inner, 0o755))
			require.NoError(t, os.Chown(outer, 1001, 1001))
			require.NoError(t, os.Chown(inner, 1002, 1002))

			serverDir := filepath.Join(workDir, "servers", "a")
			require.NoError(t, os.RemoveAll(serverDir))
			require.NoError(t, os.Symlink("../outer/inner", serverDir))

			root, err := open(
				workDir, WithServerUser("gs-a"), withUsers(map[string]Tenant{"gs-a": {uid: 1002, gid: 1002, known: true}}),
			)

			require.ErrorIs(t, err, ErrNotOwnDir)
			assert.Contains(t, err.Error(), "a symlink stands in its place and leads into a directory of uid 1001, "+
				"neither root nor the user the game server runs as, uid 1002")
			assert.Nil(t, root)
		})
	}
}

// An operator who keeps a game server elsewhere in the work directory makes
// its directory as root, or gives it to the user of the game server: either is
// followed.
func TestOpenDir_ADirectoryOfRootOrOfTheGameServerUserReachedThroughALinkIsOpened(t *testing.T) {
	t.Parallel()

	owners := map[string]int{"user_of_the_test": os.Geteuid()}
	if os.Geteuid() == 0 {
		owners["game_server_user"] = 1002
	}

	for ownerName, owner := range owners {
		for openName, open := range ownDirOpeners {
			t.Run(ownerName+"/"+openName, func(t *testing.T) {
				t.Parallel()

				workDir := confineTree(t)
				storage := filepath.Join(workDir, "storage", "a")
				require.NoError(t, os.MkdirAll(storage, 0o755))
				require.NoError(t, os.WriteFile(filepath.Join(storage, "server.cfg"), []byte("hostname a"), 0o644))
				require.NoError(t, os.Lchown(storage, owner, -1))

				serverDir := filepath.Join(workDir, "servers", "a")
				require.NoError(t, os.RemoveAll(serverDir))
				require.NoError(t, os.Symlink("../storage/a", serverDir))

				tenant := Tenant{uid: uint32(os.Geteuid()), known: true}
				if os.Geteuid() == 0 {
					tenant = Tenant{uid: 1002, gid: 1002, known: true}
				}

				root, err := open(
					workDir,
					WithServerDirs(serverDirs{"servers/a", "servers/b"}),
					WithServerUser("gs-a"), withUsers(map[string]Tenant{"gs-a": tenant}),
				)
				require.NoError(t, err)
				t.Cleanup(func() { _ = root.Close() })

				content, err := root.ReadFile("server.cfg")
				require.NoError(t, err)
				assert.Equal(t, "hostname a", string(content))
			})
		}
	}
}

// The steamcmd and the tools directory are known by what their paths led to
// when they were named, as the daemon names them when it starts. Renamed
// aside, on their own or along with a directory holding them, they are refused
// all the same.
func TestOpenDir_AReservedDirRenamedAsideIsRefused(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		// reserved is the reserved directory, from renamed away to renamedTo,
		// all relative to the work directory.
		reserved, renamed, renamedTo string
		link                         string
		// wantError is the refusal, with {work} for the work directory.
		wantError string
	}{
		{
			name:     "link_to_it",
			reserved: "steamcmd", renamed: "steamcmd", renamedTo: "steamcmd.old",
			link:      "../steamcmd.old",
			wantError: "it is {work}/steamcmd or holds it, a directory of the node",
		},
		{
			name:     "link_into_it",
			reserved: "steamcmd", renamed: "steamcmd", renamedTo: "steamcmd.old",
			link:      "../steamcmd.old/linux32",
			wantError: "a symlink stands in its place and leads into {work}/steamcmd, a directory of the node",
		},
		{
			name:     "link_to_a_directory_holding_it",
			reserved: "node/steamcmd", renamed: "node", renamedTo: "node.old",
			link:      "../node.old",
			wantError: "it is {work}/node/steamcmd or holds it, a directory of the node",
		},
	}

	for _, tt := range tests {
		for openName, open := range ownDirOpeners {
			t.Run(tt.name+"/"+openName, func(t *testing.T) {
				t.Parallel()

				workDir := confineTree(t)
				linux32 := filepath.Join(workDir, filepath.FromSlash(tt.reserved), "linux32")
				require.NoError(t, os.MkdirAll(linux32, 0o755))

				reserved := WithReservedDirs(filepath.Join(workDir, filepath.FromSlash(tt.reserved)))

				require.NoError(t, os.Rename(filepath.Join(workDir, tt.renamed), filepath.Join(workDir, tt.renamedTo)))

				serverDir := filepath.Join(workDir, "servers", "a")
				require.NoError(t, os.RemoveAll(serverDir))
				require.NoError(t, os.Symlink(tt.link, serverDir))

				root, err := open(workDir, WithServerDirs(serverDirs{"servers/a", "servers/b"}), reserved)

				require.ErrorIs(t, err, ErrNotOwnDir)
				assert.Contains(t, err.Error(), strings.ReplaceAll(tt.wantError, "{work}", workDir))
				assert.Nil(t, root)
				assertSymlink(t, serverDir, tt.link)
			})
		}
	}
}

// A symlink in place of the directory of a game server that leads back to the
// directory holding it, or above, leads to the directories of the other game
// servers, whatever names they have by then.
func TestOpenDir_ALinkBackToTheDirectoryHoldingItIsRefused(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		dir  string
		link string
	}{
		{name: "to_the_directory_holding_it", dir: "servers/a", link: "."},
		{name: "above_the_directory_holding_it", dir: "servers/x/a", link: ".."},
	}

	opens := map[string]func(workDir, dir string, opts ...ConfineOption) (*os.Root, error){
		"open_dir": func(workDir, dir string, opts ...ConfineOption) (*os.Root, error) {
			return OpenDir(workDir, dir, 0o755, opts...)
		},
		"open_own_dir": OpenOwnDir,
	}

	for _, tt := range tests {
		for openName, open := range opens {
			t.Run(tt.name+"/"+openName, func(t *testing.T) {
				t.Parallel()

				workDir := confineTree(t)
				b := filepath.Join(workDir, "servers", "b")
				require.NoError(t, os.Rename(b, b+".old"))

				serverDir := filepath.Join(workDir, filepath.FromSlash(tt.dir))
				require.NoError(t, os.MkdirAll(filepath.Dir(serverDir), 0o755))
				require.NoError(t, os.RemoveAll(serverDir))
				require.NoError(t, os.Symlink(tt.link, serverDir))

				root, err := open(workDir, tt.dir, WithServerDirs(serverDirs{tt.dir, "servers/b"}))

				require.ErrorIs(t, err, ErrNotOwnDir)
				assert.Contains(t, err.Error(), "a symlink stands in its place and leads back to the directory holding it, or above")
				assert.Nil(t, root)
				assertSymlink(t, serverDir, tt.link)
				assert.Equal(t, []string{"secret.cfg"}, readDirNames(t, b+".old"))
			})
		}
	}
}
