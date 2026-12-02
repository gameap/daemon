package gameservercommands

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/gameap/daemon/internal/app/components"
	"github.com/gameap/daemon/internal/app/config"
	"github.com/gameap/daemon/internal/app/contracts"
	"github.com/gameap/daemon/internal/app/domain"
	"github.com/gameap/daemon/internal/processmanager"
	"github.com/gameap/daemon/test/mocks"
	"github.com/gameap/daemon/test/mocks/commandmocks"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestInstallationRuleDefiner_CopyFromLocalDirectory(t *testing.T) {
	rulesDefiner := installationRulesDefiner{}
	game := &domain.Game{
		LocalRepository: os.TempDir(),
	}

	rules := rulesDefiner.DefineGameRules(game)

	require.Len(t, rules, 1)
	assert.Equal(t, os.TempDir(), rules[0].SourceValue)
	assert.Equal(t, copyDirectoryFromLocalRepository, rules[0].Action)
}

func TestGameRulesDefiner_ValidLocalRepositoryValue_LocalRepositoryUnpackArchive(t *testing.T) {
	rulesDefiner := installationRulesDefiner{}
	game := &domain.Game{
		LocalRepository: "../../../test/files/file.zip",
	}

	rules := rulesDefiner.DefineGameRules(game)

	require.Len(t, rules, 1)
	assert.Equal(t, "../../../test/files/file.zip", rules[0].SourceValue)
	assert.Equal(t, unpackFromLocalRepository, rules[0].Action)
}

func TestGameRulesDefiner_DefineGameRules_RemoteRepository(t *testing.T) {
	rulesDefiner := installationRulesDefiner{}
	game := &domain.Game{
		RemoteRepository: "https://example.com/file.zip",
	}

	rules := rulesDefiner.DefineGameRules(game)

	require.Len(t, rules, 1)
	assert.Equal(t, "https://example.com/file.zip", rules[0].SourceValue)
	assert.Equal(t, downloadAnUnpackFromRemoteRepository, rules[0].Action)
}

func TestGameRulesDefiner_InvalidRepositoryValue_NoSourceExpected(t *testing.T) {
	rulesDefiner := installationRulesDefiner{}
	game := &domain.Game{
		RemoteRepository: "invalid-value",
	}

	rules := rulesDefiner.DefineGameRules(game)

	require.Empty(t, rules)
}

func TestGameRulesDefiner_DefineGameRules_FromSteam(t *testing.T) {
	rulesDefiner := installationRulesDefiner{}
	game := &domain.Game{
		SteamAppID: domain.SteamAppID(90),
	}

	rules := rulesDefiner.DefineGameRules(game)

	require.Len(t, rules, 1)
	assert.Equal(t, "90", rules[0].SourceValue)
	assert.Equal(t, installFromSteam, rules[0].Action)
}

func TestInstallationRuleDefiner_InvalidRemoteValueButValidLocalValue_FromLocalRepository(t *testing.T) {
	rulesDefiner := installationRulesDefiner{}
	game := &domain.Game{
		RemoteRepository: "invalid-value",
		LocalRepository:  "../../../test/files/file.zip",
	}

	rules := rulesDefiner.DefineGameRules(game)

	require.Len(t, rules, 1)
	assert.Equal(t, "../../../test/files/file.zip", rules[0].SourceValue)
	assert.Equal(t, unpackFromLocalRepository, rules[0].Action)
}

func TestInstallationRuleDefiner_InvalidLocalValueButValidRemoteValue_FromRemoteRepository(t *testing.T) {
	rulesDefiner := installationRulesDefiner{}
	game := &domain.Game{
		RemoteRepository: "https://example.com/file.zip",
		LocalRepository:  "invalid-value",
	}

	rules := rulesDefiner.DefineGameRules(game)

	require.Len(t, rules, 1)
	assert.Equal(t, "https://example.com/file.zip", rules[0].SourceValue)
	assert.Equal(t, downloadAnUnpackFromRemoteRepository, rules[0].Action)
}

func TestInstallationRuleDefiner_InvalidRepositories_FromSteam(t *testing.T) {
	rulesDefiner := installationRulesDefiner{}
	game := &domain.Game{
		RemoteRepository: "invalid-value",
		LocalRepository:  "invalid-value",
		SteamAppID:       domain.SteamAppID(90),
	}

	rules := rulesDefiner.DefineGameRules(game)

	require.Len(t, rules, 1)
	assert.Equal(t, "90", rules[0].SourceValue)
	assert.Equal(t, installFromSteam, rules[0].Action)
}

func TestInstallationRuleDefiner_ValidRepositories_ExpectRemoteLocalAndSteamRepo(t *testing.T) {
	rulesDefiner := installationRulesDefiner{}
	game := &domain.Game{
		RemoteRepository: "https://example.com/file.zip",
		LocalRepository:  os.TempDir(),
		SteamAppID:       domain.SteamAppID(90),
	}

	rules := rulesDefiner.DefineGameRules(game)

	require.Len(t, rules, 3)
	assert.Equal(t, os.TempDir(), rules[0].SourceValue)
	assert.Equal(t, copyDirectoryFromLocalRepository, rules[0].Action)
	assert.Equal(t, "https://example.com/file.zip", rules[1].SourceValue)
	assert.Equal(t, downloadAnUnpackFromRemoteRepository, rules[1].Action)
	assert.Equal(t, "90", rules[2].SourceValue)
	assert.Equal(t, installFromSteam, rules[2].Action)
}

