//go:build linux || darwin

package internal

import (
	"context"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/gameap/daemon/internal/app/config"
	"github.com/gameap/daemon/internal/app/domain"
	"github.com/gameap/daemon/internal/app/fsutil"
	"github.com/gameap/daemon/internal/app/repositories"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// containerEngine is a stand-in for the engine API that counts the containers
// it is asked to create, and the config of the process manager that talks to it.
type containerEngine struct {
	creates *atomic.Int32
	name    string
	config  map[string]string
}

func givenDockerEngine(t *testing.T) containerEngine {
	t.Helper()

	engine := containerEngine{creates: new(atomic.Int32), name: "docker"}

	server := httptest.NewServer(engine.handler())
	t.Cleanup(server.Close)

	engine.config = map[string]string{
		"host":        "tcp://" + server.Listener.Addr().String(),
		"api_version": "1.47",
	}

	return engine
}

func givenPodmanEngine(t *testing.T) containerEngine {
	t.Helper()

	engine := containerEngine{creates: new(atomic.Int32), name: "podman"}

	// The path of a unix socket is limited to about a hundred bytes, which the
	// temporary directory of a test may take up on its own.
	dir, err := os.MkdirTemp("", "podman")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	socket := filepath.Join(dir, "podman.sock")
	listener, err := net.Listen("unix", socket)
	require.NoError(t, err)

	server := httptest.NewUnstartedServer(engine.handler())
	server.Listener = listener
	server.Start()
	t.Cleanup(server.Close)

	engine.config = map[string]string{"socket_path": "unix://" + socket}

	return engine
}

func (e containerEngine) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/_ping"):
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPost &&
			(strings.HasSuffix(r.URL.Path, "/images/create") || strings.HasSuffix(r.URL.Path, "/images/pull")):
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "{\"status\":\"pulled\"}\n")
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/info"):
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "{}")
		case strings.HasSuffix(r.URL.Path, "/containers/create"):
			e.creates.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
}

