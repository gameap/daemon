//go:build linux || darwin

package fsutil

import (
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A tenant makes a FIFO with mkfifo, no privilege needed, and can put one where
// the node opens a directory by its name, also once the node has looked at the
// name and found a directory there. Opening the FIFO waits until somebody opens
// its other end, which the tenant decides. The tests put the FIFO there before
// the open, and hand code that looks at the name first what a directory looks
// like, as it would have found one there a moment before.

// releaseFIFO opens both ends of the FIFO name, which lets an open waiting on
// either of them go on.
func releaseFIFO(name string) {
	if reader, err := os.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0); err == nil {
		go func() {
			_, _ = io.Copy(io.Discard, reader)
			_ = reader.Close()
		}()
	}

	if writer, err := os.OpenFile(name, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
		_ = writer.Close()
	}
}

// notWaitingOn runs op, which may not wait on the FIFO fifo, and returns what
// it returned. An op that waits fails the test, and is let go on.
func notWaitingOn(t *testing.T, fifo string, op func() error) error {
	t.Helper()

	done := make(chan error, 1)

	go func() {
		done <- op()
	}()

	select {
	case err := <-done:
		return err
	case <-time.After(5 * time.Second):
	}

	for range 50 {
		releaseFIFO(fifo)

		select {
		case <-done:
			t.Fatal("the operation waited on the FIFO until somebody opened its other end")
		case <-time.After(100 * time.Millisecond):
		}
	}

	t.Fatal("the operation waits on the FIFO")

	return nil
}

// fifoTree is a directory holding dir, with a.txt, b.txt and sub/c.txt in it,
// link, a symlink to dir, file, a regular file, fifo, a FIFO, and fifo-link, a
// symlink to it.
func fifoTree(t *testing.T) (base string, root *os.Root) {
	t.Helper()

	base = t.TempDir()

	for name, content := range map[string]string{
		"dir/b.txt":     "b",
		"dir/a.txt":     "a",
		"dir/sub/c.txt": "c",
		"file":          "file",
	} {
		p := filepath.Join(base, filepath.FromSlash(name))
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
		require.NoError(t, os.WriteFile(p, []byte(content), 0o644))
	}

	require.NoError(t, os.Symlink("dir", filepath.Join(base, "link")))
	require.NoError(t, syscall.Mkfifo(filepath.Join(base, "fifo"), 0o666))
	require.NoError(t, os.Symlink("fifo", filepath.Join(base, "fifo-link")))

	return base, openTestRoot(t, base)
}

// foundDir is what dir of fifoTree is found to be when it is looked at by its
// name.
func foundDir(t *testing.T, root *os.Root) os.FileInfo {
	t.Helper()

	info, err := root.Lstat("dir")
	require.NoError(t, err)

	return info
}

func entryNames(entries []os.DirEntry) []string {
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}

	return names
}

func TestReadDir(t *testing.T) {
	t.Parallel()

	base, root := fifoTree(t)
	fifo := filepath.Join(base, "fifo")
	dir := foundDir(t, root)

	t.Run("a_directory", func(t *testing.T) {
		t.Parallel()

		for _, seen := range []os.FileInfo{nil, dir} {
			entries, err := ReadDir(root, "dir", seen)
			require.NoError(t, err)
			assert.Equal(t, []string{"a.txt", "b.txt", "sub"}, entryNames(entries), "sorted by name")
		}
	})

	t.Run("through_a_symlink", func(t *testing.T) {
		t.Parallel()

		entries, err := ReadDir(root, "link", dir)
		require.NoError(t, err)
		assert.Equal(t, []string{"a.txt", "b.txt", "sub"}, entryNames(entries))
	})

	t.Run("a_FIFO", func(t *testing.T) {
		t.Parallel()

		for _, name := range []string{"fifo", "fifo-link"} {
			for _, seen := range []os.FileInfo{nil, dir} {
				err := notWaitingOn(t, fifo, func() error {
					_, err := ReadDir(root, name, seen)

					return err
				})
				require.ErrorIs(t, err, syscall.ENOTDIR, name)
			}
		}
	})

	t.Run("another_directory_than_the_one_found", func(t *testing.T) {
		t.Parallel()

		entries, err := ReadDir(root, "dir/sub", dir)
		require.Error(t, err)
		assert.Contains(t, err.Error(), `directory "dir/sub" was replaced while it was being opened`)
		assert.Empty(t, entries)
	})

	t.Run("a_file", func(t *testing.T) {
		t.Parallel()

		_, err := ReadDir(root, "file", nil)
		require.ErrorIs(t, err, syscall.ENOTDIR)
	})
}

