//go:build linux

package grpc

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gameap/daemon/internal/app/fsutil"
	pb "github.com/gameap/gameap/pkg/proto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// tenantsStand is a work directory laid out as gameapctl lays it out on Linux:
// the directory the game servers lie in belongs to the tenant, the user game
// server "a" runs as. Game server "b" runs as another user, in a directory
// only that user may enter.
type tenantsStand struct {
	workDir string
	servers string
	b       string
	h       *GRPCFileHandler
	// tenant is the user game server "a" runs as, gameap.
	tenant gameServerUser
}

// givenTenantsStand lays the stand out with the work directory the tenant's
// where workOfTheTenant, and root's otherwise. Game server "b" runs as
// gameap-user.
func givenTenantsStand(t *testing.T, workOfTheTenant bool) tenantsStand {
	t.Helper()

	if os.Geteuid() != 0 {
		t.Skip("giving the directories to the users of the game servers requires root")
	}

	tenant, other := lookupGameServerUser(t, "gameap"), lookupGameServerUser(t, "gameap-user")
	require.NotEqual(t, tenant.uid, other.uid, "the game servers run as different users")

	workDir := filepath.Join(t.TempDir(), "work")
	servers := filepath.Join(workDir, "servers")
	b := filepath.Join(servers, "b")

	require.NoError(t, os.MkdirAll(filepath.Join(b, "addons"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(b, "server.cfg"), []byte("rcon_password b-secret"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(b, "public.cfg"), []byte("hostname b"), 0o644))
	require.NoError(t, filepath.WalkDir(b, func(name string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}

		return os.Lchown(name, other.uid, other.gid)
	}))

	require.NoError(t, os.Chown(servers, tenant.uid, tenant.gid))

	if workOfTheTenant {
		require.NoError(t, os.Chown(workDir, tenant.uid, tenant.gid))
	}

	h := NewGRPCFileHandler(workDir, fsutil.WithServerTenants(serverTenants{
		{Dir: "servers/a", User: tenant.name},
		{Dir: "servers/b", User: other.name},
	}))

	return tenantsStand{workDir: workDir, servers: servers, b: b, h: h, tenant: tenant}
}

// tryAll makes every request the tenant of game server "a" would make to reach
// into the directory of "b", by way of prefix, and returns how each went.
func (s tenantsStand) tryAll(t *testing.T, prefix string) map[string]opResult {
	t.Helper()

	ctx := context.Background()
	results := map[string]opResult{}

	list, err := s.h.HandleFileList(ctx, "l", &pb.FileListRequest{Root: "servers/a", Path: prefix})
	require.NoError(t, err)
	results["list"] = opResult{success: list.GetSuccess(), err: list.GetError()}

	read, err := s.h.HandleFileRead(ctx, "r", &pb.FileReadRequest{Root: "servers/a", Path: prefix + "/public.cfg"})
	require.NoError(t, err)
	results["read"] = opResult{success: read.GetSuccess(), err: read.GetError()}

	write, err := s.h.HandleFileWrite(ctx, "w", &pb.FileWriteRequest{
		Root: "servers/a", Path: prefix + "/addons/evil.so", Content: []byte("payload"), Mode: 0o755,
	})
	require.NoError(t, err)
	results["write"] = opResult{success: write.GetSuccess(), err: write.GetError()}

	results["delete"] = opOutcome(fileOp(
		t, s.h, "servers/a", pb.FileOperationType_FILE_OPERATION_TYPE_DELETE, func(r *pb.FileOperationRequest) {
			r.Parameters = &pb.FileOperationRequest_DeleteParams{DeleteParams: &pb.DeleteParams{Path: prefix + "/server.cfg"}}
		},
	))

	return results
}

// assertBUntouched checks that the directory of game server "b", by the name
// it has, holds what it held.
func (s tenantsStand) assertBUntouched(t *testing.T, b string) {
	t.Helper()

	for name, want := range map[string]string{"server.cfg": "rcon_password b-secret", "public.cfg": "hostname b"} {
		content, err := os.ReadFile(filepath.Join(b, name))
		require.NoError(t, err, name)
		assert.Equal(t, want, string(content), name)
	}

	entries, err := os.ReadDir(filepath.Join(b, "addons"))
	require.NoError(t, err)
	assert.Empty(t, entries, "nothing is written into the directory of another game server")
}

// The tenant can put a symlink in place of the directory of its game server
// that leads back to the directory holding it, or to the work directory: one
// of its own, which holds the directory of every other game server. The file
// manager refuses it as the installation does, also where the directory of the
// other game server is renamed aside first, and the panel answers 403.
func TestFileManagerAsRoot_ServerDirLinkedToTheDirectoryOfTheGameServers(t *testing.T) {
	tests := []struct {
		name            string
		link            string
		renamed         bool
		workOfTheTenant bool
		// prefix is the way to the directory of "b" from the one of "a".
		prefix string
	}{
		{name: "to_the_directory_holding_it", link: ".", prefix: "servers/a/b"},
		{name: "to_the_directory_holding_it_with_the_other_renamed", link: ".", renamed: true, prefix: "servers/a/b.old"},
		{name: "to_the_work_directory", link: "..", workOfTheTenant: true, prefix: "servers/a/servers/b"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := givenTenantsStand(t, tt.workOfTheTenant)

			b := s.b
			if tt.renamed {
				b += ".old"
				require.NoError(t, os.Rename(s.b, b))
			}

			require.NoError(t, os.Symlink(tt.link, filepath.Join(s.servers, "a")))

			for op, result := range s.tryAll(t, tt.prefix) {
				assert.False(t, result.success, op)
				assert.True(t, strings.HasPrefix(result.err, `permission denied: game server directory "servers/a": `),
					"%s: %s", op, result.err)
			}

			s.assertBUntouched(t, b)
		})
	}
}

