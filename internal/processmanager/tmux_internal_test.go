//go:build linux || darwin

package processmanager

import (
	"context"
	"io"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/gameap/daemon/internal/app/components"
	"github.com/gameap/daemon/internal/app/config"
	"github.com/gameap/daemon/internal/app/domain"
	"github.com/gameap/daemon/pkg/shellquote"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// su starts the shared tmux server as the user of the game server, and it runs
// as the daemon, root, to do it. It used to start in the temporary directory,
// which every user of the host can write to, and is started in / now. It is
// looked up in PATH alone: a bare name is looked up in the directory a command
// runs in only for the commands of a game server.
func TestTmux_InitialSessionRunsSuFromRoot(t *testing.T) {
	cur, err := user.Current()
	require.NoError(t, err)

	executor := &recordingExecutor{exitCode: func(args []string) int {
		if len(args) > 1 && args[0] == "tmux" && args[1] == "has-session" {
			return 1
		}

		return 0
	}}
	pm := NewTmux(&config.Config{WorkPath: t.TempDir()}, executor, executor)

	require.NoError(t, pm.makeTmuxInitialSession(context.Background(), newServerOfUser(""), io.Discard))

	require.Len(t, executor.args, 2)
	assert.Equal(t, []string{"su", cur.Username, "-c", "tmux new -d -s gameap"}, executor.args[1])

	options := executor.options[1]
	assert.Equal(t, "/", options.WorkDir)
	assert.Empty(t, options.FallbackWorkDir)
	assert.False(t, options.SearchWorkDir)
	assert.Empty(t, options.UID)
	assert.Empty(t, options.GID)
}

// newAttachTmux returns a Tmux whose executor stands in for tmux: every session
// exists, and the file pipe-pane is told to append the console of the session
// to is sent to the channel returned as the command runs.
func newAttachTmux(t *testing.T) (*Tmux, *recordingExecutor, <-chan string) {
	t.Helper()

	pipeFiles := make(chan string, 1)
	executor := &recordingExecutor{exitCode: func(args []string) int {
		// tmux pipe-pane -t <session> 'cat >> <file>'
		if i := slices.Index(args, ">>"); len(args) > 1 && args[1] == "pipe-pane" && i > 0 {
			pipeFiles <- strings.TrimSuffix(strings.Join(args[i+1:], " "), "'")
		}

		return 0
	}}

	return NewTmux(&config.Config{WorkPath: t.TempDir()}, executor, executor), executor, pipeFiles
}

// attachWhile attaches to the console of server through pm, and calls fn with
// the file the console is relayed through once tmux is told to append to it.
// It detaches when fn returns, and returns what Attach returned.
func attachWhile(
	t *testing.T, pm *Tmux, pipeFiles <-chan string, server *domain.Server, out io.Writer, fn func(path string),
) error {
	t.Helper()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)

	go func() { done <- pm.Attach(ctx, server, strings.NewReader(""), out) }()

	select {
	case path := <-pipeFiles:
		fn(path)
	case err := <-done:
		return err
	case <-time.After(10 * time.Second):
		t.Fatal("tmux was not told to relay the console")
	}

	cancel()

	select {
	case err := <-done:
		return err
	case <-time.After(10 * time.Second):
		t.Fatal("Attach did not end")

		return nil
	}
}

func appendLine(t *testing.T, path, line string) {
	t.Helper()

	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
	require.NoError(t, err)

	defer func() { _ = f.Close() }()

	_, err = f.WriteString(line + "\n")
	require.NoError(t, err)
}

func assertRelayed(t *testing.T, out *components.SafeBuffer, line string) {
	t.Helper()

	assert.Eventually(t, func() bool {
		return strings.Contains(out.String(), line)
	}, 5*time.Second, 20*time.Millisecond, "the line has to reach the panel: %q", line)
}

// While the panel is attached to the console of a tmux server, the daemon
// relays the console through a file in the temporary directory, which the tmux
// server appends to as the user of the game server. The daemon used to make the
// file 0666 by its name: every user of the host could read the console from it
// and put lines of their own into what the panel shows. The file keeps the
// permissions 0600 now, a daemon that runs as root gives it to the user of the
// server through its descriptor, and it goes when the attach ends.
func TestTmux_AttachFileIsGivenToTheUserOfTheServer(t *testing.T) {
	serverUser := nonRootUser(t)
	uid, gid, err := userIDs(serverUser.Uid, serverUser.Gid)
	require.NoError(t, err)

	tests := []struct {
		name      string
		euid      int
		username  string
		wantChown bool
	}{
		{name: "a daemon that runs as root gives it to the user of the server", euid: 0,
			username: serverUser.Username, wantChown: true},
		{name: "a server that runs as root leaves it root's", euid: 0, username: "root"},
		{name: "a daemon that does not run as root keeps it its own", euid: 1000, username: serverUser.Username},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			setGeteuid(t, tt.euid)
			calls := recordChownFile(t, nil)
			pm, _, pipeFiles := newAttachTmux(t)
			out := components.NewSafeBuffer()

			var file string

			err := attachWhile(t, pm, pipeFiles, newServerOfUser(tt.username), out, func(path string) {
				file = path

				info, err := os.Stat(path)
				require.NoError(t, err)
				assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())

				if tt.wantChown {
					assert.Equal(t, []chownCall{{path: path, uid: int(uid), gid: int(gid)}}, *calls)
				} else {
					assert.Empty(t, *calls)
				}

				appendLine(t, path, "console line")
				assertRelayed(t, out, "console line")
			})

			require.NoError(t, err)
			assert.NoFileExists(t, file)
		})
	}

	t.Run("a file that cannot be given away ends the attach", func(t *testing.T) {
		setGeteuid(t, 0)
		calls := recordChownFile(t, errTestChown)
		pm, executor, pipeFiles := newAttachTmux(t)

		err := attachWhile(t, pm, pipeFiles, newServerOfUser(serverUser.Username), io.Discard, func(string) {
			t.Error("tmux was told to relay the console")
		})

		require.ErrorIs(t, err, errTestChown)
		require.Len(t, *calls, 1)
		assert.NoFileExists(t, (*calls)[0].path)

		for _, args := range executor.args {
			assert.NotContains(t, args, "pipe-pane")
		}
	})
}

