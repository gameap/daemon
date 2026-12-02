//go:build linux || darwin

package grpc

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"syscall"
	"testing"

	"github.com/gameap/daemon/internal/app/fsutil"
	pb "github.com/gameap/gameap/pkg/proto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestGRPCFileHandler_RecursiveDeleteOfATreeDeeperThanMaxTreeDepth changes the
// descriptors the process may have open: it does not run in parallel.

// withDescriptorsLeft runs f with the process allowed n descriptors above the
// highest it has open.
func withDescriptorsLeft(t *testing.T, n int, f func()) {
	t.Helper()

	dir := "/dev/fd"
	if runtime.GOOS == "linux" {
		dir = "/proc/self/fd"
	}

	entries, err := os.ReadDir(dir)
	require.NoError(t, err)

	highest := 0

	for _, entry := range entries {
		fd, err := strconv.Atoi(entry.Name())
		require.NoError(t, err)

		highest = max(highest, fd)
	}

	var limit syscall.Rlimit
	require.NoError(t, syscall.Getrlimit(syscall.RLIMIT_NOFILE, &limit))

	lowered := limit
	lowered.Cur = uint64(highest + 1 + n)
	require.NoError(t, syscall.Setrlimit(syscall.RLIMIT_NOFILE, &lowered))

	defer func() { require.NoError(t, syscall.Setrlimit(syscall.RLIMIT_NOFILE, &limit)) }()

	f()
}

// A tenant can nest directories in the directory of its game server deeper
// than fsutil.MaxTreeDepth. A recursive delete goes no more than that many
// levels down, holding a directory open on each, two descriptors on macOS:
// the whole tree goes, with descriptors for no more levels left to the
// process.
func TestGRPCFileHandler_RecursiveDeleteOfATreeDeeperThanMaxTreeDepth(t *testing.T) {
	perLevel := 1
	if runtime.GOOS == "darwin" {
		perLevel = 2
	}

	workDir := tenantWorkDir(t)
	deep := filepath.Join(workDir, "servers", "a", "deep")
	require.NoError(t, os.Mkdir(deep, 0o755))
	givenNestedDirs(t, deep, fsutil.MaxTreeDepth+200)

	h := NewGRPCFileHandler(workDir)

	var resp *pb.FileOperationResponse

	withDescriptorsLeft(t, perLevel*fsutil.MaxTreeDepth+64, func() {
		resp = fileOp(t, h, "servers/a", pb.FileOperationType_FILE_OPERATION_TYPE_DELETE, func(r *pb.FileOperationRequest) {
			r.Parameters = &pb.FileOperationRequest_DeleteParams{
				DeleteParams: &pb.DeleteParams{Path: "servers/a/deep", Recursive: true},
			}
		})
	})

	require.True(t, resp.GetSuccess(), resp.GetError())
	assert.NoDirExists(t, deep)
	assert.FileExists(t, filepath.Join(workDir, "servers", "a", "own.txt"))
	assert.FileExists(t, filepath.Join(workDir, "servers", "b", "victim.txt"))
}

// A recursive delete stops once the context of the operation is done, as when
// the daemon shuts down: it answers with the error, and what it has not
// reached yet stays.
func TestGRPCFileHandler_RecursiveDeleteStopsOnceItsContextIsDone(t *testing.T) {
	t.Parallel()

	workDir := tenantWorkDir(t)
	h := NewGRPCFileHandler(workDir)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	resp, err := h.HandleFileOperation(ctx, &pb.FileOperationRequest{
		RequestId: "op",
		Operation: pb.FileOperationType_FILE_OPERATION_TYPE_DELETE,
		Root:      "servers/a",
		Parameters: &pb.FileOperationRequest_DeleteParams{
			DeleteParams: &pb.DeleteParams{Path: "servers/a/cstrike", Recursive: true},
		},
	})
	require.NoError(t, err)

	assert.False(t, resp.GetSuccess())
	assert.Contains(t, resp.GetError(), "context canceled")
	assert.FileExists(t, filepath.Join(workDir, "servers", "a", "cstrike", "server.cfg"))
	assert.FileExists(t, filepath.Join(workDir, "servers", "a", "cstrike", "maps", "de.bsp"))
}
