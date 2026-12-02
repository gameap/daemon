//go:build linux || darwin

package fsutil

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A request made for the tenant of a game server whose directory is not there
// is not one of the node: the rest of its path is not resolved from the work
// directory, through whatever the tenant puts under the name of the directory
// meanwhile. It fails as one for a file that is not there, which the panel
// answers with 404.
func TestConfiner_ServerTenants_AMissingServerDirIsNotThere(t *testing.T) {
	t.Parallel()

	tests := []struct {
		root   string
		path   string
		target Target
	}{
		{root: "servers/a", path: "servers/a/own.txt", target: TargetEntry},
		{root: "servers/a", path: "servers/a/sub/new.txt", target: TargetTree},
		{root: "servers/a", path: "servers/a", target: TargetTree},
		{root: "servers/a", path: "servers/a", target: TargetEntry},
		{root: "", path: "servers/a/own.txt", target: TargetEntry},
		{root: "servers", path: "servers/a/own.txt", target: TargetEntry},
	}

	for _, tt := range tests {
		t.Run(fmt.Sprintf("%s/%s/%d", tt.root, tt.path, tt.target), func(t *testing.T) {
			t.Parallel()

			workDir := confineTree(t)
			require.NoError(t, os.RemoveAll(filepath.Join(workDir, "servers", "a")))

			owner := ownerUID(t, filepath.Join(workDir, "servers"))

			confiner := NewConfiner(
				workDir,
				WithServerTenants(serverTenants{{Dir: "servers/a", User: "gs-a"}}),
				withUsers(map[string]Tenant{"gs-a": {uid: owner, known: true}}),
				WithRoot(tt.root),
			)

			placed, err := confiner.Resolve(tt.path, tt.target)

			require.ErrorIs(t, err, os.ErrNotExist)
			assert.Nil(t, placed)
			assert.Equal(t, http.StatusNotFound, panelStatus(err.Error()), err.Error())
		})
	}
}

// What the daemon does to a game server directory that is not there yet, an
// installation creating it, keeps the rules of the node, see
// TestConfiner_Resolve.
func TestConfiner_ServerDirs_AMissingServerDirLeavesTheEnclosingRoot(t *testing.T) {
	t.Parallel()

	workDir := confineTree(t)
	require.NoError(t, os.RemoveAll(filepath.Join(workDir, "servers", "a")))

	placed, err := NewConfiner(workDir, WithServerDirs(serverDirs{"servers/a"}), WithRoot("servers/a")).
		Resolve("servers/a/own.txt", TargetEntry)
	require.NoError(t, err)
	t.Cleanup(func() { _ = placed.Close() })

	assert.Equal(t, ".", placed.Scope)
	assert.Equal(t, "servers/a/own.txt", placed.Rel)
}

// The tenant who can write to the directory the one of its game server lies in
// can put a symlink under the name of that directory between the moment the
// directory is found missing and the one the request goes on. The request
// never goes on through it: it is refused while the directory is missing, and
// the link leads where no game server directory may be.
func TestConfiner_ServerTenants_AMissingServerDirRacedWithALink(t *testing.T) {
	t.Parallel()

	workDir := confineTree(t)
	servers := filepath.Join(workDir, "servers")
	a := filepath.Join(servers, "a")
	require.NoError(t, os.RemoveAll(a))

	owner := ownerUID(t, servers)

	confiner := NewConfiner(
		workDir,
		WithServerTenants(serverTenants{{Dir: "servers/a", User: "gs-a"}, {Dir: "servers/b", User: "gs-b"}}),
		withUsers(map[string]Tenant{"gs-a": {uid: owner, known: true}, "gs-b": {uid: owner, known: true}}),
		WithRoot("servers/a"),
	)

	done := make(chan struct{})

	var wg sync.WaitGroup

	wg.Go(func() {
		next := filepath.Join(servers, ".a-new")

		for {
			select {
			case <-done:
				return
			default:
			}

			_ = os.Symlink("b", next)
			_ = os.Rename(next, a)
			_ = os.Remove(a)
		}
	})

	placedOnce, missing, refused := 0, 0, 0

	for deadline := time.Now().Add(time.Second); time.Now().Before(deadline); {
		placed, err := confiner.Resolve("servers/a/secret.cfg", TargetEntry)

		switch {
		case err == nil:
			placedOnce++

			_ = placed.Close()
		case errors.Is(err, os.ErrNotExist):
			missing++
		default:
			refused++
		}
	}

	close(done)
	wg.Wait()

	assert.Zero(t, placedOnce, "a request is placed only in the directory of its game server")
	t.Logf("refused %d times as missing, %d times for the link", missing, refused)
}

