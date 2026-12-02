//go:build linux || darwin

package fsutil

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// openDirModes are the ways a caller names the boundaries: not at all, with
// the directory it opens among the game servers the daemon knows, and with
// game servers known of which the directory is none.
func openDirModes(dir string) map[string][]ConfineOption {
	return map[string][]ConfineOption{
		"no_server_dirs":          nil,
		"directory_is_known":      {WithServerDirs(serverDirs{dir, "servers/b"})},
		"other_directories_known": {WithServerDirs(serverDirs{"servers/b"})},
	}
}

func TestOpenDir_OpensTheDirectory(t *testing.T) {
	t.Parallel()

	for mode, opts := range openDirModes("servers/a") {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()

			workDir := confineTree(t)

			root, err := OpenDir(workDir, "servers/a", 0o700, opts...)
			require.NoError(t, err)
			t.Cleanup(func() { _ = root.Close() })

			content, err := root.ReadFile("own.txt")
			require.NoError(t, err)
			assert.Equal(t, "own", string(content))

			info, err := os.Stat(filepath.Join(workDir, "servers", "a"))
			require.NoError(t, err)
			assert.Equal(t, os.FileMode(0o755), info.Mode().Perm(), "an existing directory keeps its mode")
		})
	}
}

func TestOpenDir_CreatesAMissingDirectory(t *testing.T) {
	t.Parallel()

	for mode, opts := range openDirModes("fresh/deep/server") {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()

			workDir := confineTree(t)

			root, err := OpenDir(workDir, "fresh/deep/server", 0o750, opts...)
			require.NoError(t, err)
			t.Cleanup(func() { _ = root.Close() })

			require.NoError(t, root.WriteFile("installed.txt", []byte("installed"), 0o644))

			content, err := os.ReadFile(filepath.Join(workDir, "fresh", "deep", "server", "installed.txt"))
			require.NoError(t, err)
			assert.Equal(t, "installed", string(content))

			dir, err := os.Stat(filepath.Join(workDir, "fresh", "deep", "server"))
			require.NoError(t, err)
			assert.Equal(t, os.FileMode(0o750), dir.Mode().Perm())

			for _, parent := range []string{"fresh", "fresh/deep"} {
				info, err := os.Stat(filepath.Join(workDir, filepath.FromSlash(parent)))
				require.NoError(t, err)
				assert.Equal(t, os.FileMode(0o755), info.Mode().Perm(), "%s has to stay passable", parent)
			}
		})
	}
}

// The tenant of a game server owns its directory, and where the work directory
// belongs to the user the servers run as, also the name the directory is known
// by. A symlink put in its place must not carry whatever the daemon does next
// out of the work directory.
func TestOpenDir_SymlinkInPlaceOfTheDirectory(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		// link returns the target of the symlink put in place of servers/a.
		link func(t *testing.T, workDir, outside string) string
		// reserved has the steamcmd directory named as one the node keeps.
		reserved  bool
		wantError string
		// wantRefused has the error match ErrNotOwnDir, and not os.ErrNotExist.
		wantRefused bool
	}{
		{
			name: "absolute_link_out_of_the_work_dir_is_refused",
			link: func(_ *testing.T, _, outside string) string {
				return outside
			},
			wantError: "path escapes from parent",
		},
		{
			name: "relative_link_out_of_the_work_dir_is_refused",
			link: func(t *testing.T, workDir, outside string) string {
				t.Helper()

				rel, err := filepath.Rel(filepath.Join(workDir, "servers"), outside)
				require.NoError(t, err)

				return rel
			},
			wantError: "path escapes from parent",
		},
		{
			name: "link_to_the_parent_of_the_work_dir_is_refused",
			link: func(_ *testing.T, _, _ string) string {
				return "../.."
			},
			wantError: "path escapes from parent",
		},
		{
			name: "dangling_link_is_refused",
			link: func(_ *testing.T, _, _ string) string {
				return "absent"
			},
			wantError:   `-> "absent" stands in its place and leads nowhere`,
			wantRefused: true,
		},
		{
			name: "link_to_a_file_is_refused",
			link: func(_ *testing.T, _, _ string) string {
				return "b/secret.cfg"
			},
			wantError: "not a directory",
		},
		{
			name: "link_to_the_steamcmd_directory_is_refused",
			link: func(_ *testing.T, _, _ string) string {
				return "../steamcmd"
			},
			reserved:    true,
			wantError:   "a directory of the node",
			wantRefused: true,
		},
		{
			name: "link_into_the_steamcmd_directory_is_refused",
			link: func(_ *testing.T, _, _ string) string {
				return "../steamcmd/linux32"
			},
			reserved:    true,
			wantError:   "a symlink stands in its place and leads into ",
			wantRefused: true,
		},
		{
			name: "link_to_the_work_dir_is_refused",
			link: func(_ *testing.T, _, _ string) string {
				return ".."
			},
			wantError:   "it is the work directory",
			wantRefused: true,
		},
	}

	for _, tt := range tests {
		for mode, opts := range openDirModes("servers/a") {
			t.Run(tt.name+"/"+mode, func(t *testing.T) {
				t.Parallel()

				workDir := confineTree(t)
				outside := t.TempDir()
				require.NoError(t, os.WriteFile(filepath.Join(outside, "passwd"), []byte("root:x:0:0"), 0o600))
				require.NoError(t, os.Mkdir(filepath.Join(workDir, "steamcmd", "linux32"), 0o755))

				serverDir := filepath.Join(workDir, "servers", "a")
				require.NoError(t, os.RemoveAll(serverDir))
				require.NoError(t, os.Symlink(tt.link(t, workDir, outside), serverDir))

				confineOpts := slices.Clip(opts)
				if tt.reserved {
					confineOpts = append(confineOpts, WithReservedDirs(filepath.Join(workDir, "steamcmd")))
				}

				root, err := OpenDir(workDir, "servers/a", 0o755, confineOpts...)

				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantError)
				assert.Nil(t, root)

				if tt.wantRefused {
					require.ErrorIs(t, err, ErrNotOwnDir)
					require.NotErrorIs(t, err, os.ErrNotExist)
				}

				entries, err := os.ReadDir(outside)
				require.NoError(t, err)
				require.Len(t, entries, 1, "nothing is created where the link leads")
				assert.NoDirExists(t, filepath.Join(workDir, "servers", "absent"))
				assert.Empty(t, readDirNames(t, filepath.Join(workDir, "steamcmd", "linux32")))
			})
		}
	}
}

