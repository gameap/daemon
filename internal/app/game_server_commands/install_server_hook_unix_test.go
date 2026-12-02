//go:build linux || darwin

package gameservercommands

import (
	"context"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/gameap/daemon/internal/app/components"
	"github.com/gameap/daemon/internal/app/domain"
	"github.com/gameap/daemon/internal/app/fsutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const outsideScript = "#!/bin/sh\necho outside\n"

// What stands under the name of the after install script and is not a regular
// file is not run: a symlink would make the script whatever it leads to, and
// anything else is no script at all. It is removed, also with a process manager
// a script is otherwise left in place with, and what a link leads to is left as
// it is.
func TestInstallator_AfterInstallScriptThatIsNotARegularFile(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		put      func(t *testing.T, script, outside string)
		wantKind string
	}{
		{
			name: "symlink_to_a_script_out_of_the_work_directory",
			put: func(t *testing.T, script, outside string) {
				t.Helper()

				require.NoError(t, os.Symlink(filepath.Join(outside, "script.sh"), script))
			},
			wantKind: "a symlink",
		},
		{
			name: "symlink_to_a_script_in_the_server_directory",
			put: func(t *testing.T, script, _ string) {
				t.Helper()

				require.NoError(t, os.WriteFile(filepath.Join(filepath.Dir(script), "run.sh"), []byte("#!/bin/sh\n"), 0o755))
				require.NoError(t, os.Symlink("run.sh", script))
			},
			wantKind: "a symlink",
		},
		{
			name: "dangling_symlink",
			put: func(t *testing.T, script, outside string) {
				t.Helper()

				require.NoError(t, os.Symlink(filepath.Join(outside, "missing.sh"), script))
			},
			wantKind: "a symlink",
		},
		{
			name: "directory",
			put: func(t *testing.T, script, _ string) {
				t.Helper()

				require.NoError(t, os.Mkdir(script, 0o755))
				require.NoError(t, os.WriteFile(filepath.Join(script, "run.sh"), []byte("#!/bin/sh\n"), 0o755))
			},
			wantKind: "a directory",
		},
		{
			name: "fifo",
			put: func(t *testing.T, script, _ string) {
				t.Helper()

				require.NoError(t, syscall.Mkfifo(script, 0o644))
			},
			wantKind: "a named pipe",
		},
	}

	for _, tt := range tests {
		for _, processManager := range []string{"simple", "docker"} {
			t.Run(tt.name+"/"+processManager, func(t *testing.T) {
				t.Parallel()

				stand := givenNodeStand(t, "test-server", "gameap-user")
				stand.cfg.ProcessManager.Name = processManager
				require.NoError(t, os.Remove(stand.script))

				outside := t.TempDir()
				target := filepath.Join(outside, "script.sh")
				require.NoError(t, os.WriteFile(target, []byte(outsideScript), 0o755))

				tt.put(t, stand.script, outside)

				err := stand.install(t, installer)

				require.NoError(t, err)
				assert.Zero(t, stand.executor.calls, "the after install script is not run")
				stand.assertInstalled(t)
				stand.assertScriptRemoved(t)
				assert.Contains(
					t,
					stand.output.String(),
					"After install script "+domain.AfterInstallScriptName+" is not run and is removed: it is "+
						tt.wantKind+", not a regular file",
				)

				content, err := os.ReadFile(target)
				require.NoError(t, err, "what a link leads to is not removed")
				assert.Equal(t, outsideScript, string(content))
			})
		}
	}
}

