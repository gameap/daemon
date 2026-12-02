//go:build linux || darwin

package fsutil

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// removalTree is confineTree with links out of the directory of game server a,
// a link into it and a FIFO in its directory sub.
func removalTree(t *testing.T) string {
	t.Helper()

	workDir := confineTree(t)
	serverDir := filepath.Join(workDir, "servers", "a")

	for name, target := range map[string]string{
		"b-link":         "../b",
		"sub/abs-link":   filepath.Join(workDir, "servers", "b"),
		"sub/up-link":    "../../b",
		"sub/inner-link": "../nested",
	} {
		require.NoError(t, os.Symlink(target, filepath.Join(serverDir, filepath.FromSlash(name))))
	}

	require.NoError(t, unix.Mkfifo(filepath.Join(serverDir, "sub", "fifo"), 0o600))

	return workDir
}

// RemoveAll removes what os.Root.RemoveAll removes, and refuses what it
// refuses: a symlink is removed as such, never followed, and a path that
// leads out of the root through one is refused. It refuses a name with ".."
// in it as well, which os.Root.RemoveAll would take up from where a symlink
// before it leads.
func TestRemoveAll(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		name    string
		wantErr string
		gone    []string
		kept    []string
	}{
		"a_tree_with_links_and_a_fifo": {name: "sub", gone: []string{"servers/a/sub"}},
		"a_file":                       {name: "own.txt", gone: []string{"servers/a/own.txt"}},
		"a_link_out_of_the_root":       {name: "b-link", gone: []string{"servers/a/b-link"}},
		"with_a_trailing_slash":        {name: "sub/", gone: []string{"servers/a/sub"}},
		"not_there":                    {name: "missing"},
		"below_what_is_not_there":      {name: "missing/below"},
		"the_root_itself":              {name: ".", wantErr: "invalid argument"},
		"the_root_by_a_name_below_it":  {name: "sub/..", wantErr: "invalid argument"},
		"the_parent_of_the_root":       {name: "..", wantErr: "invalid argument"},
		"through_a_link_out_of_it":     {name: "b-link/secret.cfg", wantErr: "path escapes from parent"},
		"up_from_a_directory":          {name: "sub/../own.txt", wantErr: "invalid argument", kept: []string{"servers/a/own.txt"}},
		"up_from_where_a_link_leads": {
			name: "sub/inner-link/../own.txt", wantErr: "invalid argument", kept: []string{"servers/a/own.txt"},
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			workDir := removalTree(t)
			root := openNestedRoot(t, filepath.Join(workDir, "servers", "a"))

			err := RemoveAll(context.Background(), root, tt.name)

			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
			} else {
				require.NoError(t, err)
			}

			for _, gone := range tt.gone {
				_, err := os.Lstat(filepath.Join(workDir, filepath.FromSlash(gone)))
				require.ErrorIs(t, err, os.ErrNotExist, gone)
			}

			for _, kept := range append([]string{"servers/b/secret.cfg", "servers/a/nested/deep.md"}, tt.kept...) {
				assert.FileExists(t, filepath.Join(workDir, filepath.FromSlash(kept)))
			}
		})
	}
}

// An entry the removal cannot take away is named by its path, relative to the
// root, and the removal ends there.
func TestRemoveAll_TellsTheEntryItCannotRemove(t *testing.T) {
	t.Parallel()

	if os.Geteuid() == 0 {
		t.Skip("root removes what the mode closes")
	}

	workDir := confineTree(t)
	closed := filepath.Join(workDir, "servers", "a", "sub", "closed")
	require.NoError(t, os.Mkdir(closed, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(closed, "kept"), nil, 0o644))
	require.NoError(t, os.Chmod(closed, 0o555))
	t.Cleanup(func() { _ = os.Chmod(closed, 0o755) })

	err := RemoveAll(context.Background(), openNestedRoot(t, filepath.Join(workDir, "servers")), "a/sub")

	require.Error(t, err)
	assert.Contains(t, err.Error(), `failed to remove "a/sub/closed/kept": permission denied`)
	assert.FileExists(t, filepath.Join(closed, "kept"))
}

// An empty directory goes even where the daemon may not open it, as with
// os.RemoveAll.
func TestRemoveAll_AnEmptyDirectoryThatCannotBeOpened(t *testing.T) {
	t.Parallel()

	workDir := confineTree(t)
	closed := filepath.Join(workDir, "servers", "a", "sub", "closed")
	require.NoError(t, os.Mkdir(closed, 0o000))
	t.Cleanup(func() { _ = os.Chmod(closed, 0o755) })

	require.NoError(t, RemoveAll(context.Background(), openNestedRoot(t, filepath.Join(workDir, "servers")), "a/sub"))
	assert.NoDirExists(t, filepath.Join(workDir, "servers", "a", "sub"))
}