// runAs runs script with sh as the user uid and the group gid, with args as its
// positional parameters, and returns what it printed.
func runAs(t *testing.T, uid, gid uint32, script string, args ...string) (string, error) {
	t.Helper()

	cmd := exec.Command("/bin/sh", append([]string{"-c", script, "sh"}, args...)...)
	cmd.Dir = "/"
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: uid, Gid: gid}}

	out, err := cmd.CombinedOutput()

	return string(out), err
}

// The attach of a daemon that runs as root to a server of nobody, with the
// file given away for real: the user of the server can append to it, as the
// cat the tmux server runs does, and the user of another server, uid 4242, can
// neither read the console from it nor put a line into it.
func TestTmuxAsRoot_AttachFileIsTheUserOfTheServersAlone(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("only root can give a file to another user")
	}

	nobody, err := user.Lookup("nobody")
	if err != nil {
		t.Skipf("no user nobody: %v", err)
	}

	uid, gid, err := userIDs(nobody.Uid, nobody.Gid)
	if err != nil {
		t.Skipf("nobody cannot be given a file: %v", err)
	}

	// A temporary directory like /tmp: everybody can make files in it, and
	// only remove their own.
	tmp := t.TempDir()
	require.NoError(t, os.Chmod(filepath.Dir(tmp), 0o755))
	require.NoError(t, os.Chmod(tmp, 0o777|os.ModeSticky))
	t.Setenv("TMPDIR", tmp)

	pm, _, pipeFiles := newAttachTmux(t)
	out := components.NewSafeBuffer()

	var file string

	err = attachWhile(t, pm, pipeFiles, newServerOfUser(nobody.Username), out, func(path string) {
		file = path

		info, err := os.Stat(path)
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())

		st, ok := info.Sys().(*syscall.Stat_t)
		require.True(t, ok)
		assert.Equal(t, uid, st.Uid)
		assert.Equal(t, gid, st.Gid)

		printed, err := runAs(t, 4242, 4242, `: > "$1"`, filepath.Join(tmp, "probe"))
		require.NoError(t, err, "uid 4242 has to reach the directory of the file: %s", printed)

		printed, err = runAs(t, 4242, 4242, `cat "$1"`, path)
		assert.Error(t, err, "uid 4242 read the console: %s", printed)

		printed, err = runAs(t, 4242, 4242, `echo "line of uid 4242" >> "$1"`, path)
		assert.Error(t, err, "uid 4242 put a line into the console: %s", printed)

		printed, err = runAs(t, uid, gid, `echo "line of the game server" >> "$1"`, path)
		require.NoError(t, err, "the user of the server cannot append to the file: %s", printed)

		assertRelayed(t, out, "line of the game server")
	})

	require.NoError(t, err)
	assert.NotContains(t, out.String(), "line of uid 4242")
	assert.NoFileExists(t, file)
}

func Test_withEnvPrefix(t *testing.T) {
	args := []string{"./start.sh", "-port", "27015"}

	t.Run("an empty environment leaves the command untouched", func(t *testing.T) {
		assert.Equal(t, args, withEnvPrefix(nil, args))
		assert.Equal(t, args, withEnvPrefix(map[string]string{}, args))
	})

	t.Run("variables are sorted so the command line is deterministic", func(t *testing.T) {
		got := withEnvPrefix(map[string]string{"PORT": "27015", "HOME": "/srv/gameap/servers/gb"}, args)

		assert.Equal(t, []string{
			"env", "--",
			"HOME=/srv/gameap/servers/gb",
			"PORT=27015",
			"./start.sh", "-port", "27015",
		}, got)
	})

	t.Run("a value with spaces survives the shell tmux runs the session command through", func(t *testing.T) {
		got := shellquote.Join(withEnvPrefix(map[string]string{"HOSTNAME": "My Server"}, args)...)

		assert.Equal(t, `env -- 'HOSTNAME=My Server' ./start.sh -port 27015`, got)
	})
}
