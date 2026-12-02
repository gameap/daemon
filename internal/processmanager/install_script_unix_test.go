//go:build linux || darwin

package processmanager

import (
	"archive/tar"
	"context"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

const (
	installScript        = "#!/bin/bash\r\nset -e\r\necho installed\r\n"
	installScriptOnDisk  = "#!/bin/bash\nset -e\necho installed\n"
	outsideScriptContent = "root:x:0:0"

	// tenantUID is the game server user of the root tests, gameap in the
	// passwd of the test container.
	tenantUID = 1002
	tenantGID = 1002

	// socketsHeld is set where the sweep can hold a socket. macOS does not let
	// one be opened: the sweep leaves it as it is, whatever it would have done
	// to it, and lists it as not held, see holdEntry.
	socketsHeld = runtime.GOOS != "darwin"
)

// unlessNotHeld splits entries the sweep is to do something to into the ones
// it does that to and the sockets among them it cannot hold, see socketsHeld.
func unlessNotHeld(entries []string, sockets ...string) (done, notHeld []string) {
	done = slices.Clone(entries)

	if socketsHeld {
		return append(done, sockets...), nil
	}

	return done, sockets
}

// installScriptStand is a server directory opened as the root everything in it
// goes through, and next to it a file no installation may touch.
type installScriptStand struct {
	root      *os.Root
	serverDir string
	outside   string
	secret    string
}

func givenInstallScriptStand(t *testing.T) *installScriptStand {
	t.Helper()

	base := t.TempDir()
	serverDir := filepath.Join(base, "server")
	outside := filepath.Join(base, "outside")
	secret := filepath.Join(outside, "passwd")

	require.NoError(t, os.Mkdir(serverDir, 0o755))
	require.NoError(t, os.Mkdir(outside, 0o755))
	require.NoError(t, os.WriteFile(secret, []byte(outsideScriptContent), 0o600))

	root, err := os.OpenRoot(serverDir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = root.Close() })

	return &installScriptStand{root: root, serverDir: serverDir, outside: outside, secret: secret}
}

func (s *installScriptStand) script() string {
	return filepath.Join(s.serverDir, installScriptName)
}

func (s *installScriptStand) path(name string) string {
	return filepath.Join(s.serverDir, name)
}

func (s *installScriptStand) assertOutsideUntouched(t *testing.T) {
	t.Helper()

	entries, err := os.ReadDir(s.outside)
	require.NoError(t, err)
	require.Len(t, entries, 1, "nothing may be created out of the server directory")

	info, err := os.Lstat(s.secret)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode(), "the file out of the server directory keeps its type and mode")

	content, err := os.ReadFile(s.secret)
	require.NoError(t, err)
	assert.Equal(t, outsideScriptContent, string(content))
}

// An earlier daemon wrote the installation script of a container into the
// server directory, under a name the tenant knows. Whatever stands under that
// name when an installation begins is removed as it stands: nothing is
// removed, written or changed where a link there leads.
func TestRemoveLegacyInstallScript(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		plant func(t *testing.T, s *installScriptStand)
		check func(t *testing.T, s *installScriptStand)
	}{
		{
			name:  "nothing_stands_under_its_name",
			plant: func(*testing.T, *installScriptStand) {},
		},
		{
			name: "script_an_earlier_daemon_left",
			plant: func(t *testing.T, s *installScriptStand) {
				t.Helper()

				require.NoError(t, os.WriteFile(s.script(), []byte(installScriptOnDisk), 0o755))
			},
		},
		{
			name: "link_to_a_file_outside",
			plant: func(t *testing.T, s *installScriptStand) {
				t.Helper()

				require.NoError(t, os.Symlink(s.secret, s.script()))
			},
		},
		{
			name: "relative_link_to_a_file_outside",
			plant: func(t *testing.T, s *installScriptStand) {
				t.Helper()

				require.NoError(t, os.Symlink("../outside/passwd", s.script()))
			},
		},
		{
			name: "link_to_a_missing_file_outside",
			plant: func(t *testing.T, s *installScriptStand) {
				t.Helper()

				require.NoError(t, os.Symlink(filepath.Join(s.outside, "cron.d-job"), s.script()))
			},
		},
		{
			name: "link_to_the_directory_outside",
			plant: func(t *testing.T, s *installScriptStand) {
				t.Helper()

				require.NoError(t, os.Symlink(s.outside, s.script()))
			},
		},
		{
			name: "link_to_a_file_of_the_server",
			plant: func(t *testing.T, s *installScriptStand) {
				t.Helper()

				require.NoError(t, os.WriteFile(s.path("server.cfg"), []byte("hostname"), 0o600))
				require.NoError(t, os.Symlink("server.cfg", s.script()))
			},
			check: func(t *testing.T, s *installScriptStand) {
				t.Helper()

				content, err := os.ReadFile(s.path("server.cfg"))
				require.NoError(t, err)
				assert.Equal(t, "hostname", string(content))
			},
		},
		{
			name: "second_name_of_a_file_outside",
			plant: func(t *testing.T, s *installScriptStand) {
				t.Helper()

				require.NoError(t, os.Link(s.secret, s.script()))
			},
		},
		{
			name: "directory",
			plant: func(t *testing.T, s *installScriptStand) {
				t.Helper()

				require.NoError(t, os.Mkdir(s.script(), 0o755))
				require.NoError(t, os.WriteFile(filepath.Join(s.script(), "file"), []byte("x"), 0o644))
				require.NoError(t, os.Symlink(s.outside, filepath.Join(s.script(), "outside")))
			},
		},
		{
			name: "fifo",
			plant: func(t *testing.T, s *installScriptStand) {
				t.Helper()

				require.NoError(t, syscall.Mkfifo(s.script(), 0o644))
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			stand := givenInstallScriptStand(t)
			tt.plant(t, stand)

			err := removeLegacyInstallScript(context.Background(), stand.root)

			require.NoError(t, err)

			_, err = os.Lstat(stand.script())
			require.ErrorIs(t, err, os.ErrNotExist)
			stand.assertOutsideUntouched(t)

			if tt.check != nil {
				tt.check(t, stand)
			}
		})
	}
}

