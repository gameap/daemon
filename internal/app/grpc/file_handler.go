package grpc

import (
	"context"
	"encoding/hex"
	"io"
	"io/fs"
	"os"
	"path"
	"slices"
	"strings"

	"github.com/gameap/daemon/internal/app/fsutil"
	"github.com/gameap/daemon/internal/app/osowner"
	pb "github.com/gameap/gameap/pkg/proto"
	"github.com/pkg/errors"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	defaultFileChunkSize = 64 * 1024
	maxFileSize          = 100 * 1024 * 1024

	// maxHashPaths caps one hash request. Each path costs a full file read, and
	// every result is carried in a single response message, so an unbounded
	// list is both a work amplifier and a way to outgrow the gRPC frame limit.
	maxHashPaths = 1000
)

type GRPCFileHandler struct {
	workDir     string
	confineOpts []fsutil.ConfineOption
}

func NewGRPCFileHandler(workDir string, confineOpts ...fsutil.ConfineOption) *GRPCFileHandler {
	return &GRPCFileHandler{
		workDir:     workDir,
		confineOpts: confineOpts,
	}
}

// confiner returns the path resolver of one request. Every path supplied by
// the caller goes through it: it is placed inside the game server directory it
// belongs to and accessed through an os.Root opened there, which refuses
// symlink and ".." escapes per path component without TOCTOU races. Roots are
// opened per request because workDir is provisioned from the API after
// construction and may not exist yet at startup.
func (h *GRPCFileHandler) confiner(root string) *fsutil.Confiner {
	return requestConfiner(h.workDir, h.confineOpts, root)
}

// requestConfiner completes the confinement a handler was built with by the
// root one request names.
func requestConfiner(workDir string, opts []fsutil.ConfineOption, root string) *fsutil.Confiner {
	return fsutil.NewConfiner(workDir, append(slices.Clip(opts), fsutil.WithRoot(root))...)
}

func (h *GRPCFileHandler) HandleFileRead(
	_ context.Context, requestID string, req *pb.FileReadRequest,
) (*pb.FileReadResponse, error) {
	target, err := h.confiner(req.GetRoot()).Resolve(req.Path, fsutil.TargetEntry)
	if err != nil {
		return &pb.FileReadResponse{RequestId: requestID, Success: false, Error: err.Error()}, nil
	}
	defer target.Close()

	root, rel := target.Root, target.Rel

	info, err := root.Stat(rel)
	if err != nil {
		return &pb.FileReadResponse{RequestId: requestID, Success: false, Error: err.Error()}, nil
	}

	if info.IsDir() {
		return &pb.FileReadResponse{
			RequestId: requestID,
			Success:   false,
			Error:     "path is a directory",
		}, nil
	}

	// This runs on the receive loop of the gateway stream: a FIFO waited on
	// here would hold up every request of the node.
	file, info, err := fsutil.OpenOwnFile(root, target.Tenant, rel)
	if err != nil {
		return &pb.FileReadResponse{RequestId: requestID, Success: false, Error: err.Error()}, nil
	}
	defer file.Close()

	offset := req.GetOffset()
	length := req.GetLength()

	if offset > 0 || length > 0 {
		if offset > 0 {
			if _, seekErr := file.Seek(offset, io.SeekStart); seekErr != nil {
				return &pb.FileReadResponse{RequestId: requestID, Success: false, Error: seekErr.Error()}, nil
			}
		}

		var reader io.Reader
		if length > 0 {
			reader = io.LimitReader(file, length)
		} else {
			reader = io.LimitReader(file, maxFileSize)
		}

		data, readErr := io.ReadAll(reader)
		if readErr != nil {
			return &pb.FileReadResponse{RequestId: requestID, Success: false, Error: readErr.Error()}, nil
		}

		return &pb.FileReadResponse{RequestId: requestID, Success: true, Content: data}, nil
	}

	if info.Size() > maxFileSize {
		return &pb.FileReadResponse{
			RequestId: requestID,
			Success:   false,
			Error:     "file too large",
		}, nil
	}

	data, err := io.ReadAll(file)
	if err != nil {
		return &pb.FileReadResponse{RequestId: requestID, Success: false, Error: err.Error()}, nil
	}

	return &pb.FileReadResponse{RequestId: requestID, Success: true, Content: data}, nil
}

