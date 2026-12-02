//go:build linux || darwin

package grpc

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	pb "github.com/gameap/gameap/pkg/proto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

// A tenant makes a FIFO with mkfifo, no privilege needed. Opening one waits
// for somebody to open its other end, which the tenant decides.

func givenFIFO(t *testing.T, name string) {
	t.Helper()

	require.NoError(t, os.MkdirAll(filepath.Dir(name), 0o755))
	require.NoError(t, syscall.Mkfifo(name, 0o666))
}

// releaseFIFO opens both ends of the FIFO name, which lets an open waiting on
// either of them go on.
func releaseFIFO(name string) {
	if reader, err := os.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0); err == nil {
		go func() {
			_, _ = io.Copy(io.Discard, reader)
			_ = reader.Close()
		}()
	}

	if writer, err := os.OpenFile(name, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
		_ = writer.Close()
	}
}

// promptly runs op and fails the test when it waits on the FIFO fifo.
func promptly(t *testing.T, fifo string, op func()) {
	t.Helper()

	done := make(chan struct{})

	go func() {
		defer close(done)

		op()
	}()

	select {
	case <-done:
		return
	case <-time.After(5 * time.Second):
	}

	for range 50 {
		releaseFIFO(fifo)

		select {
		case <-done:
			t.Fatal("the operation waited on the FIFO until somebody opened its other end")
		case <-time.After(100 * time.Millisecond):
		}
	}

	t.Fatal("the operation waits on the FIFO")
}

func fifoWorkDir(t *testing.T) (workDir, fifo string) {
	t.Helper()

	workDir = t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(workDir, "servers", "a"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(workDir, "servers", "a", "other.cfg"), []byte("other"), 0o644))

	fifo = filepath.Join(workDir, "servers", "a", "console.log")
	givenFIFO(t, fifo)

	return workDir, fifo
}

type gatewayStream struct {
	grpc.ClientStream

	in chan *pb.GatewayMessage
}

func (s *gatewayStream) Recv() (*pb.GatewayMessage, error) {
	msg, ok := <-s.in
	if !ok {
		return nil, io.EOF
	}

	return msg, nil
}

func (s *gatewayStream) Send(*pb.DaemonMessage) error { return nil }

func (s *gatewayStream) CloseSend() error { return nil }

// A read is answered on the receive loop of the gateway stream itself. One
// that waited on a FIFO would hold up every request of the node.
func TestGatewayClient_FileReadOfAFIFOHoldsNothingUp(t *testing.T) {
	t.Parallel()

	workDir, fifo := fifoWorkDir(t)

	stream := &gatewayStream{in: make(chan *pb.GatewayMessage, 2)}
	c := &GatewayClient{
		fileHandler: NewGRPCFileHandler(workDir),
		outbound:    make(chan *pb.DaemonMessage, 16),
		shutdown:    make(chan struct{}),
		stream:      stream,
	}

	stream.in <- &pb.GatewayMessage{RequestId: "fifo", Payload: &pb.GatewayMessage_FileRead{
		FileRead: &pb.FileReadRequest{Root: "servers/a", Path: "servers/a/console.log"},
	}}
	stream.in <- &pb.GatewayMessage{RequestId: "other", Payload: &pb.GatewayMessage_FileRead{
		FileRead: &pb.FileReadRequest{Root: "servers/a", Path: "servers/a/other.cfg"},
	}}

	c.wg.Add(1)

	go c.receiveLoop(context.Background())

	answers := map[string]*pb.FileReadResponse{}

	for range 2 {
		select {
		case msg := <-c.outbound:
			resp := msg.GetFileReadResponse()
			answers[resp.GetRequestId()] = resp
		case <-time.After(5 * time.Second):
			releaseFIFO(fifo)
			close(stream.in)
			c.wg.Wait()
			t.Fatal("the receive loop waits on the FIFO, nothing else is answered")
		}
	}

	close(stream.in)
	c.wg.Wait()

	require.Contains(t, answers, "fifo")
	assert.False(t, answers["fifo"].GetSuccess())
	assert.Contains(t, answers["fifo"].GetError(), "not a regular file")

	require.Contains(t, answers, "other")
	require.True(t, answers["other"].GetSuccess(), answers["other"].GetError())
	assert.Equal(t, "other", string(answers["other"].GetContent()))
}

