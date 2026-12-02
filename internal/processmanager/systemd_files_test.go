//go:build linux

package processmanager

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/gameap/daemon/internal/app/components"
	"github.com/gameap/daemon/internal/app/domain"
	"github.com/gameap/daemon/pkg/logger"
	"github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// consoleTest is a SystemD of the system scope with a work directory, a state
// directory and a directory for its units of its own, and a server of the user
// the test runs as.
type consoleTest struct {
	pm         *SystemD
	executor   *unitStateExecutor
	server     *domain.Server
	consoleDir string
	legacyDir  string
}

func newConsoleTest(t *testing.T) *consoleTest {
	t.Helper()

	workDir := t.TempDir()

	cfg := makeConfigWithScope("")
	cfg.WorkPath = workDir
	cfg.StatePath = filepath.Join(t.TempDir(), "state")

	executor := &unitStateExecutor{activeStates: map[string]string{}}

	pm := NewSystemD(cfg, nil, executor)
	pm.servicesDir = t.TempDir()

	return &consoleTest{
		pm:         pm,
		executor:   executor,
		server:     newUnitTestServer(t, "servers/test", "env --help", nil),
		consoleDir: filepath.Join(cfg.StatePath, "systemd"),
		legacyDir:  filepath.Join(workDir, ".systemd-services"),
	}
}

// newConsoleTestOfUser is newConsoleTest with a server of the user username.
func newConsoleTestOfUser(t *testing.T, username string) *consoleTest {
	t.Helper()

	ct := newConsoleTest(t)
	ct.server = newUnitTestServerOfUser(username, "servers/test", "env --help", nil)

	return ct
}

func newUnitTestServer(t *testing.T, dir, startCommand string, vars map[string]string) *domain.Server {
	t.Helper()

	cur, err := user.Current()
	require.NoError(t, err)

	return newUnitTestServerOfUser(cur.Username, dir, startCommand, vars)
}

func newUnitTestServerOfUser(username, dir, startCommand string, vars map[string]string) *domain.Server {
	if vars == nil {
		vars = map[string]string{}
	}

	return domain.NewServer(
		1337, true, domain.ServerInstalled, false,
		"name",
		"759b875e-d910-11eb-aff7-d796d7fcf7ef",
		"759b875e",
		domain.Game{StartCode: "cstrike"},
		domain.GameMod{Name: "public"},
		"1.3.3.7", 1337, 1338, 1339, "paS$w0rD",
		dir,
		username,
		startCommand,
		"", "", "",
		true, time.Now(),
		vars, map[string]string{},
		time.Now(),
		0, 0,
	)
}

const (
	inStateDir = "state directory"
	inWorkDir  = "work directory"
)

var consolePlaces = []string{inStateDir, inWorkDir}

func (ct *consoleTest) dir(place string) string {
	if place == inStateDir {
		return ct.consoleDir
	}

	return ct.legacyDir
}

func (ct *consoleTest) path(dir, suffix string) string {
	return filepath.Join(dir, ct.server.XID()+suffix)
}

func (ct *consoleTest) uuidPath(dir, suffix string) string {
	return filepath.Join(dir, ct.server.UUID()+suffix)
}

func (ct *consoleTest) output() (string, error) {
	var out strings.Builder

	_, err := ct.pm.GetOutput(context.Background(), ct.server, &out)

	return out.String(), err
}

func (ct *consoleTest) assertNoUnitsWritten(t *testing.T) {
	t.Helper()

	entries, err := os.ReadDir(ct.pm.servicesDir)
	require.NoError(t, err)
	assert.Empty(t, entries)

	for _, command := range ct.executor.commands {
		assert.NotContains(t, command, "daemon-reload")
		assert.NotContains(t, command, "start")
	}
}

func writeConsoleTestFile(t *testing.T, path, content string) {
	t.Helper()

	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
}

// writeLegacyConsoleTestLog writes a log the way older daemons and systemd
// made the logs in the work directory: 0644, readable by its group and by
// everyone.
func writeLegacyConsoleTestLog(t *testing.T, path, content string) {
	t.Helper()

	writeConsoleTestFile(t, path, content)
	require.NoError(t, os.Chmod(path, 0o644))
}

// makeConsoleTestFIFO makes a FIFO the way systemd makes the one of
// ListenFIFO=: 0666, writable by its group and by everyone.
func makeConsoleTestFIFO(t *testing.T, path string) {
	t.Helper()

	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, unix.Mkfifo(path, 0o666))
	require.NoError(t, os.Chmod(path, 0o666))
}

func linkConsoleTestFile(t *testing.T, target, link string) {
	t.Helper()

	require.NoError(t, os.MkdirAll(filepath.Dir(link), 0o755))
	require.NoError(t, os.Symlink(target, link))
}

// ownedByAnotherUser makes path belong to a user other than root and the
// daemon: the file is given away when the test runs as root, and the daemon
// runs as another user otherwise.
func ownedByAnotherUser(t *testing.T, path string) {
	t.Helper()

	if os.Geteuid() == 0 {
		require.NoError(t, os.Lchown(path, 4242, 4242))

		return
	}

	setGeteuid(t, os.Geteuid()+1)
}

// ownedByUser makes path belong to u, a user nonRootUser returned, and not to
// the daemon: the file is given to u when the test runs as root, and the
// daemon runs as another user than the test, which is u, otherwise.
func ownedByUser(t *testing.T, path string, u *user.User) {
	t.Helper()

	if os.Geteuid() == 0 {
		uid, gid, err := userIDs(u.Uid, u.Gid)
		require.NoError(t, err)
		require.NoError(t, os.Lchown(path, int(uid), int(gid)))

		return
	}

	setGeteuid(t, os.Geteuid()+1)
}

func lookupNobody(t *testing.T) *user.User {
	t.Helper()

	nobody, err := user.Lookup("nobody")
	if err != nil {
		t.Skipf("no user nobody: %v", err)
	}

	return nobody
}

// within runs fn and fails the test unless it returns within a few seconds,
// as an open that waits for the other end of a FIFO would not.
func within(t *testing.T, fn func()) {
	t.Helper()

	done := make(chan struct{})

	go func() {
		defer close(done)
		fn()
	}()

	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the console file was waited for")
	}
}

// systemd opens the log of a unit as root on every start of the service, and
// creates its FIFO as root. Both used to be in the work directory, where the
// tenant of a game server could put a link in their place.
func TestSystemD_UnitsKeepTheConsoleInTheStateDirectory(t *testing.T) {
	ct := newConsoleTest(t)

	service, err := ct.pm.buildServiceConfig(ct.server)
	require.NoError(t, err)

	logFile := ct.path(ct.consoleDir, ".log")
	assert.Contains(t, service, "\nStandardOutput=append:"+logFile+"\n")
	assert.Contains(t, service, "\nStandardError=append:"+logFile+"\n")
	assert.NotContains(t, service, systemdFilesDir)

	socket, err := ct.pm.buildSocketConfig(ct.server)
	require.NoError(t, err)

	assert.Contains(t, socket, "\nListenFIFO="+ct.path(ct.consoleDir, ".stdin")+"\n")
	assert.NotContains(t, socket, systemdFilesDir)
}

// Under the user scope the daemon and its game servers are one user, and the
// console files stay where they were.
func TestSystemD_UserScopeKeepsTheConsoleInTheWorkDirectory(t *testing.T) {
	workDir := t.TempDir()
	cfg := makeConfigWithScope(scopeUser)
	cfg.WorkPath = workDir
	pm := NewSystemD(cfg, nil, nil)
	server := newUnitTestServer(t, "servers/test", "env --help", nil)

	service, err := pm.buildServiceConfig(server)
	require.NoError(t, err)

	logFile := workDir + "/" + systemdFilesDir + "/" + server.XID() + ".log"
	assert.Contains(t, service, "\nStandardOutput=append:"+logFile+"\n")

	socket, err := pm.buildSocketConfig(server)
	require.NoError(t, err)

	assert.Contains(t, socket, "\nListenFIFO="+workDir+"/"+systemdFilesDir+"/"+server.XID()+".stdin\n")
}

// systemd expands specifiers such as %h in paths and in User=, so a % in them
// is written as %%.
func TestSystemD_UnitsEscapeSpecifiers(t *testing.T) {
	ct := newConsoleTest(t)
	ct.pm.cfg.StatePath = filepath.Join(t.TempDir(), "100%h")
	server := newUnitTestServer(t, "servers/50%u", "env --help", nil)

	service, err := ct.pm.buildServiceConfig(server)
	require.NoError(t, err)

	escapedLog := strings.ReplaceAll(filepath.Join(ct.pm.cfg.StatePath, "systemd", server.XID()+".log"), "%", "%%")
	assert.Contains(t, service, "\nStandardOutput=append:"+escapedLog+"\n")
	assert.Contains(t, service, "\nWorkingDirectory="+filepath.Join(ct.pm.cfg.WorkPath, "servers", "50%%u")+"\n")

	socket, err := ct.pm.buildSocketConfig(server)
	require.NoError(t, err)

	escapedFIFO := strings.ReplaceAll(filepath.Join(ct.pm.cfg.StatePath, "systemd", server.XID()+".stdin"), "%", "%%")
	assert.Contains(t, socket, "\nListenFIFO="+escapedFIFO+"\n")
}

// systemd ends a line of a unit at a carriage return or a NUL as well as at a
// newline, so a value with one of them could add settings of its own to the
// unit, such as an ExecStartPre= that runs as root. A unit with a control
// character in a value is refused, and neither unit is written.
func TestSystemD_UnitWithAControlCharacterIsRefused(t *testing.T) {
	controls := map[string]string{
		"carriage return": "\r",
		"NUL":             "\x00",
		"escape":          "\x1b",
		"delete":          "\x7f",
		"vertical tab":    "\v",
		"next line":       "\u0085",
	}

	for name, c := range controls {
		t.Run(name+" in a variable", func(t *testing.T) {
			ct := newConsoleTest(t)
			server := newUnitTestServer(t, "servers/test", "env --help", map[string]string{
				"hostname": "My Server" + c + "ExecStartPre=+/bin/touch /tmp/pwned" + c + "#",
			})

			_, err := ct.pm.Start(context.Background(), server, io.Discard)

			require.ErrorIs(t, err, ErrUnitControlCharacter)
			assert.Contains(t, err.Error(), "variable HOSTNAME")
			ct.assertNoUnitsWritten(t)
		})

		t.Run(name+" in an argument", func(t *testing.T) {
			ct := newConsoleTest(t)
			server := newUnitTestServer(t, "servers/test", `env "--help`+c+`"`, nil)

			_, err := ct.pm.Start(context.Background(), server, io.Discard)

			require.ErrorIs(t, err, ErrUnitControlCharacter)
			assert.Contains(t, err.Error(), "argument 1 of ExecStart")
			ct.assertNoUnitsWritten(t)
		})

		t.Run(name+" in the server directory", func(t *testing.T) {
			ct := newConsoleTest(t)
			server := newUnitTestServer(t, "servers/a"+c+"b", "env --help", nil)

			_, err := ct.pm.Start(context.Background(), server, io.Discard)

			require.ErrorIs(t, err, ErrUnitControlCharacter)
			assert.Contains(t, err.Error(), "WorkingDirectory")
			ct.assertNoUnitsWritten(t)
		})
	}

	// Nothing in a path is read with escapes, so a newline or a tab in one
	// cannot be written either.
	for name, c := range map[string]string{"newline": "\n", "tab": "\t"} {
		t.Run(name+" in the server directory", func(t *testing.T) {
			ct := newConsoleTest(t)
			server := newUnitTestServer(t, "servers/a"+c+"b", "env --help", nil)

			_, err := ct.pm.buildServiceConfig(server)

			require.ErrorIs(t, err, ErrUnitControlCharacter)
			assert.Contains(t, err.Error(), "WorkingDirectory")
		})
	}

	t.Run("in the path of the FIFO", func(t *testing.T) {
		ct := newConsoleTest(t)
		ct.pm.cfg.StatePath = filepath.Join(t.TempDir(), "a\rb")

		err := ct.pm.makeSocket(context.Background(), ct.server)

		require.ErrorIs(t, err, ErrUnitControlCharacter)
		assert.Contains(t, err.Error(), "ListenFIFO")
		assert.NoFileExists(t, ct.pm.socketFile(ct.server))
	})
}

