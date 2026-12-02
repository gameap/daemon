//go:build linux || darwin

package osowner

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// The tests here change lookedAt, listNames and the descriptors the process may
// have open, and count the memory of the whole process: they do not run in
// parallel.

// boundedWalkMemory is the most memory a walk holds at maxWalkDepth levels
// down, with names of 255 bytes and a full batch of them listed on every level:
// on every level a directory open, with the buffer of 8 KiB the os package
// lists it through, a batch of names and the path of the entry, 20 KiB in all.
const boundedWalkMemory = maxWalkDepth * 20 << 10

// longName returns a name of 255 bytes, the longest the systems allow, that
// starts with prefix.
func longName(prefix string) string {
	return prefix + strings.Repeat("x", 255-len(prefix))
}

// levelName returns a name of 255 bytes for an entry level levels down, which
// levelOf reads back.
func levelName(level int, kind string) string {
	return longName(fmt.Sprintf("%04d-%s-", level, kind))
}

func levelOf(name string) int {
	level, err := strconv.Atoi(name[:4])
	if err != nil {
		return -1
	}

	return level
}

// dirChain makes depth directories below dir, each in the one before, named by
// name for their level, 1 for the first, and calls each with the descriptor of
// every one once it is made. It returns the descriptor of the last, open.
func dirChain(t *testing.T, dir string, depth int, name func(level int) string, each func(fd, level int)) int {
	t.Helper()

	fd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	require.NoError(t, err)

	for level := 1; level <= depth; level++ {
		child := name(level)
		require.NoError(t, unix.Mkdirat(fd, child, 0o755))

		next, err := unix.Openat(fd, child, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		require.NoError(t, err)
		require.NoError(t, unix.Close(fd))

		fd = next

		if each != nil {
			each(fd, level)
		}
	}

	return fd
}

// fileAt makes an empty file name in the directory at dirfd.
func fileAt(t *testing.T, dirfd int, name string) {
	t.Helper()

	fd, err := unix.Openat(dirfd, name, unix.O_CREAT|unix.O_EXCL|unix.O_WRONLY|unix.O_CLOEXEC, 0o644)
	require.NoError(t, err)
	require.NoError(t, unix.Close(fd))
}

func descriptorDir() string {
	if runtime.GOOS == "linux" {
		return "/proc/self/fd"
	}

	return "/dev/fd"
}

// openDescriptors counts the descriptors the process has open, and returns the
// highest of them.
func openDescriptors(t *testing.T) (count, highest int) {
	t.Helper()

	entries, err := os.ReadDir(descriptorDir())
	require.NoError(t, err)

	for _, entry := range entries {
		fd, err := strconv.Atoi(entry.Name())
		require.NoError(t, err)

		highest = max(highest, fd)
	}

	// One of them is the one the directory was read through.
	return len(entries) - 1, highest
}

// liveHeap returns what the heap holds once what is no longer reachable is
// freed.
func liveHeap() int64 {
	runtime.GC()

	var stats runtime.MemStats
	runtime.ReadMemStats(&stats)

	return int64(stats.HeapAlloc) //nolint:gosec // a heap of the test is far below 8 EiB
}

// descriptorsPerLevel is how many descriptors a walk holds open for each
// directory it lists: one, and on macOS one more, the copy of it the system
// lists the directory through, see fdopendir.
func descriptorsPerLevel() int {
	if runtime.GOOS == "darwin" {
		return 2
	}

	return 1
}

// failListing has the listing of every directory named dir fail with errno.
func failListing(t *testing.T, dir string, errno syscall.Errno) {
	t.Helper()

	listNames = func(f *os.File, n int) ([]string, error) {
		if f.Name() == dir {
			return nil, &os.PathError{Op: "readdirent", Path: f.Name(), Err: errno}
		}

		return f.Readdirnames(n)
	}

	t.Cleanup(func() { listNames = (*os.File).Readdirnames })
}

// withDescriptorsLeft runs walk with the process allowed n descriptors above
// the highest it has open, and no more.
func withDescriptorsLeft(t *testing.T, n int, walk func() (Report, error)) (Report, error) {
	t.Helper()

	var limit syscall.Rlimit
	require.NoError(t, syscall.Getrlimit(syscall.RLIMIT_NOFILE, &limit))

	_, highest := openDescriptors(t)

	lowered := limit
	lowered.Cur = uint64(highest + 1 + n) //nolint:gosec // a few descriptors above those open
	require.NoError(t, syscall.Setrlimit(syscall.RLIMIT_NOFILE, &lowered))

	restored := false
	restore := func() {
		if !restored {
			restored = true

			require.NoError(t, syscall.Setrlimit(syscall.RLIMIT_NOFILE, &limit))
		}
	}

	t.Cleanup(restore)
	defer restore()

	return walk()
}

// recordingVisit changes nothing and notes the name of every entry it visits.
func recordingVisit(visited *[]string) visitFunc {
	return func(_ int, _ *unix.Stat_t, name *walkedPath) (verdict, error) {
		*visited = append(*visited, name.String())

		return verdict{}, nil
	}
}

// A walk lists directories down to maxWalkDepth-1 levels below the one it
// starts from, and visits what they hold: a file maxWalkDepth levels down is
// visited, a directory there fails the walk. The error names it, by the names
// its path starts with and its depth, and no directory is visited: each of
// them holds it.
func TestWalkTree_TheDepthBound(t *testing.T) {
	sameName := func(int) string { return "d" }

	t.Run("a_file_on_the_last_level", func(t *testing.T) {
		tree := t.TempDir()
		bottom := dirChain(t, tree, maxWalkDepth-1, sameName, nil)
		fileAt(t, bottom, "f")
		require.NoError(t, unix.Close(bottom))

		var visited []string

		report, err := walkTree(openRoot(t, tree), recordingVisit(&visited))
		require.NoError(t, err)

		assert.Zero(t, report.Count)
		assert.Len(t, visited, maxWalkDepth+1, "the top, the directories and the file")
	})

	t.Run("a_directory_on_the_last_level", func(t *testing.T) {
		tree := t.TempDir()
		require.NoError(t, unix.Close(dirChain(t, tree, maxWalkDepth, sameName, nil)))

		var visited []string

		_, err := walkTree(openRoot(t, tree), recordingVisit(&visited))
		require.ErrorIs(t, err, errTooDeep)

		assert.Equal(t,
			fmt.Sprintf(`directory "%s.../d (%d levels down)": %s`, strings.Repeat("d/", 64), maxWalkDepth, errTooDeep),
			err.Error(),
		)
		assert.Equal(t, "the tree is nested too deep: no directory 1024 levels down is listed", errTooDeep.Error())
		assert.Empty(t, visited, "every directory holds the one nested too deep")
	})
}

// The tenant can nest its tree as deep as it likes, with names as long as the
// system allows, and fill every directory. A walk holds the directory of every
// level it is down open, through one descriptor, two on macOS, with a batch of
// names: at the depth bound, with names of 255 bytes and a full batch on
// every level, it holds no more than boundedWalkMemory, where the paths of the
// entries it is in alone take 128 MiB. A chain three times as deep fails the
// walk at the bound.
func TestWalkTree_DescriptorsAndMemoryAtTheDepthBound(t *testing.T) {
	tree := t.TempDir()

	siblings := func(fd, level int) {
		for i := range walkListBatch - 1 {
			fileAt(t, fd, levelName(level, fmt.Sprintf("f%02d", i)))
		}
	}

	top, err := unix.Open(tree, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	require.NoError(t, err)
	siblings(top, 1)
	require.NoError(t, unix.Close(top))

	bottom := dirChain(t, tree, 3*maxWalkDepth, func(level int) string { return levelName(level, "d") },
		func(fd, level int) {
			if level < maxWalkDepth {
				siblings(fd, level+1)
			}
		})
	require.NoError(t, unix.Close(bottom))

	root := openRoot(t, tree)
	descriptorsBefore, _ := openDescriptors(t)
	heapBefore := liveHeap()

	var (
		deepest     int
		descriptors int
		heap        int64
	)

	lookedAt = func(child string) {
		level := levelOf(child)
		if level <= deepest {
			return
		}

		deepest = level

		if level == maxWalkDepth {
			descriptors, _ = openDescriptors(t)
			heap = liveHeap()
		}
	}
	t.Cleanup(func() { lookedAt = nil })

	_, err = walkTree(root, func(_ int, _ *unix.Stat_t, _ *walkedPath) (verdict, error) {
		return verdict{}, nil
	})

	require.ErrorIs(t, err, errTooDeep)
	assert.Contains(t, err.Error(), fmt.Sprintf(`.../%s (%d levels down)"`, levelName(maxWalkDepth, "d"), maxWalkDepth))
	assert.Equal(t, maxWalkDepth, deepest, "nothing deeper is looked at")

	held := descriptors - descriptorsBefore
	t.Logf("at the depth bound: %d descriptors, %d KiB", held, (heap-heapBefore)>>10)

	assert.LessOrEqual(t, held, descriptorsPerLevel()*maxWalkDepth)
	assert.GreaterOrEqual(t, held, maxWalkDepth, "the walk holds every level open")
	assert.Less(t, heap-heapBefore, int64(boundedWalkMemory))
}

// A directory may hold any number of entries. A walk lists walkListBatch names
// of it at a time: what it holds in the middle of a directory of 20000 entries
// with names of 255 bytes does not grow with them, where their names alone
// take 5 MiB.
func TestWalkTree_ADirectoryOfManyEntriesIsListedInBatches(t *testing.T) {
	const entries = 20000

	tree := t.TempDir()

	dirfd, err := unix.Open(tree, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	require.NoError(t, err)

	for i := range entries {
		fileAt(t, dirfd, longName(fmt.Sprintf("%05d-", i)))
	}

	require.NoError(t, unix.Close(dirfd))

	root := openRoot(t, tree)
	heapBefore := liveHeap()

	var (
		looked int
		heap   int64
	)

	lookedAt = func(string) {
		if looked++; looked == entries/2 {
			heap = liveHeap()
		}
	}
	t.Cleanup(func() { lookedAt = nil })

	visited := 0

	report, err := walkTree(root, func(_ int, _ *unix.Stat_t, _ *walkedPath) (verdict, error) {
		visited++

		return verdict{}, nil
	})
	require.NoError(t, err)

	assert.Zero(t, report.Count)
	assert.Equal(t, entries+1, visited)

	t.Logf("in the middle of the directory: %d KiB", (heap-heapBefore)>>10)
	assert.Less(t, heap-heapBefore, int64(256<<10))
}

// The tenant can give a file any number of names, and every one is left alone.
// A walk counts them, and names the first MaxReported.
func TestGroupShareTree_ReportsTheFirstEntriesAndCountsThemAll(t *testing.T) {
	const names = 1000

	tree := t.TempDir()
	file := filepath.Join(tree, "file")
	require.NoError(t, os.WriteFile(file, nil, 0o644))

	for i := range names - 1 {
		require.NoError(t, os.Link(file, filepath.Join(tree, fmt.Sprintf("link%03d", i))))
	}

	report, err := groupShareTree(openRoot(t, tree), os.Getgid())
	require.NoError(t, err)

	assert.Equal(t, names, report.Count)
	require.Len(t, report.Skipped, MaxReported)

	for _, entry := range report.Skipped {
		assert.Equal(t, reasonHardLinked, entry.Reason, entry.Name)
	}
}

// sharingVisit changes the mode of every entry it visits as groupShareTree
// does, and leaves the group as it is: a user that is not root shares nothing
// with another group.
func sharingVisit(fd int, st *unix.Stat_t, _ *walkedPath) (verdict, error) {
	if st.Mode&unix.S_IFMT != unix.S_IFDIR {
		return verdict{}, nil
	}

	return verdict{}, unix.Fchmod(fd, modeOf(st)&0o7777|unix.S_ISGID|0o070)
}

// An entry a walk cannot open ends the walk with an error, rather than have
// the directory that holds it handed over with what lies in it unchecked. No
// directory that holds it is changed.
func TestWalkTree_AnEntryThatCannotBeOpenedFailsTheWalk(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root opens any directory")
	}

	tree := t.TempDir()
	closed := filepath.Join(tree, "a", "b")
	require.NoError(t, os.MkdirAll(filepath.Join(closed, "c"), 0o755))
	require.NoError(t, os.Chmod(closed, 0))
	t.Cleanup(func() { _ = os.Chmod(closed, 0o755) })

	before := ownershipOf(t, tree)

	_, err := walkTree(openRoot(t, tree), sharingVisit)

	require.ErrorIs(t, err, unix.EACCES)
	assert.Contains(t, err.Error(), `failed to open "a/b"`)
	assert.Equal(t, before, ownershipOf(t, tree))
	assert.Equal(t, os.ModeDir|0o755, ownershipOf(t, filepath.Join(tree, "a")).mode)
}

// A directory a walk cannot list ends it with an error as well, whatever the
// listing failed with.
func TestWalkTree_ADirectoryThatCannotBeListedFailsTheWalk(t *testing.T) {
	tree := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(tree, "a", "b", "c"), 0o755))
	failListing(t, "b", syscall.EACCES)

	before := ownershipOf(t, tree)

	_, err := walkTree(openRoot(t, tree), sharingVisit)

	require.ErrorIs(t, err, syscall.EACCES)
	assert.Contains(t, err.Error(), `failed to list "a/b"`)
	assert.Equal(t, before, ownershipOf(t, tree))

	for _, dir := range []string{"a", "a/b", "a/b/c"} {
		assert.Equal(t, os.ModeDir|0o755, ownershipOf(t, filepath.Join(tree, dir)).mode, dir)
	}
}

