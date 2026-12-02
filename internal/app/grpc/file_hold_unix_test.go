//go:build linux || darwin

package grpc

import (
	"archive/zip"
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/gameap/daemon/internal/app/fsutil"
	pb "github.com/gameap/gameap/pkg/proto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// panelHeldPhrase is what the panel tells a refusal of a held game server
// directory by: it answers 409 Conflict to a message that holds it, see
// gameap-api internal/daemon/file_errors.go.
const panelHeldPhrase = "is being installed"

// heldRefusalOfA is the whole refusal of a request into the held directory
// servers/a, a read as well as a change: it asks to try again later, and says
// nothing of files that cannot be changed.
const heldRefusalOfA = "servers/a: the game server directory is being installed, " +
	"try again once the installation is over"

// fileManagerBoundaries confines the requests of the panel the way the daemon
// does, see definitions.FileManagerBoundaries: they are made for the users the
// game servers run as, here the user of the daemon, which owns the files of
// the test.
func fileManagerBoundaries() []fsutil.ConfineOption {
	return []fsutil.ConfineOption{fsutil.WithServerTenants(serverTenants{{Dir: "servers/a"}, {Dir: "servers/b"}})}
}

// heldChanges is every way the panel can ask the daemon to change what lies in
// the directory of server "a". Each one runs with the request root the panel
// names, "servers/a" for what it does on behalf of the server, and none for
// what it does on the node.
func heldChanges(t *testing.T, workDir string) map[string]func() opResult {
	t.Helper()

	ctx := context.Background()
	opts := fileManagerBoundaries()
	files := NewGRPCFileHandler(workDir, opts...)

	op := func(root string, kind pb.FileOperationType, mutate func(*pb.FileOperationRequest)) func() opResult {
		return func() opResult { return opOutcome(fileOp(t, files, root, kind, mutate)) }
	}

	archive := func(req *pb.ArchiveRequest) func() opResult {
		return func() opResult {
			sender := &fakeSender{}
			NewGRPCArchiveHandler(workDir, sender, 1, opts...).HandleArchiveRequest(ctx, req)

			resp := sender.waitFinalResponse(t, req.GetRequestId())

			return opResult{success: resp.GetSuccess(), err: resp.GetError()}
		}
	}

	return map[string]func() opResult{
		"write": func() opResult {
			resp, err := files.HandleFileWrite(ctx, "w", &pb.FileWriteRequest{
				Path: "servers/a/own.txt", Content: []byte("changed"), Root: "servers/a",
			})
			require.NoError(t, err)

			return opResult{resp.GetSuccess(), resp.GetError()}
		},
		"delete": op("servers/a", pb.FileOperationType_FILE_OPERATION_TYPE_DELETE, func(r *pb.FileOperationRequest) {
			r.Parameters = &pb.FileOperationRequest_DeleteParams{
				DeleteParams: &pb.DeleteParams{Path: "servers/a/cstrike", Recursive: true},
			}
		}),
		"move_inside": op("servers/a", pb.FileOperationType_FILE_OPERATION_TYPE_MOVE, func(r *pb.FileOperationRequest) {
			r.Parameters = &pb.FileOperationRequest_MoveParams{
				MoveParams: &pb.MoveParams{Source: "servers/a/cstrike/maps/de.bsp", Destination: "servers/a/de.bsp"},
			}
		}),
		"move_out": op("", pb.FileOperationType_FILE_OPERATION_TYPE_MOVE, func(r *pb.FileOperationRequest) {
			r.Parameters = &pb.FileOperationRequest_MoveParams{
				MoveParams: &pb.MoveParams{Source: "servers/a/own.txt", Destination: "servers/b/own.txt"},
			}
		}),
		"move_in": op("", pb.FileOperationType_FILE_OPERATION_TYPE_MOVE, func(r *pb.FileOperationRequest) {
			r.Parameters = &pb.FileOperationRequest_MoveParams{
				MoveParams: &pb.MoveParams{Source: "servers/b/victim.txt", Destination: "servers/a/victim.txt"},
			}
		}),
		"move_the_directory_holding_it": op("", pb.FileOperationType_FILE_OPERATION_TYPE_MOVE, func(r *pb.FileOperationRequest) {
			r.Parameters = &pb.FileOperationRequest_MoveParams{
				MoveParams: &pb.MoveParams{Source: "servers", Destination: "moved"},
			}
		}),
		"copy_in": op("", pb.FileOperationType_FILE_OPERATION_TYPE_COPY, func(r *pb.FileOperationRequest) {
			r.Parameters = &pb.FileOperationRequest_CopyParams{
				CopyParams: &pb.CopyParams{Source: "servers/b/cstrike", Destination: "servers/a/copied"},
			}
		}),
		"chmod": op("servers/a", pb.FileOperationType_FILE_OPERATION_TYPE_CHMOD, func(r *pb.FileOperationRequest) {
			r.Parameters = &pb.FileOperationRequest_ChmodParams{
				ChmodParams: &pb.ChmodParams{Path: "servers/a/own.txt", Mode: 0o600},
			}
		}),
		"chown": op("servers/a", pb.FileOperationType_FILE_OPERATION_TYPE_CHOWN, func(r *pb.FileOperationRequest) {
			r.Parameters = &pb.FileOperationRequest_ChownParams{
				ChownParams: &pb.ChownParams{
					Path: "servers/a/own.txt", Uid: int32(os.Getuid()), Gid: int32(os.Getgid()),
				},
			}
		}),
		"mkdir": op("servers/a", pb.FileOperationType_FILE_OPERATION_TYPE_MKDIR, func(r *pb.FileOperationRequest) {
			r.Parameters = &pb.FileOperationRequest_MkdirParams{
				MkdirParams: &pb.MkdirParams{Path: "servers/a/addons/new", Recursive: true},
			}
		}),
		"touch": op("servers/a", pb.FileOperationType_FILE_OPERATION_TYPE_TOUCH, func(r *pb.FileOperationRequest) {
			r.Parameters = &pb.FileOperationRequest_TouchParams{
				TouchParams: &pb.TouchParams{Path: "servers/a/touched.txt"},
			}
		}),
		"upload": func() opResult {
			sender := &fakeSender{}
			service := &fakeTransferService{payload: []byte("uploaded payload")}

			NewGRPCTransferHandler(workDir, &FileTransferClient{client: service}, sender, 1, opts...).
				HandleFileUploadTask(ctx, "u", &pb.FileUploadTask{
					TransferId: "tid", Path: "servers/a/uploaded.txt", Root: "servers/a",
				})

			resp := transferResponse(t, sender)

			return opResult{resp.GetSuccess(), resp.GetError()}
		},
		"unpack": archive(&pb.ArchiveRequest{
			RequestId: "x",
			Operation: &pb.ArchiveRequest_Extract{
				Extract: &pb.ExtractArchiveParams{
					ArchivePath:       "servers/b/pack.zip",
					Destination:       "servers/a/unpacked",
					Format:            pb.ArchiveFormat_ARCHIVE_FORMAT_ZIP,
					CreateDestination: true,
				},
			},
		}),
		"pack": archive(&pb.ArchiveRequest{
			RequestId: "c",
			Operation: &pb.ArchiveRequest_Create{
				Create: &pb.CreateArchiveParams{
					ArchivePath: "servers/a/backup.zip",
					Format:      pb.ArchiveFormat_ARCHIVE_FORMAT_ZIP,
					BasePath:    "servers/a",
					Sources:     []string{"cstrike"},
				},
			},
		}),
	}
}

func writeZip(t *testing.T, path string, files map[string]string) {
	t.Helper()

	f, err := os.Create(path)
	require.NoError(t, err)

	w := zip.NewWriter(f)

	for name, content := range files {
		entry, err := w.Create(name)
		require.NoError(t, err)

		_, err = entry.Write([]byte(content))
		require.NoError(t, err)
	}

	require.NoError(t, w.Close())
	require.NoError(t, f.Close())
}

// While a game server directory is installed by a container, and until the
// daemon has swept what the container left there, the daemon changes nothing
// in it on request of the panel: it works as root, and a file it moved from a
// directory the sweep had not reached yet into one the sweep had passed would
// stay unchecked. Every refusal holds the words the panel tells it by. Once
// the directory is released, the same requests succeed.
func TestGRPCHandlers_ChangeNothingInAHeldServerDir(t *testing.T) {
	t.Parallel()

	for name := range heldChanges(t, t.TempDir()) {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			workDir := tenantWorkDir(t)
			writeZip(t, filepath.Join(workDir, "servers", "b", "pack.zip"), map[string]string{"unpacked.txt": "x"})

			release, err := fsutil.HoldServerDir(context.Background(), workDir, "servers/a", nil)
			require.NoError(t, err)

			defer release()

			change := heldChanges(t, workDir)[name]
			before := snapshotTree(t, workDir)

			outcome := change()

			assert.False(t, outcome.success)
			assert.Contains(t, outcome.err, "the game server directory is being installed")
			assert.Contains(t, outcome.err, panelHeldPhrase)
			assert.Equal(t, before, snapshotTree(t, workDir))

			release()

			outcome = change()

			assert.True(t, outcome.success, outcome.err)
		})
	}
}