// A tree under the name of the installation script of earlier daemons stops
// being taken away once the context of the installation is done, as when its
// task is canceled or runs out of time: what was not reached yet stays, and
// the next installation takes it away. A file under that name goes all the
// same.
func TestRemoveLegacyInstallScript_StopsOnceTheContextIsDone(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	t.Run("a_tree", func(t *testing.T) {
		t.Parallel()

		stand := givenInstallScriptStand(t)
		require.NoError(t, os.Mkdir(stand.script(), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(stand.script(), "file"), []byte("x"), 0o644))

		err := removeLegacyInstallScript(ctx, stand.root)

		require.ErrorIs(t, err, context.Canceled)
		assert.Contains(t, err.Error(), "failed to remove "+installScriptName+" an earlier installation left")
		assert.FileExists(t, filepath.Join(stand.script(), "file"))
	})

	t.Run("a_file", func(t *testing.T) {
		t.Parallel()

		stand := givenInstallScriptStand(t)
		require.NoError(t, os.WriteFile(stand.script(), []byte(installScriptOnDisk), 0o755))

		require.NoError(t, removeLegacyInstallScript(ctx, stand.root))

		assert.NoFileExists(t, stand.script())
	})
}

// The installation script travels to the container as a tar stream the engine
// extracts at the root of the container's own filesystem.
func TestInstallScriptArchive(t *testing.T) {
	t.Parallel()

	archive, err := installScriptArchive(installScript, 1000, 1001)
	require.NoError(t, err)

	reader := tar.NewReader(archive)

	header, err := reader.Next()
	require.NoError(t, err)
	assert.Equal(t, "tmp/gameap_install.sh", header.Name)
	assert.Equal(t, installScriptPath, installScriptArchiveDir+header.Name)
	assert.Equal(t, byte(tar.TypeReg), header.Typeflag)
	assert.Equal(t, int64(0o755), header.Mode)
	assert.Equal(t, 1000, header.Uid)
	assert.Equal(t, 1001, header.Gid)

	content, err := io.ReadAll(reader)
	require.NoError(t, err)
	assert.Equal(t, installScriptOnDisk, string(content), "line endings are those of a Unix shell")

	_, err = reader.Next()
	require.ErrorIs(t, err, io.EOF, "the archive holds the script and nothing else")
}

func TestSweepInstalledTree_InvalidOwner(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		uid       string
		gid       string
		wantError string
	}{
		{name: "user_name_instead_of_an_id", uid: "gameap", gid: "1000", wantError: "invalid uid: gameap"},
		{name: "group_name_instead_of_an_id", uid: "1000", gid: "gameap", wantError: "invalid gid: gameap"},
		{name: "empty_uid", uid: "", gid: "1000", wantError: "invalid uid: "},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			stand := givenInstallScriptStand(t)

			_, err := sweepInstalledTree(stand.root, tt.uid, tt.gid, true)

			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantError)
		})
	}
}

// What an installation container leaves in the server directory runs on the
// node afterwards, as the tenant. A set-user-ID or set-group-ID bit is cleared
// on every file and directory, whatever else the mode says is kept, and a
// link is not followed to a file outside the tree.
func TestSweepInstalledTree_ClearsSetIDBits(t *testing.T) {
	t.Parallel()

	stand := givenInstallScriptStand(t)
	uid, gid := currentIDs(t)

	require.NoError(t, os.WriteFile(stand.path("srcds_run"), []byte("#!/bin/sh"), 0o755))
	require.NoError(t, os.Chmod(stand.path("srcds_run"), 0o755|os.ModeSetuid))
	require.NoError(t, os.WriteFile(stand.path("game.cfg"), []byte("x"), 0o640))
	require.NoError(t, os.Chmod(stand.path("game.cfg"), 0o640|os.ModeSetgid))
	require.NoError(t, os.Mkdir(stand.path("shared"), 0o775))
	require.NoError(t, os.Chmod(stand.path("shared"), 0o775|os.ModeSetgid|os.ModeSticky))
	require.NoError(t, os.WriteFile(stand.path("shared/ban.txt"), []byte("x"), 0o600))
	require.NoError(t, os.Chmod(stand.path("shared/ban.txt"), 0o600|os.ModeSetuid|os.ModeSetgid))
	require.NoError(t, os.Chmod(stand.secret, 0o700|os.ModeSetuid))
	require.NoError(t, os.Symlink(stand.secret, stand.path("link_to_outside")))

	requireMode(t, stand.path("game.cfg"), 0o640|os.ModeSetgid)
	requireMode(t, stand.path("shared"), os.ModeDir|0o775|os.ModeSetgid|os.ModeSticky)

	report, err := sweepInstalledTree(stand.root, strconv.Itoa(uid), strconv.Itoa(gid), false)

	require.NoError(t, err)
	assertMode(t, stand.path("srcds_run"), 0o755)
	assertMode(t, stand.path("game.cfg"), 0o640)
	assertMode(t, stand.path("shared"), os.ModeDir|0o775|os.ModeSticky)
	assertMode(t, stand.path("shared/ban.txt"), 0o600)
	assertMode(t, stand.secret, 0o700|os.ModeSetuid)
	assert.ElementsMatch(t, []string{"srcds_run", "game.cfg", "shared", "shared/ban.txt"}, report.privilegesDropped.paths)
	assert.Equal(t, 4, report.privilegesDropped.count)
	assert.Zero(t, report.failed.count)
}

