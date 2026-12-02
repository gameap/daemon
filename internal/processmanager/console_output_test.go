package processmanager

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gameap/daemon/internal/app/domain"
	"github.com/pkg/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// changeLogsWhenTheirEndIsFixed calls change with the path and the size of
// every console log right after the end that is read of it is fixed, until the
// test ends. That is the first moment the game server could change its log
// while the daemon reads it.
func changeLogsWhenTheirEndIsFixed(t *testing.T, change func(path string, size int64)) {
	t.Helper()

	original := statLog
	statLog = func(f *os.File) (os.FileInfo, error) {
		info, err := original(f)
		if err == nil {
			change(f.Name(), info.Size())
		}

		return info, err
	}

	t.Cleanup(func() { statLog = original })
}

// logEndTestWriter counts what is written to it and keeps the first keep bytes
// of it, so that a read without a bound neither fills the memory of the test
// nor goes unnoticed.
type logEndTestWriter struct {
	keep    int
	kept    bytes.Buffer
	written int64
}

func (w *logEndTestWriter) Write(p []byte) (int, error) {
	w.written += int64(len(p))

	if room := w.keep - w.kept.Len(); room > 0 {
		w.kept.Write(p[:min(room, len(p))])
	}

	return len(p), nil
}

// logEndTestLines returns numbered lines of prefix, at least size bytes of
// them.
func logEndTestLines(prefix string, size int) string {
	var b strings.Builder

	for i := 0; b.Len() < size; i++ {
		fmt.Fprintf(&b, "%s %d\n", prefix, i)
	}

	return b.String()
}

func writeLogEndTestFile(t *testing.T, content string) *os.File {
	t.Helper()

	path := filepath.Join(t.TempDir(), "console.log")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))

	f, err := os.Open(path)
	require.NoError(t, err)

	t.Cleanup(func() { _ = f.Close() })

	return f
}

func appendToLogEndTestFile(t *testing.T, path, content string) {
	t.Helper()

	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
	require.NoError(t, err)

	_, err = f.WriteString(content)
	require.NoError(t, err)
	require.NoError(t, f.Close())
}

// The game server can make its console log grow while the daemon reads it,
// for as long as it likes. What is read of the log is its end as it was when
// the read began: its last limit bytes at most, however much the log grows
// from that moment on. A log that gets shorter gives what is left of that end.
// systemd, WinSW and shawl read their console logs so.
func TestCopyLogEnd_IsTheEndOfTheLogAsItWasWhenTheReadBegan(t *testing.T) {
	const limit = 30000

	long := logEndTestLines("line", 2*limit)

	cases := []struct {
		name    string
		content string
		change  func(t *testing.T, path string, size int64)
		want    string
	}{
		{
			name:    "a log longer than what is read of it grows",
			content: long,
			change: func(t *testing.T, path string, size int64) {
				t.Helper()
				require.NoError(t, os.Truncate(path, size+64<<20))
			},
			want: long[len(long)-limit:],
		},
		{
			name:    "a log shorter than what is read of it grows",
			content: "the last line\n",
			change: func(t *testing.T, path string, size int64) {
				t.Helper()
				require.NoError(t, os.Truncate(path, size+64<<20))
			},
			want: "the last line\n",
		},
		{
			name:    "a log gets shorter",
			content: long,
			change: func(t *testing.T, path string, size int64) {
				t.Helper()
				require.NoError(t, os.Truncate(path, size-100))
			},
			want: long[len(long)-limit : len(long)-100],
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := writeLogEndTestFile(t, tc.content)
			changeLogsWhenTheirEndIsFixed(t, func(path string, size int64) { tc.change(t, path, size) })

			out := &logEndTestWriter{keep: len(tc.want) + 64}
			err := copyLogEnd(out, f, limit)

			require.NoError(t, err)
			assert.Equal(t, int64(len(tc.want)), out.written, "bytes read from the log")
			assert.Equal(t, tc.want, out.kept.String())
		})
	}

	t.Run("a log that is read as a whole", func(t *testing.T) {
		f := writeLogEndTestFile(t, long)

		out := &logEndTestWriter{keep: len(long)}
		err := copyLogEnd(out, f, int64(len(long)))

		require.NoError(t, err)
		assert.Equal(t, long, out.kept.String())
	})
}

