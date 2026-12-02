package config

import (
	"io/fs"
	"maps"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"slices"

	"github.com/gameap/daemon/internal/app/fsutil"
	"github.com/gameap/gameapctl/pkg/oscore"
	"github.com/pkg/errors"
	log "github.com/sirupsen/logrus"
)

// serversDirName is the directory in work_path the server directories the
// panel creates are kept in.
const serversDirName = "servers"

// The startup checks reach the system through these, so that tests can show
// them any file system, DACL and account on any OS.
var (
	rootOnlyReachable = fsutil.RootOnlyReachable
	readDACL          = readFileDACL
	lookupAccountSID  = accountSID
	executable        = os.Executable
	currentUser       = user.Current
)

const (
	rootLayoutRisk = "Whoever can change these directories can have the daemon, which runs as root, " +
		"act on files of their choosing."
	// serversNotIsolated is part of the hint when work_path or the servers
	// directory is among the directories. Whoever can change them can swap the
	// server directories, the ones of servers of other users included. The
	// installation, update, removal and start find a server directory by its
	// name and cannot tell it from another one moved into its place. The file
	// manager looks at the owner of the server directory alone, see
	// fsutil.WithServerTenants, and not at whose the directories below it are:
	// a user who owns both work_path and the servers directory can move the
	// servers directory, with the directories of the other servers in it, into
	// the directory of their own server, where its file manager lists what those
	// hold, replaces and removes their files and changes the mode and owner of
	// their directories.
	serversNotIsolated = "Game servers that run as other su_users are not isolated from them either: they can " +
		"rename the directory of one server into the place of another's, and its installation, update, " +
		"removal and start act on what they chose. The file manager of a server looks at the owner of its " +
		"directory alone: a user who owns both work_path and its servers directory can move that directory, " +
		"with the directories of the other servers in it, into the directory of their own server, where its " +
		"file manager lists what those hold, replaces and removes their files and changes the mode and owner " +
		"of their directories."
	rootLayoutAdvice = "Recommended layout: work_path and its servers directory owned by " +
		"root:root with the permissions 0755, each server directory owned by the user of its server, " +
		"tools_path not set or outside work_path, steamcmd_path in a directory only root can change."
	gameapctlMigration = "gameapctl will provide a migration for existing nodes"

	windowsLayoutHint = "Game servers should be able to write to their own server directories only: the " +
		"directory of the daemon, its configuration and certificates, work_path itself, tools_path and " +
		"steamcmd_path should give write access to SYSTEM and Administrators alone. " +
		"gameapctl will provide a migration for existing nodes"
)

// WarnAboutUnsafeLayout logs a warning for each file and directory of the
// daemon that game servers can change although the daemon acts on it, or runs
// what it holds, with privileges they lack. It only warns: a node keeps
// working as it is configured until it is moved to a safe layout.
//
// On Linux and macOS a daemon that runs as root checks work_path, the servers
// directory in it, tools_path as configured, if it is, and steamcmd_path. On
// Windows the daemon checks whom the DACLs of its own directory, its
// configuration and certificates, work_path, the tools directory and
// steamcmd_path let write to them, and warns when the simple process manager
// runs game servers as its own account.
func WarnAboutUnsafeLayout(cfg *Config) {
	if isRootDaemon() {
		warnAboutNonRootWritablePaths(cfg)
	}

	if runtime.GOOS != "windows" {
		return
	}

	daemon := daemonAccount()

	warnAboutPathsServersCanWrite(cfg, daemon)
	warnAboutSimpleOnWindows(cfg, daemon)
}

// layoutPath is a file or directory the startup checks look at.
type layoutPath struct {
	path string
	// label says what the path is: the configuration key it comes from, or
	// what the daemon keeps there.
	label string
	// placeOnly checks only that nobody but root can put another directory in
	// its place, see fsutil.RootOnlyReachable.
	placeOnly bool
	// holdsServers tells that the server directories lie in the path.
	holdsServers bool
}