// A newline is written as \n in ExecStart= and Environment=, and a tab as \t in
// Environment=, which systemd reads back as the characters. A tab in an
// argument of ExecStart= is kept as it is, inside the double quotes of the
// argument.
func TestSystemD_UnitEscapesTabsAndNewlines(t *testing.T) {
	ct := newConsoleTest(t)
	server := newUnitTestServer(t, "servers/test", "env \"a\tb\" \"c\nd\"", map[string]string{
		"motd": "line 1\nline\t2",
	})

	service, err := ct.pm.buildServiceConfig(server)
	require.NoError(t, err)

	assert.Contains(t, service, `Environment="MOTD=line 1\nline\t2"`+"\n")
	assert.Contains(t, service, " \"a\tb\" \"c\\nd\"\n")
}

func TestCheckUnitValue(t *testing.T) {
	require.NoError(t, checkUnitValue("field", `a value with spaces, "quotes", ';' and 100%`, ""))
	require.NoError(t, checkUnitValue("field", "a\tb\nc", escapedControlChars))

	err := checkUnitValue("WorkingDirectory", "/srv/a\tb", "")
	require.ErrorIs(t, err, ErrUnitControlCharacter)
	assert.Equal(t, "WorkingDirectory contains U+0009: "+ErrUnitControlCharacter.Error(), err.Error())

	err = checkUnitValue("variable X", "a\rb", escapedControlChars)
	require.ErrorIs(t, err, ErrUnitControlCharacter)
	assert.Contains(t, err.Error(), "variable X contains U+000D")
}

// The console log is read from the state directory, and from the work
// directory while a unit an older daemon wrote still appends to it there.
func TestSystemD_ConsoleLogIsReadFromTheStateDirectoryFirst(t *testing.T) {
	ct := newConsoleTest(t)

	_, err := ct.output()
	require.ErrorIs(t, err, fs.ErrNotExist)

	writeLegacyConsoleTestLog(t, ct.uuidPath(ct.legacyDir, ".log"), "output of a unit named after the UUID")

	out, err := ct.output()
	require.NoError(t, err)
	assert.Equal(t, "output of a unit named after the UUID", out)

	writeLegacyConsoleTestLog(t, ct.path(ct.legacyDir, ".log"), "old output")

	out, err = ct.output()
	require.NoError(t, err)
	assert.Equal(t, "old output", out)

	writeConsoleTestFile(t, ct.path(ct.consoleDir, ".log"), "new output")

	out, err = ct.output()
	require.NoError(t, err)
	assert.Equal(t, "new output", out)
}

// consoleTestWriter is an io.Writer that calls a function of the test.
type consoleTestWriter func(p []byte) (int, error)

func (w consoleTestWriter) Write(p []byte) (int, error) {
	return w(p)
}

// The game server can make its log grow while the daemon reads it, through
// the descriptors systemd gave it, the moment the daemon opens the log. The
// console log is the end of the log as it was when the read began, its last
// outputSizeLimit bytes at most, however much the log grows.
func TestSystemD_ConsoleLogThatGrowsWhileItIsReadIsReadAsItWas(t *testing.T) {
	var long strings.Builder
	for i := 0; long.Len() < 2*outputSizeLimit; i++ {
		fmt.Fprintf(&long, "line %d\n", i)
	}

	cases := []struct {
		name    string
		content string
		want    string
	}{
		{
			name:    "a log longer than what is read of it",
			content: long.String(),
			want:    long.String()[long.Len()-outputSizeLimit:],
		},
		{
			name:    "a log shorter than what is read of it",
			content: "the last line\n",
			want:    "the last line\n",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ct := newConsoleTest(t)
			logPath := ct.path(ct.consoleDir, ".log")
			writeConsoleTestFile(t, logPath, tc.content)

			var (
				got     strings.Builder
				written int
			)

			out := consoleTestWriter(func(p []byte) (int, error) {
				if written == 0 {
					info, err := os.Stat(logPath)
					require.NoError(t, err)
					require.NoError(t, os.Truncate(logPath, info.Size()+1<<30))
				}

				written += len(p)

				if room := len(tc.want) + 64 - got.Len(); room > 0 {
					got.Write(p[:min(room, len(p))])
				}

				return len(p), nil
			})

			_, err := ct.pm.GetOutput(context.Background(), ct.server, out)
			require.NoError(t, err)

			assert.Equal(t, len(tc.want), written, "bytes read from the log")
			assert.Equal(t, tc.want, got.String())
		})
	}
}

// A link in place of a console file used to be followed: the console read any
// file of the host back, and wrote what a tenant typed into any file.
func TestSystemD_ConsoleFileThatIsALinkIsRefused(t *testing.T) {
	for _, place := range consolePlaces {
		t.Run("log in the "+place, func(t *testing.T) {
			ct := newConsoleTest(t)
			secret := filepath.Join(t.TempDir(), "shadow")
			writeConsoleTestFile(t, secret, "root's secret")
			linkConsoleTestFile(t, secret, ct.path(ct.dir(place), ".log"))

			out, err := ct.output()

			require.ErrorIs(t, err, ErrConsoleFileRefused)
			assert.Contains(t, err.Error(), "symbolic link")
			assert.Empty(t, out)
		})

		t.Run("input in the "+place, func(t *testing.T) {
			ct := newConsoleTest(t)
			target := filepath.Join(t.TempDir(), "authorized_keys")
			writeConsoleTestFile(t, target, "")
			linkConsoleTestFile(t, target, ct.path(ct.dir(place), ".stdin"))

			_, err := ct.pm.SendInput(context.Background(), "ssh-ed25519 AAAA tenant", ct.server, io.Discard)

			require.ErrorIs(t, err, ErrConsoleFileRefused)

			content, readErr := os.ReadFile(target)
			require.NoError(t, readErr)
			assert.Empty(t, content)
		})
	}

	t.Run("the directory of older daemons linked out of the work directory", func(t *testing.T) {
		ct := newConsoleTest(t)
		outside := t.TempDir()
		writeConsoleTestFile(t, filepath.Join(outside, ct.server.XID()+".log"), "root's secret")
		linkConsoleTestFile(t, outside, ct.legacyDir)

		out, err := ct.output()

		require.Error(t, err)
		assert.Empty(t, out)
	})
}

func TestSystemD_ConsoleFileOfTheWrongTypeIsRefused(t *testing.T) {
	for _, place := range consolePlaces {
		// The open of a FIFO for reading used to wait for a writer, and a
		// FIFO in place of the log hung every reader of the console.
		t.Run("a FIFO in place of the log in the "+place, func(t *testing.T) {
			ct := newConsoleTest(t)
			makeConsoleTestFIFO(t, ct.path(ct.dir(place), ".log"))

			var err error

			within(t, func() { _, err = ct.output() })

			require.ErrorIs(t, err, ErrConsoleFileRefused)
			assert.Contains(t, err.Error(), "not a regular file")
		})

		t.Run("a directory in place of the log in the "+place, func(t *testing.T) {
			ct := newConsoleTest(t)
			require.NoError(t, os.MkdirAll(ct.path(ct.dir(place), ".log"), 0o755))

			_, err := ct.output()

			require.ErrorIs(t, err, ErrConsoleFileRefused)
		})

		t.Run("a regular file in place of the input in the "+place, func(t *testing.T) {
			ct := newConsoleTest(t)
			path := ct.path(ct.dir(place), ".stdin")
			writeConsoleTestFile(t, path, "")

			_, err := ct.pm.SendInput(context.Background(), "quit", ct.server, io.Discard)

			require.ErrorIs(t, err, ErrConsoleFileRefused)
			assert.Contains(t, err.Error(), "not a FIFO")

			content, readErr := os.ReadFile(path)
			require.NoError(t, readErr)
			assert.Empty(t, content)
		})
	}
}

// The directory older daemons kept the console files in lies in the work
// directory, where a tenant can put anything in its place. A FIFO there, or a
// link to one, was opened the way that waits for a writer: every start of a
// stopped server on the node hung, holding the lock of its server, and so did
// every console call that looked there, each holding a thread of the daemon.
// Anything but a directory there is no directory of console files.
func TestSystemD_LegacyConsoleDirThatIsNotADirectory(t *testing.T) {
	plants := map[string]func(t *testing.T, legacyDir string){
		"a FIFO": func(t *testing.T, legacyDir string) {
			t.Helper()
			makeConsoleTestFIFO(t, legacyDir)
		},
		"a link to a FIFO in the work directory": func(t *testing.T, legacyDir string) {
			t.Helper()
			makeConsoleTestFIFO(t, filepath.Join(filepath.Dir(legacyDir), "fifo"))
			linkConsoleTestFile(t, "fifo", legacyDir)
		},
		"a regular file": func(t *testing.T, legacyDir string) {
			t.Helper()
			writeConsoleTestFile(t, legacyDir, "")
		},
	}

	for name, plant := range plants {
		t.Run(name, func(t *testing.T) {
			// A case that waits does so until within gives up, so the cases
			// run side by side.
			t.Parallel()

			newTest := func(t *testing.T) *consoleTest {
				t.Helper()

				ct := newConsoleTest(t)
				plant(t, ct.legacyDir)

				return ct
			}

			t.Run("start of a stopped server", func(t *testing.T) {
				t.Parallel()

				ct := newTest(t)

				var (
					result domain.Result
					err    error
				)

				within(t, func() { result, err = ct.pm.Start(context.Background(), ct.server, io.Discard) })

				require.NoError(t, err)
				assert.Equal(t, domain.SuccessResult, result)
				assert.FileExists(t, ct.path(ct.consoleDir, ".log"))
				assert.Contains(t, ct.executor.commands, "systemctl start "+ct.pm.serviceName(ct.server))
			})

			t.Run("reset of the input", func(t *testing.T) {
				t.Parallel()

				ct := newTest(t)

				var err error

				within(t, func() { err = ct.pm.resetStdin(context.Background(), ct.server, io.Discard) })

				require.NoError(t, err)
			})

			t.Run("output with no log in the state directory", func(t *testing.T) {
				t.Parallel()

				ct := newTest(t)

				var err error

				within(t, func() { _, err = ct.output() })

				require.ErrorIs(t, err, fs.ErrNotExist)
			})

			t.Run("input with no FIFO in the state directory", func(t *testing.T) {
				t.Parallel()

				ct := newTest(t)

				var err error

				within(t, func() { _, err = ct.pm.SendInput(context.Background(), "status", ct.server, io.Discard) })

				require.ErrorIs(t, err, fs.ErrNotExist)
			})

			t.Run("input of a stopped server", func(t *testing.T) {
				t.Parallel()

				ct := newTest(t)
				makeConsoleTestFIFO(t, ct.path(ct.consoleDir, ".stdin"))

				var err error

				within(t, func() { _, err = ct.pm.SendInput(context.Background(), "status", ct.server, io.Discard) })

				require.ErrorIs(t, err, ErrServiceNotRunning)
			})

			t.Run("attach to a running server with no log in the state directory", func(t *testing.T) {
				t.Parallel()

				ct := newTest(t)
				ct.executor.activeStates[ct.pm.serviceName(ct.server)] = "active"

				var err error

				within(t, func() {
					err = ct.pm.Attach(context.Background(), ct.server, strings.NewReader(""), io.Discard)
				})

				require.ErrorIs(t, err, fs.ErrNotExist)
			})
		})
	}
}