func TestGRPCFileHandler_FIFOIsRefusedAtOnce(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	tests := map[string]func(t *testing.T, h *GRPCFileHandler) (success bool, errMsg string){
		"read_range": func(t *testing.T, h *GRPCFileHandler) (bool, string) {
			t.Helper()

			resp, err := h.HandleFileRead(ctx, "r", &pb.FileReadRequest{
				Root: "servers/a", Path: "servers/a/console.log", Length: 8,
			})
			require.NoError(t, err)

			return resp.GetSuccess(), resp.GetError()
		},
		"write": func(t *testing.T, h *GRPCFileHandler) (bool, string) {
			t.Helper()

			resp, err := h.HandleFileWrite(ctx, "w", &pb.FileWriteRequest{
				Root: "servers/a", Path: "servers/a/console.log", Content: []byte("say hello"),
			})
			require.NoError(t, err)

			return resp.GetSuccess(), resp.GetError()
		},
		"chmod": func(t *testing.T, h *GRPCFileHandler) (bool, string) {
			t.Helper()

			resp := fileOp(t, h, "servers/a", pb.FileOperationType_FILE_OPERATION_TYPE_CHMOD,
				func(r *pb.FileOperationRequest) {
					r.Parameters = &pb.FileOperationRequest_ChmodParams{ChmodParams: &pb.ChmodParams{
						Path: "servers/a/console.log", Mode: 0o600,
					}}
				})

			return resp.GetSuccess(), resp.GetError()
		},
		"chown": func(t *testing.T, h *GRPCFileHandler) (bool, string) {
			t.Helper()

			resp := fileOp(t, h, "servers/a", pb.FileOperationType_FILE_OPERATION_TYPE_CHOWN,
				func(r *pb.FileOperationRequest) {
					r.Parameters = &pb.FileOperationRequest_ChownParams{ChownParams: &pb.ChownParams{
						Path: "servers/a/console.log", Uid: int32(os.Getuid()), Gid: int32(os.Getgid()),
					}}
				})

			return resp.GetSuccess(), resp.GetError()
		},
		"touch": func(t *testing.T, h *GRPCFileHandler) (bool, string) {
			t.Helper()

			resp := fileOp(t, h, "servers/a", pb.FileOperationType_FILE_OPERATION_TYPE_TOUCH,
				func(r *pb.FileOperationRequest) {
					r.Parameters = &pb.FileOperationRequest_TouchParams{TouchParams: &pb.TouchParams{
						Path: "servers/a/console.log",
					}}
				})

			return resp.GetSuccess(), resp.GetError()
		},
		"hash": func(t *testing.T, h *GRPCFileHandler) (bool, string) {
			t.Helper()

			resp := fileOp(t, h, "servers/a", pb.FileOperationType_FILE_OPERATION_TYPE_HASH,
				func(r *pb.FileOperationRequest) {
					r.Parameters = &pb.FileOperationRequest_HashParams{HashParams: &pb.HashParams{
						Paths: []string{"servers/a/console.log"}, Algorithm: pb.HashAlgorithm_HASH_ALGORITHM_SHA256,
					}}
				})
			require.True(t, resp.GetSuccess(), resp.GetError())

			return false, resp.GetHashResult().GetHashes()[0].GetError()
		},
	}

	for name, run := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			workDir, fifo := fifoWorkDir(t)
			before, err := os.Lstat(fifo)
			require.NoError(t, err)

			var (
				success bool
				errMsg  string
			)

			promptly(t, fifo, func() {
				success, errMsg = run(t, NewGRPCFileHandler(workDir))
			})

			assert.False(t, success)
			assert.Contains(t, errMsg, "not a regular file")

			after, err := os.Lstat(fifo)
			require.NoError(t, err)
			assert.Equal(t, before.Mode(), after.Mode(), "the FIFO is left as it is")
			assert.Equal(t, before.ModTime(), after.ModTime(), "the FIFO is left as it is")
		})
	}
}

