//go:build linux || darwin

package gameservercommands

import (
	"archive/zip"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// An installation container that ran as root leaves the server directory
// locked to root, root:root with the mode 0700, where its check failed or it
// may still be running, with what it left there unchecked: a set-user-ID file
// of root among it. An installation from an archive unpacks into the directory
// before it hands it over, the directory itself last, and a tar may have an
// entry for the directory itself ("./") with a mode that opens it to the other
// users of the node. The directory takes that mode only once it has been
// handed over: until then nobody but root can reach the file, and by then the
// hand-over has removed it, or given it away without the set-user-ID bit.
//
// The container may also have left a symlink to the directory itself in it,
// and the tar list the directory under the name of that link as well, with a
// mode that opens it. That entry is one for the directory too: the directory
// stays closed all the same, and takes the mode the tar lists it with last
// once it has been handed over.
func TestInstallatorAsRoot_LockedServerDirectoryStaysClosedUntilItIsHandedOver(t *testing.T) {
	t.Parallel()

	archives := map[string]struct {
		path string
		// link is the name of a symlink to the server directory the container
		// left in it.
		link string
		mode os.FileMode
	}{
		"listing_the_directory": {
			path: givenTarGz(t, "game.tar.gz",
				archiveEntry{name: "./"},
				archiveEntry{name: "hlds_run", body: "#!/bin/sh", mode: 0o755},
			),
			mode: 0o755,
		},
		"listing_it_through_a_symlink_to_it": {
			path: givenTarGz(t, "game.tar.gz",
				archiveEntry{name: "./"},
				archiveEntry{name: "cstrike/", mode: 0o751},
				archiveEntry{name: "cstrike/server.cfg", body: "hostname"},
				archiveEntry{name: "hlds_run", body: "#!/bin/sh", mode: 0o755},
			),
			link: "cstrike",
			mode: 0o751,
		},
	}

	for archiveName, archive := range archives {
		for _, protected := range []bool{false, true} {
			for deliveryName, delivery := range deliveries {
				for kind := range installatorKinds {
					name := fmt.Sprintf("%s/protected=%t/%s/%s", archiveName, protected, deliveryName, kind)

					t.Run(name, func(t *testing.T) {
						t.Parallel()

						stand := givenInstallStand(t)
						uid, gid := requireRootAndTenant(t, stand)
						stand.resolveLinks(t)

						su := filepath.Join(stand.serverDir, "bin", "su")
						require.NoError(t, os.Mkdir(filepath.Dir(su), 0o755))
						require.NoError(t, os.WriteFile(su, []byte("ELF"), 0o755))
						require.NoError(t, os.Chmod(su, 0o755|os.ModeSetuid))

						if archive.link != "" {
							require.NoError(t, os.Symlink(".", filepath.Join(stand.serverDir, archive.link)))
						}

						require.NoError(t, os.Chown(stand.serverDir, 0, 0))
						require.NoError(t, os.Chmod(stand.serverDir, 0o700))

						var handOverBegins fileOwnership

						stand.hardLinksProtected = func() bool {
							handOverBegins = ownershipOf(t, stand.serverDir)

							return protected
						}

						require.NoError(t, stand.install(kind, delivery(t, archive.path)), stand.output.String())

						assert.Equal(t, fileOwnership{mode: os.ModeDir | 0o700}, handOverBegins,
							"the server directory is still root's and closed when the hand-over begins")
						assert.Equal(t, fileOwnership{uid: uid, gid: gid, mode: os.ModeDir | archive.mode},
							ownershipOf(t, stand.serverDir),
							"the server directory takes the mode of its archive entry once it has been handed over")
						assertSetUserIDFileHandled(t, stand, su, protected, uid, gid)
					})
				}
			}
		}
	}
}

// The mode a tar has for the server directory is the one of the archive that
// is installed. An archive that lists the directory with a mode open to every
// user and then fails, here for holding no files, has the next installation
// rule tried, and the directory keeps its mode once that rule has installed
// the game.
func TestInstallator_ModeOfAnArchiveThatFailedIsNotGiven(t *testing.T) {
	t.Parallel()

	empty := givenTarGz(t, "game.tar.gz", archiveEntry{name: "./", mode: 0o777})

	repository := repositoryTempDir(t)
	require.NoError(t, os.WriteFile(filepath.Join(repository, "hlds_run"), []byte("#!/bin/sh"), 0o755))

	for deliveryName, delivery := range deliveries {
		for kind := range installatorKinds {
			t.Run(deliveryName+"/"+kind, func(t *testing.T) {
				t.Parallel()

				stand := givenInstallStand(t)
				require.NoError(t, os.Chmod(stand.serverDir, 0o750))

				require.NoError(t,
					stand.install(kind, delivery(t, empty), localDirectoryRule(repository)), stand.output.String(),
				)

				assert.Contains(t, stand.output.String(), errEmptyArchive.Error())
				assertInstalledFile(t, filepath.Join(stand.serverDir, "hlds_run"), "#!/bin/sh", 0o755)

				info, err := os.Stat(stand.serverDir)
				require.NoError(t, err)
				assert.Equal(t, os.FileMode(0o750), info.Mode().Perm(),
					"the server directory does not take the mode of an archive that was not installed")
			})
		}
	}
}

// A daemon that is not root owns the server directory and writes into it as
// that owner on every update. A tar may list the directory with a mode that
// keeps its owner out, 0555 or less: the directory takes it with the access of
// its owner added. Every later update goes through then, whatever its source
// and wherever a tar has the entry for the directory, from a local repository
// or from a remote one, and the directory keeps that access. A tar that lists
// it with a mode its owner can work with gives it that mode.
func TestInstallator_ServerDirectoryKeepsTheAccessOfItsOwner(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes into a directory closed to its owner: this is about a daemon that is not root")
	}

	t.Parallel()

	repository := repositoryTempDir(t)
	require.NoError(t, os.WriteFile(filepath.Join(repository, "hlds_run"), []byte("#!/bin/sh\necho 5"), 0o755))

	for _, mode := range []os.FileMode{0o555, 0o500, 0o444, 0o311, 0o200, 0o050} {
		for deliveryName, delivery := range deliveries {
			t.Run(fmt.Sprintf("%04o/%s", mode, deliveryName), func(t *testing.T) {
				t.Parallel()

				steps := []struct {
					what string
					kind string
					rule *installationRule
					body string
					mode os.FileMode
				}{
					{
						what: "a tar that lists the directory first",
						kind: "installer",
						rule: delivery(t, givenTarGz(t, "game.tar.gz",
							archiveEntry{name: "./", mode: int64(mode)},
							archiveEntry{name: "hlds_run", body: "#!/bin/sh\necho 1", mode: 0o755},
						)),
						body: "#!/bin/sh\necho 1",
						mode: mode | 0o700,
					},
					{
						what: "a tar that lists the directory after its files",
						kind: "updater",
						rule: delivery(t, givenTarGz(t, "game.tar.gz",
							archiveEntry{name: "hlds_run", body: "#!/bin/sh\necho 2", mode: 0o755},
							archiveEntry{name: "./", mode: int64(mode)},
						)),
						body: "#!/bin/sh\necho 2",
						mode: mode | 0o700,
					},
					{
						what: "a tar without an entry for the directory",
						kind: "updater",
						rule: delivery(t, givenTarGz(t, "game.tar.gz",
							archiveEntry{name: "hlds_run", body: "#!/bin/sh\necho 3", mode: 0o755},
						)),
						body: "#!/bin/sh\necho 3",
						mode: mode | 0o700,
					},
					{
						what: "a zip",
						kind: "updater",
						rule: delivery(t, givenZip(t, "game.zip", "hlds_run", "#!/bin/sh\necho 4")),
						body: "#!/bin/sh\necho 4",
						mode: mode | 0o700,
					},
					{
						what: "a directory of a local repository",
						kind: "updater",
						rule: localDirectoryRule(repository),
						body: "#!/bin/sh\necho 5",
						mode: mode | 0o700,
					},
					{
						what: "a tar that opens the directory again",
						kind: "installer",
						rule: delivery(t, givenTarGz(t, "game.tar.gz",
							archiveEntry{name: "./", mode: 0o750},
							archiveEntry{name: "hlds_run", body: "#!/bin/sh\necho 6", mode: 0o755},
						)),
						body: "#!/bin/sh\necho 6",
						mode: 0o750,
					},
				}

				stand := givenInstallStand(t)
				t.Cleanup(func() { _ = os.Chmod(stand.serverDir, 0o755) })

				for _, step := range steps {
					stand.output.Reset()

					require.NoError(t, stand.install(step.kind, step.rule), "%s: %s", step.what, stand.output.String())

					info, err := os.Stat(stand.serverDir)
					require.NoError(t, err)
					require.Equal(t, step.mode, info.Mode().Perm(), "%s: the mode of the server directory", step.what)

					assertInstalledFile(t, filepath.Join(stand.serverDir, "hlds_run"), step.body, 0o755)
				}
			})
		}
	}
}