// WalkDir walks the way fs.WalkDir does: the same entries in the same order,
// the same errors, the same skips.
func TestWalkDir_WalksAsFSWalkDir(t *testing.T) {
	t.Parallel()

	_, root := fifoTree(t)

	skipAt := func(at string, skip error) func(string) error {
		return func(name string) error {
			if name == at {
				return skip
			}

			return nil
		}
	}

	tests := map[string]struct {
		start string
		skip  func(name string) error
	}{
		"the_tree":                        {start: "."},
		"through_a_symlink":               {start: "link"},
		"a_file":                          {start: "file"},
		"a_FIFO":                          {start: "fifo"},
		"nothing":                         {start: "absent"},
		"a_directory_skipped":             {start: ".", skip: skipAt("dir/sub", fs.SkipDir)},
		"the_rest_of_a_directory_skipped": {start: ".", skip: skipAt("dir/a.txt", fs.SkipDir)},
		"the_start_skipped":               {start: "dir", skip: skipAt("dir", fs.SkipDir)},
		"all_skipped":                     {start: ".", skip: skipAt("dir/b.txt", fs.SkipAll)},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			walk := func(walker func(fn fs.WalkDirFunc) error) ([]string, error) {
				var visited []string

				err := walker(func(name string, d fs.DirEntry, err error) error {
					visited = append(visited, fmt.Sprintf("%s dir=%t err=%t", name, d != nil && d.IsDir(), err != nil))

					if tt.skip != nil {
						return tt.skip(name)
					}

					return nil
				})

				return visited, err
			}

			want, wantErr := walk(func(fn fs.WalkDirFunc) error { return fs.WalkDir(root.FS(), tt.start, fn) })
			got, gotErr := walk(func(fn fs.WalkDirFunc) error { return WalkDir(root, tt.start, nil, fn) })

			assert.Equal(t, want, got)
			assert.Equal(t, wantErr, gotErr)
		})
	}
}

// The walk found a directory under the name, and something else stands there
// when the directory is read.
func TestWalkDir_ReadsTheDirectoryItFound(t *testing.T) {
	t.Parallel()

	base, root := fifoTree(t)
	fifo := filepath.Join(base, "fifo")
	dir := foundDir(t, root)

	type visit struct {
		name string
		err  error
	}

	record := func(visits *[]visit) fs.WalkDirFunc {
		return func(name string, _ fs.DirEntry, err error) error {
			*visits = append(*visits, visit{name: name, err: err})

			return nil
		}
	}

	t.Run("a_FIFO_below_the_start", func(t *testing.T) {
		t.Parallel()

		var visits []visit

		err := notWaitingOn(t, fifo, func() error {
			return walkDir(root, "fifo", fs.FileInfoToDirEntry(dir), 1, record(&visits))
		})
		require.NoError(t, err)

		require.Len(t, visits, 2, "once for the entry, once more with the error")
		assert.Equal(t, "fifo", visits[1].name)
		require.ErrorIs(t, visits[1].err, syscall.ENOTDIR)
	})

	t.Run("a_FIFO_at_the_start", func(t *testing.T) {
		t.Parallel()

		var visits []visit

		err := notWaitingOn(t, fifo, func() error {
			return WalkDir(root, "fifo", dir, record(&visits))
		})
		require.NoError(t, err)

		require.Len(t, visits, 2)
		require.ErrorIs(t, visits[1].err, syscall.ENOTDIR)
	})

	t.Run("another_directory", func(t *testing.T) {
		t.Parallel()

		var visits []visit

		require.NoError(t, walkDir(root, "dir/sub", fs.FileInfoToDirEntry(dir), 1, record(&visits)))

		require.Len(t, visits, 2, "nothing of the other directory is walked")
		require.Error(t, visits[1].err)
		assert.Contains(t, visits[1].err.Error(), "was replaced while it was being opened")
	})
}

