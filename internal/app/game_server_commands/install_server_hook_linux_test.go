//go:build linux

package gameservercommands

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gameap/daemon/internal/app/domain"
	"github.com/gameap/daemon/internal/app/fsutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// The test here makes a tree of a hundred thousand entries, which Linux makes
// in a second as hard links, and counts the memory of the whole process: it
// does not run in parallel.

// hookTreeMemory bounds what taking away a tree under the name of the after
// install script holds: an open directory and the buffer of 8 KiB it is listed
// through on every level, and what the collector lets pile up besides. 100
// levels of 1023 names of 255 bytes took about 2 MiB, where os.Root.RemoveAll
// took 31 MiB.
const hookTreeMemory = 8 << 20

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

// Every update takes away what stands under the name of the after install
// script, which the tenant can make a tree as deep and as wide as it likes:
// the tree goes a name at a time.
func TestUpdater_TakesATreeUnderTheAfterInstallScriptNameAwayANameAtATime(t *testing.T) {
	const depth, wide = 100, 1023

	stand := givenInstallStand(t)
	tree := filepath.Join(stand.serverDir, domain.AfterInstallScriptName)
	require.NoError(t, os.Mkdir(tree, 0o755))
	wideNestedDirs(t, tree, depth, wide)

	root, err := fsutil.OpenDir(stand.cfg.WorkDir(), stand.server.Dir(), 0o750)
	require.NoError(t, err)
	t.Cleanup(func() { _ = root.Close() })

	updater := newUpdater(stand.cfg, stand.executor, stand.output)

	var runErr error

	peak := heapPeakOf(func() {
		runErr = updater.runAfterInstallScript(context.Background(), root, stand.server, stand.serverDir)
	})

	t.Logf("taking the tree away took at most %d KiB", peak>>10)

	require.NoError(t, runErr)
	assert.NoDirExists(t, tree)
	assert.Empty(t, stand.output.String(), "an update runs no script, and takes one away without a word")
	assert.Less(t, peak, int64(hookTreeMemory))
}
