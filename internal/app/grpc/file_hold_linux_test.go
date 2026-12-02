//go:build linux

package grpc

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/gameap/daemon/internal/app/fsutil"
	pb "github.com/gameap/gameap/pkg/proto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// An installation container that runs as root has the directory of the game
// server locked to root, root:root with mode 0700, while the installation
// holds it, and leaves it so where its check fails or the container may still
// run. While the directory is held, every request of the file manager into it
// is refused as held, which the panel answers with 409, before the owner of
// the directory is looked at: not as a directory that does not belong to the
// game server user, which the panel would answer with 403, along with the
// advice to give it to that user while the installation goes on. The
// directory of another game server is not held. Once the directory is
// released, still root's, the rule of the owner applies again.
func TestFileManagerAsRoot_HeldServerDirLockedToRoot(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("locking a directory to root and giving files away requires root")
	}

	ctx := context.Background()
	a, b := lookupGameServerUser(t, "gameap"), lookupGameServerUser(t, "gameap-user")

	workDir := filepath.Join(t.TempDir(), "work")
	servers := map[string]gameServerUser{"a": {name: "root"}, "b": b}

	for server, owner := range servers {
		dir := filepath.Join(workDir, "servers", server)

		for name, content := range map[string]string{
			"server.cfg":          "hostname " + server,
			"cstrike/maps/de.bsp": "map",
		} {
			p := filepath.Join(dir, filepath.FromSlash(name))
			require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
			require.NoError(t, os.WriteFile(p, []byte(content), 0o644))
		}

		require.NoError(t, filepath.Walk(dir, func(p string, _ os.FileInfo, err error) error {
			if err != nil {
				return err
			}

			return os.Lchown(p, owner.uid, owner.gid)
		}))
	}

	locked := filepath.Join(workDir, "servers", "a")
	require.NoError(t, os.Chmod(locked, 0o700))

	opts := fsutil.WithServerTenants(serverTenants{{Dir: "servers/a", User: a.name}, {Dir: "servers/b", User: b.name}})
	files := NewGRPCFileHandler(workDir, opts)

	op := func(server string, kind pb.FileOperationType, mutate func(*pb.FileOperationRequest)) opResult {
		return opOutcome(fileOp(t, files, "servers/"+server, kind, mutate))
	}

	requests := map[string]func(server string) opResult{
		"read": func(server string) opResult {
			resp, err := files.HandleFileRead(ctx, "r", &pb.FileReadRequest{
				Root: "servers/" + server, Path: "servers/" + server + "/server.cfg",
			})
			require.NoError(t, err)

			return opResult{resp.GetSuccess(), resp.GetError()}
		},
		"list": func(server string) opResult {
			resp, err := files.HandleFileList(ctx, "l", &pb.FileListRequest{
				Root: "servers/" + server, Path: "servers/" + server,
			})
			require.NoError(t, err)

			return opResult{resp.GetSuccess(), resp.GetError()}
		},
		"stat": func(server string) opResult {
			return op(server, pb.FileOperationType_FILE_OPERATION_TYPE_STAT, func(r *pb.FileOperationRequest) {
				r.Parameters = &pb.FileOperationRequest_StatParams{StatParams: &pb.StatParams{
					Path: "servers/" + server + "/server.cfg",
				}}
			})
		},
		"download": func(server string) opResult {
			sender, service := &fakeSender{}, &fakeTransferService{}

			NewGRPCTransferHandler(workDir, &FileTransferClient{client: service}, sender, 1, opts).
				HandleFileDownloadTask(ctx, "d", &pb.FileDownloadTask{
					TransferId: "t", Root: "servers/" + server, Path: "servers/" + server + "/server.cfg",
				})

			resp := transferResponse(t, sender)

			return opResult{resp.GetSuccess() && service.uploads == 1, resp.GetError()}
		},
		"write": func(server string) opResult {
			resp, err := files.HandleFileWrite(ctx, "w", &pb.FileWriteRequest{
				Root: "servers/" + server, Path: "servers/" + server + "/server.cfg", Content: []byte("hostname x"),
			})
			require.NoError(t, err)

			return opResult{resp.GetSuccess(), resp.GetError()}
		},
		"mkdir": func(server string) opResult {
			return op(server, pb.FileOperationType_FILE_OPERATION_TYPE_MKDIR, func(r *pb.FileOperationRequest) {
				r.Parameters = &pb.FileOperationRequest_MkdirParams{MkdirParams: &pb.MkdirParams{
					Path: "servers/" + server + "/addons", Recursive: true,
				}}
			})
		},
		"delete": func(server string) opResult {
			return op(server, pb.FileOperationType_FILE_OPERATION_TYPE_DELETE, func(r *pb.FileOperationRequest) {
				r.Parameters = &pb.FileOperationRequest_DeleteParams{DeleteParams: &pb.DeleteParams{
					Path: "servers/" + server + "/cstrike", Recursive: true,
				}}
			})
		},
	}

	before := snapshotTree(t, locked)

	release, err := fsutil.HoldServerDir(ctx, workDir, "servers/a", nil)
	require.NoError(t, err)
	t.Cleanup(release)

	for name, request := range requests {
		held := request("a")
		assert.False(t, held.success, name)
		assert.Contains(t, held.err, heldRefusalOfA, name)
		assert.Contains(t, held.err, panelHeldPhrase, name)
		assert.NotContains(t, held.err, "permission denied", name)

		other := request("b")
		assert.True(t, other.success, "%s in the directory of another game server: %s", name, other.err)
	}

	assert.Equal(t, before, snapshotTree(t, locked))

	release()

	for name, request := range requests {
		refused := request("a")
		assert.False(t, refused.success, name)
		assert.Contains(t, refused.err, serverDirOwnerRefusal, name)
		assert.Contains(t, refused.err, fmt.Sprintf(
			`"servers/a" belongs to uid 0, and the game server runs as %s, uid %d. `+lockedAdvice, a.name, a.uid,
		), name)
		assert.NotContains(t, refused.err, panelHeldPhrase, name)
	}

	assert.Equal(t, before, snapshotTree(t, locked))
	assert.Equal(t, "hostname x", stateOf(t, filepath.Join(workDir, "servers", "b", "server.cfg")).content)
	assert.NoDirExists(t, filepath.Join(workDir, "servers", "b", "cstrike"))
	assert.DirExists(t, filepath.Join(workDir, "servers", "b", "addons"))
}
