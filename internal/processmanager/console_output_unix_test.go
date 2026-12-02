//go:build linux || darwin

package processmanager

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/gameap/daemon/internal/app/components"
	"github.com/gameap/daemon/internal/app/config"
	"github.com/gameap/daemon/internal/app/contracts"
	"github.com/gameap/daemon/internal/app/domain"
	"github.com/pkg/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// tmuxConsoleTestExecutor stands in for tmux and its server: it runs every
// command with run. As the executor of the daemon does, it starts no command
// once ctx has ended, passes on what a command run with ExecWithWriter prints
// as it is printed, and keeps all that a command run with Exec prints.
type tmuxConsoleTestExecutor struct {
	run func(ctx context.Context, command string, out io.Writer) (int, error)
}

func (e *tmuxConsoleTestExecutor) Exec(
	ctx context.Context, command string, options contracts.ExecutorOptions,
) ([]byte, int, error) {
	var out bytes.Buffer

	exitCode, err := e.ExecWithWriter(ctx, command, &out, options)

	return out.Bytes(), exitCode, err
}

func (e *tmuxConsoleTestExecutor) ExecWithWriter(
	ctx context.Context, command string, out io.Writer, _ contracts.ExecutorOptions,
) (int, error) {
	if err := ctx.Err(); err != nil {
		return -1, errors.Wrap(err, "command interrupted")
	}

	return e.run(ctx, command, out)
}

func (e *tmuxConsoleTestExecutor) ExecArgs(
	_ context.Context, _ []string, _ contracts.ExecutorOptions,
) ([]byte, int, error) {
	return nil, 0, nil
}

func (e *tmuxConsoleTestExecutor) ExecWithWriterArgs(
	_ context.Context, _ []string, _ io.Writer, _ contracts.ExecutorOptions,
) (int, error) {
	return 0, nil
}

func newTmuxConsoleTest(
	t *testing.T, run func(ctx context.Context, command string, out io.Writer) (int, error),
) (*Tmux, *domain.Server) {
	t.Helper()

	cur, err := user.Current()
	require.NoError(t, err)

	executor := &tmuxConsoleTestExecutor{run: run}
	pm := NewTmux(&config.Config{WorkPath: t.TempDir()}, executor, executor)
	server := newServerOfUser(cur.Username)

	// The session is looked for under both names, the way a console is read.
	require.NotEqual(t, pm.sessionName(server), pm.legacySessionName(server))

	return pm, server
}

func isTmuxCommand(command, name string) bool {
	return strings.HasPrefix(command, "tmux "+name+" ")
}

// The pane tmux capture-pane prints comes from a tmux server that runs as the
// user of the game server, which its tenant can resize, or replace with a
// server of its own that prints without end. The console of a tmux server is
// the end of what capture-pane prints, the bottom of the pane, and
// capture-pane is read as far as consoleCommandReadLimit, and no further.
func TestTmux_ConsoleThatIsPrintedWithoutEndIsCut(t *testing.T) {
	setConsoleCommandReadLimit(t, 3*consoleCommandOutputLimit/2)

	readLimit := int(consoleCommandReadLimit)
	pane := logEndTestLines("row", readLimit+(1<<20))
	capture := newConsoleTestCommand(pane, domain.SuccessResult)

	pm, server := newTmuxConsoleTest(t, func(ctx context.Context, command string, out io.Writer) (int, error) {
		if !isTmuxCommand(command, "capture-pane") {
			return 0, nil
		}

		result, err := capture.run(ctx, nil, out)

		return int(result), err
	})

	out := &logEndTestWriter{keep: consoleCommandOutputLimit + 1024}
	result, err := pm.GetOutput(consoleTestCaller(t, 5*time.Second), server, out)
	capture.wait(t)

	require.NoError(t, err)
	assert.Equal(t, domain.SuccessResult, result)
	assertSameConsole(t, pane[readLimit-consoleCommandOutputLimit:readLimit]+consoleTestCut(), out.kept.String())
	require.ErrorIs(t, capture.writeErr, errConsoleOutputCut)
}