// Every user of the group can write to a tree that is shared with it, and
// could keep the whole tree from being shared with a directory nested too
// deep, one the share cannot list or one it cannot open. The share leaves
// such an entry as it is, with all that lies in it, names it in its report and
// shares the rest of the tree: the directories that hold it, and what it meets
// after it. A directory whose listing fails at once has nothing of it shared;
// for one whose listing fails later on, see
// TestGroupShareTree_ADirectoryListedInPart.
func TestGroupShareTree_GoesOnPastWhatItCannotGoThrough(t *testing.T) {
	// The modes are told by their permissions: macOS drops the setgid bit a
	// user that is not root sets on a directory of a group it is not in.
	shared := os.FileMode(0o775)
	kept := os.FileMode(0o755)

	// stopped is what the share cannot go through, below the directory a, the
	// directories in it, and those that hold it below a. They are looked at
	// through descriptors opened before the share: the path of one deep down
	// is longer than macOS takes, and one the share cannot open is one the
	// test cannot open either.
	type stopped struct {
		dir             *os.File
		inside, holders []*os.File
	}

	tests := map[string]struct {
		stop       func(t *testing.T, a string) stopped
		wantName   string
		wantReason string
	}{
		"a_directory_nested_too_deep": {
			// a is one level down: the directory maxWalkDepth levels down is
			// the last of a chain of maxWalkDepth-1 below it.
			stop: func(t *testing.T, a string) stopped {
				t.Helper()

				var holders []*os.File

				bottom := dirChain(t, a, maxWalkDepth-1, func(int) string { return "d" }, func(fd, level int) {
					if level == 1 || level == maxWalkDepth-2 {
						holders = append(holders, heldDir(t, fd, "d"))
					}
				})

				deepest := heldDir(t, bottom, "d")
				require.NoError(t, unix.Close(bottom))
				require.NoError(t, unix.Mkdirat(int(deepest.Fd()), "below", 0o755))

				below, err := unix.Openat(int(deepest.Fd()), "below", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
				require.NoError(t, err)

				inside := heldDir(t, below, "below")
				require.NoError(t, unix.Close(below))

				return stopped{dir: deepest, inside: []*os.File{inside}, holders: holders}
			},
			wantName:   fmt.Sprintf("a/%s.../d (%d levels down)", strings.Repeat("d/", 63), maxWalkDepth),
			wantReason: errTooDeep.Error(),
		},
		"a_directory_that_cannot_be_listed": {
			stop: func(t *testing.T, a string) stopped {
				t.Helper()

				b := filepath.Join(a, "b")
				require.NoError(t, os.MkdirAll(filepath.Join(b, "c"), 0o755))
				failListing(t, "b", syscall.EACCES)

				return stopped{dir: openDir(t, b), inside: []*os.File{openDir(t, filepath.Join(b, "c"))}}
			},
			wantName:   "a/b",
			wantReason: "it could not be listed to its end: readdirent b: permission denied",
		},
		"an_entry_that_cannot_be_opened": {
			stop: func(t *testing.T, a string) stopped {
				t.Helper()

				if os.Geteuid() == 0 {
					t.Skip("root opens any directory")
				}

				b := filepath.Join(a, "b")
				require.NoError(t, os.MkdirAll(filepath.Join(b, "c"), 0o755))

				held := openDir(t, b)
				require.NoError(t, os.Chmod(b, 0))
				t.Cleanup(func() { _ = os.Chmod(b, 0o755) })

				return stopped{dir: held}
			},
			wantName:   "a/b",
			wantReason: "it could not be opened: permission denied",
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			tree := t.TempDir()
			require.NoError(t, os.Chmod(tree, 0o755))

			a := filepath.Join(tree, "a")
			require.NoError(t, os.Mkdir(a, 0o755))

			for _, dir := range []string{"0-before", "z-after"} {
				require.NoError(t, os.Mkdir(filepath.Join(a, dir), 0o755))
				require.NoError(t, os.Mkdir(filepath.Join(tree, dir), 0o755))
			}

			stop := tt.stop(t, a)
			stopBefore := ownershipOfFile(t, stop.dir)

			report, err := groupShareTree(openRoot(t, tree), os.Getgid())
			require.NoError(t, err)

			assert.Equal(t, 1, report.Count)
			assert.Equal(t, []Skipped{{Name: tt.wantName, Reason: tt.wantReason}}, report.Skipped)

			assert.Equal(t, stopBefore, ownershipOfFile(t, stop.dir), "what the share cannot go through is left as it is")

			for _, dir := range stop.inside {
				assert.Equal(t, kept, ownershipOfFile(t, dir).mode.Perm(), "and so is what lies in it: %s", dir.Name())
			}

			for _, dir := range stop.holders {
				assert.Equal(t, shared, ownershipOfFile(t, dir).mode.Perm(), "the directories that hold it are shared")
			}

			for _, dir := range []string{".", "a", "a/0-before", "a/z-after", "0-before", "z-after"} {
				assert.Equal(t, shared, ownershipOf(t, filepath.Join(tree, dir)).mode.Perm(), "the rest is shared: %s", dir)
			}
		})
	}
}

