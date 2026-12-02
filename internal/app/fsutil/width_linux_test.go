//go:build linux

package fsutil

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"runtime/metrics"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// The tests here make trees of hundreds of thousands of entries, which Linux
// makes in a second or two, and count the memory of the whole process: they
// do not run in parallel.

// heldEntriesMemory is about what MaxListedEntries entries read of directories
// take with names of 255 bytes, 530 bytes each, and some to spare: the bound
// the walks hold to whatever the tree.
const heldEntriesMemory = 96 << 20

// longEntryName returns a name of 255 bytes for the entry i.
func longEntryName(i int) string {
	prefix := fmt.Sprintf("f%07d-", i)

	return prefix + strings.Repeat("x", 255-len(prefix))
}

// linksPerFile is how many names linkNames gives a file: ext4 takes no more
// than 65000.
const linksPerFile = 60000

// linkNames makes count names in the directory open as dirfd, those name gives
// for 0 to count-1, hard links of empty files: they are made fast.
func linkNames(t *testing.T, dirfd, count int, name func(i int) string) {
	t.Helper()

	for i := range count {
		if i%linksPerFile == 0 {
			file, err := unix.Openat(dirfd, name(i), unix.O_CREAT|unix.O_EXCL|unix.O_WRONLY|unix.O_CLOEXEC, 0o644)
			require.NoError(t, err)
			require.NoError(t, unix.Close(file))

			continue
		}

		require.NoError(t, unix.Linkat(dirfd, name(i-i%linksPerFile), dirfd, name(i), 0))
	}
}

// liveHeap returns what the heap holds once what is no longer reachable is
// freed.
func liveHeap() int64 {
	runtime.GC()

	var stats runtime.MemStats
	runtime.ReadMemStats(&stats)

	return int64(stats.HeapAlloc) //nolint:gosec // a heap of the test is far below 8 EiB
}

// heapPeak runs f and returns the most the heap held meanwhile above what it
// held before, as sampled every millisecond. The collector runs once the heap
// has grown by a tenth, so what is sampled is about what f holds.
func heapPeak(t *testing.T, f func()) int64 {
	t.Helper()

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

// A directory of more entries than MaxListedEntries is not read to its end: a
// read of one of 300000, with names of 255 bytes, holds no more than the bound
// does, where all of them take 159 MB.
func TestReadDir_ADirectoryOfMoreEntriesThanTheBoundIsNotReadToItsEnd(t *testing.T) {
	const entries = 300_000

	dir := t.TempDir()
	require.NoError(t, os.Mkdir(dir+"/wide", 0o755))

	fd, err := unix.Open(dir+"/wide", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	require.NoError(t, err)
	linkNames(t, fd, entries, longEntryName)
	require.NoError(t, unix.Close(fd))

	root := openNestedRoot(t, dir)

	var (
		read    []os.DirEntry
		readErr error
	)

	peak := heapPeak(t, func() {
		read, readErr = ReadDir(root, "wide", nil)
	})

	t.Logf("reading the directory took at most %d MiB", peak>>20)

	require.ErrorIs(t, readErr, ErrTooWide)
	assert.Nil(t, read)
	assert.Less(t, peak, int64(heldEntriesMemory))
}

// The tenant can nest a tree as deep as the walk goes and fill every directory
// on the way. A walk holds the entries of every directory it is in: through
// 1023 of them with 400 entries each, names of 255 bytes, it held 217 MB, and
// a listing of that tree took 1 GiB. It holds no more than MaxListedEntries,
// and tells of the directory that would take it past them with ErrTooWide.
func TestWalkDir_HoldsNoMoreEntriesThanTheBound(t *testing.T) {
	const (
		levels   = MaxTreeDepth - 1
		perLevel = 400
	)

	dir := t.TempDir()

	fd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	require.NoError(t, err)

	// The directory d sorts before the files: the walk goes down first.
	for level := range levels {
		linkNames(t, fd, perLevel-1, func(i int) string { return longEntryName(level*perLevel + i) })
		require.NoError(t, unix.Mkdirat(fd, "d", 0o755))

		next, err := unix.Openat(fd, "d", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
		require.NoError(t, err)
		require.NoError(t, unix.Close(fd))

		fd = next
	}

	linkNames(t, fd, perLevel, func(i int) string { return longEntryName(levels*perLevel + i) })
	require.NoError(t, unix.Close(fd))

	root := openNestedRoot(t, dir)
	heapBefore := liveHeap()

	var (
		deepest int
		heap    int64
		failed  []string
	)

	err = WalkDir(root, ".", nil, func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			require.ErrorIs(t, err, ErrTooWide)

			failed = append(failed, err.Error())

			return nil
		}

		if depth := strings.Count(name, "/") + 1; entry.IsDir() && name != "." && depth > deepest {
			deepest = depth

			if depth%50 == 0 {
				heap = max(heap, liveHeap()-heapBefore)
			}
		}

		return nil
	})
	require.NoError(t, err)

	heap = max(heap, liveHeap()-heapBefore)
	t.Logf("the walk went %d levels down, and held %d MiB", deepest, heap>>20)

	// The directories down to the one 250 levels down hold 100000 entries.
	wantDeepest := MaxListedEntries / perLevel

	assert.Equal(t, wantDeepest, deepest)
	assert.Equal(t, []string{fmt.Sprintf(`directory "%s.../d (%d levels down)": %s`,
		strings.Repeat("d/", 64), wantDeepest, ErrTooWide)}, failed)
	assert.Less(t, heap, int64(heldEntriesMemory))
}

// batchMemory bounds what emptying a directory holds: the buffer of 8 KiB a
// directory is listed through on every level the removal is down, and the
// name of the entry it is in, and the collector lets a tenth of the heap pile
// up besides, more where it falls behind. A directory of 100000 names took
// 1 MiB, where reading all names took 29 MiB, and a tree 200 levels deep took
// 2.6 MiB, where os.Root.RemoveAll took 60 MiB.
const batchMemory = 8 << 20

// The tenant can put as many entries into the directory of its game server as
// its disk holds, and removing the game server, as a reinstallation does as
// well, empties it. The names are read as the listing goes, a buffer of them
// at a time: a directory of 100000 entries with names of 255 bytes is emptied
// holding no more than that buffer.
func TestRemoveOwnDir_AWideDirectoryIsReadABatchAtATime(t *testing.T) {
	const entries = 100_000

	workDir := t.TempDir()
	serverDir := filepath.Join(workDir, "servers", "wide")
	require.NoError(t, os.MkdirAll(serverDir, 0o750))

	fd, err := unix.Open(serverDir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	require.NoError(t, err)
	linkNames(t, fd, entries, longEntryName)
	require.NoError(t, unix.Close(fd))

	root, err := OpenOwnDir(workDir, "servers/wide")
	require.NoError(t, err)

	var removeErr error

	peak := heapPeak(t, func() {
		removeErr = RemoveOwnDir(context.Background(), workDir, "servers/wide", root)
	})

	t.Logf("emptying the directory took at most %d KiB", peak>>10)

	require.NoError(t, removeErr)
	assert.NoDirExists(t, serverDir)
	assert.Less(t, peak, int64(batchMemory))
}
