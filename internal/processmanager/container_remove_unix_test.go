//go:build linux || darwin

package processmanager

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/gameap/daemon/internal/app/config"
	"github.com/gameap/daemon/internal/app/contracts"
	"github.com/gameap/daemon/internal/app/domain"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Every removal of an installation container takes with it the anonymous
// volumes the engine created for the container, the volumes its image
// declares: the container that ran, however the installation ends, and one an
// earlier installation may have left under its name. Docker reads that from v,
// the libpod endpoint of Podman from volumes, see removesVolumes.
func TestContainerInstall_RemovesTheContainerWithItsAnonymousVolumes(t *testing.T) {
	t.Parallel()

	endings := map[string]struct {
		exitCode int
		failOn   string
		cancel   bool
	}{
		"success":                  {},
		"failure":                  {exitCode: 1},
		"cancelled":                {cancel: true},
		"script_not_copied":        {failOn: "archive"},
		"container_does_not_start": {failOn: "start"},
	}

	for endingName, ending := range endings {
		for engineName, newEngine := range containerEngines {
			t.Run(endingName+"/"+engineName, func(t *testing.T) {
				t.Parallel()

				stand := givenContainerInstallStand(t, "", map[string]string{keyDockerInstallationUser: "1000:1000"})
				stand.engine.exitCode = ending.exitCode
				stand.engine.failOn = ending.failOn

				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()

				if ending.cancel {
					stand.engine.waiting = make(chan struct{})

					go func() {
						<-stand.engine.waiting
						cancel()
					}()
				}

				_, err, out := stand.install(t, ctx, newEngine)

				if endingName == "success" {
					require.NoError(t, err, out)
				} else {
					require.Error(t, err, out)
				}

				seen := stand.engine.seen()
				assert.Equal(t, []string{"remove-stale", "remove"}, slices.DeleteFunc(seen.events, func(event string) bool {
					return event != "remove-stale" && event != "remove"
				}), "the container an earlier installation may have left, and the one that was created, are removed")
				assert.Empty(t, seen.volumesKept, "their anonymous volumes go with them")
			})
		}
	}
}

// The container of a game server is removed with the anonymous volumes the
// engine created for it once the server stops, before the server starts, and
// when the server is deleted: the daemon starts no container it removed again,
// and the next container of the image gets volumes of its own. Each removal is
// forced where it was before: all of them on Podman, and on Docker all but the
// one after the server stopped.
func TestGameContainer_RemovedWithItsAnonymousVolumes(t *testing.T) {
	t.Parallel()

	type operation func(contracts.ProcessManager, context.Context, *domain.Server, io.Writer) (domain.Result, error)

	server := createContainerTestServer(map[string]string{}, map[string]any{}, "")
	name, legacyName := server.XID(), server.UUID()
	require.NotEqual(t, name, legacyName, "the container of the server has a legacy name besides its own")

	removed := func(force bool, names ...string) []containerRemoval {
		removals := make([]containerRemoval, 0, len(names))
		for _, n := range names {
			removals = append(removals, containerRemoval{name: n, force: force, volumes: true})
		}

		return removals
	}

	tests := []struct {
		name string
		run  operation
		want map[string][]containerRemoval
	}{
		{
			name: "start",
			run:  contracts.ProcessManager.Start,
			want: map[string][]containerRemoval{
				"docker": removed(true, name, legacyName),
				"podman": removed(true, name, legacyName),
			},
		},
		{
			name: "stop",
			run:  contracts.ProcessManager.Stop,
			want: map[string][]containerRemoval{
				"docker": removed(false, name),
				"podman": removed(true, name),
			},
		},
		{
			name: "restart",
			run:  contracts.ProcessManager.Restart,
			want: map[string][]containerRemoval{
				"docker": append(removed(false, name), removed(true, name, legacyName)...),
				"podman": removed(true, name, name, legacyName),
			},
		},
		{
			name: "uninstall",
			run:  contracts.ProcessManager.Uninstall,
			want: map[string][]containerRemoval{
				"docker": removed(true, name, legacyName),
				"podman": removed(true, name, legacyName),
			},
		},
	}

	for _, tt := range tests {
		for engineName, newEngine := range containerEngines {
			t.Run(tt.name+"/"+engineName, func(t *testing.T) {
				t.Parallel()

				cfg := &config.Config{WorkPath: t.TempDir()}
				cfg.Scripts.Start = config.DefaultGameServerScriptStart

				engine := &gameContainerEngine{name: name}
				pm, ok := newEngine(t, cfg, engine).(contracts.ProcessManager)
				require.True(t, ok)

				out := &bytes.Buffer{}
				result, err := tt.run(pm, context.Background(), server, out)

				require.NoError(t, err, out.String())
				assert.Equal(t, domain.SuccessResult, result, out.String())
				assert.Equal(t, tt.want[engineName], engine.seen())
			})
		}
	}
}

// containerRemoval is a removal of a container as the engine reads the
// request: the container it names, whether it is forced, so that a container
// that still runs is removed too (Docker kills it, Podman stops it first), and
// whether its anonymous volumes are to go with it.
type containerRemoval struct {
	name    string
	force   bool
	volumes bool
}

// gameContainerEngine answers, in the Docker API and in the libpod one, what
// starting, stopping, restarting and deleting a game server asks of a
// container engine, and records the removals it is asked for. The container
// of the server is there under name, and no container under any other.
type gameContainerEngine struct {
	name string

	mu       sync.Mutex
	removals []containerRemoval
}

func (e *gameContainerEngine) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	container := containerNamed(path)

	switch {
	case r.Method == http.MethodDelete && container != "":
		e.mu.Lock()
		e.removals = append(e.removals, containerRemoval{
			name: container, force: engineBool(r, "force"), volumes: removesVolumes(r),
		})
		e.mu.Unlock()

		if container != e.name {
			notFound(w)

			return
		}

		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodGet && container != "" && strings.HasSuffix(path, "/json"):
		if container != e.name {
			notFound(w)

			return
		}

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprintf(w, `{"Id":%q,"Name":"/%s","State":{"Running":true,"Status":"running"}}`,
			fakeContainerID, container)
	case r.Method == http.MethodPost && strings.HasSuffix(path, "/containers/create"):
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = fmt.Fprintf(w, `{"Id":%q,"Warnings":[]}`, fakeContainerID)
	case r.Method == http.MethodPost && (strings.HasSuffix(path, "/start") || strings.HasSuffix(path, "/stop")):
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodGet && strings.Contains(path, "/images/") && strings.HasSuffix(path, "/exists"):
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodGet && strings.Contains(path, "/images/"):
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprintf(w, `{"Id":%q}`, fakeImageID)
	default:
		notFound(w)
	}
}

func (e *gameContainerEngine) seen() []containerRemoval {
	e.mu.Lock()
	defer e.mu.Unlock()

	return slices.Clone(e.removals)
}

// containerNamed returns the container the API path names, the segment after
// /containers/, or "" where the path names none, as /containers/create.
func containerNamed(path string) string {
	_, rest, found := strings.Cut(path, "/containers/")
	if !found {
		return ""
	}

	container, _, _ := strings.Cut(rest, "/")
	if container == "create" || container == "json" {
		return ""
	}

	return container
}
