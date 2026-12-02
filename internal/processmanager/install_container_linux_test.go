//go:build linux

package processmanager

import (
	"archive/tar"
	"cmp"
	"context"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"

	"github.com/gameap/daemon/internal/app/config"
	"github.com/gameap/daemon/internal/app/fsutil"
	"github.com/pkg/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// The tenant swaps its server directory for a symlink and back while the walk
// runs, as it can in a servers directory it may write. Whatever the walk meets
// on the way, the refusal tells nothing of where the link leads.
func TestCheckRootMountLayout_TenantSwapsTheServerDirectoryDuringTheWalk(t *testing.T) {
	t.Parallel()

	base := t.TempDir()
	work := filepath.Join(base, "work")
	servers := filepath.Join(work, "servers")

	require.NoError(t, os.MkdirAll(filepath.Join(servers, "test", "game"), 0o755))
	require.NoError(t, os.Symlink("/proc/self/cwd/leaked-by-the-walk", filepath.Join(servers, "alt")))
	require.NoError(t, os.Chmod(work, 0o775))
	require.NoError(t, os.Chmod(servers, 0o777))

	cwd, err := os.Getwd()
	require.NoError(t, err)

	dirfd, err := unix.Open(servers, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	require.NoError(t, err)

	defer func() { _ = unix.Close(dirfd) }()

	var stop atomic.Bool

	swapped := make(chan error, 1)

	go func() {
		for !stop.Load() {
			if err := unix.Renameat2(dirfd, "test", dirfd, "alt", unix.RENAME_EXCHANGE); err != nil {
				swapped <- err

				return
			}
		}

		swapped <- nil
	}()

	defer func() {
		stop.Store(true)
		require.NoError(t, <-swapped)
	}()

	outcomes := map[string]int{}

	for range 3000 {
		_, err := checkRootMountLayout(work, filepath.Join(servers, "test", "game"))
		require.ErrorIs(t, err, errUnsafeMountLayout)

		msg := err.Error()
		for _, leak := range []string{"leaked-by-the-walk", "/proc", cwd} {
			if strings.Contains(msg, leak) {
				t.Fatalf("the refusal tells %q: %s", leak, msg)
			}
		}

		switch {
		case strings.Contains(msg, "is a symlink"):
			outcomes["symlink"]++
		case strings.Contains(msg, "could not be"), strings.Contains(msg, "replaced"):
			outcomes["changed"]++
		default:
			outcomes["directory"]++
		}
	}

	t.Logf("what the walk met: %v", outcomes)
}

// A container that runs as root can leave set-user-ID files of root in
// directories of root. The owner of the server directory could rename such a
// directory, or exchange it with a symlink, just as the check reaches it, and
// the check would pass it over. From before the container is created until the
// check is over, the server directory belongs to root with mode 0700, whatever
// root in the container did to it meanwhile, and the game server user renames
// nothing in it. It is then handed to the game server user, with the mode it
// had, as is everything below it.
func TestContainerInstallAsRoot_LocksTheServerDirectoryForARootContainer(t *testing.T) {
	t.Parallel()

	for engineName, newEngine := range containerEngines {
		t.Run(engineName, func(t *testing.T) {
			t.Parallel()

			stand, uid, gid := givenServerOfGameap(t, "root")
			seen := &dirStates{}

			stand.engine.beforeCreate = func() { seen.observe(t, "before the container is created", stand.serverDir) }
			stand.engine.onStart = func() {
				seen.observe(t, "when the container starts", stand.serverDir)

				assert.Error(t, runProgramAs(uid, gid, "mv", stand.path("game"), stand.path("game.moved")),
					"the game server user renames nothing in the locked server directory")

				// Root in the container leaves a set-user-ID file of root in a
				// directory of root, and gives the server directory away.
				assert.NoError(t, os.Mkdir(stand.path("bin"), 0o755))
				assert.NoError(t, os.WriteFile(stand.path("bin/su"), []byte("ELF"), 0o755))
				assert.NoError(t, os.Chmod(stand.path("bin/su"), 0o755|os.ModeSetuid))
				assert.NoError(t, os.Chown(stand.serverDir, uid, gid))
				assert.NoError(t, os.Chmod(stand.serverDir, 0o777))
			}

			out := &watchedOutput{
				match:   "Checked the files the installation left in the server directory.",
				onMatch: func() { seen.observe(t, "when the check is over", stand.serverDir) },
			}

			_, err := newEngine(t, stand.cfg, stand.engine).Install(context.Background(), stand.server, out)
			require.NoError(t, err, out.String())

			locked := dirState{mode: os.ModeDir | 0o700}
			assert.Equal(t, map[string]dirState{
				"before the container is created": locked,
				"when the container starts":       locked,
				"when the check is over":          locked,
			}, seen.all())

			assert.Contains(t, out.String(), "Locked the server directory for the container that runs as root: "+
				"it belongs to root with mode 0700 until what the container leaves in it has been checked.\n")
			assert.Contains(t, out.String(),
				fmt.Sprintf("Unlocked the server directory: it belongs to %d:%d with mode 0750.\n", uid, gid))

			for _, name := range []string{".", "game", "bin", "bin/su"} {
				assert.Equal(t, uid, ownerOf(t, stand.path(name)), name)
				assert.Equal(t, gid, groupOf(t, stand.path(name)), name)
			}

			assertMode(t, stand.serverDir, os.ModeDir|0o750)
			assertMode(t, stand.path("bin/su"), 0o755)
		})
	}
}

// Where the check fails, what it left unchecked may be a set-user-ID file of
// root: the server directory stays locked to root, and the output tells so,
// which container must no longer run, and how to give it back. An
// installation that checks it all gives it back, with mode 0700: the mode it
// had before the first lock is not known any more.
func TestContainerInstallAsRoot_ServerDirectoryStaysLockedWhereTheCheckFails(t *testing.T) {
	t.Parallel()

	for engineName, newEngine := range containerEngines {
		t.Run(engineName, func(t *testing.T) {
			t.Parallel()

			stand, uid, gid := givenServerOfGameap(t, "root")
			require.NoError(t, unix.Close(mkdirChain(t, stand.serverDir, maxSweepDepth, nil)))

			_, err, out := stand.install(t, context.Background(), newEngine)

			require.Error(t, err, out)
			assert.Contains(t, err.Error(), errSweepTooDeep.Error())
			assertLocked(t, stand.serverDir)
			assert.Contains(t, out, fmt.Sprintf("The server directory stays locked to root, as the check of what "+
				"the installation container left in it failed: the game server cannot use it until an installation "+
				"container checks it again, or until an operator checks what it holds and gives it back as root. "+
				"First make sure that the installation container, %s, no longer runs: it may write into the "+
				"directory until it stops. "+
				"Make sure it is the directory of this game server: cd -P %s && /bin/pwd -P goes to it and prints "+
				`where that is. From there, give it back: test "$(/bin/pwd -P)" = %s && chown %d:%d . && chmod 0750 .`+"\n"+
				"An installation or update of a game with installation rules, files from a repository or from "+
				"Steam, hands the directory to the game server user without this check: the files it gives lose "+
				"their set-user-ID bit, a set-group-ID bit their group may run them with and their file "+
				"capabilities, the files it keeps are removed where they have any of these, device nodes stay as "+
				"they are, and an installation container that still runs goes on writing into the directory: "+
				"check it before that.\n",
				installContainerOf(t, stand), shellQuote(stand.serverDir), shellQuote(stand.serverDir), uid, gid))
			assert.NotContains(t, out, "Unlocked")

			_, err, out = stand.install(t, context.Background(), newEngine)

			require.NoError(t, err, out)
			assert.Contains(t, out,
				fmt.Sprintf("Unlocked the server directory: it belongs to %d:%d with mode 0700.\n", uid, gid))
			assert.Equal(t, uid, ownerOf(t, stand.serverDir))
			assert.Equal(t, gid, groupOf(t, stand.serverDir))
			assertMode(t, stand.serverDir, os.ModeDir|0o700)
		})
	}
}

// A container that failed and could not be removed may still be running, and
// writing into the server directory: it stays locked to root. The output names
// that container, for the operator to make sure that it no longer runs before
// giving the directory back.
func TestContainerInstallAsRoot_ServerDirectoryStaysLockedWhileTheContainerMayRun(t *testing.T) {
	t.Parallel()

	for engineName, newEngine := range containerEngines {
		t.Run(engineName, func(t *testing.T) {
			t.Parallel()

			stand, uid, gid := givenServerOfGameap(t, "root")
			stand.engine.exitCode = 1
			stand.engine.removeFails = true

			_, err, out := stand.install(t, context.Background(), newEngine)

			require.Error(t, err, out)
			assert.Contains(t, err.Error(), "exit code 1")
			assert.Contains(t, out, "Checked the files the installation left in the server directory.")
			assertLocked(t, stand.serverDir)
			assert.Contains(t, out, fmt.Sprintf("The server directory stays locked to root, as the installation "+
				"container may still be running: the game server cannot use it until an installation container "+
				"checks it again, or until an operator checks what it holds and gives it back as root. "+
				"First make sure that the installation container, %s, no longer runs: it may write into the "+
				"directory until it stops. "+
				"Make sure it is the directory of this game server: cd -P %s && /bin/pwd -P goes to it and prints "+
				`where that is. From there, give it back: test "$(/bin/pwd -P)" = %s && chown %d:%d . && chmod 0750 .`+"\n",
				installContainerOf(t, stand), shellQuote(stand.serverDir), shellQuote(stand.serverDir), uid, gid))
			assert.NotContains(t, out, "Unlocked")
		})
	}
}

// The commands the output gives for a server directory that stays locked, run
// as root one after the other from a directory of root's that stands for its
// home, the way an operator pastes them, give back the server directory and
// nothing else. Where cd -P fails, the shell stays in the home, and where a
// symlink in place of the server directory leads elsewhere, the home among
// others, the shell is there: test finds it out of the server directory, and
// chown and chmod do not run.
func TestContainerInstallAsRoot_TheCommandsOfALockedServerDirectoryGiveBackItAlone(t *testing.T) {
	t.Parallel()
	requireRoot(t)

	const uid, gid = 4242, 4243

	places := map[string]func(t *testing.T, serverDir, home string){
		"missing": func(*testing.T, string, string) {},
		"dangling_symlink": func(t *testing.T, serverDir, _ string) {
			t.Helper()
			require.NoError(t, os.Symlink("nowhere", serverDir))
		},
		"a_file": func(t *testing.T, serverDir, _ string) {
			t.Helper()
			require.NoError(t, os.WriteFile(serverDir, nil, 0o644))
		},
		"symlink_to_the_home": func(t *testing.T, serverDir, home string) {
			t.Helper()
			require.NoError(t, os.Symlink(home, serverDir))
		},
		"the_locked_directory": func(t *testing.T, serverDir, _ string) {
			t.Helper()
			require.NoError(t, os.Mkdir(serverDir, 0o700))
		},
	}

	for name, place := range places {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			base, err := filepath.EvalSymlinks(t.TempDir())
			require.NoError(t, err)

			serverDir := filepath.Join(base, "servers", "a")
			require.NoError(t, os.Mkdir(filepath.Dir(serverDir), 0o755))

			home := filepath.Join(base, "root")
			require.NoError(t, os.Mkdir(home, 0o700))

			place(t, serverDir, home)

			var out strings.Builder
			ci := &containerInstall{
				source:        serverDir,
				containerName: "gameap-install-test",
				ownerUID:      strconv.Itoa(uid),
				ownerGID:      strconv.Itoa(gid),
				out:           &out,
				lock:          &serverDirLock{mode: os.ModeDir | 0o750},
			}
			ci.tellLocked("the installation container may still be running")

			cmd := exec.Command("/bin/sh", "-c", strings.Join(lockedCommands(t, out.String()), "\n"))
			cmd.Dir = home
			output, _ := cmd.CombinedOutput()
			t.Logf("the commands of the output, run from %s:\n%s", home, output)

			assert.Equal(t, [2]int{0, 0}, [2]int{ownerOf(t, home), groupOf(t, home)}, "the home stays root's")
			assertMode(t, home, os.ModeDir|0o700)

			if name == "the_locked_directory" {
				assert.Equal(t, [2]int{uid, gid}, [2]int{ownerOf(t, serverDir), groupOf(t, serverDir)})
				assertMode(t, serverDir, os.ModeDir|0o750)
			}
		})
	}
}