// An update stops taking away a tree under the name of the after install
// script once its context is done, as when its task is canceled or runs out of
// time, and tells why: what was not reached yet stays, and the next update
// takes it away. A file under that name goes all the same.
func TestUpdater_StopsTakingTheAfterInstallScriptAwayOnceTheContextIsDone(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	tests := map[string]struct {
		put        func(t *testing.T, script string)
		wantKept   string
		wantOutput string
	}{
		"a_tree": {
			put: func(t *testing.T, script string) {
				t.Helper()

				require.NoError(t, os.Mkdir(script, 0o755))
				require.NoError(t, os.WriteFile(filepath.Join(script, "run.sh"), []byte("#!/bin/sh\n"), 0o755))
			},
			wantKept:   "run.sh",
			wantOutput: "failed to remove after install script " + domain.AfterInstallScriptName,
		},
		"a_file": {
			put: func(t *testing.T, script string) {
				t.Helper()

				require.NoError(t, os.WriteFile(script, []byte("#!/bin/sh\n"), 0o755))
			},
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			stand := givenInstallStand(t)
			script := filepath.Join(stand.serverDir, domain.AfterInstallScriptName)
			tt.put(t, script)

			root, err := fsutil.OpenDir(stand.cfg.WorkDir(), stand.server.Dir(), 0o750)
			require.NoError(t, err)
			t.Cleanup(func() { _ = root.Close() })

			updater := newUpdater(stand.cfg, stand.executor, stand.output)

			require.NoError(t, updater.runAfterInstallScript(ctx, root, stand.server, stand.serverDir))

			if tt.wantKept == "" {
				assert.NoFileExists(t, script)
				assert.Empty(t, stand.output.String())

				return
			}

			assert.FileExists(t, filepath.Join(script, tt.wantKept))
			assert.Contains(t, stand.output.String(), tt.wantOutput)
			assert.Contains(t, stand.output.String(), "context canceled")
		})
	}
}

// The after install script of a daemon that runs as root runs as the game
// server user. It used to run as root: a tenant who could write the file and
// start an installation had root on the node.
func TestInstallatorAsRoot_AfterInstallScriptRunsAsTheGameServerUser(t *testing.T) {
	t.Parallel()

	stand := givenScriptThatTellsItsUIDAsRoot(t, "nobody")
	tenant, err := user.Lookup("nobody")
	if err != nil {
		t.Skipf("the game server user nobody is not there: %v", err)
	}

	err = stand.installAsTheDaemon(t)

	require.NoError(t, err)

	uid, err := os.ReadFile(filepath.Join(stand.serverDir, "uid"))
	require.NoError(t, err, "the after install script has to run, the output:\n%s", stand.output)
	assert.Equal(t, tenant.Uid, strings.TrimSpace(string(uid)))
	assert.NotEqual(t, "0", strings.TrimSpace(string(uid)))
	stand.assertScriptRemoved(t)
}

// A game server without a user leaves nobody but root to run the script as. It
// is not run, and is left for the game server, which runs as root anyway.
func TestInstallatorAsRoot_AfterInstallScriptOfAServerWithoutUserIsNotRun(t *testing.T) {
	t.Parallel()

	stand := givenScriptThatTellsItsUIDAsRoot(t, "")

	err := stand.installAsTheDaemon(t)

	require.NoError(t, err)
	assertNothingAt(t, filepath.Join(stand.serverDir, "uid"))
	stand.assertScriptKept(t)
	assert.Contains(t, stand.output.String(), "would run as root")
}

// An after install script writes to /dev/stderr and /dev/stdout as it did when
// the daemon ran it as root. Linux checks the open of either against the owner
// of the pipe the output goes through, and the script, run as the game server
// user, got "Permission denied" from a pipe of root: under `set -e` it failed
// the installation.
func TestInstallatorAsRoot_AfterInstallScriptWritesToDevStderr(t *testing.T) {
	t.Parallel()

	stand := givenAfterInstallScriptAsRoot(t, "nobody", "#!/bin/sh\n"+
		"set -e\n"+
		"echo fetching the server files >> /dev/stderr\n"+
		"echo done | tee /dev/stderr\n"+
		"echo ready > /dev/stdout\n"+
		"id -u > uid\n")
	tenant, err := user.Lookup("nobody")
	if err != nil {
		t.Skipf("the game server user nobody is not there: %v", err)
	}

	err = stand.installAsTheDaemon(t)

	require.NoError(t, err, stand.output.String())

	uid, err := os.ReadFile(filepath.Join(stand.serverDir, "uid"))
	require.NoError(t, err, "the after install script has to run to its end, the output:\n%s", stand.output)
	assert.Equal(t, tenant.Uid, strings.TrimSpace(string(uid)))
	assert.Contains(
		t,
		stand.output.String(),
		"Executing after install script "+domain.AfterInstallScriptName+"\n"+
			"fetching the server files\ndone\ndone\nready\n",
	)
	stand.assertScriptRemoved(t)
}

