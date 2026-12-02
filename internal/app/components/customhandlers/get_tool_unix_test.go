//go:build linux || darwin

package customhandlers_test

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/gameap/daemon/internal/app/components/customhandlers"
	"github.com/gameap/daemon/internal/app/config"
	"github.com/gameap/daemon/internal/app/contracts"
	"github.com/gameap/daemon/internal/app/domain"
	log "github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const nobodyUID = 65534

func Test_GetTool_ToolIsExecutableByItsOwnerOnly(t *testing.T) {
	srcDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(srcDir, toolName), []byte("#!/bin/sh\n"), 0o644))
	server := httptest.NewServer(http.FileServer(http.Dir(srcDir)))
	defer server.Close()

	toolsDir := t.TempDir()
	handler := customhandlers.NewGetTool(&config.Config{ToolsPath: toolsDir})

	code, err := handler.Handle(
		context.Background(),
		[]string{server.URL + "/" + toolName},
		&bytes.Buffer{},
		contracts.ExecutorOptions{},
	)

	require.NoError(t, err)
	assert.Equal(t, int(domain.SuccessResult), code)

	info, err := os.Lstat(filepath.Join(toolsDir, toolName))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o700), info.Mode())
}

// The tools directory is on PATH. Whatever the umask of the daemon, everyone
// may look into it and nobody but its owner may change it.
func Test_GetTool_ToolsDirectoryIsCreatedWithMode0755(t *testing.T) {
	srcDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(srcDir, toolName), []byte("#!/bin/sh\n"), 0o644))
	server := httptest.NewServer(http.FileServer(http.Dir(srcDir)))
	defer server.Close()

	savedUmask := syscall.Umask(0o077)
	defer syscall.Umask(savedUmask)

	toolsDir := filepath.Join(t.TempDir(), "tools")
	handler := customhandlers.NewGetTool(&config.Config{ToolsPath: toolsDir})

	code, err := handler.Handle(
		context.Background(),
		[]string{server.URL + "/" + toolName},
		&bytes.Buffer{},
		contracts.ExecutorOptions{},
	)

	require.NoError(t, err)
	assert.Equal(t, int(domain.SuccessResult), code)

	info, err := os.Stat(toolsDir)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o755), info.Mode().Perm())
}

// A tool runs as root on a daemon that runs as root. It is not put where
// another user could replace it, nor where the directories leading to it could
// be.
func Test_GetToolAsRoot_ToolsDirectoryOthersCanChange(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("only root can give a directory to another user")
	}

	srcDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(srcDir, toolName), []byte("#!/bin/sh\n"), 0o644))
	server := httptest.NewServer(http.FileServer(http.Dir(srcDir)))
	defer server.Close()

	tests := []struct {
		name     string
		existing bool
	}{
		{name: "existing tools directory", existing: true},
		{name: "missing tools directory"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			base, err := filepath.EvalSymlinks(t.TempDir())
			require.NoError(t, err)
			require.NoError(t, os.Chmod(base, 0o755))
			workPath := filepath.Join(base, "gameap")
			require.NoError(t, os.Mkdir(workPath, 0o755))
			toolsDir := filepath.Join(workPath, "tools")
			if tt.existing {
				require.NoError(t, os.Mkdir(toolsDir, 0o755))
			}
			require.NoError(t, os.Chown(workPath, nobodyUID, nobodyUID))
			handler := customhandlers.NewGetTool(&config.Config{WorkPath: workPath, ToolsPath: toolsDir})

			code, err := handler.Handle(
				context.Background(),
				[]string{server.URL + "/" + toolName},
				&bytes.Buffer{},
				contracts.ExecutorOptions{},
			)

			require.Error(t, err)
			assert.Equal(t, int(domain.ErrorResult), code)
			assert.Contains(t, err.Error(), "tools directory "+toolsDir+" cannot be used")
			assert.Contains(t, err.Error(), workPath+" is owned by uid 65534")
			assert.NoFileExists(t, filepath.Join(toolsDir, toolName))
			assert.Equal(t, tt.existing, dirExists(toolsDir))
		})
	}
}

