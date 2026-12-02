//go:build linux || darwin

package osowner

import (
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// testOwner is an id no account of a test host has. The trees below are given
// to it by number, so no such account is needed.
const testOwner = 54321

type ownership struct {
	uid  int
	gid  int
	mode os.FileMode
}

func ownershipOf(t *testing.T, path string) ownership {
	t.Helper()

	info, err := os.Lstat(path)
	require.NoError(t, err)

	stat, ok := info.Sys().(*syscall.Stat_t)
	require.True(t, ok)

	return ownership{uid: int(stat.Uid), gid: int(stat.Gid), mode: info.Mode()}
}

// tenantTree lays out a directory a tenant writes to, with links in it that
// lead to a file and a directory the tenant has no claim to.
func tenantTree(t *testing.T) (tree, outsideDir, outsideFile string) {
	t.Helper()

	base := t.TempDir()
	tree = filepath.Join(base, "tree")
	outsideDir = filepath.Join(base, "outside")
	outsideFile = filepath.Join(outsideDir, "shadow")

	require.NoError(t, os.MkdirAll(filepath.Join(tree, "sub"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(tree, "sub", "file.txt"), []byte("file"), 0o644))
	require.NoError(t, os.Mkdir(outsideDir, 0o700))
	require.NoError(t, os.WriteFile(outsideFile, []byte("root:!:0:0"), 0o600))

	require.NoError(t, os.Symlink(outsideFile, filepath.Join(tree, "link_to_file")))
	require.NoError(t, os.Symlink(outsideDir, filepath.Join(tree, "link_to_dir")))
	require.NoError(t, os.Symlink("../../outside/shadow", filepath.Join(tree, "sub", "relative_link")))

	return tree, outsideDir, outsideFile
}

// The tree of a game server is handed to its user as root, and the tenant
// decides what the links in it point at. A link is given the owner itself;
// what it leads to is not part of the tree.
func TestApplyRecursiveInRoot_DoesNotFollowSymlinks(t *testing.T) {
	if !isRootUser() {
		t.Skip("changing the owner of files requires root")
	}

	withHardLinksProtected(t, true)

	tree, outsideDir, outsideFile := tenantTree(t)
	dirBefore := ownershipOf(t, outsideDir)
	fileBefore := ownershipOf(t, outsideFile)

	err := ApplyRecursiveInRoot(openRoot(t, tree), Options{UID: testOwner, GID: testOwner})
	require.NoError(t, err)

	for _, name := range []string{".", "sub", "sub/file.txt", "link_to_file", "link_to_dir", "sub/relative_link"} {
		got := ownershipOf(t, filepath.Join(tree, name))
		assert.Equal(t, testOwner, got.uid, name)
		assert.Equal(t, testOwner, got.gid, name)
	}

	assert.Equal(t, dirBefore, ownershipOf(t, outsideDir), "the directory a link leads to is left as it was")
	assert.Equal(t, fileBefore, ownershipOf(t, outsideFile), "the file a link leads to is left as it was")
}

// The same for the tree shared with the group of the game servers: neither the
// group nor the mode of what a link leads to is changed.
func TestApplyGroupSharedRecursiveInRoot_DoesNotFollowSymlinks(t *testing.T) {
	if !isRootUser() {
		t.Skip("changing the group and the mode of files requires root")
	}

	tree, outsideDir, outsideFile := tenantTree(t)
	dirBefore := ownershipOf(t, outsideDir)
	fileBefore := ownershipOf(t, outsideFile)

	err := ApplyGroupSharedRecursiveInRoot(openRoot(t, tree), Options{GID: testOwner})
	require.NoError(t, err)

	for _, name := range []string{".", "sub"} {
		got := ownershipOf(t, filepath.Join(tree, name))
		assert.Equal(t, testOwner, got.gid, name)
		assert.NotZero(t, got.mode&os.ModeSetgid, "%s has to carry the setgid bit", name)
		assert.Equal(t, os.FileMode(0o070), got.mode.Perm()&0o070, "%s has to be group rwx", name)
	}

	file := ownershipOf(t, filepath.Join(tree, "sub", "file.txt"))
	assert.Equal(t, testOwner, file.gid)
	assert.Equal(t, os.FileMode(0o664), file.mode.Perm())

	for _, name := range []string{"link_to_file", "link_to_dir", "sub/relative_link"} {
		assert.Equal(t, testOwner, ownershipOf(t, filepath.Join(tree, name)).gid, name)
	}

	assert.Equal(t, dirBefore, ownershipOf(t, outsideDir), "the directory a link leads to is left as it was")
	assert.Equal(t, fileBefore, ownershipOf(t, outsideFile), "the file a link leads to is left as it was")
}

// The root is where the walk starts and where it stays: a tree opened at one
// directory is not left through a link, whatever the walk meets.
func TestApplyRecursiveInRoot_StaysInsideTheRoot(t *testing.T) {
	if !isRootUser() {
		t.Skip("changing the owner of files requires root")
	}

	base := t.TempDir()
	tree := filepath.Join(base, "tree")
	neighbour := filepath.Join(base, "neighbour")

	require.NoError(t, os.Mkdir(tree, 0o755))
	require.NoError(t, os.Mkdir(neighbour, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(neighbour, "secret.cfg"), []byte("rcon"), 0o600))
	require.NoError(t, os.Symlink("../neighbour", filepath.Join(tree, "neighbour")))

	before := ownershipOf(t, filepath.Join(neighbour, "secret.cfg"))

	err := ApplyRecursiveInRoot(openRoot(t, tree), Options{UID: testOwner, GID: testOwner})
	require.NoError(t, err)

	assert.Equal(t, before, ownershipOf(t, filepath.Join(neighbour, "secret.cfg")))
	assert.Zero(t, ownershipOf(t, neighbour).uid)
}

// Whether the daemon runs as root is told by the effective uid and not by the
// name of its user, which uid 0 need not go by.
func TestIsRootUser_FollowsTheEffectiveUID(t *testing.T) {
	t.Parallel()

	assert.Equal(t, os.Geteuid() == 0, isRootUser())
}

// uidsApartEnv has the test binary check isRootUser in a process of its own:
// the check changes the uids of the whole process.
const uidsApartEnv = "GAMEAP_TEST_IS_ROOT_USER_UIDS_APART"

// The name of the user of a process goes by its real uid, and what the process
// may do by its effective one. A check by name took a daemon that runs as root
// under the name of another user for one that is not root, and left the files
// it was to hand over to a game server owned by root.
func TestIsRootUserAsRoot_RealAndEffectiveUIDsApart(t *testing.T) {
	if os.Getenv(uidsApartEnv) != "" {
		checkIsRootUserWithUIDsApart(t)

		return
	}

	if os.Geteuid() != 0 {
		t.Skip("setting the uids of a process apart requires root")
	}

	t.Parallel()

	cmd := exec.Command(os.Args[0], "-test.run=^"+t.Name()+"$", "-test.v")
	cmd.Env = append(os.Environ(), uidsApartEnv+"=1")

	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", out)
	assert.Contains(t, string(out), "--- PASS: "+t.Name(), "the check has to run")
}

func checkIsRootUserWithUIDsApart(t *testing.T) {
	t.Helper()

	const nobody = 65534

	require.NoError(t, syscall.Setreuid(nobody, 0))
	assert.True(t, isRootUser(), "real uid %d, effective uid %d", os.Getuid(), os.Geteuid())

	require.NoError(t, syscall.Setreuid(0, nobody))
	assert.False(t, isRootUser(), "real uid %d, effective uid %d", os.Getuid(), os.Geteuid())
}

// Options that are resolved carry the ids found, and their user is not looked
// up again: an archive gives the owner to every entry it unpacks, and used to
// look the user up for each of them.
func TestResolvedAsRoot_IsNotLookedUpAgain(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("users are looked up by a daemon that runs as root only")
	}

	opts, err := Resolved(Options{User: "root"})
	require.NoError(t, err)

	// A name that no longer resolves fails any lookup.
	opts.User = "nonexistentuser_4j2k9c"

	uid, gid, ok, err := Resolve(opts)
	require.NoError(t, err)
	assert.True(t, ok)
	assert.Zero(t, uid)
	assert.Zero(t, gid)

	tree := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(tree, "server.cfg"), nil, 0o644))
	require.NoError(t, ApplyRecursiveInRoot(openRoot(t, tree), opts))

	gid, ok, err = resolveGroupID(opts)
	require.NoError(t, err)
	assert.True(t, ok)
	assert.Zero(t, gid)
}

func TestResolvedAsRoot_UnknownUser(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("users are looked up by a daemon that runs as root only")
	}

	_, err := Resolved(Options{User: "nonexistentuser_4j2k9c"})

	require.Error(t, err)
}