// A server directory an earlier daemon or the game server itself has closed to
// its owner, with the access to list and enter it left, is opened to its owner
// alone by the next installation or update of a daemon that is not root,
// whatever its source. It keeps that access.
func TestInstallator_ServerDirectoryClosedToItsOwnerIsOpened(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes into a directory closed to its owner: this is about a daemon that is not root")
	}

	t.Parallel()

	const body = "#!/bin/sh\necho 2"

	repository := repositoryTempDir(t)
	require.NoError(t, os.WriteFile(filepath.Join(repository, "hlds_run"), []byte(body), 0o755))

	sources := map[string]func(t *testing.T) *installationRule{
		"tar_without_an_entry_for_the_directory": func(t *testing.T) *installationRule {
			t.Helper()

			return localArchiveRule(givenTarGz(t, "game.tar.gz",
				archiveEntry{name: "hlds_run", body: body, mode: 0o755},
			))
		},
		"tar_that_lists_the_directory_after_its_files": func(t *testing.T) *installationRule {
			t.Helper()

			return localArchiveRule(givenTarGz(t, "game.tar.gz",
				archiveEntry{name: "hlds_run", body: body, mode: 0o755},
				archiveEntry{name: "./", mode: 0o755},
			))
		},
		"zip": func(t *testing.T) *installationRule {
			t.Helper()

			return localArchiveRule(givenZip(t, "game.zip", "hlds_run", body))
		},
		"directory_of_a_local_repository": func(*testing.T) *installationRule {
			return localDirectoryRule(repository)
		},
	}

	for _, closed := range []os.FileMode{0o555, 0o500, 0o550} {
		for sourceName, source := range sources {
			for kind := range installatorKinds {
				t.Run(fmt.Sprintf("%04o/%s/%s", closed, sourceName, kind), func(t *testing.T) {
					t.Parallel()

					stand := givenInstallStand(t)
					require.NoError(t, os.WriteFile(filepath.Join(stand.serverDir, "hlds_run"), []byte("#!/bin/sh"), 0o755))
					require.NoError(t, os.Chmod(stand.serverDir, closed))
					t.Cleanup(func() { _ = os.Chmod(stand.serverDir, 0o755) })

					require.NoError(t, stand.install(kind, source(t)), stand.output.String())

					assertInstalledFile(t, filepath.Join(stand.serverDir, "hlds_run"), body, 0o755)

					want := closed | 0o700
					if sourceName == "tar_that_lists_the_directory_after_its_files" {
						want = 0o755
					}

					info, err := os.Stat(stand.serverDir)
					require.NoError(t, err)
					assert.Equal(t, want, info.Mode().Perm(), "the mode of the server directory")
				})
			}
		}
	}
}

