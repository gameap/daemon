//go:build linux

package osowner

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// capabilityNetRaw is a security.capability value of revision 2 that has a
// process running the file gain CAP_NET_RAW, permitted and effective.
var capabilityNetRaw = []byte{
	0x01, 0x00, 0x00, 0x02,
	0x00, 0x20, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
	0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
}

// givenFileWithCapabilities writes, as root, a file of root at name that
// carries file capabilities, or skips the test where the file system of the
// test host keeps none.
func givenFileWithCapabilities(t *testing.T, name string) {
	t.Helper()

	privilegedFile(t, name, 0, 0o755)

	if err := unix.Setxattr(name, capabilityXattr, capabilityNetRaw, 0); err != nil {
		t.Skipf("the file system of the test host keeps no file capabilities: %v", err)
	}
}

func hasCapabilitiesAt(t *testing.T, name string) bool {
	t.Helper()

	_, err := unix.Getxattr(name, capabilityXattr, nil)
	if err == nil {
		return true
	}

	require.ErrorIs(t, err, unix.ENODATA)

	return false
}

// A file that carries capabilities runs with them for whoever may run it. Left
// as it is in a directory given away, it is removed instead. Where hard links
// are protected, it has one name and is given away: the chown takes its
// capabilities.
func TestChownTreeAsRoot_FileWithCapabilities(t *testing.T) {
	requireRoot(t)

	for _, protected := range []bool{false, true} {
		t.Run(fmt.Sprintf("protected=%t", protected), func(t *testing.T) {
			tree := t.TempDir()
			locked := filepath.Join(tree, "locked")
			require.NoError(t, os.Mkdir(locked, 0o700))

			ping := filepath.Join(locked, "ping")
			givenFileWithCapabilities(t, ping)

			skipped, err := chownTree(openRoot(t, tree), testOwner, testOwner, Handover{HardLinksProtected: protected})
			require.NoError(t, err)

			assert.Equal(t, testOwner, ownershipOf(t, locked).uid)

			if protected {
				assert.Empty(t, skipped)
				assert.Equal(t, ownership{uid: testOwner, gid: testOwner, mode: 0o755}, ownershipOf(t, ping))
				assert.False(t, hasCapabilitiesAt(t, ping), "the chown takes the capabilities")

				return
			}

			assert.NoFileExists(t, ping)
			assert.Equal(t, []Skipped{{
				Name: "locked/ping", Reason: removedReason("it has file capabilities", reasonNotWritten), Removed: true,
			}}, skipped.Skipped)
		})
	}
}

// A file with capabilities and more names than one keeps them under the names
// it has out of the tree, where only its name in the tree is removed.
func TestChownTreeAsRoot_FileWithCapabilitiesAndMoreNames(t *testing.T) {
	requireRoot(t)

	for _, protected := range []bool{false, true} {
		t.Run(fmt.Sprintf("protected=%t", protected), func(t *testing.T) {
			base := t.TempDir()
			tree := filepath.Join(base, "tree")
			require.NoError(t, os.Mkdir(tree, 0o755))

			node := filepath.Join(base, "ping")
			givenFileWithCapabilities(t, node)
			require.NoError(t, os.Link(node, filepath.Join(tree, "ping")))

			skipped, err := chownTree(openRoot(t, tree), testOwner, testOwner, Handover{HardLinksProtected: protected})
			require.NoError(t, err)

			assert.NoFileExists(t, filepath.Join(tree, "ping"))
			assert.Equal(t, []Skipped{{
				Name: "ping", Reason: removedReason("it has file capabilities", reasonHardLinked), Removed: true,
			}}, skipped.Skipped)
			assert.Equal(t, ownership{uid: 0, gid: 0, mode: 0o755}, ownershipOf(t, node))
			assert.True(t, hasCapabilitiesAt(t, node), "the file keeps its capabilities under its other name")
		})
	}
}
