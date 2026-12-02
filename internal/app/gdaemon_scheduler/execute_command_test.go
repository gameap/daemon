package gdaemonscheduler

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/gameap/daemon/internal/app/components"
	"github.com/gameap/daemon/internal/app/config"
	"github.com/gameap/daemon/internal/app/contracts"
	"github.com/pkg/errors"
	log "github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// errNotSplit is what commandRecorder answers a command given as one string:
// the node paths would have been put into it before it was split.
var errNotSplit = errors.New("the command has to be split before the node paths are put in")

type commandRecorder struct {
	commands [][]string
}

func (r *commandRecorder) Exec(
	_ context.Context, _ string, _ contracts.ExecutorOptions,
) ([]byte, int, error) {
	return nil, notRunResult, errNotSplit
}

func (r *commandRecorder) ExecWithWriter(
	_ context.Context, _ string, _ io.Writer, _ contracts.ExecutorOptions,
) (int, error) {
	return notRunResult, errNotSplit
}

func (r *commandRecorder) ExecArgs(
	_ context.Context, args []string, _ contracts.ExecutorOptions,
) ([]byte, int, error) {
	r.commands = append(r.commands, args)

	return nil, 0, nil
}

func (r *commandRecorder) ExecWithWriterArgs(
	_ context.Context, args []string, _ io.Writer, _ contracts.ExecutorOptions,
) (int, error) {
	r.commands = append(r.commands, args)

	return 0, nil
}

// The tools directory can be moved out of the work directory, see
// config.RelocateUnsafeToolsPath, and the placeholder has to follow it.
func TestExecuteCommand_NodePaths(t *testing.T) {
	recorder := &commandRecorder{}
	cfg := &config.Config{WorkPath: "/srv/gameap", ToolsPath: "/var/lib/gameap-daemon/tools"}
	cmd := newExecuteCommand(cfg, recorder)

	err := cmd.Execute(context.Background(), "{node_tools_path}/fastdl.sh {node_work_path}/servers", contracts.ExecutorOptions{})

	require.NoError(t, err)
	assert.Equal(t, [][]string{{"/var/lib/gameap-daemon/tools/fastdl.sh", "/srv/gameap/servers"}}, recorder.commands)
}

// A daemon that runs as root on macOS keeps its tools in
// "/Library/Application Support": a node path stays one argument, quoted in
// the command or not.
func TestExecuteCommand_NodePathsWithASpace(t *testing.T) {
	tests := []struct {
		name    string
		command string
		want    []string
	}{
		{
			name:    "unquoted",
			command: "{node_tools_path}/setup.sh --data {node_work_path}/servers",
			want: []string{
				"/Library/Application Support/gameap-daemon/tools/setup.sh",
				"--data", "/Users/Game Servers/gameap/servers",
			},
		},
		{
			name:    "quoted",
			command: `"{node_tools_path}/setup.sh" --data '{node_work_path}/servers'`,
			want: []string{
				"/Library/Application Support/gameap-daemon/tools/setup.sh",
				"--data", "/Users/Game Servers/gameap/servers",
			},
		},
		{
			name:    "handler",
			command: "get-tool https://example.com/setup.sh",
			want:    []string{"get-tool", "https://example.com/setup.sh"},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			recorder := &commandRecorder{}
			cfg := &config.Config{
				WorkPath:  "/Users/Game Servers/gameap",
				ToolsPath: "/Library/Application Support/gameap-daemon/tools",
			}

			err := newExecuteCommand(cfg, recorder).Execute(context.Background(), test.command, contracts.ExecutorOptions{})

			require.NoError(t, err)
			assert.Equal(t, [][]string{test.want}, recorder.commands)
		})
	}
}

func TestExecuteCommand_EmptyCommand(t *testing.T) {
	cmd := newExecuteCommand(&config.Config{}, &commandRecorder{})

	err := cmd.Execute(context.Background(), "", contracts.ExecutorOptions{})

	require.ErrorIs(t, err, components.ErrEmptyCommand)
	assert.Equal(t, notRunResult, cmd.Result())
}

func givenTool(t *testing.T, dir string) {
	t.Helper()

	require.NoError(t, os.WriteFile(filepath.Join(dir, "hello.sh"), []byte("#!/bin/sh\necho \"hello $1\"\n"), 0o755))
}

func TestExecuteCommand_RunsAToolInADirectoryWithASpace(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the tool is a shell script")
	}

	work := t.TempDir()
	tools := filepath.Join(t.TempDir(), "Application Support", "gameap-daemon", "tools")
	require.NoError(t, os.MkdirAll(tools, 0o755))
	givenTool(t, tools)
	cfg := &config.Config{WorkPath: work, ToolsPath: tools}
	cmd := newExecuteCommand(cfg, components.NewDefaultExtendableExecutor(components.NewExecutor()))

	err := cmd.Execute(context.Background(), "{node_tools_path}/hello.sh world", contracts.ExecutorOptions{WorkDir: work})

	require.NoError(t, err)
	assert.Equal(t, 0, cmd.Result())
	assert.Contains(t, string(cmd.ReadOutput()), "hello world\n")
}