// The installation by a process manager of the container refuses the steamcmd
// and the tools directory as the directory of a game server, and what a link in
// place of one leads to inside them, as the installer does: it writes its
// script there, runs a container over it and hands the tree to the user of the
// server.
func TestContainer_ProcessManagerRefusesTheDirectoriesOfTheNode(t *testing.T) {
	t.Parallel()

	engines := map[string]func(t *testing.T) containerEngine{
		"docker": givenDockerEngine,
		"podman": givenPodmanEngine,
	}

	tests := []struct {
		name string
		dir  string
		// prepare lays out the links of the work directory.
		prepare func(t *testing.T, work string)
		// afterStart changes the work directory once the daemon has started.
		afterStart func(t *testing.T, work string)
		// reserved is the directory of the node, relative to the work
		// directory, the server directory leads to.
		reserved string
	}{
		{name: "steamcmd_directory", dir: "steamcmd", reserved: "steamcmd"},
		{name: "tools_directory", dir: "tools", reserved: "tools"},
		{
			name: "steamcmd_directory_through_a_link_on_the_way",
			dir:  "linked/steamcmd",
			prepare: func(t *testing.T, work string) {
				t.Helper()

				require.NoError(t, os.Symlink(".", filepath.Join(work, "linked")))
			},
			reserved: "steamcmd",
		},
		{
			name: "link_to_the_steamcmd_directory_in_place_of_the_server_directory",
			dir:  "servers/x",
			prepare: func(t *testing.T, work string) {
				t.Helper()

				require.NoError(t, os.MkdirAll(filepath.Join(work, "servers"), 0o755))
				require.NoError(t, os.Symlink("../steamcmd", filepath.Join(work, "servers", "x")))
			},
			reserved: "steamcmd",
		},
		{
			name: "link_into_the_steamcmd_directory_in_place_of_the_server_directory",
			dir:  "servers/x",
			prepare: func(t *testing.T, work string) {
				t.Helper()

				require.NoError(t, os.MkdirAll(filepath.Join(work, "servers"), 0o755))
				require.NoError(t, os.Symlink("../steamcmd/linux32", filepath.Join(work, "servers", "x")))
			},
			reserved: "steamcmd/linux32",
		},
		{
			name: "link_into_the_tools_directory_in_place_of_the_server_directory",
			dir:  "servers/x",
			prepare: func(t *testing.T, work string) {
				t.Helper()

				require.NoError(t, os.MkdirAll(filepath.Join(work, "servers"), 0o755))
				require.NoError(t, os.Symlink("../tools/bin", filepath.Join(work, "servers", "x")))
			},
			reserved: "tools/bin",
		},
		{
			name: "link_to_the_steamcmd_directory_renamed_aside_after_the_daemon_started",
			dir:  "servers/x",
			afterStart: func(t *testing.T, work string) {
				t.Helper()

				require.NoError(t, os.Rename(filepath.Join(work, "steamcmd"), filepath.Join(work, "steamcmd.old")))
				require.NoError(t, os.MkdirAll(filepath.Join(work, "servers"), 0o755))
				require.NoError(t, os.Symlink("../steamcmd.old", filepath.Join(work, "servers", "x")))
			},
			reserved: "steamcmd.old",
		},
		{
			name: "link_into_the_steamcmd_directory_renamed_aside_after_the_daemon_started",
			dir:  "servers/x",
			afterStart: func(t *testing.T, work string) {
				t.Helper()

				require.NoError(t, os.Rename(filepath.Join(work, "steamcmd"), filepath.Join(work, "steamcmd.old")))
				require.NoError(t, os.MkdirAll(filepath.Join(work, "servers"), 0o755))
				require.NoError(t, os.Symlink("../steamcmd.old/linux32", filepath.Join(work, "servers", "x")))
			},
			reserved: "steamcmd.old/linux32",
		},
	}

	for engineName, givenEngine := range engines {
		for _, tt := range tests {
			t.Run(engineName+"/"+tt.name, func(t *testing.T) {
				t.Parallel()

				engine := givenEngine(t)

				work := filepath.Join(t.TempDir(), "work")
				cfg := &config.Config{
					WorkPath:     work,
					SteamCMDPath: filepath.Join(work, "steamcmd"),
					ToolsPath:    filepath.Join(work, "tools"),
				}
				cfg.ProcessManager.Name = engine.name
				cfg.ProcessManager.Config = engine.config

				for _, dir := range []string{filepath.Join(cfg.SteamCMDPath, "linux32"), filepath.Join(cfg.ToolsPath, "bin")} {
					require.NoError(t, os.MkdirAll(dir, 0o755))
				}

				require.NoError(t, os.WriteFile(filepath.Join(cfg.SteamCMDPath, "steamcmd.sh"), []byte("#!/bin/sh"), 0o755))
				require.NoError(t, os.WriteFile(
					filepath.Join(cfg.SteamCMDPath, "linux32", "steamcmd"), []byte("\x7fELF"), 0o755,
				))

				if tt.prepare != nil {
					tt.prepare(t, work)
				}

				c := NewContainer()
				c.SetCfg(cfg)
				c.SetLogger(logrus.New())

				server := containerInstalledServer(1, tt.dir, "")

				command := c.ServerCommandFactory(context.Background()).LoadServerCommand(domain.Install, server)
				require.NoError(t, c.Error())

				if tt.afterStart != nil {
					tt.afterStart(t, work)
				}

				reserved := filepath.Join(work, tt.reserved)
				before, err := os.ReadDir(reserved)
				require.NoError(t, err)

				err = command.Execute(context.Background(), server)

				require.ErrorIs(t, err, fsutil.ErrNotOwnDir)
				assert.Contains(t, err.Error(), "a directory of the node")
				assert.Zero(t, engine.creates.Load(), "no installation container is created")

				after, err := os.ReadDir(reserved)
				require.NoError(t, err)
				assert.Equal(t, before, after, "nothing is written into the directory of the node")
			})
		}
	}
}

