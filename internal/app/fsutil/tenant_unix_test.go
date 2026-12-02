//go:build linux || darwin

package fsutil

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/pkg/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// serverTenants are the game servers the node hosts, by their directories, and
// the users they run as.
type serverTenants []ServerDir

func (s serverTenants) ServerDirs() []string {
	dirs := make([]string, 0, len(s))
	for _, server := range s {
		dirs = append(dirs, server.Dir)
	}

	return dirs
}

func (s serverTenants) ServerTenants() []ServerDir {
	return s
}

// withUsers has the confiner take the users the game servers run as from
// users rather than from the node.
func withUsers(users map[string]Tenant) ConfineOption {
	return func(c *Confiner) {
		c.lookup = func(name string) (Tenant, error) {
			tenant, ok := users[name]
			if !ok {
				return Tenant{}, errors.Errorf("failed to look up the user %q the game server runs as: unknown user", name)
			}

			return tenant, nil
		}
	}
}

func ownerUID(t *testing.T, name string) uint32 {
	t.Helper()

	info, err := os.Lstat(name)
	require.NoError(t, err)

	return info.Sys().(*syscall.Stat_t).Uid
}

// panelStatus is the status gameap-api answers a request with that the daemon
// failed with msg, see its internal/daemon/file_errors.go: the first of these
// words the message holds tells the case. A message it does not know is a
// failure of the node.
func panelStatus(msg string) int {
	lower := strings.ToLower(msg)
	if strings.Contains(lower, "work directory unavailable") {
		return http.StatusInternalServerError
	}

	for _, p := range []struct {
		substr string
		status int
	}{
		{"path is outside work directory", http.StatusBadRequest},
		{"path is outside its confinement root", http.StatusBadRequest},
		{"path escapes from parent", http.StatusBadRequest},
		{"file name too long", http.StatusBadRequest},
		{"not a directory", http.StatusBadRequest},
		{"is a directory", http.StatusBadRequest},
		{"no such file or directory", http.StatusNotFound},
		{"file does not exist", http.StatusNotFound},
		{"cannot find the file specified", http.StatusNotFound},
		{"cannot find the path specified", http.StatusNotFound},
		{"permission denied", http.StatusForbidden},
		{"operation not permitted", http.StatusForbidden},
		{"access is denied", http.StatusForbidden},
		{"file exists", http.StatusConflict},
		{"already exists", http.StatusConflict},
		{"directory not empty", http.StatusConflict},
		{"directory is not empty", http.StatusConflict},
		{"text file busy", http.StatusConflict},
		{"being used by another process", http.StatusConflict},
		{"is being installed", http.StatusConflict},
		{"file too large", http.StatusRequestEntityTooLarge},
		{"no space left on device", http.StatusInsufficientStorage},
		{"not enough space on the disk", http.StatusInsufficientStorage},
		{"disk quota exceeded", http.StatusInsufficientStorage},
	} {
		if strings.Contains(lower, p.substr) {
			return p.status
		}
	}

	return http.StatusInternalServerError
}

