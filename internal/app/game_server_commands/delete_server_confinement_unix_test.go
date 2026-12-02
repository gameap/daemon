//go:build linux || darwin

package gameservercommands

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gameap/daemon/internal/app/config"
	"github.com/gameap/daemon/internal/app/contracts"
	"github.com/gameap/daemon/internal/app/domain"
	"github.com/gameap/daemon/internal/app/fsutil"
	"github.com/gameap/daemon/test/mocks"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The tests of this file are about the removal of a game server: it runs with
// the privileges of the daemon, and the path of the server directory is the
// tenant's to lead elsewhere where the work directory belongs to the user the
// game servers run as.

// processManagerSpy records the calls that reach the process manager. Any
// other call hits the nil embedded interface and fails the test loudly.
type processManagerSpy struct {
	contracts.ProcessManager

	mu    sync.Mutex
	calls []string
}

func (pm *processManagerSpy) record(call string) (domain.Result, error) {
	pm.mu.Lock()
	defer pm.mu.Unlock()

	pm.calls = append(pm.calls, call)

	return domain.SuccessResult, nil
}

func (pm *processManagerSpy) Install(_ context.Context, _ *domain.Server, _ io.Writer) (domain.Result, error) {
	return pm.record("install")
}

func (pm *processManagerSpy) Uninstall(_ context.Context, _ *domain.Server, _ io.Writer) (domain.Result, error) {
	return pm.record("uninstall")
}

// Status tells that the server is not running.
func (pm *processManagerSpy) Status(_ context.Context, _ *domain.Server, _ io.Writer) (domain.Result, error) {
	_, _ = pm.record("status")

	return domain.ErrorResult, nil
}

func (pm *processManagerSpy) Calls() []string {
	pm.mu.Lock()
	defer pm.mu.Unlock()

	return append([]string(nil), pm.calls...)
}

// deleteStand is a work directory with the game server servers/simple in it,
// whose files are kept wherever the layout puts them.
type deleteStand struct {
	base     string
	cfg      *config.Config
	server   *domain.Server
	files    string
	pm       *processManagerSpy
	executor *testExecutor
	// confineOpts name the game servers the node knows, as the daemon does.
	confineOpts []fsutil.ConfineOption
}

// layouts put the directory of the server, and the links leading to it, in
// place. Each returns the directory the files of the server are kept in.
var unfollowedLayouts = map[string]func(t *testing.T, base, work string) (files, link, target string){
	"servers_dir_linked_out_absolute": func(t *testing.T, base, work string) (string, string, string) {
		t.Helper()

		target := filepath.Join(base, "disk", "servers")
		require.NoError(t, os.MkdirAll(target, 0o755))
		require.NoError(t, os.Symlink(target, filepath.Join(work, "servers")))

		return filepath.Join(target, "simple"), filepath.Join(work, "servers"), target
	},
	"servers_dir_linked_out_relative": func(t *testing.T, base, work string) (string, string, string) {
		t.Helper()

		require.NoError(t, os.MkdirAll(filepath.Join(base, "disk", "servers"), 0o755))
		require.NoError(t, os.Symlink("../disk/servers", filepath.Join(work, "servers")))

		return filepath.Join(base, "disk", "servers", "simple"), filepath.Join(work, "servers"), "../disk/servers"
	},
	"server_dir_linked_out": func(t *testing.T, base, work string) (string, string, string) {
		t.Helper()

		target := filepath.Join(base, "disk", "simple")
		require.NoError(t, os.MkdirAll(filepath.Join(work, "servers"), 0o755))
		require.NoError(t, os.MkdirAll(filepath.Dir(target), 0o755))
		require.NoError(t, os.Symlink(target, filepath.Join(work, "servers", "simple")))

		return target, filepath.Join(work, "servers", "simple"), target
	},
}

