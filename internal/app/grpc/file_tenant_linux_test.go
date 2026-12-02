//go:build linux

package grpc

import (
	"context"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/gameap/daemon/internal/app/fsutil"
	pb "github.com/gameap/gameap/pkg/proto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// gameServerUser is a user of the test host a game server runs as.
type gameServerUser struct {
	name     string
	uid, gid int
}

// lookupGameServerUser returns the user of the test host a game server runs
// as, looked up by its name, the way the configuration of a game server names
// it: gameap, and gameap-user for a second game server. Their ids are the
// host's own, system ones where CI makes them. A test that runs as root fails
// without them rather than skip.
func lookupGameServerUser(t *testing.T, name string) gameServerUser {
	t.Helper()

	u, err := user.Lookup(name)
	if err != nil {
		t.Fatalf("the test host has no user %q to run a game server as, which the tests that run as root need: %v",
			name, err)
	}

	uid, err := strconv.Atoi(u.Uid)
	require.NoError(t, err)
	gid, err := strconv.Atoi(u.Gid)
	require.NoError(t, err)

	return gameServerUser{name: u.Username, uid: uid, gid: gid}
}

const serverDirOwnerRefusal = "permission denied: " +
	"the game server directory does not belong to the user the game server runs as"

// lockedAdvice is how the refusal of a directory of root's begins its advice:
// an installation in a container may have left the directory locked to root,
// and its output, rather than the advice that follows, tells how to give it
// back.
const lockedAdvice = "Where the output of an installation in a container says that it stays locked to root, " +
	"make sure that container no longer runs, check what the directory holds, and give it back with the " +
	"command that output gives. Otherwise, "

// The directories of the game servers may lie in one the user they run as can
// write to, as they do where the work directory is laid out by gameapctl. The
// tenant can put a directory of root's in place of the directory of its game
// server there: one a daemon made in it before, say, which the tenant has
// given a hard link to a file of the node, and in which the node has left the
// tenant's name the only one of its old file since. The file manager takes the
// request for one of the game server user, not of root: it refuses the
// directory, and tells how to set it right.
func TestFileManagerAsRoot_DirectoryOfRootPutInPlaceOfTheServerDirIsRefused(t *testing.T) {
	ctx := context.Background()

	s := givenNodeFile(t)
	tenant := lookupGameServerUser(t, "gameap")

	made := filepath.Join(s.server, "made")
	require.NoError(t, os.Mkdir(made, 0o755))
	require.NoError(t, os.Chmod(made, 0o777))

	old := s.leaveWithTheTenantsNameOnly(t, "made/shadow")

	require.NoError(t, os.Rename(s.server, s.server+"-old"))
	require.NoError(t, os.Rename(filepath.Join(s.server+"-old", "made"), s.server))

	opts := fsutil.WithServerTenants(serverTenants{{Dir: "servers/a", User: tenant.name}})
	h := NewGRPCFileHandler(s.workDir, opts)

	refused := func(t *testing.T, msg string) {
		t.Helper()

		assert.Contains(t, msg, serverDirOwnerRefusal)
		assert.Contains(t, msg, fmt.Sprintf(
			`"servers/a" belongs to uid 0, and the game server runs as %s, uid %d. `+lockedAdvice+
				`make sure it is the directory of this game server: cd -P %s && /bin/pwd -P goes to it and prints `+
				`where that is. That rules out a symlink only: a directory of another game server moved here under `+
				`this name prints the same path. Where uid 0 runs another game server, compare with ls -ld %s/* `+
				`first. Then install the game server again, or, from there, see what in it is not of uid %d with: `+
				`find . ! -user %d, and run: test "$(/bin/pwd -P)" = %s && chown -R %d:%d .`,
			tenant.name, tenant.uid, fsutil.ShellQuote(s.server), fsutil.ShellQuote(filepath.Dir(s.server)),
			tenant.uid, tenant.uid, fsutil.ShellQuote(s.server), tenant.uid, tenant.gid,
		))
	}

	read, err := h.HandleFileRead(ctx, "r", &pb.FileReadRequest{Root: "servers/a", Path: "servers/a/shadow"})
	require.NoError(t, err)
	assert.False(t, read.GetSuccess())
	assert.Empty(t, read.GetContent())
	refused(t, read.GetError())

	write, err := h.HandleFileWrite(ctx, "w", &pb.FileWriteRequest{
		Root: "servers/a", Path: "servers/a/shadow", Content: []byte("root::0:0"),
	})
	require.NoError(t, err)
	assert.False(t, write.GetSuccess())
	refused(t, write.GetError())

	hash := fileOp(t, h, "servers/a", pb.FileOperationType_FILE_OPERATION_TYPE_HASH, func(r *pb.FileOperationRequest) {
		r.Parameters = &pb.FileOperationRequest_HashParams{HashParams: &pb.HashParams{
			Paths: []string{"servers/a/shadow"}, Algorithm: pb.HashAlgorithm_HASH_ALGORITHM_SHA256,
		}}
	})
	require.True(t, hash.GetSuccess(), hash.GetError())
	require.Len(t, hash.GetHashResult().GetHashes(), 1)
	assert.Empty(t, hash.GetHashResult().GetHashes()[0].GetHash())
	refused(t, hash.GetHashResult().GetHashes()[0].GetError())

	for name, op := range map[string]func(r *pb.FileOperationRequest){
		"copy": func(r *pb.FileOperationRequest) {
			r.Operation = pb.FileOperationType_FILE_OPERATION_TYPE_COPY
			r.Parameters = &pb.FileOperationRequest_CopyParams{CopyParams: &pb.CopyParams{
				Source: "servers/a/shadow", Destination: "servers/a/copied",
			}}
		},
		"chmod": func(r *pb.FileOperationRequest) {
			r.Operation = pb.FileOperationType_FILE_OPERATION_TYPE_CHMOD
			r.Parameters = &pb.FileOperationRequest_ChmodParams{ChmodParams: &pb.ChmodParams{
				Path: "servers/a/shadow", Mode: 0o644,
			}}
		},
		"chown": func(r *pb.FileOperationRequest) {
			r.Operation = pb.FileOperationType_FILE_OPERATION_TYPE_CHOWN
			r.Parameters = &pb.FileOperationRequest_ChownParams{ChownParams: &pb.ChownParams{
				Path: "servers/a/shadow", Uid: int32(tenant.uid), Gid: int32(tenant.gid),
			}}
		},
	} {
		resp := fileOp(t, h, "servers/a", pb.FileOperationType_FILE_OPERATION_TYPE_UNSPECIFIED, op)
		assert.False(t, resp.GetSuccess(), name)
		refused(t, resp.GetError())
	}

	sender, service := &fakeSender{}, &fakeTransferService{}

	NewGRPCTransferHandler(s.workDir, &FileTransferClient{client: service}, sender, 1, opts).
		HandleFileDownloadTask(ctx, "d", &pb.FileDownloadTask{TransferId: "t", Root: "servers/a", Path: "servers/a/shadow"})

	download := transferResponse(t, sender)
	assert.False(t, download.GetSuccess())
	refused(t, download.GetError())
	assert.Zero(t, service.uploads)

	s.assertLeftUntouched(t, old)
	assert.NoFileExists(t, filepath.Join(s.server, "copied"))
}

// A game server root runs, by its configuration or for want of a user of its
// own on a daemon that is root, has a directory of root's: the file manager
// reads and changes the files there as it did. A hard link to a file of the
// node is refused as anywhere.
func TestFileManagerAsRoot_GameServerRootRuns(t *testing.T) {
	ctx := context.Background()

	for name, runsAs := range map[string]string{"user_root": "root", "no_user_of_its_own": ""} {
		t.Run(name, func(t *testing.T) {
			s := givenNodeFile(t)
			require.NoError(t, os.Chown(s.server, 0, 0))
			require.NoError(t, os.WriteFile(filepath.Join(s.server, "rcon.cfg"), []byte("rcon_password x"), 0o600))
			s.link(t, "linked.cfg")

			h := NewGRPCFileHandler(s.workDir, fsutil.WithServerTenants(serverTenants{{Dir: "servers/a", User: runsAs}}))

			read, err := h.HandleFileRead(ctx, "r", &pb.FileReadRequest{Root: "servers/a", Path: "servers/a/rcon.cfg"})
			require.NoError(t, err)
			require.True(t, read.GetSuccess(), read.GetError())
			assert.Equal(t, "rcon_password x", string(read.GetContent()))

			write, err := h.HandleFileWrite(ctx, "w", &pb.FileWriteRequest{
				Root: "servers/a", Path: "servers/a/rcon.cfg", Content: []byte("rcon_password y"),
			})
			require.NoError(t, err)
			require.True(t, write.GetSuccess(), write.GetError())

			chmod := fileOp(t, h, "servers/a", pb.FileOperationType_FILE_OPERATION_TYPE_CHMOD, func(r *pb.FileOperationRequest) {
				r.Parameters = &pb.FileOperationRequest_ChmodParams{ChmodParams: &pb.ChmodParams{
					Path: "servers/a/rcon.cfg", Mode: 0o640,
				}}
			})
			require.True(t, chmod.GetSuccess(), chmod.GetError())

			copied := fileOp(t, h, "servers/a", pb.FileOperationType_FILE_OPERATION_TYPE_COPY, func(r *pb.FileOperationRequest) {
				r.Parameters = &pb.FileOperationRequest_CopyParams{CopyParams: &pb.CopyParams{
					Source: "servers/a/rcon.cfg", Destination: "servers/a/backup/rcon.cfg",
				}}
			})
			require.True(t, copied.GetSuccess(), copied.GetError())

			rcon := stateOf(t, filepath.Join(s.server, "rcon.cfg"))
			assert.Equal(t, "rcon_password y", rcon.content)
			assert.Equal(t, os.FileMode(0o640), rcon.mode.Perm())
			assert.Zero(t, stateOf(t, filepath.Join(s.server, "backup")).uid)
			assert.Equal(t, "rcon_password y", stateOf(t, filepath.Join(s.server, "backup", "rcon.cfg")).content)

			linked, err := h.HandleFileRead(ctx, "r", &pb.FileReadRequest{Root: "servers/a", Path: "servers/a/linked.cfg"})
			require.NoError(t, err)
			assert.False(t, linked.GetSuccess())
			assert.Contains(t, linked.GetError(), hardLinkRefusal)
			s.assertSecretUntouched(t)
		})
	}
}

// In the directory of the game server user, the file manager works for that
// user: the directories a copy makes are the user's, as are those of the
// installation.
func TestFileManagerAsRoot_DirectoryOfTheGameServerUser(t *testing.T) {
	ctx := context.Background()

	s := givenNodeFile(t)
	tenant := lookupGameServerUser(t, "gameap")
	require.NoError(t, os.Chown(s.server, tenant.uid, tenant.gid))

	own := filepath.Join(s.server, "server.cfg")
	require.NoError(t, os.WriteFile(own, []byte("hostname own"), 0o640))
	require.NoError(t, os.Chown(own, tenant.uid, tenant.gid))

	h := NewGRPCFileHandler(s.workDir, fsutil.WithServerTenants(serverTenants{{Dir: "servers/a", User: tenant.name}}))

	read, err := h.HandleFileRead(ctx, "r", &pb.FileReadRequest{Root: "servers/a", Path: "servers/a/server.cfg"})
	require.NoError(t, err)
	require.True(t, read.GetSuccess(), read.GetError())
	assert.Equal(t, "hostname own", string(read.GetContent()))

	copied := fileOp(t, h, "servers/a", pb.FileOperationType_FILE_OPERATION_TYPE_COPY, func(r *pb.FileOperationRequest) {
		r.Parameters = &pb.FileOperationRequest_CopyParams{CopyParams: &pb.CopyParams{
			Source: "servers/a/server.cfg", Destination: "servers/a/backups/2026/server.cfg",
		}}
	})
	require.True(t, copied.GetSuccess(), copied.GetError())

	for _, dir := range []string{"backups", "backups/2026"} {
		assert.EqualValues(t, tenant.uid, stateOf(t, filepath.Join(s.server, filepath.FromSlash(dir))).uid, dir)
	}

	backup := stateOf(t, filepath.Join(s.server, "backups", "2026", "server.cfg"))
	assert.Equal(t, "hostname own", backup.content)
	assert.EqualValues(t, tenant.uid, backup.uid)
	assert.EqualValues(t, tenant.gid, backup.gid)
}

// A copy the node asks for between the directories of two game servers that
// run as different users is the user's of the one it is written in, files and
// directories alike: a file the other user could change there would be one
// the other game server could have this one run, a script among them. Written
// in a directory of the node, outside of the directories of the game servers,
// the copy is root's.
func TestFileManagerAsRoot_CopyOfTheNodeBetweenTheDirectoriesOfTwoGameServers(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("giving files away requires root")
	}

	a, b := lookupGameServerUser(t, "gameap"), lookupGameServerUser(t, "gameap-user")
	require.NotEqual(t, a.uid, b.uid, "the game servers run as different users")

	workDir := filepath.Join(t.TempDir(), "work")
	servers := filepath.Join(workDir, "servers")

	given := func(name string, uid, gid int, mode os.FileMode, content string) {
		t.Helper()

		if content == "" {
			require.NoError(t, os.MkdirAll(name, mode))
		} else {
			require.NoError(t, os.WriteFile(name, []byte(content), mode))
		}

		require.NoError(t, os.Chmod(name, mode))
		require.NoError(t, os.Chown(name, uid, gid))
	}

	require.NoError(t, os.MkdirAll(filepath.Join(workDir, "backups"), 0o755))
	given(filepath.Join(servers, "a"), a.uid, a.gid, 0o755, "")
	given(filepath.Join(servers, "a", "server.cfg"), a.uid, a.gid, 0o640, "hostname a")
	given(filepath.Join(servers, "b"), b.uid, b.gid, 0o755, "")
	given(filepath.Join(servers, "b", "addons"), b.uid, b.gid, 0o755, "")
	given(filepath.Join(servers, "b", "addons", "plugin.sh"), b.uid, b.gid, 0o755, "#!/bin/sh\necho b\n")
	given(filepath.Join(servers, "b", "addons", "private.cfg"), b.uid, b.gid, 0o600, "rcon_password b")

	h := NewGRPCFileHandler(workDir, fsutil.WithServerTenants(serverTenants{
		{Dir: "servers/a", User: a.name},
		{Dir: "servers/b", User: b.name},
	}))

	copyOfTheNode := func(src, dst string) {
		t.Helper()

		resp := fileOp(t, h, "", pb.FileOperationType_FILE_OPERATION_TYPE_COPY, func(r *pb.FileOperationRequest) {
			r.Parameters = &pb.FileOperationRequest_CopyParams{CopyParams: &pb.CopyParams{
				Source: src, Destination: dst, Recursive: true,
			}}
		})
		require.True(t, resp.GetSuccess(), resp.GetError())
	}

	copyOfTheNode("servers/b/addons", "servers/a/addons")

	for _, name := range []string{"addons", "addons/plugin.sh", "addons/private.cfg"} {
		copied := stateOf(t, filepath.Join(servers, "a", filepath.FromSlash(name)))
		assert.Equal(t, [2]uint32{uint32(a.uid), uint32(a.gid)}, [2]uint32{copied.uid, copied.gid}, name)
	}

	assert.Equal(t, "#!/bin/sh\necho b\n", stateOf(t, filepath.Join(servers, "a", "addons", "plugin.sh")).content)
	assert.Equal(t, os.FileMode(0o755), stateOf(t, filepath.Join(servers, "a", "addons", "plugin.sh")).mode.Perm())

	// The same copy made again finds what a copy of an older daemon left: a
	// file of the user of game server "b", and what the user of "a" put in
	// place of another. A file in place of either is owned as a new file is.
	plugin := filepath.Join(servers, "a", "addons", "plugin.sh")
	require.NoError(t, os.Chown(plugin, b.uid, b.gid))

	private := filepath.Join(servers, "a", "addons", "private.cfg")
	require.NoError(t, os.Remove(private))
	require.NoError(t, os.Symlink("../server.cfg", private))
	require.NoError(t, os.Lchown(private, a.uid, a.gid))

	copyOfTheNode("servers/b/addons", "servers/a/addons")

	for _, name := range []string{"addons/plugin.sh", "addons/private.cfg"} {
		copied := filepath.Join(servers, "a", filepath.FromSlash(name))

		info, err := os.Lstat(copied)
		require.NoError(t, err)
		require.True(t, info.Mode().IsRegular(), "%s is %s", name, info.Mode())

		state := stateOf(t, copied)
		assert.Equal(t, [2]uint32{uint32(a.uid), uint32(a.gid)}, [2]uint32{state.uid, state.gid}, name)
	}

	assert.Equal(t, "rcon_password b", stateOf(t, private).content)
	assert.Equal(t, "hostname a", stateOf(t, filepath.Join(servers, "a", "server.cfg")).content)

	copyOfTheNode("servers/a/server.cfg", "backups/a/server.cfg")

	for _, name := range []string{"a", "a/server.cfg"} {
		copied := stateOf(t, filepath.Join(workDir, "backups", filepath.FromSlash(name)))
		assert.Equal(t, [2]uint32{0, 0}, [2]uint32{copied.uid, copied.gid}, name)
	}

	assert.Equal(t, "hostname a", stateOf(t, filepath.Join(workDir, "backups", "a", "server.cfg")).content)
}