// shawlTestEntries returns n entries of a shawl log, from the first one on,
// whose messages are prefix and their number.
func shawlTestEntries(prefix string, first, n int) string {
	var b strings.Builder

	for i := first; i < first+n; i++ {
		fmt.Fprintf(&b, "2025-11-29 00:07:35 [DEBUG] stdout: \"%s %d\"\n", prefix, i)
	}

	return b.String()
}

// shawlTestMessages returns the messages of the end of the shawl log content
// that is read of it, its last limit bytes, leaving out the entry the end
// begins inside of when that is not the start of the log.
func shawlTestMessages(content string, limit int) []string {
	if len(content) > limit {
		_, content, _ = strings.Cut(content[len(content)-limit:], "\n")
	}

	var messages []string

	for line := range strings.Lines(content) {
		messages = append(messages, parseShawlLogLine(strings.TrimSuffix(line, "\n")))
	}

	return messages
}

// shawl appends what the game server prints to the log as fast as the game
// server prints it. The console of a shawl service is the messages of the end
// of the log as it was when the read began, and so are the lines shown for a
// service that fails to start.
func TestShawlLog_IsReadFromTheEndOfTheLogAsItWasWhenTheReadBegan(t *testing.T) {
	long := shawlTestEntries("line", 0, 2*shawlOutputSizeLimit/40)
	require.Greater(t, len(long), 2*shawlOutputSizeLimit)

	cases := []struct {
		name    string
		content string
	}{
		{name: "a log longer than what is read of it", content: long},
		{name: "a log shorter than what is read of it", content: shawlTestEntries("line", 0, 20)},
	}

	later := shawlTestEntries("later", 0, 2000)

	for _, tc := range cases {
		want := shawlTestMessages(tc.content, shawlOutputSizeLimit)

		t.Run(tc.name+": the console", func(t *testing.T) {
			f := writeLogEndTestFile(t, tc.content)
			changeLogsWhenTheirEndIsFixed(t, func(path string, _ int64) { appendToLogEndTestFile(t, path, later) })

			wantOut := strings.Join(want, "\n") + "\n"
			out := &logEndTestWriter{keep: len(wantOut) + 64}
			err := writeShawlLogEnd(out, f)

			require.NoError(t, err)
			assert.Equal(t, wantOut, out.kept.String())
			assert.Equal(t, int64(len(wantOut)), out.written)
		})

		t.Run(tc.name+": the lines of a failed start", func(t *testing.T) {
			f := writeLogEndTestFile(t, tc.content)
			changeLogsWhenTheirEndIsFixed(t, func(path string, _ int64) { appendToLogEndTestFile(t, path, later) })

			lines, err := shawlLogTail(f)

			require.NoError(t, err)
			assert.Equal(t, want[max(len(want)-shawlLogTailLines, 0):], lines)
		})
	}
}

// consoleTestCaller returns a context that ends after a while in any case, so
// that a console read without a bound fails the test instead of hanging it.
func consoleTestCaller(t *testing.T, after time.Duration) context.Context {
	t.Helper()

	ctx, cancel := context.WithCancel(context.Background())
	timer := time.AfterFunc(after, cancel)

	t.Cleanup(func() {
		timer.Stop()
		cancel()
	})

	return ctx
}

// setConsoleCommandTimeout has the commands that print a console stopped after
// timeout until the test ends.
func setConsoleCommandTimeout(t *testing.T, timeout time.Duration) {
	t.Helper()

	original := consoleCommandTimeout
	consoleCommandTimeout = timeout

	t.Cleanup(func() { consoleCommandTimeout = original })
}

// setConsoleCommandReadLimit has the daemon read limit bytes at most of what a
// command that prints a console prints, until the test ends.
func setConsoleCommandReadLimit(t *testing.T, limit int64) {
	t.Helper()

	original := consoleCommandReadLimit
	consoleCommandReadLimit = limit

	t.Cleanup(func() { consoleCommandReadLimit = original })
}