func (h *GRPCFileHandler) HandleFileWrite(
	_ context.Context, requestID string, req *pb.FileWriteRequest,
) (*pb.FileWriteResponse, error) {
	target, err := h.confiner(req.GetRoot()).ResolveChange(req.Path, fsutil.TargetEntry)
	if err != nil {
		return &pb.FileWriteResponse{RequestId: requestID, Success: false, Error: err.Error()}, nil
	}
	defer target.Close()

	root, rel := target.Root, target.Rel

	owner := osowner.Options{
		User: req.OwnerUser,
		UID:  req.OwnerUid,
		GID:  req.OwnerGid,
	}

	if req.CreateDirs {
		dir := path.Dir(rel)
		newDirs, segErr := osowner.MissingSegmentsInRoot(root, dir)
		if segErr != nil {
			return &pb.FileWriteResponse{
				RequestId: requestID,
				Success:   false,
				Error:     errors.Wrap(segErr, "failed to inspect target directory").Error(),
			}, nil
		}
		if err = root.MkdirAll(dir, 0755); err != nil {
			return &pb.FileWriteResponse{
				RequestId: requestID,
				Success:   false,
				Error:     errors.Wrap(err, "failed to create directory").Error(),
			}, nil
		}
		for _, segment := range newDirs {
			if chErr := osowner.ApplyToPathInRoot(root, segment, owner); chErr != nil {
				return &pb.FileWriteResponse{
					RequestId: requestID,
					Success:   false,
					Error:     errors.Wrap(chErr, "failed to chown new parent directory").Error(),
				}, nil
			}
		}
	}

	mode := permMode(req.Mode)
	if mode == 0 {
		mode = 0644
	}

	if err := writeFile(root, target.Tenant, rel, req.Content, mode, owner); err != nil {
		return &pb.FileWriteResponse{RequestId: requestID, Success: false, Error: err.Error()}, nil
	}

	return &pb.FileWriteResponse{RequestId: requestID, Success: true}, nil
}

// fileWritePrefix starts the name of a file HandleFileWrite writes until it is
// complete, see fsutil.PutFile.
const fileWritePrefix = ".gameap-write-"

// writeFile writes content to the file rel of root for tenant. Symlinks to it are
// followed the way root follows them, a game server may keep its configuration
// behind one. What is not a regular file is refused.
//
// A file of the tenant's with no other name is written in place, see
// fsutil.OpenToRewrite: the game server goes on writing into a log it holds
// open, and a daemon that is not root need not add a name to the directory.
// Any other file is put a new file in place of with fsutil.PutFile: the tenant
// may have a hard link to a file of the node standing there, which writing
// into would overwrite.
//
// A file written over keeps its permission bits, never the setuid and setgid
// ones, and, without owner, its owner, as writing into it did, see
// fsutil.KeepOwner. A new file is created with mode, subject to the umask.
func writeFile(
	root *os.Root, tenant fsutil.Tenant, rel string, content []byte, mode os.FileMode, owner osowner.Options,
) error {
	name, err := fsutil.ResolveInRoot(root, rel)
	if err != nil {
		return err
	}

	replaced, err := root.Lstat(name)

	switch {
	case errors.Is(err, os.ErrNotExist):
		replaced = nil
	case err != nil:
		return err
	case !replaced.Mode().IsRegular():
		return fsutil.NotRegular(rel, replaced.Mode())
	default:
		mode = replaced.Mode().Perm()

		file, err := fsutil.OpenToRewrite(root, tenant, name, replaced)
		if err != nil {
			return err
		}

		if file != nil {
			return rewriteFile(file, content, owner)
		}
	}

	return fsutil.PutFile(root, name, fileWritePrefix, mode, func(file *os.File) error {
		if _, err := file.Write(content); err != nil {
			return errors.Wrap(err, "failed to write the file")
		}

		if replaced != nil {
			if err := file.Chmod(mode); err != nil {
				return errors.Wrap(err, "failed to set the file mode")
			}
		}

		if owner.IsZero() {
			if replaced != nil {
				fsutil.KeepOwner(root, tenant, file, replaced)
			}

			return nil
		}

		return errors.WithMessage(osowner.ApplyToFile(file, owner), "failed to chown written file")
	})
}

