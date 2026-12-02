//go:build linux || darwin

package processmanager

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"github.com/gameap/daemon/internal/app/config"
	"github.com/gameap/daemon/internal/app/domain"
	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/pkg/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewPodman(t *testing.T) {
	cfg := &config.Config{
		WorkPath: "/tmp/test",
	}

	pm := NewPodman(cfg, nil, nil)

	assert.NotNil(t, pm)
	assert.Equal(t, cfg, pm.cfg)
	assert.NotEmpty(t, pm.socketPath)
	assert.NotNil(t, pm.httpClient)
}

func TestPodman_containerName(t *testing.T) {
	cfg := &config.Config{
		WorkPath: "/tmp/test",
	}
	pm := NewPodman(cfg, nil, nil)

	defaultServer := createPodmanTestServer(nil, nil, nil)

	tests := []struct {
		name           string
		server         *domain.Server
		expectedResult string
	}{
		{
			name: "uses docker_container_name from vars",
			server: createPodmanTestServer(map[string]string{
				"docker_container_name": "my-custom-container",
			}, nil, nil),
			expectedResult: "my-custom-container",
		},
		{
			name:           "uses XID when no custom name",
			server:         defaultServer,
			expectedResult: defaultServer.XID(),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := pm.containerName(tt.server)
			assert.Equal(t, tt.expectedResult, result)
		})
	}
}

func TestPodman_legacyContainerName(t *testing.T) {
	cfg := &config.Config{
		WorkPath: "/tmp/test",
	}
	pm := NewPodman(cfg, nil, nil)

	defaultServer := createPodmanTestServer(nil, nil, nil)

	tests := []struct {
		name           string
		server         *domain.Server
		expectedResult string
	}{
		{
			name: "uses docker_container_name from vars",
			server: createPodmanTestServer(map[string]string{
				"docker_container_name": "my-custom-container",
			}, nil, nil),
			expectedResult: "my-custom-container",
		},
		{
			name:           "uses UUID when no custom name",
			server:         defaultServer,
			expectedResult: defaultServer.UUID(),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := pm.legacyContainerName(tt.server)
			assert.Equal(t, tt.expectedResult, result)
		})
	}
}

func TestPodman_getConfig_priority(t *testing.T) {
	tests := []struct {
		name           string
		serverVars     map[string]string
		gameModMeta    map[string]any
		gameMeta       map[string]any
		pmConfig       map[string]string
		key            string
		expectedResult string
	}{
		{
			name:           "server vars have highest priority",
			serverVars:     map[string]string{"docker_image": "server-image"},
			gameModMeta:    map[string]any{"docker_image": "gamemod-image"},
			gameMeta:       map[string]any{"docker_image": "game-image"},
			pmConfig:       map[string]string{"image": "pm-image"},
			key:            keyPodmanImage,
			expectedResult: "server-image",
		},
		{
			name:           "gamemod metadata second priority",
			serverVars:     nil,
			gameModMeta:    map[string]any{"docker_image": "gamemod-image"},
			gameMeta:       map[string]any{"docker_image": "game-image"},
			pmConfig:       map[string]string{"image": "pm-image"},
			key:            keyPodmanImage,
			expectedResult: "gamemod-image",
		},
		{
			name:           "game metadata third priority",
			serverVars:     nil,
			gameModMeta:    nil,
			gameMeta:       map[string]any{"docker_image": "game-image"},
			pmConfig:       map[string]string{"image": "pm-image"},
			key:            keyPodmanImage,
			expectedResult: "game-image",
		},
		{
			name:           "pm config lowest priority",
			serverVars:     nil,
			gameModMeta:    nil,
			gameMeta:       nil,
			pmConfig:       map[string]string{"image": "pm-image"},
			key:            keyPodmanImage,
			expectedResult: "pm-image",
		},
		{
			name:           "returns empty when not found",
			serverVars:     nil,
			gameModMeta:    nil,
			gameMeta:       nil,
			pmConfig:       nil,
			key:            keyPodmanImage,
			expectedResult: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := &config.Config{
				WorkPath: "/tmp/test",
			}
			cfg.ProcessManager.Config = tt.pmConfig

			pm := NewPodman(cfg, nil, nil)
			server := createPodmanTestServer(tt.serverVars, tt.gameModMeta, tt.gameMeta)

			result := pm.getConfig(server, tt.key)
			assert.Equal(t, tt.expectedResult, result)
		})
	}
}

