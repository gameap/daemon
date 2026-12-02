//go:build linux || darwin

package fsutil

import (
	"io/fs"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// nestedDirs makes count directories named name in dir, each in the one made
// before, and a file f in the last. It goes by descriptors: the path of the
// last is longer than the system takes.
func nestedDirs(t *testing.T, dir string, count int, name string) {
	t.Helper()

	fd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	require.NoError(t, err)

	for range count {
		require.NoError(t, unix.Mkdirat(fd, name, 0o755))

		next, err := unix.Openat(fd, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
		require.NoError(t, err)
		require.NoError(t, unix.Close(fd))

		fd = next
	}

	file, err := unix.Openat(fd, "f", unix.O_CREAT|unix.O_WRONLY|unix.O_CLOEXEC, 0o644)
	require.NoError(t, err)
	require.NoError(t, unix.Close(file))
	require.NoError(t, unix.Close(fd))
}

// nestedLevels counts how many directories named name stand in dir, each in
// the one before, and reports whether a file f is in the last of them.
func nestedLevels(t *testing.T, dir, name string) (levels int, file bool) {
	t.Helper()

	fd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	require.NoError(t, err)

	for {
		next, err := unix.Openat(fd, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
		if err != nil {
			break
		}

		require.NoError(t, unix.Close(fd))

		fd = next
		levels++
	}

	var st unix.Stat_t
	file = unix.Fstatat(fd, "f", &st, unix.AT_SYMLINK_NOFOLLOW) == nil
	require.NoError(t, unix.Close(fd))

	return levels, file
}

func openNestedRoot(t *testing.T, dir string) *os.Root {
	t.Helper()

	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = root.Close() })

	return root
}

func TestWalkDir_TheDepthBound(t *testing.T) {
	t.Parallel()

	t.Run("a_file_at_the_bound", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		nestedDirs(t, dir, MaxTreeDepth-1, "d")

		var visited []string

		err := WalkDir(openNestedRoot(t, dir), ".", nil, func(name string, _ fs.DirEntry, err error) error {
			require.NoError(t, err)

			visited = append(visited, name)

			return nil
		})

		require.NoError(t, err)
		require.Len(t, visited, MaxTreeDepth+1)
		assert.Equal(t, strings.Repeat("d/", MaxTreeDepth-1)+"f", visited[MaxTreeDepth])
	})

	t.Run("a_directory_at_the_bound", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		nestedDirs(t, dir, MaxTreeDepth+5, "d")

		var visited, failed []string

		err := WalkDir(openNestedRoot(t, dir), ".", nil, func(name string, _ fs.DirEntry, err error) error {
			if err != nil {
				require.ErrorIs(t, err, ErrTooDeep)

				failed = append(failed, err.Error())

				return nil
			}

			visited = append(visited, name)

			return nil
		})

		require.NoError(t, err)
		require.Len(t, visited, MaxTreeDepth+1, "the directory 1024 levels down is seen, and nothing in it")
		assert.Equal(t, []string{
			`directory "` + strings.Repeat("d/", 64) + `.../d (1024 levels down)": ` +
				`the tree is nested too deep: no directory 1024 levels below where the walk starts, ` +
				`or with a path longer than 4096 bytes, is read`,
		}, failed)
	})

	t.Run("a_directory_with_a_path_longer_than_the_bound", func(t *testing.T) {
		t.Parallel()

		long := strings.Repeat("n", 255)
		dir := t.TempDir()
		nestedDirs(t, dir, 20, long)

		var visited, failed []string

		err := WalkDir(openNestedRoot(t, dir), ".", nil, func(name string, _ fs.DirEntry, err error) error {
			if err != nil {
				require.ErrorIs(t, err, ErrTooDeep)

				failed = append(failed, err.Error())

				return nil
			}

			visited = append(visited, name)

			return nil
		})

		require.NoError(t, err)
		require.Len(t, visited, 18, "the directories with paths of up to 4096 bytes are read, 16 levels of them")
		assert.Len(t, visited[16], 16*256-1)
		require.Len(t, failed, 1)
		assert.Contains(t, failed[0], `directory ".../`+long+` (17 levels down)"`)
	})

	t.Run("counted_from_where_the_walk_starts", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		require.NoError(t, os.MkdirAll(dir+"/a/b", 0o755))
		nestedDirs(t, dir+"/a/b", MaxTreeDepth-1, "d")

		count := 0

		err := WalkDir(openNestedRoot(t, dir), "a/b", nil, func(_ string, _ fs.DirEntry, err error) error {
			require.NoError(t, err)

			count++

			return nil
		})

		require.NoError(t, err)
		assert.Equal(t, MaxTreeDepth+1, count)
	})

	t.Run("told_as_counted_from_where_the_walk_starts", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		require.NoError(t, os.MkdirAll(dir+"/a/b", 0o755))
		nestedDirs(t, dir+"/a/b", MaxTreeDepth+1, "d")

		var failed []string

		err := WalkDir(openNestedRoot(t, dir), "a/b", nil, func(_ string, _ fs.DirEntry, err error) error {
			if err != nil {
				failed = append(failed, err.Error())
			}

			return nil
		})

		require.NoError(t, err)
		assert.Equal(t, []string{
			`directory "a/b/` + strings.Repeat("d/", 62) + `.../d (1024 levels down)": ` +
				`the tree is nested too deep: no directory 1024 levels below where the walk starts, ` +
				`or with a path longer than 4096 bytes, is read`,
		}, failed)
	})
}