func TestOpenRootIn(t *testing.T) {
	t.Parallel()

	base, root := fifoTree(t)
	fifo := filepath.Join(base, "fifo")
	dir := foundDir(t, root)

	for _, name := range []string{"dir", "link", "dir/", "./dir", "dir/sub/.."} {
		opened, err := openRootIn(root, name)
		require.NoError(t, err, name)

		info, err := opened.Stat(".")
		require.NoError(t, err)
		assert.True(t, os.SameFile(dir, info), "%s opens the directory", name)

		content, err := opened.ReadFile("a.txt")
		require.NoError(t, err)
		assert.Equal(t, "a", string(content))

		require.NoError(t, opened.Close())
	}

	opened, err := openRootIn(root, ".")
	require.NoError(t, err)
	t.Cleanup(func() { _ = opened.Close() })

	_, err = opened.Stat("dir/a.txt")
	require.NoError(t, err, "the root itself")

	for _, name := range []string{"fifo", "fifo-link"} {
		err = notWaitingOn(t, fifo, func() error {
			opened, err := openRootIn(root, name)
			if opened != nil {
				_ = opened.Close()
			}

			return err
		})
		require.ErrorIs(t, err, syscall.ENOTDIR, name)

		var pathErr *os.PathError
		require.ErrorAs(t, err, &pathErr)
		assert.Equal(t, name, pathErr.Path, "the error names the directory as it was asked for")
	}

	_, err = openRootIn(root, "file")
	require.ErrorIs(t, err, syscall.ENOTDIR)

	_, err = openRootIn(root, "absent")
	require.ErrorIs(t, err, os.ErrNotExist)

	_, err = openRootIn(root, "../outside")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "path escapes from parent")
}

func TestOpenRootAt(t *testing.T) {
	t.Parallel()

	base, root := fifoTree(t)
	fifo := filepath.Join(base, "fifo")
	dir := foundDir(t, root)

	for _, name := range []string{"dir", "link"} {
		opened, err := openRootAt(filepath.Join(base, name))
		require.NoError(t, err, name)

		info, err := opened.Stat(".")
		require.NoError(t, err)
		assert.True(t, os.SameFile(dir, info), "%s opens the directory", name)

		require.NoError(t, opened.Close())
	}

	for _, name := range []string{fifo, filepath.Join(base, "fifo-link")} {
		err := notWaitingOn(t, fifo, func() error {
			opened, err := openRootAt(name)
			if opened != nil {
				_ = opened.Close()
			}

			return err
		})
		require.ErrorIs(t, err, syscall.ENOTDIR, name)

		var pathErr *os.PathError
		require.ErrorAs(t, err, &pathErr)
		assert.Equal(t, name, pathErr.Path, "the error names the directory as it was asked for")
	}

	_, err := openRootAt(filepath.Join(base, "file"))
	require.ErrorIs(t, err, syscall.ENOTDIR)

	_, err = openRootAt(filepath.Join(base, "absent"))
	require.ErrorIs(t, err, os.ErrNotExist)
}

