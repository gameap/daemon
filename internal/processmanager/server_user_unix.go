//go:build linux || darwin

package processmanager

import (
	"os"
	"strconv"

	"github.com/pkg/errors"
)

// chownFile is (*os.File).Chown, a variable so that tests can see whom a file
// is given to without being root.
var chownFile = (*os.File).Chown

// userIDs returns the uid and the gid of a user as numbers, read the way the
// executor reads them before it runs a command as that user.
func userIDs(uid, gid string) (uint32, uint32, error) {
	u, err := strconv.ParseUint(uid, 10, 32)
	if err != nil {
		return 0, 0, errors.Wrapf(err, "invalid uid %q", uid)
	}

	g, err := strconv.ParseUint(gid, 10, 32)
	if err != nil {
		return 0, 0, errors.Wrapf(err, "invalid gid %q", gid)
	}

	return uint32(u), uint32(g), nil
}

// giveToUser gives f, a file the daemon made for a process that runs with the
// uid and the gid given to open, to that user and group. It goes through the
// descriptor, so that nothing put in place of the name of the file since can
// redirect it. A file for root, or for a process that runs as the daemon
// (an empty uid), stays as it is, and so does every file of a daemon that does
// not run as root, which cannot give one away.
func giveToUser(f *os.File, uid, gid string) error {
	if geteuid() != 0 || uid == "" {
		return nil
	}

	u, g, err := userIDs(uid, gid)
	if err != nil {
		return err
	}

	if u == 0 {
		return nil
	}

	return errors.Wrapf(chownFile(f, int(u), int(g)), "failed to give %s to uid %d and gid %d", f.Name(), u, g)
}