// The sweep walks a tree that may hold a link where it expects a directory: it
// is not descended into.
func TestSweepInstalledTree_DoesNotDescendIntoLinks(t *testing.T) {
	t.Parallel()

	stand := givenInstallScriptStand(t)
	uid, gid := currentIDs(t)

	require.NoError(t, os.WriteFile(filepath.Join(stand.outside, "suid"), []byte("x"), 0o755))
	require.NoError(t, os.Chmod(filepath.Join(stand.outside, "suid"), 0o755|os.ModeSetuid))
	require.NoError(t, os.Symlink(stand.outside, stand.path("maps")))

	report, err := sweepInstalledTree(stand.root, strconv.Itoa(uid), strconv.Itoa(gid), false)

	require.NoError(t, err)
	assertMode(t, filepath.Join(stand.outside, "suid"), 0o755|os.ModeSetuid)
	assert.Zero(t, report.privilegesDropped.count)
}

// The tree a container installed is handed to the game server user as root.
// A symlink in it is given the owner itself: what it leads to is not the
// tenant's to receive.
func TestSweepInstalledTreeAsRoot_DoesNotFollowSymlinks(t *testing.T) {
	t.Parallel()
	requireRoot(t)

	stand := givenInstallScriptStand(t)
	require.NoError(t, os.Mkdir(stand.path("maps"), 0o755))
	require.NoError(t, os.WriteFile(stand.path("maps/de_dust2.bsp"), []byte("bsp"), 0o644))
	require.NoError(t, os.Symlink(stand.secret, stand.path("link_to_file")))
	require.NoError(t, os.Symlink(stand.outside, stand.path("link_to_dir")))

	report, err := sweepInstalledTree(stand.root, strconv.Itoa(tenantUID), strconv.Itoa(tenantGID), true)
	require.NoError(t, err)

	for _, name := range []string{".", "maps", "maps/de_dust2.bsp", "link_to_file", "link_to_dir"} {
		assert.Equal(t, tenantUID, ownerOf(t, stand.path(name)), name)
		assert.Equal(t, tenantGID, groupOf(t, stand.path(name)), name)
	}

	assert.Equal(t, 5, report.handedOver)
	assert.Zero(t, ownerOf(t, stand.secret), "the file a link leads to keeps its owner")
	assert.Zero(t, ownerOf(t, stand.outside), "the directory a link leads to keeps its owner")
	stand.assertOutsideUntouched(t)
}

// A device node an installation container made as root gives whoever may open
// it the device. It is removed, and so is no other entry.
func TestSweepInstalledTreeAsRoot_RemovesDeviceNodes(t *testing.T) {
	t.Parallel()
	requireRoot(t)

	stand := givenInstallScriptStand(t)
	require.NoError(t, os.Mkdir(stand.path("dev"), 0o755))
	require.NoError(t, unix.Mknod(stand.path("dev/mem"), unix.S_IFCHR|0o666, int(unix.Mkdev(1, 1))))
	require.NoError(t, unix.Mknod(stand.path("dev/sda"), unix.S_IFBLK|0o666, int(unix.Mkdev(8, 0))))
	require.NoError(t, syscall.Mkfifo(stand.path("dev/console"), 0o600))

	report, err := sweepInstalledTree(stand.root, strconv.Itoa(tenantUID), strconv.Itoa(tenantGID), true)
	require.NoError(t, err)

	for _, name := range []string{"dev/mem", "dev/sda"} {
		_, err = os.Lstat(stand.path(name))
		require.ErrorIs(t, err, os.ErrNotExist, name)
	}

	info, err := os.Lstat(stand.path("dev/console"))
	require.NoError(t, err)
	assert.Equal(t, os.ModeNamedPipe, info.Mode().Type(), "a named pipe is no device")
	assert.Equal(t, tenantUID, ownerOf(t, stand.path("dev/console")))

	assert.ElementsMatch(t, []string{"dev/mem", "dev/sda"}, report.devicesRemoved.paths)
}

