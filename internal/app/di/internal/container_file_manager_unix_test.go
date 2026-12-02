//go:build linux || darwin

package internal

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gameap/daemon/internal/app/config"
	"github.com/gameap/daemon/internal/app/di/internal/definitions"
	"github.com/gameap/daemon/internal/app/fsutil"
	grpcclient "github.com/gameap/daemon/internal/app/grpc"
	"github.com/gameap/daemon/internal/app/repositories"
	pb "github.com/gameap/gameap/pkg/proto"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fileManagerStand is the container of a daemon with one game server, "a",
// which runs as user, and the file manager it confines.
type fileManagerStand struct {
	cfg     *config.Config
	handler *grpcclient.GRPCFileHandler
	opts    []fsutil.ConfineOption
}

func givenFileManagerStand(t *testing.T, user string) fileManagerStand {
	t.Helper()

	ctx := context.Background()

	work := filepath.Join(t.TempDir(), "work")
	cfg := &config.Config{
		WorkPath:     work,
		SteamCMDPath: filepath.Join(work, "steamcmd"),
		ToolsPath:    filepath.Join(work, "tools"),
	}
	cfg.ProcessManager.Name = "simple"

	require.NoError(t, os.MkdirAll(cfg.SteamCMDPath, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(cfg.SteamCMDPath, "steamcmd.sh"), []byte("#!/bin/sh"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(work, "servers"), 0o755))

	c := NewContainer()
	c.SetCfg(cfg)
	c.SetLogger(logrus.New())

	serverRepo, ok := c.Repositories().ServerRepository(ctx).(*repositories.ServerRepository)
	require.True(t, ok)
	serverRepo.SaveToCache(containerInstalledServer(1, "servers/a", user))

	opts := definitions.FileManagerBoundaries(ctx, c)
	require.NoError(t, c.Error())

	return fileManagerStand{cfg: cfg, handler: grpcclient.NewGRPCFileHandler(work, opts...), opts: opts}
}

func (s fileManagerStand) read(t *testing.T, path string) *pb.FileReadResponse {
	t.Helper()

	resp, err := s.handler.HandleFileRead(context.Background(), "r", &pb.FileReadRequest{Root: "servers/a", Path: path})
	require.NoError(t, err)

	return resp
}

// The directory of a game server the daemon knows is a boundary made for the
// tenant of the game server: a symlink in place of it is held against the
// directories of the node.
func TestContainer_FileManagerRefusesAServerDirLinkedToADirectoryOfTheNode(t *testing.T) {
	t.Parallel()

	s := givenFileManagerStand(t, "")
	require.NoError(t, os.Symlink("../steamcmd", filepath.Join(s.cfg.WorkPath, "servers", "a")))

	read := s.read(t, "servers/a/steamcmd.sh")

	assert.False(t, read.GetSuccess())
	assert.Empty(t, read.GetContent())
	assert.True(t, strings.HasPrefix(read.GetError(), `permission denied: game server directory "servers/a": `), read.GetError())
	assert.Contains(t, read.GetError(), "it is "+s.cfg.SteamCMDPath+" or holds it, a directory of the node")
}

// A request for the tenant of a game server is made for the user the game
// server runs as: the file manager refuses a directory of root's in place of
// the directory of the game server.
func TestContainerAsRoot_FileManagerRefusesAServerDirOfRoot(t *testing.T) {
	t.Parallel()

	s := givenFileManagerStand(t, requireRootAndUser(t, "gameap"))
	serverDir := filepath.Join(s.cfg.WorkPath, "servers", "a")
	require.NoError(t, os.Mkdir(serverDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(serverDir, "server.cfg"), []byte("hostname a"), 0o600))

	placed, err := fsutil.NewConfiner(s.cfg.WorkPath, append(s.opts, fsutil.WithRoot("servers/a"))...).
		Resolve("servers/a/server.cfg", fsutil.TargetEntry)

	require.ErrorIs(t, err, fsutil.ErrServerDirOwner)
	assert.Nil(t, placed)

	read := s.read(t, "servers/a/server.cfg")

	assert.False(t, read.GetSuccess())
	assert.Empty(t, read.GetContent())
	assert.True(t, strings.HasPrefix(read.GetError(), fsutil.ErrServerDirOwner.Error()+`: "servers/a" belongs to uid 0`),
		read.GetError())
}
