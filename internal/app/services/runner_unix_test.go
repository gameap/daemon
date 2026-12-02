//go:build linux || darwin

package services

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gameap/daemon/internal/app/config"
	log "github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const nobodyUID = 65534

// gameapctl leaves the tools directory inside the work directory, and both
// belong to the user the game servers run as. A daemon that runs as root
// starts with a tools directory of its own, and the tenant's is not on PATH.
// It warns about the layout before it moves the tools directory.
func TestRunnerInitAsRoot_ToolsDirectoryOfTheTenantIsNotOnPATH(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("only root can give a directory to another user")
	}

	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	require.NoError(t, os.Chmod(base, 0o755))
	workPath := filepath.Join(base, "srv", "gameap")
	tools := filepath.Join(workPath, "tools")
	require.NoError(t, os.MkdirAll(filepath.Join(tools, "bin"), 0o755))
	for _, dir := range []string{workPath, tools, filepath.Join(tools, "bin")} {
		require.NoError(t, os.Chown(dir, nobodyUID, nobodyUID))
	}
	cfg := &config.Config{WorkPath: workPath, ToolsPath: tools, StatePath: filepath.Join(base, "state")}
	systemPATH := strings.Join([]string{"/usr/bin", "/bin"}, string(os.PathListSeparator))
	t.Setenv("PATH", systemPATH)

	hook := logtest.NewGlobal()
	t.Cleanup(func() { log.StandardLogger().ReplaceHooks(make(log.LevelHooks)) })

	require.NoError(t, (&Runner{}).Init(context.Background(), cfg))

	assert.Equal(t, filepath.Join(base, "state", "tools"), cfg.ToolsPath)
	assert.Equal(t, tools, cfg.ConfiguredToolsPath())
	assert.Equal(t, systemPATH+string(os.PathListSeparator)+cfg.ToolsPath, os.Getenv("PATH"))

	var warnings []string
	for _, entry := range hook.AllEntries() {
		if entry.Level == log.WarnLevel {
			warnings = append(warnings, entry.Message)
		}
	}

	require.NotEmpty(t, warnings)
	assert.Equal(t,
		workPath+" (work_path) can be changed by a user other than root: "+workPath+" is owned by uid 65534",
		warnings[0],
	)
	assert.Contains(t, warnings[len(warnings)-1], "tools_path "+tools+" is not used")
}

// The same layout with tools_path not set and no tools in work_path: the
// daemon keeps its tools in state_path from the start and puts that directory
// on PATH, and none of its warnings is about the tools directory.
func TestRunnerInitAsRoot_ToolsPathNotSet(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("only root can give a directory to another user")
	}

	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	require.NoError(t, os.Chmod(base, 0o755))
	workPath := filepath.Join(base, "srv", "gameap")
	require.NoError(t, os.MkdirAll(workPath, 0o755))
	require.NoError(t, os.Chown(workPath, nobodyUID, nobodyUID))

	cfg := &config.Config{
		NodeID:    1,
		APIHost:   "http://localhost:8025",
		APIKey:    "api-key",
		WorkPath:  workPath,
		StatePath: filepath.Join(base, "state"),
	}
	cfg.ProcessManager.Name = "tmux"
	require.NoError(t, cfg.Init())

	systemPATH := strings.Join([]string{"/usr/bin", "/bin"}, string(os.PathListSeparator))
	t.Setenv("PATH", systemPATH)

	hook := logtest.NewGlobal()
	t.Cleanup(func() { log.StandardLogger().ReplaceHooks(make(log.LevelHooks)) })

	require.NoError(t, (&Runner{}).Init(context.Background(), cfg))

	assert.Equal(t, filepath.Join(base, "state", "tools"), cfg.ToolsDir())
	assert.Empty(t, cfg.ConfiguredToolsPath())
	assert.Equal(t, systemPATH+string(os.PathListSeparator)+cfg.ToolsDir(), os.Getenv("PATH"))

	var warnings []string
	for _, entry := range hook.AllEntries() {
		if entry.Level <= log.WarnLevel {
			warnings = append(warnings, entry.Message)
		}
	}

	require.NotEmpty(t, warnings, "work_path is the tenant's")

	for _, warning := range warnings {
		assert.NotContains(t, warning, filepath.Join(workPath, "tools"))
		assert.NotContains(t, warning, "is not used")
		assert.NotContains(t, warning, "no longer on PATH")
	}
}
