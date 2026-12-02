//go:build linux || darwin

package fsutil

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// physicalTempDir is a temporary directory named without the links of the
// node: on macOS the temporary directories lie below /var, a link to
// /private/var.
func physicalTempDir(t *testing.T) string {
	t.Helper()

	dir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)

	return dir
}

// repositoryTree lays out a local repository next to the files of the node a
// link may lead to, and returns its base directory.
func repositoryTree(t *testing.T) string {
	t.Helper()

	base := physicalTempDir(t)

	require.NoError(t, os.MkdirAll(filepath.Join(base, "repository", "game"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(base, "repository", "game.tar.gz"), []byte("archive"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(base, "repository", "game", "server.cfg"), []byte("cfg"), 0o644))
	require.NoError(t, os.MkdirAll(filepath.Join(base, "node"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(base, "node", "shadow"), []byte("root:!:0:0"), 0o600))
	require.NoError(t, os.Mkdir(filepath.Join(base, "node", "game"), 0o700))

	return base
}

// openers are the ways a path is opened without symlinks: the one of the
// system, and the walk taken where the system has none.
var openers = map[string]func(name string, dir bool) (*os.File, error){
	"system": openNoSymlinks,
	"walk": func(name string, dir bool) (*os.File, error) {
		return walkNoSymlinks(unix.AT_FDCWD, name, dir)
	},
}

func TestOpenFileNoSymlinks(t *testing.T) {
	t.Parallel()

	base := repositoryTree(t)

	file, err := OpenFileNoSymlinks(filepath.Join(base, "repository", "game.tar.gz"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = file.Close() })

	content := make([]byte, 16)
	n, err := file.Read(content)
	require.NoError(t, err)
	assert.Equal(t, "archive", string(content[:n]))
}

// A local repository is read as root. Whoever can write to a directory on the
// way to it must not have the daemon read a file of the node in its place.
func TestOpenNoSymlinks_LinksAreRefused(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		dir  bool
		// prepare lays out the links and returns the path to open.
		prepare func(t *testing.T, base string) string
	}{
		{
			name: "file_is_a_link",
			prepare: func(t *testing.T, base string) string {
				t.Helper()

				link := filepath.Join(base, "repository", "linked.tar.gz")
				require.NoError(t, os.Symlink(filepath.Join(base, "node", "shadow"), link))

				return link
			},
		},
		{
			name: "file_below_a_linked_directory",
			prepare: func(t *testing.T, base string) string {
				t.Helper()

				require.NoError(t, os.Symlink(filepath.Join(base, "node"), filepath.Join(base, "linked")))

				return filepath.Join(base, "linked", "shadow")
			},
		},
		{
			name: "file_below_a_relative_link_further_up",
			prepare: func(t *testing.T, base string) string {
				t.Helper()

				require.NoError(t, os.Symlink("node", filepath.Join(base, "up")))

				return filepath.Join(base, "up", "game", "..", "shadow")
			},
		},
		{
			name: "directory_is_a_link",
			dir:  true,
			prepare: func(t *testing.T, base string) string {
				t.Helper()

				link := filepath.Join(base, "repository", "linked")
				require.NoError(t, os.Symlink(filepath.Join(base, "node", "game"), link))

				return link
			},
		},
		{
			name: "directory_below_a_linked_ancestor",
			dir:  true,
			prepare: func(t *testing.T, base string) string {
				t.Helper()

				require.NoError(t, os.Symlink(filepath.Join(base, "node"), filepath.Join(base, "linked")))

				return filepath.Join(base, "linked", "game")
			},
		},
	}

	for _, tt := range tests {
		for opener, open := range openers {
			t.Run(tt.name+"/"+opener, func(t *testing.T) {
				t.Parallel()

				base := repositoryTree(t)
				name := tt.prepare(t, base)

				file, err := open(filepath.Clean(name), tt.dir)

				require.ErrorIs(t, err, ErrSymlinkInPath)
				assert.Nil(t, file)
			})
		}
	}
}

// What is not a regular file is not read: a FIFO would hold the installation
// up for as long as nobody writes to it.
func TestOpenNoSymlinks_AFIFOIsRefusedAtOnce(t *testing.T) {
	t.Parallel()

	for opener, open := range openers {
		t.Run(opener, func(t *testing.T) {
			t.Parallel()

			base := repositoryTree(t)
			fifo := filepath.Join(base, "repository", "game.zip")
			require.NoError(t, syscall.Mkfifo(fifo, 0o644))

			done := make(chan error, 1)

			go func() {
				file, err := open(fifo, false)
				if file != nil {
					_ = file.Close()
				}

				done <- err
			}()

			select {
			case err := <-done:
				require.Error(t, err)
				assert.Contains(t, err.Error(), "is not a regular file")
			case <-time.After(5 * time.Second):
				// Unblocks the open for the test to end.
				writer, _ := os.OpenFile(fifo, os.O_WRONLY|syscall.O_NONBLOCK, 0)
				if writer != nil {
					_ = writer.Close()
				}

				t.Fatal("opening a FIFO waits for a writer")
			}
		})
	}
}

func TestOpenNoSymlinks_TypeHasToMatch(t *testing.T) {
	t.Parallel()

	for opener, open := range openers {
		t.Run(opener, func(t *testing.T) {
			t.Parallel()

			base := repositoryTree(t)

			_, err := open(filepath.Join(base, "repository"), false)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "is not a regular file")

			_, err = open(filepath.Join(base, "repository", "game.tar.gz"), true)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "not a directory")

			_, err = open(filepath.Join(base, "repository", "absent"), false)
			require.ErrorIs(t, err, os.ErrNotExist)
		})
	}
}

