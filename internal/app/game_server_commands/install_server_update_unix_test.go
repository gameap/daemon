//go:build linux || darwin

package gameservercommands

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gameap/daemon/internal/app/config"
	"github.com/gameap/daemon/internal/app/domain"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The tests of this file are about an installation over a server directory
// that holds a game already: an update, or an installation that tries one
// source after another.

// givenSteamCMD gives the stand a steamcmd directory, so that a steam rule
// runs steamcmd, which the test executor stands in for.
func (s *installStand) givenSteamCMD(t *testing.T) {
	t.Helper()

	s.cfg.SteamCMDPath = filepath.Join(s.cfg.WorkPath, "steamcmd")
	require.NoError(t, os.Mkdir(s.cfg.SteamCMDPath, 0o755))
}

// servedFile is a remote repository with one file in it. Its link carries
// query as it is.
func servedFile(t *testing.T, name, content, query string) *installationRule {
	t.Helper()

	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644))

	return remoteRule(givenRemoteRepository(t, dir) + "/" + name + query)
}

// A downloaded file that is kept as it is takes the place of the file the
// server had, and keeps the mode that one had been given: a binary somebody
// made executable stays executable. A file downloaded anew gets 0644.
func TestInstallator_DownloadedFileKeepsTheModeOfTheFileItReplaces(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		plant    func(t *testing.T, s *installStand)
		wantPerm os.FileMode
	}{
		{
			name:     "nothing_stood_there",
			plant:    func(*testing.T, *installStand) {},
			wantPerm: 0o644,
		},
		{
			name: "executable",
			plant: func(t *testing.T, s *installStand) {
				t.Helper()

				require.NoError(t, os.WriteFile(filepath.Join(s.serverDir, "server.bin"), []byte("old"), 0o644))
				require.NoError(t, os.Chmod(filepath.Join(s.serverDir, "server.bin"), 0o750))
			},
			wantPerm: 0o750,
		},
		{
			name: "setuid_bit_is_not_kept",
			plant: func(t *testing.T, s *installStand) {
				t.Helper()

				require.NoError(t, os.WriteFile(filepath.Join(s.serverDir, "server.bin"), []byte("old"), 0o644))
				require.NoError(t, os.Chmod(filepath.Join(s.serverDir, "server.bin"), 0o755|os.ModeSetuid))
			},
			wantPerm: 0o755,
		},
		{
			name: "link_to_an_executable_outside",
			plant: func(t *testing.T, s *installStand) {
				t.Helper()

				target := filepath.Join(t.TempDir(), "tool")
				require.NoError(t, os.WriteFile(target, []byte("tool"), 0o755))
				require.NoError(t, os.Symlink(target, filepath.Join(s.serverDir, "server.bin")))
			},
			wantPerm: 0o644,
		},
	}

	for _, tt := range tests {
		for kind := range installatorKinds {
			t.Run(tt.name+"/"+kind, func(t *testing.T) {
				t.Parallel()

				stand := givenInstallStand(t)
				tt.plant(t, stand)

				err := stand.install(kind, servedFile(t, "server.bin", "new", ""))

				require.NoError(t, err, stand.output.String())
				assertInstalledFile(t, filepath.Join(stand.serverDir, "server.bin"), "new", tt.wantPerm)
				assert.Equal(t, []string{"server.bin"}, entryNames(t, stand.serverDir))
			})
		}
	}
}

