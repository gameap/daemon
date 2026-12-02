package grpc

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"hash"
	"io"
	"os"
	"path"
	"sync"

	"github.com/gameap/daemon/internal/app/fsutil"
	"github.com/gameap/daemon/internal/app/osowner"
	pb "github.com/gameap/gameap/pkg/proto"
	"github.com/pkg/errors"
	log "github.com/sirupsen/logrus"
	"golang.org/x/sync/semaphore"
)

const (
	defaultMaxConcurrentTransfers = 4
)

type GRPCTransferHandler struct {
	workDir         string
	confineOpts     []fsutil.ConfineOption
	fileTransfer    *FileTransferClient
	responseSender  ResponseSender
	sem             *semaphore.Weighted
	activeTransfers sync.Map // map[string]context.CancelFunc
}

func NewGRPCTransferHandler(
	workDir string,
	fileTransfer *FileTransferClient,
	responseSender ResponseSender,
	maxConcurrent int64,
	confineOpts ...fsutil.ConfineOption,
) *GRPCTransferHandler {
	if maxConcurrent <= 0 {
		maxConcurrent = defaultMaxConcurrentTransfers
	}

	return &GRPCTransferHandler{
		workDir:        workDir,
		confineOpts:    confineOpts,
		fileTransfer:   fileTransfer,
		responseSender: responseSender,
		sem:            semaphore.NewWeighted(maxConcurrent),
	}
}

// confiner returns the path resolver of one transfer, see GRPCFileHandler.confiner.
func (h *GRPCTransferHandler) confiner(root string) *fsutil.Confiner {
	return requestConfiner(h.workDir, h.confineOpts, root)
}