// rewriteFile writes content to file, opened by fsutil.OpenToRewrite, in place
// of what it holds, gives it to owner, and closes it.
func rewriteFile(file *os.File, content []byte, owner osowner.Options) (err error) {
	defer func() {
		if closeErr := file.Close(); err == nil && closeErr != nil {
			err = errors.Wrap(closeErr, "failed to close the file")
		}
	}()

	if err := file.Truncate(0); err != nil {
		return errors.Wrap(err, "failed to truncate the file")
	}

	if _, err := file.Write(content); err != nil {
		return errors.Wrap(err, "failed to write the file")
	}

	return errors.WithMessage(osowner.ApplyToFile(file, owner), "failed to chown written file")
}

func (h *GRPCFileHandler) HandleFileList(
	_ context.Context, requestID string, req *pb.FileListRequest,
) (*pb.FileListResponse, error) {
	target, err := h.confiner(req.GetRoot()).Resolve(req.Path, fsutil.TargetTree)
	if err != nil {
		return &pb.FileListResponse{RequestId: requestID, Success: false, Error: err.Error()}, nil
	}
	defer target.Close()

	root, rel := target.Root, target.Rel

	var files []*pb.FileStat

	if req.Recursive {
		files, err = listRecursive(root, rel, req.Path, req.Pattern)
	} else {
		files, err = listFlat(root, rel, req.Path, req.Pattern)
	}

	if err != nil {
		return &pb.FileListResponse{RequestId: requestID, Success: false, Error: err.Error()}, nil
	}

	return &pb.FileListResponse{RequestId: requestID, Success: true, Files: files}, nil
}

// maxListedPathBytes is how long the paths and names of what a listing answers
// with may be in all, see listing.
const maxListedPathBytes = 64 << 20

// listing is what a listing answers with: no more than
// fsutil.MaxListedEntries entries, whose paths and names are no longer than
// maxListedPathBytes in all. The tenant names the entries, makes them as many
// as its disk holds, and nests them as deep as the walk goes: a listing of
// 409200 entries, 1023 directories one in the other with 400 names in each,
// took 1 GiB. A listing that would answer with more fails, at the entry that
// would take it past either bound.
type listing struct {
	files     []*pb.FileStat
	pathBytes int
}

func (l *listing) add(name string, info os.FileInfo) error {
	if len(l.files) >= fsutil.MaxListedEntries {
		return errors.Errorf(
			"the listing has more than %d entries, at %q", fsutil.MaxListedEntries, fsutil.ShortPath(name),
		)
	}

	l.pathBytes += len(name) + len(info.Name())
	if l.pathBytes > maxListedPathBytes {
		return errors.Errorf(
			"the paths of the listing are longer than %d MiB in all, at %q",
			maxListedPathBytes>>20, fsutil.ShortPath(name),
		)
	}

	l.files = append(l.files, fileInfoToStat(name, info))

	return nil
}