// A directory the removal is at, put away and replaced by a symlink, is not
// followed: the link is removed, and what it leads to stays, as does the
// directory put away. The swap comes once unlinkat has refused the directory,
// before the removal looks at it, or once the removal has looked at it, before
// it opens it.
func TestTreeRemover_ADirectorySwappedForALinkIsNotFollowed(t *testing.T) {
	t.Parallel()

	for when, seam := range map[string]func(r *treeRemover, swap func(name string)){
		"once_refused":   func(r *treeRemover, swap func(string)) { r.refused = swap },
		"once_looked_at": func(r *treeRemover, swap func(string)) { r.lookedAt = swap },
	} {
		for name, target := range map[string]func(workDir string) string{
			"absolute": func(workDir string) string { return filepath.Join(workDir, "servers", "b") },
			"relative": func(string) string { return "../b" },
		} {
			t.Run(when+"/"+name, func(t *testing.T) {
				t.Parallel()

				workDir := confineTree(t)
				sub := filepath.Join(workDir, "servers", "a", "sub")
				putAway := filepath.Join(workDir, "servers", "put-away")

				swapped := false
				r := &treeRemover{}
				seam(r, func(name string) {
					if name != "sub" || swapped {
						return
					}

					swapped = true

					require.NoError(t, os.Rename(sub, putAway))
					require.NoError(t, os.Symlink(target(workDir), sub))
				})

				require.NoError(t, r.removeIn(context.Background(), openNestedRoot(t, workDir), "servers/a/sub"))

				assert.True(t, swapped)

				_, err := os.Lstat(sub)
				require.ErrorIs(t, err, os.ErrNotExist)
				assert.FileExists(t, filepath.Join(workDir, "servers", "b", "secret.cfg"))
				assert.FileExists(t, filepath.Join(putAway, "inner.txt"))
			})
		}
	}
}

// What is put into a directory while it is being emptied goes as well: the
// directory is listed anew until a listing finds nothing to take away, see
// maxListings.
func TestTreeRemover_WhatIsPutBackMeanwhileGoes(t *testing.T) {
	t.Parallel()

	workDir := confineTree(t)
	serverDir := filepath.Join(workDir, "servers", "a")

	for i := range 20 {
		require.NoError(t, os.MkdirAll(filepath.Join(serverDir, fmt.Sprintf("d%02d", i), "inside"), 0o755))
	}

	putBack := 0
	r := &treeRemover{lookedAt: func(string) {
		if putBack == 10 {
			return
		}

		putBack++

		require.NoError(t, os.WriteFile(filepath.Join(serverDir, fmt.Sprintf("back%02d", putBack)), nil, 0o644))
		require.NoError(t, os.Mkdir(filepath.Join(serverDir, fmt.Sprintf("dir-back%02d", putBack)), 0o755))
	}}

	require.NoError(t, r.emptyRoot(context.Background(), openNestedRoot(t, serverDir)))

	assert.Equal(t, 10, putBack)
	assert.Empty(t, readDirNames(t, serverDir))
}

// A directory as deep as the removal goes is moved up into the top directory
// of the removal and taken away from there: the removal opens none deeper,
// however deep the tree.
func TestTreeRemover_MovesUpWhatLiesTooDeep(t *testing.T) {
	t.Parallel()

	const maxDepth, levels = 4, 30

	for name, remove := range map[string]func(t *testing.T, r *treeRemover, workDir string) error{
		"removing_it": func(t *testing.T, r *treeRemover, workDir string) error {
			t.Helper()

			return r.removeIn(context.Background(), openNestedRoot(t, workDir), "servers/a")
		},
		"emptying_it": func(t *testing.T, r *treeRemover, workDir string) error {
			t.Helper()

			return r.emptyRoot(context.Background(), openNestedRoot(t, filepath.Join(workDir, "servers", "a")))
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			workDir := confineTree(t)
			serverDir := filepath.Join(workDir, "servers", "a")
			nestedDirs(t, serverDir, levels, "d")

			deepest, moved := 0, 0
			r := &treeRemover{maxDepth: maxDepth}
			r.lookedAt = func(name string) {
				deepest = max(deepest, len(r.names))

				if strings.HasPrefix(name, movedUpPrefix) {
					moved++
				}
			}

			require.NoError(t, remove(t, r, workDir))

			assert.Less(t, deepest, maxDepth, "no directory is opened as deep as the removal goes")
			assert.Positive(t, moved, "the directories that deep are moved up")
			assert.FileExists(t, filepath.Join(workDir, "servers", "b", "secret.cfg"))

			if name == "removing_it" {
				assert.NoDirExists(t, serverDir)
			} else {
				assert.Empty(t, readDirNames(t, serverDir))
			}
		})
	}
}

