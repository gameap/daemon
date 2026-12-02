package grpc

import (
	"bytes"
	"context"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/gameap/daemon/internal/app/contracts"
	"github.com/gameap/daemon/internal/app/domain"
	"github.com/gameap/daemon/test/mocks"
	pb "github.com/gameap/gameap/pkg/proto"
	"github.com/pkg/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const attachTestServerID = 7

func attachTestServer() *domain.Server {
	return domain.NewServer(
		attachTestServerID, true, domain.ServerInstalled, false,
		"test", "uuid-7", "uuid-7",
		domain.Game{}, domain.GameMod{},
		"127.0.0.1", 27015, 27016, 27020, "",
		"/srv/test", "gameap",
		"start", "stop", "kill", "restart",
		true, time.Now(),
		nil, nil,
		time.Now(),
		0, 0,
	)
}

// attachTestSender keeps the messages sent to the panel.
type attachTestSender struct {
	mu   sync.Mutex
	msgs []*pb.DaemonMessage
}

func (s *attachTestSender) Send(msg *pb.DaemonMessage) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.msgs = append(s.msgs, msg)
}

func (s *attachTestSender) outputs() int {
	s.mu.Lock()
	defer s.mu.Unlock()

	n := 0

	for _, msg := range s.msgs {
		if msg.GetAttachOutput() != nil {
			n++
		}
	}

	return n
}

func (s *attachTestSender) closed() *pb.AttachClosed {
	s.mu.Lock()
	defer s.mu.Unlock()

	for _, msg := range s.msgs {
		if closed := msg.GetAttachClosed(); closed != nil {
			return closed
		}
	}

	return nil
}

var errAttachTestOutputStillOpen = errors.New("the output was still open")

// attachTestPM is a process manager whose Attach writes to the output until a
// write fails, however long its ctx has ended, as one that does not look at
// its ctx while it copies does. It gives up after giveUp.
type attachTestPM struct {
	contracts.ProcessManager

	giveUp   time.Duration
	attached chan struct{}
	ended    chan struct{}
}

func (pm *attachTestPM) Attach(_ context.Context, _ *domain.Server, _ io.Reader, out io.Writer) error {
	defer close(pm.ended)

	close(pm.attached)

	chunk := bytes.Repeat([]byte("x"), 1024)

	for deadline := time.Now().Add(pm.giveUp); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		if _, err := out.Write(chunk); err != nil {
			return errors.WithMessage(err, "failed to write output")
		}
	}

	return errAttachTestOutputStillOpen
}

// A session the daemon ends, on a detach of the panel, once it has been idle
// for too long, or when the stream to the panel closes, ends even with a
// process manager that goes on writing to its output after its ctx ended: the
// output is closed, and its next write fails.
func TestAttach_SessionTheDaemonEndsStopsAWriterThatIgnoresItsContext(t *testing.T) {
	ends := map[string]func(h *GRPCAttachHandler, sessionID string){
		"detach": func(h *GRPCAttachHandler, sessionID string) {
			h.HandleAttachDetach(context.Background(), &pb.AttachDetach{SessionId: sessionID, Reason: "closed"})
		},
		"idle": func(h *GRPCAttachHandler, _ string) {
			h.idleTimeout = time.Nanosecond
			h.checkIdleSessions()
		},
		"stream closed": func(h *GRPCAttachHandler, _ string) {
			h.CloseAllSessions("stream closed")
		},
	}

	for name, end := range ends {
		t.Run(name, func(t *testing.T) {
			sender := &attachTestSender{}
			pm := &attachTestPM{giveUp: 10 * time.Second, attached: make(chan struct{}), ended: make(chan struct{})}
			h := attachTestHandler(t, pm, sender)

			t.Cleanup(func() {
				select {
				case <-pm.ended:
				case <-time.After(pm.giveUp + 5*time.Second):
					t.Error("Attach did not end")
				}
			})

			select {
			case <-pm.attached:
			case <-time.After(5 * time.Second):
				t.Fatal("the process manager was not attached")
			}

			require.Eventually(t, func() bool { return sender.outputs() > 0 }, 5*time.Second, 10*time.Millisecond)

			end(h, "session")

			select {
			case <-pm.ended:
			case <-time.After(3 * time.Second):
				t.Fatalf("Attach went on writing for 3s after the session ended, %d outputs were sent", sender.outputs())
			}

			closed := sender.waitClosed(t)
			assert.Equal(t, "session", closed.GetSessionId())
			assert.Equal(t, "detached", closed.GetReason())
			assert.Equal(t, int32(0), closed.GetExitCode())

			h.mu.Lock()
			defer h.mu.Unlock()

			assert.Empty(t, h.sessions)
		})
	}

	t.Run("a write that fails while the session goes on", func(t *testing.T) {
		sender := &attachTestSender{}
		attachTestHandler(t, &attachTestErrPM{err: errors.WithMessage(io.ErrClosedPipe, "failed to write output")}, sender)

		closed := sender.waitClosed(t)
		assert.Equal(t, "failed to write output: io: read/write on closed pipe", closed.GetReason())
		assert.Equal(t, int32(-1), closed.GetExitCode())
	})
}

// attachTestHandler attaches to the console of a server through pm, in the
// session "session".
func attachTestHandler(t *testing.T, pm contracts.ProcessManager, sender ResponseSender) *GRPCAttachHandler {
	t.Helper()

	repo := mocks.NewServerRepository()
	require.NoError(t, repo.Save(context.Background(), attachTestServer()))

	h := NewGRPCAttachHandler(repo, pm, sender)
	h.HandleAttachRequest(context.Background(), &pb.AttachRequest{SessionId: "session", ServerId: attachTestServerID})

	return h
}

func (s *attachTestSender) waitClosed(t *testing.T) *pb.AttachClosed {
	t.Helper()

	require.Eventually(t, func() bool { return s.closed() != nil }, 5*time.Second, 10*time.Millisecond)

	return s.closed()
}

// attachTestErrPM is a process manager whose Attach fails with err at once.
type attachTestErrPM struct {
	contracts.ProcessManager

	err error
}

func (pm *attachTestErrPM) Attach(context.Context, *domain.Server, io.Reader, io.Writer) error {
	return pm.err
}