func givenDeleteStand(t *testing.T, layout func(t *testing.T, base, work string) string) *deleteStand {
	t.Helper()

	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)

	work := filepath.Join(base, "work")
	require.NoError(t, os.Mkdir(work, 0o755))

	files := layout(t, base, work)
	require.NoError(t, os.MkdirAll(filepath.Join(files, "cstrike"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(files, "run.sh"), []byte("#!/bin/sh"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(files, "cstrike", "server.cfg"), []byte("hostname"), 0o644))

	return &deleteStand{
		base:     base,
		cfg:      &config.Config{WorkPath: work},
		server:   givenServerInDir(t, "servers/simple"),
		files:    files,
		pm:       &processManagerSpy{},
		executor: &testExecutor{},
	}
}

func (s *deleteStand) assertFilesKept(t *testing.T) {
	t.Helper()

	assertInstalledFile(t, filepath.Join(s.files, "run.sh"), "#!/bin/sh", 0o755)
	assertInstalledFile(t, filepath.Join(s.files, "cstrike", "server.cfg"), "hostname", 0o644)
}

func (s *deleteStand) command(kind domain.ServerCommand) contracts.GameServerCommand {
	factory := NewFactory(s.cfg, mocks.NewServerRepository(), s.executor, s.pm, s.confineOpts...)

	return factory.LoadServerCommand(kind, s.server)
}

// A directory that is not reached inside the work directory is not removed,
// whatever removes it, and nothing is done to the server before that is found:
// its service stays registered and its files are all there.
func TestDeleteServer_DirectoryOutOfTheWorkDirIsKept(t *testing.T) {
	t.Parallel()

	commands := map[string]struct {
		command      domain.ServerCommand
		deleteScript string
	}{
		"delete":                       {command: domain.Delete},
		"reinstall":                    {command: domain.Reinstall},
		"reinstall_with_delete_script": {command: domain.Reinstall, deleteScript: "rm -rf {dir}"},
	}

	for layoutName, layout := range unfollowedLayouts {
		for commandName, tt := range commands {
			t.Run(layoutName+"/"+commandName, func(t *testing.T) {
				t.Parallel()

				var link, target string

				stand := givenDeleteStand(t, func(t *testing.T, base, work string) string {
					t.Helper()

					var files string
					files, link, target = layout(t, base, work)

					return files
				})
				stand.cfg.Scripts.Delete = tt.deleteScript

				command := stand.command(tt.command)

				err := command.Execute(context.Background(), stand.server)

				require.Error(t, err)
				assert.Contains(t, err.Error(), `refused to remove server directory "servers/simple", nothing was removed`)
				assert.Contains(t, err.Error(), fmt.Sprintf("symlink %q -> %q is not followed", link, target))

				// macOS has no bind mounts.
				advice := "Give the directory its real path inside the work directory"
				if runtime.GOOS == "linux" {
					advice += ", or mount it there with a bind mount"
				}

				assert.Contains(t, err.Error(), advice)
				assert.Contains(t, string(command.ReadOutput()), advice, "the operator is told what to do")
				assert.NotEqual(t, SuccessResult, command.Result())

				stand.assertFilesKept(t)
				assert.Empty(t, stand.pm.Calls(), "the server is neither uninstalled nor installed")
				assert.Empty(t, stand.executor.command, "no script runs")
			})
		}
	}
}

// A link that stays inside the work directory is followed, as by the
// installation, and the directory it leads to is removed.
func TestDeleteServer_DirectoryLinkedInsideTheWorkDirIsRemoved(t *testing.T) {
	t.Parallel()

	stand := givenDeleteStand(t, func(t *testing.T, _, work string) string {
		t.Helper()

		require.NoError(t, os.MkdirAll(filepath.Join(work, "data", "servers"), 0o755))
		require.NoError(t, os.Symlink("data/servers", filepath.Join(work, "servers")))

		return filepath.Join(work, "data", "servers", "simple")
	})

	outside := filepath.Join(stand.base, "outside")
	require.NoError(t, os.Mkdir(outside, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(outside, "passwd"), []byte(outsideContent), 0o600))
	require.NoError(t, os.Symlink(outside, filepath.Join(stand.files, "linked-out")))

	command := stand.command(domain.Delete)

	err := command.Execute(context.Background(), stand.server)

	require.NoError(t, err)
	assert.Equal(t, SuccessResult, command.Result())
	assert.NoDirExists(t, stand.files)
	assert.Equal(t, []string{"uninstall"}, stand.pm.Calls())
	assertInstalledFile(t, filepath.Join(outside, "passwd"), outsideContent, 0o600)
}

func TestDeleteServer_MissingDirectoryIsNothingToRemove(t *testing.T) {
	t.Parallel()

	stand := givenDeleteStand(t, func(t *testing.T, base, _ string) string {
		t.Helper()

		return filepath.Join(base, "elsewhere")
	})

	command := stand.command(domain.Delete)

	err := command.Execute(context.Background(), stand.server)

	require.NoError(t, err)
	assert.Equal(t, SuccessResult, command.Result())
	assert.Contains(t, string(command.ReadOutput()), "is not there, nothing to remove")
	assert.Equal(t, []string{"uninstall"}, stand.pm.Calls())
	stand.assertFilesKept(t)
}

// The steamcmd directory is no directory of a game server, also when a server
// is given it as one.
func TestDeleteServer_DirectoryOfTheNodeIsKept(t *testing.T) {
	t.Parallel()

	stand := givenDeleteStand(t, func(t *testing.T, _, work string) string {
		t.Helper()

		return filepath.Join(work, "steamcmd")
	})
	stand.cfg.SteamCMDPath = filepath.Join(stand.cfg.WorkPath, "steamcmd")
	require.NoError(t, os.Symlink(".", filepath.Join(stand.cfg.WorkPath, "linked")))
	stand.server = givenServerInDir(t, "linked/steamcmd")

	command := stand.command(domain.Delete)

	err := command.Execute(context.Background(), stand.server)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "a directory of the node")
	assert.Empty(t, stand.pm.Calls())
	stand.assertFilesKept(t)
}

