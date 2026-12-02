//go:build linux || darwin

package grpc

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/gameap/daemon/internal/app/fsutil"
	pb "github.com/gameap/gameap/pkg/proto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// serverTenants are the game servers the node hosts, by their directories, and
// the users they run as.
type serverTenants []fsutil.ServerDir

func (s serverTenants) ServerDirs() []string {
	dirs := make([]string, 0, len(s))
	for _, server := range s {
		dirs = append(dirs, server.Dir)
	}

	return dirs
}

func (s serverTenants) ServerTenants() []fsutil.ServerDir {
	return s
}

func existsOp(t *testing.T, h *GRPCFileHandler, path string) *pb.FileOperationResponse {
	t.Helper()

	return fileOp(t, h, "servers/a", pb.FileOperationType_FILE_OPERATION_TYPE_EXISTS, func(r *pb.FileOperationRequest) {
		r.Parameters = &pb.FileOperationRequest_ExistsParams{ExistsParams: &pb.ExistsParams{Path: path}}
	})
}

// A request made for the tenant of a game server whose directory is not there
// is not resolved from the work directory, where the tenant could have the
// rest of its path lead meanwhile: it fails as one for a file that is not
// there, and the panel answers 404. That holds for creating a folder there:
// the file manager does not make the directory of the game server. Asked
// whether a file is there, the file manager answers that it is not.
func TestFileManager_ServerTenants_AMissingServerDir(t *testing.T) {
	ctx := context.Background()

	workDir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(workDir, "servers", "b"), 0o755))

	h := NewGRPCFileHandler(workDir, fsutil.WithServerTenants(serverTenants{
		{Dir: "servers/a"},
		{Dir: "servers/b"},
	}))

	exists := existsOp(t, h, "servers/a/server.cfg")
	require.True(t, exists.GetSuccess(), exists.GetError())
	assert.False(t, exists.GetExistsResult().GetExists())

	read, err := h.HandleFileRead(ctx, "r", &pb.FileReadRequest{Root: "servers/a", Path: "servers/a/server.cfg"})
	require.NoError(t, err)
	assert.False(t, read.GetSuccess())
	assert.Contains(t, read.GetError(), "no such file or directory")
	assert.NotContains(t, read.GetError(), "permission denied")

	list, err := h.HandleFileList(ctx, "l", &pb.FileListRequest{Root: "servers/a", Path: "servers/a"})
	require.NoError(t, err)
	assert.False(t, list.GetSuccess())
	assert.Contains(t, list.GetError(), "no such file or directory")

	mkdir := fileOp(t, h, "servers/a", pb.FileOperationType_FILE_OPERATION_TYPE_MKDIR, func(r *pb.FileOperationRequest) {
		r.Parameters = &pb.FileOperationRequest_MkdirParams{
			MkdirParams: &pb.MkdirParams{Path: "servers/a/cstrike/maps", Recursive: true},
		}
	})
	assert.False(t, mkdir.GetSuccess())
	assert.Contains(t, mkdir.GetError(), "no such file or directory", "the file manager does not make the server directory")
	assert.NoDirExists(t, filepath.Join(workDir, "servers", "a"))

	require.NoError(t, os.MkdirAll(filepath.Join(workDir, "servers", "a"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(workDir, "servers", "a", "server.cfg"), []byte("hostname a"), 0o644))

	exists = existsOp(t, h, "servers/a/server.cfg")
	require.True(t, exists.GetSuccess(), exists.GetError())
	assert.True(t, exists.GetExistsResult().GetExists())

	exists = existsOp(t, h, "servers/a/missing.cfg")
	require.True(t, exists.GetSuccess(), exists.GetError())
	assert.False(t, exists.GetExistsResult().GetExists())
}

// A request that leaves the directory of a game server is refused, also when
// it asks whether a file is there.
func TestFileManager_ServerTenants_ExistsOutsideTheServerDirIsRefused(t *testing.T) {
	workDir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(workDir, "servers", "a"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(workDir, "servers", "b"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(workDir, "servers", "b", "server.cfg"), []byte("hostname b"), 0o644))

	h := NewGRPCFileHandler(workDir, fsutil.WithServerTenants(serverTenants{{Dir: "servers/a"}, {Dir: "servers/b"}}))

	exists := existsOp(t, h, "servers/b/server.cfg")
	assert.False(t, exists.GetSuccess())
	assert.Contains(t, exists.GetError(), fsutil.ErrPathOutsideConfinement.Error())
	assert.False(t, exists.GetExistsResult().GetExists())
}