// The copy found a directory of the source under the name, and something else
// stands there when the directory is read.
func TestCopier_ReadsTheDirectoryItFound(t *testing.T) {
	t.Parallel()

	base, root := fifoTree(t)
	fifo := filepath.Join(base, "fifo")
	dir := foundDir(t, root)

	t.Run("a_FIFO", func(t *testing.T) {
		t.Parallel()

		dst := t.TempDir()
		c := &copier{srcRoot: root, dstRoot: openTestRoot(t, dst)}

		err := notWaitingOn(t, fifo, func() error {
			return c.dir("fifo", "copy", dir)
		})
		require.ErrorIs(t, err, syscall.ENOTDIR)
		assert.True(t, IsSourceError(err))
		assert.Equal(t, map[string]string{"./": ""}, treeFiles(t, filepath.Join(dst, "copy")))
	})

	t.Run("another_directory", func(t *testing.T) {
		t.Parallel()

		dst := t.TempDir()
		c := &copier{srcRoot: root, dstRoot: openTestRoot(t, dst)}

		err := c.dir("dir/sub", "copy", dir)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "was replaced while it was being opened")
		assert.True(t, IsSourceError(err))
		assert.Equal(t, map[string]string{"./": ""}, treeFiles(t, filepath.Join(dst, "copy")),
			"nothing of the other directory is copied")
	})

	t.Run("the_directory", func(t *testing.T) {
		t.Parallel()

		dst := t.TempDir()
		c := &copier{srcRoot: root, dstRoot: openTestRoot(t, dst)}

		require.NoError(t, c.dir("dir", "copy", dir))
		assert.Equal(t, map[string]string{
			"./": "", "a.txt": "a", "b.txt": "b", "sub/": "", "sub/c.txt": "c",
		}, treeFiles(t, filepath.Join(dst, "copy")))
	})
}

// A rename from one root into another opens the directory holding each name,
// and the tenant may have put a FIFO in its place.
func TestRenameAcross_AFIFOInPlaceOfTheDirectoryHoldingAName(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		src, dst string
	}{
		"of_the_source":      {src: "fifo/game.cfg", dst: "moved.cfg"},
		"of_the_destination": {src: "file", dst: "fifo/moved.cfg"},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			base, srcRoot := fifoTree(t)
			fifo := filepath.Join(base, "fifo")
			dstRoot := openTestRoot(t, base)

			err := notWaitingOn(t, fifo, func() error {
				return renameAcross(srcRoot, tt.src, dstRoot, tt.dst)
			})
			require.ErrorIs(t, err, syscall.ENOTDIR)

			content, err := os.ReadFile(filepath.Join(base, "file"))
			require.NoError(t, err)
			assert.Equal(t, "file", string(content), "nothing is moved")
		})
	}
}

// fifoServers is a work directory with game server a, holding the directory of
// game server inner, and game server b. The tenant of a has put a FIFO in place
// of the directory of inner. One more stands in place of servers/fifo, the
// directory of a game server as well.
func fifoServers(t *testing.T) string {
	t.Helper()

	workDir := t.TempDir()

	for name, content := range map[string]string{
		"servers/a/own.txt":    "own",
		"servers/b/secret.cfg": "rcon_password secret",
	} {
		p := filepath.Join(workDir, filepath.FromSlash(name))
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
		require.NoError(t, os.WriteFile(p, []byte(content), 0o644))
	}

	for _, name := range []string{"servers/a/inner", "servers/fifo"} {
		require.NoError(t, syscall.Mkfifo(filepath.Join(workDir, filepath.FromSlash(name)), 0o666))
	}

	return workDir
}

