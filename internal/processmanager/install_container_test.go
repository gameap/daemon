//go:build linux || darwin || windows

package processmanager

import (
	"bytes"
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/gameap/daemon/internal/app/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestResolveInstallUser(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		configured string
		uid        string
		gid        string
		want       installUser
	}{
		{
			name: "user_of_the_game_server",
			uid:  "1002",
			gid:  "1003",
			want: installUser{spec: "1002:1003", uid: 1002, gid: 1003},
		},
		{
			name: "game_server_runs_as_root",
			uid:  "0",
			gid:  "0",
			want: installUser{spec: "0:0", root: true},
		},
		{
			name:       "blank_configuration",
			configured: "  ",
			uid:        "1002",
			gid:        "1002",
			want:       installUser{spec: "1002:1002", uid: 1002, gid: 1002},
		},
		{
			name:       "root_by_name",
			configured: "root",
			uid:        "1002",
			gid:        "1002",
			want:       installUser{spec: "root", explicit: true, root: true},
		},
		{
			name:       "root_by_number",
			configured: "0",
			uid:        "1002",
			gid:        "1002",
			want:       installUser{spec: "0", explicit: true, root: true},
		},
		{
			name:       "root_with_a_group",
			configured: " 0:1000 ",
			uid:        "1002",
			gid:        "1002",
			want:       installUser{spec: "0:1000", explicit: true, root: true, gid: 1000},
		},
		{
			name:       "root_by_name_with_a_group",
			configured: "root:root",
			uid:        "1002",
			gid:        "1002",
			want:       installUser{spec: "root:root", explicit: true, root: true},
		},
		{
			name:       "user_by_number",
			configured: "1000:1000",
			uid:        "1002",
			gid:        "1002",
			want:       installUser{spec: "1000:1000", explicit: true, uid: 1000, gid: 1000},
		},
		{
			name:       "user_in_the_root_group",
			configured: "1000:0",
			uid:        "1002",
			gid:        "1002",
			want:       installUser{spec: "1000:0", explicit: true, uid: 1000},
		},
		{
			name:       "user_by_name",
			configured: "steam",
			uid:        "1002",
			gid:        "1002",
			want:       installUser{spec: "steam", explicit: true, named: true},
		},
		{
			name:       "user_by_name_in_a_group_by_number",
			configured: "steam:1000",
			uid:        "1002",
			gid:        "1002",
			want:       installUser{spec: "steam:1000", explicit: true, named: true, gid: 1000},
		},
		{
			name:       "user_by_number_in_a_group_by_name",
			configured: "1000:steam",
			uid:        "1002",
			gid:        "1002",
			want:       installUser{spec: "1000:steam", explicit: true, uid: 1000},
		},
		{
			name:       "negative_number",
			configured: "-1",
			uid:        "1002",
			gid:        "1002",
			want:       installUser{spec: "-1", explicit: true},
		},
		{
			name:       "group_alone",
			configured: ":1000",
			uid:        "1002",
			gid:        "1002",
			want:       installUser{spec: ":1000", explicit: true, named: true, gid: 1000},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			configured := containerConfigValue{
				value: tt.configured, key: keyDockerInstallationUser, source: containerConfigFromGameMod,
			}
			if tt.want.explicit {
				tt.want.setting = configured
			}

			got := resolveInstallUser(configured, tt.uid, tt.gid)

			assert.Equal(t, tt.want, got)
			assert.Equal(t, tt.want.root || tt.want.named, got.mayBeRoot())
		})
	}
}

// The engines take a user given as an int by number, and pass its uid on as
// 32 bits: a number they run as uid 0 is root, however it is written. A
// number out of the range of an int is a name to them.
func TestResolveInstallUser_NumbersTheEnginesRunAsRoot(t *testing.T) {
	t.Parallel()

	if strconv.IntSize < 64 {
		t.Skip("an int of 32 bits holds none of these numbers")
	}

	tests := map[string]struct {
		root  bool
		named bool
	}{
		"4294967296":           {root: true},
		"-4294967296":          {root: true},
		"-9223372036854775808": {root: true},
		"8589934592:1000":      {root: true},
		"4294967295":           {},
		"-2":                   {},
		"99999999999999999999": {named: true},
	}

	for spec, tt := range tests {
		got := resolveInstallUser(containerConfigValue{value: spec}, "1002", "1002")

		assert.Equal(t, tt.root, got.root, spec)
		assert.Equal(t, tt.named, got.named, spec)
		assert.Equal(t, tt.root || tt.named, got.mayBeRoot(), spec)
	}
}