// A failed after install script fails the installation, and the installation
// output says so once, with the exit code, after what the script wrote itself.
func TestInstallatorAsRoot_FailedAfterInstallScriptIsReportedOnce(t *testing.T) {
	t.Parallel()

	stand := givenAfterInstallScriptAsRoot(t, "nobody", "#!/bin/sh\n"+
		"echo the files are missing, giving up >> /dev/stderr\n"+
		"exit 7\n")

	err := stand.installAsTheDaemon(t)

	require.ErrorIs(t, err, errFailedToExecuteAfterScript)

	failure := domain.AfterInstallScriptName + " exited with code 7: failed to execute after installation script"
	assert.Equal(t, failure, err.Error())
	assert.Contains(
		t,
		stand.output.String(),
		"Executing after install script "+domain.AfterInstallScriptName+"\n"+
			"the files are missing, giving up\n"+
			failure+"\n",
	)
	assert.Equal(
		t, 1, strings.Count(stand.output.String(), errFailedToExecuteAfterScript.Error()), stand.output.String(),
	)
	stand.assertScriptRemoved(t)
}

// givenScriptThatTellsItsUIDAsRoot lays out the directory of a game server
// that runs as suUser, with an after install script in it that writes the uid
// it runs as into the file "uid" next to it. It skips the test unless it runs
// as root.
func givenScriptThatTellsItsUIDAsRoot(t *testing.T, suUser string) *nodeStand {
	t.Helper()

	return givenAfterInstallScriptAsRoot(t, suUser, "#!/bin/sh\nid -u > uid\n")
}

// givenAfterInstallScriptAsRoot lays out the directory of a game server that
// runs as suUser, with the after install script content in it. It skips the
// test unless it runs as root.
func givenAfterInstallScriptAsRoot(t *testing.T, suUser, content string) *nodeStand {
	t.Helper()

	if os.Geteuid() != 0 {
		t.Skip("running the after install script as another user requires root")
	}

	stand := givenNodeStand(t, "test-server", suUser)
	stand.scriptContent = content
	require.NoError(t, os.WriteFile(stand.script, []byte(stand.scriptContent), 0o755))

	// The user of the game server has to get through the work directory, and
	// the temporary directory of the test holding it, to the server directory.
	for _, dir := range []string{stand.cfg.WorkPath, filepath.Dir(stand.cfg.WorkPath)} {
		require.NoError(t, os.Chmod(dir, 0o755))
	}

	for dir := filepath.Dir(filepath.Dir(stand.cfg.WorkPath)); ; dir = filepath.Dir(dir) {
		info, err := os.Stat(dir)
		require.NoError(t, err)

		if info.Mode().Perm()&0o001 == 0 {
			t.Skipf("the temporary directory %s cannot be passed by other users", dir)
		}

		if filepath.Dir(dir) == dir {
			break
		}
	}

	return stand
}

// installAsTheDaemon installs as the daemon does on this node: with its
// operating system, its user and its accounts, and the executor the daemon
// gives the game server commands.
func (s *nodeStand) installAsTheDaemon(t *testing.T) error {
	t.Helper()

	in := newInstallator(s.cfg, components.NewCleanExecutor(), s.output)

	return in.Install(context.Background(), s.server, s.rules)
}