// A daemon that runs as root gives the server directory the mode its tar has
// for it as it is, 0555 too: root writes into it whatever its mode, and the
// game server user owns it once it is handed over.
func TestInstallatorAsRoot_ServerDirectoryTakesTheModeOfItsArchive(t *testing.T) {
	t.Parallel()

	archive := givenTarGz(t, "game.tar.gz",
		archiveEntry{name: "./", mode: 0o555},
		archiveEntry{name: "hlds_run", body: "#!/bin/sh", mode: 0o755},
	)

	for deliveryName, delivery := range deliveries {
		for kind := range installatorKinds {
			t.Run(deliveryName+"/"+kind, func(t *testing.T) {
				t.Parallel()

				stand := givenInstallStand(t)
				uid, gid := requireRootAndTenant(t, stand)
				t.Cleanup(func() { _ = os.Chmod(stand.serverDir, 0o755) })

				for range 2 {
					require.NoError(t, stand.install(kind, delivery(t, archive)), stand.output.String())

					assert.Equal(t, fileOwnership{uid: uid, gid: gid, mode: os.ModeDir | 0o555},
						ownershipOf(t, stand.serverDir))
				}
			})
		}
	}
}

// givenZip writes a zip that holds one file, name, with body and the mode
// 0755, and returns its path.
func givenZip(t *testing.T, zipName, name, body string) string {
	t.Helper()

	path := filepath.Join(repositoryTempDir(t), zipName)

	file, err := os.Create(path)
	require.NoError(t, err)

	zipWriter := zip.NewWriter(file)

	header := &zip.FileHeader{Name: name, Method: zip.Deflate}
	header.SetMode(0o755)

	entry, err := zipWriter.CreateHeader(header)
	require.NoError(t, err)

	_, err = entry.Write([]byte(body))
	require.NoError(t, err)

	require.NoError(t, zipWriter.Close())
	require.NoError(t, file.Close())

	return path
}