// A downloaded file is written into the server directory under a staged name
// and takes its own once it is verified. A file that is turned away, or a
// download that breaks off, leaves the file the server had as it was, and
// nothing else: the next source may still install one.
func TestInstallator_DownloadedFileTurnedAwayLeavesTheOneTheServerHad(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		rule      func(t *testing.T) *installationRule
		wantError string
	}{
		{
			name: "checksum_mismatch",
			rule: func(t *testing.T) *installationRule {
				t.Helper()

				return servedFile(t, "server.jar", "a jar from somewhere else", "?checksum=sha256:"+sha256Of([]byte("new")))
			},
			wantError: "checksum mismatch",
		},
		{
			name: "download_that_breaks_off",
			rule: func(t *testing.T) *installationRule {
				t.Helper()

				repository := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Content-Length", "1048576")
					_, _ = io.WriteString(w, "only the beginning")
				}))
				t.Cleanup(repository.Close)

				return remoteRule(repository.URL + "/server.jar")
			},
			wantError: "failed to download files",
		},
	}

	for _, tt := range tests {
		for kind := range installatorKinds {
			t.Run(tt.name+"/"+kind, func(t *testing.T) {
				t.Parallel()

				stand := givenInstallStand(t)
				old := filepath.Join(stand.serverDir, "server.jar")
				require.NoError(t, os.WriteFile(old, []byte("the jar of the previous version"), 0o644))
				require.NoError(t, os.Chmod(old, 0o750))

				err := stand.install(kind, tt.rule(t))

				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantError)
				assertInstalledFile(t, old, "the jar of the previous version", 0o750)
				assert.Equal(t, []string{"server.jar"}, entryNames(t, stand.serverDir), "nothing of the download is left")

				followed := givenInstallStand(t)
				require.NoError(t, os.WriteFile(filepath.Join(followed.serverDir, "server.jar"), []byte("old"), 0o644))

				err = followed.install(kind, tt.rule(t), servedFile(t, "server.jar", "new", ""))

				require.NoError(t, err, followed.output.String())
				assertInstalledFile(t, filepath.Join(followed.serverDir, "server.jar"), "new", 0o644)
			})
		}
	}
}

// While it is downloaded, the file is in the server directory, under a name of
// its own that nobody but the daemon may open. Nothing of it goes through the
// temporary directory of the node.
//
// Not parallel: the test points the temporary directory of the process
// elsewhere.
func TestInstallator_DownloadedFileIsStagedInTheServerDirectory(t *testing.T) {
	tempDir := t.TempDir()
	t.Setenv("TMPDIR", tempDir)

	stand := givenInstallStand(t)

	var (
		mu     sync.Mutex
		staged []os.FileInfo
	)

	repository := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "6")
		_, _ = io.WriteString(w, "new")
		w.(http.Flusher).Flush()

		// The first half is written before the second is served.
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
			entries, _ := os.ReadDir(stand.serverDir)
			if len(entries) == 1 {
				if info, err := entries[0].Info(); err == nil && info.Size() == 3 {
					mu.Lock()
					staged = append(staged, info)
					mu.Unlock()

					break
				}
			}

			time.Sleep(10 * time.Millisecond)
		}

		_, _ = io.WriteString(w, "jar")
	}))
	defer repository.Close()

	err := stand.install("installer", remoteRule(repository.URL+"/server.jar"))

	require.NoError(t, err, stand.output.String())
	assertInstalledFile(t, filepath.Join(stand.serverDir, "server.jar"), "newjar", 0o644)

	mu.Lock()
	defer mu.Unlock()

	require.Len(t, staged, 1, "the download is written into the server directory")
	assert.True(t, strings.HasPrefix(staged[0].Name(), stagedFilePrefix), staged[0].Name())
	assert.True(t, strings.HasSuffix(staged[0].Name(), stagedFileSuffix), staged[0].Name())
	assert.Equal(t, os.FileMode(0o600), staged[0].Mode().Perm(), "nobody but the daemon opens it before it is verified")

	entries, err := os.ReadDir(tempDir)
	require.NoError(t, err)
	assert.Empty(t, entries)
}

