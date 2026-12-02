//go:build linux

package archive

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// Root opens any directory. One it is kept from opening all the same is not
// changed by its name, which the tenant can put a hard link to a file of the
// node under in between.
func TestDirOfTheTenantAsRoot_NeverChangedByName(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("only root goes by the descriptor alone")
	}

	t.Parallel()

	const nobody = 65534

	base := t.TempDir()
	require.NoError(t, os.Chmod(base, 0o755))

	dir := filepath.Join(base, "maps")
	require.NoError(t, os.Mkdir(dir, 0o700))
	require.NoError(t, os.Chown(dir, nobody, nobody))
	require.NoError(t, os.Chmod(dir, 0))

	before, err := os.Stat(dir)
	require.NoError(t, err)

	root, err := os.OpenRoot(base)
	require.NoError(t, err)
	t.Cleanup(func() { _ = root.Close() })

	recorded := time.Date(2003, time.March, 4, 5, 6, 7, 0, time.UTC)
	errs := make(chan error, 3)

	// The euid stays root's, and the thread loses the right to open what
	// nobody may not: it ends with the goroutine, which never unlocks it.
	go func() {
		runtime.LockOSThread()

		errs <- unix.Setfsuid(nobody)
		errs <- chmodDir(root, "maps", 0o755)
		errs <- setDirTimes(root, "maps", entryTimes{access: recorded, modified: recorded})
	}()

	require.NoError(t, <-errs)
	require.ErrorIs(t, <-errs, os.ErrPermission)
	require.ErrorIs(t, <-errs, os.ErrPermission)

	after, err := os.Stat(dir)
	require.NoError(t, err)
	assert.Equal(t, before.Mode(), after.Mode())
	assert.Equal(t, before.ModTime(), after.ModTime())
}
