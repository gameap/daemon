//go:build linux || darwin

package processmanager

import (
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The command a refusal gives an operator to run as root names directories
// whose names root did not choose. Each one reaches the shell as one word, and
// nothing in a name runs: chown and chmod act on each directory in turn, from
// the directory itself.
func TestRootLayoutCommand_QuotesEveryDirectory(t *testing.T) {
	t.Parallel()

	scratch, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)

	names := []string{
		"gameap",
		"$(touch PWNED)",
		"`touch PWNED`",
		"a\nb",
		"it's; touch PWNED",
		"two  spaces",
	}

	dirs := make([]string, 0, len(names))
	for _, name := range names {
		dir := filepath.Join(scratch, "srv", name)
		require.NoError(t, os.MkdirAll(dir, 0o755))

		dirs = append(dirs, dir)
	}

	command := rootLayoutCommand(dirs)

	assert.True(t, strings.HasPrefix(command, "cd -P "+dirs[0]+" && "), command)
	assert.Contains(t, resolveInstallUser(containerConfigValue{}, "0", "0").layoutRefusal(rootLayout{dirs: dirs}),
		"("+command+")")

	args := filepath.Join(scratch, "args")

	// chown and chmod record the directory they run in and what they are given
	// instead of changing anything.
	script := `chown() { printf '%s\0' chown "$(/bin/pwd -P)" "$@" >> "$ARGS"; }; ` +
		`chmod() { printf '%s\0' chmod "$(/bin/pwd -P)" "$@" >> "$ARGS"; }; ` + command

	cmd := exec.Command("sh", "-c", script)
	cmd.Dir = scratch
	cmd.Env = append(os.Environ(), "ARGS="+args)
	output, err := cmd.CombinedOutput()
	require.NoError(t, err, string(output))

	recorded, err := os.ReadFile(args)
	require.NoError(t, err)

	want := make([]string, 0, 8*len(dirs))
	for _, dir := range dirs {
		want = append(want, "chown", dir, "0:0", ".", "chmod", dir, "go-w,go+x", ".")
	}

	assert.Equal(t, want, strings.Split(strings.TrimSuffix(string(recorded), "\x00"), "\x00"))

	require.NoError(t, filepath.WalkDir(scratch, func(path string, _ fs.DirEntry, err error) error {
		assert.NotEqual(t, "PWNED", filepath.Base(path), "a name ran as a command")

		return err
	}))
}