// The staged files of an installation that was cut short are taken away by
// the next one. A directory under such a name is nothing an installation left.
func TestInstallator_StagedFilesLeftBehindAreTakenAway(t *testing.T) {
	t.Parallel()

	for deliveryName, delivery := range deliveries {
		t.Run(deliveryName, func(t *testing.T) {
			t.Parallel()

			stand := givenInstallStand(t)

			for _, name := range []string{".gameap-install-ABCDEF.part", ".gameap-install-.part"} {
				require.NoError(t, os.WriteFile(filepath.Join(stand.serverDir, name), []byte("half"), 0o600))
			}

			require.NoError(t, os.Symlink(stand.secret, filepath.Join(stand.serverDir, ".gameap-install-link.part")))
			require.NoError(t, os.Mkdir(filepath.Join(stand.serverDir, ".gameap-install-dir.part"), 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(stand.serverDir, "gameap-install-kept.part"), nil, 0o644))
			require.NoError(t, os.WriteFile(filepath.Join(stand.serverDir, ".gameap-install-kept"), nil, 0o644))

			source := filepath.Join(repositoryTempDir(t), "server.jar")
			require.NoError(t, os.WriteFile(source, []byte("jar"), 0o644))

			err := stand.install("updater", delivery(t, source))

			require.NoError(t, err, stand.output.String())
			stand.assertOutsideUntouched(t)
			assert.Equal(
				t,
				[]string{".gameap-install-dir.part", ".gameap-install-kept", "gameap-install-kept.part", "server.jar"},
				entryNames(t, stand.serverDir),
			)
		})
	}
}

// The tenant can put as many entries into the server directory as its disk
// holds, and name them as staged files are named. The directory is read a
// batch of names at a time: staged files left behind are taken away wherever
// the listing has them, and no more than maxStagedRemovals at once, the others
// are left for the files stored later.
//
// The staged names sort, are made, and lie in the middle of the others: no
// listing order has them all in its first batch.
func TestStoreFile_StagedFilesLeftBehindAmongManyEntries(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		around, staged, wantLeft int
	}{
		"in_the_middle_of_three_batches":   {around: 1500, staged: 40},
		"more_than_are_taken_away_at_once": {staged: maxStagedRemovals + 44, wantLeft: 44},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()

			made := func(format string, count int) {
				for i := range count {
					require.NoError(t, os.WriteFile(filepath.Join(dir, fmt.Sprintf(format, i)), nil, 0o600))
				}
			}

			made(".a-%05d", tt.around)
			made(stagedFilePrefix+"%05d"+stagedFileSuffix, tt.staged)
			made("z-%05d", tt.around)

			root, err := os.OpenRoot(dir)
			require.NoError(t, err)
			t.Cleanup(func() { _ = root.Close() })

			require.NoError(t, storeFile(root, "server.cfg", strings.NewReader("hostname\n"), 0o640, nil))

			left, others := 0, 0

			for _, entry := range entryNames(t, dir) {
				if strings.HasPrefix(entry, stagedFilePrefix) {
					left++
				} else {
					others++
				}
			}

			assert.Equal(t, tt.wantLeft, left)
			assert.Equal(t, 2*tt.around+1, others, "the other entries stay, and the file is stored")
			assertInstalledFile(t, filepath.Join(dir, "server.cfg"), "hostname\n", 0o640)
		})
	}
}

// Directories under the names of staged files stay, and are not counted among
// the staged files taken away at once: more of them than maxStagedRemovals
// keep no staged file left behind from being taken away.
//
// The directories sort before the files, and are made between them: listed in
// the order of their names, in the order they were made, in its reverse or in
// that of their hashes, not every file is among the first maxStagedRemovals
// names.
func TestStoreFile_DirectoriesUnderStagedNamesKeepNoStagedFile(t *testing.T) {
	t.Parallel()

	const files, dirs = 40, maxStagedRemovals + 300

	dir := t.TempDir()

	madeFiles := func(from int) {
		for i := from; i < from+files/2; i++ {
			name := fmt.Sprintf("%sf%05d%s", stagedFilePrefix, i, stagedFileSuffix)
			require.NoError(t, os.WriteFile(filepath.Join(dir, name), nil, 0o600))
		}
	}

	madeFiles(0)

	for i := range dirs {
		name := fmt.Sprintf("%sd%05d%s", stagedFilePrefix, i, stagedFileSuffix)
		require.NoError(t, os.Mkdir(filepath.Join(dir, name), 0o755))
	}

	madeFiles(files / 2)

	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = root.Close() })

	require.NoError(t, storeFile(root, "server.cfg", strings.NewReader("hostname\n"), 0o640, nil))

	leftFiles, leftDirs := 0, 0

	for _, name := range entryNames(t, dir) {
		switch {
		case strings.HasPrefix(name, stagedFilePrefix+"f"):
			leftFiles++
		case strings.HasPrefix(name, stagedFilePrefix+"d"):
			leftDirs++
		}
	}

	assert.Zero(t, leftFiles, "every staged file left behind is taken away")
	assert.Equal(t, dirs, leftDirs, "the directories stay")
	assertInstalledFile(t, filepath.Join(dir, "server.cfg"), "hostname\n", 0o640)
}