// An operator may keep a game server elsewhere in the work directory and link
// it in: the link is followed, as long as what it leads to can be the
// directory of the game server.
func TestOpenDir_SymlinkInPlaceOfTheDirectoryInsideTheWorkDir(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		// link is the target of the symlink put in place of servers/a.
		link string
		// wantFile is a file of the directory the link leads to, by its path
		// in it, with wantContent.
		wantFile    string
		wantContent string
		// wantRefusedWhereKnown is the refusal where servers/b is known as the
		// directory of a game server. Without it, the link is followed whatever
		// the daemon knows, unless wantRefusedWhereUnknown is the refusal then.
		wantRefusedWhereKnown   string
		wantRefusedWhereUnknown string
	}{
		{
			name:        "link_to_a_directory_inside_the_work_dir",
			link:        "ab",
			wantFile:    "other.txt",
			wantContent: "other",
		},
		{
			name:                  "link_to_another_game_server",
			link:                  "b",
			wantFile:              "secret.cfg",
			wantContent:           "rcon_password secret",
			wantRefusedWhereKnown: `it is the directory of another game server, "servers/b"`,
		},
		{
			name:                    "link_to_the_directory_of_the_game_servers",
			link:                    ".",
			wantRefusedWhereKnown:   `leads to where another game server, "servers/b", lies`,
			wantRefusedWhereUnknown: "a symlink stands in its place and leads back to the directory holding it, or above",
		},
		{
			name:        "link_into_another_game_server",
			link:        "b/cfg",
			wantFile:    "server.cfg",
			wantContent: "rcon_password nested",
			wantRefusedWhereKnown: "a symlink stands in its place and leads into " +
				`the directory of another game server, "servers/b"`,
		},
	}

	opens := map[string]func(workDir string, opts []ConfineOption) (*os.Root, error){
		"open_dir": func(workDir string, opts []ConfineOption) (*os.Root, error) {
			return OpenDir(workDir, "servers/a", 0o755, opts...)
		},
		"open_own_dir": func(workDir string, opts []ConfineOption) (*os.Root, error) {
			return OpenOwnDir(workDir, "servers/a", opts...)
		},
	}

	for _, tt := range tests {
		for mode, opts := range openDirModes("servers/a") {
			for openName, open := range opens {
				t.Run(tt.name+"/"+mode+"/"+openName, func(t *testing.T) {
					t.Parallel()

					workDir := confineTree(t)
					nested := filepath.Join(workDir, "servers", "b", "cfg")
					require.NoError(t, os.Mkdir(nested, 0o755))
					require.NoError(t, os.WriteFile(filepath.Join(nested, "server.cfg"), []byte("rcon_password nested"), 0o644))

					serverDir := filepath.Join(workDir, "servers", "a")
					require.NoError(t, os.RemoveAll(serverDir))
					require.NoError(t, os.Symlink(tt.link, serverDir))

					root, err := open(workDir, opts)

					wantRefused := tt.wantRefusedWhereKnown
					if mode == "no_server_dirs" {
						wantRefused = tt.wantRefusedWhereUnknown
					}

					if wantRefused != "" {
						require.ErrorIs(t, err, ErrNotOwnDir)
						assert.Contains(t, err.Error(), wantRefused)
						assert.Nil(t, root)
						assertSymlink(t, serverDir, tt.link)

						return
					}

					require.NoError(t, err)
					t.Cleanup(func() { _ = root.Close() })

					content, err := root.ReadFile(tt.wantFile)
					require.NoError(t, err)
					assert.Equal(t, tt.wantContent, string(content))
					assertSymlink(t, serverDir, tt.link)
				})
			}
		}
	}
}

// The link in place of the directory is looked at again once the directory is
// open: one pointed elsewhere in between is not taken for the directory it
// led to.
func TestCheckOwnDir_LinkPointedElsewhereWhileTheDirectoryIsOpened(t *testing.T) {
	t.Parallel()

	workDir := confineTree(t)
	serverDir := filepath.Join(workDir, "servers", "a")
	require.NoError(t, os.RemoveAll(serverDir))
	require.NoError(t, os.Symlink("ab", serverDir))

	root, err := os.OpenRoot(serverDir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = root.Close() })

	require.NoError(t, os.Remove(serverDir))
	require.NoError(t, os.Symlink("b", serverDir))

	err = checkOwnDir(workDir, "servers/a", root, nil)

	require.ErrorIs(t, err, ErrNotOwnDir)
	assert.Contains(t, err.Error(), "it was replaced while it was being opened")
}

