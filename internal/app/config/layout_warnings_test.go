package config

import (
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/gameap/daemon/internal/app/fsutil"
	"github.com/gameap/gameapctl/pkg/oscore"
	"github.com/pkg/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	systemSID           = "S-1-5-18"
	administratorsSID   = "S-1-5-32-544"
	networkServiceSID   = "S-1-5-20"
	usersSID            = "S-1-5-32-545"
	authenticatedSID    = "S-1-5-11"
	creatorOwnerSID     = "S-1-3-0"
	serverAccountSID    = "S-1-5-21-1-2-3-1001"
	fileAllAccess       = 0x001F01FF
	fileModify          = 0x001301BF
	fileReadAndExecute  = 0x001200A9
	readControlAndSync  = 0x00120000
	containerAndObject  = 0x03
	inheritedAndCI      = 0x12
	inheritOnlyAndOICI  = 0x0B
	aceTypeAccessDenied = 0x01
)

var errTest = errors.New("test error")

func allow(sid string, mask uint32) aclEntry {
	return aclEntry{aceType: aceTypeAccessAllowed, mask: mask, sid: sid}
}

func TestACLEntryGrantsWrite(t *testing.T) {
	tests := []struct {
		name  string
		entry aclEntry
		want  bool
	}{
		{name: "full control", entry: allow(networkServiceSID, fileAllAccess), want: true},
		{name: "modify", entry: allow(networkServiceSID, fileModify), want: true},
		{name: "read and execute", entry: allow(networkServiceSID, fileReadAndExecute)},
		{name: "read control and synchronize", entry: allow(networkServiceSID, readControlAndSync)},
		{name: "add a file to a directory", entry: allow(usersSID, fileWriteData), want: true},
		{name: "add a subdirectory to a directory", entry: allow(usersSID, fileAppendData), want: true},
		{name: "write extended attributes", entry: allow(usersSID, fileWriteEA), want: true},
		{name: "delete a child", entry: allow(usersSID, fileDeleteChild), want: true},
		{name: "write attributes", entry: allow(usersSID, fileWriteAttributes), want: true},
		{name: "delete", entry: allow(usersSID, accessDelete), want: true},
		{name: "change the DACL", entry: allow(usersSID, accessWriteDAC), want: true},
		{name: "take ownership", entry: allow(usersSID, accessWriteOwner), want: true},
		{name: "generic all", entry: allow(usersSID, accessGenericAll), want: true},
		{name: "generic write", entry: allow(usersSID, accessGenericWrite), want: true},
		{
			name:  "inherited by the object",
			entry: aclEntry{aceType: aceTypeAccessAllowed, flags: inheritedAndCI, mask: fileModify, sid: usersSID},
			want:  true,
		},
		{
			name:  "handed down to children and applied to the object",
			entry: aclEntry{aceType: aceTypeAccessAllowed, flags: containerAndObject, mask: fileModify, sid: usersSID},
			want:  true,
		},
		{
			name:  "inherit only",
			entry: aclEntry{aceType: aceTypeAccessAllowed, flags: inheritOnlyAndOICI, mask: fileModify, sid: usersSID},
		},
		{
			name:  "deny",
			entry: aclEntry{aceType: aceTypeAccessDenied, mask: fileAllAccess, sid: usersSID},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, tt.entry.grantsWrite())
		})
	}
}

func trusteeNames(trustees []trustee) []string {
	names := make([]string, 0, len(trustees))
	for _, t := range trustees {
		names = append(names, t.name)
	}

	return names
}