// A file with a name outside the server directory may be any file of the node:
// its owner and its mode are those of every name it has. It is handed over
// only when it is the game server user's already, by every sweep, and whatever
// kind of file it is: a symlink, a named pipe a process of root reads or a
// socket it listens on keeps its owner as a regular file does. On macOS, which
// does not let a socket be opened, the socket is listed as not held instead.
func TestSweepInstalledTreeAsRoot_HardLinks(t *testing.T) {
	t.Parallel()
	requireRoot(t)

	sweeps := map[string]func(stand *installScriptStand) (sweepReport, error){
		"after_a_root_container": func(stand *installScriptStand) (sweepReport, error) {
			return sweepInstalledTree(stand.root, strconv.Itoa(tenantUID), strconv.Itoa(tenantGID), true)
		},
		"after_a_container_confined_to_another_user": func(stand *installScriptStand) (sweepReport, error) {
			return sweepConfinedTree(stand.root, strconv.Itoa(tenantUID), strconv.Itoa(tenantGID), 1000)
		},
		"of_a_locked_server_directory": func(stand *installScriptStand) (sweepReport, error) {
			return sweepLockedTree(stand.root, strconv.Itoa(tenantUID), strconv.Itoa(tenantGID))
		},
	}

	for name, sweep := range sweeps {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			stand := givenInstallScriptStand(t)

			require.NoError(t, os.Link(stand.secret, stand.path("passwd")))

			suid := filepath.Join(stand.outside, "su")
			require.NoError(t, os.WriteFile(suid, []byte("ELF"), 0o755))
			require.NoError(t, os.Chmod(suid, 0o755|os.ModeSetuid))
			require.NoError(t, os.Link(suid, stand.path("su")))

			tenantFile := filepath.Join(stand.outside, "tenant.cfg")
			require.NoError(t, os.WriteFile(tenantFile, []byte("x"), 0o644))
			require.NoError(t, os.Chown(tenantFile, tenantUID, 0))
			require.NoError(t, os.Link(tenantFile, stand.path("tenant.cfg")))

			node := t.TempDir()
			ofTheNode := map[string]os.FileMode{
				"shadow.link": os.ModeSymlink,
				"control":     os.ModeNamedPipe,
				"agent.sock":  os.ModeSocket,
			}

			require.NoError(t, os.Symlink(stand.secret, filepath.Join(node, "shadow.link")))
			require.NoError(t, syscall.Mkfifo(filepath.Join(node, "control"), 0o600))
			makeSocket(t, filepath.Join(node, "agent.sock"))

			for entry := range ofTheNode {
				require.NoError(t, unix.Linkat(unix.AT_FDCWD, filepath.Join(node, entry), unix.AT_FDCWD, stand.path(entry), 0))
			}

			report, err := sweep(stand)
			require.NoError(t, err)

			assert.Zero(t, ownerOf(t, stand.secret), "a file of the node keeps its owner")
			assertMode(t, stand.secret, 0o600)
			assert.Zero(t, ownerOf(t, stand.path("passwd")))

			for entry, kind := range ofTheNode {
				for _, path := range []string{filepath.Join(node, entry), stand.path(entry)} {
					assert.Zero(t, ownerOf(t, path), "%s of the node keeps its owner", path)
					assert.Zero(t, groupOf(t, path), "%s of the node keeps its group", path)

					info, err := os.Lstat(path)
					require.NoError(t, err)
					assert.Equal(t, kind, info.Mode().Type(), path)
				}
			}

			kept, notHeld := unlessNotHeld([]string{"passwd", "shadow.link", "control"}, "agent.sock")
			assert.Equal(t, len(kept), report.sharedKept.count)
			assert.ElementsMatch(t, kept, report.sharedKept.paths)
			assert.Equal(t, len(notHeld), report.notHeld.count)
			assert.ElementsMatch(t, notHeld, report.notHeld.paths)

			_, err = os.Lstat(stand.path("su"))
			require.ErrorIs(t, err, os.ErrNotExist, "a set-user-ID file of another owner leaves the tree")
			assert.Zero(t, ownerOf(t, suid))
			assertMode(t, suid, 0o755|os.ModeSetuid)
			assert.Equal(t, sweptList{count: 1, paths: []string{"su"}}, report.sharedRemoved)

			assert.Equal(t, tenantGID, groupOf(t, tenantFile), "a file of the game server user is its to have")
		})
	}
}

// An entry with a name outside the server directory keeps its owner and is
// listed, whoever runs the sweep: a symlink and a named pipe are held and
// listed as kept, and so is a socket where the system lets it be held. macOS
// does not let a socket be opened: the sweep leaves it as it is, and lists it
// as not held.
func TestSweepLockedTree_EntriesWithMoreNamesOfAnotherUser(t *testing.T) {
	t.Parallel()

	stand := givenInstallScriptStand(t)
	uid, gid := currentIDs(t)
	node := t.TempDir()

	kinds := map[string]os.FileMode{
		"shadow.link": os.ModeSymlink,
		"control":     os.ModeNamedPipe,
		"agent.sock":  os.ModeSocket,
	}

	require.NoError(t, os.Symlink(stand.secret, filepath.Join(node, "shadow.link")))
	require.NoError(t, syscall.Mkfifo(filepath.Join(node, "control"), 0o600))
	makeSocket(t, filepath.Join(node, "agent.sock"))

	for entry := range kinds {
		require.NoError(t, unix.Linkat(unix.AT_FDCWD, filepath.Join(node, entry), unix.AT_FDCWD, stand.path(entry), 0))
	}

	// The game server user is another user than the one the entries belong
	// to. The server directory itself is left as it is.
	report, err := sweepLockedTree(stand.root, strconv.Itoa(uid+1), strconv.Itoa(gid+1))
	require.NoError(t, err)

	kept, notHeld := unlessNotHeld([]string{"shadow.link", "control"}, "agent.sock")
	assert.Equal(t, len(kept), report.sharedKept.count)
	assert.ElementsMatch(t, kept, report.sharedKept.paths)
	assert.Equal(t, len(notHeld), report.notHeld.count)
	assert.ElementsMatch(t, notHeld, report.notHeld.paths)
	assert.Zero(t, report.handedOver)

	for entry, kind := range kinds {
		info, err := os.Lstat(stand.path(entry))
		require.NoError(t, err)
		assert.Equal(t, kind, info.Mode().Type(), entry)
		assert.Equal(t, uid, ownerOf(t, stand.path(entry)), entry)
		assert.Equal(t, uint64(2), widen(statOf(t, stand.path(entry)).Nlink), entry)
	}

	stand.assertOutsideUntouched(t)
}