// warnAboutNonRootWritablePaths warns about the directories of a daemon that
// runs as root that a user other than root can change: the daemon writes below
// them as root, runs the tools in them as root and starts steamcmd from them.
//
// gameapctl gives work_path to the user the game servers run as, and makes it
// tools_path as well, so every node it has set up gets these warnings until it
// is moved to a layout in which root owns work_path and the servers directory.
// The daemon itself shares the steamcmd directory with the group of the game
// servers, see the README, so only the way to steamcmd_path is checked. A path
// that does not exist is left out, and so is tools_path when it is not set:
// its default lies in work_path, and the daemon keeps its tools in state_path
// instead, see RelocateUnsafeToolsPath.
func warnAboutNonRootWritablePaths(cfg *Config) {
	paths := []layoutPath{
		{label: "work_path", path: cfg.WorkPath, holdsServers: true},
		{label: "the servers directory in work_path", path: serversDir(cfg), holdsServers: true},
		{label: "tools_path", path: cfg.ConfiguredToolsPath()},
		{label: "steamcmd_path", path: cfg.SteamCMDPath, placeOnly: true},
	}

	warned, serversExposed := false, false

	for _, p := range mergeLayoutPaths(paths) {
		if !exists(p.path) {
			continue
		}

		check, change := rootOnlyWritable, "changed"
		if p.placeOnly {
			check, change = rootOnlyReachable, "replaced"
		}

		err := check(p.path)

		var nonRoot *fsutil.NonRootWritableError

		switch {
		case err == nil, errors.Is(err, fs.ErrNotExist):
		case errors.As(err, &nonRoot):
			log.Warnf("%s (%s) can be %s by a user other than root: %s", p.path, p.label, change, err)

			warned = true
			serversExposed = serversExposed || p.holdsServers
		default:
			log.WithError(err).Warnf("Failed to check whether a user other than root can change %s (%s)", p.path, p.label)
		}
	}

	if warned {
		log.Warn(rootLayoutHint(serversExposed))
	}
}

// rootLayoutHint returns the hint that follows the warnings about the
// directories of a daemon that runs as root. serversExposed tells that
// work_path or the servers directory is among them.
func rootLayoutHint(serversExposed bool) string {
	hint := rootLayoutRisk + " "
	if serversExposed {
		hint += serversNotIsolated + " "
	}

	return hint + rootLayoutAdvice + " " + homeAdvice(runtime.GOOS) + " " + gameapctlMigration
}

// tmuxKillServer ends the tmux server the game servers of the user gameap
// share. It runs as that user, as tmux kill-server run as root ends the tmux
// server of root. -L default names the default socket of that user, which a
// tmux started from a tmux session of root would not use: it takes the socket
// of that session from TMUX, which su keeps.
const tmuxKillServer = "su gameap -c 'tmux -L default kill-server'"

// homeAdvice is the part of the hint about the home directory of the user of
// the game servers, with the commands of goos.
//
// gameapctl makes work_path the home directory of that user, and so the HOME
// of every game server without a home_dir of its own. Once root owns
// work_path, as the recommended layout has it, the game servers cannot create
// the directories they keep in their home. usermod -m would move all of
// work_path into the new home, the server directories included. The tmux
// server the game servers of a user share keeps the HOME it was started with,
// so it has to be ended for the daemon to start it again with the new one.
func homeAdvice(goos string) string {
	moveHome := "install -d -o gameap -g gameap -m 0750 /home/gameap && usermod -d /home/gameap gameap " +
		"(not usermod -m, which would move all of work_path)"
	if goos == "darwin" {
		moveHome = "dscl . -create /Users/gameap NFSHomeDirectory /Users/gameap && createhomedir -c -u gameap"
	}

	return "Where work_path is also the home directory of the user of the game servers, as gameapctl sets it up, " +
		"the game servers can no longer create the directories they keep there, such as .steam, .config and " +
		".local, once root owns it. First stop the game servers of that user and, with tmux, end as that user " +
		"the tmux server they share, as it keeps the HOME it was started with: " + tmuxKillServer +
		" (tmux kill-server run as root ends the tmux server of root); then give that user another home, " +
		"for the user gameap: " + moveHome + ", and move those directories from work_path there. " +
		"A game can also get a home of its own with the home_dir metadata."
}

func serversDir(cfg *Config) string {
	if cfg.WorkPath == "" {
		return ""
	}

	return filepath.Join(cfg.WorkPath, serversDirName)
}

// mergeLayoutPaths leaves out the empty paths and merges the ones that are the
// same path checked the same way, so that each is warned about once. gameapctl
// configures work_path as tools_path, for one.
func mergeLayoutPaths(paths []layoutPath) []layoutPath {
	merged := make([]layoutPath, 0, len(paths))

	for _, p := range paths {
		if p.path == "" {
			continue
		}

		p.path = filepath.Clean(p.path)

		i := slices.IndexFunc(merged, func(m layoutPath) bool {
			return m.path == p.path && m.placeOnly == p.placeOnly
		})
		if i >= 0 {
			merged[i].label += ", " + p.label
			merged[i].holdsServers = merged[i].holdsServers || p.holdsServers

			continue
		}

		merged = append(merged, p)
	}

	return merged
}