func TestPodman_buildPortMappings(t *testing.T) {
	cfg := &config.Config{
		WorkPath: "/tmp/test",
	}
	pm := NewPodman(cfg, nil, nil)

	server := createPodmanTestServer(nil, nil, nil)
	portMappings := pm.buildPortMappings(server)

	// Should have: connect TCP, connect UDP, query UDP, rcon TCP
	assert.GreaterOrEqual(t, len(portMappings), 2) // At least connect port TCP+UDP

	// Check connect port is mapped
	found := false
	for _, pm := range portMappings {
		if pm["container_port"] == 27015 {
			found = true
			break
		}
	}
	assert.True(t, found, "connect port should be mapped")
}

func TestPodman_parseExtraVolumes(t *testing.T) {
	cfg := &config.Config{
		WorkPath: "/tmp/test",
	}
	pm := NewPodman(cfg, nil, nil)

	tests := []struct {
		name     string
		input    string
		expected int
	}{
		{
			name:     "json array",
			input:    `["/data:/data", "/logs:/logs:ro"]`,
			expected: 2,
		},
		{
			name:     "comma-separated",
			input:    "/data:/data,/logs:/logs:ro",
			expected: 2,
		},
		{
			name:     "empty",
			input:    "",
			expected: 0,
		},
		{
			name:     "invalid format",
			input:    "invalid",
			expected: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := pm.parseExtraVolumes(tt.input, "/tmp/workdir")
			assert.Len(t, result, tt.expected)
		})
	}
}

func TestIsPodmanNotFoundError(t *testing.T) {
	tests := []struct {
		err      error
		expected bool
	}{
		{nil, false},
		{assert.AnError, false},
		{&podmanTestError{msg: "container not found"}, true},
		{&podmanTestError{msg: "no such container"}, true},
		{&podmanTestError{msg: "no container with"}, true},
		{&podmanTestError{msg: "other error"}, false},
	}

	for _, tt := range tests {
		t.Run("", func(t *testing.T) {
			result := isPodmanNotFoundError(tt.err)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestGetDefaultPodmanSocket(t *testing.T) {
	tests := []struct {
		name     string
		cfg      *config.Config
		expected string
	}{
		{
			name: "uses socket_path from config",
			cfg: &config.Config{
				ProcessManager: struct {
					Name   string            `yaml:"name"`
					Config map[string]string `yaml:"config"`
				}{
					Config: map[string]string{
						"socket_path": "unix:///custom/podman.sock",
					},
				},
			},
			expected: "unix:///custom/podman.sock",
		},
		{
			name:     "falls back to default",
			cfg:      &config.Config{},
			expected: "unix:///run/podman/podman.sock", // or rootless socket depending on UID
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := getDefaultPodmanSocket(tt.cfg)
			if tt.cfg.ProcessManager.Config != nil && tt.cfg.ProcessManager.Config["socket_path"] != "" {
				assert.Equal(t, tt.expected, result)
			} else {
				// For default case, just check it starts with unix://
				assert.Contains(t, result, "unix://")
			}
		})
	}
}

type podmanTestError struct {
	msg string
}

func (e *podmanTestError) Error() string {
	return e.msg
}

func createPodmanTestServer(vars map[string]string, gameModMeta, gameMeta map[string]any) *domain.Server {
	if vars == nil {
		vars = make(map[string]string)
	}
	if gameModMeta == nil {
		gameModMeta = make(map[string]any)
	}
	if gameMeta == nil {
		gameMeta = make(map[string]any)
	}

	return domain.NewServer(
		1,                                     // id
		true,                                  // enabled
		domain.ServerInstalled,                // installStatus
		false,                                 // blocked
		"Test Server",                         // name
		"test-uuid-5678",                      // uuid
		"test5678",                            // uuidShort
		domain.Game{Metadata: gameMeta},       // game
		domain.GameMod{Metadata: gameModMeta}, // gameMod
		"127.0.0.1",                           // ip
		27015,                                 // connectPort
		27016,                                 // queryPort
		27017,                                 // rconPort
		"password",                            // rconPassword
		"/servers/test",                       // dir
		"",                                    // user
		"./game_server -port {port}",          // startCommand
		"",                                    // stopCommand
		"",                                    // forceStopCommand
		"",                                    // restartCommand
		false,                                 // processActive
		time.Time{},                           // lastProcessCheck
		vars,                                  // vars
		domain.Settings{},                     // settings
		time.Time{},                           // updatedAt
		0,                                     // cpuLimit
		0,                                     // ramLimit
	)
}

func TestPodman_buildContainerSpec_processWorkDir(t *testing.T) {
	tests := []struct {
		name                string
		serverVars          map[string]string
		gameModMeta         map[string]any
		expectedWorkDir     string
		expectedMountTarget string
		expectedError       string
	}{
		{
			name:                "defaults_to_container_workdir",
			expectedWorkDir:     "/server",
			expectedMountTarget: "/server",
		},
		{
			name:                "joins_work_dir_from_server_vars",
			serverVars:          map[string]string{"work_dir": "sub"},
			expectedWorkDir:     "/server/sub",
			expectedMountTarget: "/server",
		},
		{
			name:                "joins_work_dir_onto_custom_docker_workdir",
			serverVars:          map[string]string{"work_dir": "bin/x"},
			gameModMeta:         map[string]any{"docker_workdir": "/home/container"},
			expectedWorkDir:     "/home/container/bin/x",
			expectedMountTarget: "/home/container",
		},
		{
			name:          "rejects_work_dir_outside_server_dir",
			serverVars:    map[string]string{"work_dir": "../escape"},
			expectedError: "failed to resolve server process work directory",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := &config.Config{
				WorkPath: "/tmp/test",
				Scripts: config.Scripts{
					Start: "{command}",
				},
			}
			pm := NewPodman(cfg, nil, nil)
			server := createPodmanTestServer(tt.serverVars, tt.gameModMeta, nil)

			spec, err := pm.buildContainerSpec(server)

			if tt.expectedError != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.expectedError)

				return
			}

			require.NoError(t, err)
			assert.Equal(t, tt.expectedWorkDir, spec["work_dir"])

			mounts, ok := spec["mounts"].([]map[string]interface{})
			require.True(t, ok)
			require.Len(t, mounts, 1)
			assert.Equal(t, server.WorkDir(cfg), mounts[0]["source"])
			assert.Equal(t, tt.expectedMountTarget, mounts[0]["destination"])
		})
	}
}