// The command a refusal gives an operator to run as root gives root the
// directories it names and nothing else. The game server user may have put a
// symlink in place of one of them by the time it runs, of the servers
// directory it owns, or of the work directory it owns in a sticky directory
// it may write to: the command stops there and leaves alone whatever the link
// leads to, a sticky directory and a directory only root may enter included.
// The sticky directory is one the game server user writes to through its
// group. In one every user may write to, as /tmp, Linux refuses root a symlink
// of another user where fs.protected_symlinks is set, as distributions set it,
// whatever the command does: the case would not tell the command apart.
// With nothing replaced, it gives every directory to root, and the layout
// passes. The game server user still reaches its server directory and
// steamcmd_path in the work directory, also where the work directory is the
// home useradd -m made it, 0700 or 0750.
func TestRootLayoutCommandAsRoot_GivesRootOnlyTheDirectoriesItNames(t *testing.T) {
	t.Parallel()
	requireRoot(t)

	const otherUID, otherGID = 1001, 1001

	tests := map[string]struct {
		// inSticky puts the work directory in a sticky directory of root that
		// the group of the game server user may write to and others may not,
		// so that the command, not fs.protected_symlinks, stops at a link in
		// it.
		inSticky bool
		// workMode is the mode of the work directory, 0755 where it is unset.
		workMode os.FileMode
		// replaced is the directory, relative to the work directory, the game
		// server user puts a symlink in place of. None where it is empty.
		replaced string
		// victimMode is the mode of the directory the symlink leads to, which
		// belongs to another user, or to root where victimRoot is set.
		victimMode os.FileMode
		victimRoot bool
	}{
		"nothing_replaced":                     {},
		"nothing_replaced_work_directory_0700": {workMode: 0o700},
		"nothing_replaced_work_directory_0750": {workMode: 0o750},
		"servers_replaced_by_a_link_to_a_directory_of_another_user": {
			replaced: "servers", victimMode: 0o775,
		},
		"servers_replaced_by_a_link_to_a_sticky_directory": {
			replaced: "servers", victimMode: os.ModeSticky | 0o777,
		},
		"servers_replaced_by_a_link_to_a_directory_only_root_may_enter": {
			replaced: "servers", victimMode: 0o700, victimRoot: true,
		},
		"work_directory_in_a_sticky_directory_replaced_by_a_link": {
			inSticky: true, replaced: ".", victimMode: 0o775,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			// The temporary directory of a test is closed to the game server
			// user, who has to reach the directories it replaces.
			base, err := os.MkdirTemp("", "gameap-root-layout-")
			require.NoError(t, err)
			t.Cleanup(func() { _ = os.RemoveAll(base) })
			require.NoError(t, os.Chmod(base, 0o755))

			base, err = filepath.EvalSymlinks(base)
			require.NoError(t, err)

			parent := base
			if tt.inSticky {
				parent = filepath.Join(base, "tmp")
				require.NoError(t, os.Mkdir(parent, 0o755))
				require.NoError(t, os.Chown(parent, 0, tenantGID))
				require.NoError(t, os.Chmod(parent, os.ModeSticky|0o775))
			}

			work := filepath.Join(parent, "gameap")
			servers := filepath.Join(work, "servers")
			serverDir := filepath.Join(servers, "test")
			steamcmd := filepath.Join(work, "steamcmd")
			require.NoError(t, os.MkdirAll(serverDir, 0o755))
			require.NoError(t, os.Mkdir(steamcmd, 0o755))

			for _, dir := range []string{work, servers, serverDir, steamcmd} {
				require.NoError(t, os.Chown(dir, tenantUID, tenantGID))
			}

			if tt.workMode != 0 {
				require.NoError(t, os.Chmod(work, tt.workMode))
			}

			victimOwner := [2]int{otherUID, otherGID}
			if tt.victimRoot {
				victimOwner = [2]int{0, 0}
			}

			victim := filepath.Join(base, "victim")
			require.NoError(t, os.Mkdir(victim, 0o755))
			require.NoError(t, os.Chmod(victim, tt.victimMode))
			require.NoError(t, os.Chown(victim, victimOwner[0], victimOwner[1]))

			found, err := checkRootMountLayout(work, serverDir)
			require.ErrorIs(t, err, errUnsafeMountLayout)
			require.Equal(t, []string{work, servers}, found.dirs)

			command := rootLayoutCommand(found.dirs)

			if tt.replaced == "" {
				output, err := exec.Command("sh", "-c", command).CombinedOutput()
				require.NoError(t, err, string(output))

				for _, dir := range found.dirs {
					got := statOf(t, dir)
					assert.Equal(t, [2]uint32{0, 0}, [2]uint32{got.Uid, got.Gid}, dir)
					assert.Zero(t, got.Mode&0o022, "%s: %o", dir, got.Mode)
				}

				_, err = checkRootMountLayout(work, serverDir)
				require.NoError(t, err)

				for _, dir := range []string{serverDir, steamcmd} {
					enter := exec.Command("sh", "-c", `cd "$1"`, "sh", dir)
					enter.Dir = "/"
					enter.SysProcAttr = &syscall.SysProcAttr{
						Credential: &syscall.Credential{Uid: tenantUID, Gid: tenantGID},
					}
					output, err := enter.CombinedOutput()
					assert.NoError(t, err, "the game server user reaches %s: %s", dir, output)
				}

				return
			}

			replaced := filepath.Join(work, tt.replaced)
			swap := exec.Command("sh", "-c", `mv "$1" "$1.real" && ln -s "$2" "$1"`, "sh", replaced, victim)
			swap.SysProcAttr = &syscall.SysProcAttr{
				Credential: &syscall.Credential{Uid: tenantUID, Gid: tenantGID},
			}
			output, err := swap.CombinedOutput()
			require.NoError(t, err, "the game server user puts a symlink in place of %s: %s", replaced, output)

			output, runErr := exec.Command("sh", "-c", command).CombinedOutput()

			assert.Equal(t, victimOwner, [2]int{ownerOf(t, victim), groupOf(t, victim)},
				"the directory the link leads to keeps its owner")

			info, err := os.Lstat(victim)
			require.NoError(t, err)
			assert.Equal(t, os.ModeDir|tt.victimMode, info.Mode(), "the directory the link leads to keeps its mode")

			got := statOf(t, replaced+".real")
			assert.Equal(t, [2]uint32{tenantUID, tenantGID}, [2]uint32{got.Uid, got.Gid},
				"the directory the link took the place of stays the game server user's")

			assert.Error(t, runErr, "the command goes on past %s: %s", replaced, output)
		})
	}
}