func TestWritersAmong(t *testing.T) {
	serverAccount := trustee{sid: serverAccountSID, name: "gameap-server"}
	watched := append(append([]trustee{}, serverTrustees...), serverAccount)

	tests := []struct {
		name string
		dacl []aclEntry
		want []string
	}{
		{
			// icacls C:\gameap /grant NetworkService:(OI)(CI)F /T
			name: "work directory of gameapctl",
			dacl: []aclEntry{
				allow(systemSID, fileAllAccess),
				allow(administratorsSID, fileAllAccess),
				allow(networkServiceSID, fileAllAccess),
				allow(usersSID, fileReadAndExecute),
			},
			want: []string{oscore.WindowsNetworkServiceAccount},
		},
		{
			// A directory created right in C:\ inherits Modify for
			// Authenticated Users and the right to add files for Users.
			name: "directory created in the root of a drive",
			dacl: []aclEntry{
				allow(systemSID, fileAllAccess),
				allow(administratorsSID, fileAllAccess),
				allow(usersSID, fileReadAndExecute),
				{aceType: aceTypeAccessAllowed, flags: inheritedAndCI, mask: fileAppendData, sid: usersSID},
				{aceType: aceTypeAccessAllowed, flags: inheritedAndCI, mask: fileModify, sid: authenticatedSID},
			},
			want: []string{`BUILTIN\Users`, `NT AUTHORITY\Authenticated Users`},
		},
		{
			name: "directory of the daemon in Program Files",
			dacl: []aclEntry{
				allow(systemSID, fileAllAccess),
				allow(administratorsSID, fileAllAccess),
				allow(usersSID, fileReadAndExecute),
				{aceType: aceTypeAccessAllowed, flags: inheritOnlyAndOICI, mask: accessGenericAll, sid: creatorOwnerSID},
			},
			want: []string{},
		},
		{
			name: "write granted to the account of a game server",
			dacl: []aclEntry{allow(systemSID, fileAllAccess), allow(serverAccountSID, fileModify)},
			want: []string{"gameap-server"},
		},
		{
			name: "write granted to everyone",
			dacl: []aclEntry{allow(everyoneSID, accessGenericAll)},
			want: []string{"Everyone"},
		},
		{
			name: "write handed down to what is created in the directory only",
			dacl: []aclEntry{
				allow(systemSID, fileAllAccess),
				{aceType: aceTypeAccessAllowed, flags: inheritOnlyAndOICI, mask: fileModify, sid: networkServiceSID},
			},
			want: []string{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, trusteeNames(writersAmong(tt.dacl, watched)))
		})
	}
}

func TestMergeLayoutPaths(t *testing.T) {
	merged := mergeLayoutPaths([]layoutPath{
		{label: "work_path", path: "/srv/gameap/"},
		{label: "the servers directory in work_path", path: "/srv/gameap/servers"},
		{label: "tools_path", path: "/srv/gameap"},
		{label: "steamcmd_path", path: ""},
		{label: "checked another way", path: "/srv/gameap", placeOnly: true},
	})

	assert.Equal(t, []layoutPath{
		{label: "work_path, tools_path", path: filepath.Clean("/srv/gameap")},
		{label: "the servers directory in work_path", path: filepath.Clean("/srv/gameap/servers")},
		{label: "checked another way", path: filepath.Clean("/srv/gameap"), placeOnly: true},
	}, merged)
}

func TestMergeLayoutPaths_PathTheServersLieIn(t *testing.T) {
	merged := mergeLayoutPaths([]layoutPath{
		{label: "tools_path", path: "/srv/gameap"},
		{label: "work_path", path: "/srv/gameap", holdsServers: true},
		{label: "steamcmd_path", path: "/srv/gameap"},
	})

	assert.Equal(t, []layoutPath{
		{label: "tools_path, work_path, steamcmd_path", path: filepath.Clean("/srv/gameap"), holdsServers: true},
	}, merged)
}

// givenRootOnlyReachable makes the package see a file system in which only the
// tenant directories and what lies in them are not root's, as givenRootDaemon
// does for rootOnlyWritable. A tenant directory itself is reachable.
func givenRootOnlyReachable(t *testing.T, tenantDirs ...string) {
	t.Helper()

	saved := rootOnlyReachable

	rootOnlyReachable = func(path string) error {
		if _, err := os.Lstat(path); err != nil {
			return err
		}

		for _, dir := range tenantDirs {
			if path != dir && isWithin(path, dir) {
				return &fsutil.NonRootWritableError{Path: dir, Reason: "owned by uid 1002"}
			}
		}

		return nil
	}

	t.Cleanup(func() { rootOnlyReachable = saved })
}

