//go:build linux || darwin

package archive

import (
	"archive/tar"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gameap/daemon/internal/app/fsutil"
	pb "github.com/gameap/gameap/pkg/proto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// descendInto makes count directories named name in dir, each in the one made
// before, by descriptors, and returns a descriptor of the last.
func descendInto(t *testing.T, dir string, count int, name string) int {
	t.Helper()

	fd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	require.NoError(t, err)

	for range count {
		require.NoError(t, unix.Mkdirat(fd, name, 0o755))

		next, err := unix.Openat(fd, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
		require.NoError(t, err)
		require.NoError(t, unix.Close(fd))

		fd = next
	}

	t.Cleanup(func() { _ = unix.Close(fd) })

	return fd
}

func fileAt(t *testing.T, dirfd int, name string) {
	t.Helper()

	fd, err := unix.Openat(dirfd, name, unix.O_CREAT|unix.O_WRONLY|unix.O_CLOEXEC, 0o644)
	require.NoError(t, err)
	require.NoError(t, unix.Close(fd))
}

func packSource(t *testing.T, workDir string) error {
	t.Helper()

	_, err := Create(context.Background(), workDir, &pb.CreateArchiveParams{
		ArchivePath: "out.tar",
		Format:      pb.ArchiveFormat_ARCHIVE_FORMAT_TAR,
		BasePath:    ".",
		Sources:     []string{"src"},
	}, nil)

	return err
}

func TestCreate_TheDepthBound(t *testing.T) {
	t.Parallel()

	t.Run("a_file_at_the_bound_is_packed", func(t *testing.T) {
		t.Parallel()

		workDir := t.TempDir()
		require.NoError(t, os.Mkdir(filepath.Join(workDir, "src"), 0o755))
		fileAt(t, descendInto(t, filepath.Join(workDir, "src"), fsutil.MaxTreeDepth-1, "d"), "f")

		require.NoError(t, packSource(t, workDir))

		names := tarEntryNames(t, filepath.Join(workDir, "out.tar"))
		require.Len(t, names, fsutil.MaxTreeDepth+1)
		assert.Contains(t, names, "src/"+strings.Repeat("d/", fsutil.MaxTreeDepth-1)+"f")
	})

	t.Run("a_directory_at_the_bound_fails_the_packing", func(t *testing.T) {
		t.Parallel()

		workDir := t.TempDir()
		require.NoError(t, os.Mkdir(filepath.Join(workDir, "src"), 0o755))
		fileAt(t, descendInto(t, filepath.Join(workDir, "src"), fsutil.MaxTreeDepth+5, "d"), "f")

		err := packSource(t, workDir)

		require.ErrorIs(t, err, fsutil.ErrTooDeep)
		assert.Contains(t, err.Error(), `directory "src/d/d/`)
		assert.Contains(t, err.Error(), `.../d (1024 levels down)"`, "counted from src, where the walk starts")
	})
}

func TestCreate_ADirectoryWithAPathLongerThanTheBoundFailsThePacking(t *testing.T) {
	t.Parallel()

	long := strings.Repeat("n", 255)
	workDir := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(workDir, "src"), 0o755))
	fileAt(t, descendInto(t, filepath.Join(workDir, "src"), 20, long), "f")

	err := packSource(t, workDir)

	require.ErrorIs(t, err, fsutil.ErrTooDeep)
	assert.Contains(t, err.Error(), `directory "src/.../`+long+` (16 levels down)"`,
		"src/ and 16 names of 255 bytes are longer than 4096 bytes")
}

// Every entry is listed by its path before the archive is written. A tenant
// makes the paths long with names of 255 bytes: the walk stops once they are
// longer than 64 MiB in all, rather than taking what 100000 of them take.
func TestCreate_PathsLongerThanTheBoundInAllFailThePacking(t *testing.T) {
	t.Parallel()

	workDir := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(workDir, "src"), 0o755))

	// Every path 15 levels down is 3.8 KB long, and is listed twice: once to be
	// read, once as the name in the archive.
	deepest := descendInto(t, filepath.Join(workDir, "src"), 15, strings.Repeat("n", 255))
	for i := range 10000 {
		fileAt(t, deepest, fmt.Sprintf("%05d", i))
	}

	err := packSource(t, workDir)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "the paths of the files to archive are longer than 64 MiB in all, at ")
	assert.Contains(t, err.Error(), " (17 levels down)")
}

