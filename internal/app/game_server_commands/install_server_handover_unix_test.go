//go:build linux || darwin

package gameservercommands

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const nodeFileContent = "root:$6$hash:19000:0:99999:7:::\n"

// leaveOrphan gives a file of the node, root's and private, the name rel in the
// server directory, as the tenant does where hard links are not protected,
// and has the node put a new file in place of its own then, as it does with
// /etc/shadow on every change of a user. The name in the server directory is
// the only one left of the old file. The test host protects hard links, so
// root makes the link the tenant would make.
func (s *installStand) leaveOrphan(t *testing.T, rel string) string {
	t.Helper()

	node := filepath.Join(t.TempDir(), "shadow")
	require.NoError(t, os.WriteFile(node, []byte(nodeFileContent), 0o600))

	name := filepath.Join(s.serverDir, filepath.FromSlash(rel))
	require.NoError(t, os.MkdirAll(filepath.Dir(name), 0o755))
	require.NoError(t, os.Link(node, name))

	require.NoError(t, os.WriteFile(node+"+", []byte("root:$6$changed:19001:0:99999:7:::\n"), 0o600))
	require.NoError(t, os.Rename(node+"+", node))

	return name
}

// Where hard links are not protected, a tenant can give a file of the node a
// name in the server directory, and the node can leave that name the only one
// of the file: it has one name then, and is root's. The installation tells
// such a file by what it is rather than by its names: it hands the game server
// user what it wrote, every directory and what is the user's already, and
// leaves any other file as it is, saying so. Where hard links are protected,
// the tenant cannot give a file of the node a name, and a file with one name
// is handed over, as it was.
func TestInstallatorAsRoot_FileOfTheNodeLeftWithTheTenantsNameOnly(t *testing.T) {
	t.Parallel()

	archive := givenTarGz(t, "game.tar.gz",
		archiveEntry{name: "cstrike/"},
		archiveEntry{name: "cstrike/server.cfg", body: "hostname"},
		archiveEntry{name: "hlds_run", body: "#!/bin/sh", mode: 0o755},
		archiveEntry{name: "libSDL2.so", linkname: "libSDL2-2.0.so.0"},
		archiveEntry{name: "libSDL2-2.0.so.0", body: "ELF", mode: 0o755},
	)

	for _, protected := range []bool{false, true} {
		for deliveryName, delivery := range deliveries {
			for kind := range installatorKinds {
				t.Run(fmt.Sprintf("protected=%t/%s/%s", protected, deliveryName, kind), func(t *testing.T) {
					t.Parallel()

					stand := givenInstallStand(t)
					uid, gid := requireRootAndTenant(t, stand)
					stand.handOver(t, uid, gid)
					stand.hardLinksProtected = func() bool { return protected }

					orphan := stand.leaveOrphan(t, "cstrike/banned.cfg")

					users := filepath.Join(stand.serverDir, "cstrike", "users.cfg")
					require.NoError(t, os.WriteFile(users, []byte("STEAM_0:1:1"), 0o600))
					require.NoError(t, os.Chown(users, uid, gid))

					err := stand.install(kind, delivery(t, archive))

					require.NoError(t, err)
					stand.assertOutsideUntouched(t)

					for _, name := range []string{
						".", "cstrike", "cstrike/server.cfg", "hlds_run", "libSDL2.so", "libSDL2-2.0.so.0", "cstrike/users.cfg",
					} {
						got := ownershipOf(t, filepath.Join(stand.serverDir, filepath.FromSlash(name)))
						assert.Equal(t, uid, got.uid, name)
						assert.Equal(t, gid, got.gid, name)
					}

					assertInstalledFile(t, orphan, nodeFileContent, 0o600)

					warning := `Warning: "cstrike/banned.cfg" in the server directory was not given to gameap-user: ` +
						"it belongs to another user and was not written by the daemon now, " +
						"and with hard links not protected on this node it may be a file of the node that has no other name left"

					if protected {
						assert.Equal(t, uid, ownershipOf(t, orphan).uid, "the file is handed over, as it was")
						assert.NotContains(t, stand.output.String(), "banned.cfg")

						return
					}

					assert.Zero(t, ownershipOf(t, orphan).uid, "the file of the node stays root's")
					assert.Zero(t, ownershipOf(t, orphan).gid, "the file of the node stays root's")
					assert.Contains(t, stand.output.String(), warning)
				})
			}
		}
	}
}