// A transfer that waited on a FIFO would hold a slot of the transfers of the
// whole node: the next one, here the only other one, gets none.
func TestGRPCTransferHandler_FIFOHoldsNoTransferUp(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	tests := map[string]struct {
		fifo     string
		transfer func(h *GRPCTransferHandler)
		// wantSuccess is the outcome of the transfer meeting the FIFO.
		wantSuccess bool
		wantError   string
	}{
		"download": {
			fifo: "servers/a/console.log",
			transfer: func(h *GRPCTransferHandler) {
				h.HandleFileDownloadTask(ctx, "fifo", &pb.FileDownloadTask{
					TransferId: "fifo", Root: "servers/a", Path: "servers/a/console.log",
				})
			},
			wantError: "not a regular file",
		},
		"download_with_a_checksum": {
			fifo: "servers/a/console.log",
			transfer: func(h *GRPCTransferHandler) {
				h.HandleFileDownloadTask(ctx, "fifo", &pb.FileDownloadTask{
					TransferId: "fifo", Root: "servers/a", Path: "servers/a/console.log",
					ChecksumSha256: sha256Hex(nil),
				})
			},
			wantError: "not a regular file",
		},
		"upload_onto_it_with_a_checksum": {
			fifo: "servers/a/console.log",
			transfer: func(h *GRPCTransferHandler) {
				h.HandleFileUploadTask(ctx, "fifo", &pb.FileUploadTask{
					TransferId: "fifo", Root: "servers/a", Path: "servers/a/console.log",
					ChecksumSha256: sha256Hex([]byte("payload")),
				})
			},
			wantSuccess: true,
		},
		"upload_under_its_temp_name": {
			fifo: "servers/a/map.bsp.tmp_fifo",
			transfer: func(h *GRPCTransferHandler) {
				h.HandleFileUploadTask(ctx, "fifo", &pb.FileUploadTask{
					TransferId: "fifo", Root: "servers/a", Path: "servers/a/map.bsp",
				})
			},
			wantSuccess: true,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			workDir := t.TempDir()
			fifo := filepath.Join(workDir, filepath.FromSlash(tt.fifo))
			givenFIFO(t, fifo)

			sender := &fakeSender{}
			service := &fakeTransferService{payload: []byte("payload")}
			h := NewGRPCTransferHandler(workDir, &FileTransferClient{client: service}, sender, 1)

			promptly(t, fifo, func() { tt.transfer(h) })

			resp := transferResponse(t, sender)
			assert.Equal(t, tt.wantSuccess, resp.GetSuccess(), resp.GetError())
			assert.Contains(t, resp.GetError(), tt.wantError)

			next, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()

			h.HandleFileUploadTask(next, "next", &pb.FileUploadTask{
				TransferId: "next", Root: "servers/a", Path: "servers/a/next.bin",
			})

			sender.mu.Lock()
			defer sender.mu.Unlock()

			require.Len(t, sender.msgs, 2)
			nextResp := sender.msgs[1].GetFileWriteResponse()
			assert.True(t, nextResp.GetSuccess(), "the next transfer gets the slot: %s", nextResp.GetError())
		})
	}
}

// A listing is answered on the receive loop of the gateway stream as well. A
// FIFO in place of the directory listed, or of the root of the request, is
// refused at once; the one among the entries of a directory is listed, never
// opened.
func TestGRPCFileHandler_FileListOfAFIFO(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		req       *pb.FileListRequest
		fifo      string
		wantError string
		wantFiles []string
	}{
		"flat": {
			req:       &pb.FileListRequest{Root: "servers/a", Path: "servers/a/console.log"},
			fifo:      "servers/a/console.log",
			wantError: "not a directory",
		},
		"recursive": {
			req:       &pb.FileListRequest{Root: "servers/a", Path: "servers/a/console.log", Recursive: true},
			fifo:      "servers/a/console.log",
			wantError: `path "servers/a/console.log" is not a directory`,
		},
		"the_root_of_the_request": {
			req:       &pb.FileListRequest{Root: "servers/fifo", Path: "servers/fifo"},
			fifo:      "servers/fifo",
			wantError: `failed to open confinement directory "servers/fifo"`,
		},
		"the_root_of_the_request_recursive": {
			req:       &pb.FileListRequest{Root: "servers/fifo", Path: "servers/fifo", Recursive: true},
			fifo:      "servers/fifo",
			wantError: `failed to open confinement directory "servers/fifo"`,
		},
		"a_directory_holding_it": {
			req:       &pb.FileListRequest{Root: "servers/a", Path: "servers/a"},
			fifo:      "servers/a/console.log",
			wantFiles: []string{"servers/a/console.log", "servers/a/other.cfg"},
		},
		"a_directory_holding_it_recursive": {
			req:       &pb.FileListRequest{Root: "servers/a", Path: "servers/a", Recursive: true},
			fifo:      "servers/a/console.log",
			wantFiles: []string{"servers/a/console.log", "servers/a/other.cfg"},
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			workDir, _ := fifoWorkDir(t)
			givenFIFO(t, filepath.Join(workDir, "servers", "fifo"))

			var (
				resp *pb.FileListResponse
				err  error
			)

			promptly(t, filepath.Join(workDir, filepath.FromSlash(tt.fifo)), func() {
				resp, err = NewGRPCFileHandler(workDir).HandleFileList(context.Background(), "l", tt.req)
			})
			require.NoError(t, err)

			if tt.wantError != "" {
				assert.False(t, resp.GetSuccess())
				assert.Contains(t, resp.GetError(), tt.wantError)

				return
			}

			require.True(t, resp.GetSuccess(), resp.GetError())

			files := make([]string, 0, len(resp.GetFiles()))
			for _, file := range resp.GetFiles() {
				files = append(files, file.GetPath())
			}

			assert.ElementsMatch(t, tt.wantFiles, files)
		})
	}
}

