//go:build linux || darwin

package archive

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/gameap/daemon/internal/app/fsutil"
	pb "github.com/gameap/gameap/pkg/proto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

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

// A tenant makes a FIFO with mkfifo, no privilege needed, and opening one
// waits for somebody to open its other end, which the tenant decides. An
// archive operation waiting there would hold up its request for good.
func TestArchive_FIFOIsRefusedAtOnce(t *testing.T) {
	t.Parallel()

	tests := map[string]func(ctx context.Context, workDir string) error{
		"extracted": func(ctx context.Context, workDir string) error {
			_, err := Extract(ctx, workDir, &pb.ExtractArchiveParams{
				ArchivePath:       "servers/a/backup.zip",
				Format:            pb.ArchiveFormat_ARCHIVE_FORMAT_ZIP,
				Destination:       "servers/a/unpacked",
				CreateDestination: true,
			}, nil, fsutil.WithRoot("servers/a"))

			return err
		},
		"written_over": func(ctx context.Context, workDir string) error {
			_, err := Create(ctx, workDir, &pb.CreateArchiveParams{
				ArchivePath: "servers/a/backup.zip",
				Format:      pb.ArchiveFormat_ARCHIVE_FORMAT_ZIP,
				BasePath:    "servers/a",
				Sources:     []string{"own.txt"},
				Overwrite:   true,
			}, nil, fsutil.WithRoot("servers/a"))

			return err
		},
	}

	for name, run := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			workDir := t.TempDir()
			writeTree(t, workDir, map[string]string{"servers/a/own.txt": "own"})

			fifo := filepath.Join(workDir, "servers", "a", "backup.zip")
			require.NoError(t, syscall.Mkfifo(fifo, 0o666))

			done := make(chan error, 1)

			go func() {
				done <- run(context.Background(), workDir)
			}()

			select {
			case err := <-done:
				require.Error(t, err)
				assert.Contains(t, err.Error(), "backup.zip\" is a FIFO: not a regular file")
			case <-time.After(5 * time.Second):
				releaseFIFO(fifo)

				select {
				case <-done:
					t.Fatal("the operation waited on the FIFO until somebody opened its other end")
				case <-time.After(5 * time.Second):
					t.Fatal("the operation waits on the FIFO")
				}
			}

			info, err := os.Lstat(fifo)
			require.NoError(t, err)
			assert.NotZero(t, info.Mode()&os.ModeNamedPipe, "the FIFO is left as it is")
		})
	}
}

// The walk of an archive's sources found a directory under the name, and
// something else stands there when the directory is read: the tenant swapped
// it in between.
func TestSourceWalker_ReadsTheDirectoryItFound(t *testing.T) {
	t.Parallel()

	workDir := t.TempDir()
	writeTree(t, workDir, map[string]string{"src/dir/a.txt": "a", "src/dir/sub/b.txt": "b"})

	fifo := filepath.Join(workDir, "src", "fifo")
	require.NoError(t, syscall.Mkfifo(fifo, 0o666))

	dir, err := os.Lstat(filepath.Join(workDir, "src", "dir"))
	require.NoError(t, err)

	// walkDir has a walk read the directory rel, which it found to be dir.
	walkDir := func(t *testing.T, rel string) func() error {
		t.Helper()

		confiner := fsutil.NewConfiner(workDir)

		base, err := confiner.Resolve(".", fsutil.TargetTree)
		require.NoError(t, err)
		t.Cleanup(func() { _ = base.Close() })

		w := &sourceWalker{
			ctx:      context.Background(),
			confiner: confiner,
			limits:   &walkLimits{maxEntries: defaultMaxFilesLimit()},
		}
		t.Cleanup(w.close)

		scope, err := w.adopt(base, false)
		require.NoError(t, err)

		return func() error {
			return w.walkDir(scope, rel, rel, dir, 0)
		}
	}

	t.Run("a_FIFO", func(t *testing.T) {
		t.Parallel()

		walk := walkDir(t, "src/fifo")
		done := make(chan error, 1)

		go func() {
			done <- walk()
		}()

		select {
		case err := <-done:
			require.ErrorIs(t, err, syscall.ENOTDIR)
			assert.Contains(t, err.Error(), `failed to read directory "src/fifo"`)
		case <-time.After(5 * time.Second):
			releaseFIFO(fifo)

			t.Fatal("the walk waits on the FIFO")
		}
	})

	t.Run("another_directory", func(t *testing.T) {
		t.Parallel()

		err := walkDir(t, "src/dir/sub")()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "was replaced while it was being opened")
	})

	t.Run("the_directory", func(t *testing.T) {
		t.Parallel()

		require.NoError(t, walkDir(t, "src/dir")())
	})
}