func TestExtract_AnEntryNestedTooDeepIsRefused(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		entry   string
		refused bool
	}{
		{"at_the_bound", strings.Repeat("d/", fsutil.MaxTreeDepth-1) + "f", false},
		{"below_the_bound", strings.Repeat("d/", fsutil.MaxTreeDepth) + "f", true},
		{"a_path_at_the_bound", strings.Repeat("n", 4096), false},
		{"a_path_longer_than_the_bound", strings.Repeat(strings.Repeat("n", 255)+"/", 16) + "f", true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			s := &sink{dest: "dst"}

			target, ok, err := s.safeEntryName(tt.entry)

			if !tt.refused {
				require.NoError(t, err)
				assert.True(t, ok)
				assert.Equal(t, "dst/"+tt.entry, target)

				return
			}

			require.Error(t, err)

			want := `archive entry "` + strings.Repeat("d/", 64) + `.../f (1025 levels down)" ` +
				`is nested more than 1024 levels deep`
			if strings.HasPrefix(tt.entry, "n") {
				want = `archive entry ".../f (17 levels down)" has a path longer than 4096 bytes`
			}

			assert.Equal(t, want, err.Error())
		})
	}

	t.Run("nothing_is_unpacked", func(t *testing.T) {
		t.Parallel()

		workDir := t.TempDir()

		f, err := os.Create(filepath.Join(workDir, "deep.tar"))
		require.NoError(t, err)

		tw := tar.NewWriter(f)
		require.NoError(t, tw.WriteHeader(&tar.Header{
			Name:     strings.Repeat("d/", fsutil.MaxTreeDepth) + "f",
			Mode:     0o644,
			Size:     1,
			Typeflag: tar.TypeReg,
			Format:   tar.FormatPAX,
		}))
		_, err = tw.Write([]byte("x"))
		require.NoError(t, err)
		require.NoError(t, tw.Close())
		require.NoError(t, f.Close())

		_, err = Extract(context.Background(), workDir, &pb.ExtractArchiveParams{
			ArchivePath:       "deep.tar",
			Destination:       "dst",
			Format:            pb.ArchiveFormat_ARCHIVE_FORMAT_TAR,
			CreateDestination: true,
		}, nil)

		require.Error(t, err)
		assert.Contains(t, err.Error(), "is nested more than 1024 levels deep")
		assert.NoDirExists(t, filepath.Join(workDir, "dst", "d"))
	})
}

func tarEntryNames(t *testing.T, archivePath string) []string {
	t.Helper()

	f, err := os.Open(archivePath)
	require.NoError(t, err)

	defer f.Close()

	var names []string

	tr := tar.NewReader(f)

	for {
		hdr, err := tr.Next()
		if err != nil {
			break
		}

		names = append(names, strings.TrimSuffix(hdr.Name, "/"))
	}

	return names
}

// The directories an entry needs are created one at a time, each in the one
// before it. Unpacked for an installation, each is looked up from the one
// created before it as well, not from the root again, which took the time of
// the cube of the depth: 215 s for an entry 1023 levels down whose directories
// the archive does not list, where the file manager took 2 s. An archive that
// lists every directory of such a chain still takes the cube of its depth.
func TestExtractTree_ADeepEntryTakesNoLongerThanAnExtraction(t *testing.T) {
	t.Parallel()

	workDir := t.TempDir()
	archivePath := filepath.Join(workDir, "deep.tar")

	f, err := os.Create(archivePath)
	require.NoError(t, err)

	tw := tar.NewWriter(f)
	require.NoError(t, tw.WriteHeader(&tar.Header{
		Name: strings.Repeat("d/", 400) + "f", Mode: 0o644, Size: 1, Typeflag: tar.TypeReg, Format: tar.FormatPAX,
	}))
	_, err = tw.Write([]byte("x"))
	require.NoError(t, err)
	require.NoError(t, tw.Close())
	require.NoError(t, f.Close())

	began := time.Now()
	_, err = Extract(context.Background(), workDir, &pb.ExtractArchiveParams{
		ArchivePath: "deep.tar", Destination: "dst", Format: pb.ArchiveFormat_ARCHIVE_FORMAT_TAR, CreateDestination: true,
	}, nil)
	require.NoError(t, err)

	extraction := time.Since(began)

	root, err := os.OpenRoot(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = root.Close() })

	archive, err := os.Open(archivePath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = archive.Close() })

	began = time.Now()
	_, err = ExtractTree(context.Background(), archive, "deep.tar", root, TreeOptions{})
	require.NoError(t, err)

	tree := time.Since(began)

	assert.Less(t, tree, 5*extraction+2*time.Second, "an extraction took %s", extraction)
}
