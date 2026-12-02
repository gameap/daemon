//go:build linux || darwin

package grpc

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	pb "github.com/gameap/gameap/pkg/proto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

// tenantUID is the game server user the root test runs give the files of a
// game server to. The requests name it by its id, and no account of the test
// host has it: a test that names the game server user by its name, as the
// configuration of a game server does, looks up a user of the host instead,
// see lookupGameServerUser.
const tenantUID = 54321

// givenServerFile makes the directory of game server "a" with the file rel in
// it, both the game server user's: the user the test runs as, or tenantUID
// when that is root. owner is what a request names the game server user by.
func givenServerFile(t *testing.T, rel, content string, mode os.FileMode) (workDir, name string, owner int32) {
	t.Helper()

	workDir = t.TempDir()
	server := filepath.Join(workDir, "servers", "a")
	require.NoError(t, os.MkdirAll(server, 0o755))

	name = filepath.Join(server, filepath.FromSlash(rel))
	require.NoError(t, os.WriteFile(name, []byte(content), 0o600))

	if os.Geteuid() == 0 {
		owner = tenantUID
		require.NoError(t, os.Chown(server, tenantUID, tenantUID))
		require.NoError(t, os.Chown(name, tenantUID, tenantUID))
	}

	// After the chown, which takes the setuid and the setgid bit away.
	require.NoError(t, os.Chmod(name, mode))

	return workDir, name, owner
}

func writeServerFile(t *testing.T, workDir, rel, content string) {
	t.Helper()

	resp, err := NewGRPCFileHandler(workDir).HandleFileWrite(context.Background(), "w", &pb.FileWriteRequest{
		Root: "servers/a", Path: "servers/a/" + rel, Content: []byte(content), Mode: 0o644,
	})
	require.NoError(t, err)
	require.True(t, resp.GetSuccess(), resp.GetError())
}

// A file of the game server user is written into: the game server that holds
// its log open goes on writing into the file the panel cleared, not into one
// no name leads to any more.
func TestFileWrite_FileHeldOpenIsWrittenInto(t *testing.T) {
	t.Parallel()

	workDir, name, _ := givenServerFile(t, "console.log", "line 1\n", 0o640)

	held, err := os.OpenFile(name, os.O_WRONLY|os.O_APPEND, 0)
	require.NoError(t, err)
	t.Cleanup(func() { _ = held.Close() })

	before, err := held.Stat()
	require.NoError(t, err)

	writeServerFile(t, workDir, "console.log", "cleared\n")

	_, err = held.WriteString("line 2\n")
	require.NoError(t, err)

	after, err := os.Stat(name)
	require.NoError(t, err)
	assert.True(t, os.SameFile(before, after), "the file is written into, not replaced")
	assert.Equal(t, os.FileMode(0o640), after.Mode().Perm())

	content, err := os.ReadFile(name)
	require.NoError(t, err)
	assert.Equal(t, "cleared\nline 2\n", string(content))
}

// A daemon that is not root writes into a file of a directory it may not add
// a name to.
func TestFileWrite_DirectoryTakesNoNewName(t *testing.T) {
	t.Parallel()

	workDir, name, _ := givenServerFile(t, "server.cfg", "hostname old\n", 0o644)

	server := filepath.Dir(name)
	require.NoError(t, os.Chmod(server, 0o555))
	t.Cleanup(func() { _ = os.Chmod(server, 0o755) })

	writeServerFile(t, workDir, "server.cfg", "hostname new\n")

	content, err := os.ReadFile(name)
	require.NoError(t, err)
	assert.Equal(t, "hostname new\n", string(content))
}

// A file with the setuid or the setgid bit is not written into: a root daemon
// would keep the bit to what the panel writes. It is put a new file in place
// of, with the permission bits alone.
func TestFileWrite_SetuidFileIsReplaced(t *testing.T) {
	t.Parallel()

	for name, bit := range map[string]os.FileMode{"setuid": os.ModeSetuid, "setgid": os.ModeSetgid} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			workDir, file, _ := givenServerFile(t, "hlds_run", "#!/bin/sh\n", bit|0o755)

			before, err := os.Stat(file)
			require.NoError(t, err)
			require.Equal(t, bit, before.Mode()&bit, "the bit is given to the file")

			writeServerFile(t, workDir, "hlds_run", "#!/bin/sh\nexec ./hlds_linux \"$@\"\n")

			after, err := os.Stat(file)
			require.NoError(t, err)
			assert.False(t, os.SameFile(before, after), "the file is replaced")
			assert.Equal(t, os.FileMode(0o755), after.Mode()&(os.ModePerm|os.ModeSetuid|os.ModeSetgid))

			content, err := os.ReadFile(file)
			require.NoError(t, err)
			assert.Equal(t, "#!/bin/sh\nexec ./hlds_linux \"$@\"\n", string(content))
		})
	}
}

// interruptingTransferService serves the first part bytes of the payload, and
// then fails the way the stream does when the daemon is being stopped.
type interruptingTransferService struct {
	*fakeTransferService

	part int
	stop context.CancelFunc
}

func (f *interruptingTransferService) DownloadFile(
	_ context.Context, _ *pb.DownloadRequest, _ ...grpc.CallOption,
) (grpc.ServerStreamingClient[pb.DownloadChunk], error) {
	f.stop()

	return &fakeDownloadStream{
		fakeChunkReceiver: &fakeChunkReceiver{
			chunks: []*pb.DownloadChunk{{Data: f.payload[:f.part]}},
			err:    context.Canceled,
		},
	}, nil
}

// An upload stopped before it is complete leaves its temp file behind, the
// game server user's from the start, and the next attempt resumes from it.
func TestFileUpload_ResumesWhereAnInterruptedOneStopped(t *testing.T) {
	t.Parallel()

	workDir, _, owner := givenServerFile(t, "map.bsp", "the old map", 0o644)
	payload := []byte("the whole map")
	task := &pb.FileUploadTask{
		TransferId: "session", Root: "servers/a", Path: "servers/a/map.bsp",
		ChecksumSha256: sha256Hex(payload), OwnerUid: owner, OwnerGid: owner,
	}

	ctx, stop := context.WithCancel(context.Background())
	defer stop()

	interrupted := &interruptingTransferService{
		fakeTransferService: &fakeTransferService{payload: payload}, part: len("the whole"), stop: stop,
	}
	sender := &fakeSender{}
	NewGRPCTransferHandler(workDir, &FileTransferClient{client: interrupted}, sender, 1).
		HandleFileUploadTask(ctx, "u1", task)

	require.Empty(t, sender.msgs, "an interrupted upload is not answered")

	sender, service := &fakeSender{}, &fakeTransferService{payload: payload}
	NewGRPCTransferHandler(workDir, &FileTransferClient{client: service}, sender, 1).
		HandleFileUploadTask(context.Background(), "u2", task)

	resp := transferResponse(t, sender)
	require.True(t, resp.GetSuccess(), resp.GetError())
	assert.EqualValues(t, len("the whole"), service.downloadOffset, "resumed where the first attempt stopped")

	content, err := os.ReadFile(filepath.Join(workDir, "servers", "a", "map.bsp"))
	require.NoError(t, err)
	assert.Equal(t, "the whole map", string(content))
}