// The directory of a game server a symlink leads to under its name, or through
// one on the way, is held against the directories no game server may have, as
// the installation holds it: one of the tenant's that holds the directories of
// other game servers, under whatever names they have by then, or the work
// directory. The refusal is one the panel answers with 403.
func TestConfiner_ServerTenants_AServerDirLinkedWhereNoGameServerMayBeIsRefused(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		link string
		// renamed has the directory of game server "b" renamed to "b.old".
		renamed bool
		path    string
		// wantError is the reason, with {work} for the work directory.
		wantError string
	}{
		{
			name: "to_the_directory_of_the_game_servers", link: ".", path: "servers/a/b/secret.cfg",
			wantError: `a symlink stands in its place and leads to where another game server, "servers/b", lies`,
		},
		{
			name: "to_the_directory_of_the_game_servers_with_the_other_one_renamed", link: ".", renamed: true,
			path:      "servers/a/b.old/secret.cfg",
			wantError: "a symlink stands in its place and leads back to the directory holding it, or above",
		},
		{
			name: "to_the_work_directory", link: "..", path: "servers/a/servers/b/secret.cfg",
			wantError: "it is the work directory",
		},
		{
			name: "to_another_game_server", link: "b", path: "servers/a/secret.cfg",
			wantError: `it is the directory of another game server, "servers/b"`,
		},
		{
			name: "into_another_game_server", link: "b/cfg", path: "servers/a/server.cfg",
			wantError: `a symlink stands in its place and leads into the directory of another game server, "servers/b"`,
		},
		{
			name: "to_the_steamcmd_directory", link: "../steamcmd", path: "servers/a/steamcmd.sh",
			wantError: "it is {work}/steamcmd or holds it, a directory of the node",
		},
	}

	for _, tt := range tests {
		for _, root := range []string{"servers/a", ""} {
			t.Run(tt.name+"/root_"+root, func(t *testing.T) {
				t.Parallel()

				workDir := confineTree(t)
				require.NoError(t, os.MkdirAll(filepath.Join(workDir, "servers", "b", "cfg"), 0o755))

				if tt.renamed {
					require.NoError(t, os.Rename(filepath.Join(workDir, "servers", "b"), filepath.Join(workDir, "servers", "b.old")))
				}

				serverDir := filepath.Join(workDir, "servers", "a")
				require.NoError(t, os.RemoveAll(serverDir))
				require.NoError(t, os.Symlink(tt.link, serverDir))

				owner := ownerUID(t, filepath.Join(workDir, "servers"))

				confiner := NewConfiner(
					workDir,
					WithServerTenants(serverTenants{{Dir: "servers/a", User: "gs-a"}, {Dir: "servers/b", User: "gs-b"}}),
					withUsers(map[string]Tenant{"gs-a": {uid: owner, known: true}, "gs-b": {uid: owner, known: true}}),
					WithReservedDirs(filepath.Join(workDir, "steamcmd")),
					WithRoot(root),
				)

				placed, err := confiner.Resolve(tt.path, TargetEntry)

				require.ErrorIs(t, err, ErrNotOwnDir)
				assert.Nil(t, placed)
				assert.Contains(t, err.Error(), `permission denied: game server directory "servers/a": `)
				assert.Contains(t, err.Error(), strings.ReplaceAll(tt.wantError, "{work}", workDir))
				assert.Equal(t, http.StatusForbidden, panelStatus(err.Error()))
			})
		}
	}
}