func TestInstallationRuleDefiner_GameModValidRepositories_ExpectRemoteLocalRepos(t *testing.T) {
	rulesDefiner := installationRulesDefiner{}
	gameMod := &domain.GameMod{
		RemoteRepository: "https://example.com/file.zip",
		LocalRepository:  os.TempDir(),
	}

	rules := rulesDefiner.DefineGameModRules(gameMod)

	require.Len(t, rules, 2)
	assert.Equal(t, os.TempDir(), rules[0].SourceValue)
	assert.Equal(t, copyDirectoryFromLocalRepository, rules[0].Action)
	assert.Equal(t, "https://example.com/file.zip", rules[1].SourceValue)
	assert.Equal(t, downloadAnUnpackFromRemoteRepository, rules[1].Action)
}

func TestInstallationRuleDefiner_GameModInvalidLocalRepository_ExpectRemoteRepo(t *testing.T) {
	rulesDefiner := installationRulesDefiner{}
	gameMod := &domain.GameMod{
		RemoteRepository: "https://example.com/file.zip",
		LocalRepository:  "invalid",
	}

	rules := rulesDefiner.DefineGameModRules(gameMod)

	require.Len(t, rules, 1)
	assert.Equal(t, "https://example.com/file.zip", rules[0].SourceValue)
	assert.Equal(t, downloadAnUnpackFromRemoteRepository, rules[0].Action)
}

func TestInstallationRuleDefiner_GameModInvalidRemoteRepository_ExpectLocalRepo(t *testing.T) {
	rulesDefiner := installationRulesDefiner{}
	gameMod := &domain.GameMod{
		RemoteRepository: "invalid",
		LocalRepository:  os.TempDir(),
	}

	rules := rulesDefiner.DefineGameModRules(gameMod)

	require.Len(t, rules, 1)
	assert.Equal(t, os.TempDir(), rules[0].SourceValue)
	assert.Equal(t, copyDirectoryFromLocalRepository, rules[0].Action)
}

func TestGameRulesDefiner_RemoteRepositoryWithReplacements_ExpectMirrorsThenOriginal(t *testing.T) {
	rulesDefiner := installationRulesDefiner{
		replacements: config.RepositoryReplacements{
			"example.com": {
				{Replace: "mirror2.example.com", Priority: 9},
				{Replace: "mirror1.example.com", Priority: 10},
			},
		},
	}
	game := &domain.Game{
		RemoteRepository: "https://example.com/file.zip",
	}

	rules := rulesDefiner.DefineGameRules(game)

	require.Len(t, rules, 3)
	assert.Equal(t, "https://mirror1.example.com/file.zip", rules[0].SourceValue)
	assert.Equal(t, downloadAnUnpackFromRemoteRepository, rules[0].Action)
	assert.Equal(t, "https://mirror2.example.com/file.zip", rules[1].SourceValue)
	assert.Equal(t, downloadAnUnpackFromRemoteRepository, rules[1].Action)
	assert.Equal(t, "https://example.com/file.zip", rules[2].SourceValue)
	assert.Equal(t, downloadAnUnpackFromRemoteRepository, rules[2].Action)
}

func TestInstallationRuleDefiner_GameModRemoteRepositoryWithReplacements_ExpectMirrorsThenOriginal(t *testing.T) {
	rulesDefiner := installationRulesDefiner{
		replacements: config.RepositoryReplacements{
			"example.com": {{Replace: "https://mirror.example.com/mods"}},
		},
	}
	gameMod := &domain.GameMod{
		RemoteRepository: "https://example.com/file.zip",
	}

	rules := rulesDefiner.DefineGameModRules(gameMod)

	require.Len(t, rules, 2)
	assert.Equal(t, "https://mirror.example.com/mods/file.zip", rules[0].SourceValue)
	assert.Equal(t, downloadAnUnpackFromRemoteRepository, rules[0].Action)
	assert.Equal(t, "https://example.com/file.zip", rules[1].SourceValue)
	assert.Equal(t, downloadAnUnpackFromRemoteRepository, rules[1].Action)
}

func TestInstallation_ServerInstalledFromRemoterRepository(t *testing.T) {
	workPath, err := os.MkdirTemp(os.TempDir(), "gameap-daemon-test")
	defer func(path string) {
		err := os.RemoveAll(path)
		if err != nil {
			t.Fatal(err)
		}
	}(workPath)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{
		WorkPath: workPath,
	}
	install := newInstallServer(
		cfg,
		components.NewExecutor(),
		processmanager.NewSimple(cfg, components.NewExecutor(), components.NewExecutor()),
		mocks.NewServerRepository(),
		commandmocks.LoadServerCommand(domain.Status),
		commandmocks.LoadServerCommand(domain.Stop),
		commandmocks.LoadServerCommand(domain.Start),
	)

	err = install.Execute(context.Background(), givenRemoteInstallationServer(t))

	require.Nil(t, err)
	assert.FileExists(t, workPath+"/test-server/run.sh")
	assert.FileExists(t, workPath+"/test-server/.gamemodinstalled")
}

func TestInstallation_FirstMirrorUnavailable_ServerInstalledFromNextMirror(t *testing.T) {
	unavailableMirror := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "not found", http.StatusNotFound)
	}))
	defer unavailableMirror.Close()
	archive := givenTarGzArchive(t, map[string]string{"mirror_file.txt": "content from mirror"})
	workingMirror := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(archive)
	}))
	defer workingMirror.Close()
	workPath, err := os.MkdirTemp(os.TempDir(), "gameap-daemon-test")
	defer func(path string) {
		err := os.RemoveAll(path)
		if err != nil {
			t.Fatal(err)
		}
	}(workPath)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{
		WorkPath: workPath,
		RemoteRepositoryReplacements: config.RepositoryReplacements{
			"files.unavailable-repo.test": {
				{Replace: hostOfURL(t, unavailableMirror.URL), Priority: 10},
				{Replace: hostOfURL(t, workingMirror.URL), Priority: 9},
			},
		},
	}
	install := newInstallServer(
		cfg,
		components.NewExecutor(),
		processmanager.NewSimple(cfg, components.NewExecutor(), components.NewExecutor()),
		mocks.NewServerRepository(),
		commandmocks.LoadServerCommand(domain.Status),
		commandmocks.LoadServerCommand(domain.Stop),
		commandmocks.LoadServerCommand(domain.Start),
	)
	game := domain.Game{
		StartCode:        "test",
		RemoteRepository: "http://files.unavailable-repo.test/game.tar.gz",
	}
	gameMod := domain.GameMod{Name: "test"}

	err = install.Execute(context.Background(), givenServer(t, game, gameMod))

	require.Nil(t, err)
	assert.FileExists(t, workPath+"/test-server/mirror_file.txt")
	output := string(install.ReadOutput())
	assert.Contains(t, output, unavailableMirror.URL)
	assert.Contains(t, output, workingMirror.URL)
}

