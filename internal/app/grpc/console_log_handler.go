package grpc

import (
	"context"

	"github.com/gameap/daemon/internal/app/contracts"
	"github.com/gameap/daemon/internal/app/domain"
	pb "github.com/gameap/gameap/pkg/proto"
	log "github.com/sirupsen/logrus"
)

// consoleLogMaxBytes is the most of the console output a console log request
// is answered with, whatever max_bytes it asks for: the output is read into
// the memory of the daemon, and the game server decides how much there is. The
// panel asks for 64 KiB.
const consoleLogMaxBytes = 1 << 20

type GRPCConsoleLogHandler struct {
	serverRepo     domain.ServerRepository
	processManager contracts.ProcessManager
}

func NewGRPCConsoleLogHandler(
	serverRepo domain.ServerRepository,
	processManager contracts.ProcessManager,
) *GRPCConsoleLogHandler {
	return &GRPCConsoleLogHandler{
		serverRepo:     serverRepo,
		processManager: processManager,
	}
}

func (h *GRPCConsoleLogHandler) HandleConsoleLogRequest(
	ctx context.Context, requestID string, req *pb.ConsoleLogRequest,
) (*pb.ConsoleLogResponse, error) {
	serverID := req.GetServerId()

	logEntry := log.WithFields(log.Fields{
		"request_id": requestID,
		"server_id":  serverID,
	})

	server, err := h.serverRepo.FindByID(ctx, int(serverID))
	if err != nil {
		logEntry.WithError(err).Error("Failed to find server for console log")
		return &pb.ConsoleLogResponse{
			RequestId: requestID,
			Success:   false,
			Error:     "failed to find server",
		}, nil
	}
	if server == nil {
		logEntry.Warn("Server not found for console log")
		return &pb.ConsoleLogResponse{
			RequestId: requestID,
			Success:   false,
			Error:     "server not found",
		}, nil
	}

	tail := newTailWriter(consoleLogLimit(req.GetMaxBytes()))
	_, err = h.processManager.GetOutput(ctx, server, tail)
	if err != nil {
		logEntry.WithError(err).Error("Failed to get console output")
		return &pb.ConsoleLogResponse{
			RequestId: requestID,
			Success:   false,
			Error:     err.Error(),
		}, nil
	}

	return &pb.ConsoleLogResponse{
		RequestId: requestID,
		Success:   true,
		Data:      tail.Bytes(),
	}, nil
}

// consoleLogLimit is how much of the end of the console output a request that
// asks for maxBytes is answered with. Zero and less ask for all of it.
func consoleLogLimit(maxBytes int64) int {
	if maxBytes > 0 && maxBytes < consoleLogMaxBytes {
		return int(maxBytes)
	}

	return consoleLogMaxBytes
}

// tailWriter keeps the last limit bytes written to it, in no more than about
// twice as much memory, however much is written.
type tailWriter struct {
	limit int
	buf   []byte
}

func newTailWriter(limit int) *tailWriter {
	return &tailWriter{limit: limit}
}

func (w *tailWriter) Write(p []byte) (int, error) {
	n := len(p)

	if n >= w.limit {
		w.buf = append(w.buf[:0], p[n-w.limit:]...)

		return n, nil
	}

	if len(w.buf)+n > 2*w.limit {
		kept := copy(w.buf, w.buf[len(w.buf)-(w.limit-n):])
		w.buf = w.buf[:kept]
	}

	w.buf = append(w.buf, p...)

	return n, nil
}

// Bytes returns the last limit bytes written, or all of them when fewer were.
func (w *tailWriter) Bytes() []byte {
	if len(w.buf) > w.limit {
		return w.buf[len(w.buf)-w.limit:]
	}

	return w.buf
}