// heldReads is every way the panel can ask the daemon to read what lies in the
// directory of server "a", with the request root it names.
func heldReads(t *testing.T, workDir string) map[string]func() opResult {
	t.Helper()

	ctx := context.Background()
	opts := fileManagerBoundaries()
	files := NewGRPCFileHandler(workDir, opts...)

	op := func(root string, kind pb.FileOperationType, mutate func(*pb.FileOperationRequest)) func() opResult {
		return func() opResult { return opOutcome(fileOp(t, files, root, kind, mutate)) }
	}

	return map[string]func() opResult{
		"read": func() opResult {
			resp, err := files.HandleFileRead(ctx, "r", &pb.FileReadRequest{Path: "servers/a/own.txt", Root: "servers/a"})
			require.NoError(t, err)

			return opResult{resp.GetSuccess(), resp.GetError()}
		},
		"list": func() opResult {
			resp, err := files.HandleFileList(ctx, "l", &pb.FileListRequest{Path: "servers/a/cstrike", Root: "servers/a"})
			require.NoError(t, err)

			return opResult{resp.GetSuccess(), resp.GetError()}
		},
		"list_the_directory": func() opResult {
			resp, err := files.HandleFileList(ctx, "l", &pb.FileListRequest{Path: "servers/a", Root: "servers/a"})
			require.NoError(t, err)

			return opResult{resp.GetSuccess(), resp.GetError()}
		},
		"stat": op("servers/a", pb.FileOperationType_FILE_OPERATION_TYPE_STAT, func(r *pb.FileOperationRequest) {
			r.Parameters = &pb.FileOperationRequest_StatParams{StatParams: &pb.StatParams{Path: "servers/a/own.txt"}}
		}),
		"exists": op("servers/a", pb.FileOperationType_FILE_OPERATION_TYPE_EXISTS, func(r *pb.FileOperationRequest) {
			r.Parameters = &pb.FileOperationRequest_ExistsParams{ExistsParams: &pb.ExistsParams{Path: "servers/a/own.txt"}}
		}),
		"hash": func() opResult {
			resp := fileOp(t, files, "servers/a", pb.FileOperationType_FILE_OPERATION_TYPE_HASH,
				func(r *pb.FileOperationRequest) {
					r.Parameters = &pb.FileOperationRequest_HashParams{HashParams: &pb.HashParams{
						Paths: []string{"servers/a/own.txt"}, Algorithm: pb.HashAlgorithm_HASH_ALGORITHM_SHA256,
					}}
				},
			)
			require.True(t, resp.GetSuccess(), resp.GetError())
			require.Len(t, resp.GetHashResult().GetHashes(), 1)

			hash := resp.GetHashResult().GetHashes()[0]

			return opResult{hash.GetError() == "" && hash.GetHash() != "", hash.GetError()}
		},
		"download": func() opResult {
			sender, service := &fakeSender{}, &fakeTransferService{}

			NewGRPCTransferHandler(workDir, &FileTransferClient{client: service}, sender, 1, opts...).
				HandleFileDownloadTask(ctx, "d", &pb.FileDownloadTask{
					TransferId: "t", Path: "servers/a/own.txt", Root: "servers/a",
				})

			resp := transferResponse(t, sender)

			return opResult{resp.GetSuccess() && service.uploads == 1, resp.GetError()}
		},
		"copy_out": op("", pb.FileOperationType_FILE_OPERATION_TYPE_COPY, func(r *pb.FileOperationRequest) {
			r.Parameters = &pb.FileOperationRequest_CopyParams{
				CopyParams: &pb.CopyParams{Source: "servers/a/cstrike", Destination: "servers/b/from-a"},
			}
		}),
		"pack_out": func() opResult {
			sender := &fakeSender{}
			req := &pb.ArchiveRequest{
				RequestId: "o",
				Operation: &pb.ArchiveRequest_Create{
					Create: &pb.CreateArchiveParams{
						ArchivePath: "servers/b/a.zip",
						Format:      pb.ArchiveFormat_ARCHIVE_FORMAT_ZIP,
						BasePath:    "servers/a",
						Sources:     []string{"cstrike"},
					},
				},
			}

			NewGRPCArchiveHandler(workDir, sender, 1, opts...).HandleArchiveRequest(ctx, req)

			resp := sender.waitFinalResponse(t, req.GetRequestId())

			return opResult{success: resp.GetSuccess(), err: resp.GetError()}
		},
	}
}