// containerInstalledServer is a game server installed by an installation
// container, in dir, that runs as user.
func containerInstalledServer(id int, dir, user string) *domain.Server {
	return domain.NewServer(
		id, true, domain.ServerNotInstalled, false, "name",
		fmt.Sprintf("759b875e-d910-11eb-aff7-d796d7fcf7%02x", id), "759b875e",
		domain.Game{StartCode: "x"}, domain.GameMod{},
		"127.0.0.1", 27015, 27016, 27017, "password",
		dir, user,
		"./run.sh", "", "", "", false, time.Time{},
		map[string]string{
			"docker_installation_image":  "debian:12-slim",
			"docker_installation_script": "#!/bin/sh\necho installed\n",
		},
		domain.Settings{}, time.Time{}, 0, 0,
	)
}

// The installation by a process manager of the container refuses the directory
// of another game server the daemon knows as the directory of a game server,
// and what a link in place of one leads to inside it, as the installer does.
// Renamed aside, so that the name the daemon knows it by leads nowhere, the
// directory of another game server is the directory of another user still,
// which a directory reached through a link may not be.
func TestContainer_ProcessManagerRefusesTheDirectoryOfAnotherGameServer(t *testing.T) {
	t.Parallel()

	engines := map[string]func(t *testing.T) containerEngine{
		"docker": givenDockerEngine,
		"podman": givenPodmanEngine,
	}

	// otherUID is the user the directory of game server "b" is given to: one
	// no account of the test host has.
	const otherUID = 54321

	tests := []struct {
		name string
		link string
		// renamed has the directory of game server "b" renamed to "b.old",
		// given to another user first, and game server "a" run as a user of
		// its own: it takes root.
		renamed   bool
		wantError string
	}{
		{name: "link_to_it", link: "b", wantError: `it is the directory of another game server, "servers/b"`},
		{
			name: "link_into_it", link: "b/inner",
			wantError: `a symlink stands in its place and leads into the directory of another game server, "servers/b"`,
		},
		{
			name: "link_to_it_renamed_aside", link: "b.old", renamed: true,
			wantError: fmt.Sprintf("a symlink stands in its place and leads to a directory of uid %d, ", otherUID),
		},
		{
			name: "link_into_it_renamed_aside", link: "b.old/inner", renamed: true,
			wantError: fmt.Sprintf("a symlink stands in its place and leads to a directory of uid %d, ", otherUID),
		},
	}

	for engineName, givenEngine := range engines {
		for _, tt := range tests {
			t.Run(engineName+"/"+tt.name, func(t *testing.T) {
				t.Parallel()

				userA := ""
				if tt.renamed {
					userA = requireRootAndUser(t, "gameap-user")
				}

				engine := givenEngine(t)

				work := filepath.Join(t.TempDir(), "work")
				cfg := &config.Config{
					WorkPath:     work,
					SteamCMDPath: filepath.Join(work, "steamcmd"),
					ToolsPath:    filepath.Join(work, "tools"),
				}
				cfg.ProcessManager.Name = engine.name
				cfg.ProcessManager.Config = engine.config

				b := filepath.Join(work, "servers", "b")
				require.NoError(t, os.MkdirAll(filepath.Join(b, "inner"), 0o755))
				require.NoError(t, os.WriteFile(filepath.Join(b, "server.cfg"), []byte("rcon_password b"), 0o600))

				if tt.renamed {
					require.NoError(t, filepath.WalkDir(b, func(name string, _ fs.DirEntry, err error) error {
						if err != nil {
							return err
						}

						return os.Lchown(name, otherUID, otherUID)
					}))
				}

				c := NewContainer()
				c.SetCfg(cfg)
				c.SetLogger(logrus.New())

				serverA := containerInstalledServer(1, "servers/a", userA)
				serverRepo, ok := c.Repositories().ServerRepository(context.Background()).(*repositories.ServerRepository)
				require.True(t, ok)
				serverRepo.SaveToCache(serverA)
				serverRepo.SaveToCache(containerInstalledServer(2, "servers/b", ""))

				command := c.ServerCommandFactory(context.Background()).LoadServerCommand(domain.Install, serverA)
				require.NoError(t, c.Error())

				if tt.renamed {
					require.NoError(t, os.Rename(b, b+".old"))
					b += ".old"
				}

				require.NoError(t, os.Symlink(tt.link, filepath.Join(work, "servers", "a")))

				before := treeOf(t, b)

				err := command.Execute(context.Background(), serverA)

				require.ErrorIs(t, err, fsutil.ErrNotOwnDir)
				assert.Contains(t, err.Error(), tt.wantError)
				assert.Zero(t, engine.creates.Load(), "no installation container is created")
				assert.Equal(t, before, treeOf(t, b), "nothing is written into the directory of another game server")
			})
		}
	}
}