// The layout gameapctl leaves on Linux: work_path belongs to the user the game
// servers run as and is tools_path as well, and steamcmd lies in it.
func TestWarnAboutNonRootWritablePaths_LayoutOfGameapctl(t *testing.T) {
	workPath := givenDir(t, t.TempDir(), "srv", "gameap")
	servers := givenDir(t, workPath, "servers")
	steamcmd := givenDir(t, workPath, "steamcmd")
	givenRootDaemon(t, workPath)
	givenRootOnlyReachable(t, workPath)
	hook := givenLog(t)
	cfg := &Config{WorkPath: workPath, ToolsPath: workPath, SteamCMDPath: steamcmd}

	warnAboutNonRootWritablePaths(cfg)

	reason := ": " + workPath + " is owned by uid 1002"
	assert.Equal(t, []string{
		workPath + " (work_path, tools_path) can be changed by a user other than root" + reason,
		servers + " (the servers directory in work_path) can be changed by a user other than root" + reason,
		steamcmd + " (steamcmd_path) can be replaced by a user other than root" + reason,
		rootLayoutHint(true),
	}, warnings(hook))
}

// The layout the hint recommends: root owns work_path and the servers
// directory, the server directories belong to their users, the tools lie
// outside work_path, and the daemon shares the steamcmd directory with the
// group of the game servers.
func TestWarnAboutNonRootWritablePaths_SafeLayout(t *testing.T) {
	base := t.TempDir()
	workPath := givenDir(t, base, "srv", "gameap")
	server := givenDir(t, workPath, "servers", "cs")
	steamcmd := givenDir(t, base, "srv", "steamcmd")
	tools := givenDir(t, base, "var", "lib", "gameap-daemon", "tools")
	givenRootDaemon(t, server, steamcmd)
	givenRootOnlyReachable(t, server, steamcmd)
	hook := givenLog(t)
	cfg := &Config{WorkPath: workPath, ToolsPath: tools, SteamCMDPath: steamcmd}

	warnAboutNonRootWritablePaths(cfg)

	assert.Empty(t, warnings(hook))
}

// After RelocateUnsafeToolsPath it is tools_path as configured that tells
// about the layout.
func TestWarnAboutNonRootWritablePaths_RelocatedToolsPath(t *testing.T) {
	base := t.TempDir()
	workPath := givenDir(t, base, "srv", "gameap")
	tools := givenDir(t, workPath, "tools")
	givenRootDaemon(t, tools)
	givenRootOnlyReachable(t, tools)
	hook := givenLog(t)
	cfg := &Config{WorkPath: workPath, ToolsPath: tools, StatePath: filepath.Join(base, "state")}
	require.NoError(t, RelocateUnsafeToolsPath(cfg))
	require.NotEqual(t, tools, cfg.ToolsPath)
	hook.Reset()

	warnAboutNonRootWritablePaths(cfg)

	assert.Equal(t, []string{
		tools + " (tools_path) can be changed by a user other than root: " + tools + " is owned by uid 1002",
		rootLayoutHint(false),
	}, warnings(hook))
}