// HandleFileUploadTask handles a file upload task from the API.
// The API wants the daemon to download a file FROM the API and save it locally.
func (h *GRPCTransferHandler) HandleFileUploadTask(ctx context.Context, requestID string, task *pb.FileUploadTask) {
	l := log.WithFields(log.Fields{
		"transfer_id": task.TransferId,
		"path":        task.Path,
		"request_id":  requestID,
	})

	l.Info("Handling file upload task (download from API)")

	target, err := h.confiner(task.GetRoot()).ResolveChange(task.Path, fsutil.TargetEntry)
	if err != nil {
		l.WithError(err).Error("Failed to resolve path")
		h.sendResponse(requestID, false, err.Error())
		return
	}
	defer target.Close()

	root, rel := target.Root, target.Rel

	tempRel := rel + ".tmp_" + task.TransferId

	// Idempotency check: if target file already exists with matching checksum, skip.
	if task.ChecksumSha256 != "" {
		if existingChecksum, checksumErr := computeFileChecksum(root, target.Tenant, rel); checksumErr == nil {
			if existingChecksum == task.ChecksumSha256 {
				l.Info("File already exists with matching checksum, skipping download")
				h.sendResponse(requestID, true, "")
				return
			}
		}
	}

	// Duplicate check: if transfer is already active, reject this request so the
	// API fails fast instead of waiting for a dispatch timeout; the original
	// transfer keeps running and answers its own request.
	if _, loaded := h.activeTransfers.LoadOrStore(task.TransferId, struct{}{}); loaded {
		l.Warn("Transfer already active, rejecting duplicate")
		h.sendResponse(requestID, false, "transfer already active: "+task.TransferId)
		return
	}
	defer h.activeTransfers.Delete(task.TransferId)

	// Resume check: a partial temp file of an earlier attempt is appended to.
	hasher := sha256.New()

	file, offset, err := openPartialTempFile(root, target.Tenant, tempRel, hasher)
	if err != nil {
		l.WithError(err).Warn("Failed to resume from the partial temp file, starting fresh")
		hasher.Reset()
	} else if file != nil {
		l.WithField("offset", offset).Info("Resuming download from offset")
	}

	closeFile := func() error {
		if file == nil {
			return nil
		}

		closeErr := file.Close()
		file = nil

		return closeErr
	}
	defer closeFile() //nolint:errcheck // closed with its error checked on success

	// Acquire semaphore.
	if err := h.sem.Acquire(ctx, 1); err != nil {
		l.WithError(err).Warn("Failed to acquire transfer semaphore")
		h.sendResponse(requestID, false, "transfer semaphore busy: "+err.Error())

		return
	}
	defer h.sem.Release(1)

	// The stream lives as long as its context: a return that never drains it
	// would otherwise leave it open until the connection context ends.
	streamCtx, cancelStream := context.WithCancel(ctx)
	defer cancelStream()

	stream, err := h.fileTransfer.DownloadFileStream(streamCtx, task.TransferId, offset)
	if err != nil {
		l.WithError(err).Error("Failed to start download stream")
		h.sendResponse(requestID, false, errors.Wrap(err, "filetransfer service unavailable").Error())
		return
	}

	owner := osowner.Options{
		User: task.OwnerUser,
		UID:  task.OwnerUid,
		GID:  task.OwnerGid,
	}

	parentRel := path.Dir(rel)
	newDirs, segErr := osowner.MissingSegmentsInRoot(root, parentRel)
	if segErr != nil {
		l.WithError(segErr).Error("Failed to stat parent directory")
		h.sendResponse(requestID, false, segErr.Error())
		return
	}

	if mkErr := root.MkdirAll(parentRel, 0755); mkErr != nil {
		l.WithError(mkErr).Error("Failed to create parent directory")
		h.sendResponse(requestID, false, mkErr.Error())
		return
	}

	for _, dir := range newDirs {
		if chErr := osowner.ApplyToPathInRoot(root, dir, owner); chErr != nil {
			l.WithError(chErr).WithField("dir", dir).Error("Failed to chown new parent directory")
			h.sendResponse(requestID, false, chErr.Error())
			return
		}
	}

	fileMode := os.FileMode(0644)
	if task.Mode != 0 {
		fileMode = os.FileMode(task.Mode) & os.ModePerm
	}

	if file == nil {
		file, err = createTempFile(root, tempRel, fileMode, owner)
		if err != nil {
			l.WithError(err).Error("Failed to open temp file")
			h.sendResponse(requestID, false, err.Error())
			return
		}
	}

	receivedChecksum, streamErr := consumeDownloadStream(stream, file, hasher)
	if streamErr != nil {
		if ctx.Err() != nil {
			l.Info("Transfer interrupted by context cancellation, temp file preserved")
			return // temp file preserved for resume, no error response
		}
		l.WithError(streamErr).Error("Failed to receive chunk")
		h.sendResponse(requestID, false, streamErr.Error())
		return
	}

	// Verify checksum.
	computedChecksum := hex.EncodeToString(hasher.Sum(nil))

	if task.ChecksumSha256 != "" && computedChecksum != task.ChecksumSha256 {
		_ = closeFile()
		_ = root.Remove(tempRel)
		errMsg := "checksum mismatch: expected " + task.ChecksumSha256 + ", got " + computedChecksum
		l.Error(errMsg)
		h.sendResponse(requestID, false, errMsg)
		return
	}

	if receivedChecksum != "" && computedChecksum != receivedChecksum {
		_ = closeFile()
		_ = root.Remove(tempRel)
		errMsg := "stream checksum mismatch: expected " + receivedChecksum + ", got " + computedChecksum
		l.Error(errMsg)
		h.sendResponse(requestID, false, errMsg)
		return
	}

	// Through the descriptor: the temp name is the tenant's to swap by now.
	if chErr := osowner.ApplyToFile(file, owner); chErr != nil {
		l.WithError(chErr).Error("Failed to chown temp file before rename")
		_ = closeFile()
		_ = root.Remove(tempRel)
		h.sendResponse(requestID, false, chErr.Error())
		return
	}

	if err := closeFile(); err != nil {
		l.WithError(err).Error("Failed to close temp file")
		h.sendResponse(requestID, false, err.Error())
		return
	}

	if err := root.Rename(tempRel, rel); err != nil {
		l.WithError(err).Error("Failed to rename temp file to target")
		h.sendResponse(requestID, false, err.Error())
		return
	}

	l.Info("File upload task completed successfully")
	h.sendResponse(requestID, true, "")
}