// An operator who keeps the directory of a game server elsewhere in the work
// directory may give it to the user the game server runs as: the installation
// container is run over a directory of that user's reached through a symlink.
func TestContainerAsRoot_ProcessManagerFollowsALinkToADirectoryOfTheGameServerUser(t *testing.T) {
	t.Parallel()

	engines := map[string]func(t *testing.T) containerEngine{
		"docker": givenDockerEngine,
		"podman": givenPodmanEngine,
	}

	for engineName, givenEngine := range engines {
		t.Run(engineName, func(t *testing.T) {
			t.Parallel()

			name := requireRootAndUser(t, "gameap-user")
			tenant, err := user.Lookup(name)
			require.NoError(t, err)
			uid, err := strconv.Atoi(tenant.Uid)
			require.NoError(t, err)
			gid, err := strconv.Atoi(tenant.Gid)
			require.NoError(t, err)

			engine := givenEngine(t)

			work := filepath.Join(t.TempDir(), "work")
			cfg := &config.Config{
				WorkPath:     work,
				SteamCMDPath: filepath.Join(work, "steamcmd"),
				ToolsPath:    filepath.Join(work, "tools"),
			}
			cfg.ProcessManager.Name = engine.name
			cfg.ProcessManager.Config = engine.config

			storage := filepath.Join(work, "storage", "a")
			require.NoError(t, os.MkdirAll(storage, 0o755))
			require.NoError(t, os.Chown(storage, uid, gid))
			require.NoError(t, os.MkdirAll(filepath.Join(work, "servers"), 0o755))
			require.NoError(t, os.Symlink("../storage/a", filepath.Join(work, "servers", "a")))

			c := NewContainer()
			c.SetCfg(cfg)
			c.SetLogger(logrus.New())

			server := containerInstalledServer(1, "servers/a", name)
			serverRepo, ok := c.Repositories().ServerRepository(context.Background()).(*repositories.ServerRepository)
			require.True(t, ok)
			serverRepo.SaveToCache(server)

			command := c.ServerCommandFactory(context.Background()).LoadServerCommand(domain.Install, server)
			require.NoError(t, c.Error())

			err = command.Execute(context.Background(), server)

			require.Error(t, err, "the engine of the test creates no container")
			assert.NotErrorIs(t, err, fsutil.ErrNotOwnDir)
			assert.Positive(t, engine.creates.Load(), "the installation container is asked for")
		})
	}
}

// requireRootAndUser returns the name of the user, or skips the test where it
// cannot run: giving a directory to another user takes root. Run as root, the
// test fails where the test host has no such user rather than skip.
func requireRootAndUser(t *testing.T, name string) string {
	t.Helper()

	if os.Geteuid() != 0 {
		t.Skip("giving the directory of a game server to another user requires root")
	}

	if _, err := user.Lookup(name); err != nil {
		t.Fatalf("the test host has no user %q to run the game server as, which the tests that run as root need: %v",
			name, err)
	}

	return name
}

// treeOf returns every name in dir with the owner, mode and size of what it
// names.
func treeOf(t *testing.T, dir string) []string {
	t.Helper()

	var tree []string

	require.NoError(t, filepath.WalkDir(dir, func(name string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}

		info, err := os.Lstat(name)
		if err != nil {
			return err
		}

		stat, _ := info.Sys().(*syscall.Stat_t)
		tree = append(tree, fmt.Sprintf("%s %d:%d %s %d", name, stat.Uid, stat.Gid, info.Mode(), info.Size()))

		return nil
	}))

	return tree
}