// The share lists a directory a batch of names at a time, and goes through
// each batch before it lists the next. A directory whose listing fails after a
// batch is left as it is, with what it had not listed yet: the batch listed
// before has been shared by then, with what lies in it.
func TestGroupShareTree_ADirectoryListedInPart(t *testing.T) {
	shared := os.FileMode(0o775)
	kept := os.FileMode(0o755)
	entries := walkListBatch + 8

	tree := t.TempDir()
	require.NoError(t, os.Chmod(tree, 0o755))

	b := filepath.Join(tree, "a", "b")

	for i := range entries {
		require.NoError(t, os.MkdirAll(filepath.Join(b, fmt.Sprintf("d%02d", i), "inside"), 0o755))
	}

	var listed []string

	listNames = func(f *os.File, n int) ([]string, error) {
		if f.Name() != "b" {
			return f.Readdirnames(n)
		}

		if listed != nil {
			return nil, &os.PathError{Op: "readdirent", Path: f.Name(), Err: syscall.EIO}
		}

		names, err := f.Readdirnames(n)
		listed = append([]string{}, names...)

		return names, err
	}
	t.Cleanup(func() { listNames = (*os.File).Readdirnames })

	report, err := groupShareTree(openRoot(t, tree), os.Getgid())
	require.NoError(t, err)

	require.Len(t, listed, walkListBatch)
	assert.Equal(t, 1, report.Count)
	assert.Equal(t, []Skipped{{
		Name: "a/b", Reason: "it could not be listed to its end: readdirent b: " + syscall.EIO.Error(),
	}}, report.Skipped)

	assert.Equal(t, kept, ownershipOf(t, b).mode.Perm(), "the directory is left as it is")

	for i := range entries {
		name := fmt.Sprintf("d%02d", i)

		want := kept
		if slices.Contains(listed, name) {
			want = shared
		}

		assert.Equal(t, want, ownershipOf(t, filepath.Join(b, name)).mode.Perm(), name)
		assert.Equal(t, want, ownershipOf(t, filepath.Join(b, name, "inside")).mode.Perm(), name+"/inside")
	}

	for _, dir := range []string{".", "a"} {
		assert.Equal(t, shared, ownershipOf(t, filepath.Join(tree, dir)).mode.Perm(), "the rest is shared: %s", dir)
	}
}