// A tmux server of the tenant's own can also keep tmux waiting for an answer
// that never comes, to tmux capture-pane or to the tmux has-session that looks
// for the session before. The console of a tmux server is given
// consoleCommandTimeout, the look for its session included.
func TestTmux_ConsoleThatIsNeverPrintedIsGivenUpOn(t *testing.T) {
	setConsoleCommandTimeout(t, 200*time.Millisecond)

	for _, hangs := range []string{"capture-pane", "has-session"} {
		t.Run(hangs+" does not end", func(t *testing.T) {
			pm, server := newTmuxConsoleTest(t, func(ctx context.Context, command string, _ io.Writer) (int, error) {
				if !isTmuxCommand(command, hangs) {
					return 0, nil
				}

				<-ctx.Done()

				return -1, errors.Wrap(ctx.Err(), "command interrupted")
			})

			started := time.Now()
			_, err := pm.GetOutput(consoleTestCaller(t, 5*time.Second), server, io.Discard)
			took := time.Since(started)

			require.ErrorIs(t, err, context.DeadlineExceeded)
			assert.Contains(t, err.Error(), "the console was not read within 200ms")
			assert.Less(t, took, 3*time.Second)
		})
	}
}

// tmux has-session, which looks for the session of the game server before its
// pane is captured, gets its answer from the same tmux server, which can print
// in it as much as it likes. Only the exit code of has-session counts, and
// nothing it prints is kept.
func TestTmux_SessionProbesOfTheConsoleKeepNothingTheyPrint(t *testing.T) {
	const printed = 32 << 20

	probes := 0
	pm, server := newTmuxConsoleTest(t, func(_ context.Context, command string, out io.Writer) (int, error) {
		if isTmuxCommand(command, "capture-pane") {
			_, err := io.WriteString(out, "the pane\n")

			return 0, err
		}

		if !isTmuxCommand(command, "has-session") {
			return 0, nil
		}

		probes++
		chunk := make([]byte, 64<<10)

		for left := printed; left > 0; left -= len(chunk) {
			if _, err := out.Write(chunk[:min(left, len(chunk))]); err != nil {
				return -1, nil
			}
		}

		return 1, nil
	})

	var out bytes.Buffer

	var before, after runtime.MemStats

	runtime.ReadMemStats(&before)
	result, err := pm.GetOutput(consoleTestCaller(t, 5*time.Second), server, &out)
	runtime.ReadMemStats(&after)

	require.NoError(t, err)
	assert.Equal(t, domain.SuccessResult, result)
	assert.Equal(t, "the pane\n", out.String())
	assert.Equal(t, 2, probes, "has-session runs for the name of the session and for its legacy name")
	assert.Less(t, after.TotalAlloc-before.TotalAlloc, uint64(printed/8), "bytes allocated while the console was read")
}

func newSimpleConsoleTest(t *testing.T, getConsole string) (*Simple, *domain.Server) {
	t.Helper()

	workPath := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(workPath, "servers", "test"), 0o755))

	cfg := &config.Config{WorkPath: workPath}
	cfg.Scripts.Status = "true"
	cfg.Scripts.GetConsole = getConsole
	executor := components.NewCleanExecutor()

	return NewSimple(cfg, executor, executor), newServerOfUser("")
}

// writeSimpleConsoleTestLog writes size bytes of numbered lines to server.log
// in the directory of server, and returns its path and what it holds.
func writeSimpleConsoleTestLog(t *testing.T, pm *Simple, server *domain.Server, size int) (string, string) {
	t.Helper()

	content := logEndTestLines("line", size)[:size]
	path := filepath.Join(server.WorkDir(pm.cfg), "server.log")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))

	return path, content
}

// scripts.get_console runs as the user of the game server and may read what
// the game server writes, a log its tenant can make as long as it likes. The
// daemon reads consoleCommandReadLimit bytes of what the script prints at
// most: then the script is stopped, and its console, the end of what it
// printed until then, ends with a line that says it is cut.
func TestSimple_ConsoleThatIsPrintedWithoutEndIsCut(t *testing.T) {
	setConsoleCommandReadLimit(t, 2*consoleCommandOutputLimit)
	setConsoleCommandTimeout(t, 2*time.Second)

	pm, server := newSimpleConsoleTest(t, "yes 0123456789abcdef")

	readLimit := int(consoleCommandReadLimit)
	line := "0123456789abcdef\n"
	printed := strings.Repeat(line, readLimit/len(line)+1)[:readLimit]
	out := &logEndTestWriter{keep: consoleCommandOutputLimit + 1024}

	started := time.Now()
	result, err := pm.GetOutput(consoleTestCaller(t, 5*time.Second), server, out)
	took := time.Since(started)

	require.NoError(t, err)
	assert.Equal(t, domain.SuccessResult, result)
	assertSameConsole(t, printed[readLimit-consoleCommandOutputLimit:]+consoleTestCut(), out.kept.String())
	assert.Less(t, took, time.Second)
}