// The sources of a game are tried one after another, steamcmd the last of
// them. One that fails over its file gives way to the next. One that fails
// over the server directory does not: the next source meets the same tree,
// and steamcmd would be run over a tree an update has just failed on.
func TestInstallator_FailureOverTheServerDirectoryEndsTheInstallation(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		plant     func(t *testing.T, s *installStand)
		rule      func(t *testing.T) *installationRule
		wantError string
		wantSteam bool
	}{
		{
			name: "archive_file_meets_a_directory",
			plant: func(t *testing.T, s *installStand) {
				t.Helper()

				require.NoError(t, os.MkdirAll(filepath.Join(s.serverDir, "hlds_run", "kept"), 0o755))
			},
			rule: func(t *testing.T) *installationRule {
				t.Helper()

				return localArchiveRule(givenTarGz(t, "game.tar.gz", archiveEntry{name: "hlds_run", body: "#!/bin/sh"}))
			},
			wantError: `failed to unpack "game.tar.gz"`,
		},
		{
			name: "downloaded_file_meets_a_directory",
			plant: func(t *testing.T, s *installStand) {
				t.Helper()

				require.NoError(t, os.MkdirAll(filepath.Join(s.serverDir, "server.jar", "kept"), 0o755))
			},
			rule: func(t *testing.T) *installationRule {
				t.Helper()

				return servedFile(t, "server.jar", "jar", "")
			},
			wantError: `failed to store "server.jar"`,
		},
		{
			name: "local_file_meets_a_directory",
			plant: func(t *testing.T, s *installStand) {
				t.Helper()

				require.NoError(t, os.MkdirAll(filepath.Join(s.serverDir, "server.jar", "kept"), 0o755))
			},
			rule: func(t *testing.T) *installationRule {
				t.Helper()

				source := filepath.Join(repositoryTempDir(t), "server.jar")
				require.NoError(t, os.WriteFile(source, []byte("jar"), 0o644))

				return localArchiveRule(source)
			},
			wantError: `failed to store "server.jar"`,
		},
		{
			name: "local_directory_file_meets_a_directory",
			plant: func(t *testing.T, s *installStand) {
				t.Helper()

				require.NoError(t, os.MkdirAll(filepath.Join(s.serverDir, "server.jar", "kept"), 0o755))
			},
			rule: func(t *testing.T) *installationRule {
				t.Helper()

				repository := filepath.Join(repositoryTempDir(t), "game")
				require.NoError(t, os.Mkdir(repository, 0o755))
				require.NoError(t, os.WriteFile(filepath.Join(repository, "server.jar"), []byte("jar"), 0o644))

				return localDirectoryRule(repository)
			},
			wantError: "failed to copy files",
		},
		{
			name: "local_directory_with_an_unreadable_file",
			rule: func(t *testing.T) *installationRule {
				t.Helper()

				repository := filepath.Join(repositoryTempDir(t), "game")
				unreadable := filepath.Join(repository, "unreadable.cfg")
				require.NoError(t, os.Mkdir(repository, 0o755))
				require.NoError(t, os.WriteFile(filepath.Join(repository, "a.cfg"), []byte("a"), 0o644))
				require.NoError(t, os.WriteFile(unreadable, []byte("secret"), 0o644))
				require.NoError(t, os.Chmod(unreadable, 0))

				if file, err := os.Open(unreadable); err == nil {
					_ = file.Close()

					t.Skip("the daemon reads a file nobody may read: it runs as root")
				}

				return localDirectoryRule(repository)
			},
			wantSteam: true,
		},
		{
			name: "archive_that_is_none",
			rule: func(t *testing.T) *installationRule {
				t.Helper()

				return servedFile(t, "game.zip", "<html>the page a mirror serves instead</html>", "")
			},
			wantSteam: true,
		},
		{
			name: "archive_with_an_entry_out_of_the_server_directory",
			rule: func(t *testing.T) *installationRule {
				t.Helper()

				return localArchiveRule(givenTarGz(t, "game.tar.gz", archiveEntry{name: "../passwd", body: "root::0:0"}))
			},
			wantSteam: true,
		},
		{
			name: "file_that_fails_its_checksum",
			rule: func(t *testing.T) *installationRule {
				t.Helper()

				return servedFile(t, "server.jar", "jar", "?checksum=sha256:"+sha256Of([]byte("another jar")))
			},
			wantSteam: true,
		},
		{
			name: "refused_download",
			rule: func(t *testing.T) *installationRule {
				t.Helper()

				repository := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					http.Error(w, "forbidden", http.StatusForbidden)
				}))
				t.Cleanup(repository.Close)

				return remoteRule(repository.URL + "/game.tar.gz")
			},
			wantSteam: true,
		},
	}

	for _, tt := range tests {
		for kind := range installatorKinds {
			t.Run(tt.name+"/"+kind, func(t *testing.T) {
				t.Parallel()

				stand := givenInstallStand(t)
				stand.givenSteamCMD(t)

				if tt.plant != nil {
					tt.plant(t, stand)
				}

				err := stand.install(kind, tt.rule(t), steamRule())

				stand.assertOutsideUntouched(t)

				if tt.wantSteam {
					require.NoError(t, err, stand.output.String())
					assert.Contains(t, stand.executor.command, "+app_update 90")
					assert.NotContains(t, stand.output.String(), "The other installation sources are not tried")

					return
				}

				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantError)
				assert.Empty(t, stand.executor.command, "steamcmd is not run over the tree")
				assert.Contains(t, stand.output.String(), "The other installation sources are not tried")
			})
		}
	}
}