// A request for the file manager is made for the user the game server runs
// as, whoever the directory belongs to on disk.
func TestConfiner_ServerTenants_TheTenantIsTheUserTheGameServerRunsAs(t *testing.T) {
	t.Parallel()

	workDir := confineTree(t)
	require.NoError(t, os.Symlink("servers", filepath.Join(workDir, "alias")))

	owner := ownerUID(t, filepath.Join(workDir, "servers", "a"))
	tenantA := Tenant{uid: owner, gid: 7, known: true}
	tenantNested := Tenant{uid: owner, gid: 8, known: true}

	confiner := NewConfiner(
		workDir,
		WithServerTenants(serverTenants{
			{Dir: "servers/a", User: "gs-a"},
			{Dir: "servers/a/nested", User: "gs-nested"},
			{Dir: "servers/b", User: "gs-b"},
		}),
		withUsers(map[string]Tenant{"gs-a": tenantA, "gs-nested": tenantNested, "gs-b": {uid: owner, known: true}}),
	)

	tests := []struct {
		name       string
		path       string
		target     Target
		wantScope  string
		wantTenant Tenant
	}{
		{name: "path_spelling_its_server_dir_out", path: "servers/a/own.txt", wantScope: "servers/a", wantTenant: tenantA},
		{name: "path_through_a_link_on_the_way", path: "alias/a/own.txt", wantScope: "servers/a", wantTenant: tenantA},
		{
			name: "path_in_a_nested_server_dir", path: "servers/a/nested/deep.md",
			wantScope: "servers/a/nested", wantTenant: tenantNested,
		},
		{name: "path_of_the_node", path: "steamcmd/steamcmd.sh", wantScope: "."},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			placed, err := confiner.Resolve(tt.path, TargetEntry)
			require.NoError(t, err)
			t.Cleanup(func() { _ = placed.Close() })

			assert.Equal(t, tt.wantScope, placed.Scope)
			assert.Equal(t, tt.wantTenant, placed.Tenant)
			assert.Equal(t, tt.wantTenant.IsZero(), placed.Tenant.IsZero())
		})
	}
}

// What the daemon does to a game server directory as a whole, and a confiner
// that is not told the users, keep the rule of the node: the owner of the
// directory stands for the tenant.
func TestConfiner_ServerDirs_TheRequestIsOneOfTheNode(t *testing.T) {
	t.Parallel()

	workDir := confineTree(t)

	placed, err := NewConfiner(workDir, WithServerDirs(serverDirs{"servers/a"})).Resolve("servers/a/own.txt", TargetEntry)
	require.NoError(t, err)
	t.Cleanup(func() { _ = placed.Close() })

	assert.Equal(t, "servers/a", placed.Scope)
	assert.True(t, placed.Tenant.IsZero())

	uid, err := placed.Tenant.uidIn(placed.Root)
	require.NoError(t, err)
	assert.Equal(t, ownerUID(t, filepath.Join(workDir, "servers", "a")), uid)
}

