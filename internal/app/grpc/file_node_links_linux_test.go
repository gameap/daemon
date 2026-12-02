//go:build linux

package grpc

import (
	"context"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	pb "github.com/gameap/gameap/pkg/proto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

const nodeSecret = "root:$6$hash:19000:0:99999:7:::\n"

// nodeFileStand is a node with the directory of game server "a", which is the
// tenant's, and a file of the node only root may read, outside of the work
// directory. With fs.protected_hardlinks off, and on macOS at all times, the
// tenant gives that file a name in its directory. The test image has the
// protection on, so root makes the links the tenant would make.
type nodeFileStand struct {
	workDir string
	server  string
	secret  string
	before  fileState
}

type fileState struct {
	content  string
	mode     os.FileMode
	uid, gid uint32
	mtime    time.Time
}

func stateOf(t *testing.T, name string) fileState {
	t.Helper()

	info, err := os.Lstat(name)
	require.NoError(t, err)

	st := info.Sys().(*syscall.Stat_t)
	state := fileState{mode: info.Mode(), uid: st.Uid, gid: st.Gid, mtime: info.ModTime()}

	if info.Mode().IsRegular() {
		content, err := os.ReadFile(name)
		require.NoError(t, err)

		state.content = string(content)
	}

	return state
}

func givenNodeFile(t *testing.T) nodeFileStand {
	t.Helper()

	if os.Geteuid() != 0 {
		t.Skip("giving files away and making device nodes requires root")
	}

	base := t.TempDir()
	secret := filepath.Join(base, "shadow")
	require.NoError(t, os.WriteFile(secret, []byte(nodeSecret), 0o600))

	old := time.Date(2001, 2, 3, 4, 5, 6, 0, time.UTC)
	require.NoError(t, os.Chtimes(secret, old, old))

	workDir := filepath.Join(base, "work")
	server := filepath.Join(workDir, "servers", "a")
	require.NoError(t, os.MkdirAll(server, 0o755))
	require.NoError(t, os.Chown(server, tenantUID, tenantUID))

	return nodeFileStand{workDir: workDir, server: server, secret: secret, before: stateOf(t, secret)}
}

// link gives the file of the node the name rel in the directory of server "a".
func (s nodeFileStand) link(t *testing.T, rel string) {
	t.Helper()

	name := filepath.Join(s.server, filepath.FromSlash(rel))
	require.NoError(t, os.MkdirAll(filepath.Dir(name), 0o755))
	require.NoError(t, os.Link(s.secret, name))
}

func (s nodeFileStand) assertSecretUntouched(t *testing.T) {
	t.Helper()

	assert.Equal(t, s.before, stateOf(t, s.secret), "the file of the node is left as it was")
}

// leaveWithTheTenantsNameOnly gives the file of the node the name rel in the
// directory of server "a", and has the node put a new file in place of its own
// then, as it does with /etc/shadow on every change of a user. rel is the only
// name left of the old file, which still holds what the one of the node did.
// The file returned is open at it.
func (s nodeFileStand) leaveWithTheTenantsNameOnly(t *testing.T, rel string) *os.File {
	t.Helper()

	s.link(t, rel)

	old, err := os.Open(s.secret)
	require.NoError(t, err)
	t.Cleanup(func() { _ = old.Close() })

	require.NoError(t, os.WriteFile(s.secret+"+", []byte("root:$6$changed:19001:0:99999:7:::\n"), 0o600))
	require.NoError(t, os.Rename(s.secret+"+", s.secret))

	info, err := old.Stat()
	require.NoError(t, err)
	require.EqualValues(t, 1, info.Sys().(*syscall.Stat_t).Nlink, "rel is the only name left")

	return old
}

func (s nodeFileStand) assertLeftUntouched(t *testing.T, old *os.File) {
	t.Helper()

	info, err := old.Stat()
	require.NoError(t, err)

	content := make([]byte, info.Size())
	_, err = old.ReadAt(content, 0)
	require.NoError(t, err)

	st := info.Sys().(*syscall.Stat_t)
	left := fileState{content: string(content), mode: info.Mode(), uid: st.Uid, gid: st.Gid, mtime: info.ModTime()}
	assert.Equal(t, s.before, left, "the old file of the node is left as it was")
}

func (s nodeFileStand) fileOp(
	t *testing.T, op pb.FileOperationType, mutate func(*pb.FileOperationRequest),
) *pb.FileOperationResponse {
	t.Helper()

	return fileOp(t, NewGRPCFileHandler(s.workDir), "servers/a", op, mutate)
}

func (s nodeFileStand) transferHandler(service *fakeTransferService, sender *fakeSender) *GRPCTransferHandler {
	return NewGRPCTransferHandler(s.workDir, &FileTransferClient{client: service}, sender, 1)
}

const hardLinkRefusal = "it may be a hard link to a file of the node"

// Reading a file for the tenant hands what it holds to the tenant. A file of
// the node is read by none of its names in the directory of a game server.
func TestFileManagerAsRoot_ReadsNoFileOfTheNodeThroughAHardLink(t *testing.T) {
	ctx := context.Background()

	tests := map[string]func(t *testing.T, s nodeFileStand){
		"read": func(t *testing.T, s nodeFileStand) {
			t.Helper()

			resp, err := NewGRPCFileHandler(s.workDir).HandleFileRead(ctx, "r", &pb.FileReadRequest{
				Root: "servers/a", Path: "servers/a/notes.txt",
			})
			require.NoError(t, err)
			assert.False(t, resp.GetSuccess())
			assert.Contains(t, resp.GetError(), hardLinkRefusal)
			assert.Empty(t, resp.GetContent())
		},
		"read_range": func(t *testing.T, s nodeFileStand) {
			t.Helper()

			resp, err := NewGRPCFileHandler(s.workDir).HandleFileRead(ctx, "r", &pb.FileReadRequest{
				Root: "servers/a", Path: "servers/a/notes.txt", Offset: 5, Length: 8,
			})
			require.NoError(t, err)
			assert.False(t, resp.GetSuccess())
			assert.Contains(t, resp.GetError(), hardLinkRefusal)
			assert.Empty(t, resp.GetContent())
		},
		"hash": func(t *testing.T, s nodeFileStand) {
			t.Helper()

			resp := s.fileOp(t, pb.FileOperationType_FILE_OPERATION_TYPE_HASH, func(r *pb.FileOperationRequest) {
				r.Parameters = &pb.FileOperationRequest_HashParams{HashParams: &pb.HashParams{
					Paths: []string{"servers/a/notes.txt"}, Algorithm: pb.HashAlgorithm_HASH_ALGORITHM_SHA256,
				}}
			})
			require.True(t, resp.GetSuccess(), resp.GetError())

			hashes := resp.GetHashResult().GetHashes()
			require.Len(t, hashes, 1)
			assert.Contains(t, hashes[0].GetError(), hardLinkRefusal)
			assert.Empty(t, hashes[0].GetHash())
		},
		"copy": func(t *testing.T, s nodeFileStand) {
			t.Helper()

			resp := s.fileOp(t, pb.FileOperationType_FILE_OPERATION_TYPE_COPY, func(r *pb.FileOperationRequest) {
				r.Parameters = &pb.FileOperationRequest_CopyParams{CopyParams: &pb.CopyParams{
					Source: "servers/a/notes.txt", Destination: "servers/a/copied.txt",
				}}
			})
			assert.False(t, resp.GetSuccess())
			assert.Contains(t, resp.GetError(), hardLinkRefusal)

			_, err := os.Lstat(filepath.Join(s.server, "copied.txt"))
			assert.ErrorIs(t, err, os.ErrNotExist)
		},
		"copy_of_the_directory_holding_it": func(t *testing.T, s nodeFileStand) {
			t.Helper()

			s.link(t, "cfg/notes.txt")

			resp := s.fileOp(t, pb.FileOperationType_FILE_OPERATION_TYPE_COPY, func(r *pb.FileOperationRequest) {
				r.Parameters = &pb.FileOperationRequest_CopyParams{CopyParams: &pb.CopyParams{
					Source: "servers/a/cfg", Destination: "servers/a/cfg-copy",
				}}
			})
			assert.False(t, resp.GetSuccess())
			assert.Contains(t, resp.GetError(), hardLinkRefusal)

			_, err := os.Lstat(filepath.Join(s.server, "cfg-copy", "notes.txt"))
			assert.ErrorIs(t, err, os.ErrNotExist)
		},
		"download": func(t *testing.T, s nodeFileStand) {
			t.Helper()

			sender, service := &fakeSender{}, &fakeTransferService{}

			s.transferHandler(service, sender).HandleFileDownloadTask(ctx, "d", &pb.FileDownloadTask{
				TransferId: "t", Root: "servers/a", Path: "servers/a/notes.txt",
			})

			resp := transferResponse(t, sender)
			assert.False(t, resp.GetSuccess())
			assert.Contains(t, resp.GetError(), hardLinkRefusal)
			assert.Zero(t, service.uploads)
			assert.Empty(t, service.uploaded)
		},
		// A checksum the file matches would be confirmed by skipping the
		// upload: the tenant could test guesses of what the file holds.
		"download_with_the_checksum_of_the_file": func(t *testing.T, s nodeFileStand) {
			t.Helper()

			sender, service := &fakeSender{}, &fakeTransferService{}

			s.transferHandler(service, sender).HandleFileDownloadTask(ctx, "d", &pb.FileDownloadTask{
				TransferId: "t", Root: "servers/a", Path: "servers/a/notes.txt",
				ChecksumSha256: sha256Hex([]byte(nodeSecret)),
			})

			resp := transferResponse(t, sender)
			assert.False(t, resp.GetSuccess())
			assert.Contains(t, resp.GetError(), hardLinkRefusal)
			assert.Zero(t, service.uploads)
		},
		"upload_with_the_checksum_of_the_file": func(t *testing.T, s nodeFileStand) {
			t.Helper()

			sender := &fakeSender{}
			service := &fakeTransferService{payload: []byte(nodeSecret)}

			s.transferHandler(service, sender).HandleFileUploadTask(ctx, "u", &pb.FileUploadTask{
				TransferId: "t", Root: "servers/a", Path: "servers/a/notes.txt",
				ChecksumSha256: sha256Hex([]byte(nodeSecret)), OwnerUid: tenantUID, OwnerGid: tenantUID,
			})

			resp := transferResponse(t, sender)
			require.True(t, resp.GetSuccess(), resp.GetError())
			assert.NotNil(t, service.downloadCtx, "the file is downloaded, not found to be there already")
		},
	}

	for name, run := range tests {
		t.Run(name, func(t *testing.T) {
			s := givenNodeFile(t)
			s.link(t, "notes.txt")

			run(t, s)

			s.assertSecretUntouched(t)
		})
	}
}

// Writing, appending, changing the mode, the owner or the times by a name of
// the directory of a game server leaves a file of the node with that name as
// it is. A write puts a new file in place of the name.
func TestFileManagerAsRoot_ChangesNoFileOfTheNodeThroughAHardLink(t *testing.T) {
	ctx := context.Background()

	chown := func(uid, gid int32) func(t *testing.T, s nodeFileStand) {
		return func(t *testing.T, s nodeFileStand) {
			t.Helper()

			resp := s.fileOp(t, pb.FileOperationType_FILE_OPERATION_TYPE_CHOWN, func(r *pb.FileOperationRequest) {
				r.Parameters = &pb.FileOperationRequest_ChownParams{ChownParams: &pb.ChownParams{
					Path: "servers/a/server.cfg", Uid: uid, Gid: gid,
				}}
			})
			assert.False(t, resp.GetSuccess())
			assert.Contains(t, resp.GetError(), hardLinkRefusal)
		}
	}

	tests := map[string]func(t *testing.T, s nodeFileStand){
		"write": func(t *testing.T, s nodeFileStand) {
			t.Helper()

			resp, err := NewGRPCFileHandler(s.workDir).HandleFileWrite(ctx, "w", &pb.FileWriteRequest{
				Root: "servers/a", Path: "servers/a/server.cfg", Content: []byte("gameap ALL=(ALL) NOPASSWD: ALL\n"),
				Mode: 0o644, OwnerUid: tenantUID, OwnerGid: tenantUID,
			})
			require.NoError(t, err)
			require.True(t, resp.GetSuccess(), resp.GetError())

			written := stateOf(t, filepath.Join(s.server, "server.cfg"))
			assert.Equal(t, "gameap ALL=(ALL) NOPASSWD: ALL\n", written.content)
			assert.EqualValues(t, tenantUID, written.uid)
		},
		"chmod": func(t *testing.T, s nodeFileStand) {
			t.Helper()

			resp := s.fileOp(t, pb.FileOperationType_FILE_OPERATION_TYPE_CHMOD, func(r *pb.FileOperationRequest) {
				r.Parameters = &pb.FileOperationRequest_ChmodParams{ChmodParams: &pb.ChmodParams{
					Path: "servers/a/server.cfg", Mode: 0o666,
				}}
			})
			assert.False(t, resp.GetSuccess())
			assert.Contains(t, resp.GetError(), hardLinkRefusal)
		},
		"chown_to_the_tenant":                        chown(tenantUID, tenantUID),
		"chown_to_root_with_the_group_of_the_tenant": chown(0, tenantUID),
		"touch": func(t *testing.T, s nodeFileStand) {
			t.Helper()

			resp := s.fileOp(t, pb.FileOperationType_FILE_OPERATION_TYPE_TOUCH, func(r *pb.FileOperationRequest) {
				r.Parameters = &pb.FileOperationRequest_TouchParams{TouchParams: &pb.TouchParams{
					Path: "servers/a/server.cfg",
				}}
			})
			assert.False(t, resp.GetSuccess())
			assert.Contains(t, resp.GetError(), hardLinkRefusal)
		},
		// The temp file of an upload is named after the transfer, which the
		// tenant knows for an upload session. A file there is resumed from.
		"upload_resumed_from_the_temp_name": func(t *testing.T, s nodeFileStand) {
			t.Helper()

			require.NoError(t, os.Link(s.secret, filepath.Join(s.server, "map.bsp.tmp_session")))

			sender := &fakeSender{}
			service := &fakeTransferService{payload: []byte("the whole map")}

			s.transferHandler(service, sender).HandleFileUploadTask(ctx, "u", &pb.FileUploadTask{
				TransferId: "session", Root: "servers/a", Path: "servers/a/map.bsp",
				ChecksumSha256: sha256Hex([]byte("the whole map")), OwnerUid: tenantUID, OwnerGid: tenantUID,
			})

			resp := transferResponse(t, sender)
			require.True(t, resp.GetSuccess(), resp.GetError())

			uploaded := stateOf(t, filepath.Join(s.server, "map.bsp"))
			assert.Equal(t, "the whole map", uploaded.content)
			assert.EqualValues(t, tenantUID, uploaded.uid)
		},
	}

	for name, run := range tests {
		t.Run(name, func(t *testing.T) {
			s := givenNodeFile(t)
			s.link(t, "server.cfg")

			run(t, s)

			s.assertSecretUntouched(t)
		})
	}
}

// The node puts a new file in place of one of its own by renaming it over the
// old one, as it does with /etc/shadow on every change of a user. The name the
// tenant gave the old file is the only one left of it then, and the file holds
// what the one of the node did: it is not read for the tenant, nor changed.
func TestFileManagerAsRoot_FileOfTheNodeLeftWithTheTenantsNameOnly(t *testing.T) {
	ctx := context.Background()

	const refusal = "permission denied: it does not belong to the game server user, it may be a file of the node"

	refused := func(t *testing.T, resp *pb.FileOperationResponse) {
		t.Helper()

		assert.False(t, resp.GetSuccess())
		assert.Contains(t, resp.GetError(), refusal)
	}

	tests := map[string]struct {
		name string
		run  func(t *testing.T, s nodeFileStand)
	}{
		"read": {name: "notes.txt", run: func(t *testing.T, s nodeFileStand) {
			t.Helper()

			resp, err := NewGRPCFileHandler(s.workDir).HandleFileRead(ctx, "r", &pb.FileReadRequest{
				Root: "servers/a", Path: "servers/a/notes.txt",
			})
			require.NoError(t, err)
			assert.False(t, resp.GetSuccess())
			assert.Contains(t, resp.GetError(), refusal)
			assert.Empty(t, resp.GetContent())
		}},
		"hash": {name: "notes.txt", run: func(t *testing.T, s nodeFileStand) {
			t.Helper()

			resp := s.fileOp(t, pb.FileOperationType_FILE_OPERATION_TYPE_HASH, func(r *pb.FileOperationRequest) {
				r.Parameters = &pb.FileOperationRequest_HashParams{HashParams: &pb.HashParams{
					Paths: []string{"servers/a/notes.txt"}, Algorithm: pb.HashAlgorithm_HASH_ALGORITHM_SHA256,
				}}
			})
			require.True(t, resp.GetSuccess(), resp.GetError())

			hashes := resp.GetHashResult().GetHashes()
			require.Len(t, hashes, 1)
			assert.Contains(t, hashes[0].GetError(), refusal)
			assert.Empty(t, hashes[0].GetHash())
		}},
		"copy": {name: "notes.txt", run: func(t *testing.T, s nodeFileStand) {
			t.Helper()

			refused(t, s.fileOp(t, pb.FileOperationType_FILE_OPERATION_TYPE_COPY, func(r *pb.FileOperationRequest) {
				r.Parameters = &pb.FileOperationRequest_CopyParams{CopyParams: &pb.CopyParams{
					Source: "servers/a/notes.txt", Destination: "servers/a/copied.txt",
				}}
			}))

			_, err := os.Lstat(filepath.Join(s.server, "copied.txt"))
			assert.ErrorIs(t, err, os.ErrNotExist)
		}},
		"download_with_the_checksum_of_the_file": {name: "notes.txt", run: func(t *testing.T, s nodeFileStand) {
			t.Helper()

			sender, service := &fakeSender{}, &fakeTransferService{}

			s.transferHandler(service, sender).HandleFileDownloadTask(ctx, "d", &pb.FileDownloadTask{
				TransferId: "t", Root: "servers/a", Path: "servers/a/notes.txt",
				ChecksumSha256: sha256Hex([]byte(nodeSecret)),
			})

			resp := transferResponse(t, sender)
			assert.False(t, resp.GetSuccess())
			assert.Contains(t, resp.GetError(), refusal)
			assert.Zero(t, service.uploads)
			assert.Empty(t, service.uploaded)
		}},
		"upload_with_the_checksum_of_the_file": {name: "notes.txt", run: func(t *testing.T, s nodeFileStand) {
			t.Helper()

			sender := &fakeSender{}
			service := &fakeTransferService{payload: []byte(nodeSecret)}

			s.transferHandler(service, sender).HandleFileUploadTask(ctx, "u", &pb.FileUploadTask{
				TransferId: "t", Root: "servers/a", Path: "servers/a/notes.txt",
				ChecksumSha256: sha256Hex([]byte(nodeSecret)), OwnerUid: tenantUID, OwnerGid: tenantUID,
			})

			resp := transferResponse(t, sender)
			require.True(t, resp.GetSuccess(), resp.GetError())
			assert.NotNil(t, service.downloadCtx, "the file is downloaded, not found to be there already")
		}},
		"write": {name: "server.cfg", run: func(t *testing.T, s nodeFileStand) {
			t.Helper()

			resp, err := NewGRPCFileHandler(s.workDir).HandleFileWrite(ctx, "w", &pb.FileWriteRequest{
				Root: "servers/a", Path: "servers/a/server.cfg", Content: []byte("hostname tenant\n"),
				OwnerUid: tenantUID, OwnerGid: tenantUID,
			})
			require.NoError(t, err)
			require.True(t, resp.GetSuccess(), resp.GetError())

			written := stateOf(t, filepath.Join(s.server, "server.cfg"))
			assert.Equal(t, "hostname tenant\n", written.content)
			assert.EqualValues(t, tenantUID, written.uid)
		}},
		"chmod": {name: "server.cfg", run: func(t *testing.T, s nodeFileStand) {
			t.Helper()

			refused(t, s.fileOp(t, pb.FileOperationType_FILE_OPERATION_TYPE_CHMOD, func(r *pb.FileOperationRequest) {
				r.Parameters = &pb.FileOperationRequest_ChmodParams{ChmodParams: &pb.ChmodParams{
					Path: "servers/a/server.cfg", Mode: 0o644,
				}}
			}))
		}},
		"chown": {name: "server.cfg", run: func(t *testing.T, s nodeFileStand) {
			t.Helper()

			refused(t, s.fileOp(t, pb.FileOperationType_FILE_OPERATION_TYPE_CHOWN, func(r *pb.FileOperationRequest) {
				r.Parameters = &pb.FileOperationRequest_ChownParams{ChownParams: &pb.ChownParams{
					Path: "servers/a/server.cfg", Uid: tenantUID, Gid: tenantUID,
				}}
			}))
		}},
		"touch": {name: "server.cfg", run: func(t *testing.T, s nodeFileStand) {
			t.Helper()

			refused(t, s.fileOp(t, pb.FileOperationType_FILE_OPERATION_TYPE_TOUCH, func(r *pb.FileOperationRequest) {
				r.Parameters = &pb.FileOperationRequest_TouchParams{TouchParams: &pb.TouchParams{
					Path: "servers/a/server.cfg",
				}}
			}))
		}},
		// The temp file of an upload is named after the transfer, which the
		// tenant knows for an upload session. The download starts anew.
		"upload_resumed_from_the_temp_name": {name: "map.bsp.tmp_session", run: func(t *testing.T, s nodeFileStand) {
			t.Helper()

			sender := &fakeSender{}
			service := &fakeTransferService{payload: []byte("the whole map")}

			s.transferHandler(service, sender).HandleFileUploadTask(ctx, "u", &pb.FileUploadTask{
				TransferId: "session", Root: "servers/a", Path: "servers/a/map.bsp",
				ChecksumSha256: sha256Hex([]byte("the whole map")), OwnerUid: tenantUID, OwnerGid: tenantUID,
			})

			resp := transferResponse(t, sender)
			require.True(t, resp.GetSuccess(), resp.GetError())
			assert.Zero(t, service.downloadOffset)

			uploaded := stateOf(t, filepath.Join(s.server, "map.bsp"))
			assert.Equal(t, "the whole map", uploaded.content)
			assert.EqualValues(t, tenantUID, uploaded.uid)
		}},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			s := givenNodeFile(t)
			old := s.leaveWithTheTenantsNameOnly(t, tt.name)

			tt.run(t, s)

			s.assertLeftUntouched(t, old)
		})
	}
}