// Root keeps the capabilities a package manager needs, and drops the ones
// that reach past the container while it runs: no device node and no file
// capability is made in the server directory of the tenant. Any other user
// drops them all.
func TestInstallUser_CapDrop(t *testing.T) {
	t.Parallel()

	tests := []struct {
		configured string
		uid        string
		want       []string
	}{
		{configured: "root", uid: "1002", want: []string{"CAP_MKNOD", "CAP_SETFCAP"}},
		{configured: "0:0", uid: "1002", want: []string{"CAP_MKNOD", "CAP_SETFCAP"}},
		{configured: "", uid: "0", want: []string{"CAP_MKNOD", "CAP_SETFCAP"}},
		{configured: "1000:1000", uid: "1002", want: []string{"ALL"}},
		{configured: "", uid: "1002", want: []string{"ALL"}},
		{configured: "steam", uid: "1002", want: []string{"ALL"}},
	}

	for _, tt := range tests {
		t.Run(tt.configured+"/"+tt.uid, func(t *testing.T) {
			t.Parallel()

			got := resolveInstallUser(containerConfigValue{value: tt.configured}, tt.uid, tt.uid).capDrop()

			assert.Equal(t, tt.want, got)
		})
	}
}

// The server directory is locked for a container that runs as root, where
// containers run on the kernel of the node: by name or number, set explicitly
// or as the user of the game server. A user given by another name is, once
// its image is found to give it uid 0: it drops every capability, and is
// root of the node all the same.
func TestInstallUser_RunsAsNodeRoot(t *testing.T) {
	t.Parallel()

	tests := []struct {
		configured string
		uid        string
		imageRoot  bool
		want       bool
	}{
		{configured: "root", uid: "1002", want: true},
		{configured: "0:1000", uid: "1002", want: true},
		{configured: "", uid: "0", want: true},
		{configured: "1000:1000", uid: "1002"},
		{configured: "", uid: "1002"},
		{configured: "steam", uid: "1002"},
		{configured: "steam", uid: "1002", imageRoot: true, want: true},
	}

	for _, tt := range tests {
		t.Run(fmt.Sprintf("%s/%s/image_root_%t", tt.configured, tt.uid, tt.imageRoot), func(t *testing.T) {
			t.Parallel()

			u := resolveInstallUser(containerConfigValue{value: tt.configured}, tt.uid, tt.uid)
			u.imageRoot = tt.imageRoot

			assert.Equal(t, tt.want && containerRootIsNodeRoot, u.runsAsNodeRoot())
		})
	}
}

// Every file a container that runs as a user of the node other than root
// makes belongs to the uid the engines run it as: the one given by number,
// passed on as 32 bits, or the one the image gives a name. That uid is not
// known for root, for a name the image has not been asked about, and where
// containers run in a virtual machine.
func TestInstallUser_NodeUID(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		configured string
		uid        string
		imageRoot  bool
		imageUID   *int
		want       int
		known      bool
	}{
		{name: "game_server_user", uid: "1002", want: 1002, known: true},
		{name: "number", configured: "1000:1000", uid: "1002", want: 1000, known: true},
		{name: "number_without_a_group", configured: "1000", uid: "1002", want: 1000, known: true},
		{name: "negative_number", configured: "-2:1000", uid: "1002", want: engineUID(-2), known: true},
		{name: "name_the_image_gives_a_uid", configured: "steam", uid: "1002", imageUID: new(1000), want: 1000, known: true},
		{name: "name_not_looked_up", configured: "steam", uid: "1002"},
		{name: "name_the_image_gives_uid_0", configured: "steam", uid: "1002", imageRoot: true},
		{name: "root", configured: "root", uid: "1002"},
		{name: "uid_0", configured: "0:1000", uid: "1002"},
		{name: "server_without_a_user", uid: "0"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			u := resolveInstallUser(containerConfigValue{value: tt.configured}, tt.uid, tt.uid)
			u.imageRoot = tt.imageRoot
			u.imageUID = tt.imageUID

			uid, known := u.nodeUID()

			assert.Equal(t, tt.known && containerRootIsNodeRoot, known)

			if known {
				assert.Equal(t, tt.want, uid)
			}
		})
	}
}

// The engines pass a uid on as 32 bits.
func TestEngineUID(t *testing.T) {
	t.Parallel()

	assert.Equal(t, 1000, engineUID(1000))
	assert.Equal(t, 0, engineUID(0))
	assert.Equal(t, uint32(4294967294), uint32(engineUID(-2)))
}