// Nor does the file manager read the held directory by a path that leads into
// it, before its owner is looked at: the installation may lock it to root
// meanwhile, and the refusal of a directory of root's would advise to give it
// to the game server user while the installation goes on. Every refusal holds
// the words the panel tells it by. Once the directory is released, the same
// requests succeed. Whatever reads or changes another game server goes on
// meanwhile, and a request confined to another game server learns nothing of
// the held directory: one whose path leads there is refused as outside its
// root.
func TestGRPCHandlers_ReadNothingInAHeldServerDir(t *testing.T) {
	t.Parallel()

	for name := range heldReads(t, t.TempDir()) {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			workDir := tenantWorkDir(t)

			release, err := fsutil.HoldServerDir(context.Background(), workDir, "servers/a", nil)
			require.NoError(t, err)

			defer release()

			read := heldReads(t, workDir)[name]
			before := snapshotTree(t, workDir)

			outcome := read()

			assert.False(t, outcome.success)
			assert.Contains(t, outcome.err, heldRefusalOfA)
			assert.Contains(t, outcome.err, panelHeldPhrase)
			assert.NotContains(t, outcome.err, fsutil.ErrServerDirOwner.Error())
			assert.Equal(t, before, snapshotTree(t, workDir))

			release()

			outcome = read()

			assert.True(t, outcome.success, outcome.err)
		})
	}

	t.Run("another_server", func(t *testing.T) {
		t.Parallel()

		ctx := context.Background()
		workDir := tenantWorkDir(t)

		release, err := fsutil.HoldServerDir(ctx, workDir, "servers/a", nil)
		require.NoError(t, err)

		defer release()

		files := NewGRPCFileHandler(workDir, fileManagerBoundaries()...)

		read, err := files.HandleFileRead(ctx, "r", &pb.FileReadRequest{Path: "servers/b/victim.txt", Root: "servers/b"})
		require.NoError(t, err)
		assert.True(t, read.GetSuccess(), read.GetError())
		assert.Equal(t, "victim", string(read.GetContent()))

		list, err := files.HandleFileList(ctx, "l", &pb.FileListRequest{Path: "servers/b/cstrike", Root: "servers/b"})
		require.NoError(t, err)
		assert.True(t, list.GetSuccess(), list.GetError())

		write, err := files.HandleFileWrite(ctx, "w", &pb.FileWriteRequest{
			Path: "servers/b/new.txt", Content: []byte("new"), Root: "servers/b",
		})
		require.NoError(t, err)
		assert.True(t, write.GetSuccess(), write.GetError())

		content, err := os.ReadFile(filepath.Join(workDir, "servers", "b", "new.txt"))
		require.NoError(t, err)
		assert.Equal(t, "new", string(content))

		// A request made for server b is confined to its directory: one whose
		// path leads into the held directory is refused as outside that root,
		// as it is when nothing holds the directory, and learns nothing of it.
		for _, p := range []string{"servers/b/../a/own.txt", "servers/a/cstrike/server.cfg"} {
			outside, err := files.HandleFileRead(ctx, "r", &pb.FileReadRequest{Path: p, Root: "servers/b"})
			require.NoError(t, err)
			assert.False(t, outside.GetSuccess(), p)
			assert.Equal(t, fsutil.ErrPathOutsideConfinement.Error(), outside.GetError(), p)

			stat := opOutcome(fileOp(t, files, "servers/b", pb.FileOperationType_FILE_OPERATION_TYPE_STAT,
				func(r *pb.FileOperationRequest) {
					r.Parameters = &pb.FileOperationRequest_StatParams{StatParams: &pb.StatParams{Path: p}}
				},
			))
			assert.False(t, stat.success, p)
			assert.Equal(t, fsutil.ErrPathOutsideConfinement.Error(), stat.err, p)

			write, err := files.HandleFileWrite(ctx, "w", &pb.FileWriteRequest{Path: p, Content: []byte("x"), Root: "servers/b"})
			require.NoError(t, err)
			assert.False(t, write.GetSuccess(), p)
			assert.Equal(t, fsutil.ErrPathOutsideConfinement.Error(), write.GetError(), p)
		}
	})
}

