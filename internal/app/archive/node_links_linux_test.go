//go:build linux

package archive

import (
	"context"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/gameap/daemon/internal/app/fsutil"
	pb "github.com/gameap/gameap/pkg/proto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// tenantUID is the game server user. The requests name it by its id, and no
// account of the test host has it, see testTenant.
const tenantUID = testTenant

const hardLinkRefusal = "it may be a hard link to a file of the node"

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

// nodeFileStand is the directory of game server "a", which is the tenant's,
// and a file of the node only root may read, outside of the work directory.
// With fs.protected_hardlinks off, and on macOS at all times, the tenant gives
// that file a name in its directory. The test image has the protection on, so
// root makes the links the tenant would make.
type nodeFileStand struct {
	workDir string
	server  string
	secret  string
	before  fileState
}

func givenNodeFile(t *testing.T, content string) nodeFileStand {
	t.Helper()

	if os.Geteuid() != 0 {
		t.Skip("giving files away and making device nodes requires root")
	}

	base := t.TempDir()
	secret := filepath.Join(base, "node-file")
	require.NoError(t, os.WriteFile(secret, []byte(content), 0o600))

	old := time.Date(2001, 2, 3, 4, 5, 6, 0, time.UTC)
	require.NoError(t, os.Chtimes(secret, old, old))

	workDir := filepath.Join(base, "work")
	server := filepath.Join(workDir, "servers", "a")
	require.NoError(t, os.MkdirAll(server, 0o755))
	require.NoError(t, os.Chown(server, tenantUID, tenantUID))

	own := filepath.Join(server, "own.txt")
	require.NoError(t, os.WriteFile(own, []byte("own"), 0o644))
	require.NoError(t, os.Chown(own, tenantUID, tenantUID))

	return nodeFileStand{workDir: workDir, server: server, secret: secret, before: stateOf(t, secret)}
}

func (s nodeFileStand) link(t *testing.T, rel string) {
	t.Helper()

	require.NoError(t, os.Link(s.secret, filepath.Join(s.server, filepath.FromSlash(rel))))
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

	require.NoError(t, os.WriteFile(s.secret+"+", []byte("root:$6$changed:0:0"), 0o600))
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

func TestCreateAsRoot_HardLinkToAFileOfTheNode(t *testing.T) {
	ctx := context.Background()

	t.Run("packed", func(t *testing.T) {
		for name, sources := range map[string][]string{
			"named":            {"notes.txt"},
			"in_its_directory": {"."},
		} {
			t.Run(name, func(t *testing.T) {
				s := givenNodeFile(t, "root:$6$hash:19000:0:99999:7:::\n")
				s.link(t, "notes.txt")

				_, err := Create(ctx, s.workDir, &pb.CreateArchiveParams{
					ArchivePath: "servers/a/backup.zip",
					Format:      pb.ArchiveFormat_ARCHIVE_FORMAT_ZIP,
					BasePath:    "servers/a",
					Sources:     sources,
				}, nil, fsutil.WithRoot("servers/a"))

				require.Error(t, err)
				assert.Contains(t, err.Error(), hardLinkRefusal)

				_, statErr := os.Lstat(filepath.Join(s.server, "backup.zip"))
				assert.ErrorIs(t, statErr, os.ErrNotExist, "a refused archive is not left behind")

				s.assertSecretUntouched(t)
			})
		}
	})

	t.Run("written_over", func(t *testing.T) {
		s := givenNodeFile(t, "root:x:0:0:root:/root:/bin/bash\n")
		s.link(t, "backup.zip")

		res, err := Create(ctx, s.workDir, &pb.CreateArchiveParams{
			ArchivePath: "servers/a/backup.zip",
			Format:      pb.ArchiveFormat_ARCHIVE_FORMAT_ZIP,
			BasePath:    "servers/a",
			Sources:     []string{"own.txt"},
			Overwrite:   true,
			Mode:        0o640,
			OwnerUid:    tenantUID,
			OwnerGid:    tenantUID,
		}, nil, fsutil.WithRoot("servers/a"))

		s.assertSecretUntouched(t)
		require.NoError(t, err)

		archive := filepath.Join(s.server, "backup.zip")
		assert.Equal(t, map[string]string{"own.txt": "own"}, zipContents(t, archive))

		written := stateOf(t, archive)
		assert.EqualValues(t, tenantUID, written.uid)
		assert.Equal(t, os.FileMode(0o640), written.mode.Perm())
		assert.EqualValues(t, len(written.content), res.ArchiveSize)
	})
}

// An archive of the node, given a name in the directory of a game server,
// would be unpacked there for the tenant to read.
func TestExtractAsRoot_HardLinkToAnArchiveOfTheNode(t *testing.T) {
	s := givenNodeFile(t, "")
	buildZip(t, s.secret, map[string]string{"stolen.txt": "secret"})
	require.NoError(t, os.Chmod(s.secret, 0o600))
	s.before = stateOf(t, s.secret)
	s.link(t, "import.zip")

	_, err := Extract(context.Background(), s.workDir, &pb.ExtractArchiveParams{
		ArchivePath:       "servers/a/import.zip",
		Destination:       "servers/a/unpacked",
		CreateDestination: true,
	}, nil, fsutil.WithRoot("servers/a"))

	require.Error(t, err)
	assert.Contains(t, err.Error(), hardLinkRefusal)

	_, statErr := os.Lstat(filepath.Join(s.server, "unpacked", "stolen.txt"))
	assert.ErrorIs(t, statErr, os.ErrNotExist)

	s.assertSecretUntouched(t)
}

// The only name left of a file of the node, see leaveWithTheTenantsNameOnly,
// is not packed for the tenant, nor is the file unpacked as an archive.
func TestArchiveAsRoot_FileOfTheNodeLeftWithTheTenantsNameOnly(t *testing.T) {
	ctx := context.Background()

	t.Run("packed", func(t *testing.T) {
		s := givenNodeFile(t, "root:$6$hash:19000:0:99999:7:::\n")
		old := s.leaveWithTheTenantsNameOnly(t, "notes.txt")

		_, err := Create(ctx, s.workDir, &pb.CreateArchiveParams{
			ArchivePath: "servers/a/backup.zip",
			Format:      pb.ArchiveFormat_ARCHIVE_FORMAT_ZIP,
			BasePath:    "servers/a",
			Sources:     []string{"."},
		}, nil, fsutil.WithRoot("servers/a"))

		require.ErrorIs(t, err, fsutil.ErrForeignFile)

		_, statErr := os.Lstat(filepath.Join(s.server, "backup.zip"))
		assert.ErrorIs(t, statErr, os.ErrNotExist, "a refused archive is not left behind")

		s.assertLeftUntouched(t, old)
	})

	t.Run("unpacked", func(t *testing.T) {
		s := givenNodeFile(t, "")
		buildZip(t, s.secret, map[string]string{"stolen.txt": "secret"})
		require.NoError(t, os.Chmod(s.secret, 0o600))
		s.before = stateOf(t, s.secret)
		old := s.leaveWithTheTenantsNameOnly(t, "import.zip")

		_, err := Extract(ctx, s.workDir, &pb.ExtractArchiveParams{
			ArchivePath:       "servers/a/import.zip",
			Destination:       "servers/a/unpacked",
			CreateDestination: true,
		}, nil, fsutil.WithRoot("servers/a"))

		require.ErrorIs(t, err, fsutil.ErrForeignFile)

		_, statErr := os.Lstat(filepath.Join(s.server, "unpacked", "stolen.txt"))
		assert.ErrorIs(t, statErr, os.ErrNotExist)

		s.assertLeftUntouched(t, old)
	})
}

// A device node a root container left in the directory of a game server is
// neither written over as an archive nor read as one.
func TestArchiveAsRoot_DeviceNodesAreRefused(t *testing.T) {
	ctx := context.Background()

	s := givenNodeFile(t, "")

	device := filepath.Join(s.server, "null")
	require.NoError(t, unix.Mknod(device, unix.S_IFCHR|0o600, int(unix.Mkdev(1, 3))))

	before := stateOf(t, device)

	_, err := Create(ctx, s.workDir, &pb.CreateArchiveParams{
		ArchivePath: "servers/a/null",
		Format:      pb.ArchiveFormat_ARCHIVE_FORMAT_ZIP,
		BasePath:    "servers/a",
		Sources:     []string{"own.txt"},
		Overwrite:   true,
	}, nil, fsutil.WithRoot("servers/a"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not a regular file")

	_, err = Extract(ctx, s.workDir, &pb.ExtractArchiveParams{
		ArchivePath:       "servers/a/null",
		Format:            pb.ArchiveFormat_ARCHIVE_FORMAT_ZIP,
		Destination:       "servers/a/unpacked",
		CreateDestination: true,
	}, nil, fsutil.WithRoot("servers/a"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not a regular file")

	assert.Equal(t, before, stateOf(t, device))
}