// steamcmd is given a server directory nobody but the game server user looks
// into when the installation creates one, also when a source tried before it
// has created the directory and failed then. A directory that was there keeps
// its mode.
func TestInstallator_SteamGetsTheServerDirectoryItWouldHaveCreated(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		// exists is whether the server directory is there before.
		exists   bool
		wantPerm os.FileMode
	}{
		{name: "directory_created_by_the_installation", wantPerm: 0o750},
		{name: "directory_that_was_there", exists: true, wantPerm: 0o755},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			stand := givenInstallStand(t)
			stand.givenSteamCMD(t)

			if tt.exists {
				require.NoError(t, os.Chmod(stand.serverDir, 0o755))
			} else {
				require.NoError(t, os.Remove(stand.serverDir))
			}

			broken := servedFile(t, "game.zip", "<html>the page a mirror serves instead</html>", "")

			err := stand.install("installer", broken, steamRule())

			require.NoError(t, err, stand.output.String())
			assert.Contains(t, stand.output.String(), `failed to unpack "game.zip"`)
			assert.Contains(t, stand.executor.command, "+app_update 90")

			info, err := os.Lstat(stand.serverDir)
			require.NoError(t, err)
			assert.Equal(t, os.ModeDir|tt.wantPerm, info.Mode())
		})
	}
}

// An archive with absolute names is unpacked below the server directory, the
// way GNU tar does it, and says so once.
func TestInstallator_ArchiveWithAbsoluteNames(t *testing.T) {
	t.Parallel()

	archive := givenTarGz(t, "game.tar.gz",
		archiveEntry{name: "/hlds/"},
		archiveEntry{name: "/hlds/hlds_run", body: "#!/bin/sh", mode: 0o755},
		archiveEntry{name: "/etc/passwd", body: "root::0:0"},
		archiveEntry{name: "valve/server.cfg", body: "hostname"},
	)

	for deliveryName, delivery := range deliveries {
		t.Run(deliveryName, func(t *testing.T) {
			t.Parallel()

			stand := givenInstallStand(t)

			err := stand.install("installer", delivery(t, archive))

			require.NoError(t, err, stand.output.String())
			stand.assertOutsideUntouched(t)
			assertInstalledFile(t, filepath.Join(stand.serverDir, "hlds", "hlds_run"), "#!/bin/sh", 0o755)
			assertInstalledFile(t, filepath.Join(stand.serverDir, "etc", "passwd"), "root::0:0", 0o644)
			assertInstalledFile(t, filepath.Join(stand.serverDir, "valve", "server.cfg"), "hostname", 0o644)
			assert.Equal(t, 1, strings.Count(stand.output.String(), "Removing leading '/' from member names\n"))
		})
	}
}