// A hard link is a name of its own for a file, and through it the console
// would read or write a file of somebody else.
func TestSystemD_ConsoleFileWithAnotherNameIsRefused(t *testing.T) {
	for _, place := range consolePlaces {
		t.Run(place, func(t *testing.T) {
			ct := newConsoleTest(t)
			dir := ct.dir(place)
			other := filepath.Join(filepath.Dir(dir), "other")
			writeConsoleTestFile(t, other, "root's secret")
			require.NoError(t, os.MkdirAll(dir, 0o755))
			require.NoError(t, os.Link(other, ct.path(dir, ".log")))

			out, err := ct.output()

			require.ErrorIs(t, err, ErrConsoleFileRefused)
			assert.Contains(t, err.Error(), "has 2 names")
			assert.Empty(t, out)
		})
	}
}

// systemd makes the console files as root, and the daemon makes the log as
// itself and gives it to the user the game server runs as, nobody here. A file
// of anybody else was put there by someone else.
func TestSystemD_ConsoleFileOfAnotherUserIsRefused(t *testing.T) {
	nobody := lookupNobody(t)

	for _, place := range consolePlaces {
		t.Run(place, func(t *testing.T) {
			ct := newConsoleTestOfUser(t, nobody.Username)
			path := ct.path(ct.dir(place), ".log")
			writeConsoleTestFile(t, path, "output of the tenant")
			ownedByAnotherUser(t, path)

			out, err := ct.output()

			require.ErrorIs(t, err, ErrConsoleFileRefused)
			assert.Contains(t, err.Error(), "owned by uid")
			assert.Empty(t, out)
		})
	}
}

// A console file in the work directory is used only if it is as open as the
// ones older daemons and systemd made there: a log that its group and everyone
// else may read, an input that its group and everyone else may write to. Linux
// checks a user of the group of a file against the permissions of the group
// alone, so a file the others may read can still be one its group may not. In
// the state directory, where nobody but root puts anything, the daemon makes
// the log 0600.
func TestSystemD_ConsoleFileInTheWorkDirectoryHasToBeOpenToEveryone(t *testing.T) {
	logs := []struct {
		place string
		perm  os.FileMode
		used  bool
	}{
		{place: inWorkDir, perm: 0o644, used: true},
		{place: inWorkDir, perm: 0o444, used: true},
		{place: inWorkDir, perm: 0o604, used: false},
		{place: inWorkDir, perm: 0o640, used: false},
		{place: inWorkDir, perm: 0o600, used: false},
		{place: inStateDir, perm: 0o600, used: true},
	}

	for _, tc := range logs {
		t.Run(fmt.Sprintf("log %#o in the %s", tc.perm, tc.place), func(t *testing.T) {
			ct := newConsoleTest(t)
			path := ct.path(ct.dir(tc.place), ".log")
			writeConsoleTestFile(t, path, "output of the game server")
			require.NoError(t, os.Chmod(path, tc.perm))

			out, err := ct.output()

			if tc.used {
				require.NoError(t, err)
				assert.Equal(t, "output of the game server", out)

				return
			}

			require.ErrorIs(t, err, ErrConsoleFileRefused)
			assert.Contains(t, err.Error(), path+" is not readable by its group and by everyone")
			assert.Empty(t, out)
		})
	}

	inputs := []struct {
		place string
		perm  os.FileMode
		used  bool
	}{
		{place: inWorkDir, perm: 0o666, used: true},
		{place: inWorkDir, perm: 0o622, used: true},
		{place: inWorkDir, perm: 0o602, used: false},
		{place: inWorkDir, perm: 0o660, used: false},
		{place: inWorkDir, perm: 0o600, used: false},
		{place: inStateDir, perm: 0o600, used: true},
	}

	for _, tc := range inputs {
		t.Run(fmt.Sprintf("input %#o in the %s", tc.perm, tc.place), func(t *testing.T) {
			ct := newConsoleTest(t)
			path := ct.path(ct.dir(tc.place), ".stdin")
			makeConsoleTestFIFO(t, path)
			require.NoError(t, os.Chmod(path, tc.perm))

			reader, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
			require.NoError(t, err)

			defer func() { _ = reader.Close() }()

			_, err = ct.pm.SendInput(context.Background(), "say hello", ct.server, io.Discard)

			if tc.used {
				require.NoError(t, err)
				assert.Equal(t, "say hello\n", readConsoleTestFIFO(t, reader))

				return
			}

			require.ErrorIs(t, err, ErrConsoleFileRefused)
			assert.Contains(t, err.Error(), path+" is not writable by its group and by everyone")
			assert.Empty(t, readConsoleTestFIFO(t, reader))
		})
	}
}

// The permissions do not show an access control list, which can refuse a
// user what they allow, so a console file in the work directory that has one
// is refused. Older daemons and systemd made none there.
func TestSystemD_ConsoleFileInTheWorkDirectoryWithAnAccessControlListIsRefused(t *testing.T) {
	// The tenant, user 4242, may neither read the log nor write to the input,
	// whatever the permissions of the group and the others say.
	refuseTenant := func(t *testing.T, path string, perm uint16) {
		t.Helper()

		acl := posixACLTestXattr(
			[3]uint32{aclUserObj, 6, aclUndefinedID},
			[3]uint32{aclUser, 0, 4242},
			[3]uint32{aclGroupObj, uint32(perm), aclUndefinedID},
			[3]uint32{aclMask, uint32(perm), aclUndefinedID},
			[3]uint32{aclOther, uint32(perm), aclUndefinedID},
		)

		err := unix.Lsetxattr(path, accessACLAttr, acl, 0)
		if errors.Is(err, unix.EOPNOTSUPP) {
			t.Skipf("the file system of %s keeps no access control lists", path)
		}

		require.NoError(t, err)
	}

	for _, place := range consolePlaces {
		t.Run("log in the "+place, func(t *testing.T) {
			ct := newConsoleTest(t)
			path := ct.path(ct.dir(place), ".log")
			writeLegacyConsoleTestLog(t, path, "output of the game server")
			refuseTenant(t, path, 4)

			info, err := os.Stat(path)
			require.NoError(t, err)
			require.Equal(t, os.FileMode(0o644), info.Mode().Perm(), "the permissions show nothing of the list")

			out, err := ct.output()

			if place == inStateDir {
				require.NoError(t, err)
				assert.Equal(t, "output of the game server", out)

				return
			}

			require.ErrorIs(t, err, ErrConsoleFileRefused)
			assert.Contains(t, err.Error(), path+" has an access control list")
			assert.Empty(t, out)
		})

		t.Run("input in the "+place, func(t *testing.T) {
			ct := newConsoleTest(t)
			path := ct.path(ct.dir(place), ".stdin")
			makeConsoleTestFIFO(t, path)
			refuseTenant(t, path, 6)

			reader, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
			require.NoError(t, err)

			defer func() { _ = reader.Close() }()

			_, err = ct.pm.SendInput(context.Background(), "say hello", ct.server, io.Discard)

			if place == inStateDir {
				require.NoError(t, err)
				assert.Equal(t, "say hello\n", readConsoleTestFIFO(t, reader))

				return
			}

			require.ErrorIs(t, err, ErrConsoleFileRefused)
			assert.Contains(t, err.Error(), path+" has an access control list")
			assert.Empty(t, readConsoleTestFIFO(t, reader))
		})
	}
}

// The tags of the entries of an access control list, and the id of the
// entries that name nobody, as Linux keeps them in system.posix_acl_access.
const (
	aclUserObj     = 0x01
	aclUser        = 0x02
	aclGroupObj    = 0x04
	aclMask        = 0x10
	aclOther       = 0x20
	aclUndefinedID = 0xffffffff
)

// posixACLTestXattr encodes an access control list of entries {tag,
// permissions, id}, in the order Linux wants them, as the value of
// system.posix_acl_access.
func posixACLTestXattr(entries ...[3]uint32) []byte {
	value := binary.LittleEndian.AppendUint32(nil, 2)

	for _, entry := range entries {
		value = binary.LittleEndian.AppendUint16(value, uint16(entry[0]))
		value = binary.LittleEndian.AppendUint16(value, uint16(entry[1]))
		value = binary.LittleEndian.AppendUint32(value, entry[2])
	}

	return value
}

// The tenant may own the directory older daemons kept the console files in, and
// give a file of root a name there, which the console refuses while the file
// has another name. Once root renames a new file over that other name, as
// passwd does with /etc/shadow, or removes it, as log rotation does with an old
// log, the name of the tenant is the only one: a file of root with one name, as
// the log of an older unit is. The console read it back to the panel, and wrote
// what the panel sends into such a FIFO a process of root still reads.
func TestSystemD_FileOfRootLeftWithTheNameOfTheTenantAloneIsRefused(t *testing.T) {
	dropOtherName := map[string]func(t *testing.T, path string){
		"a new file renamed over its other name": func(t *testing.T, path string) {
			t.Helper()
			writeConsoleTestFile(t, path+".new", "root:$6$new-hash:20000:0:99999:7:::\n")
			require.NoError(t, os.Rename(path+".new", path))
		},
		"its other name removed": func(t *testing.T, path string) {
			t.Helper()
			require.NoError(t, os.Remove(path))
		},
	}

	for name, drop := range dropOtherName {
		t.Run("log, "+name, func(t *testing.T) {
			ct := newConsoleTest(t)
			ct.executor.activeStates[ct.pm.serviceName(ct.server)] = "active"
			shadow := filepath.Join(t.TempDir(), "shadow")
			writeConsoleTestFile(t, shadow, "root:$6$old-hash:20000:0:99999:7:::\n")
			require.NoError(t, os.MkdirAll(ct.legacyDir, 0o755))
			require.NoError(t, os.Link(shadow, ct.path(ct.legacyDir, ".log")))

			_, err := ct.output()
			require.ErrorIs(t, err, ErrConsoleFileRefused)
			require.Contains(t, err.Error(), "has 2 names")

			drop(t, shadow)

			_, st := statOwner(t, ct.path(ct.legacyDir, ".log"))
			require.EqualValues(t, 1, st.Nlink, "the name of the tenant is the only one")

			out, err := ct.output()

			assert.Empty(t, out, "the console read the file of root back")
			require.ErrorIs(t, err, ErrConsoleFileRefused)
			assert.Contains(t, err.Error(), "is not readable by its group and by everyone")

			var attached strings.Builder

			err = ct.pm.Attach(context.Background(), ct.server, strings.NewReader(""), &attached)

			require.ErrorIs(t, err, ErrConsoleFileRefused)
			assert.Empty(t, attached.String())
		})
	}

	t.Run("input, a new FIFO renamed over its other name", func(t *testing.T) {
		ct := newConsoleTest(t)
		control := filepath.Join(t.TempDir(), "control")
		makeConsoleTestFIFO(t, control)
		require.NoError(t, os.Chmod(control, 0o600))

		// The process of root that reads the FIFO, and goes on reading it once a
		// new one has taken its name.
		reader, err := os.OpenFile(control, os.O_RDONLY|syscall.O_NONBLOCK, 0)
		require.NoError(t, err)

		defer func() { _ = reader.Close() }()

		require.NoError(t, os.MkdirAll(ct.legacyDir, 0o755))
		require.NoError(t, os.Link(control, ct.path(ct.legacyDir, ".stdin")))

		_, err = ct.pm.SendInput(context.Background(), "quit", ct.server, io.Discard)
		require.ErrorIs(t, err, ErrConsoleFileRefused)
		require.Contains(t, err.Error(), "has 2 names")

		require.NoError(t, unix.Mkfifo(control+".new", 0o600))
		require.NoError(t, os.Rename(control+".new", control))

		_, err = ct.pm.SendInput(context.Background(), "quit", ct.server, io.Discard)

		assert.Empty(t, readConsoleTestFIFO(t, reader), "the console wrote to the FIFO of root")
		require.ErrorIs(t, err, ErrConsoleFileRefused)
		assert.Contains(t, err.Error(), "is not writable by its group and by everyone")
	})
}