func TestPodman_buildContainerSpec_placeholdersUseContainerPaths(t *testing.T) {
	cfg := &config.Config{
		WorkPath: "/tmp/test",
		Scripts: config.Scripts{
			Start: "{command} --root {dir} --cwd {work_dir}",
		},
	}
	pm := NewPodman(cfg, nil, nil)
	server := createPodmanTestServer(map[string]string{"work_dir": "sub"}, nil, nil)

	spec, err := pm.buildContainerSpec(server)

	require.NoError(t, err)
	assert.Equal(t,
		[]string{"./game_server", "-port", "27015", "--root", "/server", "--cwd", "/server/sub"},
		spec["command"],
	)
}

// The libpod wait endpoint answers with the bare exit code, the
// Docker-compatible one with an object.
func TestParsePodmanExitCode(t *testing.T) {
	t.Parallel()

	tests := []struct {
		body string
		want int
	}{
		{body: "0\n", want: 0},
		{body: "137", want: 137},
		{body: `{"StatusCode":2}`, want: 2},
		{body: `{"StatusCode":0,"Error":null}`, want: 0},
	}

	for _, tt := range tests {
		got, err := parsePodmanExitCode([]byte(tt.body))

		require.NoError(t, err, tt.body)
		assert.Equal(t, tt.want, got, tt.body)
	}

	_, err := parsePodmanExitCode([]byte("exited"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), `failed to decode wait response "exited"`)
}

// libpodLogs answers the request for the output with parts, sent one by one,
// apart in time, so that the daemon reads them apart.
func libpodLogs(parts ...[]byte) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)

		flusher, _ := w.(http.Flusher)

		for i, part := range parts {
			if i > 0 {
				time.Sleep(10 * time.Millisecond)
			}

			_, _ = w.Write(part)

			if flusher != nil {
				flusher.Flush()
			}
		}
	}
}

// podmanLogStream is what the logs endpoint answers with, in parts, and the
// output the daemon makes of it.
type podmanLogStream struct {
	parts [][]byte
	want  string
}