// Whoever can change work_path or its servers directory can rename the server
// directories in it, the ones of servers that run as other users included, so
// that the update and reinstall of one server act on the files of another, and
// a server starts from what they put in its place: what looks a server
// directory up by its name cannot tell. The file manager looks at the owner of
// the server directory alone: a user who owns both directories can move the
// directories of the other servers into the one of their own server, where its
// file manager lists, replaces and removes what they hold. The hint says all
// of that, and not that the file manager tells the directories apart.
func TestWarnAboutNonRootWritablePaths_ServersOfOtherUsersAreNotIsolated(t *testing.T) {
	const notIsolated = "Game servers that run as other su_users are not isolated from them either: " +
		"they can rename the directory of one server into the place of another's, and its installation, " +
		"update, removal and start act on what they chose. The file manager of a server looks at the owner " +
		"of its directory alone: a user who owns both work_path and its servers directory can move that " +
		"directory, with the directories of the other servers in it, into the directory of their own server, " +
		"where its file manager lists what those hold, replaces and removes their files and changes the mode " +
		"and owner of their directories."

	t.Run("work_path of the user of the game servers", func(t *testing.T) {
		workPath := givenDir(t, t.TempDir(), "srv", "gameap")
		givenDir(t, workPath, "servers")
		givenRootDaemon(t, workPath)
		givenRootOnlyReachable(t, workPath)
		hook := givenLog(t)

		warnAboutNonRootWritablePaths(&Config{WorkPath: workPath, ToolsPath: workPath})

		lines := warnings(hook)
		require.Len(t, lines, 3)
		assert.Contains(t, lines[2], notIsolated)
	})

	t.Run("servers directory of the user of the game servers", func(t *testing.T) {
		base := t.TempDir()
		workPath := givenDir(t, base, "srv", "gameap")
		servers := givenDir(t, workPath, "servers")
		givenRootDaemon(t, servers)
		givenRootOnlyReachable(t, servers)
		hook := givenLog(t)

		warnAboutNonRootWritablePaths(&Config{WorkPath: workPath, ToolsPath: givenDir(t, base, "var", "lib", "tools")})

		lines := warnings(hook)
		require.Len(t, lines, 2)
		assert.Equal(t,
			servers+" (the servers directory in work_path) can be changed by a user other than root: "+
				servers+" is owned by uid 1002",
			lines[0],
		)
		assert.Contains(t, lines[1], notIsolated)
	})

	t.Run("tools_path and steamcmd_path alone", func(t *testing.T) {
		base := t.TempDir()
		opt := givenDir(t, base, "opt")
		givenRootDaemon(t, opt)
		givenRootOnlyReachable(t, opt)
		hook := givenLog(t)

		warnAboutNonRootWritablePaths(&Config{
			WorkPath:     givenDir(t, base, "srv", "gameap"),
			ToolsPath:    givenDir(t, opt, "tools"),
			SteamCMDPath: givenDir(t, opt, "steamcmd"),
		})

		lines := warnings(hook)
		require.Len(t, lines, 3)
		assert.NotContains(t, lines[2], "not isolated")
		assert.Contains(t, lines[2], "Recommended layout")
	})
}

// gameapctl makes work_path the home directory of the user of the game
// servers, so a work_path of root, as the hint recommends, leaves the game
// servers a home they cannot create anything in, and usermod -m would move all
// of work_path into a new home. The hint says to give that user another home
// first, with the commands of the OS, or a home of its own to each game.
func TestRootLayoutHint_AnotherHomeForTheUserOfTheGameServers(t *testing.T) {
	t.Run("in the hint", func(t *testing.T) {
		for _, serversExposed := range []bool{true, false} {
			hint := rootLayoutHint(serversExposed)

			assert.Contains(t, hint, rootLayoutAdvice+" "+homeAdvice(runtime.GOOS)+" "+gameapctlMigration)
		}
	})

	t.Run("on Linux", func(t *testing.T) {
		advice := homeAdvice("linux")

		assert.Contains(t, advice, "Where work_path is also the home directory of the user of the game servers")
		assert.Contains(t, advice, "such as .steam, .config and .local")
		assert.Contains(t, advice,
			"install -d -o gameap -g gameap -m 0750 /home/gameap && usermod -d /home/gameap gameap "+
				"(not usermod -m, which would move all of work_path)")
		assert.Contains(t, advice, "and move those directories from work_path there")
		assert.Contains(t, advice, tmuxKillServerAsTheUser)
		assert.Contains(t, advice, "home_dir metadata")
	})

	t.Run("on macOS", func(t *testing.T) {
		advice := homeAdvice("darwin")

		assert.Contains(t, advice,
			"dscl . -create /Users/gameap NFSHomeDirectory /Users/gameap && createhomedir -c -u gameap")
		assert.NotContains(t, advice, "usermod")
		assert.Contains(t, advice, "and move those directories from work_path there")
		assert.Contains(t, advice, tmuxKillServerAsTheUser)
		assert.Contains(t, advice, "home_dir metadata")
	})
}

// The tmux server of the game servers is ended as their user, on its default
// socket: tmux kill-server run as root, as an admin reads the hint, ends the
// tmux server of root and leaves the one of the game servers running, and a
// tmux that inherits TMUX from a tmux session of root tries the socket of that
// session and fails with "permission denied".
const tmuxKillServerAsTheUser = "end as that user the tmux server they share, as it keeps the HOME it was " +
	"started with: su gameap -c 'tmux -L default kill-server' " +
	"(tmux kill-server run as root ends the tmux server of root)"