func TestCopyTree_TheDepthBoundIsToldFromTheSource(t *testing.T) {
	t.Parallel()

	src, dst := t.TempDir(), t.TempDir()
	require.NoError(t, os.MkdirAll(src+"/maps/x", 0o755))
	nestedDirs(t, src+"/maps/x", MaxTreeDepth+1, "d")

	err := CopyTree(openNestedRoot(t, src), "maps/x", openNestedRoot(t, dst), "copy", CopyOptions{})

	require.ErrorIs(t, err, ErrTooDeep)
	assert.Contains(t, err.Error(), `directory "maps/x/d/d/`)
	assert.Contains(t, err.Error(), `.../d (1024 levels down)": `)
}

func TestCopyTree_TheDepthBound(t *testing.T) {
	t.Parallel()

	t.Run("a_file_at_the_bound_is_copied", func(t *testing.T) {
		t.Parallel()

		src, dst := t.TempDir(), t.TempDir()
		nestedDirs(t, src, MaxTreeDepth-1, "d")

		err := CopyTree(openNestedRoot(t, src), ".", openNestedRoot(t, dst), "copy", CopyOptions{})

		require.NoError(t, err)

		levels, file := nestedLevels(t, dst+"/copy", "d")
		assert.Equal(t, MaxTreeDepth-1, levels)
		assert.True(t, file)
	})

	t.Run("a_directory_at_the_bound_fails_the_copy", func(t *testing.T) {
		t.Parallel()

		src, dst := t.TempDir(), t.TempDir()
		nestedDirs(t, src, MaxTreeDepth+5, "d")

		err := CopyTree(openNestedRoot(t, src), ".", openNestedRoot(t, dst), "copy", CopyOptions{})

		require.ErrorIs(t, err, ErrTooDeep)
		assert.True(t, IsSourceError(err), "the source is what cannot be copied")
		assert.Equal(t,
			`directory "`+strings.Repeat("d/", 64)+`.../d (1024 levels down)": `+
				`the tree is nested too deep: no directory 1024 levels below where the walk starts, `+
				`or with a path longer than 4096 bytes, is read`,
			err.Error(),
		)

		levels, file := nestedLevels(t, dst+"/copy", "d")
		assert.Equal(t, MaxTreeDepth-1, levels, "the copy stops above the directory 1024 levels down")
		assert.False(t, file)
	})
}

func TestCopyTree_ThePathBound(t *testing.T) {
	t.Parallel()

	long := strings.Repeat("n", 255)
	src, dst := t.TempDir(), t.TempDir()
	nestedDirs(t, src, 20, long)

	err := CopyTree(openNestedRoot(t, src), ".", openNestedRoot(t, dst), "copy", CopyOptions{})

	require.ErrorIs(t, err, ErrTooDeep)
	assert.True(t, IsSourceError(err))
	assert.Contains(t, err.Error(), `directory ".../`+long+` (16 levels down)"`,
		"the path of its copy, copy/ and 16 names of 255 bytes, is longer than 4096 bytes")

	levels, file := nestedLevels(t, dst+"/copy", long)
	assert.Equal(t, 15, levels)
	assert.False(t, file)
}

func TestShortPath(t *testing.T) {
	t.Parallel()

	long := strings.Repeat("n", 255)

	tests := []struct {
		name string
		path string
		want string
	}{
		{"short", "a/b/c", "a/b/c"},
		{"at_the_limit", strings.Repeat("x", 200) + "/" + strings.Repeat("y", 55), strings.Repeat("x", 200) + "/" + strings.Repeat("y", 55)},
		{
			"over_the_limit",
			strings.Repeat("x", 200) + "/" + strings.Repeat("y", 56),
			".../" + strings.Repeat("y", 56) + " (2 levels down)",
		},
		{
			"long_names",
			strings.Repeat(long+"/", 1023) + long,
			".../" + long + " (1024 levels down)",
		},
		{
			"the_names_at_the_start_that_fit",
			strings.Repeat(strings.Repeat("a", 60)+"/", 5) + "z",
			strings.Repeat(strings.Repeat("a", 60)+"/", 2) + ".../z (6 levels down)",
		},
		{
			"a_leading_slash_is_no_level",
			"/" + strings.Repeat(strings.Repeat("a", 60)+"/", 5) + "z",
			"/" + strings.Repeat(strings.Repeat("a", 60)+"/", 2) + ".../z (6 levels down)",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			assert.Equal(t, tt.want, ShortPath(tt.path))
		})
	}
}