func TestInstallation_ServerInstalledFromLocalRepository(t *testing.T) {
	workPath, err := os.MkdirTemp(os.TempDir(), "gameap-daemon-test")
	defer func(path string) {
		err := os.RemoveAll(path)
		if err != nil {
			t.Fatal(err)
		}
	}(workPath)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{
		WorkPath: workPath,
	}
	install := newInstallServer(
		cfg,
		components.NewExecutor(),
		processmanager.NewSimple(cfg, components.NewExecutor(), components.NewExecutor()),
		mocks.NewServerRepository(),
		commandmocks.LoadServerCommand(domain.Status),
		commandmocks.LoadServerCommand(domain.Stop),
		commandmocks.LoadServerCommand(domain.Start),
	)

	err = install.Execute(context.Background(), givenLocalInstallationServer(t))

	require.Nil(t, err)
	assert.FileExists(t, workPath+"/test-server/file.txt")
	assert.FileExists(t, workPath+"/test-server/directory_file.txt")
}

// An update of a running server stops it and starts it again afterwards. A
// suspended server stays stopped, and the update itself still succeeds: it is a
// scheduled update that did what it was asked, not a failed one.
func TestInstallation_ServerRunningBeforeInstallation(t *testing.T) {
	tests := []struct {
		name       string
		server     func(t *testing.T) *domain.Server
		wantActive bool
		wantOutput bool
	}{
		{
			name:       "is started again",
			server:     givenLocalInstallationServer,
			wantActive: true,
			wantOutput: false,
		},
		{
			name:       "is not started again while suspended",
			server:     givenSuspendedLocalInstallationServer,
			wantActive: false,
			wantOutput: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := &config.Config{
				WorkPath: t.TempDir(),
			}
			install := newInstallServer(
				cfg,
				components.NewExecutor(),
				processmanager.NewSimple(cfg, components.NewExecutor(), components.NewExecutor()),
				mocks.NewServerRepository(),
				commandmocks.LoadServerCommand(domain.Status),
				commandmocks.LoadServerCommand(domain.Stop),
				commandmocks.LoadServerCommand(domain.Start),
			)
			server := tt.server(t)

			err := install.Execute(context.Background(), server)

			require.NoError(t, err)
			assert.Equal(t, tt.wantActive, server.IsActive())
			assert.Equal(
				t,
				tt.wantOutput,
				bytes.Contains(install.ReadOutput(), []byte(suspendedServerNotStartedAgain)),
			)
		})
	}
}

func TestInstallation_RunAfterInstallScript(t *testing.T) {
	workPath, err := os.MkdirTemp(os.TempDir(), "gameap-daemon-test")
	defer func(path string) {
		err := os.RemoveAll(path)
		if err != nil {
			t.Fatal(err)
		}
	}(workPath)

	if err != nil {
		t.Fatal(err)
	}

	// A daemon that runs as root runs the script as the game server user, who
	// has to get through the work directory to the server directory.
	require.NoError(t, os.Chmod(workPath, 0o755))

	cfg := &config.Config{
		WorkPath: workPath,
	}
	cfg.ProcessManager.Name = "simple"
	install := newInstallServer(
		cfg,
		components.NewExecutor(),
		processmanager.NewSimple(cfg, components.NewExecutor(), components.NewExecutor()),
		mocks.NewServerRepository(),
		commandmocks.LoadServerCommand(domain.Status),
		commandmocks.LoadServerCommand(domain.Stop),
		commandmocks.LoadServerCommand(domain.Start),
	)

	err = install.Execute(context.Background(), givenLocalInstallationServerWithAfterInstallScript(t))

	require.Nil(t, err)
	if runtime.GOOS == "windows" {
		assert.NoFileExists(t, workPath+"/test-server/after_install_script_executed.txt")
	} else {
		assert.FileExists(t, workPath+"/test-server/after_install_script_executed.txt")
	}
	assertNothingAt(t, filepath.Join(workPath, "test-server", domain.AfterInstallScriptName))
}