func TestWarnAboutNonRootWritablePaths_MissingPathsAreLeftOut(t *testing.T) {
	base := t.TempDir()
	tenantDir := givenDir(t, base, "srv")
	givenRootDaemon(t, tenantDir)
	givenRootOnlyReachable(t, tenantDir)
	hook := givenLog(t)
	cfg := &Config{
		WorkPath:     filepath.Join(tenantDir, "gameap"),
		ToolsPath:    filepath.Join(tenantDir, "tools"),
		SteamCMDPath: filepath.Join(tenantDir, "steamcmd"),
	}

	warnAboutNonRootWritablePaths(cfg)

	assert.Empty(t, warnings(hook))
}

func TestWarnAboutNonRootWritablePaths_CheckThatFails(t *testing.T) {
	workPath := t.TempDir()
	givenRootDaemon(t)
	rootOnlyWritable = func(string) error { return errTest }
	hook := givenLog(t)

	warnAboutNonRootWritablePaths(&Config{WorkPath: workPath})

	assert.Equal(t, []string{
		"Failed to check whether a user other than root can change " + workPath + " (work_path): test error",
	}, warnings(hook))
}

func TestWarnAboutUnsafeLayout_NonRootDaemon(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the checks of Windows run whoever the daemon is")
	}

	workPath := t.TempDir()
	givenNonRootDaemon(t)
	givenRootOnlyReachable(t, workPath)
	hook := givenLog(t)

	WarnAboutUnsafeLayout(&Config{WorkPath: workPath, ToolsPath: workPath, SteamCMDPath: workPath})

	assert.Empty(t, warnings(hook))
}

// givenWindowsNode makes the package see the system of a Windows node: the
// executable of the daemon, the DACLs of the paths, and the SIDs of accounts.
func givenWindowsNode(t *testing.T, exe string, dacls map[string][]aclEntry, sids map[string]string) {
	t.Helper()

	savedExecutable, savedReadDACL, savedLookup := executable, readDACL, lookupAccountSID

	executable = func() (string, error) { return exe, nil }

	readDACL = func(path string) ([]aclEntry, error) {
		dacl, ok := dacls[path]
		if !ok {
			return nil, errors.Wrapf(errTest, "no DACL for %s", path)
		}

		return dacl, nil
	}

	lookupAccountSID = func(name string) (string, error) {
		sid, ok := sids[name]
		if !ok {
			return "", errors.Wrapf(errTest, "no account %s", name)
		}

		return sid, nil
	}

	t.Cleanup(func() {
		executable, readDACL, lookupAccountSID = savedExecutable, savedReadDACL, savedLookup
	})
}

var localSystem = account{name: `NT AUTHORITY\SYSTEM`, sid: systemSID}

func administratorsOnly() []aclEntry {
	return []aclEntry{allow(systemSID, fileAllAccess), allow(administratorsSID, fileAllAccess)}
}

func networkServiceFullControl() []aclEntry {
	return append(administratorsOnly(), allow(networkServiceSID, fileAllAccess))
}