// With tools_path not set, a daemon that runs as root downloads tools into
// state_path, not into the tools directory in work_path, whatever is there,
// and does not take the default in work_path for a tools_path it moves away
// from with a warning.
func Test_GetToolAsRoot_ToolsPathNotSet(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("only root can give a directory to another user")
	}

	srcDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(srcDir, toolName), []byte("#!/bin/sh\n"), 0o644))
	server := httptest.NewServer(http.FileServer(http.Dir(srcDir)))
	defer server.Close()

	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	require.NoError(t, os.Chmod(base, 0o755))
	workPath := filepath.Join(base, "gameap")
	require.NoError(t, os.Mkdir(workPath, 0o755))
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

	hook := logtest.NewGlobal()
	t.Cleanup(func() { log.StandardLogger().ReplaceHooks(make(log.LevelHooks)) })

	require.NoError(t, config.RelocateUnsafeToolsPath(cfg))
	handler := customhandlers.NewGetTool(cfg)

	code, err := handler.Handle(
		context.Background(),
		[]string{server.URL + "/" + toolName},
		&bytes.Buffer{},
		contracts.ExecutorOptions{},
	)

	require.NoError(t, err)
	assert.Equal(t, int(domain.SuccessResult), code)
	assert.FileExists(t, filepath.Join(base, "state", "tools", toolName))
	assert.False(t, dirExists(filepath.Join(workPath, "tools")))
	assert.Empty(t, cfg.ConfiguredToolsPath())

	for _, entry := range hook.AllEntries() {
		if entry.Level <= log.WarnLevel {
			assert.NotContains(t, entry.Message, filepath.Join(workPath, "tools"))
			assert.NotContains(t, entry.Message, "is not used")
			assert.NotContains(t, entry.Message, "no longer on PATH")
		}
	}
}

func dirExists(path string) bool {
	info, err := os.Stat(path)

	return err == nil && info.IsDir()
}

// The tool is downloaded under a name that can be told in advance. A symlink
// waiting under that name, or under the name of the tool, is replaced: the
// download is not written to where it leads.
func Test_GetTool_SymlinkInPlaceOfTheDownload(t *testing.T) {
	published := []byte("#!/bin/sh\necho tool\n")

	srcDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(srcDir, toolName), published, 0o644))
	server := httptest.NewServer(http.FileServer(http.Dir(srcDir)))
	defer server.Close()

	tests := []struct {
		name string
		// link is the name the symlink stands under, relative to the tools
		// directory.
		link string
		// missing makes the link lead to a file that is not there.
		missing bool
	}{
		{name: "link to a file under the name of the partial download", link: toolName + ".part"},
		{name: "link to a missing file under the name of the partial download", link: toolName + ".part", missing: true},
		{name: "link to a file under the name of the tool", link: toolName},
		{name: "link to a missing file under the name of the tool", link: toolName, missing: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			toolsDir := t.TempDir()
			outside := t.TempDir()
			target := filepath.Join(outside, "passwd")
			if !tt.missing {
				require.NoError(t, os.WriteFile(target, []byte("root:x:0:0"), 0o600))
			}
			require.NoError(t, os.Symlink(target, filepath.Join(toolsDir, tt.link)))
			handler := customhandlers.NewGetTool(&config.Config{ToolsPath: toolsDir})
			out := &bytes.Buffer{}

			code, err := handler.Handle(
				context.Background(),
				[]string{server.URL + "/" + toolName},
				out,
				contracts.ExecutorOptions{},
			)

			require.NoError(t, err, out.String())
			assert.Equal(t, int(domain.SuccessResult), code)

			if tt.missing {
				assert.NoFileExists(t, target, "nothing is created where the link leads")
			} else {
				content, err := os.ReadFile(target)
				require.NoError(t, err)
				assert.Equal(t, "root:x:0:0", string(content), "the file the link leads to keeps its content")

				info, err := os.Lstat(target)
				require.NoError(t, err)
				assert.Equal(t, os.FileMode(0o600), info.Mode(), "the file the link leads to keeps its mode")
			}

			info, err := os.Lstat(filepath.Join(toolsDir, toolName))
			require.NoError(t, err)
			require.True(t, info.Mode().IsRegular(), "the tool has to be a regular file, it is %s", info.Mode())

			got, err := os.ReadFile(filepath.Join(toolsDir, toolName))
			require.NoError(t, err)
			assert.Equal(t, published, got)
			assert.NoFileExists(t, filepath.Join(toolsDir, toolName+".part"))
		})
	}
}