// The after install script is a file of the tenant: whoever writes to the
// server directory decides what it does. Wherever it is not run as the game
// server user on the node, it is not run at all, and the installation does not
// fail on it. On Windows it is removed. With another process manager it is left
// for the game server, which may run it itself with its own rights.
func TestInstallator_AfterInstallScriptIsRefused(t *testing.T) {
	t.Parallel()

	const containerInstallation = "a container installation needs docker_installation_image and " +
		"docker_installation_script"

	tests := []struct {
		name           string
		goos           string
		processManager string
		wantKept       bool
		wantOutput     string
	}{
		{name: "docker", goos: "linux", processManager: "docker", wantKept: true, wantOutput: containerInstallation},
		{name: "podman", goos: "linux", processManager: "podman", wantKept: true, wantOutput: containerInstallation},
		{name: "winsw", goos: "linux", processManager: "winsw", wantKept: true, wantOutput: containerInstallation},
		{name: "shawl", goos: "linux", processManager: "shawl", wantKept: true, wantOutput: containerInstallation},
		{name: "process_manager_not_set", goos: "linux", processManager: "", wantKept: true, wantOutput: `not with ""`},
		{
			name:           "unknown_process_manager",
			goos:           "linux",
			processManager: "unknown",
			wantKept:       true,
			wantOutput:     `not with "unknown"`,
		},
		{name: "windows", goos: "windows", processManager: "simple", wantOutput: "not run on Windows"},
		{name: "windows_with_docker", goos: "windows", processManager: "docker", wantOutput: "not run on Windows"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			stand := givenNodeStand(t, "test-server", "gameap-user")
			stand.goos = tt.goos
			stand.cfg.ProcessManager.Name = tt.processManager

			err := stand.install(t, installer)

			require.NoError(t, err)
			assert.Zero(t, stand.executor.calls, "the after install script is not run")
			assert.Empty(t, stand.lookups, "nobody is looked up to run it as")
			stand.assertInstalled(t)

			if tt.wantKept {
				stand.assertScriptKept(t)
				assert.Contains(
					t, stand.output.String(), "After install script "+domain.AfterInstallScriptName+" is not run and is left in place: ",
				)
			} else {
				stand.assertScriptRemoved(t)
				assert.Contains(
					t, stand.output.String(), "After install script "+domain.AfterInstallScriptName+" is not run and is removed: ",
				)
			}

			assert.Contains(t, stand.output.String(), tt.wantOutput)
		})
	}
}

// A game may ship the script for the game server to run where the daemon does
// not: the runner of FiveM runs ./gdaemon_after_install.sh on its first start
// when the files it fetches are missing, in the container or as the root the
// game server runs as anyway. The script stays in place for it.
func TestInstallator_AfterInstallScriptOfTheGameIsLeftForTheGameServer(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name           string
		processManager string
		suUser         string
	}{
		{name: "docker", processManager: "docker", suUser: "gameap-user"},
		{name: "podman", processManager: "podman", suUser: "gameap-user"},
		{name: "tmux_server_without_user", processManager: "tmux", suUser: ""},
		{name: "systemd_server_without_user", processManager: "systemd", suUser: ""},
		{name: "simple_server_without_user", processManager: "simple", suUser: ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			stand := givenNodeStand(t, "test-server", tt.suUser)
			stand.cfg.ProcessManager.Name = tt.processManager
			require.NoError(t, os.Remove(stand.script))

			source := stand.rules[0].SourceValue
			require.NoError(t, os.WriteFile(
				filepath.Join(source, domain.AfterInstallScriptName), []byte(stand.scriptContent), 0o755,
			))
			require.NoError(t, os.WriteFile(
				filepath.Join(source, "fivem_run.sh"),
				[]byte("#!/bin/sh\n[ -f ./run.sh ] || bash ./"+domain.AfterInstallScriptName+"\n"),
				0o755,
			))

			err := stand.install(t, installer)

			require.NoError(t, err)
			assert.Zero(t, stand.executor.calls, "the daemon does not run the script")
			stand.assertInstalled(t)
			assert.FileExists(t, filepath.Join(stand.serverDir, "fivem_run.sh"))
			stand.assertScriptKept(t)
		})
	}
}

// With a process manager that runs the game server on the node, the script
// runs there once, as the user of the game server, from the server directory,
// and is removed afterwards.
func TestInstallator_AfterInstallScriptRunsAsTheGameServerUser(t *testing.T) {
	t.Parallel()

	for _, processManager := range []string{"tmux", "systemd", "simple"} {
		t.Run(processManager, func(t *testing.T) {
			t.Parallel()

			stand := givenNodeStand(t, "test-server", "gameap-user")
			stand.cfg.ProcessManager.Name = processManager

			err := stand.install(t, installer)

			require.NoError(t, err)
			assert.Equal(t, 1, stand.executor.calls, "the after install script runs once")
			assert.Equal(t, []string{stand.script}, stand.executor.args)
			assert.Equal(t, stand.serverDir, stand.executor.options.WorkDir)
			assert.Equal(t, "1234", stand.executor.options.UID)
			assert.Equal(t, "5678", stand.executor.options.GID)
			assert.Equal(t, []string{"gameap-user"}, stand.lookups)
			assert.True(t, stand.scriptWasThere, "the script is removed after it has run, not before")
			stand.assertInstalled(t)
			stand.assertScriptRemoved(t)
		})
	}
}

// A daemon that is not root cannot run the script as anyone but itself.
func TestInstallator_AfterInstallScriptOfANonRootDaemon(t *testing.T) {
	t.Parallel()

	stand := givenNodeStand(t, "test-server", "gameap-user")
	stand.root = false

	err := stand.install(t, installer)

	require.NoError(t, err)
	assert.Equal(t, 1, stand.executor.calls)
	assert.Equal(t, []string{stand.script}, stand.executor.args)
	assert.Equal(t, stand.serverDir, stand.executor.options.WorkDir)
	assert.Empty(t, stand.executor.options.UID)
	assert.Empty(t, stand.executor.options.GID)
	assert.Empty(t, stand.lookups)
	stand.assertScriptRemoved(t)
}

// A daemon that runs as root has nobody else to run the script as when the game
// server has no user or one that is root. The script would run as root. It is
// left for the game server, which runs as root then all the same.
func TestInstallator_AfterInstallScriptThatWouldRunAsRoot(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		suUser string
	}{
		{name: "no_game_server_user", suUser: ""},
		{name: "game_server_user_with_uid_0", suUser: "root"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			stand := givenNodeStand(t, "test-server", tt.suUser)
			stand.users["root"] = &user.User{Username: "root", Uid: "0", Gid: "0"}

			err := stand.install(t, installer)

			require.NoError(t, err)
			assert.Zero(t, stand.executor.calls, "the after install script is not run")
			stand.assertInstalled(t)
			stand.assertScriptKept(t)
			assert.Contains(
				t, stand.output.String(), "After install script "+domain.AfterInstallScriptName+" is not run and is left in place: ",
			)
			assert.Contains(t, stand.output.String(), "would run as root")
		})
	}
}