func TestOpenDir_SymlinkOnTheWayToAMissingDirectory(t *testing.T) {
	t.Parallel()

	for mode, opts := range openDirModes("linked/server") {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()

			workDir := confineTree(t)
			outside := t.TempDir()
			require.NoError(t, os.Symlink(outside, filepath.Join(workDir, "linked")))

			root, err := OpenDir(workDir, "linked/server", 0o755, opts...)

			require.Error(t, err)
			assert.Contains(t, err.Error(), "path escapes from parent")
			assert.Nil(t, root)
			assert.NoDirExists(t, filepath.Join(outside, "server"))
		})
	}
}

func TestOpenDir_FileInPlaceOfTheDirectory(t *testing.T) {
	t.Parallel()

	workDir := confineTree(t)

	root, err := OpenDir(workDir, "servers/a/own.txt", 0o755)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "not a directory")
	assert.Nil(t, root)
}

func TestOpenDir_PathOutOfTheWorkDir(t *testing.T) {
	t.Parallel()

	workDir := confineTree(t)

	root, err := OpenDir(workDir, "../outside", 0o755)

	require.ErrorIs(t, err, ErrPathOutsideRoot)
	assert.Nil(t, root)
}

// The directory of a game server nested in another one stands in a directory
// the outer tenant owns. It is opened from inside the outer directory, so a
// link the outer tenant puts in its place cannot lead to a neighbour.
func TestOpenDir_NestedServerDirReplacedByALink(t *testing.T) {
	t.Parallel()

	workDir := confineTree(t)
	nested := filepath.Join(workDir, "servers", "a", "nested")
	require.NoError(t, os.RemoveAll(nested))
	require.NoError(t, os.Symlink("../b", nested))

	root, err := OpenDir(workDir, "servers/a/nested", 0o755, WithServerDirs(serverDirs{"servers/a", "servers/b"}))

	require.Error(t, err)
	assert.Contains(t, err.Error(), "path escapes from parent")
	assert.Nil(t, root)
}

func TestOpenExistingDir(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		dir       string
		prepare   func(t *testing.T, workDir, outside string)
		wantFile  string
		wantError string
	}{
		{
			name:     "directory_is_opened",
			dir:      "steamcmd",
			wantFile: "steamcmd.sh",
		},
		{
			name:     "work_dir_itself_is_opened",
			dir:      ".",
			wantFile: "steamcmd/steamcmd.sh",
		},
		{
			name:      "missing_directory_is_not_created",
			dir:       "absent",
			wantError: "no such file or directory",
		},
		{
			name: "link_out_of_the_work_dir_is_refused",
			dir:  "steamcmd",
			prepare: func(t *testing.T, workDir, outside string) {
				t.Helper()

				require.NoError(t, os.RemoveAll(filepath.Join(workDir, "steamcmd")))
				require.NoError(t, os.Symlink(outside, filepath.Join(workDir, "steamcmd")))
			},
			wantError: "path escapes from parent",
		},
	}

	for _, tt := range tests {
		for mode, opts := range openDirModes("servers/a") {
			t.Run(tt.name+"/"+mode, func(t *testing.T) {
				t.Parallel()

				workDir := confineTree(t)
				outside := t.TempDir()

				if tt.prepare != nil {
					tt.prepare(t, workDir, outside)
				}

				root, err := OpenExistingDir(workDir, tt.dir, opts...)

				if tt.wantError != "" {
					require.Error(t, err)
					assert.Contains(t, err.Error(), tt.wantError)
					assert.Nil(t, root)
					assert.NoDirExists(t, filepath.Join(workDir, "absent"))

					return
				}

				require.NoError(t, err)
				t.Cleanup(func() { _ = root.Close() })

				_, err = root.Stat(tt.wantFile)
				require.NoError(t, err)
			})
		}
	}
}

// A game server whose directory is not set has none, and everything done in
// the work directory is done to every game server of the node.
func TestOpenDir_TheWorkDirIsRefused(t *testing.T) {
	t.Parallel()

	for _, dir := range []string{"", ".", "/", "servers/..", "./"} {
		for mode, opts := range openDirModes("servers/a") {
			t.Run(strconv.Quote(dir)+"/"+mode, func(t *testing.T) {
				t.Parallel()

				workDir := confineTree(t)
				before, err := os.Stat(workDir)
				require.NoError(t, err)

				root, err := OpenDir(workDir, dir, 0o700, opts...)

				require.ErrorIs(t, err, ErrNotOwnDir)
				assert.Contains(t, err.Error(), "names the work directory itself")
				assert.Nil(t, root)

				after, err := os.Stat(workDir)
				require.NoError(t, err)
				assert.Equal(t, before.Mode(), after.Mode(), "the work directory keeps its mode")
			})
		}
	}
}

