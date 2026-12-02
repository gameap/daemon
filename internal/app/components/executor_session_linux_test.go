//go:build linux

package components_test

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"os/user"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/gameap/daemon/internal/app/components"
	"github.com/gameap/daemon/internal/app/contracts"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// daemonInATerminalEnv makes the test binary act as a daemon that runs in a
// terminal, see actAsADaemonInATerminal. It holds "uid:gid" of the user to run
// a command as.
const daemonInATerminalEnv = "COMPONENTS_TEST_DAEMON_IN_A_TERMINAL"

func TestMain(m *testing.M) {
	if ids := os.Getenv(daemonInATerminalEnv); ids != "" {
		os.Exit(actAsADaemonInATerminal(ids))
	}

	os.Exit(m.Run())
}

// terminalReport is what a daemon that runs in a terminal tells the test that
// started it: its session, why it could not open its controlling terminal, if
// it could not, and what the executor returned and wrote for lookForATerminal,
// run as another user.
type terminalReport struct {
	Session       int
	TerminalError string
	Code          int
	Error         string
	Output        string
}

// lookForATerminal prints the uid, the process group, the session and the
// controlling terminal (tty_nr, 0 for none) of the shell that runs it, and
// whether it can open /dev/tty, its controlling terminal.
const lookForATerminal = `read -r pid comm state ppid pgrp session tty rest < /proc/$$/stat
echo "uid $(id -u)"
echo "pid $pid"
echo "pgrp $pgrp"
echo "session $session"
echo "tty $tty"
if (exec 3<>/dev/tty); then echo "opened /dev/tty"; fi
`

// actAsADaemonInATerminal runs lookForATerminal through the executor as the
// user of ids, and writes a terminalReport to the standard output.
func actAsADaemonInATerminal(ids string) int {
	uid, gid, _ := strings.Cut(ids, ":")

	var report terminalReport

	report.Session, _ = unix.Getsid(0)

	terminal, err := os.OpenFile("/dev/tty", os.O_RDWR, 0)
	if err != nil {
		report.TerminalError = err.Error()
	} else {
		_ = terminal.Close()
	}

	out := components.NewSafeBuffer()

	report.Code, err = components.ExecWithWriterArgs(
		context.Background(),
		[]string{"/bin/sh", "-c", lookForATerminal},
		out,
		contracts.ExecutorOptions{WorkDir: "/", UID: uid, GID: gid},
	)
	if err != nil {
		report.Error = err.Error()
	}

	report.Output = out.String()

	if err := json.NewEncoder(os.Stdout).Encode(report); err != nil {
		return 1
	}

	return 0
}

// givenTerminal opens a new pseudo-terminal and returns the side a shell gets
// as its terminal. The other side stays open until the test ends, so that the
// terminal does not hang up.
func givenTerminal(t *testing.T) *os.File {
	t.Helper()

	ptmx, err := os.OpenFile("/dev/ptmx", os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Skipf("no pseudo-terminal can be opened: %v", err)
	}

	t.Cleanup(func() { _ = ptmx.Close() })

	require.NoError(t, unix.IoctlSetPointerInt(int(ptmx.Fd()), unix.TIOCSPTLCK, 0), "unlockpt")

	n, err := unix.IoctlGetUint32(int(ptmx.Fd()), unix.TIOCGPTN)
	require.NoError(t, err, "ptsname")

	terminal, err := os.OpenFile("/dev/pts/"+strconv.FormatUint(uint64(n), 10), os.O_RDWR|unix.O_NOCTTY, 0)
	require.NoError(t, err)

	t.Cleanup(func() { _ = terminal.Close() })

	return terminal
}

// factsOf reads the "name value" lines of output into a map.
func factsOf(output string) map[string]string {
	facts := make(map[string]string)

	for line := range strings.SplitSeq(output, "\n") {
		if name, value, ok := strings.Cut(line, " "); ok {
			facts[name] = value
		}
	}

	return facts
}

// A daemon that an administrator starts from a root shell by hand has the
// terminal of that shell as its controlling terminal. A command it runs as the
// user of a game server starts a session of its own, which has none: in the
// session of the daemon, the command could open the terminal as /dev/tty and
// put input into it with TIOCSTI, which the root shell then reads as typed by
// root. Without a controlling terminal there is no terminal to open, and
// TIOCSTI takes no other.
func TestExecWithWriterArgsAsRoot_CommandOfAnotherUserHasNoControllingTerminal(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("running a command as another user requires root")
	}

	account, err := user.Lookup("nobody")
	if err != nil {
		t.Skipf("the user nobody is not there: %v", err)
	}

	terminal := givenTerminal(t)

	testBinary, err := os.Executable()
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	var stdout, stderr bytes.Buffer

	daemon := exec.CommandContext(ctx, testBinary)
	daemon.Env = append(os.Environ(), daemonInATerminalEnv+"="+account.Uid+":"+account.Gid)
	daemon.Stdin = terminal
	daemon.Stdout = &stdout
	daemon.Stderr = &stderr
	// The daemon stands in for a root login shell and for the daemon started
	// from it: it leads a session whose controlling terminal is the terminal.
	daemon.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}

	require.NoError(t, daemon.Run(), stderr.String())

	var report terminalReport
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &report), stdout.String())

	t.Logf("the daemon leads session %d, the command run as uid %s printed:\n%s", report.Session, account.Uid, report.Output)

	require.Empty(t, report.TerminalError, "the daemon has the terminal as its controlling terminal")
	require.Empty(t, report.Error)
	require.Equal(t, 0, report.Code, report.Output)

	facts := factsOf(report.Output)
	require.NotEmpty(t, facts["pid"], report.Output)

	assert.Equal(t, account.Uid, facts["uid"], report.Output)
	assert.Equal(t, facts["pid"], facts["session"], "the command leads a session of its own:\n%s", report.Output)
	assert.NotEqual(t, strconv.Itoa(report.Session), facts["session"], "the command is out of the session of the daemon")
	assert.Equal(t, facts["pid"], facts["pgrp"], "the command leads a process group of its own:\n%s", report.Output)
	assert.Equal(t, "0", facts["tty"], "the command has no controlling terminal:\n%s", report.Output)
	assert.NotContains(t, report.Output, "opened /dev/tty")
	assert.Contains(t, report.Output, "/dev/tty: No such device or address", "opening /dev/tty fails with ENXIO")
}