// The directory of a game server that belongs to anyone else than the user the
// game server runs as is one the tenant may have put in its place: requests
// confined to it are refused, and the refusal tells how to set it right. The
// panel answers it with 403.
func TestConfiner_ServerTenants_ADirectoryOfAnotherUserIsRefused(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		user   string
		tenant func(owner uint32) Tenant
		// wantError is the refusal, with {owner}, {uid}, {dir}, {servers},
		// {make} and {install} in it. The advice for a directory an
		// installation left locked to root, and the one to install the game
		// server again, are there where the directory is root's.
		wantError string
	}{
		{
			name: "game_server_of_a_user",
			user: "gs-a",
			tenant: func(owner uint32) Tenant {
				return Tenant{uid: owner + 1, gid: 4242, known: true}
			},
			wantError: "permission denied: the game server directory does not belong to the user the game server " +
				`runs as: "servers/a" belongs to uid {owner}, and the game server runs as gs-a, uid {uid}. ` +
				`{make} it is the directory of this game server: cd -P {dir} && /bin/pwd -P goes to it and prints ` +
				`where that is. That rules out a symlink only: a directory of another game server moved here under ` +
				`this name prints the same path. Where uid {owner} runs another game server, compare with ` +
				`ls -ld {servers}/* first. Then{install}, from there, see what in it is not of uid {uid} with: ` +
				`find . ! -user {uid}, and run: test "$(/bin/pwd -P)" = {dir} && chown -R {uid}:4242 .`,
		},
		{
			name: "game_server_of_the_user_of_the_daemon",
			user: "",
			tenant: func(owner uint32) Tenant {
				return Tenant{uid: owner + 1, gid: 4243, known: true, daemon: true}
			},
			wantError: "permission denied: the game server directory does not belong to the user the game server " +
				`runs as: "servers/a" belongs to uid {owner}, and the game server runs as the user of the daemon, ` +
				`uid {uid}. Make sure it is the directory of this game server: cd -P {dir} && /bin/pwd -P goes to it ` +
				`and prints where that is. That rules out a symlink only: a directory of another game server moved ` +
				`here under this name prints the same path. Where uid {owner} runs another game server, compare ` +
				`with ls -ld {servers}/* first. Then, from there, see what in it is not of uid {uid} with: ` +
				`find . ! -user {uid}, and run: test "$(/bin/pwd -P)" = {dir} && chown -R {uid}:4243 .`,
		},
	}

	for _, tt := range tests {
		for _, path := range []string{"servers/a/own.txt", "servers/a", "servers/a/sub/missing.txt"} {
			t.Run(tt.name+"/"+path, func(t *testing.T) {
				t.Parallel()

				workDir := confineTree(t)
				owner := ownerUID(t, filepath.Join(workDir, "servers", "a"))
				tenant := tt.tenant(owner)

				confiner := NewConfiner(
					workDir,
					WithServerTenants(serverTenants{{Dir: "servers/a", User: tt.user}}),
					withUsers(map[string]Tenant{tt.user: tenant}),
					WithRoot("servers/a"),
				)

				placed, err := confiner.Resolve(path, TargetTree)

				require.ErrorIs(t, err, ErrServerDirOwner)
				assert.Nil(t, placed)

				makeSure, install := "Make sure", ""
				if owner == 0 && !tenant.daemon {
					makeSure = "Where the output of an installation in a container says that it stays locked to " +
						"root, make sure that container no longer runs, check what the directory holds, and give " +
						"it back with the command that output gives. Otherwise, make sure"
					install = " install the game server again, or"
				}

				want := strings.NewReplacer(
					"{owner}", fmt.Sprint(owner),
					"{uid}", fmt.Sprint(tenant.uid),
					"{dir}", ShellQuote(filepath.Join(workDir, "servers", "a")),
					"{servers}", ShellQuote(filepath.Join(workDir, "servers")),
					"{make}", makeSure,
					"{install}", install,
				).Replace(tt.wantError)
				assert.Equal(t, want, err.Error())
				assert.Equal(t, http.StatusForbidden, panelStatus(err.Error()))
			})
		}
	}
}

// A path that does not spell the directory of the game server out is walked,
// and refused where the walk enters a directory of another user than the one
// the game server runs as, as one that spells it out is.
func TestConfiner_ServerTenants_ADirectoryOfAnotherUserIsRefusedOnTheWalk(t *testing.T) {
	t.Parallel()

	workDir := confineTree(t)
	require.NoError(t, os.Symlink("servers", filepath.Join(workDir, "alias")))

	owner := ownerUID(t, filepath.Join(workDir, "servers", "a"))

	confiner := NewConfiner(
		workDir,
		WithServerTenants(serverTenants{{Dir: "servers/a", User: "gs-a"}, {Dir: "servers/b", User: "gs-b"}}),
		withUsers(map[string]Tenant{"gs-a": {uid: owner + 1, known: true}, "gs-b": {uid: owner, known: true}}),
	)

	placed, err := confiner.Resolve("alias/a/own.txt", TargetEntry)

	require.ErrorIs(t, err, ErrServerDirOwner)
	assert.Contains(t, err.Error(), fmt.Sprintf("belongs to uid %d, and the game server runs as gs-a, uid %d", owner, owner+1))
	assert.Nil(t, placed)

	placed, err = confiner.Resolve("alias/b/secret.cfg", TargetEntry)
	require.NoError(t, err)
	t.Cleanup(func() { _ = placed.Close() })

	assert.Equal(t, "servers/b", placed.Scope)
	assert.Equal(t, Tenant{uid: owner, known: true}, placed.Tenant)
}