// searchOnlyTree lays out a repository below a directory the daemon may pass
// but not list, a home directory with 0711 for one, with two links next to it,
// and returns that directory.
func searchOnlyTree(t *testing.T) string {
	t.Helper()

	if os.Geteuid() == 0 {
		t.Skip("root lists every directory")
	}

	dir := filepath.Join(physicalTempDir(t), "home")

	require.NoError(t, os.MkdirAll(filepath.Join(dir, "repository", "game"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "repository", "game.tar.gz"), []byte("archive"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "repository", "game", "server.cfg"), []byte("cfg"), 0o644))
	require.NoError(t, os.Symlink("repository", filepath.Join(dir, "linked")))
	require.NoError(t, os.Symlink("game.tar.gz", filepath.Join(dir, "repository", "linked.tar.gz")))

	require.NoError(t, os.Chmod(dir, 0o311))
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })

	if _, err := os.ReadDir(dir); err == nil {
		t.Skip("the directory is listed without the permission to read it")
	}

	return dir
}

// A directory on the way is passed as resolving the path at once passes it:
// one the daemon may pass but not list is no obstacle.
func TestOpenNoSymlinks_SearchOnlyDirectoryOnTheWay(t *testing.T) {
	t.Parallel()

	for opener, open := range openers {
		t.Run(opener, func(t *testing.T) {
			t.Parallel()

			dir := searchOnlyTree(t)

			file, err := open(filepath.Join(dir, "repository", "game.tar.gz"), false)
			require.NoError(t, err)
			require.NoError(t, file.Close())

			file, err = open(filepath.Join(dir, "repository", "game"), true)
			require.NoError(t, err)
			require.NoError(t, file.Close())
		})
	}

	t.Run("public", func(t *testing.T) {
		t.Parallel()

		dir := searchOnlyTree(t)

		file, err := OpenFileNoSymlinks(filepath.Join(dir, "repository", "game.tar.gz"))
		require.NoError(t, err)
		require.NoError(t, file.Close())

		root, err := OpenRootNoSymlinks(filepath.Join(dir, "repository", "game"))
		require.NoError(t, err)
		t.Cleanup(func() { _ = root.Close() })

		content, err := root.ReadFile("server.cfg")
		require.NoError(t, err)
		assert.Equal(t, "cfg", string(content))
	})
}