// Where the engine runs containers as root of the node and the daemon is not
// root, a refusal tells every way the installation runs: by a daemon that runs
// as root, and otherwise as a user that is not root, which the setting that
// asked for root, or for a user only the image knows, is changed to.
func TestInstallUser_EngineRefusal(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		configured containerConfigValue
		uid        string
		want       string
	}{
		{
			name:       "root_in_the_server_variables",
			configured: containerConfigValue{value: "root", key: keyDockerInstallationUser, source: containerConfigFromServerVars},
			uid:        "1002",
			want: "a script that needs root, to install packages or change owners, runs once the daemon runs as " +
				"root; one that needs no root installs as the user the game server runs as once " +
				"docker_installation_user is removed from the server variables",
		},
		{
			name:       "root_in_the_game_mod_metadata",
			configured: containerConfigValue{value: "0:0", key: keyDockerInstallationUser, source: containerConfigFromGameMod},
			uid:        "1002",
			want: "a script that needs root, to install packages or change owners, runs once the daemon runs as " +
				"root; one that needs no root installs as the user the game server runs as once " +
				"docker_installation_user is removed from the game mod metadata, as an empty server variable does " +
				"not override it",
		},
		{
			name:       "user_by_name",
			configured: containerConfigValue{value: "steam", key: keyDockerInstallationUser, source: containerConfigFromGameMod},
			uid:        "1002",
			want: "it runs once the daemon runs as root, or once docker_installation_user in the game mod metadata " +
				"is a numeric uid:gid",
		},
		{
			name: "game_server_runs_as_root",
			uid:  "0",
			want: "it runs once the daemon runs as root, or once the game server has a user other than root",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			assert.Equal(t, tt.want, resolveInstallUser(tt.configured, tt.uid, tt.uid).engineRefusal())
		})
	}
}

func TestChmodMode(t *testing.T) {
	t.Parallel()

	tests := map[os.FileMode]string{
		0:                                     "0000",
		0o755:                                 "0755",
		os.ModeDir | 0o700:                    "0700",
		os.ModeDir | os.ModeSetgid | 0o775:    "2775",
		os.ModeSetuid | 0o755:                 "4755",
		os.ModeDir | os.ModeSticky | 0o777:    "1777",
		os.ModeSetuid | os.ModeSetgid | 0o711: "6711",
	}

	for mode, want := range tests {
		assert.Equal(t, want, chmodMode(mode), mode.String())
	}
}

func TestInstallUser_WarnRoot(t *testing.T) {
	t.Parallel()

	out := &bytes.Buffer{}
	resolveInstallUser(containerConfigValue{
		value: "0:0", key: keyDockerInstallationUser, source: containerConfigFromServerVars,
	}, "1002", "1002").warnRoot(out)
	assert.Equal(t,
		"Warning: the installation container runs as root, as docker_installation_user \"0:0\" in the server "+
			"variables asks. A script that needs no root installs as the user the game server runs as once "+
			"docker_installation_user is removed from the server variables.\n",
		out.String(),
	)

	out.Reset()
	resolveInstallUser(containerConfigValue{
		value: "root", key: keyDockerInstallationUser, source: containerConfigFromGameMod,
	}, "1002", "1002").warnRoot(out)
	assert.Equal(t,
		"Warning: the installation container runs as root, as docker_installation_user \"root\" in the game mod "+
			"metadata asks. A script that needs no root installs as the user the game server runs as once "+
			"docker_installation_user is removed from the game mod metadata, as an empty server variable does "+
			"not override it.\n",
		out.String(),
	)

	out.Reset()
	resolveInstallUser(containerConfigValue{}, "0", "0").warnRoot(out)
	assert.Equal(t,
		"Warning: the installation container runs as root (0:0), the user the game server container runs as. "+
			"Give the game server a user other than root.\n",
		out.String(),
	)
}

