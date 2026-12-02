package processmanager

import (
	"context"
	"fmt"
	"io"
	"os"
	"sync"
	"time"

	"github.com/gameap/daemon/internal/app/domain"
	"github.com/pkg/errors"
)

// statLog is (*os.File).Stat, a variable so that tests can change a console
// log in the moment the end that is read of it is fixed.
var statLog = (*os.File).Stat

// logEnd is what is read of the console log f: its last limit bytes as the log
// is now, or all of it when it is shorter.
//
// The game server can make its log grow while the daemon reads it: through the
// descriptors its process manager gave it, and by name where the log or its
// directory is open to it. A read to the end of the log would follow the log
// for as long as it grows, and the tenant of the game server decides how long
// that is. What logEnd returns ends where the log ended when it was called,
// however much the log grows during the read, and a log that gets shorter only
// gives less. It is read with ReadAt and leaves the offset of f alone.
func logEnd(f *os.File, limit int64) (*io.SectionReader, error) {
	info, err := statLog(f)
	if err != nil {
		return nil, errors.Wrap(err, "failed to get file stat")
	}

	size := info.Size()

	return io.NewSectionReader(f, max(size-limit, 0), min(size, limit)), nil
}

// copyLogEnd copies the end of the console log f to out, see logEnd.
func copyLogEnd(out io.Writer, f *os.File, limit int64) error {
	end, err := logEnd(f, limit)
	if err != nil {
		return err
	}

	_, err = io.Copy(out, end)
	if err != nil {
		return errors.Wrap(err, "failed to copy file")
	}

	return nil
}

// isCut tells whether end, the end of a log, leaves out the start of the log.
// It then begins inside whatever the log holds there: a line or an entry whose
// beginning is not read.
func isCut(end *io.SectionReader) bool {
	_, off, _ := end.Outer()

	return off > 0
}

// consoleCommandOutputLimit is how much the daemon keeps of what a command that
// prints the console of a game server prints: tmux capture-pane under tmux,
// scripts.get_console under simple. It keeps the end, the part a console
// shows. That is four times the most a console log request is answered with,
// so that such a request, which takes the end of the console, gets what it got
// when the whole output was kept.
const consoleCommandOutputLimit = 4 << 20

// consoleCommandReadLimit is the most the daemon reads of what such a command
// prints, a variable so that tests can print less. A get_console script that
// prints a whole log reads all of it for every console request, and every
// 200 ms while the panel is attached to the console of a simple server. The
// tenant who makes that log grow, sparse and at no cost, would otherwise decide
// how long the daemon reads it.
var consoleCommandReadLimit int64 = 256 << 20

// consoleCommandTimeout is how long a command that prints the console of a
// game server is given, a variable so that tests can wait less.
var consoleCommandTimeout = 10 * time.Second

// consoleOutputCut is the line the console of a command that printed more than
// consoleCommandReadLimit bytes ends with.
const consoleOutputCut = "\nThe command that prints the console printed more than %d bytes: " +
	"the rest of its output is not read\n"

// errConsoleOutputCut is what a write of a command that prints the console
// fails with once the command has printed consoleCommandReadLimit bytes, and
// what the context of the command ends with then.
var errConsoleOutputCut = errors.New("the command that prints the console printed more than is read of it")

// errConsoleReadEnded is what a write of a command that prints the console
// fails with once the read of the console has ended.
var errConsoleReadEnded = errors.New("the console is no longer read")

// consoleCommand runs a command that prints the console of server into out.
type consoleCommand func(ctx context.Context, server *domain.Server, out io.Writer) (domain.Result, error)

// consoleCommandResult is what a consoleCommand returned.
type consoleCommandResult struct {
	result domain.Result
	err    error
}

// readConsoleCommand reads the console of server with read and writes it to
// out: the end of what the command printed, see runConsoleCommand.
func readConsoleCommand(
	ctx context.Context, server *domain.Server, out io.Writer, read consoleCommand,
) (domain.Result, error) {
	console, result, err := runConsoleCommand(ctx, server, read)
	if err != nil {
		return result, err
	}

	err = console.writeTo(out)
	if err != nil {
		return domain.ErrorResult, errors.Wrap(err, "failed to write the console")
	}

	return result, nil
}