// The share goes on past a directory below the top that it cannot list to its
// end, but not past the top itself: a steamcmd directory the share cannot list
// to its end fails the share, and the installation with it. The batch listed
// before has been shared by then, with what lies in it, and stays shared.
func TestGroupShareTree_TheTopListedInPartFailsTheShare(t *testing.T) {
	shared := os.FileMode(0o775)
	kept := os.FileMode(0o755)
	entries := walkListBatch + 8

	tree := t.TempDir()
	require.NoError(t, os.Chmod(tree, 0o755))

	for i := range entries {
		require.NoError(t, os.MkdirAll(filepath.Join(tree, fmt.Sprintf("d%02d", i), "inside"), 0o755))
	}

	var listed []string

	listNames = func(f *os.File, n int) ([]string, error) {
		if filepath.Base(f.Name()) != "." {
			return f.Readdirnames(n)
		}

		if listed != nil {
			return nil, &os.PathError{Op: "readdirent", Path: f.Name(), Err: syscall.EIO}
		}

		names, err := f.Readdirnames(n)
		listed = append([]string{}, names...)

		return names, err
	}
	t.Cleanup(func() { listNames = (*os.File).Readdirnames })

	_, err := groupShareTree(openRoot(t, tree), os.Getgid())

	require.Error(t, err)
	assert.Contains(t, err.Error(), `failed to list ".": readdirent`)
	require.Len(t, listed, walkListBatch)

	for i := range entries {
		name := fmt.Sprintf("d%02d", i)

		want := kept
		if slices.Contains(listed, name) {
			want = shared
		}

		assert.Equal(t, want, ownershipOf(t, filepath.Join(tree, name)).mode.Perm(), name)
		assert.Equal(t, want, ownershipOf(t, filepath.Join(tree, name, "inside")).mode.Perm(), name+"/inside")
	}

	assert.Equal(t, kept, ownershipOf(t, tree).mode.Perm(), "the top is left as it is")
}