// The command line of a node command is echoed to the panel as task output.
// It is echoed once it has been split, when the quotes that held a credential
// with blanks in it together are gone: the echo hides all of it all the same.
func TestExecuteCommand_EchoHidesACredentialWithBlanks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("true is a program of Unix")
	}

	work := t.TempDir()
	cmd := newExecuteCommand(&config.Config{WorkPath: work}, components.NewDefaultExtendableExecutor(components.NewExecutor()))

	err := cmd.Execute(
		context.Background(),
		`true --password="correct horse" PASSWORD='battery staple' --db-token="first second" password= "third fourth"`,
		contracts.ExecutorOptions{WorkDir: work},
	)

	require.NoError(t, err)
	output := string(cmd.ReadOutput())
	assert.Contains(t, output, "# true --password=")
	for _, word := range []string{"correct", "horse", "battery", "staple", "first", "second", "third", "fourth"} {
		assert.NotContains(t, output, word)
	}
}

// A daemon that runs as root moves the tools directory of gameapctl out of
// work_path into state_path, which lies in "/Library/Application Support" on
// macOS. The tools the plugins put there are run as root, so the directory has
// to pass the check for programs run as root as well.
func TestExecuteCommandAsRoot_ToolInTheMovedToolsDirectory(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("only a daemon that runs as root moves the tools directory")
	}

	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	require.NoError(t, os.Chmod(base, 0o755))
	workPath := filepath.Join(base, "srv", "gameap")
	require.NoError(t, os.MkdirAll(workPath, 0o755))
	cfg := &config.Config{
		WorkPath:  workPath,
		ToolsPath: filepath.Join(workPath, "tools"),
		StatePath: filepath.Join(base, "Library", "Application Support", "gameap-daemon"),
	}
	require.NoError(t, config.RelocateUnsafeToolsPath(cfg))
	require.Equal(t, filepath.Join(cfg.StatePath, "tools"), cfg.ToolsPath)
	givenTool(t, cfg.ToolsPath)
	cmd := newExecuteCommand(cfg, components.NewDefaultExtendableExecutor(components.NewExecutor()))

	err = cmd.Execute(context.Background(), "{node_tools_path}/hello.sh world", contracts.ExecutorOptions{WorkDir: workPath})

	require.NoError(t, err)
	assert.Equal(t, 0, cmd.Result())
	assert.Contains(t, string(cmd.ReadOutput()), "hello world\n")
}

// With tools_path not set, a daemon that runs as root keeps its tools in
// state_path from the start, and the placeholder leads there. The default in
// work_path is not taken for a tools_path it moves away from with a warning.
func TestExecuteCommandAsRoot_ToolInTheToolsDirectoryOfAnUnsetToolsPath(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("only a daemon that runs as root keeps its tools in state_path")
	}

	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	require.NoError(t, os.Chmod(base, 0o755))
	workPath := filepath.Join(base, "srv", "gameap")
	require.NoError(t, os.MkdirAll(workPath, 0o755))
	cfg := &config.Config{
		NodeID:    1,
		APIHost:   "http://localhost:8025",
		APIKey:    "api-key",
		WorkPath:  workPath,
		StatePath: filepath.Join(base, "var", "lib", "gameap-daemon"),
	}
	cfg.ProcessManager.Name = "tmux"
	require.NoError(t, cfg.Init())

	hook := logtest.NewGlobal()
	t.Cleanup(func() { log.StandardLogger().ReplaceHooks(make(log.LevelHooks)) })

	require.NoError(t, config.RelocateUnsafeToolsPath(cfg))
	require.Equal(t, filepath.Join(cfg.StatePath, "tools"), cfg.ToolsDir())
	assert.Empty(t, cfg.ConfiguredToolsPath())
	givenTool(t, cfg.ToolsDir())
	cmd := newExecuteCommand(cfg, components.NewDefaultExtendableExecutor(components.NewExecutor()))

	err = cmd.Execute(context.Background(), "{node_tools_path}/hello.sh world", contracts.ExecutorOptions{WorkDir: workPath})

	require.NoError(t, err)
	assert.Equal(t, 0, cmd.Result())
	assert.Contains(t, string(cmd.ReadOutput()), "hello world\n")
	assert.NoDirExists(t, filepath.Join(workPath, "tools"))

	for _, entry := range hook.AllEntries() {
		if entry.Level <= log.WarnLevel {
			assert.NotContains(t, entry.Message, filepath.Join(workPath, "tools"))
			assert.NotContains(t, entry.Message, "is not used")
			assert.NotContains(t, entry.Message, "no longer on PATH")
		}
	}
}
