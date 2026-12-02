package grpc

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"runtime"
	"testing"

	"github.com/gameap/daemon/internal/app/contracts"
	"github.com/gameap/daemon/internal/app/domain"
	"github.com/gameap/daemon/test/mocks"
	pb "github.com/gameap/gameap/pkg/proto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// consoleLogTestPM is a process manager whose console output is output, times
// times over, written in writes of chunk bytes. When it is given, printed is
// called once all of it is written, before GetOutput returns.
type consoleLogTestPM struct {
	contracts.ProcessManager

	output  []byte
	times   int
	chunk   int
	printed func()
}

func (pm *consoleLogTestPM) GetOutput(_ context.Context, _ *domain.Server, out io.Writer) (domain.Result, error) {
	for range max(pm.times, 1) {
		for rest := pm.output; len(rest) > 0; {
			n := min(pm.chunk, len(rest))
			if _, err := out.Write(rest[:n]); err != nil {
				return domain.ErrorResult, err
			}

			rest = rest[n:]
		}
	}

	if pm.printed != nil {
		pm.printed()
	}

	return domain.SuccessResult, nil
}

func consoleLogTestOutput(size int) []byte {
	var b bytes.Buffer

	for i := 0; b.Len() < size; i++ {
		fmt.Fprintf(&b, "line %d\n", i)
	}

	return b.Bytes()[:size]
}

func requestConsoleLog(t *testing.T, pm contracts.ProcessManager, maxBytes int64) []byte {
	t.Helper()

	repo := mocks.NewServerRepository()
	require.NoError(t, repo.Save(context.Background(), attachTestServer()))

	resp, err := NewGRPCConsoleLogHandler(repo, pm).HandleConsoleLogRequest(
		context.Background(), "request", &pb.ConsoleLogRequest{ServerId: attachTestServerID, MaxBytes: maxBytes},
	)
	require.NoError(t, err)
	require.True(t, resp.GetSuccess(), resp.GetError())
	assert.Equal(t, "request", resp.GetRequestId())

	return resp.GetData()
}

// consoleLogPanelMaxBytes is the max_bytes the panel sends.
const consoleLogPanelMaxBytes = 64 << 10

// The console log is the end of the console output, as much of it as the
// request asks for, and never more than consoleLogMaxBytes.
func TestConsoleLog_IsTheEndOfTheOutput(t *testing.T) {
	short := consoleLogTestOutput(1000)
	window := consoleLogTestOutput(30000)
	long := consoleLogTestOutput(200000)
	uneven := consoleLogTestOutput(3000)
	beyondTheCap := consoleLogTestOutput(4*consoleLogMaxBytes + 123)

	tests := []struct {
		name     string
		output   []byte
		chunk    int
		maxBytes int64
		want     []byte
	}{
		{
			name:     "all of the log systemd reads, as the panel asks for",
			output:   window,
			chunk:    32 << 10,
			maxBytes: consoleLogPanelMaxBytes,
			want:     window,
		},
		{
			name:     "the end of more than the panel asks for",
			output:   long,
			chunk:    32 << 10,
			maxBytes: consoleLogPanelMaxBytes,
			want:     long[len(long)-consoleLogPanelMaxBytes:],
		},
		{
			name:     "the end of more than the panel asks for, in small writes",
			output:   long,
			chunk:    100,
			maxBytes: consoleLogPanelMaxBytes,
			want:     long[len(long)-consoleLogPanelMaxBytes:],
		},
		{
			name:     "the end of more than the panel asks for, in one write",
			output:   long,
			chunk:    len(long),
			maxBytes: consoleLogPanelMaxBytes,
			want:     long[len(long)-consoleLogPanelMaxBytes:],
		},
		{
			name:     "the end of an output in writes of uneven sizes",
			output:   uneven,
			chunk:    7,
			maxBytes: 1000,
			want:     uneven[2000:],
		},
		{
			name:   "all of a short output, when all of it is asked for",
			output: short,
			chunk:  32 << 10,
			want:   short,
		},
		{
			name:     "no output",
			maxBytes: consoleLogPanelMaxBytes,
		},
		{
			name:   "the end of an output beyond the cap, when all of it is asked for",
			output: beyondTheCap,
			chunk:  4096,
			want:   beyondTheCap[len(beyondTheCap)-consoleLogMaxBytes:],
		},
		{
			name:     "the end of an output beyond the cap, when more is asked for",
			output:   beyondTheCap,
			chunk:    4096,
			maxBytes: 2 * int64(len(beyondTheCap)),
			want:     beyondTheCap[len(beyondTheCap)-consoleLogMaxBytes:],
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := requestConsoleLog(t, &consoleLogTestPM{output: tt.output, chunk: tt.chunk}, tt.maxBytes)

			assert.Equal(t, len(tt.want), len(got), "bytes in the console log")
			assert.True(t, bytes.Equal(tt.want, got), "the console log is not the end of the output")
		})
	}
}

// liveHeap is how much of the heap is in use once what is not is collected.
func liveHeap() uint64 {
	runtime.GC()

	var stats runtime.MemStats
	runtime.ReadMemStats(&stats)

	return stats.HeapAlloc
}

// What a process manager prints for a console log is not kept in memory
// beyond about what the answer holds, however much it prints: the game server
// decides how much there is.
func TestConsoleLog_OutputIsNotKeptBeyondWhatTheAnswerHolds(t *testing.T) {
	const printed = 64 << 20

	chunk := consoleLogTestOutput(consoleLogPanelMaxBytes / 2)

	var inUse uint64

	pm := &consoleLogTestPM{output: chunk, times: printed / len(chunk), chunk: len(chunk)}
	pm.printed = func() { inUse = liveHeap() }

	before := liveHeap()
	got := requestConsoleLog(t, pm, consoleLogPanelMaxBytes)

	assert.True(t, bytes.Equal(append(chunk[:len(chunk):len(chunk)], chunk...), got),
		"the console log is not the end of the output")
	assert.Less(t, int64(inUse)-int64(before), int64(16<<20),
		"bytes of the heap in use once %d bytes were printed for a console log of %d", printed, consoleLogPanelMaxBytes)
}