// A game server user the node cannot run anything as fails the installation.
// The executor would run a command it is given no ids for as root.
func TestInstallator_AfterInstallScriptOfAGameServerUserWithoutIDs(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		user *user.User
	}{
		{name: "unknown_user"},
		{name: "user_without_uid", user: &user.User{Username: "gameap-user", Gid: "5678"}},
		{name: "user_without_gid", user: &user.User{Username: "gameap-user", Uid: "1234"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			stand := givenNodeStand(t, "test-server", "gameap-user")
			delete(stand.users, "gameap-user")
			if tt.user != nil {
				stand.users["gameap-user"] = tt.user
			}

			err := stand.install(t, installer)

			require.Error(t, err)
			assert.Contains(t, err.Error(), `"gameap-user"`)
			assert.Zero(t, stand.executor.calls, "the after install script is not run")
			stand.assertScriptRemoved(t)
		})
	}
}

// An update runs no script, it only removes it.
func TestInstallator_AfterInstallScriptIsNotRunOnUpdate(t *testing.T) {
	t.Parallel()

	stand := givenNodeStand(t, "test-server", "gameap-user")

	err := stand.install(t, updater)

	require.NoError(t, err)
	assert.Zero(t, stand.executor.calls, "the after install script is not run")
	assert.Empty(t, stand.lookups)
	stand.assertInstalled(t)
	stand.assertScriptRemoved(t)
}

// A script that fails fails the installation, as it always did, and is
// removed all the same. The installation output tells once how it failed.
func TestInstallator_FailedAfterInstallScriptIsRemoved(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		result  int
		err     error
		wantErr error
		want    string
	}{
		{
			name:    "exits_with_an_error",
			result:  7,
			wantErr: errFailedToExecuteAfterScript,
			want: domain.AfterInstallScriptName + " exited with code 7: " +
				"failed to execute after installation script",
		},
		{
			name:    "killed_by_a_signal",
			result:  -1,
			wantErr: errFailedToExecuteAfterScript,
			want: domain.AfterInstallScriptName + " was killed by a signal: " +
				"failed to execute after installation script",
		},
		{
			name:    "cannot_be_started",
			result:  -1,
			err:     errTestExecFailed,
			wantErr: errTestExecFailed,
			want:    "failed to execute after install script: exec failed",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			stand := givenNodeStand(t, "test-server", "gameap-user")
			stand.result = tt.result
			stand.err = tt.err

			err := stand.install(t, installer)

			require.ErrorIs(t, err, tt.wantErr)
			assert.Equal(t, tt.want, err.Error())
			assert.Equal(t, 1, stand.executor.calls, "the after install script runs once")
			assert.True(t, stand.scriptWasThere)
			stand.assertScriptRemoved(t)
			assert.Equal(t, 1, strings.Count(stand.output.String(), tt.want), stand.output.String())
			assert.NotContains(t, stand.output.String(), "other installation sources", "there are none")
		})
	}
}

// A failed script fails the installation also when sources are left to try:
// the files are in place by then and the script is removed, so the next source
// would install without it and the installation would go through.
func TestInstallator_FailedAfterInstallScriptIsNotPassedOverByTheNextSource(t *testing.T) {
	t.Parallel()

	failures := []struct {
		name    string
		result  int
		err     error
		wantErr error
	}{
		{name: "exits_with_an_error", result: 1, wantErr: errFailedToExecuteAfterScript},
		{name: "cannot_be_started", result: -1, err: errTestExecFailed, wantErr: errTestExecFailed},
	}

	nextSources := []struct {
		name string
		// add adds the next source to the installation and returns what the
		// installation would write about trying it.
		add func(t *testing.T, stand *nodeStand) string
	}{
		{
			name: "steam",
			add: func(t *testing.T, stand *nodeStand) string {
				t.Helper()

				stand.cfg.SteamCMDPath = filepath.Join(stand.cfg.WorkPath, "steamcmd")
				require.NoError(t, os.Mkdir(stand.cfg.SteamCMDPath, 0o755))
				stand.rules = append(stand.rules, &installationRule{SourceValue: "90", Action: installFromSteam})

				return "Installing from steam"
			},
		},
		{
			name: "another_local_directory",
			add: func(t *testing.T, stand *nodeStand) string {
				t.Helper()

				source := tempDirWithoutSymlinks(t)
				require.NoError(t, os.WriteFile(filepath.Join(source, "other.txt"), []byte("other"), 0o644))
				stand.rules = append(stand.rules, &installationRule{
					SourceValue: source,
					Action:      copyDirectoryFromLocalRepository,
				})

				return "Copying files from " + source
			},
		},
	}

	for _, failure := range failures {
		for _, next := range nextSources {
			t.Run(failure.name+"/"+next.name, func(t *testing.T) {
				t.Parallel()

				stand := givenNodeStand(t, "test-server", "gameap-user")
				tried := next.add(t, stand)
				stand.result = failure.result
				stand.err = failure.err

				err := stand.install(t, installer)

				require.ErrorIs(t, err, failure.wantErr)
				assert.Equal(t, 1, stand.executor.calls, "the after install script runs once")
				assert.Empty(t, stand.executor.command, "steamcmd is not run")
				assert.NotContains(t, stand.output.String(), tried, "the next source is not tried")
				assert.Contains(t, stand.output.String(), "The other installation sources are not tried")
				assert.NoFileExists(t, filepath.Join(stand.serverDir, "other.txt"))
				stand.assertInstalled(t)
				stand.assertScriptRemoved(t)
			})
		}
	}
}