// readConsoleTestFIFO returns what was written to the FIFO reader reads, once
// every writer has closed it.
func readConsoleTestFIFO(t *testing.T, reader *os.File) string {
	t.Helper()

	var (
		content []byte
		err     error
	)

	within(t, func() { content, err = io.ReadAll(reader) })
	require.NoError(t, err)

	return string(content)
}

// The input used to be opened the way that waits for a reader of the FIFO: a
// command sent while no socket listened on it hung forever.
func TestSystemD_InputThatNothingReadsFailsAtOnce(t *testing.T) {
	ct := newConsoleTest(t)
	makeConsoleTestFIFO(t, ct.path(ct.consoleDir, ".stdin"))

	var err error

	within(t, func() {
		_, err = ct.pm.SendInput(context.Background(), "status", ct.server, io.Discard)
	})

	require.ErrorIs(t, err, ErrServiceNotRunning)
}

func TestSystemD_InputReachesTheGameServer(t *testing.T) {
	for _, place := range consolePlaces {
		t.Run(place, func(t *testing.T) {
			ct := newConsoleTest(t)
			path := ct.path(ct.dir(place), ".stdin")
			makeConsoleTestFIFO(t, path)

			reader, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
			require.NoError(t, err)

			defer func() { _ = reader.Close() }()

			_, err = ct.pm.SendInput(context.Background(), "say hello", ct.server, io.Discard)
			require.NoError(t, err)

			buf := make([]byte, 64)
			n, err := reader.Read(buf)
			require.NoError(t, err)
			assert.Equal(t, "say hello\n", string(buf[:n]))
		})
	}
}

// A FIFO in the state directory that nothing reads is left from a stopped
// socket, and the socket an older daemon wrote may still listen in the work
// directory.
func TestSystemD_InputFallsBackToTheFIFOThatIsListenedOn(t *testing.T) {
	ct := newConsoleTest(t)
	makeConsoleTestFIFO(t, ct.path(ct.consoleDir, ".stdin"))

	legacy := ct.path(ct.legacyDir, ".stdin")
	makeConsoleTestFIFO(t, legacy)

	reader, err := os.OpenFile(legacy, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	require.NoError(t, err)

	defer func() { _ = reader.Close() }()

	_, err = ct.pm.SendInput(context.Background(), "say hello", ct.server, io.Discard)
	require.NoError(t, err)

	buf := make([]byte, 64)
	n, err := reader.Read(buf)
	require.NoError(t, err)
	assert.Equal(t, "say hello\n", string(buf[:n]))
}

func TestSystemD_ResetLog(t *testing.T) {
	t.Run("the log is made in the state directory and the ones of older units go", func(t *testing.T) {
		ct := newConsoleTest(t)
		writeConsoleTestFile(t, ct.path(ct.legacyDir, ".log"), "old")
		writeConsoleTestFile(t, ct.uuidPath(ct.legacyDir, ".log"), "older")
		writeConsoleTestFile(t, ct.uuidPath(ct.consoleDir, ".log"), "moved")

		require.NoError(t, ct.pm.resetLog(context.Background(), ct.server))

		info, err := os.Stat(ct.path(ct.consoleDir, ".log"))
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
		assert.Zero(t, info.Size())

		dirInfo, err := os.Stat(ct.consoleDir)
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o700), dirInfo.Mode().Perm())

		assert.NoFileExists(t, ct.path(ct.legacyDir, ".log"))
		assert.NoFileExists(t, ct.uuidPath(ct.legacyDir, ".log"))
		assert.NoFileExists(t, ct.uuidPath(ct.consoleDir, ".log"))
	})

	// systemd makes a missing log with the permissions 0644, and whatever the
	// user of the log did to it stays with the old file.
	t.Run("the log of the previous run is replaced with a new, empty one of mode 0600", func(t *testing.T) {
		ct := newConsoleTest(t)
		logPath := ct.path(ct.consoleDir, ".log")
		writeConsoleTestFile(t, logPath, "previous run")
		require.NoError(t, os.Chmod(logPath, 0o644))
		old := openConsoleTestFile(t, logPath)

		require.NoError(t, ct.pm.resetLog(context.Background(), ct.server))

		info, err := os.Stat(logPath)
		require.NoError(t, err)
		assert.Zero(t, info.Size())
		assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
		assertAnotherFile(t, old, info)
		assertFileContent(t, old, "previous run")
	})

	// The user the log was given to can take a lease on it, and an open of
	// the log for writing then failed with EWOULDBLOCK for as long as that
	// user kept taking it again: the server could not be started.
	t.Run("a lease on the log of the previous run does not hold the start", func(t *testing.T) {
		ct := newConsoleTest(t)
		logPath := ct.path(ct.consoleDir, ".log")
		writeConsoleTestFile(t, logPath, "previous run")
		leased := takeReadLease(t, logPath)

		require.NoError(t, ct.pm.resetLog(context.Background(), ct.server))

		info, err := os.Stat(logPath)
		require.NoError(t, err)
		assert.Zero(t, info.Size())
		assertAnotherFile(t, leased, info)
		assert.Equal(t, unix.F_RDLCK, leaseOf(t, leased), "the old log was opened for writing")
	})

	// The service keeps the log it was started with, and a log made in the
	// state directory now would hide it from the console.
	t.Run("the log of a running server is left alone", func(t *testing.T) {
		ct := newConsoleTest(t)
		ct.executor.activeStates[ct.pm.serviceName(ct.server)] = "active"
		writeLegacyConsoleTestLog(t, ct.path(ct.legacyDir, ".log"), "running")

		require.NoError(t, ct.pm.resetLog(context.Background(), ct.server))

		out, err := ct.output()
		require.NoError(t, err)
		assert.Equal(t, "running", out)
		assert.NoFileExists(t, ct.path(ct.consoleDir, ".log"))
	})

	t.Run("a link in place of the log is not followed", func(t *testing.T) {
		ct := newConsoleTest(t)
		target := filepath.Join(t.TempDir(), "passwd")
		writeConsoleTestFile(t, target, "keep me")
		linkConsoleTestFile(t, target, ct.path(ct.consoleDir, ".log"))

		err := ct.pm.resetLog(context.Background(), ct.server)

		require.ErrorIs(t, err, ErrConsoleFileRefused)

		content, readErr := os.ReadFile(target)
		require.NoError(t, readErr)
		assert.Equal(t, "keep me", string(content))
	})

	// The user the log is given to can give it a name of its own, through
	// /proc/self/fd of its game server, and the console refuses a log with
	// another name.
	t.Run("a log with another name is made anew, and the other name keeps the old one", func(t *testing.T) {
		ct := newConsoleTest(t)
		logPath := ct.path(ct.consoleDir, ".log")
		writeConsoleTestFile(t, logPath, "previous run")
		other := filepath.Join(ct.pm.cfg.StatePath, "kept by the tenant")
		require.NoError(t, os.Link(logPath, other))

		require.NoError(t, ct.pm.resetLog(context.Background(), ct.server))

		info, err := os.Stat(logPath)
		require.NoError(t, err)
		assert.Zero(t, info.Size())
		assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())

		otherInfo, err := os.Stat(other)
		require.NoError(t, err)
		assert.False(t, os.SameFile(info, otherInfo))

		content, err := os.ReadFile(other)
		require.NoError(t, err)
		assert.Equal(t, "previous run", string(content))

		out, err := ct.output()
		require.NoError(t, err)
		assert.Empty(t, out)
	})

	// Only a regular file is replaced: nobody but root can put anything into
	// the directory, so anything else there is left for a look at it. It is
	// not opened either, and a FIFO that nothing reads holds nothing up.
	t.Run("a FIFO in place of the log is refused, not replaced", func(t *testing.T) {
		ct := newConsoleTest(t)
		logPath := ct.path(ct.consoleDir, ".log")
		makeConsoleTestFIFO(t, logPath)

		var err error

		within(t, func() { err = ct.pm.resetLog(context.Background(), ct.server) })

		require.ErrorIs(t, err, ErrConsoleFileRefused)
		assert.Contains(t, err.Error(), "not a regular file")

		info, err := os.Lstat(logPath)
		require.NoError(t, err)
		assert.Equal(t, fs.ModeNamedPipe, info.Mode().Type())
	})
}

func openConsoleTestFile(t *testing.T, path string) *os.File {
	t.Helper()

	f, err := os.Open(path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = f.Close() })

	return f
}

// takeReadLease takes a read lease on the file at path, as its owner and root
// can, and returns the file it is held through.
func takeReadLease(t *testing.T, path string) *os.File {
	t.Helper()

	f := openConsoleTestFile(t, path)

	_, err := unix.FcntlInt(f.Fd(), unix.F_SETLEASE, unix.F_RDLCK)
	require.NoError(t, err, "F_SETLEASE F_RDLCK on %s", path)

	return f
}

// leaseOf returns the lease held through f: F_UNLCK once an open for writing
// has broken a read lease.
func leaseOf(t *testing.T, f *os.File) int {
	t.Helper()

	lease, err := unix.FcntlInt(f.Fd(), unix.F_GETLEASE, 0)
	require.NoError(t, err)

	return lease
}

// assertAnotherFile asserts that info, of the log as it is now, is not the
// file old is.
func assertAnotherFile(t *testing.T, old *os.File, info os.FileInfo) {
	t.Helper()

	oldInfo, err := old.Stat()
	require.NoError(t, err)
	assert.False(t, os.SameFile(oldInfo, info), "the log has to be a new file")
}

func assertFileContent(t *testing.T, f *os.File, want string) {
	t.Helper()

	content, err := io.ReadAll(io.NewSectionReader(f, 0, 1<<20))
	require.NoError(t, err)
	assert.Equal(t, want, string(content))
}

// A game server reopens its output through /dev/stdout and /dev/stderr, which
// lead to the log systemd opened for it as root, and the reopen is checked
// against the log itself: a log of root's alone refused it. A daemon that runs
// as root gives the log to the user the unit runs the game server as whenever
// it makes the log ready for a start, through its descriptor.
func TestSystemD_ResetLogGivesTheLogToTheUserOfTheServer(t *testing.T) {
	serverUser := nonRootUser(t)
	uid, gid, err := userIDs(serverUser.Uid, serverUser.Gid)
	require.NoError(t, err)

	t.Run("a daemon that runs as root gives it away", func(t *testing.T) {
		setGeteuid(t, 0)
		calls := recordChownFile(t, nil)
		ct := newConsoleTestOfUser(t, serverUser.Username)

		require.NoError(t, ct.pm.resetLog(context.Background(), ct.server))

		want := []chownCall{{path: ct.path(ct.consoleDir, ".log"), uid: int(uid), gid: int(gid)}}
		assert.Equal(t, want, *calls)
	})

	t.Run("a daemon that does not run as root keeps it", func(t *testing.T) {
		setGeteuid(t, 1000)
		calls := recordChownFile(t, nil)
		ct := newConsoleTestOfUser(t, serverUser.Username)

		require.NoError(t, ct.pm.resetLog(context.Background(), ct.server))

		assert.Empty(t, *calls)
	})

	// The restart the panel sends goes through Restart, and a server that is
	// only ever restarted got the log systemd made, root's alone.
	t.Run("a restart gives the new log away as well", func(t *testing.T) {
		setGeteuid(t, 0)
		calls := recordChownFile(t, nil)
		ct := newConsoleTestOfUser(t, serverUser.Username)
		ct.executor.activeStates[ct.pm.serviceName(ct.server)] = "active"

		result, err := ct.pm.Restart(context.Background(), ct.server, io.Discard)

		require.NoError(t, err)
		assert.Equal(t, domain.SuccessResult, result)

		want := []chownCall{{path: ct.path(ct.consoleDir, ".log"), uid: int(uid), gid: int(gid)}}
		assert.Equal(t, want, *calls)
	})

	t.Run("a log that cannot be given away stays as it is, and the server starts", func(t *testing.T) {
		setGeteuid(t, 0)
		calls := recordChownFile(t, errTestChown)
		ct := newConsoleTestOfUser(t, serverUser.Username)
		log, hook := logtest.NewNullLogger()

		result, err := ct.pm.Start(logger.WithLogger(context.Background(), log), ct.server, io.Discard)

		require.NoError(t, err)
		assert.Equal(t, domain.SuccessResult, result)
		assert.Len(t, *calls, 1)
		assert.FileExists(t, ct.path(ct.consoleDir, ".log"))

		require.Len(t, hook.AllEntries(), 1)
		entry := hook.LastEntry()
		assert.Equal(t, logrus.WarnLevel, entry.Level)
		assert.Contains(t, entry.Message, "cannot reopen /dev/stdout")

		logged, ok := entry.Data[logrus.ErrorKey].(error)
		require.True(t, ok)
		assert.ErrorIs(t, logged, errTestChown)
	})
}