// An entry replaced between the look at it and the open is no entry a walk
// cannot open: only whoever can write to the directory holding it can replace
// it, and nothing that stands under its name now is changed. It is left as it
// is and reported, and the walk goes on with the rest of the tree: a symlink
// to a directory of the node put in place of a directory or of a file is not
// followed. The open of the one fails with ENOTDIR, of the other with ELOOP.
func TestWalkTree_AnEntryReplacedSinceItWasLookedAtIsLeftAsItIs(t *testing.T) {
	tests := map[string]func(t *testing.T, a string){
		"a_directory_swapped_for_a_symlink": func(t *testing.T, a string) {
			t.Helper()
			require.NoError(t, os.MkdirAll(filepath.Join(a, "inside"), 0o755))
		},
		"a_file_swapped_for_a_symlink": func(t *testing.T, a string) {
			t.Helper()
			require.NoError(t, os.WriteFile(a, []byte("cfg"), 0o644))
		},
	}

	for name, create := range tests {
		t.Run(name, func(t *testing.T) {
			base := t.TempDir()
			node := filepath.Join(base, "node")
			tree := filepath.Join(base, "tree")

			require.NoError(t, os.Mkdir(node, 0o755))
			require.NoError(t, os.MkdirAll(filepath.Join(tree, "z"), 0o755))
			create(t, filepath.Join(tree, "a"))

			lookedAt = func(child string) {
				if child != "a" {
					return
				}

				require.NoError(t, os.Rename(filepath.Join(tree, "a"), filepath.Join(base, "moved")))
				require.NoError(t, os.Symlink(node, filepath.Join(tree, "a")))
			}
			t.Cleanup(func() { lookedAt = nil })

			var visited []string

			report, err := walkTree(openRoot(t, tree), recordingVisit(&visited))
			require.NoError(t, err)

			assert.Equal(t, 1, report.Count)
			assert.Equal(t, []Skipped{{Name: "a", Reason: reasonReplaced}}, report.Skipped)
			assert.Equal(t, []string{"z", "."}, visited, "nothing under the name, or where it leads, is visited")
		})
	}
}