// A refused root installation tells where docker_installation_user was found,
// that a script that needs root waits for the layout and which directories to
// give to root, with the home directory of the game server user to move first
// where the work directory is among them, and how a script that needs no root
// installs at once.
func TestInstallUser_LayoutRefusal(t *testing.T) {
	t.Parallel()

	found := rootLayout{dirs: []string{"/srv/gameap", "/srv/gameap/servers"}, workDir: "/srv/gameap"}
	layout := "the work directory and every directory above the server directory belong to root and are " +
		`writable by no one else (cd -P /srv/gameap && test "$(/bin/pwd -P)" = /srv/gameap && chown 0:0 . && ` +
		`chmod go-w,go+x . && cd -P /srv/gameap/servers && test "$(/bin/pwd -P)" = /srv/gameap/servers && ` +
		"chown 0:0 . && chmod go-w,go+x .; where the work directory is also the home directory of the game server " +
		"user, as gameapctl sets it up, stop the game servers of that user and give it another home first, see " +
		`"Startup warnings" in the README of the daemon)`

	tests := []struct {
		name       string
		configured containerConfigValue
		uid        string
		want       string
	}{
		{
			name:       "root_in_the_server_variables",
			configured: containerConfigValue{value: "root", key: keyDockerInstallationUser, source: containerConfigFromServerVars},
			uid:        "1002",
			want: "into an installation container that runs as root, as docker_installation_user \"root\" in the " +
				"server variables asks, because the container engine resolves that path itself: a script that " +
				"needs root, to install packages or change owners, installs only once " + layout + "; one that " +
				"needs no root installs as the user the game server runs as once docker_installation_user is " +
				"removed from the server variables",
		},
		{
			name:       "root_in_the_game_mod_metadata",
			configured: containerConfigValue{value: "root", key: keyDockerInstallationUser, source: containerConfigFromGameMod},
			uid:        "1002",
			want: "into an installation container that runs as root, as docker_installation_user \"root\" in the " +
				"game mod metadata asks, because the container engine resolves that path itself: a script that " +
				"needs root, to install packages or change owners, installs only once " + layout + "; one that " +
				"needs no root installs as the user the game server runs as once docker_installation_user is " +
				"removed from the game mod metadata, as an empty server variable does not override it",
		},
		{
			name:       "root_in_the_game_metadata",
			configured: containerConfigValue{value: "0", key: keyDockerInstallationUser, source: containerConfigFromGame},
			uid:        "1002",
			want: "into an installation container that runs as root, as docker_installation_user \"0\" in the " +
				"game metadata asks, because the container engine resolves that path itself: a script that " +
				"needs root, to install packages or change owners, installs only once " + layout + "; one that " +
				"needs no root installs as the user the game server runs as once docker_installation_user is " +
				"removed from the game metadata, as an empty server variable does not override it",
		},
		{
			name:       "root_in_the_daemon_configuration",
			configured: containerConfigValue{value: "root", key: "installation_user", source: containerConfigFromConfig},
			uid:        "1002",
			want: "into an installation container that runs as root, as installation_user \"root\" in " +
				"process_manager.config asks, because the container engine resolves that path itself: a script " +
				"that needs root, to install packages or change owners, installs only once " + layout + "; one " +
				"that needs no root installs as the user the game server runs as once installation_user is " +
				"removed from process_manager.config, as an empty server variable does not override it",
		},
		{
			name:       "user_by_name",
			configured: containerConfigValue{value: "steam", key: keyDockerInstallationUser, source: containerConfigFromGameMod},
			uid:        "1002",
			want: "into an installation container that runs as \"steam\", a user the image may give uid 0, as " +
				"docker_installation_user in the game mod metadata asks, because the container engine resolves " +
				"that path itself: it is mounted once " + layout + ", or once docker_installation_user in the " +
				"game mod metadata is a numeric uid:gid",
		},
		{
			name: "game_server_runs_as_root",
			uid:  "0",
			want: "into an installation container that runs as root (0:0), the user the game server container " +
				"runs as, because the container engine resolves that path itself: it is mounted once " + layout +
				", or once the game server has a user other than root",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got := resolveInstallUser(tt.configured, tt.uid, tt.uid).layoutRefusal(found)

			assert.Equal(t, tt.want, got)
		})
	}
}

// A refusal lists the directories to give to root only where they are known.
func TestInstallUser_LayoutRefusalWithoutDirectories(t *testing.T) {
	t.Parallel()

	got := resolveInstallUser(containerConfigValue{}, "0", "0").layoutRefusal(rootLayout{workDir: "/srv/gameap"})

	assert.Contains(t, got, "it is mounted once the work directory and every directory above the server directory "+
		"belong to root and are writable by no one else, or once")
	assert.NotContains(t, got, "chown")
	assert.NotContains(t, got, "home directory")
}

// A refusal that leaves the work directory as it is says nothing of the home
// directory of the game server user.
func TestInstallUser_LayoutRefusalWithoutTheWorkDirectory(t *testing.T) {
	t.Parallel()

	got := resolveInstallUser(containerConfigValue{}, "0", "0").layoutRefusal(
		rootLayout{dirs: []string{"/srv/gameap/servers"}, workDir: "/srv/gameap"},
	)

	assert.Contains(t, got, `belong to root and are writable by no one else (cd -P /srv/gameap/servers && `+
		`test "$(/bin/pwd -P)" = /srv/gameap/servers && chown 0:0 . && chmod go-w,go+x .), or once`)
	assert.NotContains(t, got, "home directory")
}

// The value of a container setting is looked up in the server variables, the
// game mod metadata, the game metadata and the configuration of the daemon,
// in that order, and is reported with the key and the place it was found in.
// An empty value is not found.
func TestLookupContainerConfig(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		vars     map[string]string
		gameMod  map[string]any
		game     map[string]any
		pmConfig map[string]string
		want     containerConfigValue
	}{
		{
			name:    "server_variable",
			vars:    map[string]string{keyDockerInstallationUser: "1000"},
			gameMod: map[string]any{keyDockerInstallationUser: "root"},
			want:    containerConfigValue{value: "1000", key: keyDockerInstallationUser, source: "the server variables"},
		},
		{
			name:    "empty_server_variable",
			vars:    map[string]string{keyDockerInstallationUser: ""},
			gameMod: map[string]any{keyDockerInstallationUser: "root"},
			want:    containerConfigValue{value: "root", key: keyDockerInstallationUser, source: "the game mod metadata"},
		},
		{
			name:    "game_metadata",
			gameMod: map[string]any{keyDockerInstallationUser: ""},
			game:    map[string]any{keyDockerInstallationUser: "steam"},
			want:    containerConfigValue{value: "steam", key: keyDockerInstallationUser, source: "the game metadata"},
		},
		{
			name:     "configuration_without_the_prefix",
			pmConfig: map[string]string{"installation_user": "root", keyDockerInstallationUser: "1000"},
			want:     containerConfigValue{value: "root", key: "installation_user", source: "process_manager.config"},
		},
		{
			name:     "configuration_with_the_prefix",
			pmConfig: map[string]string{keyDockerInstallationUser: "1000"},
			want:     containerConfigValue{value: "1000", key: keyDockerInstallationUser, source: "process_manager.config"},
		},
		{
			name: "nowhere",
			want: containerConfigValue{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			cfg := &config.Config{}
			cfg.ProcessManager.Config = tt.pmConfig

			got := lookupContainerConfig(cfg, createTestServer(tt.vars, tt.gameMod, tt.game), keyDockerInstallationUser)

			assert.Equal(t, tt.want, got)
			assert.Equal(t, tt.want.value, getContainerConfig(
				cfg, createTestServer(tt.vars, tt.gameMod, tt.game), keyDockerInstallationUser,
			))
		})
	}
}