// The log in the state directory belongs to the user of the game server once
// the daemon gave it away, and the console reads it. Nothing else of that user
// is used: neither a log in the work directory, where the user could have put
// it, nor the input, which systemd makes as root.
func TestSystemD_ConsoleFilesOfTheUserOfTheServer(t *testing.T) {
	serverUser := nonRootUser(t)

	t.Run("the log in the state directory is read", func(t *testing.T) {
		ct := newConsoleTestOfUser(t, serverUser.Username)
		logPath := ct.path(ct.consoleDir, ".log")
		writeConsoleTestFile(t, logPath, "output of the game server")
		ownedByUser(t, logPath, serverUser)

		out, err := ct.output()

		require.NoError(t, err)
		assert.Equal(t, "output of the game server", out)
	})

	t.Run("a log in the work directory is refused", func(t *testing.T) {
		ct := newConsoleTestOfUser(t, serverUser.Username)
		logPath := ct.path(ct.legacyDir, ".log")
		writeConsoleTestFile(t, logPath, "output of the tenant")
		ownedByUser(t, logPath, serverUser)

		out, err := ct.output()

		require.ErrorIs(t, err, ErrConsoleFileRefused)
		assert.Contains(t, err.Error(), "owned by uid "+serverUser.Uid)
		assert.Empty(t, out)
	})

	t.Run("the input in the state directory is refused", func(t *testing.T) {
		ct := newConsoleTestOfUser(t, serverUser.Username)
		fifo := ct.path(ct.consoleDir, ".stdin")
		makeConsoleTestFIFO(t, fifo)
		ownedByUser(t, fifo, serverUser)

		reader, err := os.OpenFile(fifo, os.O_RDONLY|syscall.O_NONBLOCK, 0)
		require.NoError(t, err)

		defer func() { _ = reader.Close() }()

		_, err = ct.pm.SendInput(context.Background(), "quit", ct.server, io.Discard)

		require.ErrorIs(t, err, ErrConsoleFileRefused)
		assert.Contains(t, err.Error(), "owned by uid "+serverUser.Uid)
	})
}

// systemd opens the log anew for the game server it restarts, as it does for
// one it starts, and the log used to be the one of the previous run: of the
// user the game server ran as before, who could keep reading and writing it
// through a name or a descriptor of its own. A restart through the daemon puts
// a new log in its place as a start does, once the units are written and loaded
// anew and right before systemd restarts the service.
func TestSystemD_RestartGivesTheGameServerANewLog(t *testing.T) {
	ct := newConsoleTest(t)
	ct.executor.activeStates[ct.pm.serviceName(ct.server)] = "active"
	logPath := ct.path(ct.consoleDir, ".log")
	writeConsoleTestFile(t, logPath, "previous run")
	require.NoError(t, os.Chmod(logPath, 0o644))
	other := filepath.Join(ct.pm.cfg.StatePath, "kept by the previous user")
	require.NoError(t, os.Link(logPath, other))
	old := openConsoleTestFile(t, logPath)

	logAt := map[string]os.FileInfo{}

	ct.executor.onCommand = func(command string) {
		if info, err := os.Stat(logPath); err == nil {
			logAt[command] = info
		}
	}

	result, err := ct.pm.Restart(context.Background(), ct.server, io.Discard)

	require.NoError(t, err)
	assert.Equal(t, domain.SuccessResult, result)

	oldInfo, err := old.Stat()
	require.NoError(t, err)

	atReload, ok := logAt["systemctl daemon-reload"]
	require.True(t, ok, "no log when the units were loaded")
	assert.True(t, os.SameFile(oldInfo, atReload), "the log was replaced before the units were loaded")

	atRestart, ok := logAt["systemctl restart "+ct.pm.serviceName(ct.server)]
	require.True(t, ok, "no log when the service was restarted")
	assertAnotherFile(t, old, atRestart)
	assert.Zero(t, atRestart.Size())
	assert.Equal(t, os.FileMode(0o600), atRestart.Mode().Perm())

	now, err := os.Stat(logPath)
	require.NoError(t, err)
	assert.True(t, os.SameFile(atRestart, now))

	assertFileContent(t, old, "previous run")

	content, err := os.ReadFile(other)
	require.NoError(t, err)
	assert.Equal(t, "previous run", string(content))

	out, err := ct.output()
	require.NoError(t, err)
	assert.Empty(t, out)
}

// A start of a running server leaves its log alone, as the game server goes on
// writing to it, and systemctl start does nothing to the service. The units
// are written anew all the same, and systemd starts the game server with them
// whenever it brings it back on its own, after a crash or once the game server
// ends. Where they now run the game server as another user, systemd would hand
// that user the log of the previous one, who may keep a name of it or a
// descriptor to it: such a start puts a new log in place once the units are
// loaded, and so does a start that finds a log the user of the unit may not be
// handed. A missing log is left to systemd to make for the run it starts.
func TestSystemD_StartOfARunningServerRenewsALogTheUnitMayNotKeep(t *testing.T) {
	nobody := lookupNobody(t)

	tests := []struct {
		name string
		// unitUser is User= of the unit before the start, nobody when empty.
		unitUser   string
		otherOwner bool
		link       bool
		noLog      bool
		renewed    bool
	}{
		{name: "the unit ran as the same user, with its log", renewed: false},
		{name: "the unit ran as another user", unitUser: "gameap-before", renewed: true},
		{name: "the log has another name", link: true, renewed: true},
		{name: "the log belongs to another user", otherOwner: true, renewed: true},
		{name: "the unit ran as another user, with no log yet", unitUser: "gameap-before", noLog: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ct := newConsoleTestOfUser(t, nobody.Username)
			ct.executor.activeStates[ct.pm.serviceName(ct.server)] = "active"

			unitUser := nobody.Username
			if tt.unitUser != "" {
				unitUser = tt.unitUser
			}

			writeConsoleTestFile(t, ct.pm.serviceFile(ct.server), "[Service]\nUser="+unitUser+"\nGroup=0\n")

			logPath := ct.path(ct.consoleDir, ".log")

			if tt.noLog {
				legacyLog := ct.path(ct.legacyDir, ".log")
				writeLegacyConsoleTestLog(t, legacyLog, "running")

				result, err := ct.pm.Start(context.Background(), ct.server, io.Discard)
				require.NoError(t, err)
				assert.Equal(t, domain.SuccessResult, result)

				assert.NoFileExists(t, logPath)
				assert.FileExists(t, legacyLog)

				out, err := ct.output()
				require.NoError(t, err)
				assert.Equal(t, "running", out)

				return
			}

			writeConsoleTestFile(t, logPath, "running")

			if tt.otherOwner {
				if os.Geteuid() != 0 {
					t.Skip("only root can give the log to another user than the daemon")
				}

				require.NoError(t, os.Lchown(logPath, 4242, 4242))
			}

			other := filepath.Join(ct.pm.cfg.StatePath, "kept by the user of the previous run")
			if tt.link {
				require.NoError(t, os.Link(logPath, other))
			}

			old := openConsoleTestFile(t, logPath)
			logAt := map[string]os.FileInfo{}

			ct.executor.onCommand = func(command string) {
				if info, err := os.Stat(logPath); err == nil {
					logAt[command] = info
				}
			}

			result, err := ct.pm.Start(context.Background(), ct.server, io.Discard)
			require.NoError(t, err)
			assert.Equal(t, domain.SuccessResult, result)

			atReload, ok := logAt["systemctl daemon-reload"]
			require.True(t, ok, "no log when the units were loaded")
			assertSameFile(t, old, atReload, "the log was replaced before the units were loaded")

			atStart, ok := logAt["systemctl start "+ct.pm.serviceName(ct.server)]
			require.True(t, ok, "no log when the service was started")

			assertFileContent(t, old, "running")

			if !tt.renewed {
				assertSameFile(t, old, atStart, "the log of the running server was replaced")

				out, err := ct.output()
				require.NoError(t, err)
				assert.Equal(t, "running", out)

				return
			}

			assertAnotherFile(t, old, atStart)
			assert.Zero(t, atStart.Size())
			assert.Equal(t, os.FileMode(0o600), atStart.Mode().Perm())

			st, ok := atStart.Sys().(*syscall.Stat_t)
			require.True(t, ok)
			assert.EqualValues(t, 1, st.Nlink, "names of the new log")

			if os.Geteuid() == 0 {
				uid, _, err := userIDs(nobody.Uid, nobody.Gid)
				require.NoError(t, err)
				assert.Equal(t, uid, st.Uid, "the new log belongs to the user of the unit")
			}

			if tt.link {
				content, err := os.ReadFile(other)
				require.NoError(t, err)
				assert.Equal(t, "running", string(content))
			}
		})
	}
}

// assertSameFile asserts that info, of the log as it is now, is the file old
// is.
func assertSameFile(t *testing.T, old *os.File, info os.FileInfo, msg string) {
	t.Helper()

	oldInfo, err := old.Stat()
	require.NoError(t, err)
	assert.True(t, os.SameFile(oldInfo, info), msg)
}

// The panel stays attached to the console of a game server while it restarts
// it, and the restart puts a new log in place of the one the attach reads. The
// attach goes on with the new log once the game server of the next run writes
// to it.
func TestSystemD_AttachFollowsTheNewLogOfARestart(t *testing.T) {
	ct := newConsoleTest(t)
	ct.executor.activeStates[ct.pm.serviceName(ct.server)] = "active"
	logPath := ct.path(ct.consoleDir, ".log")
	writeConsoleTestFile(t, logPath, "before the attach\n")

	fifo := ct.path(ct.consoleDir, ".stdin")
	makeConsoleTestFIFO(t, fifo)

	reader, err := os.OpenFile(fifo, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	require.NoError(t, err)

	defer func() { _ = reader.Close() }()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	out := components.NewSafeBuffer()
	done := make(chan error, 1)

	go func() { done <- ct.pm.Attach(ctx, ct.server, strings.NewReader(""), out) }()

	// The attach starts at the end of the log, wherever that is when it
	// opens it.
	waitForAttachOutput(t, out, "first run", func() { appendConsoleTestFile(t, logPath, "first run\n") })

	result, err := ct.pm.Restart(context.Background(), ct.server, io.Discard)
	require.NoError(t, err)
	require.Equal(t, domain.SuccessResult, result)

	appendConsoleTestFile(t, logPath, "second run\n")
	waitForAttachOutput(t, out, "second run", nil)

	cancel()

	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("Attach did not end")
	}

	assert.NotContains(t, out.String(), "before the attach")
}