// HandleFileDownloadTask handles a file download task from the API.
// The API wants the daemon to upload a local file TO the API.
func (h *GRPCTransferHandler) HandleFileDownloadTask(ctx context.Context, requestID string, task *pb.FileDownloadTask) {
	l := log.WithFields(log.Fields{
		"transfer_id": task.TransferId,
		"path":        task.Path,
		"request_id":  requestID,
	})

	l.Info("Handling file download task (upload to API)")

	target, err := h.confiner(task.GetRoot()).Resolve(task.Path, fsutil.TargetEntry)
	if err != nil {
		l.WithError(err).Error("Failed to resolve path")
		h.sendResponse(requestID, false, err.Error())
		return
	}
	defer target.Close()

	root, rel := target.Root, target.Rel

	info, err := root.Stat(rel)
	if err != nil {
		l.WithError(err).Error("File not found")
		h.sendResponse(requestID, false, err.Error())
		return
	}

	if info.IsDir() {
		h.sendResponse(requestID, false, "path is a directory")
		return
	}

	// Opened before the semaphore is taken: a FIFO is refused rather than
	// waited on while holding a slot of every transfer of the node.
	file, info, err := fsutil.OpenOwnFile(root, target.Tenant, rel)
	if err != nil {
		l.WithError(err).Error("Failed to open file")
		h.sendResponse(requestID, false, err.Error())
		return
	}
	defer file.Close()

	// Dedup check: if API provided an expected checksum and local file matches, skip upload.
	if task.ChecksumSha256 != "" {
		localChecksum, checksumErr := checksumOf(file)
		if checksumErr == nil && localChecksum == task.ChecksumSha256 {
			l.Info("File checksum matches expected, skipping upload (dedup)")
			h.sendResponse(requestID, true, "")
			return
		}

		if _, err := file.Seek(0, io.SeekStart); err != nil {
			l.WithError(err).Error("Failed to rewind file")
			h.sendResponse(requestID, false, errors.Wrap(err, "failed to rewind the file").Error())
			return
		}
	}

	// Duplicate check.
	if _, loaded := h.activeTransfers.LoadOrStore(task.TransferId, struct{}{}); loaded {
		l.Warn("Transfer already active, skipping duplicate")
		return
	}
	defer h.activeTransfers.Delete(task.TransferId)

	// Acquire semaphore.
	if err := h.sem.Acquire(ctx, 1); err != nil {
		l.WithError(err).Warn("Failed to acquire transfer semaphore")
		h.sendResponse(requestID, false, "transfer semaphore busy: "+err.Error())

		return
	}
	defer h.sem.Release(1)

	// Upload via FileTransferService.
	_, err = h.fileTransfer.UploadFileForTransfer(ctx, task.TransferId, file, info.Size(), info.Mode())
	if err != nil {
		if ctx.Err() != nil {
			l.Info("Upload interrupted by context cancellation")
			return
		}
		l.WithError(err).Error("Failed to upload file")
		h.sendResponse(requestID, false, err.Error())
		return
	}

	l.Info("File download task completed successfully")
	h.sendResponse(requestID, true, "")
}

func (h *GRPCTransferHandler) sendResponse(requestID string, success bool, errMsg string) {
	h.responseSender.Send(&pb.DaemonMessage{
		RequestId: requestID,
		Payload: &pb.DaemonMessage_FileWriteResponse{
			FileWriteResponse: &pb.FileWriteResponse{
				RequestId: requestID,
				Success:   success,
				Error:     errMsg,
			},
		},
	})
}

// computeFileChecksum computes the SHA256 checksum of an entire file inside
// root, see fsutil.OpenOwnFile. A file that may not be read for tenant matches
// no checksum: telling whether it does would tell what it holds.
func computeFileChecksum(root *os.Root, tenant fsutil.Tenant, rel string) (string, error) {
	file, _, err := fsutil.OpenOwnFile(root, tenant, rel)
	if err != nil {
		return "", err
	}
	defer file.Close()

	return checksumOf(file)
}

func checksumOf(r io.Reader) (string, error) {
	hasher := sha256.New()
	if _, err := io.Copy(hasher, r); err != nil {
		return "", errors.Wrap(err, "failed to read the file")
	}

	return hex.EncodeToString(hasher.Sum(nil)), nil
}

// openPartialTempFile opens tempRel, the temp file an earlier attempt of the
// transfer left behind, to append the rest of the download to, and feeds
// hasher with what it holds. Nothing under the name, or an empty file, is no
// file to resume from.
//
// The name is known to the tenant, for an upload session it is given the id of
// the session, so whatever stands there may be the tenant's, see
// fsutil.OpenToAppend. It is never written to: a file that cannot be resumed
// from is taken away by createTempFile.
func openPartialTempFile(
	root *os.Root, tenant fsutil.Tenant, tempRel string, hasher hash.Hash,
) (*os.File, int64, error) {
	file, info, err := fsutil.OpenToAppend(root, tenant, tempRel)
	if errors.Is(err, os.ErrNotExist) {
		return nil, 0, nil
	}

	if err != nil {
		return nil, 0, err
	}

	if info.Size() == 0 {
		_ = file.Close()

		return nil, 0, nil
	}

	if _, err := io.CopyN(hasher, file, info.Size()); err != nil {
		_ = file.Close()

		return nil, 0, errors.Wrapf(err, "failed to hash %q", tempRel)
	}

	return file, info.Size(), nil
}

// createTempFile creates tempRel anew for a download that is not resumed, and
// gives it to owner at once: a download stopped before it is complete is
// resumed only from a file that is the tenant's to change, see
// fsutil.OpenToAppend. What stands under the name is taken away first, never
// written to, unless it is a directory.
func createTempFile(root *os.Root, tempRel string, mode os.FileMode, owner osowner.Options) (*os.File, error) {
	if info, err := root.Lstat(tempRel); err == nil && !info.IsDir() {
		_ = root.Remove(tempRel)
	}

	file, err := root.OpenFile(tempRel, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return nil, err
	}

	if err := osowner.ApplyToFile(file, owner); err != nil {
		_ = file.Close()
		_ = root.Remove(tempRel)

		return nil, errors.WithMessage(err, "failed to chown the temp file")
	}

	return file, nil
}
