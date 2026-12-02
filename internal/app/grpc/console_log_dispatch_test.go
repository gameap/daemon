package grpc

import (
	"context"
	"io"
	"sync"
	"testing"
	"time"

	pb "github.com/gameap/gameap/pkg/proto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

// consoleLogAnswerTimeout is how long a test waits for what the daemon should
// do at once or within the timeouts of the test.
const consoleLogAnswerTimeout = 5 * time.Second

// consoleLogTestStream is the gateway stream of a test: Recv gives what is put
// into in, and ends the stream once in is closed.
type consoleLogTestStream struct {
	grpc.ClientStream

	in chan *pb.GatewayMessage
}

func (s *consoleLogTestStream) Recv() (*pb.GatewayMessage, error) {
	msg, ok := <-s.in
	if !ok {
		return nil, io.EOF
	}

	return msg, nil
}

func (s *consoleLogTestStream) Send(*pb.DaemonMessage) error { return nil }

func (s *consoleLogTestStream) CloseSend() error { return nil }

// heldConsoles reads the console of a server only once the server is
// released, as a console that takes long to read does, or until the context
// of the read ends, as the reads of the process managers do.
type heldConsoles struct {
	// entered tells the server of every read that begins.
	entered chan uint64

	mu          sync.Mutex
	released    map[uint64]chan struct{}
	allReleased bool
	reading     map[uint64]int
	most        map[uint64]int
}

func newHeldConsoles() *heldConsoles {
	return &heldConsoles{
		entered:  make(chan uint64, 16),
		released: map[uint64]chan struct{}{},
		reading:  map[uint64]int{},
		most:     map[uint64]int{},
	}
}

// releasedOf is closed once server is released.
func (h *heldConsoles) releasedOf(server uint64) chan struct{} {
	h.mu.Lock()
	defer h.mu.Unlock()

	return h.releasedLocked(server)
}

func (h *heldConsoles) releasedLocked(server uint64) chan struct{} {
	if h.released[server] == nil {
		h.released[server] = make(chan struct{})

		if h.allReleased {
			close(h.released[server])
		}
	}

	return h.released[server]
}

func (h *heldConsoles) release(server uint64) {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.releaseLocked(server)
}

// releaseAll releases every server, those whose console is read later too.
func (h *heldConsoles) releaseAll() {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.allReleased = true

	for server := range h.released {
		h.releaseLocked(server)
	}
}

func (h *heldConsoles) releaseLocked(server uint64) {
	released := h.releasedLocked(server)

	select {
	case <-released:
	default:
		close(released)
	}
}

// mostAtOnce is the most reads of the console of server that ran at once.
func (h *heldConsoles) mostAtOnce(server uint64) int {
	h.mu.Lock()
	defer h.mu.Unlock()

	return h.most[server]
}

func (h *heldConsoles) HandleConsoleLogRequest(
	ctx context.Context, requestID string, req *pb.ConsoleLogRequest,
) (*pb.ConsoleLogResponse, error) {
	server := req.GetServerId()
	released := h.releasedOf(server)

	h.mu.Lock()
	h.reading[server]++
	h.most[server] = max(h.most[server], h.reading[server])
	h.mu.Unlock()

	defer func() {
		h.mu.Lock()
		h.reading[server]--
		h.mu.Unlock()
	}()

	h.entered <- server

	select {
	case <-released:
		return &pb.ConsoleLogResponse{RequestId: requestID, Success: true, Data: []byte(requestID)}, nil
	case <-ctx.Done():
		return &pb.ConsoleLogResponse{RequestId: requestID, Error: ctx.Err().Error()}, nil
	}
}

// consoleLogTestClient is a gateway client of a test that answers console log
// requests with consoles, within timeout, and gives up a read after
// readTimeout. Its receive loop runs until the end of the test, when every
// console is released.
func consoleLogTestClient(
	t *testing.T, consoles *heldConsoles, timeout, readTimeout time.Duration,
) (*GatewayClient, chan<- *pb.GatewayMessage) {
	t.Helper()

	stream := &consoleLogTestStream{in: make(chan *pb.GatewayMessage, 8)}
	c := &GatewayClient{
		consoleLogHandler: consoles,
		consoleLogs:       consoleLogDispatch{timeout: timeout, readTimeout: readTimeout},
		outbound:          make(chan *pb.DaemonMessage, 16),
		shutdown:          make(chan struct{}),
		stream:            stream,
	}

	c.wg.Add(1)

	go c.receiveLoop(context.Background())

	t.Cleanup(func() {
		consoles.releaseAll()
		close(stream.in)
		c.wg.Wait()
	})

	return c, stream.in
}

func consoleLogRequest(requestID string, server uint64) *pb.GatewayMessage {
	return &pb.GatewayMessage{RequestId: requestID, Payload: &pb.GatewayMessage_ConsoleLogRequest{
		ConsoleLogRequest: &pb.ConsoleLogRequest{ServerId: server, MaxBytes: 64 << 10},
	}}
}

// nextAnswer is the next message the daemon sends, or nil when none comes
// within consoleLogAnswerTimeout.
func nextAnswer(c *GatewayClient) *pb.DaemonMessage {
	select {
	case msg := <-c.outbound:
		return msg
	case <-time.After(consoleLogAnswerTimeout):
		return nil
	}
}

// nextConsoleLogAnswers are the next n answers to console log requests, by
// request.
func nextConsoleLogAnswers(t *testing.T, c *GatewayClient, n int) map[string]*pb.ConsoleLogResponse {
	t.Helper()

	answers := map[string]*pb.ConsoleLogResponse{}

	for range n {
		msg := nextAnswer(c)
		require.NotNil(t, msg, "every console log request is answered in time")
		require.NotNil(t, msg.GetConsoleLogResponse())
		assert.Equal(t, msg.GetRequestId(), msg.GetConsoleLogResponse().GetRequestId())

		answers[msg.GetRequestId()] = msg.GetConsoleLogResponse()
	}

	return answers
}

// waitFor waits for a server on events, and fails the test when none comes in
// time.
func waitFor(t *testing.T, events <-chan uint64, what string) uint64 {
	t.Helper()

	select {
	case server := <-events:
		return server
	case <-time.After(consoleLogAnswerTimeout):
		t.Fatal(what)

		return 0
	}
}

// A console log request is answered off the receive loop: however long the
// console of a game server takes to read, the requests behind it are answered
// meanwhile, the status of the node among them.
func TestGatewayClient_ConsoleLogHoldsNothingUp(t *testing.T) {
	t.Parallel()

	consoles := newHeldConsoles()
	c, in := consoleLogTestClient(t, consoles, time.Minute, time.Minute)

	in <- consoleLogRequest("held", 1)
	in <- &pb.GatewayMessage{RequestId: "status", Payload: &pb.GatewayMessage_StatusRequest{
		StatusRequest: &pb.StatusRequest{},
	}}

	status := nextAnswer(c)
	require.NotNil(t, status, "the status of the node is answered while a console is read")
	assert.NotNil(t, status.GetStatusResponse())

	consoles.release(1)

	answers := nextConsoleLogAnswers(t, c, 1)
	require.Contains(t, answers, "held")
	assert.True(t, answers["held"].GetSuccess())
}

// One read of the console of a server runs at a time, and the next request
// waits for it. The consoles of other servers are read meanwhile.
func TestGatewayClient_ConsoleLogOfAServerIsReadOnceAtATime(t *testing.T) {
	t.Parallel()

	consoles := newHeldConsoles()
	c, in := consoleLogTestClient(t, consoles, time.Minute, time.Minute)

	in <- consoleLogRequest("first of 1", 1)
	in <- consoleLogRequest("second of 1", 1)
	in <- consoleLogRequest("of 2", 2)

	waitFor(t, consoles.entered, "the consoles of both servers are read at once")
	waitFor(t, consoles.entered, "the consoles of both servers are read at once")

	select {
	case server := <-consoles.entered:
		t.Fatalf("a second read of the console of server %d began while the first ran", server)
	case <-time.After(200 * time.Millisecond):
	}

	consoles.release(2)
	consoles.release(1)

	answers := nextConsoleLogAnswers(t, c, 3)

	for _, requestID := range []string{"first of 1", "second of 1", "of 2"} {
		require.Contains(t, answers, requestID)
		assert.True(t, answers[requestID].GetSuccess(), requestID)
	}

	assert.Equal(t, 1, consoles.mostAtOnce(1))
}

// A console log request is answered within the timeout, with an error when
// its console was not read in time: one whose read goes on too long, and one
// that waited too long for the read of an earlier request. A read goes on
// after its request was answered, and the next request of its server does not
// read the console again meanwhile: the engine may still be at the first.
func TestGatewayClient_ConsoleLogIsAnsweredWithinTheTimeout(t *testing.T) {
	t.Parallel()

	const timeout = 300 * time.Millisecond

	t.Run("read_too_long", func(t *testing.T) {
		t.Parallel()

		consoles := newHeldConsoles()
		c, in := consoleLogTestClient(t, consoles, timeout, time.Minute)

		in <- consoleLogRequest("slow", 1)

		answers := nextConsoleLogAnswers(t, c, 1)
		require.Contains(t, answers, "slow")
		assert.False(t, answers["slow"].GetSuccess())
		assert.Equal(t, "the console of the server was not read within 300ms", answers["slow"].GetError())
	})

	t.Run("waited_too_long", func(t *testing.T) {
		t.Parallel()

		consoles := newHeldConsoles()
		c, in := consoleLogTestClient(t, consoles, timeout, time.Minute)

		in <- consoleLogRequest("earlier", 1)
		waitFor(t, consoles.entered, "the console is read")

		answers := nextConsoleLogAnswers(t, c, 1)
		require.Contains(t, answers, "earlier")
		assert.Equal(t, "the console of the server was not read within 300ms", answers["earlier"].GetError())

		in <- consoleLogRequest("later", 1)

		answers = nextConsoleLogAnswers(t, c, 1)
		require.Contains(t, answers, "later")
		assert.Equal(t, consoleLogBusy, answers["later"].GetError())

		select {
		case server := <-consoles.entered:
			t.Fatalf("the later request read the console of server %d while the earlier read went on", server)
		default:
		}
	})
}

// A read that does not end is given up after its own timeout, and the next
// request of its server reads the console.
func TestGatewayClient_ConsoleLogReadIsGivenUpAfterItsTimeout(t *testing.T) {
	t.Parallel()

	consoles := newHeldConsoles()
	c, in := consoleLogTestClient(t, consoles, 200*time.Millisecond, 500*time.Millisecond)

	in <- consoleLogRequest("stuck", 1)

	answers := nextConsoleLogAnswers(t, c, 1)
	require.Contains(t, answers, "stuck")
	assert.False(t, answers["stuck"].GetSuccess())

	require.Eventually(t, func() bool {
		c.consoleLogs.mu.Lock()
		defer c.consoleLogs.mu.Unlock()

		return c.consoleLogs.slots[1] == nil
	}, consoleLogAnswerTimeout, time.Millisecond, "the read is given up after its timeout and gives the console back")

	consoles.release(1)
	in <- consoleLogRequest("next", 1)

	answers = nextConsoleLogAnswers(t, c, 1)
	require.Contains(t, answers, "next")
	assert.True(t, answers["next"].GetSuccess())
}