// A restart through the daemon puts a new log in place before systemd stops
// the game server, which goes on writing to the log it was started with while
// it stops, as a game server that saves its world does. systemd starts the
// game server of the next run once that one has ended. The attach shows what
// the game server printed while it stopped, and then the next run.
func TestSystemD_AttachShowsWhatTheGameServerPrintsWhileItStops(t *testing.T) {
	ct := newConsoleTest(t)
	ct.executor.activeStates[ct.pm.serviceName(ct.server)] = "active"
	logPath := ct.path(ct.consoleDir, ".log")
	writeConsoleTestFile(t, logPath, "")

	// The output of the game server of the previous run, as systemd opened it.
	previous, err := os.OpenFile(logPath, os.O_WRONLY|os.O_APPEND, 0)
	require.NoError(t, err)

	defer func() { _ = previous.Close() }()

	printLine := func(line string) {
		_, err := previous.WriteString(line)
		require.NoError(t, err)
	}

	fifo := ct.path(ct.consoleDir, ".stdin")
	makeConsoleTestFIFO(t, fifo)

	reader, err := os.OpenFile(fifo, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	require.NoError(t, err)

	defer func() { _ = reader.Close() }()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	out := components.NewSafeBuffer()
	done := make(chan error, 1)

	go func() { done <- ct.pm.Attach(ctx, ct.server, strings.NewReader(""), out) }()

	waitForAttachOutput(t, out, "first run", func() { printLine("first run\n") })

	result, err := ct.pm.Restart(context.Background(), ct.server, io.Discard)
	require.NoError(t, err)
	require.Equal(t, domain.SuccessResult, result)

	// Long enough for the attach to have looked at the new log more than once.
	time.Sleep(2*logLookInterval + 500*time.Millisecond)

	printLine("saving the world\n")
	waitForAttachOutput(t, out, "saving the world", nil)

	printLine("stopped\n")
	appendConsoleTestFile(t, logPath, "second run\n")
	waitForAttachOutput(t, out, "second run", nil)

	cancel()

	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("Attach did not end")
	}

	shown := out.String()
	assert.Less(t, strings.Index(shown, "saving the world"), strings.Index(shown, "stopped"))
	assert.Contains(t, shown, "stopped\n", "the last line the game server printed while it stopped")
	assert.Less(t, strings.Index(shown, "stopped"), strings.Index(shown, "second run"))
}

// attachTestSink is the output of an attach. It keeps what is written to it up
// to attachTestSinkKeeps bytes, counts all of it, and calls onWrite with every
// write.
type attachTestSink struct {
	mu      sync.Mutex
	kept    []byte
	written int64
	onWrite func(p []byte)
}

const attachTestSinkKeeps = 64 << 10

func (s *attachTestSink) Write(p []byte) (int, error) {
	s.mu.Lock()

	if room := attachTestSinkKeeps - len(s.kept); room > 0 {
		s.kept = append(s.kept, p[:min(room, len(p))]...)
	}

	s.written += int64(len(p))
	s.mu.Unlock()

	if s.onWrite != nil {
		s.onWrite(p)
	}

	return len(p), nil
}

func (s *attachTestSink) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()

	return string(s.kept)
}

func (s *attachTestSink) bytesWritten() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.written
}

// attachToARestart attaches to the console of the server of ct, has the game
// server of the run it attaches to print "first run", and restarts the server.
// whenNextLogFound is called with the log of that run once the attach finds
// the log of the next run, which the attach is told of by "second run" in it.
// It returns the log of the first run, open for writing as the game server
// had it, and the channel the end of the attach is sent to.
func attachToARestart(
	ctx context.Context, t *testing.T, ct *consoleTest, out *attachTestSink, whenNextLogFound func(previous *os.File),
) (*os.File, <-chan error) {
	t.Helper()

	ct.executor.activeStates[ct.pm.serviceName(ct.server)] = "active"
	logPath := ct.path(ct.consoleDir, ".log")
	writeConsoleTestFile(t, logPath, "")

	previous, err := os.OpenFile(logPath, os.O_WRONLY|os.O_APPEND, 0)
	require.NoError(t, err)

	t.Cleanup(func() { _ = previous.Close() })

	fifo := ct.path(ct.consoleDir, ".stdin")
	makeConsoleTestFIFO(t, fifo)

	reader, err := os.OpenFile(fifo, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	require.NoError(t, err)

	t.Cleanup(func() { _ = reader.Close() })

	original := newerLogOf

	var found sync.Once

	newerLogOf = func(pm *SystemD, server *domain.Server, f *os.File) *os.File {
		next := original(pm, server, f)
		if next != nil {
			found.Do(func() { whenNextLogFound(previous) })
		}

		return next
	}

	t.Cleanup(func() { newerLogOf = original })

	done := make(chan error, 1)

	go func() { done <- ct.pm.Attach(ctx, ct.server, strings.NewReader(""), out) }()

	waitForAttachOutput(t, out, "first run", func() {
		_, err := previous.WriteString("first run\n")
		require.NoError(t, err)
	})

	result, err := ct.pm.Restart(context.Background(), ct.server, io.Discard)
	require.NoError(t, err)
	require.Equal(t, domain.SuccessResult, result)

	appendConsoleTestFile(t, logPath, "second run\n")

	return previous, done
}

// growAt makes previous, a log opened for writing, a terabyte longer, as a
// game server that keeps a descriptor to the log of its previous run can,
// without writing a byte of it.
func growAt(t *testing.T, previous *os.File) {
	t.Helper()

	info, err := previous.Stat()
	if assert.NoError(t, err) {
		assert.NoError(t, previous.Truncate(info.Size()+1<<40))
	}
}

// releaseAttach empties previous, which ends a read of it that does not stop
// otherwise, and waits for the attach to end.
func releaseAttach(t *testing.T, previous *os.File, cancel context.CancelFunc, done <-chan error) {
	t.Helper()

	cancel()
	require.NoError(t, previous.Truncate(0))

	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("Attach did not end once the log of the previous run was emptied")
	}
}

// Whoever kept a descriptor to the log of the previous run, as the game
// server can, or a link to it, can make it grow the moment the attach reads
// the rest of it, after it found the log of the next run. The attach still
// ends with its ctx, as when the panel detaches.
func TestSystemD_AttachThatReadsTheRestOfThePreviousLogEndsWithItsContext(t *testing.T) {
	ct := newConsoleTest(t)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var (
		// lastLineShown is set and called where the attach writes.
		lastLineShown func()
		cancelled     = make(chan struct{})
		writtenUntil  int64
	)

	out := &attachTestSink{}
	out.onWrite = func(p []byte) {
		if lastLineShown != nil && strings.Contains(string(p), "the last line") {
			lastLineShown()
			lastLineShown = nil
		}
	}

	previous, done := attachToARestart(ctx, t, ct, out, func(previous *os.File) {
		_, err := previous.WriteString("the last line\n")
		assert.NoError(t, err)

		lastLineShown = func() {
			growAt(t, previous)
			writtenUntil = out.bytesWritten()
			cancel()
			close(cancelled)
		}
	})

	select {
	case <-cancelled:
	case <-time.After(10 * time.Second):
		t.Fatalf("the attach did not find the log of the next run, it got %q", out.String())
	}

	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(3 * time.Second):
		after := out.bytesWritten() - writtenUntil
		releaseAttach(t, previous, cancel, done)
		t.Fatalf("Attach went on for 3s after its context ended, %d bytes were written to it after that", after)
	}

	assert.LessOrEqual(t, out.bytesWritten()-writtenUntil, int64(64<<10), "bytes written after the cancel")
	assert.Contains(t, out.String(), "the last line\n")
}

// What the log of the previous run holds when the attach finds the log of the
// next run is shown, and nothing that is added to it later: the game server
// of the previous run has ended by then, and only whoever kept a descriptor
// to it or a link to it could add more, for as long as they like.
func TestSystemD_AttachReadsThePreviousLogOnlyAsFarAsItWentWhenTheNextWasFound(t *testing.T) {
	ct := newConsoleTest(t)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// lastLineShown is set and called where the attach writes.
	var lastLineShown func()

	out := &attachTestSink{}
	out.onWrite = func(p []byte) {
		if lastLineShown != nil && strings.Contains(string(p), "the last line") {
			lastLineShown()
			lastLineShown = nil
		}
	}

	previous, done := attachToARestart(ctx, t, ct, out, func(previous *os.File) {
		_, err := previous.WriteString("the last line\n")
		assert.NoError(t, err)

		lastLineShown = func() { growAt(t, previous) }
	})

	deadline := time.Now().Add(10 * time.Second)

	for !strings.Contains(out.String(), "second run") {
		if time.Now().After(deadline) {
			written := out.bytesWritten()
			releaseAttach(t, previous, cancel, done)
			t.Fatalf("the next run did not reach the attach, %d bytes were written to it", written)
		}

		time.Sleep(50 * time.Millisecond)
	}

	cancel()

	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		releaseAttach(t, previous, cancel, done)
		t.Fatal("Attach did not end")
	}

	assert.Equal(t, "the last line\nsecond run\n", strings.ReplaceAll(out.String(), "first run\n", ""))
}

func appendConsoleTestFile(t *testing.T, path, content string) {
	t.Helper()

	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
	require.NoError(t, err)

	defer func() { _ = f.Close() }()

	_, err = f.WriteString(content)
	require.NoError(t, err)
}

// waitForAttachOutput waits for want to reach out, calling poke, if it is
// given, before each look.
func waitForAttachOutput(t *testing.T, out fmt.Stringer, want string, poke func()) {
	t.Helper()

	deadline := time.Now().Add(10 * time.Second)

	for {
		if poke != nil {
			poke()
		}

		if strings.Contains(out.String(), want) {
			return
		}

		if time.Now().After(deadline) {
			t.Fatalf("%q did not reach the attach, it got %q", want, out.String())
		}

		time.Sleep(100 * time.Millisecond)
	}
}

func TestSystemD_ResetStdinRemovesTheInputOfOlderUnits(t *testing.T) {
	ct := newConsoleTest(t)
	makeConsoleTestFIFO(t, ct.path(ct.consoleDir, ".stdin"))
	makeConsoleTestFIFO(t, ct.path(ct.legacyDir, ".stdin"))
	makeConsoleTestFIFO(t, ct.uuidPath(ct.legacyDir, ".stdin"))

	require.NoError(t, ct.pm.resetStdin(context.Background(), ct.server, io.Discard))

	assert.NoFileExists(t, ct.path(ct.consoleDir, ".stdin"))
	assert.NoFileExists(t, ct.path(ct.legacyDir, ".stdin"))
	assert.NoFileExists(t, ct.uuidPath(ct.legacyDir, ".stdin"))
}

// A start writes both units anew, which moves the console of a server an older
// daemon set up into the state directory.
func TestSystemD_StartWritesTheUnitsWithTheConsoleInTheStateDirectory(t *testing.T) {
	ct := newConsoleTest(t)
	legacyLog := ct.path(ct.legacyDir, ".log")
	writeConsoleTestFile(t, ct.pm.serviceFile(ct.server), "[Service]\nStandardOutput=append:"+legacyLog+"\n")
	writeConsoleTestFile(t, ct.pm.socketFile(ct.server), "[Socket]\nListenFIFO="+ct.path(ct.legacyDir, ".stdin")+"\n")

	result, err := ct.pm.Start(context.Background(), ct.server, io.Discard)
	require.NoError(t, err)
	assert.Equal(t, domain.SuccessResult, result)

	service, err := os.ReadFile(ct.pm.serviceFile(ct.server))
	require.NoError(t, err)
	assert.Contains(t, string(service), "\nStandardOutput=append:"+ct.path(ct.consoleDir, ".log")+"\n")

	socket, err := os.ReadFile(ct.pm.socketFile(ct.server))
	require.NoError(t, err)
	assert.Contains(t, string(socket), "\nListenFIFO="+ct.path(ct.consoleDir, ".stdin")+"\n")

	assert.FileExists(t, ct.path(ct.consoleDir, ".log"))
	assert.Contains(t, ct.executor.commands, "systemctl daemon-reload")
	assert.Contains(t, ct.executor.commands, "systemctl start "+ct.pm.socketName(ct.server))
	assert.Contains(t, ct.executor.commands, "systemctl start "+ct.pm.serviceName(ct.server))
}