// givenInstallableServer is the server servers/simple, whose game is installed
// from a local archive.
func givenInstallableServer(t *testing.T) *domain.Server {
	t.Helper()

	archive, err := os.ReadFile(localRepositoryFixture(t, "game.tar.gz"))
	require.NoError(t, err)

	repository := filepath.Join(repositoryTempDir(t), "game.tar.gz")
	require.NoError(t, os.WriteFile(repository, archive, 0o644))

	return domain.NewServer(
		1, true, domain.ServerInstalled, false, "name",
		"759b875e-d910-11eb-aff7-d796d7fcf7ef", "759b875e",
		domain.Game{StartCode: "test", LocalRepository: repository}, domain.GameMod{Name: "test"},
		"1.3.3.7", 1337, 1338, 1339, "paS$w0rD",
		"servers/simple", "gameap-user",
		"./run.sh", "", "", "", false, time.Now(),
		map[string]string{}, map[string]string{}, time.Now(), 0, 0,
	)
}

// A reinstallation removes the files of the server first and installs the game
// into the directory it has emptied, as it did before the removal was confined:
// nothing of the old files is left among the new ones.
func TestReinstall_RemovesTheOldFilesThenInstalls(t *testing.T) {
	t.Parallel()

	stand := givenDeleteStand(t, func(t *testing.T, _, work string) string {
		t.Helper()

		return filepath.Join(work, "servers", "simple")
	})
	stand.server = givenInstallableServer(t)

	command := stand.command(domain.Reinstall)

	err := command.Execute(context.Background(), stand.server)

	require.NoError(t, err, string(command.ReadOutput()))
	assert.Equal(t, SuccessResult, command.Result())
	assert.Equal(t, []string{"uninstall", "status", "install"}, stand.pm.Calls())
	assert.Equal(t, []string{"game_file_from_tar_gz"}, entryNames(t, stand.files), "the old files are gone")
	assertInstalledFile(t, filepath.Join(stand.files, "game_file_from_tar_gz"), "game_file_from_tar_gz\n", 0o644)
}