// A path that does not spell the directory of the game server out is walked,
// and refused where the walk enters a directory a symlink in place of the one
// of a game server leads to, as one that spells it out is.
func TestConfiner_ServerTenants_AServerDirLinkedWhereNoGameServerMayBeIsRefusedOnTheWalk(t *testing.T) {
	t.Parallel()

	workDir := confineTree(t)
	require.NoError(t, os.Symlink("servers", filepath.Join(workDir, "alias")))
	require.NoError(t, os.Rename(filepath.Join(workDir, "servers", "b"), filepath.Join(workDir, "servers", "b.old")))

	serverDir := filepath.Join(workDir, "servers", "a")
	require.NoError(t, os.RemoveAll(serverDir))
	require.NoError(t, os.Symlink(".", serverDir))

	owner := ownerUID(t, filepath.Join(workDir, "servers"))

	confiner := NewConfiner(
		workDir,
		WithServerTenants(serverTenants{{Dir: "servers/a", User: "gs-a"}, {Dir: "servers/b", User: "gs-b"}}),
		withUsers(map[string]Tenant{"gs-a": {uid: owner, known: true}, "gs-b": {uid: owner, known: true}}),
	)

	placed, err := confiner.Resolve("alias/b.old/secret.cfg", TargetEntry)

	require.ErrorIs(t, err, ErrNotOwnDir)
	assert.Nil(t, placed)
	assert.Contains(t, err.Error(), `permission denied: game server directory "servers/a": `+
		"a symlink stands in its place and leads back to the directory holding it, or above")
}

// An operator may keep the directory of a game server elsewhere in the work
// directory and link it in: requests made for its tenant are confined to the
// directory the link leads to.
func TestConfiner_ServerTenants_AServerDirLinkedInsideTheWorkDir(t *testing.T) {
	t.Parallel()

	workDir := confineTree(t)
	storage := filepath.Join(workDir, "storage", "a")
	require.NoError(t, os.MkdirAll(storage, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(storage, "server.cfg"), []byte("hostname a"), 0o644))

	serverDir := filepath.Join(workDir, "servers", "a")
	require.NoError(t, os.RemoveAll(serverDir))
	require.NoError(t, os.Symlink("../storage/a", serverDir))

	tenant := Tenant{uid: ownerUID(t, storage), gid: 7, known: true}

	confiner := NewConfiner(
		workDir,
		WithServerTenants(serverTenants{{Dir: "servers/a", User: "gs-a"}, {Dir: "servers/b", User: "gs-b"}}),
		withUsers(map[string]Tenant{"gs-a": tenant, "gs-b": {uid: tenant.uid, known: true}}),
		WithReservedDirs(filepath.Join(workDir, "steamcmd")),
		WithRoot("servers/a"),
	)

	placed, err := confiner.Resolve("servers/a/server.cfg", TargetEntry)
	require.NoError(t, err)
	t.Cleanup(func() { _ = placed.Close() })

	assert.Equal(t, "servers/a", placed.Scope)
	assert.Equal(t, tenant, placed.Tenant)

	content, err := placed.Root.ReadFile(placed.Rel)
	require.NoError(t, err)
	assert.Equal(t, "hostname a", string(content))
}

