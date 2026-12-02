//go:build linux

package fsutil

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// The tests here make trees of hundreds of thousands of entries and count the
// memory of the whole process: they do not run in parallel.

// nestedWideDirs makes depth directories one in the other in dir, named d, and
// wide names of 255 bytes in dir and in each of them.
func nestedWideDirs(t *testing.T, dir string, depth, wide int) {
	t.Helper()

	fd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	require.NoError(t, err)

	for level := 0; ; level++ {
		linkNames(t, fd, wide, longEntryName)

		if level == depth {
			break
		}

		require.NoError(t, unix.Mkdirat(fd, "d", 0o755))

		next, err := unix.Openat(fd, "d", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
		require.NoError(t, err)
		require.NoError(t, unix.Close(fd))

		fd = next
	}

	require.NoError(t, unix.Close(fd))
}

// The tenant can nest directories in the directory of its game server, each
// as wide as it likes. Removing the game server, or the tree through the file
// manager, reads every directory one name at a time: a tree 200 levels deep,
// each level of 1023 names of 255 bytes, goes holding a directory open on
// every level, with the buffer of 8 KiB it is read through, where
// os.Root.RemoveAll, which holds a batch of up to 1024 names on every level,
// took 60 MiB.
func TestRemoveAll_ADeepTreeOfWideLevelsIsReadANameAtATime(t *testing.T) {
	const depth, wide = 200, 1023

	for name, remove := range map[string]func(t *testing.T, workDir string) func() error{
		"remove_own_dir": func(t *testing.T, workDir string) func() error {
			t.Helper()

			root, err := OpenOwnDir(workDir, "servers/a")
			require.NoError(t, err)

			return func() error { return RemoveOwnDir(context.Background(), workDir, "servers/a", root) }
		},
		"remove_all": func(t *testing.T, workDir string) func() error {
			t.Helper()

			root := openNestedRoot(t, workDir)

			return func() error { return RemoveAll(context.Background(), root, "servers/a") }
		},
	} {
		t.Run(name, func(t *testing.T) {
			workDir := t.TempDir()
			serverDir := filepath.Join(workDir, "servers", "a")
			require.NoError(t, os.MkdirAll(serverDir, 0o750))

			nestedWideDirs(t, serverDir, depth, wide)

			removal := remove(t, workDir)

			var removeErr error

			peak := heapPeak(t, func() {
				removeErr = removal()
			})

			t.Logf("removing the tree took at most %d KiB", peak>>10)

			require.NoError(t, removeErr)
			assert.NoDirExists(t, serverDir)
			assert.Less(t, peak, int64(batchMemory))
		})
	}
}

// A copy whose destination turns out to lie in its source, reached through a
// link, is stopped where the copy meets it, and the destination it made is
// taken away. A process of the tenant can put a tree of its own into the
// destination meanwhile, as deep and as wide as it likes: it goes with the
// destination, a name at a time. 100 levels of 1023 names of 255 bytes took
// 30 MiB with os.Root.RemoveAll.
func TestCopyTree_ARefusedCopyTakesAwayATreePutIntoItsDestinationANameAtATime(t *testing.T) {
	const depth, wide = 100, 1023

	workDir := confineTree(t)
	require.NoError(t, os.WriteFile(filepath.Join(workDir, "servers", "a", "a.txt"), []byte("a"), 0o644))
	require.NoError(t, os.Symlink("servers/a/nested", filepath.Join(workDir, "shortcut")))

	tree := filepath.Join(workDir, "servers", "tree")
	require.NoError(t, os.Mkdir(tree, 0o755))
	nestedWideDirs(t, tree, depth, wide)

	clone := filepath.Join(workDir, "servers", "a", "nested", "clone")
	root := openNestedRoot(t, workDir)
	put := false

	var copyErr error

	// a.txt is copied first, before nested, where the copy meets clone.
	peak := heapPeak(t, func() {
		copyErr = CopyTree(root, "servers/a", root, "shortcut/clone", CopyOptions{written: func(string) {
			if !put {
				put = true

				require.NoError(t, os.Rename(tree, filepath.Join(clone, "tree")))
			}
		}})
	})

	t.Logf("taking the destination away took at most %d KiB", peak>>10)

	require.ErrorIs(t, copyErr, ErrCopyIntoItself)
	assert.True(t, put, "the tree was put into the destination")
	assert.NoDirExists(t, clone)
	assert.Less(t, peak, int64(batchMemory))
}