// A request is confined to the directories it is placed in, each opened as the
// root of what is done there. A FIFO in place of one would hold up every
// request confined to it, and whatever waits for that request to end.
func TestConfiner_Resolve_AFIFOInPlaceOfABoundary(t *testing.T) {
	t.Parallel()

	nested := serverDirs{"servers/a", "servers/a/inner", "servers/b"}

	tests := map[string]struct {
		opts []ConfineOption
		fifo string
	}{
		"the_request_root": {
			opts: []ConfineOption{WithRoot("servers/fifo")},
			fifo: "servers/fifo",
		},
		"the_request_root_a_game_server_directory": {
			opts: []ConfineOption{WithRoot("servers/fifo"), WithServerDirs(serverDirs{"servers/fifo", "servers/b"})},
			fifo: "servers/fifo",
		},
		"a_game_server_directory_inside_another_one": {
			opts: []ConfineOption{WithServerDirs(nested)},
			fifo: "servers/a/inner",
		},
		"the_request_root_inside_another_game_server_directory": {
			opts: []ConfineOption{WithRoot("servers/a/inner"), WithServerDirs(nested)},
			fifo: "servers/a/inner",
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			workDir := fifoServers(t)
			confiner := NewConfiner(workDir, tt.opts...)

			var got *Confined

			err := notWaitingOn(t, filepath.Join(workDir, filepath.FromSlash(tt.fifo)), func() error {
				var err error

				got, err = confiner.Resolve(tt.fifo+"/server.cfg", TargetEntry)

				return err
			})
			require.ErrorIs(t, err, syscall.ENOTDIR)
			assert.Contains(t, err.Error(), fmt.Sprintf("failed to open confinement directory %q", tt.fifo))
			assert.Nil(t, got)
		})
	}

	t.Run("the_other_game_servers_go_on", func(t *testing.T) {
		t.Parallel()

		workDir := fifoServers(t)

		for _, tt := range []struct {
			root, path, want string
		}{
			{root: "servers/a", path: "servers/a/own.txt", want: "own"},
			{root: "servers/b", path: "servers/b/secret.cfg", want: "rcon_password secret"},
		} {
			got, err := NewConfiner(workDir, WithRoot(tt.root), WithServerDirs(nested)).Resolve(tt.path, TargetEntry)
			require.NoError(t, err)

			content, err := got.Root.ReadFile(got.Rel)
			require.NoError(t, err)
			assert.Equal(t, tt.want, string(content))

			require.NoError(t, got.Close())
		}
	})
}

// The walk found a game server directory under the name, and a FIFO stands
// there when the walk crosses into it.
func TestPlacer_CrossRefusesAFIFOPutUnderTheName(t *testing.T) {
	t.Parallel()

	workDir := fifoServers(t)

	work, err := os.OpenRoot(workDir)
	require.NoError(t, err)

	boundary, err := work.Stat("servers/b")
	require.NoError(t, err)

	p := &placer{
		bounds: bounds{servers: []string{"servers/fifo"}},
		seen:   landmarks{servers: []os.FileInfo{boundary}},
		work:   work,
		root:   work,
		scope:  ".",
		at:     "servers/fifo",
	}

	t.Cleanup(func() {
		p.leave()

		_ = work.Close()
	})

	err = notWaitingOn(t, filepath.Join(workDir, "servers", "fifo"), func() error {
		return p.cross(boundary)
	})
	require.ErrorIs(t, err, syscall.ENOTDIR)
	assert.Contains(t, err.Error(), `failed to open confinement directory "servers/fifo"`)

	assert.Same(t, work, p.root, "the walk stays where it was")
	assert.Equal(t, "servers/fifo", p.at)
	assert.False(t, p.inServer)
}

// The directory of a game server is opened at its installation as the root
// everything done to it goes through. The tenant of the game server it stands
// in can put a FIFO in its place, before the directory is created and after.
func TestOpenDir_AFIFOInPlaceOfTheDirectory(t *testing.T) {
	t.Parallel()

	for mode, opts := range openDirModes("servers/a/inner") {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()

			workDir := fifoServers(t)

			var root *os.Root

			err := notWaitingOn(t, filepath.Join(workDir, "servers", "a", "inner"), func() error {
				var err error

				root, err = OpenDir(workDir, "servers/a/inner", 0o755, opts...)

				return err
			})
			require.ErrorIs(t, err, syscall.ENOTDIR)
			assert.Nil(t, root)
		})
	}
}

func TestOpenDir_AFIFOPutInPlaceOfTheDirectoryAsItIsCreated(t *testing.T) {
	t.Parallel()

	for mode, opts := range openDirModes("servers/a/fresh") {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()

			workDir := fifoServers(t)
			fifo := filepath.Join(workDir, "servers", "a", "fresh")

			var root *os.Root

			err := notWaitingOn(t, fifo, func() error {
				var err error

				root, err = openDir(workDir, "servers/a/fresh", opts, func(*os.Root, string) error {
					return syscall.Mkfifo(fifo, 0o666)
				})

				return err
			})
			require.ErrorIs(t, err, syscall.ENOTDIR)
			assert.Contains(t, err.Error(), `failed to open directory "servers/a/fresh"`)
			assert.Nil(t, root)
		})
	}
}