// heldDir returns the directory open as fd open once more, as a file the test
// closes once it is done.
func heldDir(t *testing.T, fd int, name string) *os.File {
	t.Helper()

	dup, err := unix.Dup(fd)
	require.NoError(t, err)

	dir := os.NewFile(uintptr(dup), name)
	t.Cleanup(func() { _ = dir.Close() })

	return dir
}

// openDir opens the directory name, as a file the test closes once it is done.
func openDir(t *testing.T, name string) *os.File {
	t.Helper()

	dir, err := os.Open(name)
	require.NoError(t, err)
	t.Cleanup(func() { _ = dir.Close() })

	return dir
}

// ownershipOfFile is ownershipOf for the entry open as f.
func ownershipOfFile(t *testing.T, f *os.File) ownership {
	t.Helper()

	info, err := f.Stat()
	require.NoError(t, err)

	stat, ok := info.Sys().(*syscall.Stat_t)
	require.True(t, ok)

	return ownership{uid: int(stat.Uid), gid: int(stat.Gid), mode: info.Mode()}
}

// A walk that runs out of descriptors ends with an error, and has visited no
// directory that holds what it could not open.
func TestWalkTree_RunningOutOfDescriptorsFailsTheWalk(t *testing.T) {
	tree := t.TempDir()
	require.NoError(t, unix.Close(dirChain(t, tree, 300, func(int) string { return "d" }, nil)))
	root := openRoot(t, tree)

	var visited []string

	_, err := withDescriptorsLeft(t, 16, func() (Report, error) {
		return walkTree(root, recordingVisit(&visited))
	})

	require.ErrorIs(t, err, unix.EMFILE)
	// macOS lists a directory through a copy of its descriptor, which may be
	// the one too many.
	assert.Regexp(t, `^failed to (open|list) "d/d/`, err.Error())
	assert.Empty(t, visited)
}