// An operator may keep a game server elsewhere in the work directory and link
// it in. Removing the server takes the link away, as it did before the removal
// was confined, and keeps the files it leads to: a removal that followed the
// link would empty what a tenant has pointed it to.
func TestDeleteServer_LinkInPlaceOfTheDirectoryIsRemovedAsSuch(t *testing.T) {
	t.Parallel()

	commands := map[string]struct {
		command   domain.ServerCommand
		wantCalls []string
	}{
		"delete":    {command: domain.Delete, wantCalls: []string{"uninstall"}},
		"reinstall": {command: domain.Reinstall, wantCalls: []string{"uninstall", "status", "install"}},
	}

	for name, tt := range commands {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			stand := givenDeleteStand(t, func(t *testing.T, _, work string) string {
				t.Helper()

				require.NoError(t, os.MkdirAll(filepath.Join(work, "servers"), 0o755))
				require.NoError(t, os.Symlink("../real", filepath.Join(work, "servers", "simple")))

				return filepath.Join(work, "real")
			})
			stand.server = givenInstallableServer(t)
			link := filepath.Join(stand.cfg.WorkPath, "servers", "simple")

			command := stand.command(tt.command)

			err := command.Execute(context.Background(), stand.server)
			output := string(command.ReadOutput())

			require.NoError(t, err, output)
			assert.Equal(t, SuccessResult, command.Result())
			assert.Equal(t, tt.wantCalls, stand.pm.Calls())
			assert.Contains(
				t, output,
				"Directory "+link+" is a symlink to ../real: the symlink is removed, the files it leads to are kept",
			)
			stand.assertFilesKept(t)
			assert.ElementsMatch(t, []string{"run.sh", "cstrike"}, entryNames(t, stand.files))

			info, err := os.Lstat(link)
			if tt.command == domain.Delete {
				require.ErrorIs(t, err, os.ErrNotExist)

				return
			}

			require.NoError(t, err)
			require.True(t, info.IsDir(), "the game is installed into a directory of its own")
			assertInstalledFile(t, filepath.Join(link, "game_file_from_tar_gz"), "game_file_from_tar_gz\n", 0o644)
		})
	}
}

// A link in place of the directory may lead into a directory of the node, or
// into that of another game server. Removing the server takes the link away
// and keeps what it leads to, as for any link. A delete script that runs
// before the files are installed again is not run at all: the installation
// refuses such a directory, and the script would be given the link to empty.
func TestDeleteServer_LinkIntoAnotherDirectory(t *testing.T) {
	t.Parallel()

	targets := map[string]struct {
		// files is where the link leads, relative to the work directory, and
		// target the link itself, relative to the directory holding it.
		files, target string
		wantError     string
	}{
		"steamcmd": {
			files:     "steamcmd/linux32",
			target:    "../steamcmd/linux32",
			wantError: "a symlink stands in its place and leads into %s/steamcmd, a directory of the node",
		},
		"another_game_server": {
			files:  "servers/other/cfg",
			target: "other/cfg",
			wantError: "a symlink stands in its place and leads into " +
				`the directory of another game server, "servers/other"`,
		},
	}

	commands := map[string]struct {
		command      domain.ServerCommand
		deleteScript string
		wantCalls    []string
		wantRefused  bool
	}{
		"delete":    {command: domain.Delete, wantCalls: []string{"uninstall"}},
		"reinstall": {command: domain.Reinstall, wantCalls: []string{"uninstall", "status", "install"}},
		"reinstall_with_delete_script": {
			command: domain.Reinstall, deleteScript: "rm -rf {dir}/*", wantRefused: true,
		},
	}

	for targetName, target := range targets {
		for commandName, tt := range commands {
			t.Run(targetName+"/"+commandName, func(t *testing.T) {
				t.Parallel()

				stand := givenDeleteStand(t, func(t *testing.T, _, work string) string {
					t.Helper()

					require.NoError(t, os.MkdirAll(filepath.Join(work, "servers"), 0o755))
					require.NoError(t, os.Symlink(target.target, filepath.Join(work, "servers", "simple")))

					return filepath.Join(work, filepath.FromSlash(target.files))
				})
				stand.server = givenInstallableServer(t)
				stand.cfg.SteamCMDPath = filepath.Join(stand.cfg.WorkPath, "steamcmd")
				stand.cfg.Scripts.Delete = tt.deleteScript
				stand.confineOpts = []fsutil.ConfineOption{
					fsutil.WithServerDirs(knownServerDirs{"servers/simple", "servers/other"}),
				}
				link := filepath.Join(stand.cfg.WorkPath, "servers", "simple")

				command := stand.command(tt.command)

				err := command.Execute(context.Background(), stand.server)
				output := string(command.ReadOutput())

				stand.assertFilesKept(t)
				assert.ElementsMatch(t, []string{"run.sh", "cstrike"}, entryNames(t, stand.files))

				if tt.wantRefused {
					require.ErrorIs(t, err, fsutil.ErrNotOwnDir)
					assert.Contains(t, err.Error(), `refused to remove server directory "servers/simple", nothing was removed`)
					assert.Contains(t, err.Error(), strings.ReplaceAll(target.wantError, "%s", stand.cfg.WorkPath))
					assert.NotEqual(t, SuccessResult, command.Result())
					assert.Empty(t, stand.pm.Calls(), "the server is neither uninstalled nor installed")
					assert.Empty(t, stand.executor.command, "no script runs")
					assertInstalledSymlink(t, link, target.target)

					return
				}

				require.NoError(t, err, output)
				assert.Equal(t, SuccessResult, command.Result())
				assert.Equal(t, tt.wantCalls, stand.pm.Calls())
				assert.Contains(
					t, output,
					"Directory "+link+" is a symlink to "+target.target+
						": the symlink is removed, the files it leads to are kept",
				)

				info, err := os.Lstat(link)
				if tt.command == domain.Delete {
					require.ErrorIs(t, err, os.ErrNotExist)

					return
				}

				require.NoError(t, err)
				require.True(t, info.IsDir(), "the game is installed into a directory of its own")
				assertInstalledFile(t, filepath.Join(link, "game_file_from_tar_gz"), "game_file_from_tar_gz\n", 0o644)
			})
		}
	}
}

