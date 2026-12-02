//go:build linux || darwin

package fsutil

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// filesIn makes count empty files in dir, named by name for their number, and
// returns their names.
func filesIn(t *testing.T, dir string, count int, name func(i int) string) []string {
	t.Helper()

	fd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	require.NoError(t, err)

	defer unix.Close(fd)

	names := make([]string, 0, count)

	for i := range count {
		file, err := unix.Openat(fd, name(i), unix.O_CREAT|unix.O_EXCL|unix.O_WRONLY|unix.O_CLOEXEC, 0o644)
		require.NoError(t, err)
		require.NoError(t, unix.Close(file))

		names = append(names, name(i))
	}

	return names
}

// wideTree lays out a tree whose directories hold, with those that hold them,
// eight entries at most: a with three files, b with c, which has four, and x,
// and z, a file.
func wideTree(t *testing.T) string {
	t.Helper()

	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "b", "c"), 0o755))
	require.NoError(t, os.Mkdir(filepath.Join(dir, "a"), 0o755))
	filesIn(t, filepath.Join(dir, "a"), 3, func(i int) string { return fmt.Sprintf("a%d", i) })
	filesIn(t, filepath.Join(dir, "b", "c"), 4, func(i int) string { return fmt.Sprintf("c%d", i) })
	filesIn(t, filepath.Join(dir, "b"), 1, func(int) string { return "x" })
	filesIn(t, dir, 1, func(int) string { return "z" })

	return dir
}

const tooWide = "the tree is too wide: no directory is read whose entries, with those of the directories the walk is in, " +
	"are more than 100000"

// A directory is read a batch of entries at a time, and no further than the
// bound: one of more entries fails, rather than be read to its end.
func TestReadDir_NoFurtherThanTheBound(t *testing.T) {
	t.Parallel()

	const entries = 2*listBatch + 10

	dir := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(dir, "wide"), 0o755))

	names := filesIn(t, filepath.Join(dir, "wide"), entries, func(i int) string { return fmt.Sprintf("%05d", entries-i) })
	slices.Sort(names)

	root := openNestedRoot(t, dir)

	read, err := readDir(root, "wide", nil, entries)
	require.NoError(t, err)
	assert.Equal(t, names, entryNames(read), "every entry, sorted by name")

	read, err = readDir(root, "wide", nil, entries-1)
	require.ErrorIs(t, err, ErrTooWide)
	assert.Nil(t, read)
	assert.Equal(t, `directory "wide": `+tooWide, err.Error())

	read, err = ReadDir(root, "wide", nil)
	require.NoError(t, err)
	assert.Len(t, read, entries, "MaxListedEntries bounds ReadDir")
}

// Listings hold the entries of the directories a walk is in, and read a
// directory only within what is left of the bound.
func TestListings_ReadWithinWhatIsLeftOfTheBound(t *testing.T) {
	t.Parallel()

	root := openNestedRoot(t, wideTree(t))
	listings := Listings{max: 8}

	top, err := listings.Read(root, ".", nil)
	require.NoError(t, err)
	assert.Equal(t, []string{"a", "b", "z"}, entryNames(top))

	b, err := listings.Read(root, "b", nil)
	require.NoError(t, err)
	require.Len(t, b, 2)

	c, err := listings.Read(root, "b/c", nil)
	require.ErrorIs(t, err, ErrTooWide, "3 and 2 entries are held, and c has 4")
	assert.Nil(t, c)
	assert.Equal(t, `directory "b/c": `+tooWide, err.Error())

	listings.Release(b)

	c, err = listings.Read(root, "b/c", nil)
	require.NoError(t, err, "3 entries are held once those of b are let go")
	assert.Len(t, c, 4)

	listings.Release(c)
	listings.Release(top)
	assert.Zero(t, listings.held)
}

// A walk does not read a directory whose entries, with those of the
// directories it is in, are more than the bound: fn is told so with
// ErrTooWide, as for a directory nested too deep, and the walk goes on.
func TestWalkDir_ADirectoryPastTheBoundOfHeldEntries(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		bound      int
		wantFailed []string
		wantWalked []string
	}{
		"within_the_bound": {
			bound:      9,
			wantWalked: []string{".", "a", "a/a0", "a/a1", "a/a2", "b", "b/c", "b/c/c0", "b/c/c1", "b/c/c2", "b/c/c3", "b/x", "z"},
		},
		"past_the_bound": {
			bound:      8,
			wantFailed: []string{`directory "b/c": ` + tooWide},
			wantWalked: []string{".", "a", "a/a0", "a/a1", "a/a2", "b", "b/c", "b/x", "z"},
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			root := openNestedRoot(t, wideTree(t))
			start, err := root.Stat(".")
			require.NoError(t, err)

			var walked, failed []string

			walk := &dirWalk{root: root, listings: &Listings{max: tt.bound}, fn: func(name string, _ fs.DirEntry, err error) error {
				if err != nil {
					require.ErrorIs(t, err, ErrTooWide)

					failed = append(failed, err.Error())

					return nil
				}

				walked = append(walked, name)

				return nil
			}}

			require.NoError(t, walk.walk(".", fs.FileInfoToDirEntry(start), 0))

			assert.Equal(t, tt.wantWalked, walked)
			assert.Equal(t, tt.wantFailed, failed)
			assert.Zero(t, walk.listings.held, "every listing is let go")
		})
	}
}

// A copy holds the entries of the source directories it is in, and fails at a
// directory whose entries would take them past the bound.
func TestCopyTree_TheBoundOfHeldEntries(t *testing.T) {
	t.Parallel()

	t.Run("within_the_bound", func(t *testing.T) {
		t.Parallel()

		dst := t.TempDir()

		err := CopyTree(openNestedRoot(t, wideTree(t)), ".", openNestedRoot(t, dst), "copy", CopyOptions{maxListed: 9})
		require.NoError(t, err)
		assert.FileExists(t, filepath.Join(dst, "copy", "b", "c", "c3"))
	})

	t.Run("past_the_bound", func(t *testing.T) {
		t.Parallel()

		dst := t.TempDir()

		err := CopyTree(openNestedRoot(t, wideTree(t)), ".", openNestedRoot(t, dst), "copy", CopyOptions{maxListed: 8})

		require.ErrorIs(t, err, ErrTooWide)
		assert.True(t, IsSourceError(err), "the source is what cannot be copied")
		assert.Equal(t, `directory "b/c": `+tooWide, err.Error())
		assert.NoFileExists(t, filepath.Join(dst, "copy", "b", "c", "c0"))
	})
}
