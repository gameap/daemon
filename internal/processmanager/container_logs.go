//go:build linux || darwin || windows

package processmanager

import (
	"encoding/binary"
	"io"

	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/pkg/errors"
)

const (
	// logFrameHeaderLen is the length of the header before every chunk of a
	// multiplexed log stream, see copyLogFrames.
	logFrameHeaderLen = 8
	// logPieceLen is the most of a chunk copyLogFrames reads and writes at a
	// time.
	logPieceLen = 32 << 10
	// logEngineErrorLen is the most of an error the engine sends in the log
	// stream that copyLogFrames reports.
	logEngineErrorLen = 4 << 10
)

var (
	errLogStreamEngineError = errors.New("the engine sent an error in the logs")
	errLogStreamUnknown     = errors.New("unrecognized stream in the logs")
)

// copyLogFrames copies a multiplexed log stream, which the logs endpoints of
// Docker and Podman answer with for a container without a terminal, to out.
// Every chunk follows a header of 8 bytes: the stream, three bytes left
// unread, and the length of the chunk, big-endian. Stdout and stderr go to
// out in the order they came, and so does stdin, as stdcopy.StdCopy does. An
// error the engine sends in the stream ends the copy with that error.
//
// The engine decides how long a chunk is, and Podman before 4.7 sends a line
// of the output whole, a line the container never ends included. So a chunk
// is passed on as it is read, a piece of at most logPieceLen at a time, and
// copyLogFrames holds no more than that, whatever the engine sends.
// stdcopy.StdCopy holds a whole chunk before it writes any of it.
//
// A stream that ends is the end of the copy, inside a chunk or a header too:
// what came of the chunk has been passed on. A stream that fails fails the
// copy, and out keeps what came before.
func copyLogFrames(out io.Writer, stream io.Reader) error {
	var head [logFrameHeaderLen]byte

	piece := make([]byte, logPieceLen)

	for {
		complete, err := readLogFrameHeader(stream, head[:])
		if err != nil {
			return errors.Wrap(err, "failed to read the header of a chunk of the logs")
		}

		if !complete {
			return nil
		}

		chunk := io.LimitReader(stream, int64(binary.BigEndian.Uint32(head[4:])))

		switch kind := stdcopy.StdType(head[0]); kind {
		case stdcopy.Stdin, stdcopy.Stdout, stdcopy.Stderr:
			if _, err = io.CopyBuffer(out, chunk, piece); err != nil {
				return errors.Wrap(err, "failed to pass a chunk of the logs on")
			}
		case stdcopy.Systemerr:
			message, readErr := io.ReadAll(io.LimitReader(chunk, logEngineErrorLen))
			if readErr != nil {
				return errors.Wrap(readErr, "failed to read the error the engine sent in the logs")
			}

			return errors.Wrapf(errLogStreamEngineError, "%s", message)
		default:
			return errors.Wrapf(errLogStreamUnknown, "stream %d", kind)
		}
	}
}

// readLogFrameHeader reads the header of the next chunk of a log stream into
// head. It reports false when the stream ends first, before the header or
// inside it, which stdcopy.StdCopy takes for the end of the stream as well.
func readLogFrameHeader(stream io.Reader, head []byte) (bool, error) {
	read := 0

	for read < len(head) {
		n, err := stream.Read(head[read:])
		read += n

		switch {
		case errors.Is(err, io.EOF):
			return read == len(head), nil
		case err != nil:
			return false, err
		}
	}

	return true, nil
}