func exists(path string) bool {
	_, err := os.Stat(path)

	return !errors.Is(err, fs.ErrNotExist)
}

// aclEntry is an access control entry of the DACL of a file or directory, as
// much of it as tells whom it lets change the file.
type aclEntry struct {
	aceType uint8
	flags   uint8
	mask    uint32
	// sid is the trustee in its string form, empty for the kinds of entries
	// that do not name one right after the mask.
	sid string
}

// The values winnt.h gives these. They are spelled out here, not taken from
// golang.org/x/sys/windows, so that the decision is made, and tested, on any
// OS.
const (
	aceTypeAccessAllowed uint8 = 0x00
	aceFlagInheritOnly   uint8 = 0x08

	fileWriteData       uint32 = 0x00000002 // FILE_ADD_FILE for a directory
	fileAppendData      uint32 = 0x00000004 // FILE_ADD_SUBDIRECTORY for a directory
	fileWriteEA         uint32 = 0x00000010
	fileDeleteChild     uint32 = 0x00000040
	fileWriteAttributes uint32 = 0x00000100
	accessDelete        uint32 = 0x00010000
	accessWriteDAC      uint32 = 0x00040000
	accessWriteOwner    uint32 = 0x00080000
	accessGenericAll    uint32 = 0x10000000
	accessGenericWrite  uint32 = 0x40000000

	// writeAccess is every right that lets a trustee change a file or a
	// directory, what it holds, or who may do so.
	writeAccess = fileWriteData | fileAppendData | fileWriteEA | fileDeleteChild | fileWriteAttributes |
		accessDelete | accessWriteDAC | accessWriteOwner | accessGenericAll | accessGenericWrite
)

// grantsWrite reports whether the entry lets its trustee change the file or
// directory whose DACL it is in. An inherit-only entry applies only to what is
// created in a directory, and a deny entry grants nothing.
func (e aclEntry) grantsWrite() bool {
	return e.aceType == aceTypeAccessAllowed && e.flags&aceFlagInheritOnly == 0 && e.mask&writeAccess != 0
}

// trustee is an account a game server of a Windows node may run as, or a
// group every such account is in.
type trustee struct {
	sid   string
	name  string
	group bool
}

const everyoneSID = "S-1-1-0"

// serverTrustees are the trustees every game server of a Windows node is
// covered by: NetworkService, which gameapctl runs them as, and the groups any
// account is in. The names are the English ones: the SIDs are what is
// compared, and Windows localizes the names.
var serverTrustees = []trustee{
	{sid: "S-1-5-20", name: oscore.WindowsNetworkServiceAccount},
	{sid: "S-1-5-32-545", name: `BUILTIN\Users`, group: true},
	{sid: "S-1-5-11", name: `NT AUTHORITY\Authenticated Users`, group: true},
	{sid: everyoneSID, name: "Everyone", group: true},
}

// writersAmong returns the trustees among watched that dacl lets change the
// file or directory it belongs to, in the order of watched.
//
// Deny entries are not weighed against the grants, so a trustee a deny entry
// holds back is named all the same: the DACLs Windows and gameapctl give the
// directories of the daemon have none, and a warning too many is better than
// one too few.
func writersAmong(dacl []aclEntry, watched []trustee) []trustee {
	writers := make([]trustee, 0, len(watched))

	for _, t := range watched {
		if slices.ContainsFunc(dacl, func(e aclEntry) bool { return e.sid == t.sid && e.grantsWrite() }) {
			writers = append(writers, t)
		}
	}

	return writers
}

// account is the account the daemon runs as.
type account struct {
	name string
	// sid is the SID of the account in its string form on Windows, where
	// user.User.Uid holds it.
	sid string
}

func daemonAccount() account {
	u, err := currentUser()
	if err != nil {
		log.WithError(err).Debug("Failed to look up the account of the daemon")

		return account{name: "the account of the daemon"}
	}

	return account{name: u.Username, sid: u.Uid}
}

