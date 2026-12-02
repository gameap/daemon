package grpc

import (
	"context"
	"fmt"
	"sync"
	"time"

	pb "github.com/gameap/gameap/pkg/proto"
	log "github.com/sirupsen/logrus"
)

const (
	// consoleLogTimeout bounds a console log request from the moment it
	// arrives: once it is over, the request is answered with an error, before
	// the panel gives up on it after 30 s.
	consoleLogTimeout = 25 * time.Second
	// consoleLogReadTimeout bounds the read of a console, which goes on after
	// its request was answered: the read keeps the console of its server
	// until it ends, so that the engine is never asked for one console twice
	// at once. Podman 4.6 and older go on joining a log line after the daemon
	// stops waiting for the answer.
	consoleLogReadTimeout = 5 * time.Minute

	consoleLogBusy = "the console of the server is still being read for an earlier request"
)

// consoleLogDispatch runs the console log requests, one read of the console of
// a server at a time. The zero value is ready to use.
type consoleLogDispatch struct {
	// timeout and readTimeout replace consoleLogTimeout and
	// consoleLogReadTimeout when they are set.
	timeout     time.Duration
	readTimeout time.Duration

	mu    sync.Mutex
	slots map[uint64]*consoleLogSlot
}

// consoleLogSlot is held by the read of the console of a server. users counts
// the requests that hold it or wait for it.
type consoleLogSlot struct {
	held  chan struct{}
	users int
}

func (d *consoleLogDispatch) requestTimeout() time.Duration {
	if d.timeout > 0 {
		return d.timeout
	}

	return consoleLogTimeout
}

func (d *consoleLogDispatch) readTimeoutOrDefault() time.Duration {
	if d.readTimeout > 0 {
		return d.readTimeout
	}

	return consoleLogReadTimeout
}

// acquire waits for the slot of the server for as long as ctx lets it. It
// reports whether it got the slot, and returns the function that gives the
// slot back.
func (d *consoleLogDispatch) acquire(ctx context.Context, serverID uint64) (func(), bool) {
	d.mu.Lock()

	if d.slots == nil {
		d.slots = make(map[uint64]*consoleLogSlot)
	}

	slot := d.slots[serverID]
	if slot == nil {
		slot = &consoleLogSlot{held: make(chan struct{}, 1)}
		d.slots[serverID] = slot
	}

	slot.users++

	d.mu.Unlock()

	leave := func() {
		d.mu.Lock()
		defer d.mu.Unlock()

		slot.users--
		if slot.users == 0 {
			delete(d.slots, serverID)
		}
	}

	select {
	case slot.held <- struct{}{}:
		return func() {
			<-slot.held
			leave()
		}, true
	case <-ctx.Done():
		leave()

		return nil, false
	}
}

// runConsoleLog answers a console log request off the receive loop. The game
// server decides how long its console takes to read: Podman 4.6 and older
// join a log line it never ends before they answer, in a time that grows with
// the square of the line, and a tmux server may be its own. On the loop, that
// would hold up every gateway message of the node.
//
// One read of the console of a server runs at a time, and a request waits for
// the read before it. Every request is answered within the timeout, see
// consoleLogTimeout, with an error when its console was not read in time.
func (c *GatewayClient) runConsoleLog(ctx context.Context, requestID string, req *pb.ConsoleLogRequest) {
	if c.consoleLogHandler == nil {
		return
	}

	go func() {
		timeout := c.consoleLogs.requestTimeout()

		answerCtx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()

		release, ok := c.consoleLogs.acquire(answerCtx, req.GetServerId())
		if !ok {
			c.failConsoleLog(ctx, requestID, req, consoleLogBusy)

			return
		}

		read := make(chan *pb.ConsoleLogResponse, 1)

		go func() {
			defer release()

			read <- c.readConsoleLog(ctx, requestID, req)
		}()

		select {
		case resp := <-read:
			if resp != nil {
				c.sendConsoleLog(requestID, resp)
			}
		case <-answerCtx.Done():
			c.failConsoleLog(ctx, requestID, req, fmt.Sprintf("the console of the server was not read within %s", timeout))
		}
	}()
}

// readConsoleLog reads the console of the server of req, within
// consoleLogReadTimeout. It returns nil when the handler fails.
func (c *GatewayClient) readConsoleLog(
	ctx context.Context, requestID string, req *pb.ConsoleLogRequest,
) *pb.ConsoleLogResponse {
	ctx, cancel := context.WithTimeout(ctx, c.consoleLogs.readTimeoutOrDefault())
	defer cancel()

	resp, err := c.consoleLogHandler.HandleConsoleLogRequest(ctx, requestID, req)
	if err != nil {
		log.WithError(err).Error("Failed to handle console log request")

		return nil
	}

	return resp
}

// failConsoleLog answers the request with reason, unless the gateway stream
// the request came on is over.
func (c *GatewayClient) failConsoleLog(
	ctx context.Context, requestID string, req *pb.ConsoleLogRequest, reason string,
) {
	if ctx.Err() != nil {
		return
	}

	log.WithFields(log.Fields{
		"request_id": requestID,
		"server_id":  req.GetServerId(),
	}).Warn("Console log request failed: " + reason)

	c.sendConsoleLog(requestID, &pb.ConsoleLogResponse{RequestId: requestID, Error: reason})
}

func (c *GatewayClient) sendConsoleLog(requestID string, resp *pb.ConsoleLogResponse) {
	c.Send(&pb.DaemonMessage{
		RequestId: requestID,
		Payload: &pb.DaemonMessage_ConsoleLogResponse{
			ConsoleLogResponse: resp,
		},
	})
}