// removeServerA takes away the directory of game server a of confineTree with
// r.
func removeServerA(t *testing.T, r *treeRemover, workDir string) error {
	t.Helper()

	return r.removeIn(context.Background(), openNestedRoot(t, workDir), "servers/a")
}

// emptyServerA takes away what the directory of game server a of confineTree
// holds with r.
func emptyServerA(t *testing.T, r *treeRemover, workDir string) error {
	t.Helper()

	return r.emptyRoot(context.Background(), openNestedRoot(t, filepath.Join(workDir, "servers", "a")))
}

// A process of the tenant can put a name into a directory after every listing
// of it. The directory is listed no more than maxListings times in a row:
// removing it fails then, with what was put into it last, as
// os.Root.RemoveAll fails where it finds a directory filled again, and the
// top directory of a removal that only empties it is left with it.
func TestTreeRemover_ADirectoryFilledAfterEveryListing(t *testing.T) {
	t.Parallel()

	// most is how many names the test puts back at most: a removal that lists
	// a directory for as long as it takes something away ends after them.
	const most = 100

	tests := map[string]struct {
		// filled is the directory filled, relative to the work directory, and
		// listed the path a message of the removal tells it by.
		filled, listed string
		remove         func(t *testing.T, r *treeRemover, workDir string) error
		wantErr        string
	}{
		"below_the_top": {
			filled:  "servers/a/sub",
			listed:  "servers/a/sub",
			remove:  removeServerA,
			wantErr: `failed to remove "servers/a/sub": directory not empty`,
		},
		"the_top": {
			filled:  "servers/a",
			listed:  "servers/a",
			remove:  removeServerA,
			wantErr: `failed to remove "servers/a": directory not empty`,
		},
		"the_top_emptied": {
			filled: "servers/a",
			listed: ".",
			remove: emptyServerA,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			workDir := confineTree(t)
			filled := filepath.Join(workDir, filepath.FromSlash(tt.filled))

			listings := 0
			r := &treeRemover{listed: func(dir string) {
				if dir != tt.listed {
					return
				}

				listings++

				if listings <= most {
					require.NoError(t, os.WriteFile(filepath.Join(filled, fmt.Sprintf("back%03d", listings)), nil, 0o644))
				}
			}}

			err := tt.remove(t, r, workDir)

			if tt.wantErr == "" {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
			}

			assert.Equal(t, maxListings, listings)
			assert.Equal(t, []string{fmt.Sprintf("back%03d", maxListings)}, readDirNames(t, filled))
		})
	}
}

// What is moved up into the top directory goes, however many times the top
// directory has to be listed for it: a listing of the top directory that moved
// something up into it does not count toward maxListings.
func TestTreeRemover_TheTopIsListedForAsLongAsSomethingIsMovedUpIntoIt(t *testing.T) {
	t.Parallel()

	// chains is how many chains as deep as the removal goes the test puts into
	// the top directory, one after each of its first listings.
	const maxDepth, chains = 4, 3 * maxListings

	for name, tt := range map[string]struct {
		listed string
		remove func(t *testing.T, r *treeRemover, workDir string) error
	}{
		"removing_it": {listed: "servers/a", remove: removeServerA},
		"emptying_it": {listed: ".", remove: emptyServerA},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			workDir := confineTree(t)
			serverDir := filepath.Join(workDir, "servers", "a")

			listings, moved := 0, 0
			r := &treeRemover{maxDepth: maxDepth}
			r.listed = func(dir string) {
				if dir != tt.listed {
					return
				}

				listings++

				if listings <= chains {
					chain := filepath.Join(serverDir, fmt.Sprintf("chain%02d", listings))
					require.NoError(t, os.Mkdir(chain, 0o755))
					nestedDirs(t, chain, maxDepth, "d")
				}
			}
			r.lookedAt = func(name string) {
				if strings.HasPrefix(name, movedUpPrefix) {
					moved++
				}
			}

			require.NoError(t, tt.remove(t, r, workDir))

			assert.Greater(t, listings, chains, "the top directory is listed past every chain put into it")
			assert.Equal(t, chains, moved, "every chain is moved up from as deep as the removal goes")

			if name == "removing_it" {
				assert.NoDirExists(t, serverDir)
			} else {
				assert.Empty(t, readDirNames(t, serverDir))
			}
		})
	}
}