// A get_console script that prints a whole log, as `cat server.log` does, gets
// the end of the log to the panel, which asks for the end of the console,
// however much longer than what is kept the log is.
func TestSimple_ConsoleOfALogLongerThanWhatIsKeptIsItsEnd(t *testing.T) {
	pm, server := newSimpleConsoleTest(t, "cat server.log")
	_, log := writeSimpleConsoleTestLog(t, pm, server, 3*consoleCommandOutputLimit/2)

	out := &logEndTestWriter{keep: consoleCommandOutputLimit + 1024}
	result, err := pm.GetOutput(consoleTestCaller(t, 5*time.Second), server, out)

	require.NoError(t, err)
	assert.Equal(t, domain.SuccessResult, result)
	assertSameConsole(t, log[len(log)-consoleCommandOutputLimit:], out.kept.String())
}

// A get_console script that does not end is stopped after
// consoleCommandTimeout.
func TestSimple_ConsoleThatIsNeverPrintedIsGivenUpOn(t *testing.T) {
	setConsoleCommandTimeout(t, 300*time.Millisecond)

	pm, server := newSimpleConsoleTest(t, "sleep 600")

	started := time.Now()
	_, err := pm.GetOutput(consoleTestCaller(t, 5*time.Second), server, io.Discard)
	took := time.Since(started)

	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Contains(t, err.Error(), "the console was not read within 300ms")
	assert.Less(t, took, 3*time.Second)
}

// A get_console script can leave a process behind that holds its output, as
// `sleep 3 &` does, and the executor reads that output for a while after the
// script is stopped. The console is given up on within consoleCommandTimeout
// all the same.
func TestSimple_ConsoleIsGivenUpOnInTimeWhileAProcessLeftBehindHoldsItsOutput(t *testing.T) {
	setConsoleCommandTimeout(t, 300*time.Millisecond)

	pm, server := newSimpleConsoleTest(t, `sh -c "sleep 3 & exec sleep 60"`)

	started := time.Now()
	_, err := pm.GetOutput(consoleTestCaller(t, 10*time.Second), server, io.Discard)
	took := time.Since(started)

	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Contains(t, err.Error(), "the console was not read within 300ms")
	assert.Less(t, took, 2*time.Second)
}

// simpleAttachTestOutput is the output of an attach to the console of a simple
// server. It keeps all that is written to it.
type simpleAttachTestOutput struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (o *simpleAttachTestOutput) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()

	return o.buf.Write(p)
}

func (o *simpleAttachTestOutput) String() string {
	o.mu.Lock()
	defer o.mu.Unlock()

	return o.buf.String()
}

// waitFor waits until n bytes have been written to o, for a few seconds at
// most, and returns what has been written.
func (o *simpleAttachTestOutput) waitFor(n int) string {
	deadline := time.Now().Add(5 * time.Second)

	for {
		got := o.String()
		if len(got) >= n || time.Now().After(deadline) {
			return got
		}

		time.Sleep(20 * time.Millisecond)
	}
}

// attachToSimpleConsoleTest attaches to the console of server until the test
// ends the attach with the function it returns.
func attachToSimpleConsoleTest(t *testing.T, pm *Simple, server *domain.Server) (*simpleAttachTestOutput, func()) {
	t.Helper()

	ctx, cancel := context.WithCancel(context.Background())
	out := &simpleAttachTestOutput{}
	attached := make(chan error, 1)

	go func() { attached <- pm.Attach(ctx, server, strings.NewReader(""), out) }()

	end := sync.OnceFunc(func() {
		cancel()

		select {
		case err := <-attached:
			assert.NoError(t, err)
		case <-time.After(15 * time.Second):
			assert.Fail(t, "the attach did not end")
		}
	})

	t.Cleanup(end)

	return out, end
}