// The directories the node keeps for itself are reached under other names than
// their own as well: through a link on the way, which the work directory may
// hold where it belongs to the user the game servers run as.
func TestOpenDir_AReservedDirIsRefused(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		dir  string
		// prepare lays out the work directory and returns the reserved paths.
		prepare func(t *testing.T, workDir string) []string
	}{
		{
			name: "steamcmd_directory",
			dir:  "steamcmd",
			prepare: func(_ *testing.T, workDir string) []string {
				return []string{filepath.Join(workDir, "steamcmd")}
			},
		},
		{
			name: "steamcmd_directory_through_a_link_on_the_way",
			dir:  "linked/steamcmd",
			prepare: func(t *testing.T, workDir string) []string {
				t.Helper()

				require.NoError(t, os.Symlink(".", filepath.Join(workDir, "linked")))

				return []string{filepath.Join(workDir, "steamcmd")}
			},
		},
		{
			name: "tools_directory_next_to_an_unset_one",
			dir:  "tools",
			prepare: func(t *testing.T, workDir string) []string {
				t.Helper()

				require.NoError(t, os.Mkdir(filepath.Join(workDir, "tools"), 0o755))

				return []string{"", filepath.Join(workDir, "tools")}
			},
		},
		{
			name: "directory_holding_a_reserved_one",
			dir:  "opt",
			prepare: func(t *testing.T, workDir string) []string {
				t.Helper()

				require.NoError(t, os.MkdirAll(filepath.Join(workDir, "opt", "steamcmd"), 0o755))

				return []string{filepath.Join(workDir, "opt", "steamcmd")}
			},
		},
		{
			name: "reserved_directory_configured_through_a_link_of_the_node",
			dir:  "steamcmd",
			prepare: func(t *testing.T, workDir string) []string {
				t.Helper()

				configured := filepath.Join(t.TempDir(), "steamcmd")
				require.NoError(t, os.Symlink(filepath.Join(workDir, "steamcmd"), configured))

				return []string{configured}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			workDir := confineTree(t)
			reserved := tt.prepare(t, workDir)

			root, err := OpenDir(workDir, tt.dir, 0o700, WithReservedDirs(reserved...))

			require.ErrorIs(t, err, ErrNotOwnDir)
			assert.Contains(t, err.Error(), "a directory of the node")
			assert.Nil(t, root)
		})
	}
}

// A directory beside the reserved ones is not refused for having a name like
// theirs, and neither is one that lies inside a reserved directory: it holds
// nothing the node keeps.
func TestOpenDir_ADirectoryBesideTheReservedOnesIsOpened(t *testing.T) {
	t.Parallel()

	workDir := confineTree(t)
	reserved := WithReservedDirs(filepath.Join(workDir, "steamcmd"), filepath.Join(workDir, "tools"))

	for _, dir := range []string{"servers/a", "servers/steamcmd", "steamcmd2", "steamcmd/servers/a"} {
		root, err := OpenDir(workDir, dir, 0o700, reserved)
		require.NoError(t, err, dir)
		require.NoError(t, root.Close())
	}
}

// A link on the way to the directory of a game server may lead into a
// directory of the node, or into that of another game server, as one in its
// place does. The directory is opened all the same, and refused by what holds
// it.
func TestOpenDir_ADirectoryReachedThroughALinkOnTheWayIntoAnotherOne(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		dir  string
		// prepare lays out the work directory.
		prepare func(t *testing.T, workDir string)
		// wantError is the refusal, with {work} for the work directory.
		wantError string
	}{
		{
			name: "into_the_steamcmd_directory",
			dir:  "linked/steamcmd/linux32",
			prepare: func(t *testing.T, workDir string) {
				t.Helper()

				require.NoError(t, os.Symlink(".", filepath.Join(workDir, "linked")))
			},
			wantError: "a symlink on the way to it leads into {work}/steamcmd, a directory of the node",
		},
		{
			name: "into_another_game_server",
			dir:  "alias/b/cfg",
			prepare: func(t *testing.T, workDir string) {
				t.Helper()

				require.NoError(t, os.Symlink("servers", filepath.Join(workDir, "alias")))
			},
			wantError: `a symlink on the way to it leads into the directory of another game server, "servers/b"`,
		},
	}

	for _, tt := range tests {
		for _, known := range []serverDirs{{"servers/b"}, {"servers/b", tt.dir}} {
			t.Run(tt.name+"/"+strconv.Itoa(len(known)), func(t *testing.T) {
				t.Parallel()

				workDir := confineTree(t)
				require.NoError(t, os.Mkdir(filepath.Join(workDir, "steamcmd", "linux32"), 0o755))
				require.NoError(t, os.Mkdir(filepath.Join(workDir, "servers", "b", "cfg"), 0o755))
				tt.prepare(t, workDir)

				root, err := OpenDir(
					workDir, tt.dir, 0o700,
					WithServerDirs(known), WithReservedDirs(filepath.Join(workDir, "steamcmd")),
				)

				require.ErrorIs(t, err, ErrNotOwnDir)
				assert.Contains(t, err.Error(), strings.ReplaceAll(tt.wantError, "{work}", workDir))
				assert.Nil(t, root)
			})
		}
	}
}

