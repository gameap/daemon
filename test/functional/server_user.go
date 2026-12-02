package functional

import (
	"io/fs"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/pkg/errors"
)

// ServerUser is the user the game servers of the functional tests run as.
const ServerUser = "gameap-user"

// GiveServerDirToServerUser gives serverDir, a directory of a game server in
// workPath, and everything in it to ServerUser when the tests run as root, and
// lets that user through workPath to it. A daemon that runs as root runs the
// commands of a game server as its user, and an installation gives the server
// directory to that user. workPath stays root's. When the tests do not run as
// root it does nothing.
func GiveServerDirToServerUser(t *testing.T, workPath, serverDir string) {
	t.Helper()

	if os.Geteuid() != 0 {
		return
	}

	u, err := user.Lookup(ServerUser)
	if err != nil {
		t.Fatal(errors.Wrapf(err, "the tests run as root and need the user %s", ServerUser))
	}

	uid, err := strconv.Atoi(u.Uid)
	if err != nil {
		t.Fatal(errors.Wrapf(err, "invalid uid of %s", ServerUser))
	}

	gid, err := strconv.Atoi(u.Gid)
	if err != nil {
		t.Fatal(errors.Wrapf(err, "invalid gid of %s", ServerUser))
	}

	if err := os.Chmod(workPath, 0o755); err != nil {
		t.Fatal(errors.Wrapf(err, "failed to open %s to %s", workPath, ServerUser))
	}

	err = filepath.WalkDir(serverDir, func(path string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}

		return os.Lchown(path, uid, gid)
	})
	if err != nil {
		t.Fatal(errors.Wrapf(err, "failed to give %s to %s", serverDir, ServerUser))
	}
}