// A file of the node the tenant linked into the server directory has that name
// alone once the node replaces the file by a rename. A container confined to a
// user other than root could not have made a file of root or of a third user:
// whatever its number of names, and whatever kind of file it is, a symlink, a
// named pipe or a socket as much as a regular file, it keeps its owner and its
// mode, and is listed; one that is set-user-ID loses the name it has in the
// tree. What that user made is handed over, a symlink included. After a
// container that ran as root, which can make a file of any user, only a file
// with more names keeps its owner. On macOS, which does not let a socket be
// opened, every sweep leaves the socket as it is, listed as not held.
func TestSweepAsRoot_FilesTheContainerCouldNotHaveMade(t *testing.T) {
	t.Parallel()
	requireRoot(t)

	const containerUID = 1000

	plant := func(t *testing.T) *installScriptStand {
		t.Helper()

		stand := givenInstallScriptStand(t)

		require.NoError(t, os.Mkdir(stand.path("lib"), 0o755))
		ofTheNode := filepath.Join(t.TempDir(), "libc.so.6")
		require.NoError(t, os.WriteFile(ofTheNode, []byte("ELF"), 0o644))
		require.NoError(t, os.Link(ofTheNode, stand.path("lib/libc.so.6")))
		require.NoError(t, os.WriteFile(ofTheNode+".new", []byte("ELF, newer"), 0o644))
		require.NoError(t, os.Rename(ofTheNode+".new", ofTheNode))

		require.NoError(t, os.WriteFile(stand.path("shadow"), []byte("root:$6$hash"), 0o640))
		require.NoError(t, os.WriteFile(stand.path("third.cfg"), []byte("x"), 0o600))
		require.NoError(t, os.Chown(stand.path("third.cfg"), 1003, 1003))

		require.NoError(t, os.Mkdir(stand.path("bin"), 0o755))
		require.NoError(t, os.WriteFile(stand.path("bin/sudo"), []byte("ELF"), 0o755))
		require.NoError(t, os.Chmod(stand.path("bin/sudo"), 0o755|os.ModeSetuid))

		require.NoError(t, os.Link(stand.secret, stand.path("passwd")))

		for name, mode := range map[string]os.FileMode{"installed.cfg": 0o644, "bin/srcds": 0o755} {
			require.NoError(t, os.WriteFile(stand.path(name), []byte("x"), mode))
			require.NoError(t, os.Chown(stand.path(name), containerUID, containerUID))
		}

		require.NoError(t, os.Chmod(stand.path("bin/srcds"), 0o755|os.ModeSetuid))

		require.NoError(t, os.Symlink("/etc/shadow", stand.path("shadow.link")))
		require.NoError(t, syscall.Mkfifo(stand.path("control"), 0o600))
		makeSocket(t, stand.path("third.sock"))
		require.NoError(t, os.Lchown(stand.path("third.sock"), 1003, 1003))

		require.NoError(t, os.Symlink("srcds", stand.path("bin/run")))
		require.NoError(t, os.Lchown(stand.path("bin/run"), containerUID, containerUID))

		require.Equal(t, uint64(1), widen(statOf(t, stand.path("lib/libc.so.6")).Nlink))

		return stand
	}

	t.Run("after_a_container_confined_to_another_user", func(t *testing.T) {
		t.Parallel()

		stand := plant(t)

		report, err := sweepConfinedTree(stand.root, strconv.Itoa(tenantUID), strconv.Itoa(tenantGID), containerUID)
		require.NoError(t, err)

		for name, owner := range map[string]int{
			"lib/libc.so.6": 0, "shadow": 0, "third.cfg": 1003, "passwd": 0,
			"shadow.link": 0, "control": 0, "third.sock": 1003,
		} {
			assert.Equal(t, owner, ownerOf(t, stand.path(name)), name)
			assert.Equal(t, owner, groupOf(t, stand.path(name)), name)
		}

		assertMode(t, stand.path("lib/libc.so.6"), 0o644)
		assertMode(t, stand.path("shadow"), 0o640)
		assertMode(t, stand.path("control"), os.ModeNamedPipe|0o600)

		kept, notHeld := unlessNotHeld([]string{"lib/libc.so.6", "shadow", "third.cfg", "shadow.link", "control"},
			"third.sock")
		assert.Equal(t, len(kept), report.otherKept.count)
		assert.ElementsMatch(t, kept, report.otherKept.paths)
		assert.Equal(t, sweptList{count: 1, paths: []string{"passwd"}}, report.sharedKept)
		assert.Equal(t, len(notHeld), report.notHeld.count)
		assert.ElementsMatch(t, notHeld, report.notHeld.paths)

		_, err = os.Lstat(stand.path("bin/sudo"))
		require.ErrorIs(t, err, os.ErrNotExist, "a set-user-ID file of root leaves the tree")
		assert.Equal(t, sweptList{count: 1, paths: []string{"bin/sudo"}}, report.otherRemoved)

		for _, name := range []string{".", "lib", "bin", "installed.cfg", "bin/srcds", "bin/run"} {
			assert.Equal(t, tenantUID, ownerOf(t, stand.path(name)), name)
			assert.Equal(t, tenantGID, groupOf(t, stand.path(name)), name)
		}

		assertMode(t, stand.path("bin/srcds"), 0o755)
		assert.Equal(t, 6, report.handedOver)
		stand.assertOutsideUntouched(t)
	})

	sweeps := map[string]func(stand *installScriptStand) (sweepReport, error){
		"after_a_root_container": func(stand *installScriptStand) (sweepReport, error) {
			return sweepInstalledTree(stand.root, strconv.Itoa(tenantUID), strconv.Itoa(tenantGID), true)
		},
		"of_a_locked_server_directory": func(stand *installScriptStand) (sweepReport, error) {
			return sweepLockedTree(stand.root, strconv.Itoa(tenantUID), strconv.Itoa(tenantGID))
		},
	}

	for name, sweep := range sweeps {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			stand := plant(t)

			report, err := sweep(stand)
			require.NoError(t, err)

			handedOver, notHeld := unlessNotHeld([]string{
				"lib/libc.so.6", "shadow", "third.cfg", "bin/sudo", "installed.cfg",
				"shadow.link", "control", "bin/run",
			}, "third.sock")

			for _, name := range handedOver {
				assert.Equal(t, tenantUID, ownerOf(t, stand.path(name)), name)
				assert.Equal(t, tenantGID, groupOf(t, stand.path(name)), name)
			}

			for _, name := range notHeld {
				assert.Equal(t, 1003, ownerOf(t, stand.path(name)), name)
				assert.Equal(t, 1003, groupOf(t, stand.path(name)), name)
			}

			assert.Equal(t, len(notHeld), report.notHeld.count)
			assert.ElementsMatch(t, notHeld, report.notHeld.paths)
			assertMode(t, stand.path("bin/sudo"), 0o755)
			assert.Zero(t, ownerOf(t, stand.path("passwd")))
			assert.Equal(t, sweptList{count: 1, paths: []string{"passwd"}}, report.sharedKept)
			assert.Zero(t, report.otherKept.count)
			assert.Zero(t, report.otherRemoved.count)
			stand.assertOutsideUntouched(t)
		})
	}
}