// The sweep goes by the owner of a file, and by its names: one of another user
// than the game server user may be a file of the node, a symlink, a named pipe
// or a socket as much as a regular file. After a container that ran as root,
// any user's file may be its making, and only one with more names is told
// apart. After a container confined to a user of the node other than root, one
// of any other user than that one was there before it ran. A directory has no
// names but its own, and is handed over as it is.
func TestPlanSweep(t *testing.T) {
	t.Parallel()

	const containerUID = 1000

	owner := fileOwner{uid: 1002, gid: 1002}

	tests := []struct {
		name     string
		entry    sweptEntry
		handOver bool
		confined bool
		want     sweepAction
	}{
		{
			name:     "device_node",
			entry:    sweptEntry{kind: entryDevice, nlink: 1},
			handOver: true,
			want:     sweepAction{remove: true},
		},
		{
			name:  "device_node_of_the_owner_the_daemon_does_not_hand_over_to",
			entry: sweptEntry{kind: entryDevice, uid: 1002, gid: 1002, nlink: 1},
			want:  sweepAction{remove: true},
		},
		{
			name:     "file_of_root",
			entry:    sweptEntry{kind: entryRegular, nlink: 1},
			handOver: true,
			want:     sweepAction{chown: true},
		},
		{
			name:  "file_of_root_the_daemon_does_not_hand_over",
			entry: sweptEntry{kind: entryRegular, nlink: 1},
			want:  sweepAction{},
		},
		{
			name:     "file_of_the_owner",
			entry:    sweptEntry{kind: entryRegular, uid: 1002, gid: 1002, nlink: 1},
			handOver: true,
			want:     sweepAction{},
		},
		{
			name:     "file_of_the_owner_in_another_group",
			entry:    sweptEntry{kind: entryRegular, uid: 1002, nlink: 1},
			handOver: true,
			want:     sweepAction{chown: true},
		},
		{
			name:     "set_user_id_file",
			entry:    sweptEntry{kind: entryRegular, setID: true, nlink: 1},
			handOver: true,
			want:     sweepAction{dropPrivileges: true, chown: true},
		},
		{
			name:  "set_user_id_file_the_daemon_does_not_hand_over",
			entry: sweptEntry{kind: entryRegular, setID: true, nlink: 1},
			want:  sweepAction{dropPrivileges: true},
		},
		{
			name:     "file_with_capabilities",
			entry:    sweptEntry{kind: entryRegular, capabilities: true, uid: 1002, gid: 1002, nlink: 1},
			handOver: true,
			want:     sweepAction{dropPrivileges: true},
		},
		{
			name:     "set_group_id_directory",
			entry:    sweptEntry{kind: entryDir, setID: true, nlink: 2},
			handOver: true,
			want:     sweepAction{dropPrivileges: true, chown: true},
		},
		{
			name:     "directory_with_subdirectories",
			entry:    sweptEntry{kind: entryDir, nlink: 5},
			handOver: true,
			want:     sweepAction{chown: true},
		},
		{
			name:     "symlink",
			entry:    sweptEntry{kind: entrySymlink, nlink: 1},
			handOver: true,
			want:     sweepAction{chown: true},
		},
		{
			name:     "named_pipe",
			entry:    sweptEntry{kind: entryOther, nlink: 1},
			handOver: true,
			want:     sweepAction{chown: true},
		},
		{
			name:     "file_with_more_names_of_another_user",
			entry:    sweptEntry{kind: entryRegular, nlink: 2},
			handOver: true,
			want:     sweepAction{keep: true},
		},
		{
			name:  "file_with_more_names_of_another_user_the_daemon_does_not_hand_over",
			entry: sweptEntry{kind: entryRegular, nlink: 2},
			want:  sweepAction{},
		},
		{
			name:     "symlink_with_more_names_of_another_user",
			entry:    sweptEntry{kind: entrySymlink, nlink: 2},
			handOver: true,
			want:     sweepAction{keep: true},
		},
		{
			name:     "named_pipe_or_socket_with_more_names_of_another_user",
			entry:    sweptEntry{kind: entryOther, uid: 1003, gid: 1003, nlink: 2},
			handOver: true,
			want:     sweepAction{keep: true},
		},
		{
			name:  "symlink_with_more_names_of_another_user_the_daemon_does_not_hand_over",
			entry: sweptEntry{kind: entrySymlink, nlink: 2},
			want:  sweepAction{},
		},
		{
			name:     "named_pipe_or_socket_with_more_names_of_the_owner",
			entry:    sweptEntry{kind: entryOther, uid: 1002, nlink: 2},
			handOver: true,
			want:     sweepAction{chown: true},
		},
		{
			name:     "set_user_id_file_with_more_names_of_another_user",
			entry:    sweptEntry{kind: entryRegular, setID: true, nlink: 2},
			handOver: true,
			want:     sweepAction{remove: true},
		},
		{
			name:  "file_with_capabilities_and_more_names_of_another_user",
			entry: sweptEntry{kind: entryRegular, capabilities: true, uid: 1000, gid: 1002, nlink: 3},
			want:  sweepAction{remove: true},
		},
		{
			name:     "file_with_more_names_of_the_owner",
			entry:    sweptEntry{kind: entryRegular, uid: 1002, nlink: 2},
			handOver: true,
			want:     sweepAction{chown: true},
		},
		{
			name:     "set_user_id_file_with_more_names_of_the_owner",
			entry:    sweptEntry{kind: entryRegular, setID: true, uid: 1002, gid: 1002, nlink: 2},
			handOver: true,
			want:     sweepAction{dropPrivileges: true},
		},
		{
			name:     "file_of_root_after_a_confined_container",
			entry:    sweptEntry{kind: entryRegular, nlink: 1},
			handOver: true,
			confined: true,
			want:     sweepAction{keep: true},
		},
		{
			name:     "file_of_a_third_user_after_a_confined_container",
			entry:    sweptEntry{kind: entryRegular, uid: 1003, gid: 1003, nlink: 1},
			handOver: true,
			confined: true,
			want:     sweepAction{keep: true},
		},
		{
			name:     "file_of_root_in_the_group_of_the_owner_after_a_confined_container",
			entry:    sweptEntry{kind: entryRegular, gid: 1002, nlink: 1},
			handOver: true,
			confined: true,
			want:     sweepAction{keep: true},
		},
		{
			name:     "set_user_id_file_of_root_after_a_confined_container",
			entry:    sweptEntry{kind: entryRegular, setID: true, nlink: 1},
			handOver: true,
			confined: true,
			want:     sweepAction{remove: true},
		},
		{
			name:     "file_with_capabilities_of_root_after_a_confined_container",
			entry:    sweptEntry{kind: entryRegular, capabilities: true, nlink: 1},
			handOver: true,
			confined: true,
			want:     sweepAction{remove: true},
		},
		{
			name:     "file_with_more_names_of_root_after_a_confined_container",
			entry:    sweptEntry{kind: entryRegular, nlink: 2},
			handOver: true,
			confined: true,
			want:     sweepAction{keep: true},
		},
		{
			name:     "file_of_root_after_a_confined_container_the_daemon_does_not_hand_over",
			entry:    sweptEntry{kind: entryRegular, nlink: 1},
			confined: true,
			want:     sweepAction{},
		},
		{
			name:     "set_user_id_file_of_root_after_a_confined_container_the_daemon_does_not_hand_over",
			entry:    sweptEntry{kind: entryRegular, setID: true, nlink: 1},
			confined: true,
			want:     sweepAction{remove: true},
		},
		{
			name:     "file_of_the_container_user",
			entry:    sweptEntry{kind: entryRegular, uid: containerUID, gid: containerUID, nlink: 1},
			handOver: true,
			confined: true,
			want:     sweepAction{chown: true},
		},
		{
			name:     "set_user_id_file_of_the_container_user",
			entry:    sweptEntry{kind: entryRegular, setID: true, uid: containerUID, gid: containerUID, nlink: 1},
			handOver: true,
			confined: true,
			want:     sweepAction{dropPrivileges: true, chown: true},
		},
		{
			name:     "file_with_more_names_of_the_container_user",
			entry:    sweptEntry{kind: entryRegular, uid: containerUID, gid: containerUID, nlink: 2},
			handOver: true,
			confined: true,
			want:     sweepAction{keep: true},
		},
		{
			name:     "file_of_the_owner_after_a_confined_container",
			entry:    sweptEntry{kind: entryRegular, uid: 1002, gid: 1002, nlink: 1},
			handOver: true,
			confined: true,
			want:     sweepAction{},
		},
		{
			name:     "file_of_the_owner_in_the_group_of_the_container_user",
			entry:    sweptEntry{kind: entryRegular, uid: 1002, gid: containerUID, nlink: 1},
			handOver: true,
			confined: true,
			want:     sweepAction{chown: true},
		},
		{
			name:     "directory_of_root_after_a_confined_container",
			entry:    sweptEntry{kind: entryDir, nlink: 2},
			handOver: true,
			confined: true,
			want:     sweepAction{chown: true},
		},
		{
			name:     "symlink_of_root_after_a_confined_container",
			entry:    sweptEntry{kind: entrySymlink, nlink: 1},
			handOver: true,
			confined: true,
			want:     sweepAction{keep: true},
		},
		{
			name:     "named_pipe_or_socket_of_a_third_user_after_a_confined_container",
			entry:    sweptEntry{kind: entryOther, uid: 1003, gid: 1003, nlink: 1},
			handOver: true,
			confined: true,
			want:     sweepAction{keep: true},
		},
		{
			name:     "symlink_of_root_after_a_confined_container_the_daemon_does_not_hand_over",
			entry:    sweptEntry{kind: entrySymlink, nlink: 1},
			confined: true,
			want:     sweepAction{},
		},
		{
			name:     "symlink_of_the_container_user",
			entry:    sweptEntry{kind: entrySymlink, uid: containerUID, gid: containerUID, nlink: 1},
			handOver: true,
			confined: true,
			want:     sweepAction{chown: true},
		},
		{
			name:     "named_pipe_or_socket_of_the_container_user",
			entry:    sweptEntry{kind: entryOther, uid: containerUID, gid: containerUID, nlink: 1},
			handOver: true,
			confined: true,
			want:     sweepAction{chown: true},
		},
		{
			name:     "directory_of_a_third_user_with_subdirectories_after_a_confined_container",
			entry:    sweptEntry{kind: entryDir, setID: true, uid: 1003, gid: 1003, nlink: 3},
			handOver: true,
			confined: true,
			want:     sweepAction{dropPrivileges: true, chown: true},
		},
		{
			name:     "device_node_after_a_confined_container",
			entry:    sweptEntry{kind: entryDevice, uid: containerUID, gid: containerUID, nlink: 1},
			handOver: true,
			confined: true,
			want:     sweepAction{remove: true},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			rule := sweepRule{owner: owner, handOver: tt.handOver}
			if tt.confined {
				rule.confined, rule.containerUID = true, containerUID
			}

			got := planSweep(tt.entry, rule)

			assert.Equal(t, tt.want, got)
			assert.Equal(t, tt.want != sweepAction{}, got.needed())
		})
	}
}

