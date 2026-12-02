//go:build linux || darwin

package osowner

import (
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// The tests here change lookedAt and hardLinksProtected, and do not run in
// parallel.

// protectedToday is the handover of a node that protects hard links: every file
// with one name is given away, as before files were told apart by who wrote
// them.
var protectedToday = Handover{HardLinksProtected: true}

// withHardLinksProtected has the node taken for one that protects hard links,
// or for one that does not, for the test.
func withHardLinksProtected(t *testing.T, protected bool) {
	t.Helper()

	hardLinksProtected = func() bool { return protected }

	t.Cleanup(func() { hardLinksProtected = nodeProtectsHardLinks })
}

// nodeFile is a file of the node next to the tree, which a tenant gives a name
// in the tree as a hard link, as long as fs.protected_hardlinks is off.
func nodeFile(t *testing.T, base string) string {
	t.Helper()

	node := filepath.Join(base, "shadow")
	require.NoError(t, os.WriteFile(node, []byte("root:!:0:0"), 0o600))

	return node
}

// hardLinkedTree lays out a tree with a file of its own and a hard link to a
// file of the node, and returns the tree and the file of the node.
func hardLinkedTree(t *testing.T) (tree, node string) {
	t.Helper()

	base := t.TempDir()
	tree = filepath.Join(base, "tree")
	node = nodeFile(t, base)

	require.NoError(t, os.Mkdir(tree, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(tree, "own.cfg"), []byte("own"), 0o644))
	require.NoError(t, os.Link(node, filepath.Join(tree, "linked.cfg")))

	return tree, node
}

func swapAfterTheLook(t *testing.T, child, name, node string) {
	t.Helper()

	lookedAt = func(looked string) {
		if looked != child {
			return
		}

		require.NoError(t, os.Remove(name))
		require.NoError(t, os.Link(node, name))
	}

	t.Cleanup(func() { lookedAt = nil })
}

// withTimeout fails the test when do does not return in time: an entry that is
// opened for what it is, a FIFO, waits for its other end.
func withTimeout(t *testing.T, do func()) {
	t.Helper()

	done := make(chan struct{})

	go func() {
		defer close(done)
		do()
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the tree is waited on")
	}
}

func skippedNames(report Report) []string {
	names := make([]string, 0, len(report.Skipped))
	for _, entry := range report.Skipped {
		names = append(names, entry.Name)
	}

	return names
}

// A file of the node a tenant gave a name in the shared tree is not made
// writable for the group.
func TestGroupShareTree_HardLinkIsLeftAlone(t *testing.T) {
	tree, node := hardLinkedTree(t)

	skipped, err := groupShareTree(openRoot(t, tree), os.Getgid())
	require.NoError(t, err)

	assert.Equal(t, []string{"linked.cfg"}, skippedNames(skipped))
	assert.Equal(t, reasonHardLinked, skipped.Skipped[0].Reason)
	assert.Equal(t, os.FileMode(0o600), ownershipOf(t, node).mode, "the file of the node keeps its mode")
	assert.Equal(t, os.FileMode(0o664), ownershipOf(t, filepath.Join(tree, "own.cfg")).mode)
}

// The name of a file is the tenant's to put something else under, also between
// the look at it and the change: the change goes to what was looked at, or to
// nothing.
func TestGroupShareTree_NameReplacedAfterItWasLookedAt(t *testing.T) {
	base := t.TempDir()
	tree := filepath.Join(base, "tree")
	node := nodeFile(t, base)

	require.NoError(t, os.Mkdir(tree, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(tree, "game.cfg"), []byte("cfg"), 0o644))
	swapAfterTheLook(t, "game.cfg", filepath.Join(tree, "game.cfg"), node)

	skipped, err := groupShareTree(openRoot(t, tree), os.Getgid())
	require.NoError(t, err)

	assert.Equal(t, []string{"game.cfg"}, skippedNames(skipped))
	assert.Equal(t, os.FileMode(0o600), ownershipOf(t, node).mode, "the file of the node keeps its mode")
}

// A FIFO is given the group like a file, and is not waited on.
func TestGroupShareTree_FIFO(t *testing.T) {
	tree := t.TempDir()
	fifo := filepath.Join(tree, "console")
	require.NoError(t, syscall.Mkfifo(fifo, 0o600))

	withTimeout(t, func() {
		skipped, err := groupShareTree(openRoot(t, tree), os.Getgid())
		assert.NoError(t, err)
		assert.Empty(t, skipped)
	})

	got := ownershipOf(t, fifo)
	assert.Equal(t, os.ModeNamedPipe|0o660, got.mode)
}

// Whoever may write to a file of the shared tree must not have it run as its
// owner or its group. The chown that follows drops these bits from a program
// on most systems, but Linux keeps the setgid bit of a file its group may not
// run, for whoever is in the group or is root.
func TestGroupShareTree_SetuidAndSetgidAreDroppedFromFiles(t *testing.T) {
	tree := t.TempDir()

	for name, mode := range map[string]os.FileMode{
		"steamcmd.sh": 0o755 | os.ModeSetuid,
		"steam.cfg":   0o644 | os.ModeSetgid,
	} {
		file := filepath.Join(tree, name)
		require.NoError(t, os.WriteFile(file, nil, 0o644))
		require.NoError(t, os.Chmod(file, mode))
	}

	_, err := groupShareTree(openRoot(t, tree), os.Getgid())
	require.NoError(t, err)

	assert.Equal(t, os.FileMode(0o775), ownershipOf(t, filepath.Join(tree, "steamcmd.sh")).mode)
	assert.Equal(t, os.FileMode(0o664), ownershipOf(t, filepath.Join(tree, "steam.cfg")).mode)
}

// A tree with a FIFO in it is walked through without waiting on it.
func TestChownTree_FIFO(t *testing.T) {
	tree := t.TempDir()
	fifo := filepath.Join(tree, "console")
	require.NoError(t, syscall.Mkfifo(fifo, 0o600))

	withTimeout(t, func() {
		skipped, err := chownTree(openRoot(t, tree), os.Getuid(), os.Getgid(), Handover{})
		assert.NoError(t, err)
		assert.Empty(t, skipped)
	})
}

// A file of the node a tenant gave a name in the tree of a game server is not
// handed to the user of the server.
func TestChownTreeAsRoot_HardLinkIsLeftAlone(t *testing.T) {
	requireRoot(t)

	tree, node := hardLinkedTree(t)

	skipped, err := chownTree(openRoot(t, tree), testOwner, testOwner, protectedToday)
	require.NoError(t, err)

	assert.Equal(t, []string{"linked.cfg"}, skippedNames(skipped))
	assert.Equal(t, ownership{uid: 0, gid: 0, mode: 0o600}, ownershipOf(t, node), "the file of the node stays root's")
	assert.Equal(t, testOwner, ownershipOf(t, filepath.Join(tree, "own.cfg")).uid)
}

// A file with more names that belongs to the user already is the user's file:
// it is given the group as well.
func TestChownTreeAsRoot_HardLinkOfTheUserIsChanged(t *testing.T) {
	requireRoot(t)

	tree, node := hardLinkedTree(t)
	require.NoError(t, os.Chown(node, testOwner, 0))

	skipped, err := chownTree(openRoot(t, tree), testOwner, testOwner, protectedToday)
	require.NoError(t, err)

	assert.Empty(t, skipped)
	assert.Equal(t, testOwner, ownershipOf(t, node).gid)
}

func TestChownTreeAsRoot_NameReplacedAfterItWasLookedAt(t *testing.T) {
	requireRoot(t)

	base := t.TempDir()
	tree := filepath.Join(base, "tree")
	node := nodeFile(t, base)

	require.NoError(t, os.Mkdir(tree, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(tree, "game.cfg"), []byte("cfg"), 0o644))
	swapAfterTheLook(t, "game.cfg", filepath.Join(tree, "game.cfg"), node)

	skipped, err := chownTree(openRoot(t, tree), testOwner, testOwner, protectedToday)
	require.NoError(t, err)

	assert.Equal(t, []string{"game.cfg"}, skippedNames(skipped))
	assert.Equal(t, ownership{uid: 0, gid: 0, mode: 0o600}, ownershipOf(t, node), "the file of the node stays root's")
}

// A device node gives whoever owns it the device.
func TestChownTreeAsRoot_DeviceNodeIsLeftAlone(t *testing.T) {
	requireRoot(t)

	tree := t.TempDir()
	device := filepath.Join(tree, "null")

	if err := unix.Mknod(device, unix.S_IFCHR|0o600, int(unix.Mkdev(1, 3))); err != nil {
		t.Skipf("cannot create a device node: %v", err)
	}

	skipped, err := chownTree(openRoot(t, tree), testOwner, testOwner, protectedToday)
	require.NoError(t, err)

	assert.Equal(t, []string{"null"}, skippedNames(skipped))
	assert.Equal(t, reasonDevice, skipped.Skipped[0].Reason)
	assert.Zero(t, ownershipOf(t, device).uid)
	assert.Equal(t, testOwner, ownershipOf(t, tree).uid)
}

func TestChownTreeAsRoot_FIFOAndSocket(t *testing.T) {
	requireRoot(t)

	tree := t.TempDir()
	fifo := filepath.Join(tree, "console")
	require.NoError(t, syscall.Mkfifo(fifo, 0o600))

	listener, err := net.Listen("unix", filepath.Join(tree, "rcon.sock"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })

	var skipped Report

	withTimeout(t, func() {
		skipped, err = chownTree(openRoot(t, tree), testOwner, testOwner, protectedToday)
		assert.NoError(t, err)
	})

	assert.Equal(t, testOwner, ownershipOf(t, fifo).uid)

	socket := ownershipOf(t, filepath.Join(tree, "rcon.sock"))
	if skipped.Count == 0 {
		assert.Equal(t, testOwner, socket.uid)
	} else {
		assert.Equal(t, []string{"rcon.sock"}, skippedNames(skipped), "only macOS leaves a socket alone")
		assert.Zero(t, socket.uid)
	}
}

// One entry is changed the way a tree is, and what a tree leaves alone fails.
func TestApplyToPathInRootAsRoot(t *testing.T) {
	requireRoot(t)
	withHardLinksProtected(t, true)

	tree, node := hardLinkedTree(t)
	require.NoError(t, os.Symlink("own.cfg", filepath.Join(tree, "link.cfg")))
	root := openRoot(t, tree)
	opts := Options{UID: testOwner, GID: testOwner}

	require.NoError(t, ApplyToPathInRoot(root, "own.cfg", opts))
	assert.Equal(t, testOwner, ownershipOf(t, filepath.Join(tree, "own.cfg")).uid)

	require.NoError(t, ApplyToPathInRoot(root, "link.cfg", opts))
	assert.Equal(t, testOwner, ownershipOf(t, filepath.Join(tree, "link.cfg")).uid, "the link is given the owner")

	err := ApplyToPathInRoot(root, "linked.cfg", opts)
	require.Error(t, err)
	assert.Contains(t, err.Error(), reasonHardLinked)
	assert.Equal(t, ownership{uid: 0, gid: 0, mode: 0o600}, ownershipOf(t, node), "the file of the node stays root's")

	require.Error(t, ApplyToPathInRoot(root, "..", opts))
}

func requireRoot(t *testing.T) {
	t.Helper()

	if os.Geteuid() != 0 {
		t.Skip("changing the owner of files requires root")
	}
}

// orphanedTree lays out, as root, the tree of a game server after its tenant
// gave a file of the node a name in it and the node put a new file in place of
// its own: the name of the tenant is the only one left of a file that holds
// what the one of the node did. Next to it lie a file the caller wrote, noted
// in written, a file of the user's own, a FIFO, a directory and a symlink of
// root's.
func orphanedTree(t *testing.T) (tree string, written *Written) {
	t.Helper()

	base := t.TempDir()
	tree = filepath.Join(base, "tree")
	node := nodeFile(t, base)

	require.NoError(t, os.MkdirAll(filepath.Join(tree, "cstrike"), 0o755))
	require.NoError(t, os.Link(node, filepath.Join(tree, "orphan.cfg")))
	require.NoError(t, os.WriteFile(node+".new", []byte("root:*:0:0"), 0o600))
	require.NoError(t, os.Rename(node+".new", node))

	orphan, err := os.Lstat(filepath.Join(tree, "orphan.cfg"))
	require.NoError(t, err)
	require.EqualValues(t, 1, orphan.Sys().(*syscall.Stat_t).Nlink, "the name of the tenant is the only one left")

	written = NewWritten()
	writeNoted(t, written, filepath.Join(tree, "cstrike", "server.cfg"))

	require.NoError(t, os.WriteFile(filepath.Join(tree, "users.cfg"), []byte("user"), 0o644))
	require.NoError(t, os.Chown(filepath.Join(tree, "users.cfg"), testOwner, 0))
	require.NoError(t, syscall.Mkfifo(filepath.Join(tree, "console"), 0o600))
	require.NoError(t, os.Symlink("cstrike/server.cfg", filepath.Join(tree, "server.cfg")))

	return tree, written
}

// writeNoted writes the file name and notes it in written by its descriptor,
// the way the installation does.
func writeNoted(t *testing.T, written *Written, name string) {
	t.Helper()

	file, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	require.NoError(t, err)

	info, err := file.Stat()
	require.NoError(t, err)
	require.NoError(t, file.Close())

	written.Add(info)
}

// Where hard links are not protected, a file of the node with no other name
// left is not handed to the user of the game server: only what the caller
// wrote, what is the user's already, directories and symlinks are.
func TestChownTreeAsRoot_OrphanIsLeftAloneWhereHardLinksAreNotProtected(t *testing.T) {
	requireRoot(t)

	tree, written := orphanedTree(t)

	skipped, err := chownTree(openRoot(t, tree), testOwner, testOwner, Handover{Written: written})
	require.NoError(t, err)

	assert.ElementsMatch(t, []string{"orphan.cfg", "console"}, skippedNames(skipped))

	for _, entry := range skipped.Skipped {
		assert.Equal(t, reasonNotWritten, entry.Reason, entry.Name)
	}

	assert.Equal(
		t, ownership{uid: 0, gid: 0, mode: 0o600}, ownershipOf(t, filepath.Join(tree, "orphan.cfg")),
		"what the file of the node held stays root's",
	)
	assert.Zero(t, ownershipOf(t, filepath.Join(tree, "console")).uid)

	for _, name := range []string{".", "cstrike", "cstrike/server.cfg", "server.cfg", "users.cfg"} {
		got := ownershipOf(t, filepath.Join(tree, name))
		assert.Equal(t, testOwner, got.uid, name)
		assert.Equal(t, testOwner, got.gid, name)
	}
}

// A file written is told by what it is, not by its name: a file of the node
// the tenant puts under the name of one written is left alone all the same.
func TestChownTreeAsRoot_WrittenFilesAreToldByWhatTheyAre(t *testing.T) {
	requireRoot(t)

	tree, written := orphanedTree(t)
	require.NoError(t, os.Rename(filepath.Join(tree, "orphan.cfg"), filepath.Join(tree, "cstrike", "server.cfg")))

	skipped, err := chownTree(openRoot(t, tree), testOwner, testOwner, Handover{Written: written})
	require.NoError(t, err)

	assert.ElementsMatch(t, []string{"cstrike/server.cfg", "console"}, skippedNames(skipped))
	assert.Zero(t, ownershipOf(t, filepath.Join(tree, "cstrike", "server.cfg")).uid)
}

// Where hard links are protected, every file with one name is handed over, as
// before: the tenant could give a name to no file of the node.
func TestChownTreeAsRoot_OrphanIsHandedOverWhereHardLinksAreProtected(t *testing.T) {
	requireRoot(t)

	tree, _ := orphanedTree(t)

	skipped, err := chownTree(openRoot(t, tree), testOwner, testOwner, protectedToday)
	require.NoError(t, err)

	assert.Empty(t, skipped)

	for _, name := range []string{".", "cstrike", "cstrike/server.cfg", "server.cfg", "users.cfg", "orphan.cfg", "console"} {
		assert.Equal(t, testOwner, ownershipOf(t, filepath.Join(tree, name)).uid, name)
	}
}

// One entry is given away by the rule a tree is, with nothing written: the
// directories and links the daemon creates for a request are, a file of the
// node put in place of one of them is not.
func TestApplyToPathInRootAsRoot_WhereHardLinksAreNotProtected(t *testing.T) {
	requireRoot(t)
	withHardLinksProtected(t, false)

	tree, _ := orphanedTree(t)
	root := openRoot(t, tree)
	opts := Options{UID: testOwner, GID: testOwner}

	err := ApplyToPathInRoot(root, "orphan.cfg", opts)
	require.Error(t, err)
	assert.Contains(t, err.Error(), reasonNotWritten)
	assert.Zero(t, ownershipOf(t, filepath.Join(tree, "orphan.cfg")).uid)

	for _, name := range []string{"cstrike", "server.cfg", "users.cfg"} {
		require.NoError(t, ApplyToPathInRoot(root, name, opts), name)
		assert.Equal(t, testOwner, ownershipOf(t, filepath.Join(tree, name)).uid, name)
	}

	withHardLinksProtected(t, true)

	require.NoError(t, ApplyToPathInRoot(root, "orphan.cfg", opts))
	assert.Equal(t, testOwner, ownershipOf(t, filepath.Join(tree, "orphan.cfg")).uid)
}

// fs.protected_hardlinks is read from the node on Linux. macOS protects no
// hard links.
func TestHardLinksProtected(t *testing.T) {
	value, err := os.ReadFile("/proc/sys/fs/protected_hardlinks")

	switch {
	case runtime.GOOS == "darwin":
		assert.False(t, HardLinksProtected())
	case err != nil:
		assert.False(t, HardLinksProtected(), "a value that cannot be read protects nothing")
	default:
		assert.Equal(t, strings.TrimSpace(string(value)) == "1", HardLinksProtected())
	}
}

func TestWritten(t *testing.T) {
	tree := t.TempDir()
	written := NewWritten()

	writeNoted(t, written, filepath.Join(tree, "written.cfg"))
	require.NoError(t, os.WriteFile(filepath.Join(tree, "other.cfg"), nil, 0o644))

	for name, want := range map[string]bool{"written.cfg": true, "other.cfg": false} {
		info, err := os.Lstat(filepath.Join(tree, name))
		require.NoError(t, err)

		id, ok := idOf(info)
		require.True(t, ok)
		assert.Equal(t, want, written.holds(id), name)
	}

	var none *Written

	info, err := os.Lstat(filepath.Join(tree, "written.cfg"))
	require.NoError(t, err)

	none.Add(info)

	id, _ := idOf(info)
	assert.False(t, none.holds(id))
}