// A game server the operator configures inside another one by its name lies
// there as configured, also where a link in place of its directory leads
// elsewhere in the outer one.
func TestOpenDir_AGameServerNestedInAnotherByItsNameIsOpened(t *testing.T) {
	t.Parallel()

	workDir := confineTree(t)
	require.NoError(t, os.Mkdir(filepath.Join(workDir, "servers", "b", "cfg"), 0o755))
	require.NoError(t, os.Symlink("cfg", filepath.Join(workDir, "servers", "b", "linked")))

	for _, dir := range []string{"servers/b/cfg", "servers/b/linked"} {
		for _, known := range []serverDirs{{"servers/b"}, {"servers/b", dir}} {
			root, err := OpenDir(workDir, dir, 0o700, WithServerDirs(known))
			require.NoError(t, err, known)
			require.NoError(t, root.Close())
		}
	}
}

// The directories above the one opened are those that hold it, whatever names
// they have by then.
func TestParentsOf_TakesTheDirectoriesAboveFromTheSystem(t *testing.T) {
	t.Parallel()

	base := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(base, "servers", "b", "cfg"), 0o755))

	root, err := os.OpenRoot(filepath.Join(base, "servers", "b", "cfg"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = root.Close() })

	require.NoError(t, os.Rename(filepath.Join(base, "servers", "b"), filepath.Join(base, "moved")))
	require.NoError(t, os.Mkdir(filepath.Join(base, "servers", "b"), 0o755))

	var visited []os.FileInfo

	require.NoError(t, parentsOf(root, func(dir os.FileInfo) bool {
		visited = append(visited, dir)

		return true
	}))

	require.GreaterOrEqual(t, len(visited), 3)

	for i, name := range []string{filepath.Join(base, "moved"), base} {
		info, err := os.Stat(name)
		require.NoError(t, err)
		assert.True(t, os.SameFile(info, visited[i]), "directory %d above is %s", i+1, name)
	}

	fsRoot, err := os.Stat("/")
	require.NoError(t, err)
	assert.True(t, os.SameFile(fsRoot, visited[len(visited)-1]), "the walk ends at the root of the file system")

	visited = nil

	require.NoError(t, parentsOf(root, func(dir os.FileInfo) bool {
		visited = append(visited, dir)

		return false
	}))
	assert.Len(t, visited, 1, "the walk ends where visit has it end")
}

// Another game server is reached under a name of its own through a link on the
// way: the directory is the same.
func TestOpenDir_TheDirOfAnotherGameServerIsRefused(t *testing.T) {
	t.Parallel()

	for name, known := range map[string]serverDirs{
		"the_directory_is_known":     {"alias/b", "servers/b"},
		"the_directory_is_not_known": {"servers/b"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			workDir := confineTree(t)
			require.NoError(t, os.Symlink("servers", filepath.Join(workDir, "alias")))

			root, err := OpenDir(workDir, "alias/b", 0o700, WithServerDirs(known))

			require.ErrorIs(t, err, ErrNotOwnDir)
			assert.Contains(t, err.Error(), `it is the directory of another game server, "servers/b"`)
			assert.Nil(t, root)
		})
	}
}

// A mount can make a directory below the work directory one of those it lies
// in. The directories above are taken from the system.
func TestHolds(t *testing.T) {
	t.Parallel()

	base := t.TempDir()
	workDir := filepath.Join(base, "srv", "gameap")
	require.NoError(t, os.MkdirAll(workDir, 0o755))
	require.NoError(t, os.Symlink(workDir, filepath.Join(base, "work-link")))
	require.NoError(t, os.Mkdir(filepath.Join(base, "beside"), 0o755))

	stat := func(name string) os.FileInfo {
		info, err := os.Stat(filepath.Join(base, filepath.FromSlash(name)))
		require.NoError(t, err)

		return info
	}

	assert.True(t, holds(stat("srv/gameap"), workDir), "the directory itself")
	assert.True(t, holds(stat("srv"), workDir), "the directory above it")
	assert.True(t, holds(stat("."), workDir), "one further up")
	assert.True(t, holds(stat("srv"), filepath.Join(base, "work-link")), "above what a link leads to")
	assert.False(t, holds(stat("beside"), workDir), "a directory beside it")
	assert.False(t, holds(stat("srv/gameap"), filepath.Join(base, "srv")), "a directory below it")
	assert.False(t, holds(stat("srv"), filepath.Join(base, "absent")), "a path that leads nowhere")
}

// A node set up without its work directory gets one from the first
// installation, as before the installation was confined to it.
func TestOpenDir_CreatesAMissingWorkDir(t *testing.T) {
	t.Parallel()

	for mode, opts := range openDirModes("servers/a") {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()

			workDir := filepath.Join(t.TempDir(), "srv", "gameap")

			root, err := OpenDir(workDir, "servers/a", 0o750, opts...)
			require.NoError(t, err)
			t.Cleanup(func() { _ = root.Close() })

			for dir, want := range map[string]os.FileMode{
				workDir:                                0o755,
				filepath.Join(workDir, "servers"):      0o755,
				filepath.Join(workDir, "servers", "a"): 0o750,
			} {
				info, err := os.Lstat(dir)
				require.NoError(t, err)
				assert.Equal(t, os.ModeDir|want, info.Mode(), dir)
			}
		})
	}
}