// listFlat lists the directory rel of root. It runs on the receive loop of the
// gateway stream: the directory is opened as one, see fsutil.ReadDir, since a
// FIFO the tenant put under the name would hold up every request of the node.
// A directory of more than fsutil.MaxListedEntries entries is not read to its
// end, and what the listing answers with is bounded, see listing.
func listFlat(root *os.Root, rel, requestPath, pattern string) ([]*pb.FileStat, error) {
	entries, err := fsutil.ReadDir(root, rel, nil)
	if err != nil {
		return nil, err
	}

	listed := listing{files: make([]*pb.FileStat, 0, len(entries))}

	for _, entry := range entries {
		if pattern != "" {
			if matched, _ := path.Match(pattern, entry.Name()); !matched {
				continue
			}
		}

		info, err := entry.Info()
		if err != nil {
			continue
		}

		if err := listed.add(path.Join(requestPath, entry.Name()), info); err != nil {
			return nil, err
		}
	}

	return listed.files, nil
}

func listRecursive(root *os.Root, rel, requestPath, pattern string) ([]*pb.FileStat, error) {
	// The walk reports a missing start directory through the callback, which
	// swallows it below along with unreadable entries, so a non-existent path
	// would answer with an empty success. Stat first to fail explicitly.
	rootInfo, err := fs.Stat(root.FS(), rel)
	if err != nil {
		return nil, err
	}
	if !rootInfo.IsDir() {
		// A file start path walks a single entry that relUnder drops, which would
		// also answer with an empty success. The flat listing fails here, so match it.
		return nil, errors.Errorf("path %q is not a directory", requestPath)
	}

	return listTree(root, rel, rootInfo, requestPath, pattern)
}

// listTree lists the tree of the directory rel of root, found to be start. The
// tenant can put a FIFO or another directory in place of every directory of
// it, also once the walk has looked at it: each is read as the one the walk
// found, see fsutil.WalkDir, and what is not is left out. A directory
// fsutil.MaxTreeDepth levels below rel fails the listing, and so does one the
// walk does not read for its entries, see fsutil.Listings, and a tree of more
// entries than a listing answers with, see listing.
func listTree(root *os.Root, rel string, start os.FileInfo, requestPath, pattern string) ([]*pb.FileStat, error) {
	var listed listing

	err := fsutil.WalkDir(root, rel, start, func(name string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			// A tree nested too deep or too wide is not listed in part as if
			// the rest of it were not there.
			if name == rel || errors.Is(walkErr, fsutil.ErrTooDeep) || errors.Is(walkErr, fsutil.ErrTooWide) {
				return walkErr
			}

			return nil //nolint:nilerr // skip unreadable entries
		}

		sub, ok := relUnder(rel, name)
		if !ok {
			return nil
		}

		if pattern != "" {
			if matched, _ := path.Match(pattern, d.Name()); !matched {
				if !d.IsDir() {
					return nil
				}
			}
		}

		info, infoErr := d.Info()
		if infoErr != nil {
			return nil
		}

		return listed.add(path.Join(requestPath, sub), info)
	})

	return listed.files, err
}

// relUnder returns name expressed relative to base, or ok=false when name is
// base itself (the walk start, which is not a listed entry). os.Root and the
// walk through it are inherently confined, so no extra containment check is
// needed.
func relUnder(base, name string) (string, bool) {
	if name == base {
		return "", false
	}
	if base == "." {
		return name, true
	}

	prefix := base + "/"
	if !strings.HasPrefix(name, prefix) {
		return "", false
	}

	return name[len(prefix):], true
}

// permMode keeps only the permission bits of a caller-supplied mode. Go maps
// os.ModeSetuid/Setgid/Sticky onto the real S_ISUID/S_ISGID/S_ISVTX bits, and
// umask does not strip them, so an unmasked mode would let an API caller ask a
// root daemon to create a setuid file inside a game-server directory.
func permMode(mode int32) os.FileMode {
	return os.FileMode(mode).Perm() //nolint:gosec // masked to 0777 by Perm
}

func fileOpErrResp(requestID string, err error) (*pb.FileOperationResponse, error) {
	return &pb.FileOperationResponse{
		RequestId: requestID,
		Success:   false,
		Error:     err.Error(),
	}, nil
}