// On a daemon-reload systemd drops the FIFO of a listening socket whose
// ListenFIFO= changed, and the service is left without its input. The socket
// of a server that runs is written anew on its next start, which stops it.
func TestSystemD_StartLeavesTheSocketOfARunningServerAlone(t *testing.T) {
	ct := newConsoleTest(t)
	ct.executor.activeStates[ct.pm.serviceName(ct.server)] = "active"
	ct.executor.activeStates[ct.pm.socketName(ct.server)] = "active"
	legacySocket := "[Socket]\nListenFIFO=" + ct.path(ct.legacyDir, ".stdin") + "\n"
	writeConsoleTestFile(t, ct.pm.socketFile(ct.server), legacySocket)

	_, err := ct.pm.Start(context.Background(), ct.server, io.Discard)
	require.NoError(t, err)

	socket, err := os.ReadFile(ct.pm.socketFile(ct.server))
	require.NoError(t, err)
	assert.Equal(t, legacySocket, string(socket))
	assert.NoFileExists(t, ct.path(ct.consoleDir, ".log"))
}

// Units an older daemon wrote have systemd append the output of the game
// server to a file in the work directory as root, on every start of the
// service, the ones systemd makes on its own after a crash included. The
// daemon points them at the state directory as it starts.
func TestSystemD_MoveConsoleLogs(t *testing.T) {
	ct := newConsoleTest(t)
	xid := ct.server.XID()
	uuid := ct.server.UUID()
	legacyLog := filepath.Join(ct.legacyDir, xid+".log")
	newLog := filepath.Join(ct.consoleDir, xid+".log")

	xidUnit := "[Unit]\nDescription=GameAP Server service\n\n[Service]\nExecStart=/srv/run\n" +
		"StandardOutput=append:" + legacyLog + "\nStandardError=append:" + legacyLog + "\nRestart=always\n"
	uuidUnit := "[Service]\nStandardOutput=file:" + filepath.Join(ct.legacyDir, uuid+".log") +
		"\nStandardError=file:" + filepath.Join(ct.legacyDir, uuid+".log")
	untouched := map[string]string{
		"gameap-server-moved.service":      "[Service]\nStandardOutput=append:" + filepath.Join(ct.consoleDir, "moved.log") + "\n",
		"gameap-server-journal.service":    "[Service]\nStandardOutput=journal\n",
		"gameap-server-" + xid + ".socket": "[Socket]\nListenFIFO=" + filepath.Join(ct.legacyDir, xid+".stdin") + "\n",
		"other.service":                    "[Service]\nStandardOutput=append:/var/log/other.log\n",
	}

	unitPath := func(name string) string { return filepath.Join(ct.pm.servicesDir, name) }

	writeConsoleTestFile(t, unitPath("gameap-server-"+xid+".service"), xidUnit)
	writeConsoleTestFile(t, unitPath("gameap-server-"+uuid+".service"), uuidUnit)

	for name, content := range untouched {
		writeConsoleTestFile(t, unitPath(name), content)
	}

	require.NoError(t, ct.pm.moveConsoleLogs(context.Background()))

	got, err := os.ReadFile(unitPath("gameap-server-" + xid + ".service"))
	require.NoError(t, err)
	assert.Equal(t, strings.ReplaceAll(xidUnit, legacyLog, newLog), string(got))

	info, err := os.Stat(unitPath("gameap-server-" + xid + ".service"))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o644), info.Mode().Perm())

	got, err = os.ReadFile(unitPath("gameap-server-" + uuid + ".service"))
	require.NoError(t, err)

	movedUUIDLog := filepath.Join(ct.consoleDir, uuid+".log")
	assert.Equal(t,
		"[Service]\nStandardOutput=append:"+movedUUIDLog+"\nStandardError=append:"+movedUUIDLog,
		string(got),
	)

	for name, content := range untouched {
		got, err := os.ReadFile(unitPath(name))
		require.NoError(t, err)
		assert.Equal(t, content, string(got), name)
	}

	dirInfo, err := os.Stat(ct.consoleDir)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o700), dirInfo.Mode().Perm())

	assert.Equal(t, []string{"systemctl daemon-reload"}, ct.executor.commands)

	ct.executor.commands = nil

	require.NoError(t, ct.pm.moveConsoleLogs(context.Background()))
	assert.Empty(t, ct.executor.commands, "units that were moved already are not moved again")
}

// A daemon that does not run as root can manage the units of the system scope
// when polkit rules and the units directory let it, but it cannot create the
// default state_path in a directory of root. A start tells it to configure
// one, and writes no unit.
func TestSystemD_NonRootDaemonWithAStatePathItCannotWriteTo(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes to a directory whatever its permissions")
	}

	ct := newConsoleTest(t)
	parent := filepath.Dir(ct.pm.cfg.StatePath)
	require.NoError(t, os.Chmod(parent, 0o555))
	t.Cleanup(func() { _ = os.Chmod(parent, 0o755) })

	result, err := ct.pm.Start(context.Background(), ct.server, io.Discard)

	require.ErrorIs(t, err, fs.ErrPermission)
	assert.Equal(t, domain.ErrorResult, result)
	assert.Contains(t, err.Error(), "a daemon that does not run as root needs state_path set to a directory it can write to")
	ct.assertNoUnitsWritten(t)
}

func TestSystemD_MoveConsoleLogsLeavesTheUserScopeAlone(t *testing.T) {
	cfg := makeConfigWithScope(scopeUser)
	cfg.WorkPath = t.TempDir()
	executor := &unitStateExecutor{activeStates: map[string]string{}}
	pm := NewSystemD(cfg, nil, executor)
	pm.servicesDir = t.TempDir()

	unit := "[Service]\nStandardOutput=append:" + filepath.Join(cfg.WorkPath, systemdFilesDir, "x.log") + "\n"
	writeConsoleTestFile(t, filepath.Join(pm.servicesDir, "gameap-server-x.service"), unit)

	require.NoError(t, pm.moveConsoleLogs(context.Background()))

	got, err := os.ReadFile(filepath.Join(pm.servicesDir, "gameap-server-x.service"))
	require.NoError(t, err)
	assert.Equal(t, unit, string(got))
	assert.Empty(t, executor.commands)
}

// Under the user scope the daemon and its game servers are one user, and a
// restart leaves the console log in the work directory as it is: only the
// system scope gives a restart a new log, see newLog.
func TestSystemD_UserScopeRestartLeavesTheLogAlone(t *testing.T) {
	cfg := makeConfigWithScope(scopeUser)
	cfg.WorkPath = t.TempDir()
	cfg.StatePath = filepath.Join(t.TempDir(), "state")
	executor := &unitStateExecutor{activeStates: map[string]string{}}
	pm := NewSystemD(cfg, nil, executor)
	pm.servicesDir = t.TempDir()
	server := newUnitTestServer(t, "servers/test", "env --help", nil)
	executor.activeStates[pm.serviceName(server)] = "active"

	logPath := filepath.Join(cfg.WorkPath, systemdFilesDir, server.XID()+logFileSuffix)
	writeConsoleTestFile(t, logPath, "previous run")
	old := openConsoleTestFile(t, logPath)

	result, err := pm.Restart(context.Background(), server, io.Discard)
	require.NoError(t, err)
	assert.Equal(t, domain.SuccessResult, result)

	info, err := os.Stat(logPath)
	require.NoError(t, err)
	assertSameFile(t, old, info, "the log of the user scope was replaced")

	content, err := os.ReadFile(logPath)
	require.NoError(t, err)
	assert.Equal(t, "previous run", string(content))

	assert.NoDirExists(t, cfg.StatePath)
	assert.Contains(t, executor.commands, "systemctl --user restart "+pm.serviceName(server))
}

func TestMoveUnitOutput(t *testing.T) {
	tests := []struct {
		name    string
		unit    string
		dir     string
		want    string
		changed bool
	}{
		{
			name:    "append",
			unit:    "StandardOutput=append:/srv/gameap/.systemd-services/a.log\n",
			dir:     "/var/lib/gameap-daemon/systemd",
			want:    "StandardOutput=append:/var/lib/gameap-daemon/systemd/a.log\n",
			changed: true,
		},
		{
			name:    "file and truncate",
			unit:    "StandardOutput=file:/w/a.log\nStandardError=truncate:/w/a.log",
			dir:     "/state/systemd",
			want:    "StandardOutput=append:/state/systemd/a.log\nStandardError=append:/state/systemd/a.log",
			changed: true,
		},
		{
			name: "no file",
			unit: "StandardOutput=journal\nStandardInput=socket\nExecStart=/bin/x StandardOutput=append:/w/a.log\n",
			dir:  "/state/systemd",
			want: "StandardOutput=journal\nStandardInput=socket\nExecStart=/bin/x StandardOutput=append:/w/a.log\n",
		},
		{
			name: "already in the directory",
			unit: "StandardOutput=append:/state/systemd/a.log\n",
			dir:  "/state/systemd",
			want: "StandardOutput=append:/state/systemd/a.log\n",
		},
		{
			name:    "specifiers",
			unit:    "StandardOutput=append:/w/100%%/a.log\n",
			dir:     "/state/50%/systemd",
			want:    "StandardOutput=append:/state/50%%/systemd/a.log\n",
			changed: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, changed := moveUnitOutput(tt.unit, tt.dir)

			assert.Equal(t, tt.want, got)
			assert.Equal(t, tt.changed, changed)
		})
	}
}

// The attack the state directory is for: the tenant of a game server can write
// to the work directory of a daemon that runs as root, and puts its own files
// in place of the console files a unit of an older daemon left there.
func TestSystemDAsRoot_ConsoleFilesOfATenantAreRefused(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("the files of another user can be made by root alone")
	}

	nobody, err := user.Lookup("nobody")
	if err != nil {
		t.Skipf("no user nobody: %v", err)
	}

	uid, err := strconv.Atoi(nobody.Uid)
	require.NoError(t, err)
	gid, err := strconv.Atoi(nobody.Gid)
	require.NoError(t, err)

	ct := newConsoleTest(t)
	require.NoError(t, os.MkdirAll(ct.legacyDir, 0o755))
	require.NoError(t, os.Chown(ct.legacyDir, uid, gid))

	logFile := ct.path(ct.legacyDir, ".log")
	writeConsoleTestFile(t, logFile, "output of the tenant")
	require.NoError(t, os.Chown(logFile, uid, gid))

	fifo := ct.path(ct.legacyDir, ".stdin")
	makeConsoleTestFIFO(t, fifo)
	require.NoError(t, os.Chown(fifo, uid, gid))

	reader, err := os.OpenFile(fifo, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	require.NoError(t, err)

	defer func() { _ = reader.Close() }()

	_, err = ct.output()
	require.ErrorIs(t, err, ErrConsoleFileRefused)
	assert.Contains(t, err.Error(), "owned by uid "+nobody.Uid)

	_, err = ct.pm.SendInput(context.Background(), "quit", ct.server, io.Discard)
	require.ErrorIs(t, err, ErrConsoleFileRefused)
	assert.Contains(t, err.Error(), "owned by uid "+nobody.Uid)
}