// The script is passed as one argument and not as a command line: the name of
// a server directory may hold a space.
func TestInstallator_AfterInstallScriptInADirectoryWithASpace(t *testing.T) {
	t.Parallel()

	stand := givenNodeStand(t, "test server", "gameap-user")

	err := stand.install(t, installer)

	require.NoError(t, err)
	assert.Equal(t, 1, stand.executor.calls)
	assert.Equal(t, []string{filepath.Join(stand.cfg.WorkPath, "test server", domain.AfterInstallScriptName)}, stand.executor.args)
	assert.Equal(t, filepath.Join(stand.cfg.WorkPath, "test server"), stand.executor.options.WorkDir)
	stand.assertScriptRemoved(t)
}

func TestInstallator_NoAfterInstallScript(t *testing.T) {
	t.Parallel()

	stand := givenNodeStand(t, "test-server", "gameap-user")
	require.NoError(t, os.Remove(stand.script))

	err := stand.install(t, installer)

	require.NoError(t, err)
	assert.Zero(t, stand.executor.calls)
	assert.Empty(t, stand.lookups)
	assert.NotContains(t, stand.output.String(), "After install script")
	stand.assertInstalled(t)
}

func TestUpdateBySteam_SteamCommandWithoutValidate(t *testing.T) {
	workPath, err := os.MkdirTemp(os.TempDir(), "gameap-daemon-test")
	require.NoError(t, err)
	defer func(path string) {
		err := os.RemoveAll(path)
		if err != nil {
			t.Fatal(err)
		}
	}(workPath)
	cfg := &config.Config{
		WorkPath:     workPath,
		SteamCMDPath: workPath,
	}
	executor := &testExecutor{}
	updater := newUpdater(cfg, executor, &bytes.Buffer{})
	server := givenLocalInstallationServer(t)
	rules := []*installationRule{
		{SourceValue: "90", Action: installFromSteam},
	}

	err = updater.Install(context.Background(), server, rules)

	require.Nil(t, err)
	steamCMD := filepath.Join(workPath, config.SteamCMDExecutableFile)
	executor.AssertCommand(t, steamCMD+" +force_install_dir \""+workPath+"/test-server\" +login anonymous +app_update 90 +quit")
}

func TestUpdateBySteam_SteamCommandWithSetConfig(t *testing.T) {
	workPath, err := os.MkdirTemp(os.TempDir(), "gameap-daemon-test")
	require.NoError(t, err)
	defer func(path string) {
		err := os.RemoveAll(path)
		if err != nil {
			t.Fatal(err)
		}
	}(workPath)
	cfg := &config.Config{
		WorkPath:     workPath,
		SteamCMDPath: workPath,
	}
	executor := &testExecutor{}
	updater := newUpdater(cfg, executor, &bytes.Buffer{})
	server := givenLocalInstallationServer(t)
	rules := []*installationRule{
		{SourceValue: "90 mod czero", Action: installFromSteam},
	}

	err = updater.Install(context.Background(), server, rules)

	require.Nil(t, err)
	steamCMD := filepath.Join(workPath, config.SteamCMDExecutableFile)
	executor.AssertCommand(t, steamCMD+" +force_install_dir \""+workPath+"/test-server\" +login anonymous +app_update 90 mod czero +quit")
}

func TestInstallBySteam_SteamCommandWithValidate(t *testing.T) {
	workPath, err := os.MkdirTemp(os.TempDir(), "gameap-daemon-test")
	require.NoError(t, err)
	defer func(path string) {
		err := os.RemoveAll(path)
		if err != nil {
			t.Fatal(err)
		}
	}(workPath)
	cfg := &config.Config{
		WorkPath:     workPath,
		SteamCMDPath: workPath,
	}
	executor := &testExecutor{}
	updater := newInstallator(cfg, executor, &bytes.Buffer{})
	server := givenLocalInstallationServer(t)
	rules := []*installationRule{
		{SourceValue: "90", Action: installFromSteam},
	}

	err = updater.Install(context.Background(), server, rules)

	require.Nil(t, err)
	steamCMD := filepath.Join(workPath, config.SteamCMDExecutableFile)
	executor.AssertCommand(t, steamCMD+" +force_install_dir \""+workPath+"/test-server\" +login anonymous +app_update 90 validate +quit")

	assert.Equal(t, workPath, executor.options.WorkDir)
	assert.Equal(t, server.WorkDir(cfg), executor.options.FallbackWorkDir)
	assert.Equal(t, workPath, executor.options.Env["HOME"])
}

// steamcmd runs from a tree the game servers write to. A daemon that runs as
// root runs it as the game server user, and not at all when that would be root.
func TestInstallBySteam_GameServerUser(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		suUser  string
		notRoot bool
		unknown bool
		wantUID string
		wantGID string
		wantErr string
	}{
		{name: "root_daemon", suUser: "gameap-user", wantUID: "1234", wantGID: "5678"},
		{name: "root_daemon_without_game_server_user", suUser: "", wantErr: "would run as root"},
		{name: "root_daemon_with_game_server_user_with_uid_0", suUser: "root", wantErr: "would run as root"},
		{name: "root_daemon_with_unknown_game_server_user", suUser: "gameap-user", unknown: true, wantErr: `"gameap-user"`},
		{name: "non_root_daemon", suUser: "gameap-user", notRoot: true},
		{name: "non_root_daemon_without_game_server_user", suUser: "", notRoot: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			stand := givenNodeStand(t, "test-server", tt.suUser)
			require.NoError(t, os.Remove(stand.script))
			stand.cfg.SteamCMDPath = filepath.Join(stand.cfg.WorkPath, "steamcmd")
			require.NoError(t, os.Mkdir(stand.cfg.SteamCMDPath, 0o755))
			stand.rules = []*installationRule{{SourceValue: "90", Action: installFromSteam}}
			stand.root = !tt.notRoot
			stand.users["root"] = &user.User{Username: "root", Uid: "0", Gid: "0"}
			if tt.unknown {
				delete(stand.users, tt.suUser)
			}

			err := stand.install(t, installer)

			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				assert.Contains(t, stand.output.String(), "steamcmd is not run")
				assert.Empty(t, stand.executor.command, "steamcmd is not started")

				return
			}

			require.NoError(t, err)
			assert.Contains(t, stand.executor.command, "+app_update 90")
			assert.Equal(t, tt.wantUID, stand.executor.options.UID)
			assert.Equal(t, tt.wantGID, stand.executor.options.GID)
		})
	}
}