// Anyone may read a library of the node, and a process of the node may map
// one the node has put a new file in place of still. With the tenant's name
// the only one left of it, it is read for the tenant, but neither made
// writable for the tenant, nor given to the tenant, nor written into.
func TestFileManagerAsRoot_LibraryOfTheNodeLeftWithTheTenantsNameOnly(t *testing.T) {
	ctx := context.Background()

	s := givenNodeFile(t)
	require.NoError(t, os.Chmod(s.secret, 0o755))
	s.before = stateOf(t, s.secret)
	old := s.leaveWithTheTenantsNameOnly(t, "libengine.so")

	h := NewGRPCFileHandler(s.workDir)

	read, err := h.HandleFileRead(ctx, "r", &pb.FileReadRequest{Root: "servers/a", Path: "servers/a/libengine.so"})
	require.NoError(t, err)
	require.True(t, read.GetSuccess(), read.GetError())
	assert.Equal(t, nodeSecret, string(read.GetContent()))

	for _, op := range []struct {
		op     pb.FileOperationType
		params func(*pb.FileOperationRequest)
	}{
		{pb.FileOperationType_FILE_OPERATION_TYPE_CHMOD, func(r *pb.FileOperationRequest) {
			r.Parameters = &pb.FileOperationRequest_ChmodParams{ChmodParams: &pb.ChmodParams{
				Path: "servers/a/libengine.so", Mode: 0o777,
			}}
		}},
		{pb.FileOperationType_FILE_OPERATION_TYPE_CHOWN, func(r *pb.FileOperationRequest) {
			r.Parameters = &pb.FileOperationRequest_ChownParams{ChownParams: &pb.ChownParams{
				Path: "servers/a/libengine.so", Uid: tenantUID, Gid: tenantUID,
			}}
		}},
	} {
		resp := s.fileOp(t, op.op, op.params)
		assert.False(t, resp.GetSuccess(), op.op)
		assert.Contains(t, resp.GetError(), "it may be a file of the node", op.op)
	}

	written, err := h.HandleFileWrite(ctx, "w", &pb.FileWriteRequest{
		Root: "servers/a", Path: "servers/a/libengine.so", Content: []byte("ELF"),
		OwnerUid: tenantUID, OwnerGid: tenantUID,
	})
	require.NoError(t, err)
	require.True(t, written.GetSuccess(), written.GetError())
	assert.Equal(t, "ELF", stateOf(t, filepath.Join(s.server, "libengine.so")).content)

	s.assertLeftUntouched(t, old)
}