// The refusal of a directory of another user has what in it is not the
// tenant's looked at before chown -R gives it to the tenant. Installing the
// game server again is advised for a directory of root's only: it would remove
// the directory of another user, or give what it holds to the tenant as well.
// Before either, the refusal of a directory of root's sends the operator to the
// output of an installation in a container that left it locked to root: such a
// directory is given back once that container no longer runs and what it holds
// is checked.
//
// A command given the path of the directory follows whatever the tenant has
// put in its place, or on the way to it, by the time it runs. The refusal has
// the shell go to the directory once, with cd -P, and find and chown -R act on
// "." from there, the directory a symlink leads to included. chown -R runs only
// where test finds the shell in the directory of the game server, by its path
// as the daemon knows it: not in the directory root was in where cd -P failed,
// nor where a symlink led. That rules out a symlink, but not the directory of
// another game server renamed to this name, which prints the same path: the
// refusal says so, and has the operator compare it with the other directories
// where its owner runs another game server. The paths are quoted for the shell.
func TestNotTenants_TheAdvice(t *testing.T) {
	t.Parallel()

	check := func(owner uint32) string {
		return `it is the directory of this game server: cd -P /srv/gameap/servers/a && /bin/pwd -P ` +
			`goes to it and prints where that is. That rules out a symlink only: a directory of another game ` +
			`server moved here under this name prints the same path. ` +
			fmt.Sprintf(`Where uid %d runs another game server, compare with ls -ld /srv/gameap/servers/* first. `, owner)
	}

	const locked = `Where the output of an installation in a container says that it stays locked to root, ` +
		`make sure that container no longer runs, check what the directory holds, and give it back with the ` +
		`command that output gives. Otherwise, make sure `

	const guard = `test "$(/bin/pwd -P)" = /srv/gameap/servers/a && `

	tests := []struct {
		name    string
		workDir string
		user    string
		owner   uint32
		tenant  Tenant
		want    string
	}{
		{
			name: "of_root", user: "gameap", tenant: Tenant{uid: 1000, gid: 1000, known: true},
			want: `"servers/a" belongs to uid 0, and the game server runs as gameap, uid 1000. ` + locked + check(0) +
				`Then install the game server again, or, from there, see what in it is not of uid 1000 with: ` +
				`find . ! -user 1000, and run: ` + guard + `chown -R 1000:1000 .`,
		},
		{
			name: "of_another_user", user: "gameap", owner: 1001, tenant: Tenant{uid: 1000, gid: 1000, known: true},
			want: `"servers/a" belongs to uid 1001, and the game server runs as gameap, uid 1000. Make sure ` +
				check(1001) + `Then, from there, see what in it is not of uid 1000 with: find . ! -user 1000, ` +
				`and run: ` + guard + `chown -R 1000:1000 .`,
		},
		{
			name: "for_the_user_of_the_daemon", owner: 1000, tenant: Tenant{uid: 0, known: true, daemon: true},
			want: `"servers/a" belongs to uid 1000, and the game server runs as the user of the daemon, uid 0. ` +
				`Make sure ` + check(1000) + `Then, from there, see what in it is not of uid 0 with: ` +
				`find . ! -user 0, and run: ` + guard + `chown -R 0:0 .`,
		},
		{
			name: "of_root_for_the_user_of_the_daemon", tenant: Tenant{uid: 1000, gid: 1000, known: true, daemon: true},
			want: `"servers/a" belongs to uid 0, and the game server runs as the user of the daemon, uid 1000. ` +
				`Make sure ` + check(0) + `Then, from there, see what in it is not of uid 1000 with: ` +
				`find . ! -user 1000, and run: ` + guard + `chown -R 1000:1000 .`,
		},
		{
			name: "a_path_quoted_for_the_shell", workDir: `/srv/game $ap's`, user: "gameap", owner: 1001,
			tenant: Tenant{uid: 1000, gid: 1000, known: true},
			want: `"servers/a" belongs to uid 1001, and the game server runs as gameap, uid 1000. ` +
				`Make sure it is the directory of this game server: cd -P '/srv/game $ap'\''s/servers/a' && ` +
				`/bin/pwd -P goes to it and prints where that is. That rules out a symlink only: a directory of ` +
				`another game server moved here under this name prints the same path. Where uid 1001 runs another ` +
				`game server, compare with ls -ld '/srv/game $ap'\''s/servers'/* first. Then, from there, see what in ` +
				`it is not of uid 1000 with: find . ! -user 1000, and run: ` +
				`test "$(/bin/pwd -P)" = '/srv/game $ap'\''s/servers/a' && chown -R 1000:1000 .`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			b := bounds{workDir: "/srv/gameap"}
			if tt.workDir != "" {
				b.workDir = tt.workDir
			}

			err := b.notTenants("servers/a", tt.user, tt.owner, tt.tenant)

			require.ErrorIs(t, err, ErrServerDirOwner)
			assert.Equal(t, ErrServerDirOwner.Error()+": "+tt.want, err.Error())
			assert.Equal(t, http.StatusForbidden, panelStatus(err.Error()))
		})
	}
}