// A file of root that everyone may read or write to but its group, which the
// tenant is in: Linux checks the tenant against the permissions of the group
// alone and refuses it. The tenant can give such a file a name in the
// directory of the console files of older daemons, which it owns, and the name
// of the tenant is the only one once root renames a new file over the other.
// The console refuses the file as Linux refuses the tenant.
func TestSystemDAsRoot_FileOfRootThatItsGroupMayNotUseIsRefused(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("only root can give a file to the group of another user")
	}

	tenant := lookupNobody(t)
	uid, gid, err := userIDs(tenant.Uid, tenant.Gid)
	require.NoError(t, err)

	ct := newConsoleTest(t)
	ct.executor.activeStates[ct.pm.serviceName(ct.server)] = "active"

	for _, dir := range []string{filepath.Dir(ct.pm.cfg.WorkPath), ct.pm.cfg.WorkPath} {
		require.NoError(t, os.Chmod(dir, 0o755))
	}

	require.NoError(t, os.MkdirAll(ct.legacyDir, 0o755))
	require.NoError(t, os.Chown(ct.legacyDir, int(uid), int(gid)))

	// asTenant runs script as the tenant, with the path of the console file as
	// its argument.
	asTenant := func(script, path string) (string, error) {
		cmd := exec.Command("/bin/sh", "-c", script, "sh", path)
		cmd.Dir = "/"
		cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: uid, Gid: gid}}
		out, err := cmd.CombinedOutput()

		return string(out), err
	}

	t.Run("log", func(t *testing.T) {
		original := filepath.Join(t.TempDir(), "managed.conf")
		writeConsoleTestFile(t, original, "db_password=hunter2\n")
		require.NoError(t, os.Chown(original, 0, int(gid)))
		require.NoError(t, os.Chmod(original, 0o604))

		link := ct.path(ct.legacyDir, ".log")
		require.NoError(t, os.Link(original, link))
		writeConsoleTestFile(t, original+".new", "db_password=new\n")
		require.NoError(t, os.Rename(original+".new", original))

		_, st := statOwner(t, link)
		require.EqualValues(t, 1, st.Nlink)

		read, err := asTenant(`cat "$1"`, link)
		require.Error(t, err, "the tenant read %q", read)
		require.Contains(t, read, "Permission denied")

		out, err := ct.output()

		assert.Empty(t, out, "the console read the file of root back")
		require.ErrorIs(t, err, ErrConsoleFileRefused)
		assert.Contains(t, err.Error(), link+" is not readable by its group and by everyone")
	})

	t.Run("input", func(t *testing.T) {
		original := filepath.Join(t.TempDir(), "control")
		makeConsoleTestFIFO(t, original)
		require.NoError(t, os.Chown(original, 0, int(gid)))
		require.NoError(t, os.Chmod(original, 0o602))

		reader, err := os.OpenFile(original, os.O_RDONLY|syscall.O_NONBLOCK, 0)
		require.NoError(t, err)

		defer func() { _ = reader.Close() }()

		link := ct.path(ct.legacyDir, ".stdin")
		require.NoError(t, os.Link(original, link))
		require.NoError(t, unix.Mkfifo(original+".new", 0o602))
		require.NoError(t, os.Rename(original+".new", original))

		written, err := asTenant(`echo "from the tenant" > "$1"`, link)
		require.Error(t, err, "the tenant wrote to the FIFO: %q", written)
		require.Contains(t, written, "Permission denied")

		_, err = ct.pm.SendInput(context.Background(), "quit", ct.server, io.Discard)

		assert.Empty(t, readConsoleTestFIFO(t, reader), "the console wrote to the FIFO of root")
		require.ErrorIs(t, err, ErrConsoleFileRefused)
		assert.Contains(t, err.Error(), link+" is not writable by its group and by everyone")
	})
}

func TestSystemDAsRoot_ConsoleFilesAreRootsAlone(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("the daemon has to run as root")
	}

	ct := newConsoleTest(t)

	require.NoError(t, ct.pm.resetLog(context.Background(), ct.server))

	for path, perm := range map[string]os.FileMode{ct.consoleDir: 0o700, ct.path(ct.consoleDir, ".log"): 0o600} {
		info, err := os.Stat(path)
		require.NoError(t, err)
		assert.Equal(t, perm, info.Mode().Perm(), path)

		st, ok := info.Sys().(*syscall.Stat_t)
		require.True(t, ok)
		assert.Zero(t, st.Uid, path)
	}

	out, err := ct.output()
	require.NoError(t, err)
	assert.Empty(t, out)
}

func statOwner(t *testing.T, path string) (os.FileInfo, *syscall.Stat_t) {
	t.Helper()

	info, err := os.Lstat(path)
	require.NoError(t, err)

	st, ok := info.Sys().(*syscall.Stat_t)
	require.True(t, ok)

	return info, st
}

// A game server of nobody under a daemon that runs as root: once it is
// started, its log is nobody's, in a directory that stays root's alone, and
// the game server can reopen its output and its error through /dev/stdout and
// /dev/stderr, which lead to the descriptor of the log systemd opened as root.
// The console reads all of it.
func TestSystemDAsRoot_TheLogBelongsToTheUserOfTheServer(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("only root can give a file to another user")
	}

	nobody := lookupNobody(t)
	uid, gid, err := userIDs(nobody.Uid, nobody.Gid)
	require.NoError(t, err)

	ct := newConsoleTestOfUser(t, nobody.Username)

	result, err := ct.pm.Start(context.Background(), ct.server, io.Discard)
	require.NoError(t, err)
	require.Equal(t, domain.SuccessResult, result)

	logPath := ct.path(ct.consoleDir, ".log")
	info, st := statOwner(t, logPath)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	assert.Equal(t, uid, st.Uid)
	assert.Equal(t, gid, st.Gid)
	assert.EqualValues(t, 1, st.Nlink)

	dirInfo, dirSt := statOwner(t, ct.consoleDir)
	assert.Equal(t, os.FileMode(0o700), dirInfo.Mode().Perm())
	assert.Zero(t, dirSt.Uid)

	// What systemd does for StandardOutput=append: and StandardError=append:.
	logFile, err := os.OpenFile(logPath, os.O_WRONLY|os.O_APPEND, 0)
	require.NoError(t, err)

	defer func() { _ = logFile.Close() }()

	gameServer := exec.Command("/bin/sh", "-ec",
		`echo "through the descriptor"; echo "reopened stdout" >> /dev/stdout; echo "reopened stderr" >> /dev/stderr`)
	gameServer.Dir = "/"
	gameServer.Stdout = logFile
	gameServer.Stderr = logFile
	gameServer.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: uid, Gid: gid}}
	require.NoError(t, gameServer.Run())

	out, err := ct.output()
	require.NoError(t, err)
	assert.Equal(t, "through the descriptor\nreopened stdout\nreopened stderr\n", out)
}

// The log of a user the game server no longer runs as, or of anybody else, is
// refused by the console, and the next start makes it anew for the user the
// game server runs as now.
func TestSystemDAsRoot_LogOfAnotherUserIsMadeAnew(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("only root can give a file to another user")
	}

	nobody := lookupNobody(t)
	uid, _, err := userIDs(nobody.Uid, nobody.Gid)
	require.NoError(t, err)

	ct := newConsoleTestOfUser(t, nobody.Username)
	require.NoError(t, os.MkdirAll(ct.consoleDir, 0o700))
	logPath := ct.path(ct.consoleDir, ".log")
	writeConsoleTestFile(t, logPath, "output of the previous user")
	require.NoError(t, os.Chown(logPath, 4242, 4242))

	// Kept open, so that the new log cannot get the inode of the old one.
	old, err := os.Open(logPath)
	require.NoError(t, err)

	defer func() { _ = old.Close() }()

	out, err := ct.output()
	require.ErrorIs(t, err, ErrConsoleFileRefused)
	assert.Contains(t, err.Error(), "owned by uid 4242")
	assert.Empty(t, out)

	_, err = ct.pm.Start(context.Background(), ct.server, io.Discard)
	require.NoError(t, err)

	before, err := old.Stat()
	require.NoError(t, err)
	oldContent, err := io.ReadAll(old)
	require.NoError(t, err)
	assert.Equal(t, "output of the previous user", string(oldContent), "the old log is not emptied")

	after, st := statOwner(t, logPath)
	assert.False(t, os.SameFile(before, after), "the log has to be a new file")
	assert.Zero(t, after.Size())
	assert.Equal(t, uid, st.Uid)

	dirInfo, dirSt := statOwner(t, ct.consoleDir)
	assert.Equal(t, os.FileMode(0o700), dirInfo.Mode().Perm())
	assert.Zero(t, dirSt.Uid)

	out, err = ct.output()
	require.NoError(t, err)
	assert.Empty(t, out)
}

// systemd makes a missing log as root with the permissions 0644. The user a
// game server ran as before owns the log the daemon gave it, can give it a name
// of its own and can hold a lease on it. Every start and every restart through
// the daemon gives the game server a new log, made 0600 by the daemon for the
// user it runs as now, and leaves the old one to whoever holds on to it.
func TestSystemDAsRoot_EveryStartAndRestartGivesTheGameServerANewLog(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("only root can give a file to another user")
	}

	nobody := lookupNobody(t)
	uid, gid, err := userIDs(nobody.Uid, nobody.Gid)
	require.NoError(t, err)

	tests := []struct {
		name    string
		owner   int
		perm    os.FileMode
		link    bool
		lease   bool
		restart bool
	}{
		{name: "a start after systemd made the log", perm: 0o644},
		{name: "a restart after systemd made the log", perm: 0o644, restart: true},
		{name: "a restart after the user of the server changed", owner: 4242, perm: 0o600, link: true, restart: true},
		{name: "a start while the previous user holds a lease", owner: 4242, perm: 0o600, link: true, lease: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ct := newConsoleTestOfUser(t, nobody.Username)
			logPath := ct.path(ct.consoleDir, ".log")
			writeConsoleTestFile(t, logPath, "previous run")

			// Taken while the file is root's: a lease of root on a file of
			// another user needs CAP_LEASE, which a container may not grant.
			// Neither chown nor chmod breaks it.
			var old *os.File
			if tt.lease {
				old = takeReadLease(t, logPath)
			} else {
				old = openConsoleTestFile(t, logPath)
			}

			require.NoError(t, os.Chmod(logPath, tt.perm))
			require.NoError(t, os.Chown(logPath, tt.owner, tt.owner))

			if tt.link {
				require.NoError(t, os.Link(logPath, filepath.Join(ct.pm.cfg.StatePath, "kept by the previous user")))
			}

			action := ct.pm.Start
			if tt.restart {
				ct.executor.activeStates[ct.pm.serviceName(ct.server)] = "active"
				action = ct.pm.Restart
			}

			result, err := action(context.Background(), ct.server, io.Discard)
			require.NoError(t, err)
			assert.Equal(t, domain.SuccessResult, result)

			info, st := statOwner(t, logPath)
			assertAnotherFile(t, old, info)
			assert.Zero(t, info.Size())
			assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
			assert.Equal(t, uid, st.Uid)
			assert.Equal(t, gid, st.Gid)
			assert.EqualValues(t, 1, st.Nlink)

			assertFileContent(t, old, "previous run")

			if tt.lease {
				assert.Equal(t, unix.F_RDLCK, leaseOf(t, old), "the old log was opened for writing")
			}

			out, err := ct.output()
			require.NoError(t, err)
			assert.Empty(t, out)
		})
	}
}

// A state directory someone else can change is not used, and the console
// does not fall back to the work directory either.
func TestSystemDAsRoot_StateDirectoryOfAnotherUserIsRefused(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("the daemon has to run as root")
	}

	ct := newConsoleTest(t)
	require.NoError(t, os.MkdirAll(ct.pm.cfg.StatePath, 0o755))
	require.NoError(t, os.Chown(ct.pm.cfg.StatePath, 4242, 4242))
	writeLegacyConsoleTestLog(t, ct.path(ct.legacyDir, ".log"), "old output")

	out, err := ct.output()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "owned by uid 4242")
	assert.Empty(t, out)

	_, err = ct.pm.Start(context.Background(), ct.server, io.Discard)
	require.Error(t, err)
	ct.assertNoUnitsWritten(t)
}