// A plain path is given as it is.
func TestShellQuote(t *testing.T) {
	t.Parallel()

	tests := map[string]string{
		"/srv/gameap/servers":    "/srv/gameap/servers",
		"/srv/game-ap_1.2+x@y,z": "/srv/game-ap_1.2+x@y,z",
		"":                       "''",
		"/srv/a b":               "'/srv/a b'",
		"/srv/it's":              `'/srv/it'\''s'`,
		"/srv/$HOME":             "'/srv/$HOME'",
		"/srv/~":                 "'/srv/~'",
	}

	for in, want := range tests {
		assert.Equal(t, want, shellQuote(in), in)
	}
}

// Once the walk of the path of the server directory meets a directory a user
// other than root can change, it follows no symlink: the refusal tells what
// stands on the way inside the work directory, and nothing of what the tenant's
// link names, as the walk runs as root. It gives no command, as the
// directories past the link are not known.
func TestCheckRootMountLayout_FollowsNoSymlinkOfTheTenant(t *testing.T) {
	t.Parallel()

	cwd, err := os.Getwd()
	require.NoError(t, err)

	for name, tt := range tenantLinkTargets() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			stand := givenTenantLinkStand(t, tt)
			require.NoError(t, os.Chmod(stand.work, 0o775))
			require.NoError(t, os.Chmod(stand.servers, 0o777))

			found, err := checkRootMountLayout(stand.work, filepath.Join(stand.servers, "test"))

			require.ErrorIs(t, err, errUnsafeMountLayout)
			assert.Nil(t, found.dirs, "no command without the directories past the link")

			msg := err.Error()
			assert.Contains(t, msg, strconv.Quote(stand.canonical)+" is writable by group or others (-rwxrwxr-x), "+
				strconv.Quote(filepath.Join(stand.canonical, "servers"))+" is writable by group or others (-rwxrwxrwx), "+
				strconv.Quote(filepath.Join(stand.canonical, "servers", "test"))+" is a symlink")

			for _, leak := range append(tt.mustNot, cwd) {
				assert.NotContains(t, msg, leak)
			}
		})
	}
}

// The same where the work directory and the servers directory belong to the
// tenant, as gameapctl lays them out, and the daemon runs as root.
func TestCheckRootMountLayoutAsRoot_FollowsNoSymlinkOfTheTenant(t *testing.T) {
	t.Parallel()
	requireRoot(t)

	cwd, err := os.Getwd()
	require.NoError(t, err)

	for name, tt := range tenantLinkTargets() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			stand := givenTenantLinkStand(t, tt)
			require.NoError(t, os.Chmod(filepath.Join(stand.base, "beyond"), 0o700))

			for _, dir := range []string{stand.work, stand.servers} {
				require.NoError(t, os.Chown(dir, tenantUID, tenantGID))
			}

			found, err := checkRootMountLayout(stand.work, filepath.Join(stand.servers, "test"))

			require.ErrorIs(t, err, errUnsafeMountLayout)
			assert.Nil(t, found.dirs, "no command without the directories past the link")

			msg := err.Error()
			assert.Contains(t, msg, strconv.Quote(stand.canonical)+" belongs to uid 1002, "+
				strconv.Quote(filepath.Join(stand.canonical, "servers"))+" belongs to uid 1002, "+
				strconv.Quote(filepath.Join(stand.canonical, "servers", "test"))+" is a symlink")

			for _, leak := range append(tt.mustNot, cwd) {
				assert.NotContains(t, msg, leak)
			}
		})
	}
}

type tenantLinkTarget struct {
	target func(base string) string
	// mustNot are what the refusal must not tell.
	mustNot []string
	// makeDirs are made in the servers directory.
	makeDirs []string
}