// Game servers that share their directory and run as different users have no
// tenant there, and a user that cannot be looked up is none either: nothing is
// done in their directory for the file manager.
func TestConfiner_ServerTenants_NoTenantToBeTold(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		servers   serverTenants
		wantError string
	}{
		{
			name:    "game_servers_of_different_users",
			servers: serverTenants{{Dir: "servers/a", User: "gs-a"}, {Dir: "servers/a", User: "gs-other"}},
			wantError: `game server directory "servers/a" is the directory of game servers ` +
				`that run as different users, "gs-a" and "gs-other"`,
		},
		{
			name:      "user_unknown_to_the_node",
			servers:   serverTenants{{Dir: "servers/a", User: "gs-gone"}},
			wantError: `failed to look up the user "gs-gone" the game server runs as`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			workDir := confineTree(t)
			owner := ownerUID(t, filepath.Join(workDir, "servers", "a"))

			confiner := NewConfiner(
				workDir,
				WithServerTenants(tt.servers),
				withUsers(map[string]Tenant{
					"gs-a":     {uid: owner, known: true},
					"gs-other": {uid: owner, known: true},
				}),
			)

			placed, err := confiner.Resolve("servers/a/own.txt", TargetEntry)

			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantError)
			assert.Nil(t, placed)
		})
	}
}

// The tenant of a request is the one of the game server, not whoever the
// directory belongs to: a file of anyone else with one name is read only when
// anyone may read it, and never changed. A game server root runs has the run
// of the node: a file with one name is its tenant's.
func TestOwnFile_TheTenantIsTheUserTheGameServerRunsAs(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "server.cfg"), []byte("hostname"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "rcon.cfg"), []byte("rcon_password"), 0o600))

	owner := ownerUID(t, dir)
	another := owner + 1

	if owner == 0 {
		another = testTenant
	}

	tests := []struct {
		name   string
		tenant Tenant
		// wantRefusedToRead and wantRefusedToChange are the files refused.
		wantRefusedToRead   []string
		wantRefusedToChange []string
	}{
		{name: "request_of_the_node", tenant: Tenant{}},
		{name: "tenant_owning_the_files", tenant: Tenant{uid: owner, known: true}},
		{name: "game_server_root_runs", tenant: Tenant{uid: 0, known: true}},
		{
			name:                "tenant_owning_none_of_them",
			tenant:              Tenant{uid: another, known: true},
			wantRefusedToRead:   []string{"rcon.cfg"},
			wantRefusedToChange: []string{"server.cfg", "rcon.cfg"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			root := openTestRoot(t, dir)

			for _, name := range []string{"server.cfg", "rcon.cfg"} {
				info, err := root.Lstat(name)
				require.NoError(t, err)

				file, _, err := OpenOwnFile(root, tt.tenant, name)
				if slices.Contains(tt.wantRefusedToRead, name) {
					require.ErrorIs(t, err, ErrForeignFile, name)
				} else {
					require.NoError(t, err, name)
					require.NoError(t, file.Close())
				}

				err = ChmodInRoot(root, tt.tenant, name, info.Mode().Perm())
				if slices.Contains(tt.wantRefusedToChange, name) {
					require.ErrorIs(t, err, ErrForeignFile, name)
				} else {
					require.NoError(t, err, name)
				}
			}
		})
	}
}