// lockedCommands returns the commands the output gives for a server directory
// that stays locked, in the order it gives them: cd -P with /bin/pwd -P, and
// what gives the directory back.
func lockedCommands(t *testing.T, output string) []string {
	t.Helper()

	_, rest, ok := strings.Cut(output, "Make sure it is the directory of this game server: ")
	require.True(t, ok, output)

	goTo, rest, ok := strings.Cut(rest, " goes to it and prints where that is. ")
	require.True(t, ok, output)

	_, rest, ok = strings.Cut(rest, "From there, give it back: ")
	require.True(t, ok, output)

	giveBack, _, ok := strings.Cut(rest, "\n")
	require.True(t, ok, output)

	return []string{goTo, giveBack}
}

// installContainerOf returns the name the engine of stand was asked to create
// the installation container under, which the output of an installation that
// leaves the server directory locked names.
func installContainerOf(t *testing.T, stand *containerInstallStand) string {
	t.Helper()

	created := stand.engine.seen().created
	require.NotNil(t, created, "the installation container was created")
	require.Equal(t, "gameap-install-"+stand.server.XID(), created.name)

	return created.name
}

// An installation that ends before its container may have started gives the
// server directory back as it was, a lock an earlier installation left
// included: nothing ran that could have left anything in it. Once the
// container may have started, a check of everything below the server
// directory comes first, however the installation ends, and gives it to the
// game server user with the mode it had.
func TestContainerInstallAsRoot_HowTheLockedServerDirectoryIsGivenBack(t *testing.T) {
	t.Parallel()

	const (
		cancelBeforeCreate = "before the container is created"
		cancelWhileItRuns  = "while the container runs"
	)

	endings := map[string]struct {
		failOn    string
		exitCode  int
		cancel    string
		wantError string
		started   bool
	}{
		"the_engine_fails_to_create_the_container": {
			failOn:    "create",
			wantError: "failed to create installation container",
		},
		"the_script_cannot_be_copied_into_the_container": {
			failOn:    "archive",
			wantError: "failed to copy the installation script into the installation container",
		},
		"cancelled_before_the_container_is_created": {
			cancel:    cancelBeforeCreate,
			wantError: "failed to create installation container",
		},
		"the_container_fails_to_start": {
			failOn:    "start",
			wantError: "failed to start installation container",
			started:   true,
		},
		"the_script_fails": {exitCode: 1, wantError: "exit code 1", started: true},
		"cancelled_while_the_container_runs": {
			cancel:    cancelWhileItRuns,
			wantError: "error waiting for installation container",
			started:   true,
		},
	}

	earlier := map[string]struct {
		lockedBefore bool
	}{
		"handed_over_by_an_earlier_installation": {},
		"left_locked_by_an_earlier_installation": {lockedBefore: true},
	}

	for endingName, ending := range endings {
		for earlierName, before := range earlier {
			for engineName, newEngine := range containerEngines {
				t.Run(endingName+"/"+earlierName+"/"+engineName, func(t *testing.T) {
					t.Parallel()

					stand, uid, gid := givenServerOfGameap(t, "root")
					wantMode := os.FileMode(0o750)

					if before.lockedBefore {
						require.NoError(t, os.Chown(stand.serverDir, 0, 0))
						require.NoError(t, os.Chmod(stand.serverDir, 0o700))

						wantMode = 0o700
					}

					stand.engine.failOn = ending.failOn
					stand.engine.exitCode = ending.exitCode

					ctx, cancel := context.WithCancel(context.Background())
					defer cancel()

					switch ending.cancel {
					case cancelBeforeCreate:
						stand.engine.beforeCreate = cancel
					case cancelWhileItRuns:
						stand.engine.waiting = make(chan struct{})
						waiting := stand.engine.waiting

						go func() {
							<-waiting
							cancel()
						}()
					}

					_, err, out := stand.install(t, ctx, newEngine)

					require.Error(t, err, out)
					assert.Contains(t, err.Error(), ending.wantError)
					assert.Contains(t, out, "Locked the server directory")
					assert.NotContains(t, out, "stays locked")
					assertMode(t, stand.serverDir, os.ModeDir|wantMode)

					if !ending.started {
						assert.False(t, stand.engine.asked("start"))
						assert.NotContains(t, out, "Checked the files")
						assert.NotContains(t, out, "Unlocked", "nothing ran: the directory is given back as it was")

						wantUID, wantGID := uid, gid
						if before.lockedBefore {
							wantUID, wantGID = 0, 0
						}

						assert.Equal(t, wantUID, ownerOf(t, stand.serverDir))
						assert.Equal(t, wantGID, groupOf(t, stand.serverDir))

						return
					}

					assert.True(t, stand.engine.asked("remove"))
					assert.Contains(t, out, "Checked the files the installation left in the server directory.")
					assert.Contains(t, out, fmt.Sprintf("Unlocked the server directory: it belongs to %d:%d with mode %s.\n",
						uid, gid, chmodMode(wantMode)))
					assert.Equal(t, uid, ownerOf(t, stand.serverDir))
					assert.Equal(t, gid, groupOf(t, stand.serverDir))
				})
			}
		}
	}
}