func fileOpOkResp(requestID string) (*pb.FileOperationResponse, error) {
	return &pb.FileOperationResponse{
		RequestId: requestID,
		Success:   true,
	}, nil
}

func (h *GRPCFileHandler) HandleFileOperation(
	ctx context.Context, req *pb.FileOperationRequest,
) (*pb.FileOperationResponse, error) {
	rid := req.GetRequestId()
	confiner := h.confiner(req.GetRoot())

	switch req.GetOperation() {
	case pb.FileOperationType_FILE_OPERATION_TYPE_STAT:
		return h.handleStatOp(confiner, rid, req.GetStatParams())

	case pb.FileOperationType_FILE_OPERATION_TYPE_EXISTS:
		return h.handleExistsOp(confiner, rid, req.GetExistsParams())

	case pb.FileOperationType_FILE_OPERATION_TYPE_DELETE:
		return h.handleDeleteOp(ctx, confiner, rid, req.GetDeleteParams())

	case pb.FileOperationType_FILE_OPERATION_TYPE_MOVE:
		return h.handleMoveOp(confiner, rid, req.GetMoveParams())

	case pb.FileOperationType_FILE_OPERATION_TYPE_COPY:
		return h.handleCopyOp(confiner, rid, req.GetCopyParams())

	case pb.FileOperationType_FILE_OPERATION_TYPE_CHMOD:
		return h.handleChmodOp(confiner, rid, req.GetChmodParams())

	case pb.FileOperationType_FILE_OPERATION_TYPE_CHOWN:
		return h.handleChownOp(confiner, rid, req.GetChownParams())

	case pb.FileOperationType_FILE_OPERATION_TYPE_MKDIR:
		return h.handleMkdirOp(confiner, rid, req.GetMkdirParams())

	case pb.FileOperationType_FILE_OPERATION_TYPE_TOUCH:
		return h.handleTouchOp(confiner, rid, req.GetTouchParams())

	case pb.FileOperationType_FILE_OPERATION_TYPE_HASH:
		return h.handleHashOp(ctx, confiner, rid, req.GetHashParams())

	default:
		return fileOpErrResp(rid, errors.Errorf("unsupported file operation: %s", req.GetOperation()))
	}
}

func (h *GRPCFileHandler) handleStatOp(
	confiner *fsutil.Confiner, rid string, p *pb.StatParams,
) (*pb.FileOperationResponse, error) {
	if p == nil {
		return fileOpErrResp(rid, errors.New("stat_params required"))
	}
	target, err := confiner.Resolve(p.GetPath(), fsutil.TargetEntry)
	if err != nil {
		return fileOpErrResp(rid, err)
	}
	defer target.Close()

	info, err := target.Root.Lstat(target.Rel)
	if err != nil {
		return fileOpErrResp(rid, err)
	}

	stat := fileInfoToStat(p.GetPath(), info)
	// The directory a root is opened at has no name inside that root.
	if target.Rel == "." && target.Scope != "." {
		stat.Name = path.Base(target.Scope)
	}

	return &pb.FileOperationResponse{
		RequestId: rid,
		Success:   true,
		Result: &pb.FileOperationResponse_StatResult{
			StatResult: &pb.StatResult{
				Stat: stat,
			},
		},
	}, nil
}

func (h *GRPCFileHandler) handleExistsOp(
	confiner *fsutil.Confiner, rid string, p *pb.ExistsParams,
) (*pb.FileOperationResponse, error) {
	if p == nil {
		return fileOpErrResp(rid, errors.New("exists_params required"))
	}

	exists := false

	// A path below the directory of a game server that is not there is not
	// placed for its tenant, see fsutil.Confiner: nothing is there.
	target, err := confiner.Resolve(p.GetPath(), fsutil.TargetEntry)

	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return fileOpErrResp(rid, err)
	default:
		_, statErr := target.Root.Stat(target.Rel)
		_ = target.Close()

		exists = statErr == nil
	}

	return &pb.FileOperationResponse{
		RequestId: rid,
		Success:   true,
		Result: &pb.FileOperationResponse_ExistsResult{
			ExistsResult: &pb.ExistsResult{
				Exists: exists,
			},
		},
	}, nil
}