// consoleTestCut is the line a console that is cut ends with.
func consoleTestCut() string {
	return fmt.Sprintf(consoleOutputCut, consoleCommandReadLimit)
}

// assertSameConsole compares two consoles of megabytes without printing them
// whole when they differ.
func assertSameConsole(t *testing.T, want, got string) {
	t.Helper()

	if want == got {
		return
	}

	i := 0
	for i < len(want) && i < len(got) && want[i] == got[i] {
		i++
	}

	excerpt := func(s string, from int) string { return s[min(from, len(s)):min(from+80, len(s))] }

	assert.Fail(t, "the console is not the one expected", "want %d bytes, got %d; from byte %d on, "+
		"want %q, got %q; got ends with %q",
		len(want), len(got), i, excerpt(want, i), excerpt(got, i), excerpt(got, len(got)-80),
	)
}

// consoleTestChunkSizes are the sizes of the writes of a command that prints a
// console in the tests, one after the other, uneven, so that what is kept of
// them wraps around at another place each time.
var consoleTestChunkSizes = []int{1, 4093, 65536, 777, 1 << 20, 32768, 3}

// consoleTestCommand is a command that prints content as a console, in writes
// of consoleTestChunkSizes, and returns result. A failed write ends it as
// SIGPIPE ends a command that ignores it: it keeps the error of that write,
// waits until its context ends, and returns no error and the exit code -1, as
// the executor does for a command that a signal ended.
type consoleTestCommand struct {
	content string
	result  domain.Result

	// writeErr is the error of the write that failed, and stopped what the
	// context ended with then. They are set once ended is closed.
	writeErr error
	stopped  error
	ended    chan struct{}
}

func newConsoleTestCommand(content string, result domain.Result) *consoleTestCommand {
	return &consoleTestCommand{content: content, result: result, ended: make(chan struct{})}
}

func (c *consoleTestCommand) run(ctx context.Context, _ *domain.Server, out io.Writer) (domain.Result, error) {
	defer close(c.ended)

	content := c.content

	for i := 0; len(content) > 0; i++ {
		if ctx.Err() != nil {
			return domain.ErrorResult, errors.Wrap(ctx.Err(), "command interrupted")
		}

		n := min(consoleTestChunkSizes[i%len(consoleTestChunkSizes)], len(content))

		_, err := io.WriteString(out, content[:n])
		if err != nil {
			c.writeErr = err
			<-ctx.Done()
			c.stopped = context.Cause(ctx)

			return domain.Result(-1), nil
		}

		content = content[n:]
	}

	return c.result, nil
}

// wait waits until the command has returned, which it can do after the read of
// the console has.
func (c *consoleTestCommand) wait(t *testing.T) {
	t.Helper()

	select {
	case <-c.ended:
	case <-time.After(10 * time.Second):
		require.FailNow(t, "the command that prints the console did not return")
	}
}

// waitForConsoleEnd is a read of a console whose command prints nothing more
// and does not end until it is stopped.
func waitForConsoleEnd(ctx context.Context, _ *domain.Server, _ io.Writer) (domain.Result, error) {
	<-ctx.Done()

	return domain.ErrorResult, errors.Wrap(ctx.Err(), "command interrupted")
}

