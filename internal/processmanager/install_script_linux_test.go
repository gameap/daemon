//go:build linux

package processmanager

import (
	"context"
	"fmt"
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

// The test here makes a tree of a hundred thousand entries, which Linux makes
// in a second as hard links, and counts the memory of the whole process: it
// does not run in parallel.

// legacyScriptTreeMemory bounds what taking away a tree under the name of the
// installation script of earlier daemons holds: an open directory and the
// buffer of 8 KiB it is listed through on every level, and what the collector
// lets pile up besides. 100 levels of 1023 names of 255 bytes took about
// 2 MiB, where os.Root.RemoveAll took 30 MiB.
const legacyScriptTreeMemory = 8 << 20

// wideNestedDirs makes depth directories one in the other in dir, named d, and
// wide hard links of names of 255 bytes in dir and in each of them.
func wideNestedDirs(t *testing.T, dir string, depth, wide int) {
	t.Helper()

	fd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	require.NoError(t, err)

	baseDir := t.TempDir()
	links := 0

	var base string

	for level := 0; ; level++ {
		for range wide {
			// ext4 gives a file no more than 65000 names.
			if links%60000 == 0 {
				base = filepath.Join(baseDir, fmt.Sprintf("base%d", links))
				require.NoError(t, os.WriteFile(base, nil, 0o644))
			}

			prefix := fmt.Sprintf("f%07d-", links)
			require.NoError(t, unix.Linkat(unix.AT_FDCWD, base, fd, prefix+strings.Repeat("x", 255-len(prefix)), 0))

			links++
		}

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

// A container installation first takes away what stands under the name of
// the installation script of earlier daemons, which the tenant can make a
// tree as deep and as wide as it likes: the tree goes a name at a time.
func TestRemoveLegacyInstallScript_TakesADeepTreeOfWideLevelsAwayANameAtATime(t *testing.T) {
	const depth, wide = 100, 1023

	stand := givenInstallScriptStand(t)
	require.NoError(t, os.Mkdir(stand.script(), 0o755))
	wideNestedDirs(t, stand.script(), depth, wide)

	var removeErr error

	peak := heapPeak(func() {
		removeErr = removeLegacyInstallScript(context.Background(), stand.root)
	})

	t.Logf("taking the tree away took at most %d KiB", peak>>10)

	require.NoError(t, removeErr)
	assert.NoDirExists(t, stand.script())
	stand.assertOutsideUntouched(t)
	assert.Less(t, peak, int64(legacyScriptTreeMemory))
}