// The file manager refuses what it is asked to do with the held directory by a
// path that leads into it, see TestGRPCHandlers_ReadNothingInAHeldServerDir.
// A request of the node named at a directory that holds it goes as the
// operation goes on below that directory. An archive packed from it enters
// every game server directory on its way, the held one among them, and is
// refused. A copy reads the tree it copies through the root it started with,
// by the rules of the node, the held directory included: it changes nothing
// there, and what it writes elsewhere is the daemon's, without the set-user-ID
// bits of what it copies.
func TestGRPCHandlers_ADirectoryThatHoldsAHeldServerDir(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	workDir := tenantWorkDir(t)

	tool := filepath.Join(workDir, "servers", "a", "bin", "tool")
	require.NoError(t, os.MkdirAll(filepath.Dir(tool), 0o755))
	require.NoError(t, os.WriteFile(tool, []byte("ELF"), 0o755))
	require.NoError(t, os.Chmod(tool, 0o755|os.ModeSetuid))

	release, err := fsutil.HoldServerDir(ctx, workDir, "servers/a", nil)
	require.NoError(t, err)

	defer release()

	opts := fileManagerBoundaries()

	sender := &fakeSender{}
	req := &pb.ArchiveRequest{
		RequestId: "n",
		Operation: &pb.ArchiveRequest_Create{
			Create: &pb.CreateArchiveParams{
				ArchivePath: "node.zip",
				Format:      pb.ArchiveFormat_ARCHIVE_FORMAT_ZIP,
				Sources:     []string{"servers"},
			},
		},
	}

	NewGRPCArchiveHandler(workDir, sender, 1, opts...).HandleArchiveRequest(ctx, req)

	packed := sender.waitFinalResponse(t, req.GetRequestId())
	assert.False(t, packed.GetSuccess())
	assert.Contains(t, packed.GetError(), `failed to enter game server directory "servers/a": `+heldRefusalOfA)
	assert.NoFileExists(t, filepath.Join(workDir, "node.zip"))

	before := snapshotTree(t, filepath.Join(workDir, "servers", "a"))

	copied := opOutcome(fileOp(t, NewGRPCFileHandler(workDir, opts...), "", pb.FileOperationType_FILE_OPERATION_TYPE_COPY,
		func(r *pb.FileOperationRequest) {
			r.Parameters = &pb.FileOperationRequest_CopyParams{
				CopyParams: &pb.CopyParams{Source: "servers", Destination: "servers-copy", Recursive: true},
			}
		},
	))
	require.True(t, copied.success, copied.err)
	assert.Equal(t, before, snapshotTree(t, filepath.Join(workDir, "servers", "a")))

	content, err := os.ReadFile(filepath.Join(workDir, "servers-copy", "a", "own.txt"))
	require.NoError(t, err)
	assert.Equal(t, "own", string(content))

	info, err := os.Lstat(filepath.Join(workDir, "servers-copy", "a", "bin", "tool"))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o755), info.Mode(), "a copy carries no set-user-ID bit")
}