// A set-user-ID file of root's in a directory of root's in the server directory
// is out of reach of the game server user, until the directory is handed over:
// it would run as root for the user then. Where hard links are not protected,
// the installation leaves a file of another user it did not write as it is,
// and such a file is removed instead, which the output says. Where they are,
// the file has one name and is handed over, without the set-user-ID bit. The
// installation from Steam hands the directory over before steamcmd runs in it.
func TestInstallatorAsRoot_SetUserIDFileOfRootLeftInTheServerDirectory(t *testing.T) {
	t.Parallel()

	archive := givenTarGz(t, "game.tar.gz", archiveEntry{name: "hlds_run", body: "#!/bin/sh", mode: 0o755})

	sources := map[string]func(t *testing.T, stand *installStand) *installationRule{
		"archive": func(*testing.T, *installStand) *installationRule {
			return localArchiveRule(archive)
		},
		"steam": func(t *testing.T, stand *installStand) *installationRule {
			t.Helper()

			stand.cfg.SteamCMDPath = filepath.Join(stand.cfg.WorkPath, "steamcmd")
			require.NoError(t, os.Mkdir(stand.cfg.SteamCMDPath, 0o755))

			return steamRule()
		},
	}

	for _, protected := range []bool{false, true} {
		for sourceName, source := range sources {
			for kind := range installatorKinds {
				t.Run(fmt.Sprintf("protected=%t/%s/%s", protected, sourceName, kind), func(t *testing.T) {
					t.Parallel()

					stand := givenInstallStand(t)
					uid, gid := requireRootAndTenant(t, stand)
					stand.resolveLinks(t)
					stand.handOver(t, uid, gid)
					stand.hardLinksProtected = func() bool { return protected }

					locked := filepath.Join(stand.serverDir, "bin")
					require.NoError(t, os.Mkdir(locked, 0o700))

					su := filepath.Join(locked, "su")
					require.NoError(t, os.WriteFile(su, []byte("ELF"), 0o755))
					require.NoError(t, os.Chmod(su, 0o755|os.ModeSetuid))

					require.NoError(t, stand.install(kind, source(t, stand)))

					assert.Equal(t, uid, ownershipOf(t, locked).uid)
					assertSetUserIDFileHandled(t, stand, su, protected, uid, gid)
				})
			}
		}
	}
}

// assertSetUserIDFileHandled checks su, the set-user-ID file of root's the
// installation found: given to the game server user without the bit where hard
// links are protected, removed with a warning elsewhere.
func assertSetUserIDFileHandled(t *testing.T, stand *installStand, su string, protected bool, uid, gid int) {
	t.Helper()

	if protected {
		assert.Equal(t, fileOwnership{uid: uid, gid: gid, mode: 0o755}, ownershipOf(t, su))
		assert.NotContains(t, stand.output.String(), `"bin/su"`)

		return
	}

	assert.NoFileExists(t, su)
	assert.Contains(t, stand.output.String(),
		`Warning: "bin/su" in the server directory was removed: it is set-user-ID and is not given away, `+
			"as it belongs to another user and was not written by the daemon now")
}