// The directories made for a game server are its own on a daemon that is root,
// as those of its installation are: a directory of root's in one of the game
// server user would hold files of the node, see foreign.
func TestMkdirAllFor(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		tenant Tenant
		// wantUID is the owner of the directories made, on a daemon that is
		// root.
		wantUID uint32
	}{
		{name: "tenant_of_a_game_server", tenant: Tenant{uid: testTenant, gid: testTenant, known: true}, wantUID: testTenant},
		{name: "game_server_root_runs", tenant: Tenant{uid: 0, known: true}, wantUID: 0},
		{name: "request_of_the_node", tenant: Tenant{}, wantUID: 0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			require.NoError(t, os.Mkdir(filepath.Join(dir, "cfg"), 0o755))

			daemon := ownerUID(t, dir)
			root := openTestRoot(t, dir)

			require.NoError(t, MkdirAllFor(root, tt.tenant, "cfg/maps/de", 0o750))
			require.NoError(t, MkdirAllFor(root, tt.tenant, ".", 0o750))
			require.NoError(t, MkdirAllFor(root, tt.tenant, "cfg/maps", 0o750), "a directory that is there already")

			wantUID := daemon
			if os.Geteuid() == 0 {
				wantUID = tt.wantUID
			}

			for _, name := range []string{"cfg/maps", "cfg/maps/de"} {
				info, err := os.Lstat(filepath.Join(dir, filepath.FromSlash(name)))
				require.NoError(t, err)
				require.True(t, info.IsDir())
				assert.Equal(t, wantUID, info.Sys().(*syscall.Stat_t).Uid, name)
			}

			assert.Equal(t, daemon, ownerUID(t, filepath.Join(dir, "cfg")), "a directory that was there is left as it is")
		})
	}
}

// The directories a copy makes in the directory of a game server are the
// tenant's on a daemon that is root, and those of a request of the node stay
// root's, as they were.
func TestCopyTreeAsRoot_DirectoriesMadeAreTheTenants(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("giving files away requires root")
	}

	t.Parallel()

	tests := map[string]struct {
		tenant  Tenant
		wantUID uint32
	}{
		"tenant_of_a_game_server": {tenant: Tenant{uid: testTenant, gid: testTenant, known: true}, wantUID: testTenant},
		"game_server_root_runs":   {tenant: Tenant{uid: 0, known: true}, wantUID: 0},
		"request_of_the_node":     {wantUID: 0},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			stand := givenCopyStand(t)
			require.NoError(t, os.MkdirAll(filepath.Join(stand.src, "maps", "de"), 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(stand.src, "maps", "de", "dust.bsp"), []byte("map"), 0o644))

			src, dst := openTestRoot(t, stand.src), openTestRoot(t, stand.dst)
			opts := CopyOptions{DstTenant: tt.tenant}

			require.NoError(t, CopyTree(src, ".", dst, "copies/of/src", opts))
			require.NoError(t, CopyTree(src, "game.cfg", dst, "cfgs/new/game.cfg", opts))

			for _, dir := range []string{
				"copies", "copies/of", "copies/of/src", "copies/of/src/maps", "copies/of/src/maps/de", "cfgs", "cfgs/new",
			} {
				assert.Equal(t, tt.wantUID, ownerUID(t, filepath.Join(stand.dst, filepath.FromSlash(dir))), dir)
			}

			assert.Equal(t, uint32(0), ownerUID(t, stand.dst), "a directory that was there is left as it is")
		})
	}
}

// The user a game server runs as is looked up on the node as the installation
// looks it up to give the game server its files. Where it gives no files away,
// on a daemon that is not root or to a game server with no user of its own,
// the game server runs as the user of the daemon.
func TestTenantNamed(t *testing.T) {
	t.Parallel()

	daemon := Tenant{uid: uint32(os.Geteuid()), gid: uint32(os.Getegid()), known: true, daemon: true}

	tenant, err := tenantNamed("")
	require.NoError(t, err)
	assert.Equal(t, daemon, tenant)

	if os.Geteuid() != 0 {
		tenant, err = tenantNamed("gameap-user")
		require.NoError(t, err)
		assert.Equal(t, daemon, tenant, "a daemon that is not root runs every game server as its own user")

		return
	}

	tenant, err = tenantNamed("root")
	require.NoError(t, err)
	assert.Equal(t, Tenant{uid: 0, gid: 0, known: true}, tenant)

	_, err = tenantNamed("gameap-no-such-user")
	require.Error(t, err)
	assert.Contains(t, err.Error(), `failed to look up the user "gameap-no-such-user" the game server runs as`)
}