// Below the depth the sweep descends to nothing is checked, so nothing stays
// there, whatever it is: the directory on that depth is removed with all it
// holds, without following a link out of the tree, and the sweep fails. A
// file with a name outside keeps that name.
func TestSweepTree_RemovesWhatLiesBelowItsDepth(t *testing.T) {
	t.Parallel()

	stand := givenInstallScriptStand(t)
	uid, gid := currentIDs(t)

	require.NoError(t, os.MkdirAll(stand.path("a/b/c/d/e"), 0o755))
	require.NoError(t, os.MkdirAll(stand.path("a/b/c/empty"), 0o755))
	require.NoError(t, os.WriteFile(stand.path("a/b/c/srcds"), []byte("ELF"), 0o755))
	require.NoError(t, os.Chmod(stand.path("a/b/c/srcds"), 0o755|os.ModeSetuid))
	require.NoError(t, os.WriteFile(stand.path("a/b/c/d/e/server.cfg"), []byte("x"), 0o600))
	require.NoError(t, syscall.Mkfifo(stand.path("a/b/c/d/fifo"), 0o600))
	makeSocket(t, stand.path("a/b/c/d/e/socket"))
	require.NoError(t, os.Link(stand.secret, stand.path("a/b/c/d/e/passwd")))
	require.NoError(t, os.Symlink(stand.secret, stand.path("a/b/c/d/passwd")))
	require.NoError(t, os.Symlink(stand.outside, stand.path("a/b/c/outside")))
	require.NoError(t, os.WriteFile(stand.path("a/b.cfg"), []byte("x"), 0o640))

	report, err := sweepTree(stand.root, fileOwner{uid: uid, gid: gid}, false, 2)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "a/b: the tree is nested too deep, the directory is removed with all it held")
	assert.Equal(t, sweptList{count: 1, paths: []string{"a/b"}}, report.failed)
	assert.Equal(t, sweptList{count: 1, paths: []string{"a/b"}}, report.tooDeep)

	_, err = os.Lstat(stand.path("a/b"))
	require.ErrorIs(t, err, os.ErrNotExist)
	assertMode(t, stand.path("a"), os.ModeDir|0o755)
	assertMode(t, stand.path("a/b.cfg"), 0o640)
	stand.assertOutsideUntouched(t)
	assert.Equal(t, uint64(1), widen(statOf(t, stand.secret).Nlink), "the file outside keeps its own name")
}

// A root installation container can nest a set-user-ID file or a device node
// deeper than the sweep descends. Nothing keeps the tenant from them there:
// the file manager of the daemon reaches any depth as root, a directory
// closed to everyone included. They go with the directory the sweep stops at,
// and what lies above it is swept.
func TestSweepTreeAsRoot_RemovesWhatLiesBelowItsDepth(t *testing.T) {
	t.Parallel()
	requireRoot(t)

	stand := givenInstallScriptStand(t)
	require.NoError(t, os.MkdirAll(stand.path("a/b/c/d/e/f"), 0o755))
	require.NoError(t, os.WriteFile(stand.path("a/b/c/su"), []byte("ELF"), 0o755))
	require.NoError(t, os.Chmod(stand.path("a/b/c/su"), 0o755|os.ModeSetuid))
	require.NoError(t, unix.Mknod(stand.path("a/b/c/d/zero"), unix.S_IFCHR|0o666, int(unix.Mkdev(1, 5))))
	require.NoError(t, unix.Mknod(stand.path("a/b/c/d/loop"), unix.S_IFBLK|0o666, int(unix.Mkdev(7, 0))))
	require.NoError(t, syscall.Mkfifo(stand.path("a/b/c/d/e/fifo"), 0o600))
	makeSocket(t, stand.path("a/b/c/d/e/socket"))
	require.NoError(t, os.Link(stand.secret, stand.path("a/b/c/d/e/f/passwd")))
	require.NoError(t, os.Symlink(stand.outside, stand.path("a/b/c/d/e/f/outside")))
	require.NoError(t, os.Chmod(stand.path("a/b/c/d/e"), 0o000))
	require.NoError(t, os.Chmod(stand.path("a/b/c/d"), 0o700))

	report, err := sweepTree(stand.root, fileOwner{uid: tenantUID, gid: tenantGID}, true, 2)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "a/b: the tree is nested too deep, the directory is removed with all it held")
	assert.Equal(t, sweptList{count: 1, paths: []string{"a/b"}}, report.tooDeep)

	_, err = os.Lstat(stand.path("a/b"))
	require.ErrorIs(t, err, os.ErrNotExist)
	assert.Equal(t, tenantUID, ownerOf(t, stand.path("a")), "what lies above is swept")
	stand.assertOutsideUntouched(t)
	assert.Zero(t, ownerOf(t, stand.secret))
	assert.Equal(t, uint64(1), widen(statOf(t, stand.secret).Nlink), "the file outside keeps its own name")
}