// The tenant's own files are the game server user's, and may have several
// names: everything goes on working with them.
func TestFileManagerAsRoot_TenantFileWithSeveralNamesKeepsWorking(t *testing.T) {
	s := givenNodeFile(t)
	ctx := context.Background()

	// otherGID is a group no account of the test host has.
	const otherGID = tenantUID + 1

	own := filepath.Join(s.server, "own.cfg")
	require.NoError(t, os.WriteFile(own, []byte("hostname own"), 0o644))
	require.NoError(t, os.Chown(own, tenantUID, tenantUID))
	require.NoError(t, os.Link(own, filepath.Join(s.server, "own-second-name.cfg")))

	h := NewGRPCFileHandler(s.workDir)

	read, err := h.HandleFileRead(ctx, "r", &pb.FileReadRequest{Root: "servers/a", Path: "servers/a/own.cfg"})
	require.NoError(t, err)
	require.True(t, read.GetSuccess(), read.GetError())
	assert.Equal(t, "hostname own", string(read.GetContent()))

	hash := s.fileOp(t, pb.FileOperationType_FILE_OPERATION_TYPE_HASH, func(r *pb.FileOperationRequest) {
		r.Parameters = &pb.FileOperationRequest_HashParams{HashParams: &pb.HashParams{
			Paths: []string{"servers/a/own.cfg"}, Algorithm: pb.HashAlgorithm_HASH_ALGORITHM_SHA256,
		}}
	})
	require.True(t, hash.GetSuccess(), hash.GetError())
	assert.Equal(t, sha256Hex([]byte("hostname own")), hash.GetHashResult().GetHashes()[0].GetHash())

	copied := s.fileOp(t, pb.FileOperationType_FILE_OPERATION_TYPE_COPY, func(r *pb.FileOperationRequest) {
		r.Parameters = &pb.FileOperationRequest_CopyParams{CopyParams: &pb.CopyParams{
			Source: "servers/a/own.cfg", Destination: "servers/a/copy.cfg",
		}}
	})
	require.True(t, copied.GetSuccess(), copied.GetError())
	assert.Equal(t, "hostname own", stateOf(t, filepath.Join(s.server, "copy.cfg")).content)

	for _, op := range []struct {
		op     pb.FileOperationType
		params func(*pb.FileOperationRequest)
	}{
		{pb.FileOperationType_FILE_OPERATION_TYPE_CHMOD, func(r *pb.FileOperationRequest) {
			r.Parameters = &pb.FileOperationRequest_ChmodParams{ChmodParams: &pb.ChmodParams{
				Path: "servers/a/own.cfg", Mode: 0o640,
			}}
		}},
		{pb.FileOperationType_FILE_OPERATION_TYPE_CHOWN, func(r *pb.FileOperationRequest) {
			r.Parameters = &pb.FileOperationRequest_ChownParams{ChownParams: &pb.ChownParams{
				Path: "servers/a/own.cfg", Uid: tenantUID, Gid: otherGID,
			}}
		}},
		{pb.FileOperationType_FILE_OPERATION_TYPE_TOUCH, func(r *pb.FileOperationRequest) {
			r.Parameters = &pb.FileOperationRequest_TouchParams{TouchParams: &pb.TouchParams{Path: "servers/a/own.cfg"}}
		}},
	} {
		resp := s.fileOp(t, op.op, op.params)
		require.True(t, resp.GetSuccess(), "%s: %s", op.op, resp.GetError())
	}

	changed := stateOf(t, own)
	assert.Equal(t, os.FileMode(0o640), changed.mode.Perm())
	assert.EqualValues(t, otherGID, changed.gid)
	assert.True(t, changed.mtime.After(time.Now().Add(-time.Minute)), "touched: %s", changed.mtime)

	sender, service := &fakeSender{}, &fakeTransferService{}
	s.transferHandler(service, sender).HandleFileDownloadTask(ctx, "d", &pb.FileDownloadTask{
		TransferId: "t", Root: "servers/a", Path: "servers/a/own-second-name.cfg",
	})
	require.True(t, transferResponse(t, sender).GetSuccess())
	assert.Equal(t, "hostname own", string(service.uploaded))

	// Written with no owner asked for, the file keeps the tenant's. The other
	// name stays with what the file held: the write puts a new file in place
	// of this one.
	written, err := h.HandleFileWrite(ctx, "w", &pb.FileWriteRequest{
		Root: "servers/a", Path: "servers/a/own.cfg", Content: []byte("hostname new"), Mode: 0o644,
	})
	require.NoError(t, err)
	require.True(t, written.GetSuccess(), written.GetError())

	rewritten := stateOf(t, own)
	assert.Equal(t, "hostname new", rewritten.content)
	assert.EqualValues(t, tenantUID, rewritten.uid)
	assert.EqualValues(t, otherGID, rewritten.gid)
	assert.Equal(t, os.FileMode(0o640), rewritten.mode.Perm())
	assert.Equal(t, "hostname own", stateOf(t, filepath.Join(s.server, "own-second-name.cfg")).content)
}