func givenRemoteInstallationServer(t *testing.T) *domain.Server {
	t.Helper()

	game := domain.Game{
		StartCode:        "test",
		RemoteRepository: "https://cdn.gameap.com/test/test.tar.xz",
	}

	gameMod := domain.GameMod{
		Name:             "test",
		RemoteRepository: "https://cdn.gameap.com/mod-game.tar.gz",
	}

	return givenServer(t, game, gameMod)
}

func givenLocalInstallationServer(t *testing.T) *domain.Server {
	t.Helper()

	game, gameMod := givenLocalInstallationGame(t)

	return givenServer(t, game, gameMod)
}

func givenSuspendedLocalInstallationServer(t *testing.T) *domain.Server {
	t.Helper()

	game, gameMod := givenLocalInstallationGame(t)

	return givenServerWithState(t, game, gameMod, true)
}

func givenLocalInstallationGame(t *testing.T) (domain.Game, domain.GameMod) {
	t.Helper()

	pathToFileZip, err := filepath.Abs("../../../test/files/file.zip")
	if err != nil {
		t.Fatal(err)
	}

	pathToDirectory, err := filepath.Abs("../../../test/files/directory")
	if err != nil {
		t.Fatal(err)
	}

	game := domain.Game{
		StartCode:        "test",
		LocalRepository:  pathToFileZip,
		RemoteRepository: "https://cdn.gameap.com/test/test.tar.xz",
	}

	gameMod := domain.GameMod{
		Name:             "test",
		LocalRepository:  pathToDirectory,
		RemoteRepository: "https://cdn.gameap.com/mod-game.tar.gz",
	}

	return game, gameMod
}

func givenLocalInstallationServerWithAfterInstallScript(t *testing.T) *domain.Server {
	t.Helper()

	pathToFileZip, err := filepath.Abs("../../../test/files/local_repository/game_with_after_install_script.tar.xz")
	if err != nil {
		t.Fatal(err)
	}

	game := domain.Game{
		StartCode:        "test",
		LocalRepository:  pathToFileZip,
		RemoteRepository: "https://cdn.gameap.com/test/test.tar.xz",
	}

	gameMod := domain.GameMod{
		Name:             "test",
		LocalRepository:  "",
		RemoteRepository: "",
	}

	return givenServer(t, game, gameMod)
}

func givenServer(t *testing.T, game domain.Game, gameMod domain.GameMod) *domain.Server {
	t.Helper()

	return givenServerWithState(t, game, gameMod, false)
}

func givenServerWithState(t *testing.T, game domain.Game, gameMod domain.GameMod, blocked bool) *domain.Server {
	t.Helper()

	return givenServerOfUser(t, game, gameMod, blocked, "test-server", "gameap-user")
}

func givenServerOfUser(
	t *testing.T, game domain.Game, gameMod domain.GameMod, blocked bool, dir, suUser string,
) *domain.Server {
	t.Helper()

	return domain.NewServer(
		1,
		true,
		domain.ServerInstalled,
		blocked,
		"name",
		"759b875e-d910-11eb-aff7-d796d7fcf7ef",
		"759b875e",
		game,
		gameMod,
		"1.3.3.7",
		1337,
		1338,
		1339,
		"paS$w0rD",
		dir,
		suUser,
		"./run.sh",
		"",
		"",
		"",
		false,
		time.Now(),
		map[string]string{},
		map[string]string{},
		time.Now(),
		0, // cpuLimit
		0, // ramLimit
	)
}