// A console shows the end of what prints it, and so does every console log
// request, which takes the end of the console. Of what a command that prints
// the console of a game server prints, the daemon keeps the end, its last
// consoleCommandOutputLimit bytes, however long the console is, and in no more
// memory than that.
func TestReadConsoleCommand_KeepsTheEndOfWhatTheCommandPrints(t *testing.T) {
	long := logEndTestLines("line", 3*consoleCommandOutputLimit/2)

	cases := []struct {
		name    string
		content string
		want    string
	}{
		{name: "a console longer than what is kept", content: long, want: long[len(long)-consoleCommandOutputLimit:]},
		{
			name:    "a console as long as what is kept",
			content: long[:consoleCommandOutputLimit],
			want:    long[:consoleCommandOutputLimit],
		},
		{name: "a console that fits", content: "the console\n", want: "the console\n"},
		{name: "no console", content: "", want: ""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cmd := newConsoleTestCommand(tc.content, domain.Result(7))
			out := &logEndTestWriter{keep: len(tc.want) + 1024}

			result, err := readConsoleCommand(consoleTestCaller(t, 5*time.Second), nil, out, cmd.run)

			require.NoError(t, err)
			assert.Equal(t, domain.Result(7), result)
			assert.Equal(t, int64(len(tc.want)), out.written)
			assertSameConsole(t, tc.want, out.kept.String())
		})
	}

	t.Run("a write longer than what is kept", func(t *testing.T) {
		out := &logEndTestWriter{keep: consoleCommandOutputLimit + 1024}

		result, err := readConsoleCommand(
			consoleTestCaller(t, 5*time.Second), nil, out,
			func(_ context.Context, _ *domain.Server, out io.Writer) (domain.Result, error) {
				_, err := io.WriteString(out, "the first line\n")
				if err == nil {
					_, err = io.WriteString(out, long)
				}

				return domain.SuccessResult, err
			},
		)

		require.NoError(t, err)
		assert.Equal(t, domain.SuccessResult, result)
		assertSameConsole(t, long[len(long)-consoleCommandOutputLimit:], out.kept.String())
	})

	// A short console takes little memory, and while the panel is attached to
	// the console of a simple server, it is read every 200 ms.
	t.Run("in no more memory than what is kept", func(t *testing.T) {
		short := consoleTail{limit: consoleCommandOutputLimit}
		short.write([]byte("the console\n"))
		assert.LessOrEqual(t, cap(short.buf), 64<<10)

		tail := consoleTail{limit: consoleCommandOutputLimit}
		written := 0

		for i := 0; written < len(long); i++ {
			n := min(consoleTestChunkSizes[i%len(consoleTestChunkSizes)], len(long)-written)
			tail.write([]byte(long[written : written+n]))
			written += n

			require.LessOrEqual(t, cap(tail.buf), consoleCommandOutputLimit, "after %d bytes written", written)
		}

		older, newer := tail.parts()
		assertSameConsole(t, long[len(long)-consoleCommandOutputLimit:], string(older)+string(newer))
	})
}

// A command that prints the console of a game server runs as the user of the
// game server, whose tenant decides how much it prints, a log that a sparse
// file makes as long as it likes included. The daemon reads
// consoleCommandReadLimit bytes of it at most: then the writer the command
// prints into fails, the command is stopped, whether it ends on the failed
// write or not, and its console, the end of what it printed until then, ends
// with a line that says so.
func TestReadConsoleCommand_ReadsNoMoreThanTheReadLimit(t *testing.T) {
	setConsoleCommandReadLimit(t, 3*consoleCommandOutputLimit/2)
	setConsoleCommandTimeout(t, time.Minute)

	readLimit := int(consoleCommandReadLimit)
	long := logEndTestLines("line", readLimit+(1<<20))

	t.Run("a command that prints more", func(t *testing.T) {
		cmd := newConsoleTestCommand(long, domain.SuccessResult)
		out := &logEndTestWriter{keep: consoleCommandOutputLimit + 1024}

		started := time.Now()
		result, err := readConsoleCommand(consoleTestCaller(t, 5*time.Second), nil, out, cmd.run)
		took := time.Since(started)
		cmd.wait(t)

		require.NoError(t, err)
		assert.Equal(t, domain.SuccessResult, result)
		assertSameConsole(t, long[readLimit-consoleCommandOutputLimit:readLimit]+consoleTestCut(), out.kept.String())
		require.ErrorIs(t, cmd.writeErr, errConsoleOutputCut)
		require.ErrorIs(t, cmd.stopped, errConsoleOutputCut, "why the command was stopped")
		assert.Less(t, took, 3*time.Second)
	})

	t.Run("a command that prints as much as is read of it", func(t *testing.T) {
		cmd := newConsoleTestCommand(long[:readLimit], domain.SuccessResult)
		out := &logEndTestWriter{keep: consoleCommandOutputLimit + 1024}

		result, err := readConsoleCommand(consoleTestCaller(t, 5*time.Second), nil, out, cmd.run)
		cmd.wait(t)

		require.NoError(t, err)
		require.NoError(t, cmd.writeErr)
		assert.Equal(t, domain.SuccessResult, result)
		assertSameConsole(t, long[readLimit-consoleCommandOutputLimit:readLimit], out.kept.String())
	})
}