// An archive is unpacked with the owner given to every entry as it is written.
// A file of a local directory repository, and one that is no archive and is
// stored as it is, are written as root and handed over at the end, by what they
// are: where hard links are not protected too, they are the game server
// user's, next to the file of the node that is not.
func TestInstallatorAsRoot_FilesWrittenAsRootAreHandedOver(t *testing.T) {
	t.Parallel()

	repository := repositoryTempDir(t)
	require.NoError(t, os.MkdirAll(filepath.Join(repository, "game", "cstrike"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(repository, "game", "cstrike", "server.cfg"), []byte("hostname"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(repository, "game", "hlds_run"), []byte("#!/bin/sh"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(repository, "server.jar"), []byte("PK"), 0o644))

	sources := map[string]struct {
		rule    func(t *testing.T) *installationRule
		written []string
	}{
		"local_directory": {
			rule: func(*testing.T) *installationRule {
				return localDirectoryRule(filepath.Join(repository, "game"))
			},
			written: []string{"cstrike/server.cfg", "hlds_run"},
		},
		"local_file": {
			rule: func(*testing.T) *installationRule {
				return localArchiveRule(filepath.Join(repository, "server.jar"))
			},
			written: []string{"server.jar"},
		},
		"remote_file": {
			rule: func(t *testing.T) *installationRule {
				t.Helper()

				return remoteRule(givenRemoteRepository(t, repository) + "/server.jar")
			},
			written: []string{"server.jar"},
		},
	}

	for _, protected := range []bool{false, true} {
		for sourceName, source := range sources {
			for kind := range installatorKinds {
				t.Run(fmt.Sprintf("protected=%t/%s/%s", protected, sourceName, kind), func(t *testing.T) {
					t.Parallel()

					stand := givenInstallStand(t)
					uid, gid := requireRootAndTenant(t, stand)
					stand.handOver(t, uid, gid)
					stand.hardLinksProtected = func() bool { return protected }

					orphan := stand.leaveOrphan(t, "cstrike/banned.cfg")

					require.NoError(t, stand.install(kind, source.rule(t)))

					for _, name := range append([]string{".", "cstrike"}, source.written...) {
						got := ownershipOf(t, filepath.Join(stand.serverDir, filepath.FromSlash(name)))
						assert.Equal(t, uid, got.uid, name)
						assert.Equal(t, gid, got.gid, name)
						assert.NotContains(t, stand.output.String(), fmt.Sprintf("Warning: %q", name))
					}

					assertInstalledFile(t, orphan, nodeFileContent, 0o600)

					if protected {
						assert.Equal(t, uid, ownershipOf(t, orphan).uid, "the file is handed over, as it was")

						return
					}

					assert.Zero(t, ownershipOf(t, orphan).uid, "the file of the node stays root's")
					assert.Contains(t, stand.output.String(), `Warning: "cstrike/banned.cfg" in the server directory`)
				})
			}
		}
	}
}

// moreNames is how many names the tests below give one file: more than the
// output names, which tells the first maxReportedLeftAlone and counts the rest.
const moreNames = maxReportedLeftAlone + 5

// giveMoreNames gives the file name in dir, made for uid and gid, moreNames
// names there in all, and returns them.
func giveMoreNames(t *testing.T, dir, name string, uid, gid int) []string {
	t.Helper()

	first := filepath.Join(dir, name)
	require.NoError(t, os.WriteFile(first, []byte("own"), 0o644))
	require.NoError(t, os.Chown(first, uid, gid))

	names := []string{first}
	for i := 1; i < moreNames; i++ {
		names = append(names, filepath.Join(dir, fmt.Sprintf("%s.%02d", name, i)))
		require.NoError(t, os.Link(first, names[i]))
	}

	return names
}

// assertLines checks that output has line as one of its lines.
func assertLines(t *testing.T, output, line string) {
	t.Helper()

	assert.Contains(t, strings.Split(output, "\n"), line, "the installation output:\n%s", output)
}

// A member of the game server group can give a file of its own more names in
// the shared steamcmd directory than the installation output names. The share
// leaves each of them as it is, names the first ones and counts the rest, as
// left as they were: sharing a directory removes nothing.
func TestInstallatorAsRoot_TheShareOfTheSteamCMDDirCountsTheRestAsLeftAsTheyWere(t *testing.T) {
	t.Parallel()

	stand := givenInstallStand(t)
	uid, gid := requireRootAndTenant(t, stand)
	stand.resolveLinks(t)

	stand.cfg.SteamCMDPath = filepath.Join(stand.cfg.WorkPath, "steamcmd")
	require.NoError(t, os.Mkdir(stand.cfg.SteamCMDPath, 0o755))

	names := giveMoreNames(t, stand.cfg.SteamCMDPath, "own.dat", uid, gid)

	require.NoError(t, stand.install("installer", steamRule()), stand.output.String())

	for _, name := range names {
		info, err := os.Lstat(name)
		require.NoError(t, err, "%s is left where it is", name)

		stat, ok := info.Sys().(*syscall.Stat_t)
		require.True(t, ok)
		assert.EqualValues(t, moreNames, stat.Nlink, "%s keeps all its names", name)
	}

	output := stand.output.String()
	assert.Equal(t, maxReportedLeftAlone, strings.Count(output,
		"was not shared with the game server group: it has more names than this one"))
	assertLines(t, output, "... and 5 more entries were left as they were")
	assert.NotContains(t, output, "or removed")
}

// The hand-over of a server directory leaves a file of another user with more
// names than one as it is, and removes such a file that runs with privileges
// instead. It tells a removal once the directory it was in is listed to its
// end, after what it left as it was: a removal can be among the entries it
// counts rather than names, and the count says so.
func TestInstallatorAsRoot_TheHandOverCountsTheRestAsLeftAsTheyWereOrRemoved(t *testing.T) {
	t.Parallel()

	stand := givenInstallStand(t)
	uid, gid := requireRootAndTenant(t, stand)
	stand.handOver(t, uid, gid)

	giveMoreNames(t, stand.serverDir, "linked.cfg", 0, 0)

	privileged := filepath.Join(stand.outside, "su")
	require.NoError(t, os.WriteFile(privileged, []byte("ELF"), 0o755))
	require.NoError(t, os.Chmod(privileged, os.ModeSetuid|0o755))
	require.NoError(t, os.Link(privileged, filepath.Join(stand.serverDir, "su")))

	err := stand.install("updater", localArchiveRule(localRepositoryFixture(t, "game.tar.gz")))
	require.NoError(t, err, stand.output.String())

	assert.NoFileExists(t, filepath.Join(stand.serverDir, "su"))
	assert.Equal(t, fileOwnership{mode: os.ModeSetuid | 0o755}, ownershipOf(t, privileged),
		"the other name keeps the file as it was")

	output := stand.output.String()
	assert.Equal(t, maxReportedLeftAlone, strings.Count(output,
		"was not given to gameap-user: it has more names than this one"))
	assert.NotContains(t, output, "was removed", "the removal is not among the entries named")
	assertLines(t, output, "... and 6 more entries were left as they were, or removed")
}