func podmanLogStreams() map[string]podmanLogStream {
	split := logFrame(stdcopy.Stdout, "Downloading the game files\n")

	return map[string]podmanLogStream{
		"stdout_and_stderr_with_an_empty_chunk_and_one_cut_across_reads": {
			parts: [][]byte{
				slices.Concat(
					logFrame(stdcopy.Stdout, "Installing\n"),
					logFrame(stdcopy.Stderr, "debconf: unable to initialize frontend\n"),
				),
				logFrame(stdcopy.Stdout, ""),
				split[:3],
				split[3:14],
				split[14:],
				logFrame(stdcopy.Stderr, "done\n"),
			},
			want: "Installing\ndebconf: unable to initialize frontend\nDownloading the game files\ndone\n",
		},
		"starting_with_an_empty_chunk": {
			parts: [][]byte{logFrame(stdcopy.Stderr, ""), logFrame(stdcopy.Stdout, "ok\n")},
			want:  "ok\n",
		},
		"plain": {
			parts: [][]byte{[]byte("output of "), []byte("the script\n")},
			want:  "output of the script\n",
		},
		"plain_and_shorter_than_a_header": {
			parts: [][]byte{[]byte("ok\n")},
			want:  "ok\n",
		},
		"nothing": {},
	}
}

// The logs endpoint of Podman puts a header before every chunk of the output.
// The console gets the output without them, stdout and stderr in the order
// they came, however the chunks arrive. Output without headers is passed on as
// it is.
func TestPodman_GetOutputTakesTheHeadersOutOfTheLogStream(t *testing.T) {
	t.Parallel()

	for name, stream := range podmanLogStreams() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			engine := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/logs") {
					libpodLogs(stream.parts...)(w, r)

					return
				}

				notFound(w)
			})

			pm, ok := containerEngines["podman"](t, &config.Config{}, engine).(*Podman)
			require.True(t, ok)

			out := &bytes.Buffer{}
			server := createContainerTestServer(map[string]string{}, map[string]any{}, "")

			result, err := pm.GetOutput(context.Background(), server, out)

			require.NoError(t, err)
			assert.Equal(t, domain.SuccessResult, result)
			assert.Equal(t, stream.want, out.String())
		})
	}
}

// The output of the installation script reaches the output of the
// installation without the headers of the log stream.
func TestPodmanInstall_WritesTheOutputOfTheScriptWithoutHeaders(t *testing.T) {
	t.Parallel()

	stream := podmanLogStreams()["stdout_and_stderr_with_an_empty_chunk_and_one_cut_across_reads"]
	stand := givenContainerInstallStand(t, "", map[string]string{keyDockerInstallationUser: "1000:1000"})
	stub := libpodWaitStub{engine: stand.engine, logs: libpodLogs(stream.parts...)}

	pm, ok := containerEngines["podman"](t, stand.cfg, &stub).(*Podman)
	require.True(t, ok)

	out := &bytes.Buffer{}
	_, err := pm.Install(context.Background(), stand.server, out)

	require.NoError(t, err, out.String())
	assert.Contains(t, out.String(), stream.want)
	assert.NotContains(t, out.String(), "\x00", "no header reaches the output")
}

// However the reads cut the stream, every chunk reaches the output whole, and
// no header does.
func TestCopyPodmanLogs_ReadsTheStreamInAnyPieces(t *testing.T) {
	t.Parallel()

	for name, stream := range podmanLogStreams() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			out := &bytes.Buffer{}
			err := copyPodmanLogs(out, iotest.OneByteReader(bytes.NewReader(slices.Concat(stream.parts...))))

			require.NoError(t, err)
			assert.Equal(t, stream.want, out.String())
		})
	}
}

// A stream that breaks off fails the copy, and what came before reaches the
// output.
func TestCopyPodmanLogs_StreamBreaksOff(t *testing.T) {
	t.Parallel()

	streams := map[string][]byte{
		"framed": logFrame(stdcopy.Stdout, "Installing\n"),
		"plain":  []byte("Installing\n"),
	}

	for name, before := range streams {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			out := &bytes.Buffer{}
			body := io.MultiReader(bytes.NewReader(before), iotest.ErrReader(errors.New("connection reset by peer")))

			err := copyPodmanLogs(out, body)

			require.Error(t, err)
			assert.Contains(t, err.Error(), "connection reset by peer")
			assert.Equal(t, "Installing\n", out.String())
		})
	}
}

const (
	// podmanLogChunkLen is the most of a line Podman 4.7 and later send in one
	// chunk with the k8s-file log driver, as conmon cuts the output. Podman
	// 4.6 and older join those pieces, see givenLongLogLineInOneChunk.
	podmanLogChunkLen = 8 << 10
	// logPieceMax is the most of the logs the daemon may write at a time: a
	// piece of them, never all.
	logPieceMax = 64 << 10
	// logsPassedOnTimeout is how long the engine of a test waits for the
	// daemon to pass the first part of the logs on before it sends the rest.
	logsPassedOnTimeout = 10 * time.Second
)