// A container that does not run as root gets the server directory of the game
// server user as it is, and nothing is locked: the user the game server runs
// as, a user given by number, and one given by name that the image gives
// another uid than 0, which runs with every capability dropped. Only the uid of
// a user given by name is looked up in the image.
func TestContainerInstallAsRoot_NoLockForAContainerThatDoesNotRunAsRoot(t *testing.T) {
	t.Parallel()

	for _, installationUser := range []string{"", "1000:1000", "steam"} {
		for engineName, newEngine := range containerEngines {
			t.Run(cmp.Or(installationUser, "game_server_user")+"/"+engineName, func(t *testing.T) {
				t.Parallel()

				stand, uid, gid := givenServerOfGameap(t, installationUser)

				seen := &dirStates{}
				stand.engine.onStart = func() { seen.observe(t, "when the container starts", stand.serverDir) }

				_, err, out := stand.install(t, context.Background(), newEngine)

				require.NoError(t, err, out)
				assert.Equal(t, map[string]dirState{
					"when the container starts": {uid: uid, gid: gid, mode: os.ModeDir | 0o750},
				}, seen.all())
				assert.NotContains(t, out, "Locked the server directory")
				assert.NotContains(t, out, "Checked the files the server directory held")
				assert.NotContains(t, out, "Unlocked")
				assert.Equal(t, uid, ownerOf(t, stand.serverDir))
				assertMode(t, stand.serverDir, os.ModeDir|0o750)

				if installationUser == "steam" {
					assert.Contains(t, out, "The image gives the user \"steam\" uid 1000.\n")
					assert.True(t, stand.engine.asked("read "+imagePasswdPath))
				} else {
					assert.False(t, stand.engine.asked("read "+imagePasswdPath))
				}
			})
		}
	}
}

// A file of the node the tenant linked into its server directory, where hard
// links are not protected, has that name alone once the node replaces the file
// by a rename: a library a process of root may still have mapped, or a copy
// of /etc/shadow. A container that does not run as root, as the user the game
// server runs as, a user given by number or one given by name that the image
// gives another uid than 0, could not have made a file of root: it keeps its
// owner and its mode, the output lists it and tells how an operator gives the
// game server user its own, and one that is set-user-ID loses the name it has
// in the server directory. What the container made is handed over, and so is a
// directory of root.
func TestContainerInstallAsRoot_FilesOfRootKeepTheirOwnerAfterAContainerThatIsNotRoot(t *testing.T) {
	withHardLinksProtected(t, false)

	for _, installationUser := range []string{"", "1000:1000", "steam"} {
		for engineName, newEngine := range containerEngines {
			t.Run(cmp.Or(installationUser, "game_server_user")+"/"+engineName, func(t *testing.T) {
				t.Parallel()

				stand, uid, gid := givenServerOfGameap(t, installationUser)
				linkFilesOfTheNode(t, stand)

				containerUID, containerGID := 1000, 1000
				if installationUser == "" {
					containerUID, containerGID = uid, gid
				}

				stand.engine.onStart = func() {
					assert.NoError(t, os.WriteFile(stand.path("game/server.cfg"), []byte("hostname"), 0o644))
					assert.NoError(t, os.Chown(stand.path("game/server.cfg"), containerUID, containerGID),
						"the container makes its files as the user it runs as")
				}

				_, err, out := stand.install(t, context.Background(), newEngine)
				require.NoError(t, err, out)

				assert.Contains(t, lineOf(out, "Left their owner to files of other users, which the installation "+
					"container could not have made, 2 entries: "), "lib/libc.so.6", out)
				assert.Contains(t, lineOf(out, "Left their owner to files of other users"), "shadow", out)
				assert.Contains(t, out, "Removed set-user-ID files and files with capabilities of other users, which "+
					"the installation container could not have made, 1 entries: su\n")
				assert.Contains(t, out, keptForeignHint(stand, uid, gid))

				for _, name := range []string{"lib/libc.so.6", "shadow"} {
					assert.Zero(t, ownerOf(t, stand.path(name)), name)
					assert.Zero(t, groupOf(t, stand.path(name)), name)
				}

				assertMode(t, stand.path("lib/libc.so.6"), 0o644)
				assertMode(t, stand.path("shadow"), 0o640)
				require.Error(t, runProgramAs(uid, gid, "cat", stand.path("shadow")), "the tenant reads no file of root")

				_, err = os.Lstat(stand.path("su"))
				require.ErrorIs(t, err, os.ErrNotExist, "a set-user-ID file of root leaves the server directory")

				for _, name := range []string{".", "lib", "game/server.cfg"} {
					assert.Equal(t, uid, ownerOf(t, stand.path(name)), name)
					assert.Equal(t, gid, groupOf(t, stand.path(name)), name)
				}
			})
		}
	}
}

// The files the check left to other users lie in a tree the tenant may change
// at any time. Its game server, in a container as well, can move a directory
// aside and put a symlink to a directory of the node in its place: a chown of
// the path the output listed would then change the file of the node under that
// name, -h or not, and a look at that path shows a file of root with one name,
// as the operator expects. The commands the output gives follow no symlink:
// the listing names the file where it is now, with its inode number, and the
// hand-over by that number gives the game server user that file alone.
func TestContainerInstallAsRoot_TheHandOverTheOutputTellsFollowsNoSymlink(t *testing.T) {
	withHardLinksProtected(t, false)

	stand, uid, gid := givenServerOfGameap(t, "")
	linkFilesOfTheNode(t, stand)

	_, err, out := stand.install(t, context.Background(), containerEngines["docker"])
	require.NoError(t, err, out)
	require.Contains(t, out, keptForeignHint(stand, uid, gid))
	require.Zero(t, ownerOf(t, stand.path("lib/libc.so.6")))

	ofTheNode := filepath.Join(t.TempDir(), "libc.so.6")
	require.NoError(t, os.WriteFile(ofTheNode, []byte("ELF of the node"), 0o644))

	require.NoError(t, runProgramAs(uid, gid, "sh", "-c", fmt.Sprintf("mv %s %s && ln -s %s %s",
		shellQuote(stand.path("lib")), shellQuote(stand.path("lib.old")),
		shellQuote(filepath.Dir(ofTheNode)), shellQuote(stand.path("lib")))),
		"the game server user moves the directory aside and links a directory of the node in its place")

	named, err := os.Stat(stand.path("lib/libc.so.6"))
	require.NoError(t, err)

	ofTheNodeInfo, err := os.Stat(ofTheNode)
	require.NoError(t, err)
	require.True(t, os.SameFile(ofTheNodeInfo, named), "the listed path leads to the file of the node")

	listing, err := exec.Command("sh", "-c", keptForeignListing(stand, uid)).Output()
	require.NoError(t, err)

	kept := stand.path("lib.old/libc.so.6")
	inode := listedInode(string(listing), kept)
	require.Equal(t, strconv.FormatUint(statOf(t, kept).Ino, 10), inode, string(listing))
	assert.NotContains(t, string(listing), stand.path("lib")+"/", "the listing follows no symlink")

	handOver := strings.Replace(keptForeignHandOver(stand, uid, gid), "<inode>", inode, 1)
	output, err := exec.Command("sh", "-c", handOver).CombinedOutput()
	require.NoError(t, err, string(output))

	assert.Zero(t, ownerOf(t, ofTheNode), "the file of the node keeps its owner")
	assert.Zero(t, groupOf(t, ofTheNode), "the file of the node keeps its group")
	assert.Equal(t, uid, ownerOf(t, kept), "the file the operator picked is handed over")
	assert.Equal(t, gid, groupOf(t, kept), "the file the operator picked is handed over")
	assert.Zero(t, ownerOf(t, stand.path("shadow")), "a file the operator did not pick keeps its owner")
}