// watchedTrustees returns serverTrustees and the accounts of the users
// section, which shawl and winsw run game servers as, without the account of
// the daemon itself: that it can write to its own files is no finding. An
// account whose SID cannot be looked up is left out.
func watchedTrustees(cfg *Config, daemon account) []trustee {
	watched := make([]trustee, 0, len(serverTrustees)+len(cfg.Users))
	seen := map[string]struct{}{daemon.sid: {}}

	add := func(t trustee) {
		if _, ok := seen[t.sid]; ok {
			return
		}

		seen[t.sid] = struct{}{}
		watched = append(watched, t)
	}

	for _, t := range serverTrustees {
		add(t)
	}

	for _, name := range slices.Sorted(maps.Keys(cfg.Users)) {
		sid, err := lookupAccountSID(name)
		if err != nil {
			log.WithError(err).Debugf("The account %s of the users section is not looked for in the DACLs", name)

			continue
		}

		add(trustee{sid: sid, name: name})
	}

	return watched
}

// warnAboutPathsServersCanWrite warns about the files and directories of a
// Windows node that game servers can write to while the daemon reads or runs
// them, usually as LocalSystem.
//
// gameapctl grants NetworkService full control of all of C:\gameap, the
// directory of the daemon, its configuration and certificates included, and
// runs every game server as NetworkService. Any of them can then replace the
// daemon or what it runs, and become LocalSystem once it does. Nothing the
// daemon does closes that: only other DACLs, which gameapctl is to set.
func warnAboutPathsServersCanWrite(cfg *Config, daemon account) {
	watched := watchedTrustees(cfg, daemon)
	warned := false

	for _, p := range mergeLayoutPaths(windowsLayoutPaths(cfg)) {
		if !exists(p.path) {
			continue
		}

		dacl, err := readDACL(p.path)
		if err != nil {
			log.WithError(err).Warnf("Failed to check who can change %s (%s)", p.path, p.label)

			continue
		}

		for _, writer := range writersAmong(dacl, watched) {
			who := "game servers running as this account"
			if writer.group {
				who = "every game server, whatever account it runs as,"
			}

			log.Warnf(
				"%s (%s) is writable by %s; %s can replace what the daemon runs as %s",
				p.path, p.label, writer.name, who, daemon.name,
			)

			warned = true
		}
	}

	if warned {
		log.Warn(windowsLayoutHint)
	}
}

// windowsLayoutPaths returns the files and directories the daemon on Windows
// runs, reads its configuration and credentials from, or keeps what it runs
// in.
func windowsLayoutPaths(cfg *Config) []layoutPath {
	paths := make([]layoutPath, 0, 8)

	exe, err := executable()
	if err != nil {
		log.WithError(err).Warn("Failed to find the executable of the daemon, who can change its directory is not checked")
	} else {
		paths = append(paths, layoutPath{label: "the directory of the daemon executable", path: filepath.Dir(exe)})
	}

	paths = append(paths, layoutPath{label: "the daemon configuration", path: cfg.FilePath()})

	if !cfg.IsInsecure() {
		for _, file := range []struct{ label, inline, path string }{
			{"ca_certificate_file", cfg.CACertificate, cfg.CACertificateFile},
			{"certificate_chain_file", cfg.CertificateChain, cfg.CertificateChainFile},
			{"private_key_file", cfg.PrivateKey, cfg.PrivateKeyFile},
		} {
			// An inline value takes precedence: the file is not read then.
			if file.inline == "" {
				paths = append(paths, layoutPath{label: file.label, path: file.path})
			}
		}
	}

	// The tools directory is used where it is on Windows, the default of an
	// unset tools_path included.
	toolsLabel := "tools_path"
	if cfg.ConfiguredToolsPath() == "" {
		toolsLabel = "the tools directory"
	}

	return append(paths,
		layoutPath{label: "work_path", path: cfg.WorkPath},
		layoutPath{label: toolsLabel, path: cfg.ToolsDir()},
		layoutPath{label: "steamcmd_path", path: cfg.SteamCMDPath},
	)
}

// warnAboutSimpleOnWindows warns that the simple process manager runs game
// servers as the account of the daemon. On Windows it has no way to run them
// as another account, and the daemon runs as LocalSystem, so every game
// server, and every tenant who can change its files, can do what the daemon
// can.
func warnAboutSimpleOnWindows(cfg *Config, daemon account) {
	if cfg.ProcessManager.Name != "simple" {
		return
	}

	log.Warnf(
		"process_manager simple runs game servers as the account of the daemon, %s: every game server can do "+
			"what the daemon can. shawl, the default process manager on Windows, runs them as %s or as their "+
			"own accounts from the users section",
		daemon.name, oscore.WindowsNetworkServiceAccount,
	)
}