func TestParseFileOwner(t *testing.T) {
	t.Parallel()

	owner, err := parseFileOwner("1002", "1003")
	require.NoError(t, err)
	assert.Equal(t, fileOwner{uid: 1002, gid: 1003}, owner)

	_, err = parseFileOwner("gameap", "1003")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid uid: gameap")

	_, err = parseFileOwner("1002", "gameap")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid gid: gameap")
}

func TestSweepReport_Write(t *testing.T) {
	t.Parallel()

	many := make([]string, 0, maxListedEntries+3)
	for i := range maxListedEntries + 3 {
		many = append(many, fmt.Sprintf("f%d", i))
	}

	t.Run("nothing_swept", func(t *testing.T) {
		t.Parallel()

		out := &bytes.Buffer{}
		(&sweepReport{}).write(out, sweptAfterTheContainer, "1002:1002", true)

		assert.Empty(t, out.String())
	})

	t.Run("before_the_container", func(t *testing.T) {
		t.Parallel()

		out := &bytes.Buffer{}
		report := &sweepReport{
			swept:             true,
			handedOver:        2,
			privilegesDropped: sweptList{count: 1, paths: []string{"bin/su"}},
		}
		report.write(out, sweptBeforeTheContainer, "1002:1002", true)

		assert.Equal(t,
			"Checked the files the server directory held before the installation container started.\n"+
				"Handed 2 entries over to 1002:1002.\n"+
				"Cleared set-user-ID and set-group-ID bits and file capabilities of 1 entries: bin/su\n",
			out.String(),
		)
	})

	t.Run("handed_over", func(t *testing.T) {
		t.Parallel()

		out := &bytes.Buffer{}
		report := &sweepReport{
			swept:             true,
			handedOver:        7,
			privilegesDropped: sweptList{count: len(many), paths: many[:maxListedEntries]},
			devicesRemoved:    sweptList{count: 1, paths: []string{"dev/mem"}},
			sharedKept:        sweptList{count: 1, paths: []string{"passwd"}},
		}
		report.write(out, sweptAfterTheContainer, "1002:1002", true)

		assert.Equal(t,
			"Checked the files the installation left in the server directory.\n"+
				"Handed 7 entries over to 1002:1002.\n"+
				"Cleared set-user-ID and set-group-ID bits and file capabilities of 23 entries: "+
				"f0, f1, f2, f3, f4, f5, f6, f7, f8, f9, f10, f11, f12, f13, f14, f15, f16, f17, f18, f19 and 3 more\n"+
				"Removed device nodes 1 entries: dev/mem\n"+
				"Left their owner to files that have more names, possibly outside the tree, 1 entries: passwd\n",
			out.String(),
		)
	})

	t.Run("after_a_confined_container", func(t *testing.T) {
		t.Parallel()

		out := &bytes.Buffer{}
		report := &sweepReport{
			swept:         true,
			handedOver:    3,
			sharedRemoved: sweptList{count: 1, paths: []string{"su"}},
			sharedKept:    sweptList{count: 1, paths: []string{"passwd"}},
			otherRemoved:  sweptList{count: 1, paths: []string{"bin/sudo"}},
			otherKept:     sweptList{count: 2, paths: []string{"lib/libc.so.6", "shadow"}},
		}
		report.write(out, sweptAfterTheContainer, "1002:1002", true)

		assert.Equal(t,
			"Checked the files the installation left in the server directory.\n"+
				"Handed 3 entries over to 1002:1002.\n"+
				"Removed set-user-ID files and files with capabilities that have more names, possibly outside the "+
				"tree, 1 entries: su\n"+
				"Left their owner to files that have more names, possibly outside the tree, 1 entries: passwd\n"+
				"Removed set-user-ID files and files with capabilities of other users, which the installation "+
				"container could not have made, 1 entries: bin/sudo\n"+
				"Left their owner to files of other users, which the installation container could not have made, "+
				"2 entries: lib/libc.so.6, shadow\n",
			out.String(),
		)
	})

	t.Run("not_handed_over", func(t *testing.T) {
		t.Parallel()

		out := &bytes.Buffer{}
		report := &sweepReport{
			swept:   true,
			tooDeep: sweptList{count: 1, paths: []string{"a/b"}},
			failed:  sweptList{count: 1, paths: []string{"a/b"}},
		}
		report.write(out, sweptAfterTheContainer, "1002:1002", false)

		assert.Equal(t,
			"Checked the files the installation left in the server directory.\n"+
				"Owners are left as the container set them: the daemon does not run as root.\n"+
				"Removed, with all they held, directories nested too deep to check, 1 entries: a/b\n"+
				"Failed to check 1 entries: a/b\n",
			out.String(),
		)
	})
}