// Only OpenDir creates the work directory: what merely looks into it finds
// nothing there.
func TestOpeningWithoutCreating_LeavesAMissingWorkDirMissing(t *testing.T) {
	t.Parallel()

	opens := map[string]func(workDir string) error{
		"open_own_dir": func(workDir string) error {
			root, err := OpenOwnDir(workDir, "servers/a")
			if root != nil {
				_ = root.Close()
			}

			return err
		},
		"open_existing_dir": func(workDir string) error {
			root, err := OpenExistingDir(workDir, "servers/a")
			if root != nil {
				_ = root.Close()
			}

			return err
		},
		"resolve": func(workDir string) error {
			placed, err := NewConfiner(workDir).Resolve("servers/a", TargetTree)
			if placed != nil {
				_ = placed.Close()
			}

			return err
		},
	}

	for name, open := range opens {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			workDir := filepath.Join(t.TempDir(), "srv", "gameap")

			err := open(workDir)

			require.ErrorIs(t, err, os.ErrNotExist)
			assert.NoDirExists(t, filepath.Dir(workDir))
		})
	}
}

func TestOpenOwnDir(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		dir       string
		prepare   func(t *testing.T, workDir, outside string)
		wantError string
		wantIs    error
		wantNotIs error
	}{
		{
			name: "directory_is_opened",
			dir:  "servers/a",
		},
		{
			name:      "missing_directory_is_not_created",
			dir:       "servers/absent",
			wantError: "no such file or directory",
			wantIs:    os.ErrNotExist,
		},
		{
			name:      "work_dir_is_refused",
			dir:       ".",
			wantError: "names the work directory itself",
			wantIs:    ErrNotOwnDir,
		},
		{
			name: "dangling_symlink_in_place_of_the_directory_is_refused",
			dir:  "servers/a",
			prepare: func(t *testing.T, workDir, _ string) {
				t.Helper()

				require.NoError(t, os.RemoveAll(filepath.Join(workDir, "servers", "a")))
				require.NoError(t, os.Symlink("absent", filepath.Join(workDir, "servers", "a")))
			},
			wantError: `-> "absent" stands in its place and leads nowhere`,
			wantIs:    ErrNotOwnDir,
			wantNotIs: os.ErrNotExist,
		},
		{
			name: "link_out_of_the_work_dir_on_the_way_is_refused",
			dir:  "servers/a",
			prepare: func(t *testing.T, workDir, outside string) {
				t.Helper()

				require.NoError(t, os.Rename(filepath.Join(workDir, "servers"), filepath.Join(outside, "servers")))
				require.NoError(t, os.Symlink(filepath.Join(outside, "servers"), filepath.Join(workDir, "servers")))
			},
			wantError: "path escapes from parent",
		},
	}

	for _, tt := range tests {
		for mode, opts := range openDirModes("servers/a") {
			t.Run(tt.name+"/"+mode, func(t *testing.T) {
				t.Parallel()

				workDir := confineTree(t)
				outside := t.TempDir()

				if tt.prepare != nil {
					tt.prepare(t, workDir, outside)
				}

				root, err := OpenOwnDir(workDir, tt.dir, opts...)

				if tt.wantError != "" {
					require.Error(t, err)
					assert.Contains(t, err.Error(), tt.wantError)
					assert.Nil(t, root)
					assert.NoDirExists(t, filepath.Join(workDir, "servers", "absent"))

					if tt.wantIs != nil {
						assert.ErrorIs(t, err, tt.wantIs)
					}

					if tt.wantNotIs != nil {
						assert.NotErrorIs(t, err, tt.wantNotIs)
					}

					return
				}

				require.NoError(t, err)
				t.Cleanup(func() { _ = root.Close() })

				content, err := root.ReadFile("own.txt")
				require.NoError(t, err)
				assert.Equal(t, "own", string(content))
			})
		}
	}
}

// A directory kept on another disk and linked into the work directory is not
// reached through the link. The operator is told which link that is, and what
// to do instead.
func TestOpenDir_TheErrorNamesTheLinkThatIsNotFollowed(t *testing.T) {
	t.Parallel()

	links := map[string]func(workDir, outside string) string{
		"absolute_link_out": func(_, outside string) string { return outside },
		"relative_link_out": func(_, _ string) string { return "../elsewhere" },
		"absolute_link_inside_the_work_dir": func(workDir, _ string) string {
			return filepath.Join(workDir, "servers")
		},
	}

	opens := map[string]func(workDir string) (*os.Root, error){
		"open_dir": func(workDir string) (*os.Root, error) {
			return OpenDir(workDir, "games/a", 0o755)
		},
		"open_own_dir": func(workDir string) (*os.Root, error) {
			return OpenOwnDir(workDir, "games/a")
		},
	}

	for linkName, link := range links {
		for openName, open := range opens {
			t.Run(linkName+"/"+openName, func(t *testing.T) {
				t.Parallel()

				workDir := confineTree(t)
				outside := t.TempDir()
				target := link(workDir, outside)
				require.NoError(t, os.Symlink(target, filepath.Join(workDir, "games")))

				root, err := open(workDir)

				require.Error(t, err)
				assert.Nil(t, root)
				assert.Contains(t, err.Error(), fmt.Sprintf(
					"symlink %q -> %q is not followed", filepath.Join(workDir, "games"), target,
				))
				assert.Contains(t, err.Error(), "Give the directory its real path inside the work directory")
				assert.Contains(t, err.Error(), "path escapes from parent")

				// macOS has neither bind mounts nor namei.
				if runtime.GOOS == "linux" {
					assert.Contains(t, err.Error(), "or mount it there with a bind mount where every directory on "+
						"the way to it is root's and only root can write to it, as namei -l shows")
				} else {
					assert.NotContains(t, err.Error(), "bind mount")
					assert.NotContains(t, err.Error(), "namei")
				}

				entries, err := os.ReadDir(outside)
				require.NoError(t, err)
				assert.Empty(t, entries, "nothing is created where the link leads")
			})
		}
	}
}