// keptForeignHint is what the output tells of the files the check left to
// other users where hard links are not protected, see tellKeptForeign.
func keptForeignHint(stand *containerInstallStand, uid, gid int) string {
	return "Hard links are not protected on this node (fs.protected_hardlinks is not 1), so a file of another " +
		"user may be a file of the node the game server user gave a name in the server directory.\n" +
		"With the game server stopped, find lists every file the game server user does not own, its inode number " +
		"first, and follows no symlink: " + keptForeignListing(stand, uid) + "\n" +
		"A chown of the path of such a file would follow a directory on it that the game server user replaced by " +
		"a symlink, so an operator who has checked them gives the game server user the ones that are its own by " +
		"inode number, through find: " + keptForeignHandOver(stand, uid, gid) + "\n"
}

func keptForeignListing(stand *containerInstallStand, uid int) string {
	return fmt.Sprintf("find %s ! -type d ! -user %d -ls", shellQuote(stand.serverDir), uid)
}

func keptForeignHandOver(stand *containerInstallStand, uid, gid int) string {
	return fmt.Sprintf("find %s -inum <inode> -execdir chown -h %d:%d {} +", shellQuote(stand.serverDir), uid, gid)
}

// listedInode returns the inode number find -ls lists first on the line of
// path, or "" where no line ends with path.
func listedInode(listing, path string) string {
	for line := range strings.Lines(listing) {
		fields := strings.Fields(line)
		if len(fields) > 1 && fields[len(fields)-1] == path {
			return fields[0]
		}
	}

	return ""
}

// A container that runs as root of the node, as root or as a user given by
// name that the image gives uid 0, can make a file of any user: after it,
// whatever it left is handed over, files of root and of a third user with one
// name included, and only a file with more names keeps its owner.
func TestContainerInstallAsRoot_FilesOfOtherUsersAreHandedOverAfterARootContainer(t *testing.T) {
	t.Parallel()

	for _, installationUser := range []string{"root", "steam"} {
		for engineName, newEngine := range containerEngines {
			t.Run(installationUser+"/"+engineName, func(t *testing.T) {
				t.Parallel()

				stand, uid, gid := givenServerOfGameap(t, installationUser)
				stand.engine.imagePasswd = "steam:x:0:0::/:/bin/sh\n"

				stand.engine.onStart = func() {
					assert.NoError(t, os.WriteFile(stand.path("game/server.cfg"), []byte("hostname"), 0o600))
					assert.NoError(t, os.WriteFile(stand.path("game/ban.cfg"), []byte("x"), 0o600))
					assert.NoError(t, os.Chown(stand.path("game/ban.cfg"), 1003, 1003))
					assert.NoError(t, os.Link(stand.secret, stand.path("passwd")))
				}

				_, err, out := stand.install(t, context.Background(), newEngine)
				require.NoError(t, err, out)

				for _, name := range []string{".", "game/server.cfg", "game/ban.cfg"} {
					assert.Equal(t, uid, ownerOf(t, stand.path(name)), name)
					assert.Equal(t, gid, groupOf(t, stand.path(name)), name)
				}

				assert.Zero(t, ownerOf(t, stand.secret), "a file of the node keeps its owner")
				assert.Contains(t, out,
					"Left their owner to files that have more names, possibly outside the tree, 1 entries: passwd\n")
				assert.NotContains(t, out, "which the installation container could not have made")
				assert.NotContains(t, out, "Hard links are not protected")
			})
		}
	}
}

// Where hard links are protected, the game server user can give a name only to
// a file it owns or may read and write, so a file of another user in its
// server directory is no file of the node it could not reach before. Such
// files are handed over after a container that does not run as root, as any
// other file with one name: what an earlier daemon left to root, as an
// installation that ran as root and failed, or a copy the file manager made as
// root, and the files of a user the server ran as before. An installation
// script that rewrites such a file in place fails once, and runs the next
// time. A file with more names still keeps its owner.
func TestContainerInstallAsRoot_FilesOfOtherUsersAreHandedOverWhereHardLinksAreProtected(t *testing.T) {
	withHardLinksProtected(t, true)

	for _, installationUser := range []string{"", "1000:1000", "steam"} {
		for engineName, newEngine := range containerEngines {
			t.Run(cmp.Or(installationUser, "game_server_user")+"/"+engineName, func(t *testing.T) {
				t.Parallel()

				stand, uid, gid := givenServerOfGameap(t, installationUser)
				leaveFilesOfOtherUsers(t, stand, uid, gid)
				require.NoError(t, os.Link(stand.secret, stand.path("passwd")))

				containerUID, containerGID := 1000, 1000
				if installationUser == "" {
					containerUID, containerGID = uid, gid
				}

				var rewrites []error

				stand.engine.onStart = func() {
					rewrites = append(rewrites,
						runProgramAs(containerUID, containerGID, "sh", "-c", "echo new > "+shellQuote(stand.path("game/server.jar"))))
				}

				_, err, out := stand.install(t, context.Background(), newEngine)
				require.NoError(t, err, out)

				require.Len(t, rewrites, 1)
				require.Error(t, rewrites[0], "the container cannot rewrite a file of root")
				assert.Contains(t, out,
					"Left their owner to files that have more names, possibly outside the tree, 1 entries: passwd\n")
				assert.NotContains(t, out, "which the installation container could not have made")
				assert.NotContains(t, out, "Hard links are not protected")

				for _, name := range []string{
					"game/server.jar", "game/server.cfg.bak", "game/plugins", "game/plugins/a.jar",
					"game/saves", "game/saves/world.dat",
				} {
					assert.Equal(t, uid, ownerOf(t, stand.path(name)), name)
					assert.Equal(t, gid, groupOf(t, stand.path(name)), name)
				}

				assert.Zero(t, ownerOf(t, stand.secret), "a file of the node keeps its owner")

				for _, name := range []string{"game/server.cfg.bak", "game/saves/world.dat"} {
					assert.NoError(t, runProgramAs(uid, gid, "sh", "-c", "echo x >> "+shellQuote(stand.path(name))),
						"the game server writes %s", name)
				}

				if installationUser != "" {
					return
				}

				_, err, out = stand.install(t, context.Background(), newEngine)
				require.NoError(t, err, out)
				require.Len(t, rewrites, 2)
				assert.NoError(t, rewrites[1], "the next installation rewrites the file it was handed")
			})
		}
	}
}

// leaveFilesOfOtherUsers leaves in the directory of the game files what the
// game server user, uid:gid, does not own: files and a directory of root, as
// an installation that ran as root and failed left them, a copy of a file of
// the game server the file manager made as root, and a directory and a file of
// a user the server ran as before.
func leaveFilesOfOtherUsers(t *testing.T, stand *containerInstallStand, uid, gid int) {
	t.Helper()

	const formerUser = 1001

	require.NoError(t, os.WriteFile(stand.path("game/server.cfg"), []byte("hostname x\n"), 0o644))
	require.NoError(t, os.Chown(stand.path("game/server.cfg"), uid, gid))

	root, err := os.OpenRoot(stand.serverDir)
	require.NoError(t, err)

	defer root.Close()

	require.NoError(t, fsutil.CopyTree(root, "game/server.cfg", root, "game/server.cfg.bak", fsutil.CopyOptions{}))
	require.Zero(t, ownerOf(t, stand.path("game/server.cfg.bak")), "a copy the file manager makes as root is root's")

	require.NoError(t, os.WriteFile(stand.path("game/server.jar"), []byte("old\n"), 0o644))
	require.NoError(t, os.Mkdir(stand.path("game/plugins"), 0o755))
	require.NoError(t, os.WriteFile(stand.path("game/plugins/a.jar"), []byte("old\n"), 0o644))

	require.NoError(t, os.Mkdir(stand.path("game/saves"), 0o755))
	require.NoError(t, os.WriteFile(stand.path("game/saves/world.dat"), []byte("world\n"), 0o644))

	for _, name := range []string{"game/saves", "game/saves/world.dat"} {
		require.NoError(t, os.Chown(stand.path(name), formerUser, formerUser))
	}
}