func givenTarGzArchive(t *testing.T, files map[string]string) []byte {
	t.Helper()

	buf := &bytes.Buffer{}
	gzWriter := gzip.NewWriter(buf)
	tarWriter := tar.NewWriter(gzWriter)

	for name, content := range files {
		err := tarWriter.WriteHeader(&tar.Header{
			Name: name,
			Mode: 0o644,
			Size: int64(len(content)),
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err = tarWriter.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}

	if err := tarWriter.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gzWriter.Close(); err != nil {
		t.Fatal(err)
	}

	return buf.Bytes()
}

func hostOfURL(t *testing.T, rawURL string) string {
	t.Helper()

	u, err := url.Parse(rawURL)
	if err != nil {
		t.Fatal(err)
	}

	return u.Host
}

// nodeStand is the directory of a game server with an after install script
// its tenant has put there, and an installation into that directory on a node
// the test describes.
type nodeStand struct {
	cfg       *config.Config
	server    *domain.Server
	serverDir string
	script    string
	// scriptContent is what the tenant has written into the script.
	scriptContent string
	output        *bytes.Buffer
	executor      *testExecutor
	rules         []*installationRule

	// The node: its operating system, whether the daemon runs as root and the
	// accounts it has. lookups are the names the installation looked up.
	goos    string
	root    bool
	users   map[string]*user.User
	lookups []string

	// What the after install script ends with, and whether it was there when it
	// was run.
	result         int
	err            error
	scriptWasThere bool
}

// givenNodeStand lays out the server directory dir of a game server that runs
// as suUser, on a Linux node with the simple process manager and a daemon that
// runs as root. The installation copies a local directory.
func givenNodeStand(t *testing.T, dir, suUser string) *nodeStand {
	t.Helper()

	workPath := tempDirWithoutSymlinks(t)
	serverDir := filepath.Join(workPath, dir)
	script := filepath.Join(serverDir, domain.AfterInstallScriptName)
	scriptContent := "#!/bin/sh\nexit 0\n"
	source := tempDirWithoutSymlinks(t)

	require.NoError(t, os.Mkdir(serverDir, 0o755))
	require.NoError(t, os.WriteFile(script, []byte(scriptContent), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(source, "game.txt"), []byte("game"), 0o644))

	cfg := &config.Config{WorkPath: workPath}
	cfg.ProcessManager.Name = "simple"

	return &nodeStand{
		cfg:           cfg,
		server:        givenServerOfUser(t, domain.Game{StartCode: "test"}, domain.GameMod{Name: "test"}, false, dir, suUser),
		serverDir:     serverDir,
		script:        script,
		scriptContent: scriptContent,
		output:        &bytes.Buffer{},
		executor:      &testExecutor{},
		rules:         []*installationRule{{SourceValue: source, Action: copyDirectoryFromLocalRepository}},
		goos:          "linux",
		root:          true,
		users: map[string]*user.User{
			"gameap-user": {Username: "gameap-user", Uid: "1234", Gid: "5678"},
		},
	}
}

// tempDirWithoutSymlinks is a new temporary directory named by a path with no
// symlink on the way to it: a local repository is opened only by such a path,
// and the temporary directory of macOS lies below /var, a symlink.
func tempDirWithoutSymlinks(t *testing.T) string {
	t.Helper()

	dir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)

	return dir
}

func (s *nodeStand) install(t *testing.T, kind installatorKind) error {
	t.Helper()

	in := newInstallatorOfKind(kind, s.cfg, s.executor, s.output, nil)
	in.goos = s.goos
	in.isRoot = func() bool { return s.root }
	in.lookupUser = func(name string) (*user.User, error) {
		s.lookups = append(s.lookups, name)

		if found, ok := s.users[name]; ok {
			return found, nil
		}

		return nil, user.UnknownUserError(name)
	}

	s.executor.run = func([]string) (int, error) {
		_, err := os.Lstat(s.script)
		s.scriptWasThere = err == nil

		return s.result, s.err
	}

	return in.Install(context.Background(), s.server, s.rules)
}

// assertInstalled checks that the installation has put the files in place.
func (s *nodeStand) assertInstalled(t *testing.T) {
	t.Helper()

	content, err := os.ReadFile(filepath.Join(s.serverDir, "game.txt"))
	require.NoError(t, err)
	assert.Equal(t, "game", string(content))
}

func (s *nodeStand) assertScriptRemoved(t *testing.T) {
	t.Helper()

	assertNothingAt(t, s.script)
}

// assertScriptKept checks that the script is still there as the tenant wrote
// it, for the game server to run itself.
func (s *nodeStand) assertScriptKept(t *testing.T) {
	t.Helper()

	info, err := os.Lstat(s.script)
	require.NoError(t, err, "the after install script is left in place")
	assert.True(t, info.Mode().IsRegular(), "the after install script is left as a regular file")

	// Windows keeps no execute bits.
	if runtime.GOOS != "windows" {
		assert.Equal(t, os.FileMode(0o755), info.Mode().Perm(), "the after install script is left executable")
	}

	content, err := os.ReadFile(s.script)
	require.NoError(t, err)
	assert.Equal(t, s.scriptContent, string(content))
}

// assertNothingAt checks that nothing stands at path: no file, no directory and
// no symlink.
func assertNothingAt(t *testing.T, path string) {
	t.Helper()

	_, err := os.Lstat(path)
	assert.ErrorIs(t, err, os.ErrNotExist, "nothing may be left at %s", path)
}

var errTestExecFailed = errors.New("exec failed")

type testExecutor struct {
	command string
	args    []string
	options contracts.ExecutorOptions
	// calls counts the commands run as an argument vector.
	calls int
	// run, when set, stands for a command run as an argument vector and tells
	// what it ends with.
	run func(args []string) (int, error)
}

func (ex *testExecutor) Exec(
	_ context.Context, command string, options contracts.ExecutorOptions,
) ([]byte, int, error) {
	ex.command = command
	ex.options = options

	return []byte(""), 0, nil
}

func (ex *testExecutor) ExecWithWriter(
	_ context.Context, command string, _ io.Writer, options contracts.ExecutorOptions,
) (int, error) {
	ex.command = command
	ex.options = options

	return 0, nil
}

func (ex *testExecutor) ExecArgs(
	_ context.Context, args []string, options contracts.ExecutorOptions,
) ([]byte, int, error) {
	result, err := ex.execArgs(args, options)

	return []byte(""), result, err
}

func (ex *testExecutor) ExecWithWriterArgs(
	_ context.Context, args []string, _ io.Writer, options contracts.ExecutorOptions,
) (int, error) {
	return ex.execArgs(args, options)
}

func (ex *testExecutor) execArgs(args []string, options contracts.ExecutorOptions) (int, error) {
	ex.args = args
	ex.options = options
	ex.calls++

	if ex.run != nil {
		return ex.run(args)
	}

	return 0, nil
}

func (ex *testExecutor) AssertCommand(t *testing.T, expected string) {
	t.Helper()

	assert.Equal(t, expected, ex.command)
}