// runConsoleCommand reads the console of server with read, which runs a
// command that prints it into the writer it is given.
//
// The tenant of the game server decides what such a command prints and for how
// long: tmux capture-pane gets the pane from a tmux server that runs as the
// user of the game server, and scripts.get_console may be a file of the server
// directory or read one, such as a log the game server makes as long as it
// likes. So:
//
//   - Of what the command prints, the end is kept, its last
//     consoleCommandOutputLimit bytes, as that is what a console shows.
//   - Once the command has printed consoleCommandReadLimit bytes, the writer it
//     prints into fails and the command is stopped. Its console is the end of
//     what it printed until then, and it is cut: it ends with a line that says
//     so, and it counts as read.
//   - A command that has not ended in consoleCommandTimeout is stopped, and the
//     read fails. So does a read of a command that has exited while a process
//     it left behind still holds its output then.
//
// It returns when read does, when the command is stopped for what it printed,
// or once consoleCommandTimeout has passed, whatever holds the output of the
// command then: the executor reads that output for a while longer after the
// command has exited (see components.runCommand), into a writer that takes
// nothing more once the read has returned.
//
// Once ctx has ended, what read returned is returned as it is, and a read that
// has not returned fails with the error of ctx, so that a caller that is no
// longer there sees its own context end.
func runConsoleCommand(
	ctx context.Context, server *domain.Server, read consoleCommand,
) (consoleRead, domain.Result, error) {
	timeoutCtx, cancelTimeout := context.WithTimeout(ctx, consoleCommandTimeout)
	defer cancelTimeout()

	readCtx, stop := context.WithCancelCause(timeoutCtx)
	defer stop(nil)

	output := &consoleCommandOutput{
		tail: consoleTail{limit: consoleCommandOutputLimit},
		left: consoleCommandReadLimit,
		stop: stop,
	}

	done := make(chan consoleCommandResult, 1)

	go func() {
		result, err := read(readCtx, server, output)
		done <- consoleCommandResult{result: result, err: err}
	}()

	res, ended := waitForConsoleCommand(readCtx, done)
	console := output.close()

	switch {
	case ctx.Err() != nil && ended:
		return console, res.result, res.err
	case ctx.Err() != nil:
		return console, domain.ErrorResult, errors.Wrap(ctx.Err(), "console read interrupted")
	case console.cut:
		return console, domain.SuccessResult, nil
	case !ended:
		return console, domain.ErrorResult, errors.Wrapf(
			context.Cause(readCtx), "the console was not read within %s", consoleCommandTimeout,
		)
	case errors.Is(res.err, context.DeadlineExceeded):
		return console, domain.ErrorResult, errors.WithMessagef(
			res.err, "the console was not read within %s", consoleCommandTimeout,
		)
	}

	return console, res.result, res.err
}

// waitForConsoleCommand waits until the command that prints a console has
// returned what it sends to done, or until ctx, the context it runs with, has
// ended, and reports whether it returned. A command that returns in the moment
// ctx ends counts as returned.
func waitForConsoleCommand(
	ctx context.Context, done <-chan consoleCommandResult,
) (consoleCommandResult, bool) {
	select {
	case res := <-done:
		return res, true
	case <-ctx.Done():
	}

	select {
	case res := <-done:
		return res, true
	default:
		return consoleCommandResult{}, false
	}
}

// consoleRead is what was read of the console a command printed.
type consoleRead struct {
	// tail holds the end of what the command printed.
	tail consoleTail
	// printed is how many bytes the command printed, as far as they were read.
	printed int64
	// cut tells that the command printed more than consoleCommandReadLimit
	// bytes, and that the rest of what it printed was not read.
	cut bool
}

// writeTo writes the console to out: the end of what the command printed and,
// when the console is cut, the line that says so.
func (c consoleRead) writeTo(out io.Writer) error {
	err := c.writeLast(out, c.printed)
	if err != nil {
		return err
	}

	if c.cut {
		return c.writeCut(out)
	}

	return nil
}