// longLogLine is the output of a game server that writes a line it never ends,
// as the logs endpoint of the engine sends it: whole in the tail it answers
// with, however long the line grows. The engine of a test sends it in two
// parts, the first ending with marker. want is the output the daemon makes of
// both.
type longLogLine struct {
	first, rest []byte
	marker      string
	want        []byte
}

// givenLongLogLine is a short line and then one of about size bytes, framed
// the way the libpod logs endpoint of Podman 4.7 and later frames output, in
// chunks of podmanLogChunkLen, or plain.
func givenLongLogLine(size int, framed bool) longLogLine {
	line := longLogLine{marker: "[the first part of the logs]"}

	add := func(part *[]byte, stream stdcopy.StdType, chunk string) {
		line.want = append(line.want, chunk...)

		if framed {
			*part = append(*part, logFrame(stream, chunk)...)
		} else {
			*part = append(*part, chunk...)
		}
	}

	add(&line.first, stdcopy.Stdout, "Server started\n")

	chunks := size / podmanLogChunkLen
	for i := range chunks {
		part := &line.rest
		if i < chunks/8 {
			part = &line.first
		}

		add(part, stdcopy.Stdout, strings.Repeat(string(rune('a'+i%26)), podmanLogChunkLen))

		if i == chunks/8-1 {
			add(part, stdcopy.Stderr, line.marker)
		}
	}

	return line
}

// givenLongLogLineInOneChunk is a short line and then one of size bytes,
// framed the way the logs endpoint of Podman 4.6 and older frames a k8s-file
// line in the tail it answers with: it joins the pieces conmon cut and sends
// the line in one chunk, however long the line grows. The first part the
// engine of a test sends ends inside that chunk.
func givenLongLogLineInOneChunk(size int) longLogLine {
	line := longLogLine{marker: "[the first part of the logs]"}

	text := bytes.Repeat([]byte("a"), size)
	copy(text[size/8-len(line.marker):], line.marker)

	started := logFrame(stdcopy.Stdout, "Server started\n")
	stream := slices.Concat(started, logFrame(stdcopy.Stdout, string(text)), logFrame(stdcopy.Stderr, "END"))
	cut := len(started) + logFrameHeaderLen + size/8

	line.first, line.rest = stream[:cut], stream[cut:]
	line.want = slices.Concat([]byte("Server started\n"), text, []byte("END"))

	return line
}

// logReceiver is what the daemon writes the logs to. It keeps what it is
// written and the most one write held, and closes passedOn once what it has
// been written holds marker.
type logReceiver struct {
	marker   []byte
	passedOn chan struct{}

	mu      sync.Mutex
	got     bytes.Buffer
	largest int
	reached bool
}

func newLogReceiver(marker string) *logReceiver {
	return &logReceiver{marker: []byte(marker), passedOn: make(chan struct{})}
}

func (r *logReceiver) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	from := max(r.got.Len()-len(r.marker)+1, 0)
	r.got.Write(p)
	r.largest = max(r.largest, len(p))

	if !r.reached && bytes.Contains(r.got.Bytes()[from:], r.marker) {
		r.reached = true
		close(r.passedOn)
	}

	return len(p), nil
}

func (r *logReceiver) received() []byte {
	r.mu.Lock()
	defer r.mu.Unlock()

	return bytes.Clone(r.got.Bytes())
}

func (r *logReceiver) largestWrite() int {
	r.mu.Lock()
	defer r.mu.Unlock()

	return r.largest
}

// logsInTwoParts answers the request for the output with the first part of
// line, and with the rest only once out has been written the first part, or
// once logsPassedOnTimeout is over: a daemon that gathers the logs before it
// passes them on writes nothing before it has them all. gaveUp tells that the
// wait was over in vain.
func logsInTwoParts(line longLogLine, out *logReceiver, gaveUp *atomic.Bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(line.first)

		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}

		select {
		case <-out.passedOn:
		case <-r.Context().Done():
			return
		case <-time.After(logsPassedOnTimeout):
			gaveUp.Store(true)
		}

		_, _ = w.Write(line.rest)
	}
}