// runsAs reports whether the command name with args succeeds as uid.
func runsAs(t *testing.T, uid int, name string, args ...string) bool {
	t.Helper()

	cmd := exec.Command(name, args...)
	cmd.Dir = "/"
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{
		Uid: uint32(uid), Gid: uint32(uid), //nolint:gosec // the id of the test owner
	}}

	return cmd.Run() == nil
}

// A server directory locked to root holds a set-user-ID file of root's, which
// the user the tree goes to cannot get at while the directory is root's. Where
// the hand-over fails, on a directory nested too deep, on one it cannot list or
// on running out of descriptors, the locked directory and every directory on
// the way to what it failed at stay root's, with their modes: the file stays
// out of reach of that user.
func TestChownTreeAsRoot_ALockedDirectoryStaysLockedWhereTheWalkFails(t *testing.T) {
	requireRoot(t)

	numbered := func(level int) string { return "d" + strconv.Itoa(level) }

	tests := map[string]struct {
		depth int
		// name names the directories of the chain, numbered unless the path
		// to the deepest would be longer than the system takes.
		name func(level int) string
		fail func(t *testing.T, root *os.Root) (Report, error)
		want error
	}{
		"nested_too_deep": {
			depth: maxWalkDepth,
			name:  func(int) string { return "d" },
			want:  errTooDeep,
		},
		"a_directory_not_listed": {
			depth: 8,
			name:  numbered,
			fail: func(t *testing.T, root *os.Root) (Report, error) {
				t.Helper()
				failListing(t, "d5", syscall.EACCES)

				return chownTree(root, testOwner, testOwner, Handover{})
			},
			want: syscall.EACCES,
		},
		"out_of_descriptors": {
			depth: 300,
			name:  numbered,
			fail: func(t *testing.T, root *os.Root) (Report, error) {
				t.Helper()

				return withDescriptorsLeft(t, 16, func() (Report, error) {
					return chownTree(root, testOwner, testOwner, Handover{})
				})
			},
			want: unix.EMFILE,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			tree := filepath.Join(t.TempDir(), "server")
			require.NoError(t, os.Mkdir(tree, 0o700))

			var chain []string

			bottom := dirChain(t, tree, tt.depth, tt.name, func(_, level int) {
				parent := tree
				if len(chain) > 0 {
					parent = chain[len(chain)-1]
				}

				chain = append(chain, filepath.Join(parent, tt.name(level)))
			})
			require.NoError(t, unix.Close(bottom))

			su := filepath.Join(chain[len(chain)-1], "su")
			privilegedFile(t, su, 0, 0o755|os.ModeSetuid)

			fail := tt.fail
			if fail == nil {
				fail = func(_ *testing.T, root *os.Root) (Report, error) {
					return chownTree(root, testOwner, testOwner, Handover{})
				}
			}

			_, err := fail(t, openRoot(t, tree))
			require.ErrorIs(t, err, tt.want)

			assert.Equal(t, ownership{uid: 0, gid: 0, mode: os.ModeDir | 0o700}, ownershipOf(t, tree))

			for _, dir := range chain {
				require.Equal(t, ownership{uid: 0, gid: 0, mode: os.ModeDir | 0o755}, ownershipOf(t, dir), dir)
			}

			assert.Equal(t, ownership{uid: 0, gid: 0, mode: 0o755 | os.ModeSetuid}, ownershipOf(t, su))
			assert.True(t, runsAs(t, testOwner, "/bin/sh", "-c", `test -e /`), "the user runs a command")
			assert.False(t, runsAs(t, testOwner, "/bin/sh", "-c", `test -e "$1"`, "sh", su),
				"the user cannot get at the file")
		})
	}
}