// The sweep of a server directory locked to root hands over everything below
// it, and leaves the server directory itself as it is, its set-group-ID bit
// included: it stays locked until the sweep is over, and is then given back.
func TestSweepLockedTreeAsRoot_LeavesTheServerDirectoryItself(t *testing.T) {
	t.Parallel()
	requireRoot(t)

	stand := givenInstallScriptStand(t)
	require.NoError(t, os.MkdirAll(stand.path("bin/x64"), 0o755))
	require.NoError(t, os.WriteFile(stand.path("bin/x64/su"), []byte("ELF"), 0o755))
	require.NoError(t, os.Chmod(stand.path("bin/x64/su"), 0o755|os.ModeSetuid))
	require.NoError(t, os.Chmod(stand.serverDir, 0o700|os.ModeSetgid))
	requireMode(t, stand.serverDir, os.ModeDir|os.ModeSetgid|0o700)

	report, err := sweepLockedTree(stand.root, strconv.Itoa(tenantUID), strconv.Itoa(tenantGID))

	require.NoError(t, err)
	assert.Zero(t, ownerOf(t, stand.serverDir))
	assert.Zero(t, groupOf(t, stand.serverDir))
	assertMode(t, stand.serverDir, os.ModeDir|os.ModeSetgid|0o700)

	for _, name := range []string{"bin", "bin/x64", "bin/x64/su"} {
		assert.Equal(t, tenantUID, ownerOf(t, stand.path(name)), name)
		assert.Equal(t, tenantGID, groupOf(t, stand.path(name)), name)
	}

	assertMode(t, stand.path("bin/x64/su"), 0o755)
	assert.Equal(t, 3, report.handedOver)
	assert.Equal(t, sweptList{count: 1, paths: []string{"bin/x64/su"}}, report.privilegesDropped)
}

// The removal of what lies below the depth of the sweep holds a few
// descriptors whatever the depth of the tree, as the sweep holds a few on
// every level above. The tree is not as deep as one a container can make:
// macOS takes seconds per level once a path is longer than it lets a process
// name, and a tree deeper than the descriptors the removal may hold proves as
// much.
//
// Not parallel: it lowers the limit of descriptors for the whole process.
func TestSweepTree_RemovesADeepTreeWithFewDescriptors(t *testing.T) {
	stand := givenInstallScriptStand(t)
	uid, gid := currentIDs(t)

	const (
		depth       = 400
		descriptors = 64
	)

	bottom := mkdirChain(t, stand.serverDir, depth, func(fd int) {
		file, err := unix.Openat(fd, "server.cfg", unix.O_CREAT|unix.O_WRONLY|unix.O_CLOEXEC, 0o600)
		require.NoError(t, err)
		require.NoError(t, unix.Close(file))
	})
	require.NoError(t, unix.Close(bottom))

	var limit unix.Rlimit
	require.NoError(t, unix.Getrlimit(unix.RLIMIT_NOFILE, &limit))
	t.Cleanup(func() { assert.NoError(t, unix.Setrlimit(unix.RLIMIT_NOFILE, &limit)) })
	require.NoError(t, unix.Setrlimit(unix.RLIMIT_NOFILE, &unix.Rlimit{Cur: descriptors, Max: limit.Max}))

	report, err := sweepTree(stand.root, fileOwner{uid: uid, gid: gid}, false, 2)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "d/d: the tree is nested too deep, the directory is removed with all it held")
	assert.Equal(t, sweptList{count: 1, paths: []string{"d/d"}}, report.tooDeep)

	_, err = os.Lstat(stand.path("d/d"))
	require.ErrorIs(t, err, os.ErrNotExist)
	_, err = os.Lstat(stand.path("d/server.cfg"))
	require.NoError(t, err, "what lies above the depth of the sweep stays")
}

