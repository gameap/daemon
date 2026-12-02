//go:build linux || darwin

package fsutil

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// heldRefusalOfA is the refusal of a request into the held directory
// servers/a, a read as well as a change: it asks to try again later, and says
// nothing of files that cannot be changed.
const heldRefusalOfA = "servers/a: the game server directory is being installed, " +
	"try again once the installation is over"

// assertHeld checks that err is the refusal of the held directory servers/a,
// one the panel answers 409 to, and not the refusal of a directory of another
// user, which it would answer 403 to with advice to set the owner right.
func assertHeld(t *testing.T, err error, msgAndArgs ...any) {
	t.Helper()

	require.ErrorIs(t, err, ErrServerDirHeld, msgAndArgs...)
	assert.NotErrorIs(t, err, ErrServerDirOwner, msgAndArgs...)
	assert.Equal(t, heldRefusalOfA, err.Error(), msgAndArgs...)
	assert.Equal(t, http.StatusConflict, panelStatus(err.Error()), msgAndArgs...)
}

// An installation holds the directory of a game server, and may lock it to
// root meanwhile: the rule that the directory of a game server belongs to the
// user it runs as would refuse every request of the file manager there, with
// advice to set right an owner that is as it should be until the installation
// is over. A request made for the tenants into a held directory is refused as
// held instead, before the owner is looked at, reading and changing alike. The
// directory of another game server is not held. Once the directory is
// released, the rule of the owner applies again.
func TestHoldServerDir_RequestsForTheTenantsAreRefusedBeforeTheOwner(t *testing.T) {
	t.Parallel()

	workDir := confineTree(t)
	require.NoError(t, os.Symlink("servers/a/sub", filepath.Join(workDir, "shortcut")))

	owner := ownerUID(t, filepath.Join(workDir, "servers", "a"))
	tenantA := Tenant{uid: owner + 1, gid: 4242, known: true}
	tenantB := Tenant{uid: owner, gid: 4343, known: true}

	confiner := func(root string) *Confiner {
		return NewConfiner(
			workDir,
			WithServerTenants(serverTenants{{Dir: "servers/a", User: "gs-a"}, {Dir: "servers/b", User: "gs-b"}}),
			withUsers(map[string]Tenant{"gs-a": tenantA, "gs-b": tenantB}),
			WithRoot(root),
		)
	}

	_, err := confiner("servers/a").Resolve("servers/a/own.txt", TargetEntry)
	require.ErrorIs(t, err, ErrServerDirOwner, "the directory of server a is not of the user it runs as")

	release, err := HoldServerDir(context.Background(), workDir, "servers/a", nil)
	require.NoError(t, err)

	held := []struct {
		name   string
		root   string
		path   string
		target Target
	}{
		{name: "file_in_it", path: "servers/a/own.txt"},
		{name: "file_in_it_with_its_root", root: "servers/a", path: "servers/a/sub/inner.txt"},
		{name: "the_directory_listed", root: "servers/a", path: "servers/a", target: TargetTree},
		{name: "the_directory_as_its_root", root: "servers/a", path: "servers/a"},
		{name: "directory_in_it", path: "servers/a/sub", target: TargetTree},
		{name: "link_into_it", path: "shortcut/inner.txt"},
	}

	for _, tt := range held {
		placed, err := confiner(tt.root).Resolve(tt.path, tt.target)
		if err == nil {
			_ = placed.Close()
		}

		assertHeld(t, err, "read of "+tt.name)

		placed, err = confiner(tt.root).ResolveChange(tt.path, tt.target)
		if err == nil {
			_ = placed.Close()
		}

		assertHeld(t, err, "change of "+tt.name)
	}

	for _, p := range []string{"servers/b/secret.cfg", "servers/ab/other.txt", "steamcmd/steamcmd.sh"} {
		read, err := confiner("").Resolve(p, TargetEntry)
		require.NoError(t, err, p)
		require.NoError(t, read.Close())

		change, err := confiner("").ResolveChange(p, TargetEntry)
		require.NoError(t, err, p)
		require.NoError(t, change.Close())
	}

	other, err := confiner("servers/b").Resolve("servers/b/secret.cfg", TargetEntry)
	require.NoError(t, err)
	assert.Equal(t, tenantB, other.Tenant)
	require.NoError(t, other.Close())

	release()

	_, err = confiner("servers/a").Resolve("servers/a/own.txt", TargetEntry)
	require.ErrorIs(t, err, ErrServerDirOwner, "released, the directory is held to the rule of its owner again")
	assert.NotErrorIs(t, err, ErrServerDirHeld)
	assert.Equal(t, http.StatusForbidden, panelStatus(err.Error()))

	_, err = confiner("servers/a").ResolveChange("servers/a/own.txt", TargetEntry)
	require.ErrorIs(t, err, ErrServerDirOwner)
}