func (h *GRPCFileHandler) handleDeleteOp(
	ctx context.Context, confiner *fsutil.Confiner, rid string, p *pb.DeleteParams,
) (*pb.FileOperationResponse, error) {
	if p == nil {
		return fileOpErrResp(rid, errors.New("delete_params required"))
	}
	target, err := confiner.ResolveChange(p.GetPath(), fsutil.TargetEntry)
	if err != nil {
		return fileOpErrResp(rid, err)
	}
	defer target.Close()

	if p.GetRecursive() {
		err = fsutil.RemoveAll(ctx, target.Root, target.Rel)
	} else {
		err = target.Root.Remove(target.Rel)
	}
	if err != nil {
		return fileOpErrResp(rid, err)
	}
	return fileOpOkResp(rid)
}

func (h *GRPCFileHandler) handleMoveOp(
	confiner *fsutil.Confiner, rid string, p *pb.MoveParams,
) (*pb.FileOperationResponse, error) {
	if p == nil {
		return fileOpErrResp(rid, errors.New("move_params required"))
	}
	src, err := confiner.ResolveChange(p.GetSource(), fsutil.TargetEntry)
	if err != nil {
		return fileOpErrResp(rid, err)
	}
	defer src.Close()

	dst, err := confiner.ResolveChange(p.GetDestination(), fsutil.TargetEntry)
	if err != nil {
		return fileOpErrResp(rid, err)
	}
	defer dst.Close()

	if err := fsutil.Rename(src, dst); err != nil {
		return fileOpErrResp(rid, err)
	}
	return fileOpOkResp(rid)
}

func (h *GRPCFileHandler) handleCopyOp(
	confiner *fsutil.Confiner, rid string, p *pb.CopyParams,
) (*pb.FileOperationResponse, error) {
	if p == nil {
		return fileOpErrResp(rid, errors.New("copy_params required"))
	}
	// A copy reads the source tree and writes the destination tree, so a game
	// server directory on either side confines its half of the operation.
	src, err := confiner.Resolve(p.GetSource(), fsutil.TargetTree)
	if err != nil {
		return fileOpErrResp(rid, err)
	}
	defer src.Close()

	dst, err := confiner.ResolveChange(p.GetDestination(), fsutil.TargetTree)
	if err != nil {
		return fileOpErrResp(rid, err)
	}
	defer dst.Close()

	err = fsutil.CopyTree(src.Root, src.Rel, dst.Root, dst.Rel, fsutil.CopyOptions{
		OwnFilesOnly: true,
		SrcTenant:    src.Tenant,
		DstTenant:    dst.Tenant,
	})
	if err != nil {
		return fileOpErrResp(rid, err)
	}
	return fileOpOkResp(rid)
}

func (h *GRPCFileHandler) handleChmodOp(
	confiner *fsutil.Confiner, rid string, p *pb.ChmodParams,
) (*pb.FileOperationResponse, error) {
	if p == nil {
		return fileOpErrResp(rid, errors.New("chmod_params required"))
	}
	target, err := confiner.ResolveChange(p.GetPath(), fsutil.TargetEntry)
	if err != nil {
		return fileOpErrResp(rid, err)
	}
	defer target.Close()

	if err := fsutil.ChmodInRoot(target.Root, target.Tenant, target.Rel, permMode(p.GetMode())); err != nil {
		return fileOpErrResp(rid, err)
	}
	return fileOpOkResp(rid)
}

