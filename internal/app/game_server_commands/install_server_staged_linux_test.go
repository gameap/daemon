//go:build linux

package gameservercommands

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

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// The test here makes a directory of a hundred thousand entries, which Linux
// makes in a second or two as hard links, and counts the memory of the whole
// process: it does not run in parallel.

// stagedBatchMemory bounds what looking for staged files holds: a batch of
// stagedListBatch names of 255 bytes takes 280 KiB, and the collector lets a
// tenth of the heap pile up besides, more where it falls behind. It took 1.2
// to 2.6 MiB, where reading all names took 27 MiB.
const stagedBatchMemory = 8 << 20

// The tenant can put as many entries into the server directory as its disk
// holds, and every file an installation stores, that is no archive, has the
// directory looked through for staged files left behind first. It is read a
// batch of names at a time: storing a file next to 100000 entries with names
// of 255 bytes holds no more than a batch of them.
func TestStoreFile_AWideServerDirectoryIsReadABatchAtATime(t *testing.T) {
	const (
		entries = 100_000
		// ext4 gives a file no more than 65000 names.
		namesPerFile = 60_000
	)

	dir := t.TempDir()

	dirfd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	require.NoError(t, err)

	name := func(i int) string {
		prefix := fmt.Sprintf("f%07d-", i)

		return prefix + strings.Repeat("x", 255-len(prefix))
	}

	for i := range entries {
		if i%namesPerFile == 0 {
			fd, err := unix.Openat(dirfd, name(i), unix.O_CREAT|unix.O_EXCL|unix.O_WRONLY|unix.O_CLOEXEC, 0o644)
			require.NoError(t, err)
			require.NoError(t, unix.Close(fd))

			continue
		}

		require.NoError(t, unix.Linkat(dirfd, name(i-i%namesPerFile), dirfd, name(i), 0))
	}

	require.NoError(t, unix.Close(dirfd))

	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = root.Close() })

	var storeErr error

	peak := heapPeakOf(func() {
		storeErr = storeFile(root, "server.cfg", strings.NewReader("hostname\n"), 0o640, nil)
	})

	t.Logf("storing the file took at most %d KiB", peak>>10)

	require.NoError(t, storeErr)
	assertInstalledFile(t, dir+"/server.cfg", "hostname\n", 0o640)
	assert.Less(t, peak, int64(stagedBatchMemory))
}

// heapPeakOf runs f and returns the most the heap held meanwhile above what it
// held before, as sampled every millisecond. The collector runs once the heap
// has grown by a tenth, so what is sampled is about what f holds.
func heapPeakOf(f func()) int64 {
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