// The files and directories of a tar keep the times it records, as they did
// when go-getter unpacked them.
func TestInstallator_KeepsTheTimesOfATar(t *testing.T) {
	t.Parallel()

	modified := time.Date(2003, time.September, 12, 10, 0, 0, 0, time.UTC)

	archive := givenTarGz(t, "game.tar.gz",
		archiveEntry{name: "cstrike/", modified: modified},
		archiveEntry{name: "cstrike/liblist.gam", body: "game \"Counter-Strike\"", modified: modified.Add(time.Hour)},
	)

	stand := givenInstallStand(t)

	err := stand.install("installer", localArchiveRule(archive))

	require.NoError(t, err, stand.output.String())

	for name, want := range map[string]time.Time{
		"cstrike":             modified,
		"cstrike/liblist.gam": modified.Add(time.Hour),
	} {
		info, err := os.Lstat(filepath.Join(stand.serverDir, filepath.FromSlash(name)))
		require.NoError(t, err)
		assert.True(t, want.Equal(info.ModTime()), "%s: %s is expected, it is %s", name, want, info.ModTime())
	}
}

// A work directory that is not there is created by the first installation.
func TestInstallator_CreatesAMissingWorkDirectory(t *testing.T) {
	t.Parallel()

	base := t.TempDir()

	stand := givenInstallStand(t)
	stand.cfg = &config.Config{WorkPath: filepath.Join(base, "srv", "gameap")}
	stand.server = givenServerInDir(t, "servers/759b875e")

	err := stand.install("installer", localArchiveRule(localRepositoryFixture(t, "game.tar.gz")))

	require.NoError(t, err, stand.output.String())

	for _, dir := range []string{filepath.Join(base, "srv"), stand.cfg.WorkPath, filepath.Join(stand.cfg.WorkPath, "servers")} {
		info, err := os.Lstat(dir)
		require.NoError(t, err)
		assert.Equal(t, os.ModeDir|0o755, info.Mode(), dir)
	}

	assertInstalledFile(
		t, filepath.Join(stand.cfg.WorkPath, "servers", "759b875e", "game_file_from_tar_gz"), "game_file_from_tar_gz\n", 0o644,
	)
}

// A game server user the node does not have fails the installation before
// anything is installed: there is nobody to give the files to.
func TestInstallatorAsRoot_UnknownGameServerUser(t *testing.T) {
	t.Parallel()

	if os.Geteuid() != 0 {
		t.Skip("the owner of the files is looked up by a daemon that runs as root only")
	}

	stand := givenInstallStand(t)
	stand.server = domain.NewServer(
		1, true, domain.ServerInstalled, false, "name",
		"759b875e-d910-11eb-aff7-d796d7fcf7ef", "759b875e",
		domain.Game{StartCode: "test"}, domain.GameMod{Name: "test"},
		"1.3.3.7", 1337, 1338, 1339, "paS$w0rD",
		"test-server", "gameap-no-such-user",
		"./run.sh", "", "", "", false, time.Now(),
		map[string]string{}, map[string]string{}, time.Now(), 0, 0,
	)

	err := stand.install("installer", localArchiveRule(localRepositoryFixture(t, "game.tar.gz")))

	require.Error(t, err)
	assert.Contains(t, err.Error(), `failed to look up the game server user "gameap-no-such-user"`)
	assert.Contains(t, stand.output.String(), `failed to look up the game server user "gameap-no-such-user"`)
	assert.Empty(t, entryNames(t, stand.serverDir))
}