// withHardLinksProtected has the node protect hard links, or not, until the
// test is over. A test that calls it does not run in parallel with others.
func withHardLinksProtected(t *testing.T, protected bool) {
	t.Helper()

	hardLinksProtected = func() bool { return protected }

	t.Cleanup(func() { hardLinksProtected = nodeProtectsHardLinks })
}

// linkFilesOfTheNode links files of the node into the server directory, as
// the tenant can where fs.protected_hardlinks is off, and has the node replace
// each by a rename, so that the name in the server directory is the last one
// left: a library of root in a directory of root, a copy of /etc/shadow, and a
// set-user-ID copy of id(1).
func linkFilesOfTheNode(t *testing.T, stand *containerInstallStand) {
	t.Helper()

	node := t.TempDir()

	require.NoError(t, os.WriteFile(filepath.Join(node, "libc.so.6"), []byte("ELF"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(node, "shadow"), []byte("root:$6$hash:20000::::::\n"), 0o640))
	copyFile(t, "/usr/bin/id", filepath.Join(node, "su"))
	require.NoError(t, os.Chmod(filepath.Join(node, "su"), 0o755|os.ModeSetuid))

	require.NoError(t, os.Mkdir(stand.path("lib"), 0o755))

	for name, inTheServerDir := range map[string]string{"libc.so.6": "lib/libc.so.6", "shadow": "shadow", "su": "su"} {
		ofTheNode := filepath.Join(node, name)

		require.NoError(t, os.Link(ofTheNode, stand.path(inTheServerDir)))
		require.NoError(t, os.WriteFile(ofTheNode+".new", []byte("newer"), 0o644))
		require.NoError(t, os.Rename(ofTheNode+".new", ofTheNode))
		require.Equal(t, uint64(1), widen(statOf(t, stand.path(inTheServerDir)).Nlink), inTheServerDir)
	}
}

// lineOf returns the line of out that begins with prefix, or "" where there is
// none.
func lineOf(out, prefix string) string {
	for line := range strings.Lines(out) {
		if strings.HasPrefix(line, prefix) {
			return line
		}
	}

	return ""
}

// A user given by name runs as root of the node where its image gives it uid
// 0, as the engines read /etc/passwd: what it writes into a directory the game
// server user opened to others belongs to root, set-user-ID bits included,
// though it runs with every capability dropped. Its uid is looked up in the
// image once the container is created, and the server directory is locked from
// then until the check is over, as for root: the game server user runs
// nothing the container leaves while it runs, and what it leaves is checked.
func TestContainerInstallAsRoot_LocksTheServerDirectoryForANamedUserOfUID0(t *testing.T) {
	t.Parallel()

	passwds := map[string]string{
		"uid_0":                    "root:x:0:0:root:/root:/bin/sh\nsteam:x:0:0::/home/steam:/bin/sh\n",
		"first_of_two_entries":     "steam:x:0:0::/:/bin/sh\nsteam:x:1000:1000::/:/bin/sh\n",
		"entry_with_blanks_around": "\n   \t steam:x:0:1000::/:/bin/sh  \r\n",
		"uid_that_is_no_number":    "steam:x:steam:1000::/:/bin/sh\n",
		"no_uid":                   "steam\n",
		"uid_that_wraps_to_0":      "steam:x:4294967296:1000::/:/bin/sh\n",
	}

	for passwdName, passwd := range passwds {
		for engineName, newEngine := range containerEngines {
			t.Run(passwdName+"/"+engineName, func(t *testing.T) {
				t.Parallel()

				stand, uid, gid := givenServerOfGameap(t, "steam")
				stand.engine.imagePasswd = passwd

				require.NoError(t, os.Mkdir(stand.path("w"), 0o777))
				require.NoError(t, os.Chmod(stand.path("w"), 0o777), "the game server user opens a directory to others")
				require.NoError(t, os.Chown(stand.path("w"), uid, gid))

				seen := &dirStates{}
				ran := ""

				stand.engine.onRead = func() { seen.observe(t, "when the image is read", stand.serverDir) }
				stand.engine.onStart = func() {
					seen.observe(t, "when the container starts", stand.serverDir)

					// uid 0 of the image writes into the directory open to others.
					copyFile(t, "/usr/bin/id", stand.path("w/id"))
					assert.NoError(t, os.Chmod(stand.path("w/id"), 0o755|os.ModeSetuid))

					ran = idAs(uid, gid, stand.path("w/id"))
				}

				out := &watchedOutput{
					match:   string(sweptAfterTheContainer),
					onMatch: func() { seen.observe(t, "when the check is over", stand.serverDir) },
				}

				_, err := newEngine(t, stand.cfg, stand.engine).Install(context.Background(), stand.server, out)
				require.NoError(t, err, out.String())

				locked := dirState{mode: os.ModeDir | 0o700}
				assert.Equal(t, map[string]dirState{
					"when the image is read":    {uid: uid, gid: gid, mode: os.ModeDir | 0o750},
					"when the container starts": locked,
					"when the check is over":    locked,
				}, seen.all())
				assert.Contains(t, ran, "permission denied",
					"the game server user runs nothing in the locked server directory while the container runs")

				assert.Contains(t, out.String(), "Warning: the image gives the user \"steam\" uid 0: the installation "+
					"container runs as root of the node, with every capability dropped, as docker_installation_user "+
					"in the server variables asks.\n")
				assert.Contains(t, out.String(), "Locked the server directory for the container that runs as root: "+
					"it belongs to root with mode 0700 until what the container leaves in it has been checked.\n")
				assert.Contains(t, out.String(), "Cleared set-user-ID and set-group-ID bits and file capabilities "+
					"of 1 entries: w/id\n")
				assert.Contains(t, out.String(),
					fmt.Sprintf("Unlocked the server directory: it belongs to %d:%d with mode 0750.\n", uid, gid))

				created := stand.engine.seen().created
				require.NotNil(t, created)
				assert.Equal(t, "steam", created.user)
				assert.Equal(t, []string{"ALL"}, created.capDrop, "a user given by name keeps no capability")

				assert.Equal(t, uid, ownerOf(t, stand.path("w/id")))
				assertMode(t, stand.path("w/id"), 0o755)
				assert.Equal(t, strconv.Itoa(uid), idAs(uid, gid, stand.path("w/id")))
			})
		}
	}
}

// A user given by name that the image gives no uid, as the engines look it up,
// is refused once the container is created, before it starts: the engines
// would refuse it, and the daemon knows nothing else to go by. So is one in an
// /etc/passwd the daemon does not read the way the engines do. The refusal
// tells to give the user by number.
func TestContainerInstallAsRoot_NamedUserRefusedWhereItsUIDIsNotKnown(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		image func(e *fakeEngine)
		want  string
	}{
		"no_entry": {
			image: func(e *fakeEngine) { e.imagePasswd = "root:x:0:0::/root:/bin/sh\nsteamcmd:x:0:0::/:/bin/sh\n" },
			want: "/etc/passwd of the image has no entry for \"steam\": the image gives the user no uid, and the " +
				"container engine would not start it",
		},
		"no_passwd": {
			image: func(e *fakeEngine) { e.noImagePasswd = true },
			want:  "the image has no /etc/passwd: the image gives the user no uid",
		},
		"no_passwd_and_a_volume_elsewhere": {
			image: func(e *fakeEngine) {
				e.noImagePasswd = true
				e.imageVolumes = []string{"/data"}
			},
			want: "the image has no /etc/passwd: the image gives the user no uid",
		},
		"passwd_is_a_symlink": {
			image: func(e *fakeEngine) {
				e.imagePasswdEntry = &tar.Header{
					Name: "passwd", Typeflag: tar.TypeSymlink, Linkname: "../usr/share/passwd", Mode: 0o777,
				}
			},
			want: "/etc/passwd of the image: a symlink to \"../usr/share/passwd\": not a regular file, and the " +
				"daemon does not follow it",
		},
		"passwd_is_a_directory": {
			image: func(e *fakeEngine) {
				e.imagePasswdEntry = &tar.Header{Name: "passwd/", Typeflag: tar.TypeDir, Mode: 0o755}
			},
			want: "/etc/passwd of the image: of type '5': not a regular file",
		},
		"line_longer_than_the_engines_read": {
			image: func(e *fakeEngine) {
				e.imagePasswd = "x:" + strings.Repeat("x", 64<<10) + "\nsteam:x:1000:1000::/:/bin/sh\n"
			},
			want: "failed to read /etc/passwd of the image: failed to read the entries: bufio.Scanner: token too long",
		},
		"the_engine_fails_to_send_it": {
			image: func(e *fakeEngine) { e.failOn = "read" },
			want:  "container is not in a state to be read",
		},
	}

	for name, tt := range tests {
		for engineName, newEngine := range containerEngines {
			t.Run(name+"/"+engineName, func(t *testing.T) {
				t.Parallel()

				stand, uid, gid := givenServerOfGameap(t, "steam")
				tt.image(stand.engine)

				_, err, out := stand.install(t, context.Background(), newEngine)

				require.Error(t, err, out)
				assert.Contains(t, err.Error(), "refusing to run the installation container as \"steam\", a user "+
					"the image may give uid 0, as docker_installation_user in the server variables asks, as its uid "+
					"is not known: it runs once docker_installation_user in the server variables is a numeric "+
					"uid:gid: ")
				assert.Contains(t, err.Error(), tt.want)
				assert.False(t, stand.engine.asked("archive"), "nothing is copied into the container")
				assert.False(t, stand.engine.asked("start"), "the container does not start")
				assert.True(t, stand.engine.asked("remove"), "the container is removed")
				assert.NotContains(t, out, "Locked the server directory")
				assert.Equal(t, uid, ownerOf(t, stand.serverDir))
				assert.Equal(t, gid, groupOf(t, stand.serverDir))
				assertMode(t, stand.serverDir, os.ModeDir|0o750)

				if engineName == "docker" {
					seen := stand.engine.seen()
					assert.True(t, slices.Contains(seen.events, "remove image") && seen.probeVolumesRemoved,
						"the container the image was read through is removed, with its volumes")
				}
			})
		}
	}
}