// Passing a directory for search only does not pass a link below it.
func TestOpenNoSymlinks_LinkBelowASearchOnlyDirectoryIsRefused(t *testing.T) {
	t.Parallel()

	for opener, open := range openers {
		t.Run(opener, func(t *testing.T) {
			t.Parallel()

			dir := searchOnlyTree(t)

			for name, isDir := range map[string]bool{
				"linked/game.tar.gz":       false,
				"linked/game":              true,
				"repository/linked.tar.gz": false,
			} {
				file, err := open(filepath.Join(dir, filepath.FromSlash(name)), isDir)

				require.ErrorIs(t, err, ErrSymlinkInPath, name)
				assert.Nil(t, file, name)
			}
		})
	}
}

func TestOpenRootNoSymlinks(t *testing.T) {
	t.Parallel()

	base := repositoryTree(t)

	root, err := OpenRootNoSymlinks(filepath.Join(base, "repository", "game"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = root.Close() })

	content, err := root.ReadFile("server.cfg")
	require.NoError(t, err)
	assert.Equal(t, "cfg", string(content))
}

func TestOpenRootNoSymlinks_LinksAreRefused(t *testing.T) {
	t.Parallel()

	for name, prepare := range map[string]func(t *testing.T, base string) string{
		"directory_is_a_link": func(t *testing.T, base string) string {
			t.Helper()

			link := filepath.Join(base, "repository", "linked")
			require.NoError(t, os.Symlink(filepath.Join(base, "node", "game"), link))

			return link
		},
		"link_on_the_way": func(t *testing.T, base string) string {
			t.Helper()

			require.NoError(t, os.Symlink(filepath.Join(base, "node"), filepath.Join(base, "linked")))

			return filepath.Join(base, "linked", "game")
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			base := repositoryTree(t)

			root, err := OpenRootNoSymlinks(prepare(t, base))

			require.ErrorIs(t, err, ErrSymlinkInPath)
			assert.Nil(t, root)
		})
	}
}

// Inside a game server directory every name is the tenant's: a link on the way
// to a file leads to any other file of the server.
func TestOpenInRootNoSymlinks(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		path      string
		prepare   func(t *testing.T, dir string)
		wantError error
		wantText  string
	}{
		{
			name:     "file_is_opened",
			path:     "game/server.cfg",
			wantText: "cfg",
		},
		{
			name: "link_on_the_way_is_refused",
			path: "linked/server.cfg",
			prepare: func(t *testing.T, dir string) {
				t.Helper()

				require.NoError(t, os.Symlink("game", filepath.Join(dir, "linked")))
			},
			wantError: ErrSymlinkInPath,
		},
		{
			name: "link_in_place_of_the_file_is_refused",
			path: "game/linked.cfg",
			prepare: func(t *testing.T, dir string) {
				t.Helper()

				require.NoError(t, os.Symlink("server.cfg", filepath.Join(dir, "game", "linked.cfg")))
			},
			wantError: ErrSymlinkInPath,
		},
		{
			name:      "path_out_of_the_root_is_refused",
			path:      "../node/shadow",
			wantError: ErrPathOutsideRoot,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			base := repositoryTree(t)
			dir := filepath.Join(base, "repository")

			if tt.prepare != nil {
				tt.prepare(t, dir)
			}

			file, err := OpenInRootNoSymlinks(openTestRoot(t, dir), tt.path)

			if tt.wantError != nil {
				require.ErrorIs(t, err, tt.wantError)
				assert.Nil(t, file)

				return
			}

			require.NoError(t, err)
			t.Cleanup(func() { _ = file.Close() })

			content := make([]byte, 16)
			n, err := file.Read(content)
			require.NoError(t, err)
			assert.Equal(t, tt.wantText, string(content[:n]))
		})
	}
}