func TestRemoveOwnDir(t *testing.T) {
	t.Parallel()

	for mode, opts := range openDirModes("servers/a") {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()

			workDir := confineTree(t)
			outside := t.TempDir()
			secret := filepath.Join(outside, "passwd")
			require.NoError(t, os.WriteFile(secret, []byte("root:x:0:0"), 0o600))

			serverDir := filepath.Join(workDir, "servers", "a")
			require.NoError(t, os.Symlink(outside, filepath.Join(serverDir, "out")))
			require.NoError(t, os.Symlink(secret, filepath.Join(serverDir, "sub", "passwd")))
			require.NoError(t, os.Symlink("../b", filepath.Join(serverDir, "neighbour")))

			root, err := OpenOwnDir(workDir, "servers/a", opts...)
			require.NoError(t, err)

			require.NoError(t, RemoveOwnDir(context.Background(), workDir, "servers/a", root, opts...))

			assert.NoFileExists(t, serverDir)
			assert.NoDirExists(t, serverDir)

			content, err := os.ReadFile(secret)
			require.NoError(t, err)
			assert.Equal(t, "root:x:0:0", string(content), "what a link leads to is not removed")

			content, err = os.ReadFile(filepath.Join(workDir, "servers", "b", "secret.cfg"))
			require.NoError(t, err)
			assert.Equal(t, "rcon_password secret", string(content), "the directory of another server stays")
		})
	}
}

// The tenant can put as many entries into the directory of its game server as
// its disk holds. They are removed as the listing reads them, and the
// directory is listed anew until a listing finds nothing to take away:
// whatever the number, every entry goes, and the directory with them.
func TestRemoveOwnDir_ADirectoryOfMoreEntriesThanABatch(t *testing.T) {
	t.Parallel()

	// The directory a of confineTree holds 3 entries already.
	for name, added := range map[string]int{
		"exactly_a_batch":        listBatch - 3,
		"more_than_two_batches":  2*listBatch + 100,
		"one_more_than_a_batch":  listBatch - 2,
		"one_less_than_a_batch":  listBatch - 4,
		"directories_among_them": listBatch + 10,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			workDir := confineTree(t)
			serverDir := filepath.Join(workDir, "servers", "a")

			for i := range added {
				entry := filepath.Join(serverDir, fmt.Sprintf("entry-%05d", i))

				if name == "directories_among_them" && i%10 == 0 {
					require.NoError(t, os.MkdirAll(filepath.Join(entry, "inside"), 0o755))

					continue
				}

				require.NoError(t, os.WriteFile(entry, nil, 0o644))
			}

			root, err := OpenOwnDir(workDir, "servers/a")
			require.NoError(t, err)

			require.NoError(t, RemoveOwnDir(context.Background(), workDir, "servers/a", root))

			assert.NoDirExists(t, serverDir)
			assert.FileExists(t, filepath.Join(workDir, "servers", "b", "secret.cfg"))
		})
	}
}

// A tenant who puts another directory under the name before the directory is
// removed keeps it, and the directory that was opened is not emptied either:
// it may be one a link in place of the directory led to when it was opened.
func TestRemoveOwnDir_DirectoryReplacedMeanwhile(t *testing.T) {
	t.Parallel()

	workDir := confineTree(t)
	serverDir := filepath.Join(workDir, "servers", "a")

	root, err := OpenOwnDir(workDir, "servers/a")
	require.NoError(t, err)

	moved := filepath.Join(workDir, "servers", "moved")
	require.NoError(t, os.Rename(serverDir, moved))
	require.NoError(t, os.Symlink("b", serverDir))

	err = RemoveOwnDir(context.Background(), workDir, "servers/a", root)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "was not emptied: its name no longer stands for it")
	assertSymlink(t, serverDir, "b")
	assert.ElementsMatch(t, []string{"own.txt", "sub", "nested"}, readDirNames(t, moved))

	content, err := os.ReadFile(filepath.Join(workDir, "servers", "b", "secret.cfg"))
	require.NoError(t, err)
	assert.Equal(t, "rcon_password secret", string(content))
}

// OpenOwnDir follows a link in place of the directory that stays inside the
// work directory. Removing the game server does not empty what it leads to.
func TestRemoveOwnDir_LinkInPlaceOfTheDirectoryIsNotEmptied(t *testing.T) {
	t.Parallel()

	workDir := confineTree(t)
	serverDir := filepath.Join(workDir, "servers", "a")
	require.NoError(t, os.RemoveAll(serverDir))
	require.NoError(t, os.Symlink("ab", serverDir))

	root, err := OpenOwnDir(workDir, "servers/a")
	require.NoError(t, err)

	err = RemoveOwnDir(context.Background(), workDir, "servers/a", root)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "was not emptied")
	assertSymlink(t, serverDir, "ab")
	assert.Equal(t, []string{"other.txt"}, readDirNames(t, filepath.Join(workDir, "servers", "ab")))
}