// A link in place of the directory that leads nowhere is no missing directory:
// it is named, and nothing is done to the server, the reinstallation
// included, whose installation could not create the directory in its place.
func TestDeleteServer_DanglingLinkInPlaceOfTheDirectoryIsKept(t *testing.T) {
	t.Parallel()

	commands := map[string]struct {
		command      domain.ServerCommand
		deleteScript string
	}{
		"delete":                       {command: domain.Delete},
		"reinstall":                    {command: domain.Reinstall},
		"reinstall_with_delete_script": {command: domain.Reinstall, deleteScript: "rm -rf {dir}"},
	}

	for name, tt := range commands {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			stand := givenDeleteStand(t, func(t *testing.T, base, work string) string {
				t.Helper()

				require.NoError(t, os.MkdirAll(filepath.Join(work, "servers"), 0o755))
				require.NoError(t, os.MkdirAll(filepath.Join(work, "disk2"), 0o755))
				require.NoError(t, os.Symlink("../disk2/simple", filepath.Join(work, "servers", "simple")))

				return filepath.Join(base, "elsewhere")
			})
			stand.server = givenInstallableServer(t)
			stand.cfg.Scripts.Delete = tt.deleteScript
			link := filepath.Join(stand.cfg.WorkPath, "servers", "simple")

			command := stand.command(tt.command)

			err := command.Execute(context.Background(), stand.server)

			require.Error(t, err)
			require.NotErrorIs(t, err, os.ErrNotExist)
			assert.Contains(t, err.Error(), `refused to remove server directory "servers/simple", nothing was removed`)
			assert.Contains(t, err.Error(), fmt.Sprintf("symlink %q -> %q stands in its place and leads nowhere", link, "../disk2/simple"))
			assert.NotContains(t, string(command.ReadOutput()), "is not there, nothing to remove")
			assert.NotEqual(t, SuccessResult, command.Result())
			assert.Empty(t, stand.pm.Calls(), "the server is neither uninstalled nor installed")
			assert.Empty(t, stand.executor.command, "no script runs")
			assertInstalledSymlink(t, link, "../disk2/simple")
		})
	}
}

// The removal of the server directory stops once the context of the command is
// done, as when its task is canceled or runs out of time: the command fails,
// and what the removal has not reached yet stays.
func TestDeleteServer_TheRemovalStopsOnceTheContextIsDone(t *testing.T) {
	t.Parallel()

	stand := givenDeleteStand(t, func(t *testing.T, _, work string) string {
		t.Helper()

		return filepath.Join(work, "servers", "simple")
	})

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	command := stand.command(domain.Delete)

	err := command.Execute(ctx, stand.server)

	require.ErrorIs(t, err, context.Canceled)
	assert.Contains(t, string(command.ReadOutput()), "context canceled")
	assert.Equal(t, ErrorResult, command.Result())
	stand.assertFilesKept(t)
}
