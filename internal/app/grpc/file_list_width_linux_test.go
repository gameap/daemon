//go:build linux

package grpc

import (
	"fmt"
	"os"
	"runtime"
	"runtime/debug"
	"runtime/metrics"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gameap/daemon/internal/app/fsutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// listingMemory is the most a listing holds: the entries of the directories
// the walk is in, 100000 of them, and what it answers with, 100000 entries
// whose paths take 64 MiB at most, with some to spare.
const listingMemory = 256 << 20

// heapPeak runs f and returns the most the heap held meanwhile above what it
// held before, as sampled every millisecond. The collector runs once the heap
// has grown by a tenth, so what is sampled is about what f holds.
func heapPeak(f func()) int64 {
	defer debug.SetGCPercent(debug.SetGCPercent(10))

	sample := []metrics.Sample{{Name: "/memory/classes/heap/objects:bytes"}}
	heap := func() int64 {
		metrics.Read(sample)

		return int64(sample[0].Value.Uint64()) //nolint:gosec // a heap of the test is far below 8 EiB
	}

	runtime.GC()
	before := heap()

	var peak atomic.Int64

	done := make(chan struct{})
	sampled := make(chan struct{})

	go func() {
		defer close(sampled)

		ticker := time.NewTicker(time.Millisecond)
		defer ticker.Stop()

		for {
			peak.Store(max(peak.Load(), heap()))

			select {
			case <-done:
				return
			case <-ticker.C:
			}
		}
	}()

	f()
	close(done)
	<-sampled

	return peak.Load() - before
}

// The tenant can nest its tree as deep as the walk goes and fill every
// directory on the way: a recursive listing of 1023 directories one in the
// other, with 400 names in each, took the daemon past 1 GiB. The listing
// fails once it is past what it holds or answers with, see listing, and has
// held no more than that.
//
// The tree is of 409200 entries, which Linux makes in a second or two, and
// the memory of the whole process is counted: the test does not run in
// parallel.
func TestListTree_AWideTreeAtTheDepthBound(t *testing.T) {
	const (
		levels   = fsutil.MaxTreeDepth - 1
		perLevel = 400
	)

	dir := t.TempDir()

	fd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	require.NoError(t, err)

	// The files sort before d: each level is listed before the walk goes down.
	for level := range levels + 1 {
		first := fmt.Sprintf("c%04d-%03d", level, 0)

		file, err := unix.Openat(fd, first, unix.O_CREAT|unix.O_EXCL|unix.O_WRONLY|unix.O_CLOEXEC, 0o644)
		require.NoError(t, err)
		require.NoError(t, unix.Close(file))

		for i := 1; i < perLevel-1; i++ {
			require.NoError(t, unix.Linkat(fd, first, fd, fmt.Sprintf("c%04d-%03d", level, i), 0))
		}

		if level == levels {
			break
		}

		require.NoError(t, unix.Mkdirat(fd, "d", 0o755))

		next, err := unix.Openat(fd, "d", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
		require.NoError(t, err)
		require.NoError(t, unix.Close(fd))

		fd = next
	}

	require.NoError(t, unix.Close(fd))

	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = root.Close() })

	start, err := root.Stat(".")
	require.NoError(t, err)

	var listErr error

	peak := heapPeak(func() {
		_, listErr = listTree(root, ".", start, "/", "")
	})

	t.Logf("the listing held at most %d MiB", peak>>20)

	require.Error(t, listErr)
	assert.ErrorIs(t, listErr, fsutil.ErrTooWide)
	assert.Less(t, peak, int64(listingMemory))
}

// linkFiles makes count names in the directory open as dirfd, named by name,
// hard links of empty files: they are made fast. ext4 takes no more than
// 65000 names of a file.
func linkFiles(t *testing.T, dirfd, count int, name func(i int) string) {
	t.Helper()

	const perFile = 60000

	for i := range count {
		if i%perFile == 0 {
			file, err := unix.Openat(dirfd, name(i), unix.O_CREAT|unix.O_EXCL|unix.O_WRONLY|unix.O_CLOEXEC, 0o644)
			require.NoError(t, err)
			require.NoError(t, unix.Close(file))

			continue
		}

		require.NoError(t, unix.Linkat(dirfd, name(i-i%perFile), dirfd, name(i), 0))
	}
}

// A tree of more entries than a listing answers with fails it, also where the
// walk holds few of them at a time: 260 directories side by side, with 400
// files in each.
func TestListTree_MoreEntriesThanAListingAnswersWith(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	for i := range 260 {
		sub := fmt.Sprintf("%s/d%03d", dir, i)
		require.NoError(t, os.Mkdir(sub, 0o755))

		fd, err := unix.Open(sub, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
		require.NoError(t, err)
		linkFiles(t, fd, 400, func(i int) string { return fmt.Sprintf("f%03d", i) })
		require.NoError(t, unix.Close(fd))
	}

	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = root.Close() })

	start, err := root.Stat(".")
	require.NoError(t, err)

	_, err = listTree(root, ".", start, "/", "")

	require.Error(t, err)
	assert.NotErrorIs(t, err, fsutil.ErrTooWide, "the walk holds 660 entries at most")
	assert.Regexp(t, `^the listing has more than 100000 entries, at "/d249/f\d{3}"$`, err.Error())
}

// A listing of one directory reads it whole, whatever the pattern of the
// request, before it picks what to answer with: a directory of more entries
// than fsutil.MaxListedEntries is not listed, also for a pattern one of them
// matches, and the listing fails with fsutil.ErrTooWide rather than with the
// bound of the entries it answers with, which only a listing of a tree meets.
func TestListFlat_ADirectoryWiderThanTheBoundIsNotListedWhateverThePattern(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	fd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	require.NoError(t, err)
	linkFiles(t, fd, fsutil.MaxListedEntries+1, func(i int) string { return fmt.Sprintf("f%06d", i) })
	require.NoError(t, unix.Close(fd))

	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = root.Close() })

	_, err = listFlat(root, ".", "/", "f000042")

	require.ErrorIs(t, err, fsutil.ErrTooWide)
	assert.Equal(t, `directory ".": `+fsutil.ErrTooWide.Error(), err.Error())
}

// The paths a listing answers with are those of the request: a directory 15
// levels down, with names of 255 bytes on the way, has a path of 3.8 KB, and
// a listing of 20000 files in it is past 64 MiB of them.
func TestListFlat_PathsLongerThanAListingAnswersWith(t *testing.T) {
	t.Parallel()

	long := strings.Repeat("n", 255)
	dir := t.TempDir()

	fd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	require.NoError(t, err)

	for range 15 {
		require.NoError(t, unix.Mkdirat(fd, long, 0o755))

		next, err := unix.Openat(fd, long, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
		require.NoError(t, err)
		require.NoError(t, unix.Close(fd))

		fd = next
	}

	linkFiles(t, fd, 20000, func(i int) string { return fmt.Sprintf("f%05d", i) })
	require.NoError(t, unix.Close(fd))

	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = root.Close() })

	rel := strings.TrimSuffix(strings.Repeat(long+"/", 15), "/")

	_, err = listFlat(root, rel, "/"+rel, "")

	// Each file takes 3853 bytes of the listing: 17417 of them fit.
	require.Error(t, err)
	assert.Equal(t, `the paths of the listing are longer than 64 MiB in all, at "/.../f17417 (16 levels down)"`, err.Error())
}