// The tenant who can write to the directory the one of its game server lies in
// can put a symlink to the directory of another game server under the name of
// its own between the moment that is found missing and the one the request
// goes on. A request is never placed there, nor in the work directory by the
// rules of the node.
func TestFileManagerAsRoot_MissingServerDirRacedWithALink(t *testing.T) {
	for name, workOfTheTenant := range map[string]bool{"work_directory_of_root": false, "work_directory_of_the_tenant": true} {
		t.Run(name, func(t *testing.T) {
			s := givenTenantsStand(t, workOfTheTenant)
			a := filepath.Join(s.servers, "a")

			done := make(chan struct{})

			var wg sync.WaitGroup

			wg.Go(func() {
				next := filepath.Join(s.servers, ".a-new")

				for {
					select {
					case <-done:
						return
					default:
					}

					_ = os.Symlink("b", next)
					_ = os.Rename(next, a)
					_ = os.Remove(a)
				}
			})

			succeeded := map[string]int{}

			for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); {
				for op, result := range s.tryAll(t, "servers/a") {
					if result.success {
						succeeded[op]++
					}
				}

				exists := fileOp(t, s.h, "servers/a", pb.FileOperationType_FILE_OPERATION_TYPE_EXISTS,
					func(r *pb.FileOperationRequest) {
						r.Parameters = &pb.FileOperationRequest_ExistsParams{ExistsParams: &pb.ExistsParams{
							Path: "servers/a/server.cfg",
						}}
					},
				)
				if exists.GetExistsResult().GetExists() {
					succeeded["exists"]++
				}
			}

			close(done)
			wg.Wait()

			assert.Empty(t, succeeded, "no request reaches the directory of another game server")
			s.assertBUntouched(t, s.b)
		})
	}
}

// A directory an operator keeps elsewhere in the work directory and links in
// is refused while it belongs to root, as one in place is. The refusal does not
// have chown follow the symlink, which the tenant may have pointed elsewhere by
// the time it is run: it has the shell go to the directory once, with cd -P,
// and chown act on it from there. Given to the user of the game server, the
// directory is the file manager's to work in.
func TestFileManagerAsRoot_ServerDirLinkedToADirectoryOfRoot(t *testing.T) {
	ctx := context.Background()
	s := givenTenantsStand(t, false)
	tenant := s.tenant

	storage := filepath.Join(s.workDir, "storage", "a")
	require.NoError(t, os.MkdirAll(storage, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(storage, "server.cfg"), []byte("hostname a"), 0o644))
	require.NoError(t, os.Symlink("../storage/a", filepath.Join(s.servers, "a")))

	read, err := s.h.HandleFileRead(ctx, "r", &pb.FileReadRequest{Root: "servers/a", Path: "servers/a/server.cfg"})
	require.NoError(t, err)
	assert.False(t, read.GetSuccess())
	dir := fsutil.ShellQuote(filepath.Join(s.servers, "a"))
	assert.Equal(t, serverDirOwnerRefusal+fmt.Sprintf(
		`: "servers/a" belongs to uid 0, and the game server runs as %s, uid %d. `+lockedAdvice+
			`make sure it is the directory of this game server: cd -P %s && /bin/pwd -P goes to it and prints `+
			`where that is. That rules out a symlink only: a directory of another game server moved here under `+
			`this name prints the same path. Where uid 0 runs another game server, compare with ls -ld %s/* `+
			`first. Then install the game server again, or, from there, see what in it is not of uid %d `+
			`with: find . ! -user %d, and run: test "$(/bin/pwd -P)" = %s && chown -R %d:%d .`,
		tenant.name, tenant.uid, dir, fsutil.ShellQuote(s.servers), tenant.uid, tenant.uid, dir, tenant.uid, tenant.gid,
	), read.GetError())

	resolved, err := filepath.EvalSymlinks(filepath.Join(s.servers, "a"))
	require.NoError(t, err)
	require.NoError(t, os.Chown(resolved, tenant.uid, tenant.gid))

	read, err = s.h.HandleFileRead(ctx, "r", &pb.FileReadRequest{Root: "servers/a", Path: "servers/a/server.cfg"})
	require.NoError(t, err)
	require.True(t, read.GetSuccess(), read.GetError())
	assert.Equal(t, "hostname a", string(read.GetContent()))
}