// While the panel is attached to the console of a simple server, the daemon
// reads the console every 200 ms and streams what get_console printed beyond
// what it printed the read before. A script that prints a whole log, as
// `cat server.log` does, keeps streaming what the game server prints, as long
// as the log is shorter than consoleCommandReadLimit, though only the end of
// what the script prints is kept. A longer log is cut, which the attach says
// once.
func TestSimple_AttachStreamsWhatIsPrintedToALogThatIsPrintedWhole(t *testing.T) {
	t.Run("a log longer than what is kept", func(t *testing.T) {
		pm, server := newSimpleConsoleTest(t, "cat server.log")
		path, log := writeSimpleConsoleTestLog(t, pm, server, consoleCommandOutputLimit+(1<<20))
		out, endAttach := attachToSimpleConsoleTest(t, pm, server)

		out.waitFor(consoleCommandOutputLimit)
		appendToLogEndTestFile(t, path, "the line printed once attached\n")
		got := out.waitFor(consoleCommandOutputLimit + len("the line printed once attached\n"))
		endAttach()

		assertSameConsole(t, log[len(log)-consoleCommandOutputLimit:]+"the line printed once attached\n", got)
	})

	t.Run("a log that grows longer than what is read of it", func(t *testing.T) {
		setConsoleCommandReadLimit(t, 1<<20)

		pm, server := newSimpleConsoleTest(t, "cat server.log")
		path, log := writeSimpleConsoleTestLog(t, pm, server, 512<<10)
		out, endAttach := attachToSimpleConsoleTest(t, pm, server)

		out.waitFor(len(log))

		more := logEndTestLines("more", 1<<20)
		appendToLogEndTestFile(t, path, more)

		want := (log + more)[:consoleCommandReadLimit] + consoleTestCut()
		out.waitFor(len(want))
		appendToLogEndTestFile(t, path, "the line printed once the console is cut\n")
		time.Sleep(time.Second)

		got := out.String()
		endAttach()

		assertSameConsole(t, want, got)
	})
}

// slowSimpleConsoleTestCode prints server.log, except for as many reads of the
// console as the file slow next to it has lines: each of them takes a line
// away, prints a line of its own and does not end.
const slowSimpleConsoleTestCode = "if [ -s slow ]; then sed -i.bak 1d slow; " +
	"echo printed by a read that takes too long; exec sleep 60; fi; cat server.log"

// slowSimpleConsoleTestScript is a get_console that runs
// slowSimpleConsoleTestCode.
const slowSimpleConsoleTestScript = `sh -c "` + slowSimpleConsoleTestCode + `"`

// slowDownSimpleConsoleTest has the next n reads of the console of server take
// too long, see slowSimpleConsoleTestScript, and waits until the last of them
// has begun.
func slowDownSimpleConsoleTest(t *testing.T, pm *Simple, server *domain.Server, n int) {
	t.Helper()

	path := filepath.Join(server.WorkDir(pm.cfg), "slow")
	require.NoError(t, os.WriteFile(path, []byte(strings.Repeat("slow\n", n)), 0o600))

	require.Eventually(t, func() bool {
		info, err := os.Stat(path)

		return err == nil && info.Size() == 0
	}, 10*time.Second, 20*time.Millisecond, "the reads that take too long have not begun")
}

// consoleTestSkipped is the line an attached console streams for a read that
// takes too long.
func consoleTestSkipped() string {
	return fmt.Sprintf(consoleReadSkipped, consoleCommandTimeout)
}

// A read of the console that takes longer than consoleCommandTimeout is
// skipped, and the attach goes on, as it did before reads had a time bound.
// The console says once that it was not read in time, until a read ends in
// time again, and the next read that ends in time streams what the console
// printed meanwhile. What the read that took too long printed is not streamed.
func TestSimple_AttachGoesOnAfterReadsThatTakeTooLong(t *testing.T) {
	for _, inARow := range []int{1, attachReadTimeoutsInARow - 1} {
		t.Run(fmt.Sprintf("%d in a row", inARow), func(t *testing.T) {
			setConsoleCommandTimeout(t, 500*time.Millisecond)

			pm, server := newSimpleConsoleTest(t, slowSimpleConsoleTestScript)
			path := filepath.Join(server.WorkDir(pm.cfg), "server.log")
			require.NoError(t, os.WriteFile(path, []byte("first line\n"), 0o600))

			out, endAttach := attachToSimpleConsoleTest(t, pm, server)
			want := "first line\n"
			out.waitFor(len(want))

			slowDownSimpleConsoleTest(t, pm, server, inARow)
			want += consoleTestSkipped()
			out.waitFor(len(want))
			appendToLogEndTestFile(t, path, "second line\n")
			want += "second line\n"
			out.waitFor(len(want))

			// A read has ended in time since, so the console says it again.
			slowDownSimpleConsoleTest(t, pm, server, 1)
			want += consoleTestSkipped()
			out.waitFor(len(want))
			appendToLogEndTestFile(t, path, "third line\n")
			want += "third line\n"
			got := out.waitFor(len(want))
			endAttach()

			assert.Equal(t, want, got)
		})
	}
}

