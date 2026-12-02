//go:build linux || darwin

package archive

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"testing"

	pb "github.com/gameap/gameap/pkg/proto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// doneOnceContext is done from the first time its Err is asked on after done
// has come true.
type doneOnceContext struct {
	context.Context

	mu     sync.Mutex
	cancel context.CancelFunc
	done   func() bool
}

func (c *doneOnceContext) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.done() {
		c.cancel()
	}

	return c.Context.Err()
}

// filesBelow counts the regular files below dir it can reach.
func filesBelow(dir string) int {
	files := 0

	_ = filepath.WalkDir(dir, func(_ string, entry fs.DirEntry, err error) error {
		if err == nil && entry.Type().IsRegular() {
			files++
		}

		return nil
	})

	return files
}

// An unpack with the overwrite policy takes away a directory a file of the
// archive takes the place of, with all the tenant put into it. It stops taking
// it away once the context of the unpack is done, as when the unpack is
// canceled or runs out of time: the unpack fails, and the directory stays with
// what the removal has not reached yet.
func TestExtract_OverwriteStopsTakingADirectoryAwayOnceTheContextIsDone(t *testing.T) {
	t.Parallel()

	const dirs, files = 2, 3

	workDir := t.TempDir()
	tree := filepath.Join(workDir, "dst", "X")

	for i := range dirs {
		dir := filepath.Join(tree, fmt.Sprintf("d%d", i))
		require.NoError(t, os.MkdirAll(dir, 0o755))

		for j := range files {
			require.NoError(t, os.WriteFile(filepath.Join(dir, fmt.Sprintf("f%d", j)), nil, 0o644))
		}
	}

	buildZipModes(t, filepath.Join(workDir, "x.zip"), []zipEntry{{name: "X", mode: 0o644, body: "file"}})

	inner, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	// Extract asks ctx before it begins: it is done once the removal has taken
	// a file away.
	ctx := &doneOnceContext{Context: inner, cancel: cancel, done: func() bool {
		return filesBelow(tree) < dirs*files
	}}

	_, err := Extract(ctx, workDir, &pb.ExtractArchiveParams{
		ArchivePath:    "x.zip",
		Destination:    "dst",
		Format:         pb.ArchiveFormat_ARCHIVE_FORMAT_ZIP,
		ConflictPolicy: pb.ArchiveConflictPolicy_ARCHIVE_CONFLICT_POLICY_OVERWRITE,
	}, nil)

	require.ErrorIs(t, err, context.Canceled)
	assert.DirExists(t, tree, "the directory has not given way to the file")
	assert.Equal(t, dirs*files-1, filesBelow(tree), "what the removal has not reached stays")
}