// The commands of the refusal, run as root one after the other from a
// directory of root's that stands for its home, the way an operator pastes
// them, hand over the directory of the game server and nothing else. Where
// cd -P fails, the shell stays in the home, and where a symlink the tenant put
// in place of the directory leads elsewhere, the home among others, the shell
// is there: test finds it out of the directory of the game server, and
// chown -R does not run.
func TestNotTenantsAsRoot_TheAdviceHandsOverTheDirectoryOfTheGameServerAlone(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("handing a directory over takes root")
	}

	t.Parallel()

	const uid, gid = 4242, 4243

	places := map[string]func(t *testing.T, server, home string){
		"missing": func(*testing.T, string, string) {},
		"dangling_symlink": func(t *testing.T, server, _ string) {
			t.Helper()
			require.NoError(t, os.Symlink("nowhere", server))
		},
		"a_file": func(t *testing.T, server, _ string) {
			t.Helper()
			require.NoError(t, os.WriteFile(server, nil, 0o644))
		},
		"symlink_to_the_home": func(t *testing.T, server, home string) {
			t.Helper()
			require.NoError(t, os.Symlink(home, server))
		},
		"the_directory": func(t *testing.T, server, _ string) {
			t.Helper()
			require.NoError(t, os.Mkdir(server, 0o750))
			require.NoError(t, os.WriteFile(filepath.Join(server, "left-by-root.log"), nil, 0o644))
		},
	}

	for name, place := range places {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			workDir := physicalTempDir(t)
			server := filepath.Join(workDir, "servers", "a")
			require.NoError(t, os.Mkdir(filepath.Dir(server), 0o755))

			home := physicalTempDir(t)
			require.NoError(t, os.WriteFile(filepath.Join(home, ".profile"), []byte("PATH=/usr/bin"), 0o644))

			place(t, server, home)

			refusal := bounds{workDir: workDir}.notTenants("servers/a", "gameap", 0, Tenant{uid: uid, gid: gid, known: true})

			cmd := exec.Command("/bin/sh", "-c", strings.Join(adviceCommands(t, refusal.Error()), "\n"))
			cmd.Dir = home
			out, _ := cmd.CombinedOutput()
			t.Logf("the commands of the refusal, run from %s:\n%s", home, out)

			for _, path := range []string{home, filepath.Join(home, ".profile")} {
				assert.Zero(t, ownerUID(t, path), "%s stays root's", path)
			}

			if name == "the_directory" {
				for _, path := range []string{server, filepath.Join(server, "left-by-root.log")} {
					assert.Equal(t, uint32(uid), ownerUID(t, path), "%s is handed over", path)
				}
			}
		})
	}
}

// adviceCommands returns the commands the refusal of a directory of another
// user gives, in the order it gives them: cd -P with /bin/pwd -P, find, and
// what hands the directory over.
func adviceCommands(t *testing.T, refusal string) []string {
	t.Helper()

	after := func(text, start string) string {
		t.Helper()

		_, rest, ok := strings.Cut(text, start)
		require.True(t, ok, "%q is not in the refusal: %s", start, refusal)

		return rest
	}
	upTo := func(text, end string) string {
		t.Helper()

		head, _, ok := strings.Cut(text, end)
		require.True(t, ok, "%q is not in the refusal: %s", end, refusal)

		return head
	}

	return []string{
		upTo(after(refusal, "it is the directory of this game server: "), " goes to it and prints"),
		upTo(after(refusal, "is not of uid 4242 with: "), ", and run: "),
		after(refusal, ", and run: "),
	}
}
