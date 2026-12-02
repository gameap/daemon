//go:build linux || darwin || windows

package processmanager

import (
	"bytes"
	"encoding/binary"
	"slices"
	"strings"
	"testing"

	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// logFrame is a chunk of output as the logs endpoints of Docker and Podman
// send it: a header that tells the stream it came from and its length, then
// the chunk.
func logFrame(stream stdcopy.StdType, chunk string) []byte {
	frame := make([]byte, logFrameHeaderLen, logFrameHeaderLen+len(chunk))
	frame[0] = byte(stream)
	binary.BigEndian.PutUint32(frame[4:], uint32(len(chunk)))

	return append(frame, chunk...)
}

// pieceRecorder keeps what it is written and the most one write held.
type pieceRecorder struct {
	got     bytes.Buffer
	largest int
}

func (r *pieceRecorder) Write(p []byte) (int, error) {
	r.largest = max(r.largest, len(p))

	return r.got.Write(p)
}

// However long the engine makes a chunk, it is written a piece at a time,
// and the output is the same.
func TestCopyLogFrames_WritesAChunkAPieceAtATime(t *testing.T) {
	t.Parallel()

	line := strings.Repeat("0123456789abcdef", 1<<20)
	stream := slices.Concat(
		logFrame(stdcopy.Stdout, "Server started\n"),
		logFrame(stdcopy.Stdout, line),
		logFrame(stdcopy.Stderr, "END"),
	)

	out := &pieceRecorder{}

	require.NoError(t, copyLogFrames(out, bytes.NewReader(stream)))

	assert.LessOrEqual(t, out.largest, logPieceLen)
	assert.True(t, out.got.String() == "Server started\n"+line+"END", "the output is the chunks, in order")
}

// A stream that ends inside a chunk ends the copy, and what came of the chunk
// has been written. A header it ends inside is not written.
func TestCopyLogFrames_StreamEndsInsideAChunk(t *testing.T) {
	t.Parallel()

	installing := logFrame(stdcopy.Stdout, "Installing\n")
	downloading := logFrame(stdcopy.Stdout, "Downloading the game files\n")

	streams := map[string]struct {
		stream []byte
		want   string
	}{
		"inside_a_chunk": {
			stream: slices.Concat(installing, downloading[:logFrameHeaderLen+12]),
			want:   "Installing\nDownloading ",
		},
		"inside_a_header": {
			stream: slices.Concat(installing, downloading[:5]),
			want:   "Installing\n",
		},
	}

	for name, tt := range streams {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			out := &pieceRecorder{}

			require.NoError(t, copyLogFrames(out, bytes.NewReader(tt.stream)))
			assert.Equal(t, tt.want, out.got.String())
		})
	}
}

// An error the engine sends in the stream, or a stream the copy does not know,
// ends the copy with an error, and what came before has been written. The
// error holds no more of what the engine sent than logEngineErrorLen.
func TestCopyLogFrames_EndsAtWhatIsNotOutput(t *testing.T) {
	t.Parallel()

	installing := logFrame(stdcopy.Stdout, "Installing\n")
	after := logFrame(stdcopy.Stdout, "not written\n")
	long := strings.Repeat("e", 16<<20)

	streams := map[string]struct {
		stream  []byte
		wantErr error
		want    string
	}{
		"error_of_the_engine": {
			stream:  slices.Concat(installing, logFrame(stdcopy.Systemerr, "unable to read the log file"), after),
			wantErr: errLogStreamEngineError,
			want:    "unable to read the log file: the engine sent an error in the logs",
		},
		"long_error_of_the_engine": {
			stream:  slices.Concat(installing, logFrame(stdcopy.Systemerr, long), after),
			wantErr: errLogStreamEngineError,
			want:    long[:logEngineErrorLen] + ": the engine sent an error in the logs",
		},
		"unknown_stream": {
			stream:  slices.Concat(installing, logFrame(7, "?"), after),
			wantErr: errLogStreamUnknown,
			want:    "stream 7: unrecognized stream in the logs",
		},
	}

	for name, tt := range streams {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			out := &pieceRecorder{}

			err := copyLogFrames(out, bytes.NewReader(tt.stream))

			require.ErrorIs(t, err, tt.wantErr)
			assert.True(t, err.Error() == tt.want, "the error is %d bytes long", len(err.Error()))
			assert.Equal(t, "Installing\n", out.got.String())
		})
	}
}