// The layout gameapctl leaves on Windows: NetworkService has full control of
// C:\gameap and all it holds, the daemon and its certificates included.
func TestWarnAboutPathsServersCanWrite_LayoutOfGameapctl(t *testing.T) {
	gameap := t.TempDir()
	daemonDir := givenDir(t, gameap, "daemon")
	configFile := givenFile(t, daemonDir, "gameap-daemon.yaml")
	certs := givenDir(t, daemonDir, "certs")
	ca := givenFile(t, certs, "ca.crt")
	chain := givenFile(t, certs, "server.crt")
	key := givenFile(t, certs, "server.key")
	tools := givenDir(t, gameap, "tools")
	steamcmd := givenDir(t, gameap, "steamcmd")
	givenWindowsNode(t, filepath.Join(daemonDir, "gameap-daemon.exe"), map[string][]aclEntry{
		daemonDir:  networkServiceFullControl(),
		configFile: networkServiceFullControl(),
		ca:         networkServiceFullControl(),
		chain:      networkServiceFullControl(),
		key:        networkServiceFullControl(),
		gameap:     append(networkServiceFullControl(), allow(authenticatedSID, fileModify)),
		tools:      networkServiceFullControl(),
		steamcmd:   administratorsOnly(),
	}, nil)
	hook := givenLog(t)
	cfg := &Config{
		WorkPath:             gameap,
		ToolsPath:            tools,
		SteamCMDPath:         steamcmd,
		CACertificateFile:    ca,
		CertificateChainFile: chain,
		PrivateKeyFile:       key,
		filePath:             configFile,
	}

	warnAboutPathsServersCanWrite(cfg, localSystem)

	byNetworkService := ` is writable by NT AUTHORITY\NetworkService; game servers running as this account ` +
		`can replace what the daemon runs as NT AUTHORITY\SYSTEM`
	assert.Equal(t, []string{
		daemonDir + " (the directory of the daemon executable)" + byNetworkService,
		configFile + " (the daemon configuration)" + byNetworkService,
		ca + " (ca_certificate_file)" + byNetworkService,
		chain + " (certificate_chain_file)" + byNetworkService,
		key + " (private_key_file)" + byNetworkService,
		gameap + " (work_path)" + byNetworkService,
		gameap + ` (work_path) is writable by NT AUTHORITY\Authenticated Users; every game server, ` +
			`whatever account it runs as, can replace what the daemon runs as NT AUTHORITY\SYSTEM`,
		tools + " (tools_path)" + byNetworkService,
		windowsLayoutHint,
	}, warnings(hook))
}

// With tools_path not set, the daemon on Windows keeps its tools in the tools
// directory in work_path, and checks that one.
func TestWarnAboutPathsServersCanWrite_ToolsDirectoryOfAnUnsetToolsPath(t *testing.T) {
	gameap := t.TempDir()
	daemonDir := givenDir(t, gameap, "daemon")
	configFile := givenFile(t, daemonDir, "gameap-daemon.yaml")
	tools := givenDir(t, gameap, "tools")
	givenWindowsNode(t, filepath.Join(daemonDir, "gameap-daemon.exe"), map[string][]aclEntry{
		daemonDir:  administratorsOnly(),
		configFile: administratorsOnly(),
		gameap:     administratorsOnly(),
		tools:      networkServiceFullControl(),
	}, nil)
	cfg := givenValidConfig(t)
	cfg.WorkPath = gameap
	cfg.GRPC.Insecure = true
	cfg.ProcessManager.Name = "shawl"
	cfg.filePath = configFile
	require.NoError(t, cfg.Init())
	require.Empty(t, cfg.ConfiguredToolsPath())
	hook := givenLog(t)

	warnAboutPathsServersCanWrite(cfg, localSystem)

	assert.Equal(t, []string{
		tools + ` (the tools directory) is writable by NT AUTHORITY\NetworkService; game servers running as ` +
			`this account can replace what the daemon runs as NT AUTHORITY\SYSTEM`,
		windowsLayoutHint,
	}, warnings(hook))
}

func TestWarnAboutPathsServersCanWrite_NothingToWarnAbout(t *testing.T) {
	gameap := t.TempDir()
	daemonDir := givenDir(t, gameap, "daemon")
	configFile := givenFile(t, daemonDir, "gameap-daemon.yaml")
	givenWindowsNode(t, filepath.Join(daemonDir, "gameap-daemon.exe"), map[string][]aclEntry{
		daemonDir:  administratorsOnly(),
		configFile: administratorsOnly(),
		gameap:     administratorsOnly(),
	}, nil)
	hook := givenLog(t)
	cfg := &Config{
		WorkPath:  gameap,
		ToolsPath: filepath.Join(gameap, "tools"),
		GRPC:      GRPCConfig{Insecure: true},
		filePath:  configFile,
	}

	warnAboutPathsServersCanWrite(cfg, localSystem)

	assert.Empty(t, warnings(hook))
}