// A game server can write a line it never ends. The logs endpoint counts lines
// by their newlines and answers with the last ones whole, so such a line comes
// whole, however long it grows. The console gets the output a piece at a time
// as it is read, the first part before the engine sends the rest, and the
// daemon gathers none of it: how much of the end the console keeps is for the
// console to bound.
func TestPodman_GetOutputPassesTheLogsOnAsTheyCome(t *testing.T) {
	t.Parallel()

	for name, framed := range map[string]bool{"framed": true, "plain": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			line := givenLongLogLine(16<<20, framed)
			out := newLogReceiver(line.marker)

			var gaveUp atomic.Bool

			engine := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/logs") {
					logsInTwoParts(line, out, &gaveUp)(w, r)

					return
				}

				notFound(w)
			})

			pm, ok := containerEngines["podman"](t, &config.Config{}, engine).(*Podman)
			require.True(t, ok)

			server := createContainerTestServer(map[string]string{}, map[string]any{}, "")

			result, err := pm.GetOutput(context.Background(), server, out)

			require.NoError(t, err)
			assert.Equal(t, domain.SuccessResult, result)
			assert.False(t, gaveUp.Load(), "the console gets the first part before the engine sends the rest")
			assert.LessOrEqual(t, out.largestWrite(), logPieceMax, "the logs are written a piece at a time")
			assert.True(t, bytes.Equal(line.want, out.received()), "the console gets the whole output, in order")
		})
	}
}

// The output of the installation script reaches the output of the
// installation a piece at a time as it is read, a line the script never ends
// included, and the daemon gathers none of it on the way.
func TestPodmanInstall_PassesTheOutputOfTheScriptOnAsItComes(t *testing.T) {
	t.Parallel()

	line := givenLongLogLine(4<<20, true)
	out := newLogReceiver(line.marker)

	var gaveUp atomic.Bool

	stand := givenContainerInstallStand(t, "", map[string]string{keyDockerInstallationUser: "1000:1000"})
	stub := libpodWaitStub{engine: stand.engine, logs: logsInTwoParts(line, out, &gaveUp)}

	pm, ok := containerEngines["podman"](t, stand.cfg, &stub).(*Podman)
	require.True(t, ok)

	result, err := pm.Install(context.Background(), stand.server, out)

	require.NoError(t, err)
	assert.Equal(t, domain.SuccessResult, result)
	assert.False(t, gaveUp.Load(), "the output gets the first part before the engine sends the rest")
	assert.LessOrEqual(t, out.largestWrite(), logPieceMax, "the logs are written a piece at a time")
	assert.True(t, bytes.Contains(out.received(), line.want), "the output gets the whole output of the script")
	assert.Equal(t,
		[]string{"remove-stale", "create", "archive", "start", "wait", "logs", "remove"},
		stand.engine.seen().events,
	)
}

// Podman 4.6 and older send a k8s-file line in one chunk, however long the
// game server made it. The console gets that chunk a piece at a time as it is
// read, the first part before the engine sends the rest, so the daemon holds
// no more of it than a piece.
func TestPodman_GetOutputPassesALineSentInOneChunkOnInPieces(t *testing.T) {
	t.Parallel()

	line := givenLongLogLineInOneChunk(16 << 20)
	out := newLogReceiver(line.marker)

	var gaveUp atomic.Bool

	engine := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/logs") {
			logsInTwoParts(line, out, &gaveUp)(w, r)

			return
		}

		notFound(w)
	})

	pm, ok := containerEngines["podman"](t, &config.Config{}, engine).(*Podman)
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
// installation a piece at a time as it is read, a line Podman 4.6 and older
// send in one chunk included.
func TestPodmanInstall_PassesALineSentInOneChunkOnInPieces(t *testing.T) {
	t.Parallel()

	line := givenLongLogLineInOneChunk(4 << 20)
	out := newLogReceiver(line.marker)

	var gaveUp atomic.Bool

	stand := givenContainerInstallStand(t, "", map[string]string{keyDockerInstallationUser: "1000:1000"})
	stub := libpodWaitStub{engine: stand.engine, logs: logsInTwoParts(line, out, &gaveUp)}

	pm, ok := containerEngines["podman"](t, stand.cfg, &stub).(*Podman)
	require.True(t, ok)

	result, err := pm.Install(context.Background(), stand.server, out)

	require.NoError(t, err)
	assert.Equal(t, domain.SuccessResult, result)
	assert.False(t, gaveUp.Load(), "the output gets the first part of the chunk before the engine sends the rest")
	assert.LessOrEqual(t, out.largestWrite(), logPieceMax, "the chunk is written a piece at a time")
	assert.True(t, bytes.Contains(out.received(), line.want), "the output gets the whole output of the script")
}