// Removing the directory of a game server stops once ctx is done, as when the
// task removing it is canceled or runs out of time: the directory stays, with
// what the removal has not reached yet.
func TestRemoveOwnDir_StopsOnceTheContextIsDone(t *testing.T) {
	t.Parallel()

	workDir := confineTree(t)

	root, err := OpenOwnDir(workDir, "servers/a")
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err = RemoveOwnDir(ctx, workDir, "servers/a", root)

	require.ErrorIs(t, err, context.Canceled)
	assert.ElementsMatch(t, []string{"own.txt", "sub", "nested"}, readDirNames(t, filepath.Join(workDir, "servers", "a")))
}

// A tenant who puts another directory under the name while the directory is
// being emptied keeps it: what was opened and checked is what is emptied, and
// only that is removed.
func TestRemoveEmptied_DirectoryReplacedWhileItWasEmptied(t *testing.T) {
	t.Parallel()

	workDir := confineTree(t)
	serverDir := filepath.Join(workDir, "servers", "a")

	emptied, err := os.Stat(serverDir)
	require.NoError(t, err)

	placed, err := NewConfiner(workDir).Resolve("servers/a", TargetEntry)
	require.NoError(t, err)
	t.Cleanup(func() { _ = placed.Close() })

	require.NoError(t, os.Rename(serverDir, filepath.Join(workDir, "servers", "moved")))
	require.NoError(t, os.Symlink("b", serverDir))

	err = removeEmptied(placed, "servers/a", emptied)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "was replaced while it was being removed")
	assertSymlink(t, serverDir, "b")

	content, err := os.ReadFile(filepath.Join(workDir, "servers", "b", "secret.cfg"))
	require.NoError(t, err)
	assert.Equal(t, "rcon_password secret", string(content))
}

// The link the operator put in place of the directory of a game server is
// taken away as such, and what it leads to is kept.
func TestRemoveOwnDirLink(t *testing.T) {
	t.Parallel()

	for mode, opts := range openDirModes("servers/a") {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()

			workDir := confineTree(t)
			serverDir := filepath.Join(workDir, "servers", "a")
			require.NoError(t, os.RemoveAll(serverDir))
			require.NoError(t, os.Symlink("ab", serverDir))

			target, linked := OwnDirLink(workDir, "servers/a", opts...)
			require.True(t, linked)
			assert.Equal(t, "ab", target)

			require.NoError(t, RemoveOwnDirLink(workDir, "servers/a", opts...))

			_, err := os.Lstat(serverDir)
			require.ErrorIs(t, err, os.ErrNotExist)
			assert.Equal(t, []string{"other.txt"}, readDirNames(t, filepath.Join(workDir, "servers", "ab")))
		})
	}
}

// Only a link that leads to a directory inside the work directory is one to
// take away. What else stands in place of the directory is left to
// OpenOwnDir, which opens or refuses it.
func TestOwnDirLink_WhatIsNoLinkToTakeAway(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		// prepare lays out servers/a and returns the reserved directories.
		prepare func(t *testing.T, workDir, outside string) []string
		dir     string
	}{
		"directory": {
			prepare: func(*testing.T, string, string) []string { return nil },
			dir:     "servers/a",
		},
		"missing_directory": {
			prepare: func(*testing.T, string, string) []string { return nil },
			dir:     "servers/absent",
		},
		"link_out_of_the_work_dir": {
			prepare: func(t *testing.T, workDir, outside string) []string {
				t.Helper()

				require.NoError(t, os.RemoveAll(filepath.Join(workDir, "servers", "a")))
				require.NoError(t, os.Symlink(outside, filepath.Join(workDir, "servers", "a")))

				return nil
			},
			dir: "servers/a",
		},
		"dangling_link": {
			prepare: func(t *testing.T, workDir, _ string) []string {
				t.Helper()

				require.NoError(t, os.RemoveAll(filepath.Join(workDir, "servers", "a")))
				require.NoError(t, os.Symlink("absent", filepath.Join(workDir, "servers", "a")))

				return nil
			},
			dir: "servers/a",
		},
		"link_to_a_file": {
			prepare: func(t *testing.T, workDir, _ string) []string {
				t.Helper()

				require.NoError(t, os.RemoveAll(filepath.Join(workDir, "servers", "a")))
				require.NoError(t, os.Symlink("b/secret.cfg", filepath.Join(workDir, "servers", "a")))

				return nil
			},
			dir: "servers/a",
		},
		"link_the_node_keeps_as_its_tools_directory": {
			prepare: func(t *testing.T, workDir, _ string) []string {
				t.Helper()

				require.NoError(t, os.Mkdir(filepath.Join(workDir, "tools-v2"), 0o755))
				require.NoError(t, os.Symlink("tools-v2", filepath.Join(workDir, "tools")))

				return []string{filepath.Join(workDir, "tools")}
			},
			dir: "tools",
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			workDir := confineTree(t)
			reserved := tt.prepare(t, workDir, t.TempDir())

			_, linked := OwnDirLink(workDir, tt.dir, WithReservedDirs(reserved...))

			assert.False(t, linked)
		})
	}
}

func assertSymlink(t *testing.T, name, wantTarget string) {
	t.Helper()

	target, err := os.Readlink(name)
	require.NoError(t, err)
	assert.Equal(t, wantTarget, target)
}

func readDirNames(t *testing.T, dir string) []string {
	t.Helper()

	entries, err := os.ReadDir(dir)
	require.NoError(t, err)

	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}

	return names
}