// The accounts of the users section are what shawl and winsw run game
// servers as. The account of the daemon is not a finding.
func TestWarnAboutPathsServersCanWrite_AccountsOfTheUsersSection(t *testing.T) {
	gameap := t.TempDir()
	exe := filepath.Join(gameap, "gameap-daemon.exe")
	givenWindowsNode(t, exe, map[string][]aclEntry{
		gameap: append(administratorsOnly(), allow(serverAccountSID, fileModify), allow(networkServiceSID, fileModify)),
	}, map[string]string{
		"gameap-server":  serverAccountSID,
		"NetworkService": networkServiceSID,
	})
	hook := givenLog(t)
	cfg := &Config{
		WorkPath: gameap,
		GRPC:     GRPCConfig{Insecure: true},
		Users:    map[string]string{"gameap-server": "password", "missing": "password", "NetworkService": ""},
	}

	warnAboutPathsServersCanWrite(cfg, account{name: oscore.WindowsNetworkServiceAccount, sid: networkServiceSID})

	assert.Equal(t, []string{
		gameap + " (the directory of the daemon executable, work_path) is writable by gameap-server; game servers " +
			`running as this account can replace what the daemon runs as NT AUTHORITY\NetworkService`,
		windowsLayoutHint,
	}, warnings(hook))
}

// Certificate files are read only when the connection uses TLS and no inline
// value takes precedence over them.
func TestWarnAboutPathsServersCanWrite_CertificateFilesThatAreNotRead(t *testing.T) {
	certs := t.TempDir()
	ca := givenFile(t, certs, "ca.crt")
	chain := givenFile(t, certs, "server.crt")
	key := givenFile(t, certs, "server.key")
	givenWindowsNode(t, filepath.Join(t.TempDir(), "missing", "gameap-daemon.exe"), map[string][]aclEntry{
		ca:    networkServiceFullControl(),
		chain: networkServiceFullControl(),
		key:   networkServiceFullControl(),
	}, nil)
	hook := givenLog(t)

	warnAboutPathsServersCanWrite(&Config{
		CACertificateFile:    ca,
		CertificateChainFile: chain,
		PrivateKeyFile:       key,
		GRPC:                 GRPCConfig{Insecure: true},
	}, localSystem)
	warnAboutPathsServersCanWrite(&Config{
		CACertificateFile:    ca,
		CACertificate:        "inline",
		CertificateChainFile: chain,
		CertificateChain:     "inline",
		PrivateKeyFile:       key,
		PrivateKey:           "inline",
	}, localSystem)

	assert.Empty(t, warnings(hook))
}

func TestWarnAboutPathsServersCanWrite_DACLThatCannotBeRead(t *testing.T) {
	gameap := t.TempDir()
	givenWindowsNode(t, filepath.Join(t.TempDir(), "missing", "gameap-daemon.exe"), nil, nil)
	hook := givenLog(t)

	warnAboutPathsServersCanWrite(&Config{WorkPath: gameap, GRPC: GRPCConfig{Insecure: true}}, localSystem)

	assert.Equal(t, []string{
		"Failed to check who can change " + gameap + " (work_path): no DACL for " + gameap + ": test error",
	}, warnings(hook))
}

func TestWarnAboutSimpleOnWindows(t *testing.T) {
	hook := givenLog(t)
	cfg := &Config{}

	cfg.ProcessManager.Name = "shawl"
	warnAboutSimpleOnWindows(cfg, localSystem)

	cfg.ProcessManager.Name = "simple"
	warnAboutSimpleOnWindows(cfg, localSystem)

	assert.Equal(t, []string{
		`process_manager simple runs game servers as the account of the daemon, NT AUTHORITY\SYSTEM: ` +
			"every game server can do what the daemon can. shawl, the default process manager on Windows, " +
			`runs them as NT AUTHORITY\NetworkService or as their own accounts from the users section`,
	}, warnings(hook))
}

func TestDaemonAccount(t *testing.T) {
	saved := currentUser
	t.Cleanup(func() { currentUser = saved })

	currentUser = func() (*user.User, error) {
		return &user.User{Username: `NT AUTHORITY\SYSTEM`, Uid: systemSID}, nil
	}
	assert.Equal(t, localSystem, daemonAccount())

	currentUser = func() (*user.User, error) { return nil, errTest }
	assert.Equal(t, account{name: "the account of the daemon"}, daemonAccount())
}
