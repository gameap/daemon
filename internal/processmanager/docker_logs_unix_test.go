//go:build linux || darwin

package processmanager

import (
	"bytes"
	"context"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/gameap/daemon/internal/app/config"
	"github.com/gameap/daemon/internal/app/domain"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// dockerLogsStub stands in front of the fake engine and answers the request
// for the output of the installation container.
type dockerLogsStub struct {
	engine *fakeEngine
	logs   http.HandlerFunc
}

func (s *dockerLogsStub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/containers/"+fakeContainerID+"/logs") {
		s.engine.record("logs")
		s.logs(w, r)

		return
	}

	s.engine.ServeHTTP(w, r)
}

// Docker cuts what a game server writes into messages of at most 16 KiB and
// sends each in a chunk of its own, but an engine that answers in its API
// need not: Podman 4.6 and older send a k8s-file line whole. The console gets
// such a chunk a piece at a time as it is read, the first part before the
// engine sends the rest.
func TestDocker_GetOutputPassesALineSentInOneChunkOnInPieces(t *testing.T) {
	t.Parallel()

	line := givenLongLogLineInOneChunk(16 << 20)
	out := newLogReceiver(line.marker)

	var gaveUp atomic.Bool

	engine := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/_ping"):
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/logs"):
			logsInTwoParts(line, out, &gaveUp)(w, r)
		default:
			notFound(w)
		}
	})

	pm, ok := containerEngines["docker"](t, &config.Config{}, engine).(*Docker)
	require.True(t, ok)

	server := createContainerTestServer(map[string]string{}, map[string]any{}, "")

	result, err := pm.GetOutput(context.Background(), server, out)

	require.NoError(t, err)
	assert.Equal(t, domain.SuccessResult, result)
	assert.False(t, gaveUp.Load(), "the console gets the first part of the chunk before the engine sends the rest")
	assert.LessOrEqual(t, out.largestWrite(), logPieceMax, "the chunk is written a piece at a time")
	assert.True(t, bytes.Equal(line.want, out.received()), "the console gets the whole output, in order")
}

// The output of the installation script reaches the output of the
// installation a piece at a time as it is read, a line the engine sends in
// one chunk included.
func TestDockerInstall_PassesALineSentInOneChunkOnInPieces(t *testing.T) {
	t.Parallel()

	line := givenLongLogLineInOneChunk(4 << 20)
	out := newLogReceiver(line.marker)

	var gaveUp atomic.Bool

	stand := givenContainerInstallStand(t, "", map[string]string{keyDockerInstallationUser: "1000:1000"})
	stub := dockerLogsStub{engine: stand.engine, logs: logsInTwoParts(line, out, &gaveUp)}

	pm, ok := containerEngines["docker"](t, stand.cfg, &stub).(*Docker)
	require.True(t, ok)

	result, err := pm.Install(context.Background(), stand.server, out)

	require.NoError(t, err)
	assert.Equal(t, domain.SuccessResult, result)
	assert.False(t, gaveUp.Load(), "the output gets the first part of the chunk before the engine sends the rest")
	assert.LessOrEqual(t, out.largestWrite(), logPieceMax, "the chunk is written a piece at a time")
	assert.True(t, bytes.Contains(out.received(), line.want), "the output gets the whole output of the script")
	assert.True(t, stand.engine.asked("logs"), "the output of the installation container was asked for")
}