// Podman creates a volume the image declares empty with the container, and
// fills it from the image only when it starts the container. For an image
// that declares /etc a volume, its archive endpoint has no /etc/passwd to send
// before then, though the image has one. A user given by name is refused once
// the container is created, before it starts, for what is the case, and is
// told to be given as a numeric uid:gid. Docker fills the volumes of the
// container it reads the image through when it creates it, and looks the user
// up as in any image; and so does Podman for an image whose volumes are
// elsewhere.
func TestContainerInstallAsRoot_NamedUserOfAnImageThatDeclaresEtcAVolume(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		volumes []string
		// podmanTells is the volume the refusal on Podman tells of, and is
		// empty where Podman runs the installation.
		podmanTells string
	}{
		"etc":       {volumes: []string{"/data", "/etc"}, podmanTells: "/etc"},
		"elsewhere": {volumes: []string{"/data", "/etc2", "/etc/ssl"}},
	}

	for name, tt := range tests {
		for engineName, newEngine := range containerEngines {
			t.Run(name+"/"+engineName, func(t *testing.T) {
				t.Parallel()

				stand, uid, gid := givenServerOfGameap(t, "steam")
				stand.engine.imagePasswd = "steam:x:1000:1000::/:/bin/sh\n"
				stand.engine.imageVolumes = tt.volumes

				_, err, out := stand.install(t, context.Background(), newEngine)

				if engineName == "docker" || tt.podmanTells == "" {
					require.NoError(t, err, out)
					assert.Contains(t, out, "The image gives the user \"steam\" uid 1000.\n")
					assert.True(t, stand.engine.asked("start"))
					assert.False(t, stand.engine.asked("inspect image"), "nothing more is asked for a file that is there")

					return
				}

				require.Error(t, err, out)
				assert.Contains(t, err.Error(), "refusing to run the installation container as \"steam\", a user "+
					"the image may give uid 0, as docker_installation_user in the server variables asks, as its uid "+
					"is not known: it runs once docker_installation_user in the server variables is a numeric "+
					"uid:gid: the image declares "+tt.podmanTells+" a volume: podman fills a volume the image "+
					"declares only when it starts the container, and has nothing in it to send before")
				assert.NotContains(t, err.Error(), "the image has no /etc/passwd")
				assert.True(t, stand.engine.asked("inspect image"))
				assert.False(t, stand.engine.asked("archive"), "nothing is copied into the container")
				assert.False(t, stand.engine.asked("start"), "the container does not start")
				assert.True(t, stand.engine.asked("remove"), "the container is removed")
				assert.Empty(t, stand.engine.seen().volumesKept,
					"the empty volume podman created over /etc goes with the container")
				assert.NotContains(t, out, "Locked the server directory")
				assert.Equal(t, uid, ownerOf(t, stand.serverDir))
				assert.Equal(t, gid, groupOf(t, stand.serverDir))
				assertMode(t, stand.serverDir, os.ModeDir|0o750)
			})
		}
	}
}

// Docker answers its archive endpoint for a container with its mounts in
// place, and mounts the server directory wherever the path to /mnt/server
// leads in the image: where the image makes /mnt/server a symlink to /etc, the
// /etc/passwd of the server directory, which the tenant writes, stands in for
// the one of the image, while Docker looks the user up in the image alone when
// it starts the container. The user is looked up where the engine looks it up:
// for Docker, in a container of the image of the installation container that
// mounts nothing, removed with its volumes once it has been read, after one an
// earlier installation left; for Podman, whose archive endpoint leaves the
// mounts out, in the installation container itself. The image gives steam uid
// 0, and the server directory is locked for it.
func TestContainerInstallAsRoot_NamedUserIsLookedUpInTheImageItself(t *testing.T) {
	t.Parallel()

	for engineName, newEngine := range containerEngines {
		t.Run(engineName, func(t *testing.T) {
			t.Parallel()

			stand, uid, gid := givenServerOfGameap(t, "steam")
			stand.engine.imagePasswd = "steam:x:0:0::/:/bin/sh\n"
			stand.engine.mountedPasswd = "steam:x:1000:1000::/:/bin/sh\n"

			seen := &dirStates{}
			stand.engine.onStart = func() { seen.observe(t, "when the container starts", stand.serverDir) }

			_, err, out := stand.install(t, context.Background(), newEngine)
			require.NoError(t, err, out)

			assert.Contains(t, out, "Warning: the image gives the user \"steam\" uid 0: the installation container "+
				"runs as root of the node")
			assert.NotContains(t, out, "uid 1000")
			assert.Equal(t, map[string]dirState{"when the container starts": {mode: os.ModeDir | 0o700}}, seen.all(),
				"the server directory is locked while the container runs")
			assert.Contains(t, out,
				fmt.Sprintf("Unlocked the server directory: it belongs to %d:%d with mode 0750.\n", uid, gid))

			log := stand.engine.seen()

			if engineName == "podman" {
				assert.Equal(t, []string{"installation container"}, log.passwdReads)
				assert.Nil(t, log.probe)

				return
			}

			assert.Equal(t, []string{"image"}, log.passwdReads, "the file of the installation container is not read")
			assert.Equal(t, []string{
				"remove-stale", "create", "inspect", "remove-stale image", "create image", "read /etc/passwd",
				"remove image", "archive", "start", "wait", "remove",
			}, log.events)

			require.NotNil(t, log.probe)
			assert.Equal(t, fakeImageID, log.probe.image, "the image the installation container was created from")
			assert.Zero(t, log.probe.mounts, "nothing is mounted into the container the image is read through")
			assert.True(t, log.probeVolumesRemoved)
		})
	}
}