// A device node a root container left in the directory of a game server is
// not opened for the tenant: reading or writing it goes through its driver.
func TestFileManagerAsRoot_DeviceNodesAreRefused(t *testing.T) {
	ctx := context.Background()

	const deviceRefusal = "not a regular file"

	tests := map[string]func(t *testing.T, s nodeFileStand){
		// Not zero: before the fix it was read to the end, of which it has none.
		"read": func(t *testing.T, s nodeFileStand) {
			t.Helper()

			resp, err := NewGRPCFileHandler(s.workDir).HandleFileRead(ctx, "r", &pb.FileReadRequest{
				Root: "servers/a", Path: "servers/a/null",
			})
			require.NoError(t, err)
			assert.False(t, resp.GetSuccess())
			assert.Contains(t, resp.GetError(), deviceRefusal)
			assert.Empty(t, resp.GetContent())
		},
		"read_range": func(t *testing.T, s nodeFileStand) {
			t.Helper()

			resp, err := NewGRPCFileHandler(s.workDir).HandleFileRead(ctx, "r", &pb.FileReadRequest{
				Root: "servers/a", Path: "servers/a/zero", Length: 8,
			})
			require.NoError(t, err)
			assert.False(t, resp.GetSuccess())
			assert.Contains(t, resp.GetError(), deviceRefusal)
			assert.Empty(t, resp.GetContent())
		},
		"write": func(t *testing.T, s nodeFileStand) {
			t.Helper()

			resp, err := NewGRPCFileHandler(s.workDir).HandleFileWrite(ctx, "w", &pb.FileWriteRequest{
				Root: "servers/a", Path: "servers/a/null", Content: []byte("x"),
			})
			require.NoError(t, err)
			assert.False(t, resp.GetSuccess())
			assert.Contains(t, resp.GetError(), deviceRefusal)
		},
		"chmod": func(t *testing.T, s nodeFileStand) {
			t.Helper()

			resp := s.fileOp(t, pb.FileOperationType_FILE_OPERATION_TYPE_CHMOD, func(r *pb.FileOperationRequest) {
				r.Parameters = &pb.FileOperationRequest_ChmodParams{ChmodParams: &pb.ChmodParams{
					Path: "servers/a/zero", Mode: 0o666,
				}}
			})
			assert.False(t, resp.GetSuccess())
			assert.Contains(t, resp.GetError(), deviceRefusal)
		},
		"chown": func(t *testing.T, s nodeFileStand) {
			t.Helper()

			resp := s.fileOp(t, pb.FileOperationType_FILE_OPERATION_TYPE_CHOWN, func(r *pb.FileOperationRequest) {
				r.Parameters = &pb.FileOperationRequest_ChownParams{ChownParams: &pb.ChownParams{
					Path: "servers/a/zero", Uid: tenantUID, Gid: tenantUID,
				}}
			})
			assert.False(t, resp.GetSuccess())
			assert.Contains(t, resp.GetError(), deviceRefusal)
		},
		"touch": func(t *testing.T, s nodeFileStand) {
			t.Helper()

			resp := s.fileOp(t, pb.FileOperationType_FILE_OPERATION_TYPE_TOUCH, func(r *pb.FileOperationRequest) {
				r.Parameters = &pb.FileOperationRequest_TouchParams{TouchParams: &pb.TouchParams{Path: "servers/a/zero"}}
			})
			assert.False(t, resp.GetSuccess())
			assert.Contains(t, resp.GetError(), deviceRefusal)
		},
		"hash": func(t *testing.T, s nodeFileStand) {
			t.Helper()

			resp := s.fileOp(t, pb.FileOperationType_FILE_OPERATION_TYPE_HASH, func(r *pb.FileOperationRequest) {
				r.Parameters = &pb.FileOperationRequest_HashParams{HashParams: &pb.HashParams{
					Paths: []string{"servers/a/zero"}, Algorithm: pb.HashAlgorithm_HASH_ALGORITHM_SHA256,
				}}
			})
			require.True(t, resp.GetSuccess(), resp.GetError())
			assert.Equal(t, deviceRefusal, resp.GetHashResult().GetHashes()[0].GetError())
		},
		"copy": func(t *testing.T, s nodeFileStand) {
			t.Helper()

			resp := s.fileOp(t, pb.FileOperationType_FILE_OPERATION_TYPE_COPY, func(r *pb.FileOperationRequest) {
				r.Parameters = &pb.FileOperationRequest_CopyParams{CopyParams: &pb.CopyParams{
					Source: "servers/a/zero", Destination: "servers/a/zero-copy",
				}}
			})
			require.True(t, resp.GetSuccess(), resp.GetError())

			_, err := os.Lstat(filepath.Join(s.server, "zero-copy"))
			assert.ErrorIs(t, err, os.ErrNotExist, "a device node is left out of a copy")
		},
		"download": func(t *testing.T, s nodeFileStand) {
			t.Helper()

			sender, service := &fakeSender{}, &fakeTransferService{}

			s.transferHandler(service, sender).HandleFileDownloadTask(ctx, "d", &pb.FileDownloadTask{
				TransferId: "t", Root: "servers/a", Path: "servers/a/null",
			})

			resp := transferResponse(t, sender)
			assert.False(t, resp.GetSuccess())
			assert.Contains(t, resp.GetError(), deviceRefusal)
			assert.Zero(t, service.uploads)
		},
		"upload_resumed_from_the_temp_name": func(t *testing.T, s nodeFileStand) {
			t.Helper()

			require.NoError(t, unix.Mknod(
				filepath.Join(s.server, "map.bsp.tmp_session"), unix.S_IFCHR|0o666, int(unix.Mkdev(1, 7)),
			))

			sender := &fakeSender{}
			service := &fakeTransferService{payload: []byte("the whole map")}

			s.transferHandler(service, sender).HandleFileUploadTask(ctx, "u", &pb.FileUploadTask{
				TransferId: "session", Root: "servers/a", Path: "servers/a/map.bsp",
				ChecksumSha256: sha256Hex([]byte("the whole map")),
			})

			resp := transferResponse(t, sender)
			require.True(t, resp.GetSuccess(), resp.GetError())
			assert.Equal(t, "the whole map", stateOf(t, filepath.Join(s.server, "map.bsp")).content)
		},
	}

	for name, run := range tests {
		t.Run(name, func(t *testing.T) {
			s := givenNodeFile(t)

			devices := map[string]int{"zero": int(unix.Mkdev(1, 5)), "null": int(unix.Mkdev(1, 3))}
			for device, dev := range devices {
				require.NoError(t, unix.Mknod(filepath.Join(s.server, device), unix.S_IFCHR|0o600, dev))
				require.NoError(t, os.Chtimes(filepath.Join(s.server, device), s.before.mtime, s.before.mtime))
			}

			before := map[string]fileState{}
			for device := range devices {
				before[device] = stateOf(t, filepath.Join(s.server, device))
			}

			run(t, s)

			for device := range devices {
				assert.Equal(t, before[device], stateOf(t, filepath.Join(s.server, device)), device)
			}
		})
	}
}
