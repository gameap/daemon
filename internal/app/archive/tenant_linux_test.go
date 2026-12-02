//go:build linux

package archive

import (
	"context"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/gameap/daemon/internal/app/fsutil"
	pb "github.com/gameap/gameap/pkg/proto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// serverTenants are the game servers the node hosts, by their directories, and
// the users they run as.
type serverTenants []fsutil.ServerDir

func (s serverTenants) ServerDirs() []string {
	dirs := make([]string, 0, len(s))
	for _, server := range s {
		dirs = append(dirs, server.Dir)
	}

	return dirs
}

func (s serverTenants) ServerTenants() []fsutil.ServerDir {
	return s
}

// The directories made for an archive in the directory of a game server are
// the tenant's on a daemon that is root: a directory of root's there would
// hold files of the node, which the tenant could neither change nor remove.
// Those of a request of the node stay root's, as they were.
//
// The configuration of a game server names the user it runs as by its name:
// the test looks up gameap, a user of the test host, and fails without it.
func TestCreateAsRoot_DirectoriesMadeForTheArchiveAreTheTenants(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("giving files away requires root")
	}

	tenant, err := user.Lookup("gameap")
	if err != nil {
		t.Fatalf("the test host has no user %q to run the game server as, which the tests that run as root need: %v",
			"gameap", err)
	}

	uid, err := strconv.Atoi(tenant.Uid)
	require.NoError(t, err)
	gid, err := strconv.Atoi(tenant.Gid)
	require.NoError(t, err)

	tests := map[string]struct {
		opts    []fsutil.ConfineOption
		wantUID int
	}{
		"request_of_the_file_manager": {
			opts:    []fsutil.ConfineOption{fsutil.WithServerTenants(serverTenants{{Dir: "servers/a", User: tenant.Username}})},
			wantUID: uid,
		},
		"request_of_the_node": {
			opts:    []fsutil.ConfineOption{fsutil.WithServerDirs(knownServerDirs{"servers/a"})},
			wantUID: 0,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			s := givenNodeFile(t, "root:x:0:0:root:/root:/bin/bash\n")
			require.NoError(t, os.Chown(s.server, uid, gid))
			require.NoError(t, os.Chown(filepath.Join(s.server, "own.txt"), uid, gid))

			_, err := Create(context.Background(), s.workDir, &pb.CreateArchiveParams{
				ArchivePath: "servers/a/backups/2026/backup.zip",
				Format:      pb.ArchiveFormat_ARCHIVE_FORMAT_ZIP,
				BasePath:    "servers/a",
				Sources:     []string{"own.txt"},
			}, nil, append(tt.opts, fsutil.WithRoot("servers/a"))...)
			require.NoError(t, err)

			for _, dir := range []string{"backups", "backups/2026"} {
				assert.EqualValues(t, tt.wantUID, stateOf(t, filepath.Join(s.server, filepath.FromSlash(dir))).uid, dir)
			}

			assert.Equal(t, map[string]string{"own.txt": "own"}, zipContents(t, filepath.Join(s.server, "backups", "2026", "backup.zip")))
		})
	}
}