// Where Docker fails to create the container the image is read through, the
// installation is refused before its container starts, and the container is
// removed.
func TestDockerInstallAsRoot_NamedUserRefusedWhereTheImageCannotBeRead(t *testing.T) {
	t.Parallel()

	stand, uid, gid := givenServerOfGameap(t, "steam")
	stand.engine.failOn = "create image"

	_, err, out := stand.install(t, context.Background(), containerEngines["docker"])

	require.Error(t, err, out)
	assert.Contains(t, err.Error(), "as its uid is not known: it runs once docker_installation_user in the server "+
		"variables is a numeric uid:gid: failed to create a container of the installation image "+fakeImageID+
		" to read it")
	assert.False(t, stand.engine.asked("read "+imagePasswdPath))
	assert.False(t, stand.engine.asked("start"), "the container does not start")
	assert.True(t, stand.engine.asked("remove"), "the container is removed")
	assert.Equal(t, uid, ownerOf(t, stand.serverDir))
	assert.Equal(t, gid, groupOf(t, stand.serverDir))
}

// Docker's userns-remap runs the users of every container as other uids of
// the node, while the server directories belong to plain uids: the game server
// user of the container could write nothing into the directory the daemon
// hands it, and root of the container could not enter the one the daemon
// locks for it. A daemon that runs as root asks the engine once, before it
// creates the installation container, and where Docker remaps the users of
// containers refuses the installation with that reason, whoever the container
// would run as, and leaves the server directory as it was. Where Docker runs
// containers as the users of the node, the installation runs.
func TestDockerInstallAsRoot_RefusedWhereDockerRemapsTheUsersOfContainers(t *testing.T) {
	t.Parallel()

	for _, installationUser := range []string{"", "1000:1000", "steam", "root"} {
		for _, remapped := range []bool{true, false} {
			name := fmt.Sprintf("%s/remapped_%t", cmp.Or(installationUser, "game_server_user"), remapped)

			t.Run(name, func(t *testing.T) {
				t.Parallel()

				stand, uid, gid := givenServerOfGameap(t, installationUser)
				stand.engine.rootful = true
				stand.engine.remapped = remapped
				stand.engine.imagePasswd = "steam:x:1000:1000::/:/bin/sh\n"

				_, err, out := stand.install(t, context.Background(), containerEngines["docker"])

				assert.Equal(t, 1, stand.engine.seen().infoRequests, "the engine is asked once")

				if !remapped {
					require.NoError(t, err, out)
					assert.True(t, stand.engine.asked("start"))

					return
				}

				require.Error(t, err, out)
				assert.Contains(t, err.Error(), "refusing to run the installation container: the container engine "+
					"remaps the users of containers (Docker's userns-remap), which is not supported: the server "+
					"directories belong to plain uids of the node, and a remapped container runs its users, the game "+
					"server user included, as other uids")
				assert.False(t, stand.engine.asked("create"), "the engine is not asked for a container")
				assert.NotContains(t, out, "Locked the server directory")
				assert.Equal(t, uid, ownerOf(t, stand.serverDir))
				assert.Equal(t, gid, groupOf(t, stand.serverDir))
				assertMode(t, stand.serverDir, os.ModeDir|0o750)
			})
		}
	}
}

// A server directory of root may hold what an installation that ran as root
// left in it unchecked: its check failed, its container could not be removed
// and may have run on, or the daemon did not see it to its end. A container
// that does not run as root gets it once what it holds has been checked: it is
// locked until the container has been created, as an earlier container of the
// server may write into it until then, and is checked and handed over, with
// the mode it had, before the container starts.
func TestContainerInstallAsRoot_ServerDirectoryOfRootIsCheckedBeforeItIsHandedOver(t *testing.T) {
	t.Parallel()

	for _, installationUser := range []string{"", "1000:1000", "steam"} {
		for engineName, newEngine := range containerEngines {
			t.Run(cmp.Or(installationUser, "game_server_user")+"/"+engineName, func(t *testing.T) {
				t.Parallel()

				stand, uid, gid := givenServerOfGameap(t, "")
				leaveLockedByARootInstallation(t, stand, newEngine)
				installAs(stand, installationUser)

				seen := &dirStates{}
				ran := ""

				stand.engine.beforeCreate = func() { seen.observe(t, "before the container is created", stand.serverDir) }
				stand.engine.onStart = func() {
					seen.observe(t, "when the container starts", stand.serverDir)

					ran = idAs(uid, gid, stand.path("late/id"))
				}

				_, err, out := stand.install(t, context.Background(), newEngine)

				require.NoError(t, err, out)
				assert.Equal(t, map[string]dirState{
					"before the container is created": {mode: os.ModeDir | 0o700},
					"when the container starts":       {uid: uid, gid: gid, mode: os.ModeDir | 0o700},
				}, seen.all())
				assert.Equal(t, strconv.Itoa(uid), ran, "what root left is checked before the container starts")

				assert.Contains(t, out, "Locked the server directory, which belongs to root, with mode 0700: it may "+
					"hold what an installation that ran as root left in it, and is handed over to the game server "+
					"user once that has been checked.\n")
				assert.Contains(t, out, "Checked the files the server directory held before the installation "+
					"container started.\n"+
					fmt.Sprintf("Handed 2 entries over to %d:%d.\n", uid, gid)+
					"Cleared set-user-ID and set-group-ID bits and file capabilities of 1 entries: late/id\n")
				assert.Contains(t, out,
					fmt.Sprintf("Unlocked the server directory: it belongs to %d:%d with mode 0700.\n", uid, gid))

				for _, name := range []string{".", "late", "late/id"} {
					assert.Equal(t, uid, ownerOf(t, stand.path(name)), name)
				}
			})
		}
	}
}

// An installation that ends before its container has been created leaves a
// server directory of root as it was: what it holds was not checked. The next
// one checks it.
func TestContainerInstallAsRoot_ServerDirectoryOfRootStaysWhereTheContainerIsNotCreated(t *testing.T) {
	t.Parallel()

	for engineName, newEngine := range containerEngines {
		t.Run(engineName, func(t *testing.T) {
			t.Parallel()

			stand, uid, gid := givenServerOfGameap(t, "")
			leaveLockedByARootInstallation(t, stand, newEngine)
			stand.engine.failOn = "create"

			_, err, out := stand.install(t, context.Background(), newEngine)

			require.Error(t, err, out)
			assert.Contains(t, err.Error(), "failed to create installation container")
			assertLocked(t, stand.serverDir)
			assert.Contains(t, out, "Locked the server directory, which belongs to root")
			assert.Contains(t, out, "The server directory stays root's, with mode 0700: the installation ended "+
				"before what it holds was checked.\n")
			assert.NotContains(t, out, "Checked the files the server directory held")
			assert.NotContains(t, out, "Unlocked")
			assert.Contains(t, idAs(uid, gid, stand.path("late/id")), "permission denied")

			stand.engine.failOn = ""

			_, err, out = stand.install(t, context.Background(), newEngine)

			require.NoError(t, err, out)
			assert.Contains(t, out, "Cleared set-user-ID and set-group-ID bits and file capabilities of 1 entries: "+
				"late/id\n")
			assert.Equal(t, strconv.Itoa(uid), idAs(uid, gid, stand.path("late/id")))
		})
	}
}

// Where the check of a server directory of root fails, it stays locked, and
// the container does not start: it could write nothing into the directory.
func TestContainerInstallAsRoot_ServerDirectoryOfRootStaysLockedWhereItsCheckFails(t *testing.T) {
	t.Parallel()

	for engineName, newEngine := range containerEngines {
		t.Run(engineName, func(t *testing.T) {
			t.Parallel()

			stand, uid, gid := givenServerOfGameap(t, "")
			require.NoError(t, unix.Close(mkdirChain(t, stand.serverDir, maxSweepDepth, nil)))
			require.NoError(t, os.Chown(stand.serverDir, 0, 0))

			_, err, out := stand.install(t, context.Background(), newEngine)

			require.Error(t, err, out)
			assert.Contains(t, err.Error(), "failed to check the files the server directory held before the "+
				"installation: ")
			assert.Contains(t, err.Error(), errSweepTooDeep.Error())
			assertLocked(t, stand.serverDir)
			assert.Contains(t, out, fmt.Sprintf("The server directory stays locked to root, as the check of what it "+
				"held before the installation failed: the game server cannot use it until an installation container "+
				"checks it again, or until an operator checks what it holds and gives it back as root. "+
				"First make sure that the installation container, %s, no longer runs: it may write into the "+
				"directory until it stops. "+
				"Make sure it is the directory of this game server: cd -P %s && /bin/pwd -P goes to it and prints "+
				`where that is. From there, give it back: test "$(/bin/pwd -P)" = %s && chown %d:%d . && chmod 0750 .`+"\n",
				installContainerOf(t, stand), shellQuote(stand.serverDir), shellQuote(stand.serverDir), uid, gid))
			assert.False(t, stand.engine.asked("start"))
			assert.True(t, stand.engine.asked("remove"))
		})
	}
}