func (h *GRPCFileHandler) handleChownOp(
	confiner *fsutil.Confiner, rid string, p *pb.ChownParams,
) (*pb.FileOperationResponse, error) {
	if p == nil {
		return fileOpErrResp(rid, errors.New("chown_params required"))
	}
	target, err := confiner.ResolveChange(p.GetPath(), fsutil.TargetEntry)
	if err != nil {
		return fileOpErrResp(rid, err)
	}
	defer target.Close()

	if err := fsutil.ChownInRoot(target.Root, target.Tenant, target.Rel, int(p.GetUid()), int(p.GetGid())); err != nil {
		return fileOpErrResp(rid, err)
	}
	return fileOpOkResp(rid)
}

func (h *GRPCFileHandler) handleMkdirOp(
	confiner *fsutil.Confiner, rid string, p *pb.MkdirParams,
) (*pb.FileOperationResponse, error) {
	if p == nil {
		return fileOpErrResp(rid, errors.New("mkdir_params required"))
	}
	target, err := confiner.ResolveChange(p.GetPath(), fsutil.TargetEntry)
	if err != nil {
		return fileOpErrResp(rid, err)
	}
	defer target.Close()

	root, rel := target.Root, target.Rel

	owner := osowner.Options{
		User: p.GetOwnerUser(),
		UID:  p.GetOwnerUid(),
		GID:  p.GetOwnerGid(),
	}

	mode := permMode(p.GetMode())
	if mode == 0 {
		mode = 0755
	}

	var newDirs []string
	if p.GetRecursive() {
		newDirs, err = osowner.MissingSegmentsInRoot(root, rel)
		if err != nil {
			return fileOpErrResp(rid, errors.Wrap(err, "failed to inspect target directory"))
		}
		err = root.MkdirAll(rel, mode)
	} else {
		if _, statErr := root.Lstat(rel); statErr == nil {
			newDirs = nil
		} else if errors.Is(statErr, os.ErrNotExist) {
			newDirs = []string{rel}
		} else {
			return fileOpErrResp(rid, errors.Wrap(statErr, "failed to inspect target directory"))
		}
		err = root.Mkdir(rel, mode)
	}
	if err != nil {
		return fileOpErrResp(rid, err)
	}

	for _, segment := range newDirs {
		if chErr := osowner.ApplyToPathInRoot(root, segment, owner); chErr != nil {
			return fileOpErrResp(rid, errors.Wrap(chErr, "failed to chown new directory"))
		}
	}

	return fileOpOkResp(rid)
}

func (h *GRPCFileHandler) handleTouchOp(
	confiner *fsutil.Confiner, rid string, p *pb.TouchParams,
) (*pb.FileOperationResponse, error) {
	if p == nil {
		return fileOpErrResp(rid, errors.New("touch_params required"))
	}
	target, err := confiner.ResolveChange(p.GetPath(), fsutil.TargetEntry)
	if err != nil {
		return fileOpErrResp(rid, err)
	}
	defer target.Close()

	if err := fsutil.TouchInRoot(target.Root, target.Tenant, target.Rel); err != nil {
		return fileOpErrResp(rid, err)
	}
	return fileOpOkResp(rid)
}

func (h *GRPCFileHandler) handleHashOp(
	ctx context.Context, confiner *fsutil.Confiner, rid string, p *pb.HashParams,
) (*pb.FileOperationResponse, error) {
	if p == nil {
		return fileOpErrResp(rid, errors.New("hash_params required"))
	}
	if _, err := hasherForAlgorithm(p.GetAlgorithm()); err != nil {
		return fileOpErrResp(rid, err)
	}
	if len(p.GetPaths()) > maxHashPaths {
		return fileOpErrResp(rid, errors.Errorf(
			"too many paths to hash: %d, limit is %d", len(p.GetPaths()), maxHashPaths,
		))
	}

	hashes := make([]*pb.FileHash, 0, len(p.GetPaths()))
	for _, pth := range p.GetPaths() {
		if err := ctx.Err(); err != nil {
			return fileOpErrResp(rid, errors.Wrap(err, "hash operation canceled"))
		}

		hashes = append(hashes, hashConfinedFile(ctx, confiner, pth, p.GetAlgorithm()))
	}

	return &pb.FileOperationResponse{
		RequestId: rid,
		Success:   true,
		Result: &pb.FileOperationResponse_HashResult{
			HashResult: &pb.HashResult{
				Algorithm: p.GetAlgorithm(),
				Hashes:    hashes,
			},
		},
	}, nil
}