// listRecursive found a directory under the name, and a FIFO stands there when
// the walk reads it.
func TestListTree_ReadsTheDirectoryItFound(t *testing.T) {
	t.Parallel()

	workDir, fifo := fifoWorkDir(t)

	root, err := os.OpenRoot(filepath.Join(workDir, "servers", "a"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = root.Close() })

	dir, err := root.Stat(".")
	require.NoError(t, err)

	var (
		files   []*pb.FileStat
		listErr error
	)

	promptly(t, fifo, func() {
		files, listErr = listTree(root, "console.log", dir, "servers/a/console.log", "")
	})

	require.ErrorIs(t, listErr, syscall.ENOTDIR)
	assert.Empty(t, files)

	files, err = listTree(root, ".", dir, "servers/a", "")
	require.NoError(t, err)
	assert.Len(t, files, 2)
}

// A listing is answered on the receive loop of the gateway stream itself. One
// that waited on a FIFO would hold up every request of the node.
func TestGatewayClient_FileListOfAFIFOHoldsNothingUp(t *testing.T) {
	t.Parallel()

	workDir, fifo := fifoWorkDir(t)
	rootFIFO := filepath.Join(workDir, "servers", "fifo")
	givenFIFO(t, rootFIFO)

	requests := []*pb.GatewayMessage{
		{RequestId: "fifo", Payload: &pb.GatewayMessage_FileList{
			FileList: &pb.FileListRequest{Root: "servers/a", Path: "servers/a/console.log"},
		}},
		{RequestId: "root", Payload: &pb.GatewayMessage_FileList{
			FileList: &pb.FileListRequest{Root: "servers/fifo", Path: "servers/fifo", Recursive: true},
		}},
		{RequestId: "list", Payload: &pb.GatewayMessage_FileList{
			FileList: &pb.FileListRequest{Root: "servers/a", Path: "servers/a", Recursive: true},
		}},
		{RequestId: "read", Payload: &pb.GatewayMessage_FileRead{
			FileRead: &pb.FileReadRequest{Root: "servers/a", Path: "servers/a/other.cfg"},
		}},
	}

	stream := &gatewayStream{in: make(chan *pb.GatewayMessage, len(requests))}
	c := &GatewayClient{
		fileHandler: NewGRPCFileHandler(workDir),
		outbound:    make(chan *pb.DaemonMessage, 16),
		shutdown:    make(chan struct{}),
		stream:      stream,
	}

	for _, req := range requests {
		stream.in <- req
	}

	c.wg.Add(1)

	go c.receiveLoop(context.Background())

	lists := map[string]*pb.FileListResponse{}
	reads := map[string]*pb.FileReadResponse{}

	for range requests {
		select {
		case msg := <-c.outbound:
			if resp := msg.GetFileListResponse(); resp != nil {
				lists[resp.GetRequestId()] = resp
			}

			if resp := msg.GetFileReadResponse(); resp != nil {
				reads[resp.GetRequestId()] = resp
			}
		case <-time.After(5 * time.Second):
			releaseFIFO(fifo)
			releaseFIFO(rootFIFO)
			close(stream.in)
			c.wg.Wait()
			t.Fatal("the receive loop waits on the FIFO, nothing else is answered")
		}
	}

	close(stream.in)
	c.wg.Wait()

	require.Contains(t, lists, "fifo")
	assert.False(t, lists["fifo"].GetSuccess())
	assert.Contains(t, lists["fifo"].GetError(), "not a directory")

	require.Contains(t, lists, "root")
	assert.False(t, lists["root"].GetSuccess())
	assert.Contains(t, lists["root"].GetError(), "not a directory")

	require.Contains(t, lists, "list")
	require.True(t, lists["list"].GetSuccess(), lists["list"].GetError())
	assert.Len(t, lists["list"].GetFiles(), 2)

	require.Contains(t, reads, "read")
	require.True(t, reads["read"].GetSuccess(), reads["read"].GetError())
	assert.Equal(t, "other", string(reads["read"].GetContent()))
}
