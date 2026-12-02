//go:build linux || darwin

package grpc

import (
	"os"
	"testing"

	"github.com/gameap/daemon/internal/app/fsutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// givenNestedDirs makes count directories named d in dir, each in the one made
// before, and a file f in the last, by descriptors.
func givenNestedDirs(t *testing.T, dir string, count int) {
	t.Helper()

	fd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	require.NoError(t, err)

	for range count {
		require.NoError(t, unix.Mkdirat(fd, "d", 0o755))

		next, err := unix.Openat(fd, "d", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
		require.NoError(t, err)
		require.NoError(t, unix.Close(fd))

		fd = next
	}

	file, err := unix.Openat(fd, "f", unix.O_CREAT|unix.O_WRONLY|unix.O_CLOEXEC, 0o644)
	require.NoError(t, err)
	require.NoError(t, unix.Close(file))
	require.NoError(t, unix.Close(fd))
}

func TestListTree_TheDepthBound(t *testing.T) {
	t.Parallel()

	list := func(t *testing.T, dir string) ([]string, error) {
		t.Helper()

		root, err := os.OpenRoot(dir)
		require.NoError(t, err)
		t.Cleanup(func() { _ = root.Close() })

		start, err := root.Stat(".")
		require.NoError(t, err)

		files, err := listTree(root, ".", start, "/", "")

		names := make([]string, 0, len(files))
		for _, file := range files {
			names = append(names, file.GetName())
		}

		return names, err
	}

	t.Run("a_file_at_the_bound_is_listed", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		givenNestedDirs(t, dir, fsutil.MaxTreeDepth-1)

		names, err := list(t, dir)

		require.NoError(t, err)
		assert.Len(t, names, fsutil.MaxTreeDepth)
	})

	t.Run("a_directory_at_the_bound_fails_the_listing", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		givenNestedDirs(t, dir, fsutil.MaxTreeDepth+5)

		_, err := list(t, dir)

		require.ErrorIs(t, err, fsutil.ErrTooDeep, "the listing does not end there as if nothing were below")
		assert.Contains(t, err.Error(), ".../d (1024 levels down)")
	})
}
