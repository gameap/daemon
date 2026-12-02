//go:build linux

package processmanager

import (
	"bytes"
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// The node protects hard links where the kernel says fs.protected_hardlinks
// is 1, and nowhere else.
func TestNodeProtectsHardLinks(t *testing.T) {
	t.Parallel()

	value, err := os.ReadFile(protectedHardLinksSysctl)
	if err != nil {
		assert.False(t, nodeProtectsHardLinks(), "a value that cannot be read protects nothing")

		return
	}

	t.Logf("fs.protected_hardlinks = %s", bytes.TrimSpace(value))
	assert.Equal(t, string(bytes.TrimSpace(value)) == "1", nodeProtectsHardLinks())
}

// A file that carries capabilities grants them to whoever executes it, as a
// set-user-ID file grants its owner. A root installation container can set
// them, and the sweep removes them. The file belongs to the game server user
// already: the kernel would drop the capabilities of a file given away.
func TestSweepInstalledTreeAsRoot_RemovesFileCapabilities(t *testing.T) {
	t.Parallel()
	requireRoot(t)

	stand := givenInstallScriptStand(t)
	file := stand.path("ping")
	require.NoError(t, os.WriteFile(file, []byte("ELF"), 0o755))
	require.NoError(t, os.Chown(file, tenantUID, tenantGID))

	// VFS_CAP_REVISION_2, effective, with CAP_NET_RAW permitted.
	capability := []byte{0x01, 0x00, 0x00, 0x02, 0x00, 0x20, 0x00, 0x00, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0}
	if err := unix.Setxattr(file, capabilityXattr, capability, 0); err != nil {
		t.Skipf("the filesystem of the test takes no file capabilities: %v", err)
	}

	report, err := sweepInstalledTree(stand.root, strconv.Itoa(tenantUID), strconv.Itoa(tenantGID), true)

	require.NoError(t, err)
	_, err = unix.Getxattr(file, capabilityXattr, nil)
	require.ErrorIs(t, err, unix.ENODATA)
	assert.Equal(t, sweptList{count: 1, paths: []string{"ping"}}, report.privilegesDropped)
	assert.Equal(t, tenantUID, ownerOf(t, file))
}

// A root installation container can leave a set-user-ID file of root and a
// device node deeper than the sweep descends, where the file manager of the
// daemon still reaches them as root. The installation fails, and nothing of
// the kind stays, at any depth.
func TestContainerInstallAsRoot_NothingSurvivesBelowTheSweepDepth(t *testing.T) {
	t.Parallel()
	requireRoot(t)

	for engineName, newEngine := range containerEngines {
		t.Run(engineName, func(t *testing.T) {
			t.Parallel()

			stand := givenContainerInstallStand(t, "", map[string]string{keyDockerInstallationUser: "root"})

			bottom := mkdirChain(t, stand.serverDir, maxSweepDepth+5, nil)
			su, err := unix.Openat(bottom, "su", unix.O_CREAT|unix.O_WRONLY|unix.O_CLOEXEC, 0o755)
			require.NoError(t, err)
			require.NoError(t, unix.Fchmod(su, 0o4755))
			require.NoError(t, unix.Close(su))
			require.NoError(t, unix.Mknodat(bottom, "zero", unix.S_IFCHR|0o666, int(unix.Mkdev(1, 5))))
			require.NoError(t, unix.Close(bottom))

			_, err, out := stand.install(t, context.Background(), newEngine)

			require.Error(t, err, out)
			assert.Contains(t, err.Error(), "the tree is nested too deep, the directory is removed with all it held")
			assert.Contains(t, out, "Removed, with all they held, directories nested too deep to check")

			require.NoError(t, filepath.WalkDir(stand.serverDir, func(path string, entry fs.DirEntry, err error) error {
				if err != nil {
					return err
				}

				assert.Zero(t, entry.Type()&(fs.ModeDevice|fs.ModeCharDevice), path)

				info, err := entry.Info()
				if err != nil {
					return err
				}

				assert.Zero(t, info.Mode()&fs.ModeSetuid, path)

				return nil
			}))

			limit := filepath.Join(append([]string{stand.serverDir}, slices.Repeat([]string{"d"}, maxSweepDepth)...)...)
			_, err = os.Lstat(limit)
			require.ErrorIs(t, err, os.ErrNotExist, "the directory at the depth of the sweep is removed")
			_, err = os.Lstat(filepath.Dir(limit))
			require.NoError(t, err, "what lies above it stays")
		})
	}
}

// The tenant, as the game server user, can nest its server directory as deep
// as the sweep goes, with names as long as the system lets it, and put any
// number of empty set-user-ID files of its own at the bottom. The sweep runs
// as root in the daemon: it keeps a count and the first few paths of what it
// reports, each one told short, rather than the whole path of every entry.
//
// Not parallel: it counts the memory the whole process allocates.
func TestSweepTree_MemoryDoesNotGrowWithTheTree(t *testing.T) {
	const (
		depth = 1000
		files = 2000
	)

	stand := givenInstallScriptStand(t)
	name := strings.Repeat("n", 255)

	cur, err := unix.Open(stand.serverDir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	require.NoError(t, err)

	for range depth {
		require.NoError(t, unix.Mkdirat(cur, name, 0o755))

		next, err := unix.Openat(cur, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
		require.NoError(t, err)
		require.NoError(t, unix.Close(cur))
		cur = next
	}

	for i := range files {
		fd, err := unix.Openat(cur, fmt.Sprintf("s%05d", i), unix.O_CREAT|unix.O_WRONLY|unix.O_CLOEXEC, 0o755)
		require.NoError(t, err)
		require.NoError(t, unix.Fchmod(fd, 0o4755))
		require.NoError(t, unix.Close(fd))
	}

	require.NoError(t, unix.Close(cur))

	uid, gid := currentIDs(t)

	runtime.GC()

	var before runtime.MemStats
	runtime.ReadMemStats(&before)

	report, err := sweepTree(stand.root, fileOwner{uid: uid, gid: gid}, false, maxSweepDepth)

	var after runtime.MemStats
	runtime.ReadMemStats(&after)

	require.NoError(t, err)
	assert.Equal(t, files, report.privilegesDropped.count)
	require.Len(t, report.privilegesDropped.paths, maxListedEntries)

	for _, p := range report.privilegesDropped.paths {
		assert.Regexp(t, `^\.\.\./s\d{5} \(1001 levels down\)$`, p)
	}

	// Every path in full would be 256 KiB: 500 MiB for the report alone.
	allocated := after.TotalAlloc - before.TotalAlloc
	assert.Less(t, allocated, uint64(64<<20), "the sweep allocated %d MiB", allocated>>20)

	out := &bytes.Buffer{}
	report.write(out, sweptAfterTheContainer, "1002:1002", false)
	assert.Less(t, out.Len(), 8<<10, out.String())
}
