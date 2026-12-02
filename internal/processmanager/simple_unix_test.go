//go:build linux || darwin

package processmanager

import (
	"bytes"
	"context"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gameap/daemon/internal/app/components"
	"github.com/gameap/daemon/internal/app/config"
	"github.com/gameap/daemon/internal/app/domain"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// What simple runs for a game server runs as the user of the server, not as
// the root daemon that runs it.
func TestSimpleAsRoot_CommandsRunAsTheUserOfTheServer(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("the daemon has to run as root to switch users")
	}

	nobody, err := user.Lookup("nobody")
	if err != nil {
		t.Skipf("no user nobody: %v", err)
	}

	workPath := t.TempDir()
	serverDir := filepath.Join(workPath, "servers", "test")
	require.NoError(t, os.MkdirAll(serverDir, 0o755))

	// t.TempDir is root's alone, and the user of the server has to get to the
	// directory its commands run in.
	require.NoError(t, os.Chmod(filepath.Dir(workPath), 0o755))
	require.NoError(t, os.Chmod(workPath, 0o755))

	cfg := &config.Config{WorkPath: workPath}
	cfg.Scripts.GetConsole = "id -u"
	executor := components.NewCleanExecutor()
	pm := NewSimple(cfg, executor, executor)

	var out bytes.Buffer
	_, err = pm.GetOutput(context.Background(), newServerOfUser(nobody.Username), &out)

	require.NoError(t, err)
	assert.Equal(t, nobody.Uid, strings.TrimSpace(out.String()))
}

// Scripts write their messages with `echo ... >> /dev/stderr`, which opens the
// output of the script by path. That output is a pipe the daemon makes, and
// Linux checks such an open against the owner of the pipe: a pipe of root's
// alone refused the user of the server, and a status script that stops at its
// first error reported a running server as stopped.
func TestSimpleAsRoot_ScriptWritesToDevStderr(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("the daemon has to run as root to switch users")
	}

	nobody, err := user.Lookup("nobody")
	if err != nil {
		t.Skipf("no user nobody: %v", err)
	}

	workPath := t.TempDir()
	serverDir := filepath.Join(workPath, "servers", "test")
	require.NoError(t, os.MkdirAll(serverDir, 0o755))
	require.NoError(t, os.Chmod(filepath.Dir(workPath), 0o755))
	require.NoError(t, os.Chmod(workPath, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(serverDir, "ctl.sh"), []byte("#!/bin/sh\nset -e\nid -u\necho x >> /dev/stderr\n"), 0o755,
	))

	cfg := &config.Config{WorkPath: workPath}
	cfg.Scripts.Status = "./ctl.sh"
	cfg.Scripts.GetConsole = "./ctl.sh"
	pm := NewSimple(cfg, components.NewCleanExecutor(), components.NewExecutor())
	server := newServerOfUser(nobody.Username)

	t.Run("console", func(t *testing.T) {
		var out bytes.Buffer
		result, err := pm.GetOutput(context.Background(), server, &out)

		require.NoError(t, err)
		assert.Equal(t, domain.SuccessResult, result, out.String())
		assert.Equal(t, nobody.Uid+"\nx\n", out.String())
	})

	t.Run("status", func(t *testing.T) {
		var out bytes.Buffer
		result, err := pm.Status(context.Background(), server, &out)

		require.NoError(t, err)
		assert.Equal(t, domain.SuccessResult, result, "the server runs: %s", out.String())
		assert.Contains(t, out.String(), "\n"+nobody.Uid+"\nx\n")
	})
}
