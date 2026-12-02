//go:build linux || darwin

package archive

import (
	"context"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/gameap/daemon/internal/app/fsutil"
	pb "github.com/gameap/gameap/pkg/proto"
)

// An archive written over keeps the mode and the owner of the one it replaces
// where the request names none, as writing into that one did.
func TestCreate_WrittenOverKeepsTheModeAndTheOwnerOfTheArchive(t *testing.T) {
	t.Parallel()

	tenant := os.Getuid()
	if os.Geteuid() == 0 {
		tenant = testTenant
	}

	tests := map[string]struct {
		mode      int32
		owner     int32
		wantMode  os.FileMode
		wantOwner int
	}{
		"nothing_asked_for": {wantMode: 0o600, wantOwner: tenant},
		"mode_asked_for":    {mode: 0o640, wantMode: 0o640, wantOwner: tenant},
		"owner_asked_for":   {owner: 4242, wantMode: 0o600, wantOwner: 4242},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			if tt.owner != 0 && os.Geteuid() != 0 {
				t.Skip("giving files away requires root")
			}

			workDir := t.TempDir()
			server := filepath.Join(workDir, "servers", "a")
			require.NoError(t, os.MkdirAll(server, 0o755))
			writeTree(t, server, map[string]string{"a.txt": "a"})

			archive := filepath.Join(server, "backup.zip")
			require.NoError(t, os.WriteFile(archive, []byte("old"), 0o600))

			if os.Geteuid() == 0 {
				for _, name := range []string{server, filepath.Join(server, "a.txt"), archive} {
					require.NoError(t, os.Chown(name, testTenant, testTenant))
				}
			}

			_, err := Create(context.Background(), workDir, &pb.CreateArchiveParams{
				ArchivePath: "servers/a/backup.zip",
				Format:      pb.ArchiveFormat_ARCHIVE_FORMAT_ZIP,
				BasePath:    "servers/a",
				Sources:     []string{"a.txt"},
				Overwrite:   true,
				Mode:        tt.mode,
				OwnerUid:    tt.owner,
				OwnerGid:    tt.owner,
			}, nil, fsutil.WithRoot("servers/a"))
			require.NoError(t, err)

			assert.Equal(t, map[string]string{"a.txt": "a"}, zipContents(t, archive))

			info, err := os.Stat(archive)
			require.NoError(t, err)
			assert.Equal(t, tt.wantMode, info.Mode().Perm())
			assert.EqualValues(t, tt.wantOwner, info.Sys().(*syscall.Stat_t).Uid)
		})
	}
}