// The removal flattens the tree into the directory it removes, and takes from
// no other directory than one it found there, wherever the tenant has moved
// that one meanwhile: what lies next to it where it is now stays.
func TestFlattenDir_TakesOnlyFromTheDirectoryItHolds(t *testing.T) {
	t.Parallel()

	stand := givenInstallScriptStand(t)
	require.NoError(t, os.MkdirAll(stand.path("a/b/c/d"), 0o755))
	require.NoError(t, os.WriteFile(stand.path("a/b/c/d/server.cfg"), []byte("x"), 0o600))
	require.NoError(t, os.WriteFile(stand.path("a/b/file"), []byte("x"), 0o600))
	require.NoError(t, os.Symlink(stand.outside, stand.path("a/b/link")))
	require.NoError(t, os.Mkdir(stand.path("elsewhere"), 0o755))
	require.NoError(t, os.WriteFile(stand.path("elsewhere/keep"), []byte("x"), 0o600))

	top, err := unix.Open(stand.path("a"), unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	require.NoError(t, err)
	t.Cleanup(func() { _ = unix.Close(top) })

	b, err := unix.Open(stand.path("a/b"), removeDirFlags, 0)
	require.NoError(t, err)
	t.Cleanup(func() { _ = unix.Close(b) })

	require.NoError(t, os.Rename(stand.path("a/b"), stand.path("elsewhere/b")))

	changed, err := flattenDir(b, top)

	require.NoError(t, err)
	assert.True(t, changed)

	left, err := os.ReadDir(stand.path("elsewhere/b"))
	require.NoError(t, err)
	assert.Empty(t, left, "what the directory held is gone from it")
	assert.FileExists(t, stand.path("elsewhere/keep"))

	moved, err := os.ReadDir(stand.path("a"))
	require.NoError(t, err)
	require.Len(t, moved, 1, "the directory it held is in the one the removal removes")
	assert.True(t, strings.HasPrefix(moved[0].Name(), ".removed-"), moved[0].Name())
	assert.FileExists(t, stand.path(filepath.Join("a", moved[0].Name(), "d/server.cfg")))

	stand.assertOutsideUntouched(t)
}

// What the removal finds in place of a directory it listed is removed as it
// stands: a symlink put there is not followed to the directory it names. A
// directory that holds something is flattened into the one the removal
// removes.
func TestClearEntry(t *testing.T) {
	t.Parallel()

	stand := givenInstallScriptStand(t)
	require.NoError(t, os.Symlink(stand.outside, stand.path("link")))
	require.NoError(t, os.WriteFile(stand.path("file"), []byte("x"), 0o600))
	require.NoError(t, os.Mkdir(stand.path("empty"), 0o755))
	require.NoError(t, os.MkdirAll(stand.path("full/sub"), 0o755))
	require.NoError(t, os.WriteFile(stand.path("full/sub/server.cfg"), []byte("x"), 0o600))

	dir, err := unix.Open(stand.serverDir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	require.NoError(t, err)
	t.Cleanup(func() { _ = unix.Close(dir) })

	for _, name := range []string{"link", "file", "empty", "full"} {
		changed, err := clearEntry(dir, name)

		require.NoError(t, err, name)
		assert.True(t, changed, name)

		_, err = os.Lstat(stand.path(name))
		require.ErrorIs(t, err, os.ErrNotExist, name)
	}

	changed, err := clearEntry(dir, "missing")
	require.NoError(t, err)
	assert.False(t, changed, "nothing was there to remove")

	stand.assertOutsideUntouched(t)

	left, err := os.ReadDir(stand.serverDir)
	require.NoError(t, err)
	require.Len(t, left, 1, "the directory full held is moved up")
	assert.FileExists(t, stand.path(filepath.Join(left[0].Name(), "server.cfg")))
}

// A tree below the depth of the sweep is removed whatever its shape: wide
// directories are listed a batch at a time, and every chain is flattened.
func TestSweepTree_RemovesAWideAndDeepTree(t *testing.T) {
	t.Parallel()

	stand := givenInstallScriptStand(t)
	uid, gid := currentIDs(t)

	require.NoError(t, os.MkdirAll(stand.path("a/b"), 0o755))

	for chain := range 3 {
		dir := stand.path(filepath.Join("a/b", strconv.Itoa(chain)))
		require.NoError(t, os.Mkdir(dir, 0o755))

		bottom := mkdirChain(t, dir, 60, func(fd int) {
			for i := range 3 {
				file, err := unix.Openat(fd, "f"+strconv.Itoa(i), unix.O_CREAT|unix.O_WRONLY|unix.O_CLOEXEC, 0o600)
				require.NoError(t, err)
				require.NoError(t, unix.Close(file))
			}
		})
		require.NoError(t, unix.Close(bottom))
	}

	for i := range 3 * sweepListBatch {
		require.NoError(t, os.WriteFile(stand.path(filepath.Join("a/b", "wide"+strconv.Itoa(i))), nil, 0o600))
		require.NoError(t, os.MkdirAll(stand.path(filepath.Join("a/b", "tree"+strconv.Itoa(i), "x")), 0o755))
	}

	report, err := sweepTree(stand.root, fileOwner{uid: uid, gid: gid}, false, 2)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "a/b: the tree is nested too deep, the directory is removed with all it held")
	assert.Equal(t, sweptList{count: 1, paths: []string{"a/b"}}, report.tooDeep)

	_, err = os.Lstat(stand.path("a/b"))
	require.ErrorIs(t, err, os.ErrNotExist)
	assertMode(t, stand.path("a"), os.ModeDir|0o755)
	stand.assertOutsideUntouched(t)
}

// mkdirChain makes depth directories named d, each in the one before, below
// dir, runs each in every one of them, and returns the deepest one open. It
// goes by descriptors: the path of the deepest one may be longer than the
// system lets a process name.
func mkdirChain(t *testing.T, dir string, depth int, each func(fd int)) int {
	t.Helper()

	fd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	require.NoError(t, err)

	for range depth {
		require.NoError(t, unix.Mkdirat(fd, "d", 0o755))

		next, err := unix.Openat(fd, "d", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
		require.NoError(t, err)
		require.NoError(t, unix.Close(fd))
		fd = next

		if each != nil {
			each(fd)
		}
	}

	return fd
}

// makeSocket binds a unix socket and moves it to path: the address a socket is
// bound to is short, and path may not be.
func makeSocket(t *testing.T, path string) {
	t.Helper()

	dir, err := os.MkdirTemp("", "gs")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	fd, err := unix.Socket(unix.AF_UNIX, unix.SOCK_STREAM, 0)
	require.NoError(t, err)
	t.Cleanup(func() { _ = unix.Close(fd) })

	address := filepath.Join(dir, "s")
	require.NoError(t, unix.Bind(fd, &unix.SockaddrUnix{Name: address}))
	require.NoError(t, os.Rename(address, path))
}

func requireRoot(t *testing.T) {
	t.Helper()

	if os.Geteuid() != 0 {
		t.Skip("changing the owner of files and making device nodes requires root")
	}
}

func currentIDs(t *testing.T) (uid, gid int) {
	t.Helper()

	return os.Getuid(), os.Getgid()
}

func requireMode(t *testing.T, path string, mode os.FileMode) {
	t.Helper()

	info, err := os.Lstat(path)
	require.NoError(t, err)
	require.Equal(t, mode, info.Mode(), "the system keeps the mode the test sets on %s", path)
}

func assertMode(t *testing.T, path string, mode os.FileMode) {
	t.Helper()

	info, err := os.Lstat(path)
	require.NoError(t, err)
	assert.Equal(t, mode, info.Mode(), path)
}

func ownerOf(t *testing.T, path string) int {
	t.Helper()

	return int(statOf(t, path).Uid)
}

func groupOf(t *testing.T, path string) int {
	t.Helper()

	return int(statOf(t, path).Gid)
}

func statOf(t *testing.T, path string) *syscall.Stat_t {
	t.Helper()

	info, err := os.Lstat(path)
	require.NoError(t, err)

	stat, ok := info.Sys().(*syscall.Stat_t)
	require.True(t, ok)

	return stat
}