// makeImmutable makes the file name immutable, see setImmutable, and mutable
// again once the test is over. The test is skipped where it cannot be made so.
func makeImmutable(t *testing.T, name string) {
	t.Helper()

	if err := setImmutable(name, true); err != nil {
		t.Skipf("a file cannot be made immutable here: %v", err)
	}

	t.Cleanup(func() { _ = setImmutable(name, false) })
}

// A file that may not be unlinked, as an immutable one, is refused with EPERM,
// as macOS refuses a directory: it looks to the removal like a directory
// swapped for a file before it was looked at. It is unlinked anew no more than
// refusedRetries times, and the removal ends with the refusal.
func TestTreeRemover_AFileThatMayNotBeUnlinkedEndsTheRemoval(t *testing.T) {
	t.Parallel()

	workDir := confineTree(t)
	locked := filepath.Join(workDir, "servers", "a", "sub", "locked")
	require.NoError(t, os.WriteFile(locked, nil, 0o644))
	makeImmutable(t, locked)

	refusals := 0
	r := &treeRemover{refused: func(name string) {
		if name == "locked" {
			refusals++
		}
	}}

	err := r.removeIn(context.Background(), openNestedRoot(t, workDir), "servers/a/sub")

	require.Error(t, err)
	assert.Contains(t, err.Error(), `failed to remove "servers/a/sub/locked": operation not permitted`)
	assert.Equal(t, refusedRetries+1, refusals)
	assert.FileExists(t, locked)
}

// A directory can be swapped for a file that may not be unlinked once the
// removal has looked at it, and back once the removal has been refused the
// file, again and again. The entry is taken away anew no more than
// refusedRetries times, and the removal ends there: the directory holding it
// is not taken away anew for it.
func TestTreeRemover_ADirectorySwappedAgainAndAgainEndsTheRemoval(t *testing.T) {
	t.Parallel()

	// most is how many times the test swaps the directory at most: a removal
	// that takes an entry away anew for as long as it is swapped ends after
	// them.
	const most = 100

	for name, removed := range map[string]string{
		"the_top":       "servers/a/sub",
		"below_the_top": "servers/a",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			workDir := confineTree(t)
			sub := filepath.Join(workDir, "servers", "a", "sub")
			putAway := filepath.Join(workDir, "servers", "put-away")
			file := filepath.Join(workDir, "servers", "file")
			require.NoError(t, os.WriteFile(file, nil, 0o644))

			// The test is skipped where the file cannot be made immutable.
			makeImmutable(t, file)
			require.NoError(t, setImmutable(file, false))
			t.Cleanup(func() { _ = setImmutable(sub, false) })

			swaps, swapped := 0, false
			r := &treeRemover{}
			r.lookedAt = func(name string) {
				if name != "sub" || swaps == most {
					return
				}

				swaps++
				swapped = true

				require.NoError(t, os.Rename(sub, putAway))
				require.NoError(t, os.Rename(file, sub))
				require.NoError(t, setImmutable(sub, true))
			}
			r.refused = func(name string) {
				if name != "sub" || !swapped {
					return
				}

				swapped = false

				require.NoError(t, setImmutable(sub, false))
				require.NoError(t, os.Rename(sub, file))
				require.NoError(t, os.Rename(putAway, sub))
			}

			err := r.removeIn(context.Background(), openNestedRoot(t, workDir), removed)

			require.Error(t, err)
			assert.Equal(t, `failed to remove "servers/a/sub": the entry changed while it was being removed`, err.Error())
			assert.Equal(t, refusedRetries+1, swaps)
			assert.FileExists(t, filepath.Join(putAway, "inner.txt"))
		})
	}
}

// doneFrom returns a context that is done from the nth time its Err is asked
// on.
func doneFrom(t *testing.T, n int) context.Context {
	t.Helper()

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	return &countedContext{Context: ctx, cancel: cancel, n: n}
}

// countedContext is done from the nth time its Err is asked on.
type countedContext struct {
	context.Context

	cancel context.CancelFunc
	n      int
	asked  int
}

func (c *countedContext) Err() error {
	c.asked++
	if c.asked == c.n {
		c.cancel()
	}

	return c.Context.Err()
}