// hashConfinedFile hashes a single file. Every path is placed on its own: the
// paths of one request need not share a game server directory. Any failure is
// reported in the returned FileHash.Error; per-file failures must not fail the
// operation.
func hashConfinedFile(
	ctx context.Context, confiner *fsutil.Confiner, path string, algorithm pb.HashAlgorithm,
) *pb.FileHash {
	target, err := confiner.Resolve(path, fsutil.TargetEntry)
	if err != nil {
		return &pb.FileHash{Path: path, Error: err.Error()}
	}
	defer target.Close()

	return hashFileInRoot(ctx, target.Root, target.Tenant, target.Rel, path, algorithm)
}

// hashFileInRoot hashes the file rel of root for tenant and reports it under
// requestPath.
func hashFileInRoot(
	ctx context.Context, root *os.Root, tenant fsutil.Tenant, rel, requestPath string, algorithm pb.HashAlgorithm,
) *pb.FileHash {
	fh := &pb.FileHash{Path: requestPath}

	info, err := root.Lstat(rel)
	if err != nil {
		fh.Error = err.Error()
		return fh
	}

	if info.IsDir() {
		fh.Error = "is a directory"
		return fh
	}

	if !info.Mode().IsRegular() {
		fh.Error = "not a regular file"
		return fh
	}

	hasher, err := hasherForAlgorithm(algorithm)
	if err != nil {
		fh.Error = err.Error()
		return fh
	}

	f, _, err := fsutil.OpenOwnFile(root, tenant, rel)
	if err != nil {
		fh.Error = err.Error()
		return fh
	}
	defer f.Close()

	n, err := io.Copy(hasher, &ctxReader{ctx: ctx, r: f})
	if err != nil {
		fh.Error = err.Error()
		return fh
	}

	fh.Hash = hex.EncodeToString(hasher.Sum(nil))
	fh.Size = uint64(n)

	return fh
}

// ctxReader aborts a streaming read when ctx is done. Hashing a multi-gigabyte
// file otherwise runs to completion no matter what happens to the connection.
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (r *ctxReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, errors.Wrap(err, "read canceled")
	}

	return r.r.Read(p)
}

func fileInfoToStat(path string, info os.FileInfo) *pb.FileStat {
	ft := pb.FileType_FILE_TYPE_REGULAR
	switch {
	case info.IsDir():
		ft = pb.FileType_FILE_TYPE_DIRECTORY
	case info.Mode()&os.ModeSymlink != 0:
		ft = pb.FileType_FILE_TYPE_SYMLINK
	case info.Mode()&os.ModeSocket != 0:
		ft = pb.FileType_FILE_TYPE_SOCKET
	case info.Mode()&os.ModeNamedPipe != 0:
		ft = pb.FileType_FILE_TYPE_FIFO
	case info.Mode()&os.ModeDevice != 0 && info.Mode()&os.ModeCharDevice == 0:
		ft = pb.FileType_FILE_TYPE_BLOCK_DEVICE
	case info.Mode()&os.ModeCharDevice != 0:
		ft = pb.FileType_FILE_TYPE_CHAR_DEVICE
	}

	return &pb.FileStat{
		Name:       info.Name(),
		Path:       path,
		Size:       uint64(info.Size()),
		Mode:       uint32(info.Mode().Perm()),
		ModifiedAt: timestamppb.New(info.ModTime()),
		Type:       ft,
	}
}