// The daemon makes the server directory of a new server as root, and hands it
// over before the container starts: one that holds nothing is checked without
// a word, and handed over with the mode the daemon made it with.
func TestContainerInstallAsRoot_EmptyServerDirectoryOfRootIsHandedOverQuietly(t *testing.T) {
	t.Parallel()

	for engineName, newEngine := range containerEngines {
		t.Run(engineName, func(t *testing.T) {
			t.Parallel()

			stand, uid, gid := givenServerOfGameap(t, "")
			require.NoError(t, os.RemoveAll(stand.serverDir), "a new server has no server directory yet")

			seen := &dirStates{}
			stand.engine.beforeCreate = func() { seen.observe(t, "before the container is created", stand.serverDir) }
			stand.engine.onStart = func() { seen.observe(t, "when the container starts", stand.serverDir) }

			_, err, out := stand.install(t, context.Background(), newEngine)

			require.NoError(t, err, out)
			assert.Equal(t, map[string]dirState{
				"before the container is created": {mode: os.ModeDir | 0o700},
				"when the container starts":       {uid: uid, gid: gid, mode: os.ModeDir | serverDirPerm},
			}, seen.all())
			assert.NotContains(t, out, "Locked the server directory")
			assert.NotContains(t, out, "Checked the files the server directory held")
			assert.NotContains(t, out, "Unlocked")
		})
	}
}

// A user given by name that the image gives uid 0 gets a server directory of
// root locked for it as root does: what it holds is checked once the
// container is gone, with what the container leaves, and not before.
func TestContainerInstallAsRoot_NamedUserOfUID0KeepsTheLockAnEarlierInstallationLeft(t *testing.T) {
	t.Parallel()

	for engineName, newEngine := range containerEngines {
		t.Run(engineName, func(t *testing.T) {
			t.Parallel()

			stand, uid, gid := givenServerOfGameap(t, "")
			leaveLockedByARootInstallation(t, stand, newEngine)
			installAs(stand, "steam")
			stand.engine.imagePasswd = "steam:x:0:0::/:/bin/sh\n"

			seen := &dirStates{}
			stand.engine.onStart = func() { seen.observe(t, "when the container starts", stand.serverDir) }

			_, err, out := stand.install(t, context.Background(), newEngine)

			require.NoError(t, err, out)
			assert.Equal(t, map[string]dirState{"when the container starts": {mode: os.ModeDir | 0o700}}, seen.all())
			assert.NotContains(t, out, "Checked the files the server directory held")
			assert.Contains(t, out, "Warning: the image gives the user \"steam\" uid 0")
			assert.Contains(t, out, "Cleared set-user-ID and set-group-ID bits and file capabilities of 1 entries: "+
				"late/id\n")
			assert.Contains(t, out,
				fmt.Sprintf("Unlocked the server directory: it belongs to %d:%d with mode 0700.\n", uid, gid))
			assert.Equal(t, strconv.Itoa(uid), idAs(uid, gid, stand.path("late/id")))
		})
	}
}

// leaveLockedByARootInstallation runs an installation as root whose container
// fails and cannot be removed, which leaves the server directory locked, and
// has that container, which may still run, leave a directory of root with a
// set-user-ID copy of id(1) of root in it once the check is over.
func leaveLockedByARootInstallation(
	t *testing.T, stand *containerInstallStand, newEngine func(*testing.T, *config.Config, http.Handler) containerInstaller,
) {
	t.Helper()

	stand.gameMod[keyDockerInstallationUser] = "root"
	stand.engine.exitCode = 1
	stand.engine.removeFails = true

	_, err, out := stand.install(t, context.Background(), newEngine)

	require.Error(t, err, out)
	require.Contains(t, out, "stays locked to root, as the installation container may still be running")
	assertLocked(t, stand.serverDir)

	require.NoError(t, os.Mkdir(stand.path("late"), 0o755))
	copyFile(t, "/usr/bin/id", stand.path("late/id"))
	require.NoError(t, os.Chmod(stand.path("late/id"), 0o755|os.ModeSetuid))

	delete(stand.gameMod, keyDockerInstallationUser)
	stand.engine.exitCode = 0
	stand.engine.removeFails = false
}

// installAs has the next installation of the stand run as installationUser,
// the user of the game server where it is empty.
func installAs(stand *containerInstallStand, installationUser string) {
	if installationUser == "" {
		delete(stand.gameMod, keyDockerInstallationUser)

		return
	}

	stand.gameMod[keyDockerInstallationUser] = installationUser
}

func copyFile(t *testing.T, from, to string) {
	t.Helper()

	content, err := os.ReadFile(from)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(to, content, 0o755))
}

// idAs runs the copy of id(1) at path as uid:gid and returns the effective uid
// it tells, or why it did not run.
func idAs(uid, gid int, path string) string {
	cmd := exec.Command(path, "-u")
	cmd.Dir = "/"
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Credential: &syscall.Credential{Uid: uint32(uid), Gid: uint32(gid)},
	}

	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Sprintf("%s (%v)", strings.TrimSpace(string(out)), err)
	}

	return strings.TrimSpace(string(out))
}

// givenServerOfGameap prepares the installation of a server of gameap by a
// container that runs as installationUser, on a layout only root can change
// that lets every user through. The server directory is as an earlier
// installation left it: it belongs to gameap with mode 0750, and so does the
// directory of the game in it.
func givenServerOfGameap(t *testing.T, installationUser string) (stand *containerInstallStand, uid, gid int) {
	t.Helper()
	requireRoot(t)

	uid, gid = requireGameap(t)
	stand = givenContainerInstallStand(t, "gameap", map[string]string{keyDockerInstallationUser: installationUser})
	openPathTo(t, stand.serverDir)

	require.NoError(t, os.Mkdir(stand.path("game"), 0o755))

	for _, dir := range []string{stand.serverDir, stand.path("game")} {
		require.NoError(t, os.Chown(dir, uid, gid))
	}

	require.NoError(t, os.Chmod(stand.serverDir, 0o750))

	return stand, uid, gid
}

// dirState is who owns a directory, and its mode.
type dirState struct {
	uid  int
	gid  int
	mode os.FileMode
}

// dirStates are the states of a directory the hooks of an engine saw.
type dirStates struct {
	mu   sync.Mutex
	seen map[string]dirState
}

func (s *dirStates) observe(t *testing.T, when, dir string) {
	t.Helper()

	info, err := os.Lstat(dir)
	if !assert.NoError(t, err, when) {
		return
	}

	stat, ok := info.Sys().(*syscall.Stat_t)
	if !assert.True(t, ok, when) {
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if s.seen == nil {
		s.seen = map[string]dirState{}
	}

	s.seen[when] = dirState{uid: int(stat.Uid), gid: int(stat.Gid), mode: info.Mode()}
}

func (s *dirStates) all() map[string]dirState {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.seen
}

func assertLocked(t *testing.T, dir string) {
	t.Helper()

	assert.Zero(t, ownerOf(t, dir), "the server directory belongs to root")
	assert.Zero(t, groupOf(t, dir), "the server directory belongs to the group of root")
	assertMode(t, dir, os.ModeDir|lockedServerDirPerm)
}

// runProgramAs runs name with args as uid:gid, from /, and returns what it failed
// with.
func runProgramAs(uid, gid int, name string, args ...string) error {
	cmd := exec.Command(name, args...)
	cmd.Dir = "/"
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Credential: &syscall.Credential{Uid: uint32(uid), Gid: uint32(gid)},
	}

	if out, err := cmd.CombinedOutput(); err != nil {
		return errors.Wrapf(err, "%s", out)
	}

	return nil
}