// Once ctx is done, the removal lists no directory and takes nothing out of
// one any more: it fails with the error of ctx, naming where it stopped, and
// what it has not reached yet stays. It asks ctx before every listing and
// before every entry it takes away.
func TestRemoveAll_StopsOnceTheContextIsDone(t *testing.T) {
	t.Parallel()

	const files = 5

	tests := map[string]struct {
		doneFrom int
		wantErr  string
		wantLeft int
	}{
		"before_the_first_listing": {
			doneFrom: 1,
			wantErr:  `the removal stopped at "servers/a/flat": context canceled`,
			wantLeft: files,
		},
		"before_the_second_entry": {
			doneFrom: 3,
			wantErr:  `the removal stopped at "servers/a/flat/f`,
			wantLeft: files - 1,
		},
		"before_the_second_listing": {
			doneFrom: files + 2,
			wantErr:  `the removal stopped at "servers/a/flat": context canceled`,
			wantLeft: 0,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			workDir := confineTree(t)
			flat := filepath.Join(workDir, "servers", "a", "flat")
			require.NoError(t, os.Mkdir(flat, 0o755))

			for i := range files {
				require.NoError(t, os.WriteFile(filepath.Join(flat, fmt.Sprintf("f%d", i)), nil, 0o644))
			}

			err := RemoveAll(doneFrom(t, tt.doneFrom), openNestedRoot(t, workDir), "servers/a/flat")

			require.ErrorIs(t, err, context.Canceled)
			assert.Contains(t, err.Error(), tt.wantErr)
			assert.DirExists(t, flat)
			assert.Len(t, readDirNames(t, flat), tt.wantLeft)
		})
	}
}

// A name that is no directory is removed whatever ctx says: there is nothing
// to list in it.
func TestRemoveAll_ANameThatIsNoDirectoryGoesOnceTheContextIsDone(t *testing.T) {
	t.Parallel()

	workDir := removalTree(t)
	root := openNestedRoot(t, workDir)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	for _, name := range []string{"servers/a/own.txt", "servers/a/b-link", "servers/a/sub/fifo"} {
		require.NoError(t, RemoveAll(ctx, root, name))

		_, err := os.Lstat(filepath.Join(workDir, filepath.FromSlash(name)))
		require.ErrorIs(t, err, os.ErrNotExist, name)
	}

	assert.FileExists(t, filepath.Join(workDir, "servers", "b", "secret.cfg"))
	assert.FileExists(t, filepath.Join(workDir, "servers", "a", "sub", "inner.txt"))
}

// The tests below change the descriptors the process may have open: they do
// not run in parallel.

// descriptorsPerLevel is how many descriptors a removal holds on every level
// it is down: the directory open, and on macOS the copy of it the os package
// lists it through.
func descriptorsPerLevel() int {
	if runtime.GOOS == "darwin" {
		return 2
	}

	return 1
}

// withDescriptorsLeft runs f with the process allowed n descriptors above the
// highest it has open.
func withDescriptorsLeft(t *testing.T, n int, f func()) {
	t.Helper()

	dir := "/dev/fd"
	if runtime.GOOS == "linux" {
		dir = "/proc/self/fd"
	}

	entries, err := os.ReadDir(dir)
	require.NoError(t, err)

	highest := 0

	for _, entry := range entries {
		fd, err := strconv.Atoi(entry.Name())
		require.NoError(t, err)

		highest = max(highest, fd)
	}

	var limit syscall.Rlimit
	require.NoError(t, syscall.Getrlimit(syscall.RLIMIT_NOFILE, &limit))

	lowered := limit
	lowered.Cur = uint64(highest + 1 + n)
	require.NoError(t, syscall.Setrlimit(syscall.RLIMIT_NOFILE, &lowered))

	defer func() { require.NoError(t, syscall.Setrlimit(syscall.RLIMIT_NOFILE, &limit)) }()

	f()
}

// A tenant can nest directories in the directory of its game server deeper
// than MaxTreeDepth. Removing the game server, or the tree through the file
// manager, goes no more than MaxTreeDepth levels down and holds no more than a
// directory open on each: the whole tree goes, with descriptors for no more
// levels left to the process.
func TestRemoveAll_AChainDeeperThanMaxTreeDepth(t *testing.T) {
	const levels = MaxTreeDepth + 200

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
			workDir := confineTree(t)
			serverDir := filepath.Join(workDir, "servers", "a")
			nestedDirs(t, serverDir, levels, "d")

			removal := remove(t, workDir)

			var err error

			withDescriptorsLeft(t, descriptorsPerLevel()*MaxTreeDepth+32, func() {
				err = removal()
			})

			require.NoError(t, err)
			assert.NoDirExists(t, serverDir)
			assert.FileExists(t, filepath.Join(workDir, "servers", "b", "secret.cfg"))
		})
	}
}