// A command that prints the console of a game server is given
// consoleCommandTimeout. The tenant of the game server decides when it ends,
// and a command that never did held the console request, and every request
// the daemon answers after it, for as long as it ran.
func TestReadConsoleCommand_EndsWithinTheTimeout(t *testing.T) {
	setConsoleCommandTimeout(t, 100*time.Millisecond)

	t.Run("a command that does not end", func(t *testing.T) {
		started := time.Now()
		result, err := readConsoleCommand(consoleTestCaller(t, 5*time.Second), nil, io.Discard, waitForConsoleEnd)
		took := time.Since(started)

		require.ErrorIs(t, err, context.DeadlineExceeded)
		assert.Contains(t, err.Error(), "the console was not read within 100ms")
		assert.Equal(t, domain.ErrorResult, result)
		assert.Less(t, took, 3*time.Second)
	})

	// A process the command left behind can hold its output once the command
	// is stopped, and the executor reads that output for a while longer. The
	// console is given up on all the same, and what is printed after that
	// fails, and is not kept.
	t.Run("a command whose output is held once it is stopped", func(t *testing.T) {
		release := make(chan struct{})
		releaseCommand := sync.OnceFunc(func() { close(release) })
		timer := time.AfterFunc(3*time.Second, releaseCommand)

		t.Cleanup(func() {
			timer.Stop()
			releaseCommand()
		})

		lateWrite := make(chan error, 1)
		out := &logEndTestWriter{keep: 1024}

		started := time.Now()
		result, err := readConsoleCommand(
			consoleTestCaller(t, 5*time.Second), nil, out,
			func(_ context.Context, _ *domain.Server, out io.Writer) (domain.Result, error) {
				<-release

				_, err := io.WriteString(out, "printed once the read has ended\n")
				lateWrite <- err

				return domain.SuccessResult, nil
			},
		)
		took := time.Since(started)
		releaseCommand()

		require.ErrorIs(t, err, context.DeadlineExceeded)
		assert.Contains(t, err.Error(), "the console was not read within 100ms")
		assert.Equal(t, domain.ErrorResult, result)
		assert.Less(t, took, 2*time.Second)
		require.ErrorIs(t, <-lateWrite, errConsoleReadEnded)
		assert.Zero(t, out.written)
	})

	// The caller's context ending is no timeout of the command, whether the
	// caller is gone or its own deadline has passed: the caller sees why its
	// context ended.
	callers := []struct {
		name string
		ctx  func(t *testing.T) context.Context
		want error
	}{
		{
			name: "a caller that is gone",
			ctx:  func(t *testing.T) context.Context { t.Helper(); return consoleTestCaller(t, 100*time.Millisecond) },
			want: context.Canceled,
		},
		{
			name: "a caller whose deadline passes",
			ctx: func(t *testing.T) context.Context {
				t.Helper()

				ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
				t.Cleanup(cancel)

				return ctx
			},
			want: context.DeadlineExceeded,
		},
	}

	for _, caller := range callers {
		t.Run(caller.name+" sees its own context end", func(t *testing.T) {
			setConsoleCommandTimeout(t, time.Minute)

			started := time.Now()
			_, err := readConsoleCommand(caller.ctx(t), nil, io.Discard, waitForConsoleEnd)
			took := time.Since(started)

			require.ErrorIs(t, err, caller.want)
			assert.NotContains(t, err.Error(), "the console was not read within")
			assert.Less(t, took, 3*time.Second)
		})
	}
}