// writeAfter writes to out what the command printed beyond its first printed
// bytes, as much of it as the console holds, and the line that says that the
// console is cut when it is and was not before, as wasCut tells. That is what
// an attach streams of each read of the console, with printed and wasCut of
// the read before.
func (c consoleRead) writeAfter(out io.Writer, printed int64, wasCut bool) error {
	if c.printed > printed {
		err := c.writeLast(out, c.printed-printed)
		if err != nil {
			return err
		}
	}

	if c.cut && !wasCut {
		return c.writeCut(out)
	}

	return nil
}

// writeLast writes the last n bytes the command printed to out, or as many of
// them as the console holds.
func (c consoleRead) writeLast(out io.Writer, n int64) error {
	older, newer := c.tail.parts()
	skip := int64(len(older)+len(newer)) - n

	for _, part := range [][]byte{older, newer} {
		if skip > 0 {
			left := min(skip, int64(len(part)))
			part = part[left:]
			skip -= left
		}

		if len(part) == 0 {
			continue
		}

		_, err := out.Write(part)
		if err != nil {
			return err
		}
	}

	return nil
}

func (c consoleRead) writeCut(out io.Writer) error {
	_, err := fmt.Fprintf(out, consoleOutputCut, consoleCommandReadLimit)

	return err
}

// consoleCommandOutput takes what a command that prints the console prints: it
// keeps the end of it in tail and counts it. Once the command has printed
// consoleCommandReadLimit bytes, a write of more keeps what fits, stops the
// command with stop and fails with errConsoleOutputCut. Once the read has
// ended, a write fails with errConsoleReadEnded.
//
// The executor writes to it from the goroutine that copies the output of the
// command, which can go on after the read has ended: the lock keeps what it
// writes then out of the console.
type consoleCommandOutput struct {
	mu      sync.Mutex
	tail    consoleTail
	left    int64
	printed int64
	cut     bool
	closed  bool
	stop    context.CancelCauseFunc
}

func (w *consoleCommandOutput) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.closed {
		return 0, errConsoleReadEnded
	}

	if int64(len(p)) <= w.left {
		w.keep(p)

		return len(p), nil
	}

	n := int(w.left)
	w.keep(p[:n])
	w.cut = true
	w.stop(errConsoleOutputCut)

	return n, errConsoleOutputCut
}

func (w *consoleCommandOutput) keep(p []byte) {
	w.tail.write(p)
	w.printed += int64(len(p))
	w.left -= int64(len(p))
}

// close ends the read: whatever the command writes from now on fails and is
// not kept. It returns what was read.
func (w *consoleCommandOutput) close() consoleRead {
	w.mu.Lock()
	defer w.mu.Unlock()

	w.closed = true

	return consoleRead{tail: w.tail, printed: w.printed, cut: w.cut}
}

// consoleTail keeps the last limit bytes written to it, in limit bytes of
// memory at most.
type consoleTail struct {
	limit int
	// buf holds what is kept. Once it holds limit bytes, it is written over in
	// a circle, and the oldest byte it holds is the one at start.
	buf   []byte
	start int
}

func (t *consoleTail) write(p []byte) {
	if len(p) >= t.limit {
		t.reserve(t.limit)
		t.buf = append(t.buf[:0], p[len(p)-t.limit:]...)
		t.start = 0

		return
	}

	if room := t.limit - len(t.buf); room > 0 {
		n := min(room, len(p))
		t.reserve(len(t.buf) + n)
		t.buf = append(t.buf, p[:n]...)
		p = p[n:]
	}

	for len(p) > 0 {
		n := copy(t.buf[t.start:], p)
		p = p[n:]
		t.start = (t.start + n) % t.limit
	}
}

// reserve makes room in buf for n bytes, twice the room buf had each time it
// grows, from 64 KiB up to limit: most consoles are short, and one that is not
// is read every 200 ms while the panel is attached to it.
func (t *consoleTail) reserve(n int) {
	if n <= cap(t.buf) {
		return
	}

	buf := make([]byte, len(t.buf), min(max(2*cap(t.buf), n, 64<<10), t.limit))
	copy(buf, t.buf)
	t.buf = buf
}

// parts returns what is kept, the older part first.
func (t *consoleTail) parts() ([]byte, []byte) {
	return t.buf[t.start:], t.buf[:t.start]
}
