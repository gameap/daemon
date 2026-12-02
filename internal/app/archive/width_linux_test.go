//go:build linux

package archive

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gameap/daemon/internal/app/fsutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// The packing reads every directory of the source whole before it goes into
// it, and holds what it read of every directory it is in. The tenant fills
// every directory on the way: in a tree of 300 directories one in the other,
// with 400 entries each, the walk is past fsutil.MaxListedEntries of them at
// the directory 250 levels below src, where it starts, having collected 251
// entries, and fails there. The message tells that directory by the 251 names
// of its path, src among them, as 251 levels down: only a directory nested too
// deep is told by its levels below where the walk starts, see
// fsutil.TooDeepError. The packing went on holding all 120000 entries before.
//
// The tree is of 120000 entries, which Linux makes in a second.
func TestCreate_ATreeWiderThanTheBoundFailsThePacking(t *testing.T) {
	t.Parallel()

	const (
		levels   = 300
		perLevel = 400
	)

	workDir := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(workDir, "src"), 0o755))

	fd, err := unix.Open(filepath.Join(workDir, "src"), unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	require.NoError(t, err)

	// The directory d sorts before the files: the walk goes down first.
	for level := range levels {
		first := fmt.Sprintf("f%03d-%03d", level, 0)
		fileAt(t, fd, first)

		for i := 1; i < perLevel-1; i++ {
			require.NoError(t, unix.Linkat(fd, first, fd, fmt.Sprintf("f%03d-%03d", level, i), 0))
		}

		require.NoError(t, unix.Mkdirat(fd, "d", 0o755))

		next, err := unix.Openat(fd, "d", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
		require.NoError(t, err)
		require.NoError(t, unix.Close(fd))

		fd = next
	}

	require.NoError(t, unix.Close(fd))

	err = packSource(t, workDir)

	require.ErrorIs(t, err, fsutil.ErrTooWide)
	assert.Contains(t, err.Error(), fmt.Sprintf(`directory "src/%s.../d (251 levels down)": %s`,
		strings.Repeat("d/", 62), fsutil.ErrTooWide))
	assert.NoFileExists(t, filepath.Join(workDir, "out.tar"), "nothing is packed")
}
