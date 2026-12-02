package processmanager

import (
	"bytes"
	"context"
	"io"
	"os/user"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gameap/daemon/internal/app/config"
	"github.com/gameap/daemon/internal/app/contracts"
	"github.com/gameap/daemon/internal/app/domain"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type recordingExecutor struct {
	options []contracts.ExecutorOptions
	args    [][]string
	// exitCode, when set, gives the exit code of each command. Every command
	// exits with 0 otherwise.
	exitCode func(args []string) int
}

func (e *recordingExecutor) run(args []string, options contracts.ExecutorOptions) int {
	e.options = append(e.options, options)
	e.args = append(e.args, args)

	if e.exitCode == nil {
		return 0
	}

	return e.exitCode(args)
}

func (e *recordingExecutor) Exec(
	_ context.Context, command string, options contracts.ExecutorOptions,
) ([]byte, int, error) {
	return nil, e.run(strings.Fields(command), options), nil
}

func (e *recordingExecutor) ExecWithWriter(
	_ context.Context, command string, _ io.Writer, options contracts.ExecutorOptions,
) (int, error) {
	return e.run(strings.Fields(command), options), nil
}

func (e *recordingExecutor) ExecArgs(
	_ context.Context, args []string, options contracts.ExecutorOptions,
) ([]byte, int, error) {
	return nil, e.run(args, options), nil
}

func (e *recordingExecutor) ExecWithWriterArgs(
	_ context.Context, args []string, _ io.Writer, options contracts.ExecutorOptions,
) (int, error) {
	return e.run(args, options), nil
}

// setGeteuid makes the process manager see the daemon run with the effective
// uid euid until the test ends.
func setGeteuid(t *testing.T, euid int) {
	t.Helper()

	original := geteuid
	geteuid = func() int { return euid }

	t.Cleanup(func() { geteuid = original })
}

func newServerOfUser(username string) *domain.Server {
	return domain.NewServer(
		1, true, domain.ServerInstalled, false,
		"Test Server",
		"759b875e-d910-11eb-aff7-d796d7fcf7ef",
		"759b875e",
		domain.Game{}, domain.GameMod{},
		"127.0.0.1", 27015, 27016, 27017, "password",
		"servers/test",
		username,
		"./game_server -port {port}",
		"", "", "",
		false, time.Time{},
		map[string]string{}, domain.Settings{},
		time.Time{},
		0, 0,
	)
}

// The commands simple runs are the ones the game server ships: its start
// command names a program in the server directory, bare or not. They are the
// only commands of the daemon that look a bare name up in the directory they
// run in.
func TestSimple_ServerCommandsSearchTheServerDirectory(t *testing.T) {
	workPath := filepath.Join(string(filepath.Separator), "srv", "gameap")
	cfg := &config.Config{WorkPath: workPath}
	cfg.Scripts.Start = "{command}"
	cfg.Scripts.Status = "status.sh {id}"
	cfg.Scripts.GetConsole = "console.sh {id}"
	executor := &recordingExecutor{}
	detailedExecutor := &recordingExecutor{}
	pm := NewSimple(cfg, executor, detailedExecutor)
	server := createTestServer(nil, nil, nil)
	ctx := context.Background()

	_, err := pm.Start(ctx, server, &bytes.Buffer{})
	require.NoError(t, err)
	_, err = pm.Status(ctx, server, &bytes.Buffer{})
	require.NoError(t, err)
	_, err = pm.GetOutput(ctx, server, &bytes.Buffer{})
	require.NoError(t, err)

	all := slices.Concat(detailedExecutor.options, executor.options)
	require.Len(t, all, 3)
	for _, options := range all {
		assert.True(t, options.SearchWorkDir)
		assert.Equal(t, filepath.Join(workPath, "servers", "test"), options.WorkDir)
		assert.Equal(t, workPath, options.FallbackWorkDir)
	}
}

// On a daemon that runs as root, simple ran every command of a game server as
// root: the start command, which names a file the tenant of the server can
// change, the stop and status commands and the console input the tenant
// sends. They run as the user of the server now, as under tmux.
func TestSimple_CommandsRunAsTheUserOfTheServer(t *testing.T) {
	cur, err := user.Current()
	require.NoError(t, err)

	cfg := &config.Config{WorkPath: t.TempDir()}
	cfg.Scripts.Start = "{command}"
	cfg.Scripts.Stop = "stop.sh {id}"
	cfg.Scripts.Restart = "restart.sh {id}"
	cfg.Scripts.Status = "status.sh {id}"
	cfg.Scripts.GetConsole = "console.sh {id}"
	cfg.Scripts.SendCommand = "send.sh {id} {command}"

	run := func(t *testing.T, euid int, username string) []contracts.ExecutorOptions {
		t.Helper()

		setGeteuid(t, euid)

		executor := &recordingExecutor{}
		pm := NewSimple(cfg, executor, executor)
		server := newServerOfUser(username)
		ctx := context.Background()

		_, err := pm.Start(ctx, server, io.Discard)
		require.NoError(t, err)
		_, err = pm.Stop(ctx, server, io.Discard)
		require.NoError(t, err)
		_, err = pm.Restart(ctx, server, io.Discard)
		require.NoError(t, err)
		_, err = pm.Status(ctx, server, io.Discard)
		require.NoError(t, err)
		_, err = pm.GetOutput(ctx, server, io.Discard)
		require.NoError(t, err)
		_, err = pm.SendInput(ctx, "say hello", server, io.Discard)
		require.NoError(t, err)

		require.Len(t, executor.options, 6)

		return executor.options
	}

	t.Run("a daemon that runs as root runs them as the user of the server", func(t *testing.T) {
		for _, options := range run(t, 0, cur.Username) {
			assert.Equal(t, cur.Uid, options.UID)
			assert.Equal(t, cur.Gid, options.GID)
			assert.True(t, options.SearchWorkDir)
		}
	})

	t.Run("a server without a user runs them as the daemon", func(t *testing.T) {
		for _, options := range run(t, 0, "") {
			assert.Empty(t, options.UID)
			assert.Empty(t, options.GID)
		}
	})

	t.Run("a daemon that is not root runs them as itself", func(t *testing.T) {
		for _, options := range run(t, 1000, cur.Username) {
			assert.Empty(t, options.UID)
			assert.Empty(t, options.GID)
		}
	})

	t.Run("a user that does not exist is an error, not root", func(t *testing.T) {
		setGeteuid(t, 0)

		executor := &recordingExecutor{}
		pm := NewSimple(cfg, executor, executor)

		_, err := pm.Start(context.Background(), newServerOfUser("gameap-no-such-user"), io.Discard)

		require.Error(t, err)
		assert.Contains(t, err.Error(), "gameap-no-such-user")
		assert.Empty(t, executor.args)
	})
}