// A held directory is a boundary of every request made for the tenants, also
// where the daemon does not know its game server, and where it knows no game
// server at all: a link that leads into it does not take a request there from
// the work directory, where nothing would refuse it. Released, the directory
// is no boundary any more, and a request there keeps the rules of the node.
func TestHoldServerDir_HeldDirectoryOfAGameServerTheDaemonDoesNotKnow(t *testing.T) {
	t.Parallel()

	workDir := confineTree(t)
	require.NoError(t, os.Symlink("servers/a/sub", filepath.Join(workDir, "shortcut")))

	owner := ownerUID(t, filepath.Join(workDir, "servers", "b"))

	release, err := HoldServerDir(context.Background(), workDir, "servers/a", nil)
	require.NoError(t, err)

	listers := map[string]serverTenants{
		"another_server_known": {{Dir: "servers/b", User: "gs-b"}},
		"no_server_known":      {},
	}

	for name, servers := range listers {
		confiner := NewConfiner(
			workDir, WithServerTenants(servers), withUsers(map[string]Tenant{"gs-b": {uid: owner, known: true}}),
		)

		for _, p := range []string{"servers/a/own.txt", "shortcut/inner.txt"} {
			for _, target := range []Target{TargetEntry, TargetTree} {
				placed, err := confiner.Resolve(p, target)
				if err == nil {
					_ = placed.Close()
				}

				assertHeld(t, err, name+": read of "+p)

				placed, err = confiner.ResolveChange(p, target)
				if err == nil {
					_ = placed.Close()
				}

				assertHeld(t, err, name+": change of "+p)
			}
		}
	}

	release()

	for name, servers := range listers {
		placed, err := NewConfiner(workDir, WithServerTenants(servers)).ResolveChange("shortcut/inner.txt", TargetEntry)
		require.NoError(t, err, name)
		assert.True(t, placed.Tenant.IsZero(), name)
		require.NoError(t, placed.Close())
	}
}

// A request confined to the directory of one game server whose path leads into
// the directory of another, by its name or through a link, is refused as
// outside its root, as it is while that directory is neither held nor of
// another user: whether the daemon holds it, and whose it is, is not told to a
// request confined elsewhere. A request whose root lies in the held directory
// is refused as held, also where its path leads there through a link.
func TestHoldServerDir_ARequestConfinedElsewhereIsRefusedAsOutsideItsRoot(t *testing.T) {
	t.Parallel()

	workDir := confineTree(t)
	require.NoError(t, os.Symlink("servers/a/sub", filepath.Join(workDir, "shortcut")))

	owner := ownerUID(t, filepath.Join(workDir, "servers", "a"))
	own := Tenant{uid: owner, gid: 4242, known: true}

	confiner := func(root string, tenantOfA Tenant) *Confiner {
		return NewConfiner(
			workDir,
			WithServerTenants(serverTenants{{Dir: "servers/a", User: "gs-a"}, {Dir: "servers/b", User: "gs-b"}}),
			withUsers(map[string]Tenant{"gs-a": tenantOfA, "gs-b": own}),
			WithRoot(root),
		)
	}

	resolvers := map[string]func(*Confiner, string, Target) (*Confined, error){
		"read":   (*Confiner).Resolve,
		"change": (*Confiner).ResolveChange,
	}

	outside := func(t *testing.T, tenantOfA Tenant, when string, wrong error) {
		t.Helper()

		for _, p := range []string{"servers/b/../a/own.txt", "servers/a/sub/inner.txt", "shortcut/inner.txt"} {
			for name, resolve := range resolvers {
				for _, target := range []Target{TargetEntry, TargetTree} {
					placed, err := resolve(confiner("servers/b", tenantOfA), p, target)
					if err == nil {
						_ = placed.Close()
					}

					what := fmt.Sprintf("%s: %s of %s", when, name, p)
					require.ErrorIs(t, err, ErrPathOutsideConfinement, what)
					assert.NotErrorIs(t, err, wrong, what)
					assert.Equal(t, ErrPathOutsideConfinement.Error(), err.Error(), what)
				}
			}
		}
	}

	outside(t, Tenant{uid: owner + 1, gid: 4242, known: true}, "of another user", ErrServerDirOwner)

	release, err := HoldServerDir(context.Background(), workDir, "servers/a", nil)
	require.NoError(t, err)

	outside(t, own, "held", ErrServerDirHeld)

	for _, p := range []string{"servers/a/sub/inner.txt", "shortcut/inner.txt"} {
		for name, resolve := range resolvers {
			placed, err := resolve(confiner("servers/a/sub", own), p, TargetEntry)
			if err == nil {
				_ = placed.Close()
			}

			assertHeld(t, err, "the root lies in the held directory: "+name+" of "+p)
		}
	}

	release()

	placed, err := confiner("servers/a/sub", own).Resolve("shortcut/inner.txt", TargetEntry)
	require.NoError(t, err)

	defer placed.Close()

	assert.Equal(t, "servers/a/sub", placed.Scope)
	assert.Equal(t, own, placed.Tenant)

	content, err := placed.Root.ReadFile(placed.Rel)
	require.NoError(t, err)
	assert.Equal(t, "inner", string(content))
}