// A report is empty while it hands nothing over and lists no entry: a sweep
// of a server directory that held nothing tells nothing.
func TestSweepReport_Empty(t *testing.T) {
	t.Parallel()

	assert.True(t, (&sweepReport{}).empty())
	assert.True(t, (&sweepReport{swept: true}).empty())
	assert.False(t, (&sweepReport{swept: true, handedOver: 1}).empty())
	assert.False(t, (&sweepReport{swept: true, notHeld: sweptList{count: 1}}).empty())
	assert.False(t, (&sweepReport{swept: true, failed: sweptList{count: 1}}).empty())
	assert.False(t, (&sweepReport{swept: true, tooDeep: sweptList{count: 1}}).empty())
	assert.False(t, (&sweepReport{swept: true, sharedKept: sweptList{count: 1}}).empty())
	assert.False(t, (&sweepReport{swept: true, otherKept: sweptList{count: 1}}).empty())
	assert.False(t, (&sweepReport{swept: true, otherRemoved: sweptList{count: 1}}).empty())
}

// A path the sweep reports is told in full, or, where the tenant nested it
// longer than maxReportedPath, by the name of the entry and its depth.
func TestSweptPath_String(t *testing.T) {
	t.Parallel()

	top := sweptTop()
	assert.Equal(t, ".", top.String())
	assert.Equal(t, "maps/de_dust2.bsp", top.child("maps").child("de_dust2.bsp").String())

	longest := strings.Repeat("n", maxReportedPath)
	assert.Equal(t, longest, top.child(longest).String())
	assert.Equal(t, ".../srcds (2 levels down)", top.child(longest).child("srcds").String())

	deep := top
	for range 100 {
		deep = deep.child("dddddddddd")
	}

	assert.Equal(t, ".../srcds (101 levels down)", deep.child("srcds").String())
}

// However many entries of a kind the sweep meets, it counts them all and keeps
// the paths of the first few.
func TestSweptList_KeepsTheFirstPaths(t *testing.T) {
	t.Parallel()

	var list sweptList
	for i := range 3 * maxListedEntries {
		list.add(sweptTop().child(fmt.Sprintf("f%d", i)))
	}

	assert.Equal(t, 3*maxListedEntries, list.count)
	require.Len(t, list.paths, maxListedEntries)
	assert.Equal(t, "f0", list.paths[0])
	assert.Equal(t, fmt.Sprintf("f%d", maxListedEntries-1), list.paths[maxListedEntries-1])
}