// tenantLinkTargets are what the tenant puts a symlink to in place of its
// server directory. The words the refusal must not tell appear in no name of
// a test, as the path of the work directory holds that name.
func tenantLinkTargets() map[string]tenantLinkTarget {
	targets := map[string]tenantLinkTarget{
		"name_that_runs_as_a_command": {
			target:   func(string) string { return "$(touch${IFS}PWNED)/x" },
			makeDirs: []string{"$(touch${IFS}PWNED)/x"},
			mustNot:  []string{"$(touch", "PWNED"},
		},
		"directory_out_of_the_work_directory": {
			target:  func(base string) string { return filepath.Join(base, "beyond", "hidden-dir", "x") },
			mustNot: []string{"beyond", "hidden-dir"},
		},
		"relative_link_to_nothing": {
			target:  func(string) string { return "../../beyond/absent-dir/x" },
			mustNot: []string{"beyond", "absent-dir", "no such file"},
		},
		"link_through_a_file": {
			target:  func(base string) string { return filepath.Join(base, "beyond", "passwd", "x") },
			mustNot: []string{"beyond", "passwd", "not a directory"},
		},
	}

	if runtime.GOOS == "linux" {
		targets["working_directory_of_the_daemon"] = tenantLinkTarget{
			target:  func(string) string { return "/proc/self/cwd/leaked-by-the-walk" },
			mustNot: []string{"leaked-by-the-walk", "/proc"},
		}
	}

	return targets
}

type tenantLinkStand struct {
	base      string
	work      string
	servers   string
	canonical string
}

// givenTenantLinkStand makes a work directory whose server directory is a
// symlink to what tt names, and next to it a directory no installation may
// tell anything about.
func givenTenantLinkStand(t *testing.T, tt tenantLinkTarget) tenantLinkStand {
	t.Helper()

	base := t.TempDir()
	work := filepath.Join(base, "work")
	servers := filepath.Join(work, "servers")

	require.NoError(t, os.MkdirAll(servers, 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(base, "beyond", "hidden-dir", "x"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(base, "beyond", "passwd"), []byte("root"), 0o600))

	for _, dir := range tt.makeDirs {
		require.NoError(t, os.MkdirAll(filepath.Join(servers, dir), 0o777))
	}

	require.NoError(t, os.Symlink(tt.target(base), filepath.Join(servers, "test")))

	canonical, err := filepath.EvalSymlinks(work)
	require.NoError(t, err)

	return tenantLinkStand{base: base, work: work, servers: servers, canonical: canonical}
}

// Past a directory a user other than root can change, the walk goes on through
// the directories that stand there and names every one to give to root, the
// work directory first.
func TestCheckRootMountLayout_NamesTheDirectoriesPastTheFirstUnsafeOne(t *testing.T) {
	t.Parallel()

	base := t.TempDir()
	work := filepath.Join(base, "it's work")
	servers := filepath.Join(work, "servers")
	serverDir := filepath.Join(servers, "test")

	require.NoError(t, os.MkdirAll(serverDir, 0o755))
	require.NoError(t, os.Chmod(work, 0o775))
	require.NoError(t, os.Chmod(servers, 0o777))

	canonical, err := filepath.EvalSymlinks(work)
	require.NoError(t, err)

	found, err := checkRootMountLayout(work+"/", serverDir)

	require.ErrorIs(t, err, errUnsafeMountLayout)
	assert.Equal(t, rootLayout{dirs: []string{canonical, filepath.Join(canonical, "servers")}, workDir: canonical},
		found)
	assert.True(t, strings.HasPrefix(rootLayoutCommand(found.dirs), "cd -P "+shellQuote(canonical)+" && "))
}

// The walk names no directory where the path leads through no directory a
// user other than root can change.
func TestCheckRootMountLayout_SafeLayout(t *testing.T) {
	t.Parallel()

	base := t.TempDir()
	work := filepath.Join(base, "work")
	serverDir := filepath.Join(work, "servers", "test")

	require.NoError(t, os.MkdirAll(serverDir, 0o755))
	require.NoError(t, os.Chmod(serverDir, 0o777))
	require.NoError(t, os.Symlink("work", filepath.Join(base, "link")))

	canonical, err := filepath.EvalSymlinks(work)
	require.NoError(t, err)

	for _, workDir := range []string{work, filepath.Join(base, "link")} {
		found, err := checkRootMountLayout(workDir, filepath.Join(workDir, "servers", "test"))

		require.NoError(t, err, workDir)
		assert.Empty(t, found.dirs, workDir)
		assert.Equal(t, canonical, found.workDir, "the work directory without the symlinks that lead to it")
	}
}

// The path of a server directory outside the work directory is not walked.
func TestCheckRootMountLayout_SourceOutsideTheWorkDirectory(t *testing.T) {
	t.Parallel()

	base := t.TempDir()

	_, err := checkRootMountLayout(filepath.Join(base, "work"), filepath.Join(base, "other"))

	require.ErrorIs(t, err, errMountPathOutsideWorkDir)
}