// A get_console that ends at once can leave a process behind that holds its
// output, as `sleep 5 &` does. Its read takes too long all the same, since the
// executor reads that output for a while after the script has exited, and it is
// skipped as well: the attach goes on. The line the console says so with tells
// what is known, that the console was not read in time, and not that the
// script did not end.
func TestSimple_AttachGoesOnAfterAReadWhileAProcessLeftBehindHoldsItsOutput(t *testing.T) {
	// The script has to end well before its read is given up on, also where
	// starting it is slow.
	setConsoleCommandTimeout(t, 2*time.Second)

	pm, server := newSimpleConsoleTest(t, `sh -c "cat server.log; `+
		`if [ -f leave ]; then rm -f leave; echo $$ > script.pid; sleep 5 & fi"`)
	dir := server.WorkDir(pm.cfg)
	path := filepath.Join(dir, "server.log")
	require.NoError(t, os.WriteFile(path, []byte("first line\n"), 0o600))

	out, endAttach := attachToSimpleConsoleTest(t, pm, server)
	want := "first line\n"
	out.waitFor(len(want))

	require.NoError(t, os.WriteFile(filepath.Join(dir, "leave"), nil, 0o600))
	want += "\nThe console was not read within 2s: it is read again\n"
	out.waitFor(len(want))

	pid, err := os.ReadFile(filepath.Join(dir, "script.pid"))
	require.NoError(t, err)
	scriptPID, err := strconv.Atoi(strings.TrimSpace(string(pid)))
	require.NoError(t, err)
	require.ErrorIs(t, syscall.Kill(scriptPID, 0), syscall.ESRCH, "the script that left a process behind is running")

	appendToLogEndTestFile(t, path, "second line\n")
	want += "second line\n"
	got := out.waitFor(len(want))
	endAttach()

	assert.Equal(t, want, got)
}

// A get_console that never ends would keep the panel attached to a console
// that shows nothing. attachReadTimeoutsInARow reads in a row that take too
// long end the attach, with the reason.
func TestSimple_AttachToAConsoleThatIsNeverReadEnds(t *testing.T) {
	setConsoleCommandTimeout(t, 300*time.Millisecond)

	pm, server := newSimpleConsoleTest(t, "sleep 600")
	out := &simpleAttachTestOutput{}
	attached := make(chan error, 1)
	started := time.Now()

	go func() {
		attached <- pm.Attach(consoleTestCaller(t, time.Minute), server, strings.NewReader(""), out)
	}()

	var err error

	select {
	case err = <-attached:
	case <-time.After(30 * time.Second):
		require.FailNow(t, "the attach to a console that is never read has not ended")
	}

	took := time.Since(started)

	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Contains(t, err.Error(), fmt.Sprintf(
		"failed to get output in %d reads in a row: the console was not read within 300ms",
		attachReadTimeoutsInARow,
	))
	assert.GreaterOrEqual(t, took, attachReadTimeoutsInARow*consoleCommandTimeout)
	assert.Equal(t, consoleTestSkipped(), out.String())
}