// Entries not to stay are taken away once their directory has been listed to
// the end: on some file systems a listing that goes on past a name taken away
// skips others, and what it skipped would go to the user with the directory,
// unchecked.
func TestChownTreeAsRoot_EntriesAreRemovedOnceTheirDirectoryIsListed(t *testing.T) {
	requireRoot(t)

	const files = 3 * walkListBatch

	tree := t.TempDir()
	locked := filepath.Join(tree, "locked")
	require.NoError(t, os.Mkdir(locked, 0o700))

	for i := range files {
		privilegedFile(t, filepath.Join(locked, fmt.Sprintf("su%03d", i)), 0, 0o755|os.ModeSetuid)
	}

	var left []int

	listNames = func(f *os.File, n int) ([]string, error) {
		if f.Name() == "locked" {
			entries, err := os.ReadDir(locked)
			require.NoError(t, err)

			left = append(left, len(entries))
		}

		return f.Readdirnames(n)
	}
	t.Cleanup(func() { listNames = (*os.File).Readdirnames })

	report, err := chownTree(openRoot(t, tree), testOwner, testOwner, Handover{})
	require.NoError(t, err)

	assert.GreaterOrEqual(t, len(left), files/walkListBatch+1)
	assert.Equal(t, slices.Repeat([]int{files}, len(left)), left, "nothing is taken away while it is listed")
	assert.Equal(t, files, report.Count)
	assert.Len(t, report.Skipped, MaxReported)

	entries, err := os.ReadDir(locked)
	require.NoError(t, err)
	assert.Empty(t, entries)
	assert.Equal(t, testOwner, ownershipOf(t, locked).uid)
}

// A walk keeps no more than maxPendingRemovals entries to take away. One more
// fails it before anything is taken away, and the directory stays root's.
func TestChownTreeAsRoot_TooManyEntriesToRemoveFailTheWalk(t *testing.T) {
	requireRoot(t)

	tree := t.TempDir()
	locked := filepath.Join(tree, "locked")
	require.NoError(t, os.Mkdir(locked, 0o700))

	for i := range maxPendingRemovals + 1 {
		privilegedFile(t, filepath.Join(locked, fmt.Sprintf("su%03d", i)), 0, 0o755|os.ModeSetuid)
	}

	_, err := chownTree(openRoot(t, tree), testOwner, testOwner, Handover{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), fmt.Sprintf("%d other entries in the directories that hold it wait to be removed",
		maxPendingRemovals))

	entries, err := os.ReadDir(locked)
	require.NoError(t, err)
	assert.Len(t, entries, maxPendingRemovals+1)
	assert.Equal(t, ownership{uid: 0, gid: 0, mode: os.ModeDir | 0o700}, ownershipOf(t, locked))
}

// A path is spelled out as it is up to maxReportedPath bytes. A longer one is
// told by the names it starts with, as many as fit in half of that, its own
// name and its depth.
func TestWalkedPath_String(t *testing.T) {
	top := &walkedPath{name: "."}
	assert.Equal(t, ".", top.String())
	assert.Equal(t, "cstrike/cfg/server.cfg", top.child("cstrike").child("cfg").child("server.cfg").String())

	first := top.child(strings.Repeat("a", 200))
	assert.Equal(t, strings.Repeat("a", 200)+"/"+strings.Repeat("b", 55),
		first.child(strings.Repeat("b", 55)).String(), "256 bytes are spelled out")
	assert.Equal(t, ".../"+strings.Repeat("b", 56)+" (2 levels down)",
		first.child(strings.Repeat("b", 56)).String(), "a first name longer than 127 bytes is not told")

	name := strings.Repeat("a", 60)

	long := top
	for range 5 {
		long = long.child(name)
	}

	assert.Equal(t, name+"/"+name+"/.../"+name+" (5 levels down)", long.String())
}