// A read that fails for another reason than time ends the attach at once,
// also right after a read that took too long and was skipped.
func TestSimple_AttachEndsAtAReadThatFailsOtherwise(t *testing.T) {
	// macOS may take a while to run a program it has not run before.
	setConsoleCommandTimeout(t, 2*time.Second)

	// The script removes itself in a read that ends in time once it finds the
	// file remove, so that the read after it fails, and no read is cut short.
	pm, server := newSimpleConsoleTest(t, "./console.sh")
	dir := server.WorkDir(pm.cfg)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "server.log"), []byte("first line\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "console.sh"), []byte(
		"#!/bin/sh\nif [ -f remove ]; then rm -f remove console.sh; fi\n"+slowSimpleConsoleTestCode+"\n",
	), 0o700))

	out := &simpleAttachTestOutput{}
	attached := make(chan error, 1)

	go func() {
		attached <- pm.Attach(consoleTestCaller(t, time.Minute), server, strings.NewReader(""), out)
	}()

	want := "first line\n"
	require.Equal(t, want, out.waitFor(len(want)))
	slowDownSimpleConsoleTest(t, pm, server, 1)
	want += consoleTestSkipped()
	out.waitFor(len(want))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "remove"), nil, 0o600))

	var err error

	select {
	case err = <-attached:
	case <-time.After(10 * time.Second):
		require.FailNow(t, "the attach to a console that cannot be read has not ended")
	}

	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to get output: failed to exec command: executable file not found")
	assert.NotErrorIs(t, err, context.DeadlineExceeded)
	assert.Equal(t, want, out.String())
}

// deadlineTestContext is a context whose deadline passes once the test calls
// end.
type deadlineTestContext struct {
	context.Context

	done chan struct{}
	end  func()
}

func newDeadlineTestContext(t *testing.T) *deadlineTestContext {
	t.Helper()

	done := make(chan struct{})
	ctx := &deadlineTestContext{
		Context: context.Background(),
		done:    done,
		end:     sync.OnceFunc(func() { close(done) }),
	}

	t.Cleanup(ctx.end)

	return ctx
}

func (c *deadlineTestContext) Done() <-chan struct{} {
	return c.done
}

func (c *deadlineTestContext) Err() error {
	select {
	case <-c.done:
		return context.DeadlineExceeded
	default:
		return nil
	}
}

// A read that the deadline of the caller cuts short did not take too long:
// the attach ends at once, with the error, also right after a read that took
// too long and was skipped.
func TestSimple_AttachEndsAtTheDeadlineOfItsCaller(t *testing.T) {
	setConsoleCommandTimeout(t, time.Second)

	pm, server := newSimpleConsoleTest(t, slowSimpleConsoleTestScript)
	path := filepath.Join(server.WorkDir(pm.cfg), "server.log")
	require.NoError(t, os.WriteFile(path, []byte("first line\n"), 0o600))

	ctx := newDeadlineTestContext(t)
	out := &simpleAttachTestOutput{}
	attached := make(chan error, 1)

	go func() { attached <- pm.Attach(ctx, server, strings.NewReader(""), out) }()

	want := "first line\n"
	out.waitFor(len(want))
	slowDownSimpleConsoleTest(t, pm, server, 2)
	want += consoleTestSkipped()
	ctx.end()

	var err error

	select {
	case err = <-attached:
	case <-time.After(10 * time.Second):
		require.FailNow(t, "the attach whose deadline has passed has not ended")
	}

	require.Error(t, err)
	assert.True(t, strings.HasPrefix(err.Error(), "failed to get output: "), err.Error())
	assert.NotContains(t, err.Error(), "reads in a row")
	assert.NotContains(t, err.Error(), "the console was not read within")
	assert.Equal(t, want, out.String())
}

// A console that is cut stays cut across a read that takes too long: the line
// that says it is cut is streamed once, nothing of the console is streamed
// again, and the attach goes on.
func TestSimple_AttachToACutConsoleGoesOnAfterAReadThatTakesTooLong(t *testing.T) {
	setConsoleCommandReadLimit(t, 1<<20)
	setConsoleCommandTimeout(t, 500*time.Millisecond)

	pm, server := newSimpleConsoleTest(t, slowSimpleConsoleTestScript)
	path, log := writeSimpleConsoleTestLog(t, pm, server, 512<<10)
	out, endAttach := attachToSimpleConsoleTest(t, pm, server)
	out.waitFor(len(log))

	more := logEndTestLines("more", 1<<20)
	appendToLogEndTestFile(t, path, more)
	want := (log + more)[:consoleCommandReadLimit] + consoleTestCut()
	out.waitFor(len(want))

	slowDownSimpleConsoleTest(t, pm, server, 1)
	want += consoleTestSkipped()
	out.waitFor(len(want))
	appendToLogEndTestFile(t, path, "the line printed once the console is cut\n")
	time.Sleep(time.Second)

	got := out.String()
	endAttach()

	assertSameConsole(t, want, got)
}
