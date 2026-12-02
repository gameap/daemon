package gameservercommands

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strconv"

	"github.com/gameap/daemon/internal/app/fsutil"
	"github.com/pkg/errors"
)

// warnOfRepositoryWriters tells in the installation output when a user other
// than root can change the local repository at source, see nonRootChanger.
// Only a daemon that runs as root is asked about: one that does not installs
// nothing it could not write itself.
func (in *installator) warnOfRepositoryWriters(ctx context.Context, source string) {
	if !isRootUser() {
		return
	}

	dir, how, found := nonRootChanger(source)
	if !found {
		return
	}

	in.writeOutput(
		ctx,
		"Warning: local repository "+source+" can be changed by a user other than root, "+dir+" "+how+
			". Whatever that user puts there is installed into the game servers, "+
			"keep the repository and the directories on the way to it to root",
	)
}

// repositoryOpenError tells that the local repository at source, the file or
// the directory what names, could not be opened. Only a symlink on the way to
// it comes with the advice to configure the path without one.
func repositoryOpenError(err error, what, source string) error {
	if errors.Is(err, fsutil.ErrSymlinkInPath) {
		return errors.WithMessagef(
			err,
			"[game_server_commands.installator] failed to open the local repository %s %q, "+
				"configure the path with its symlinks resolved",
			what, source,
		)
	}

	return errors.WithMessagef(
		err, "[game_server_commands.installator] failed to open the local repository %s %q", what, source,
	)
}

// nonRootChanger names the first directory on the way to p, or p itself, that
// a user other than root can change, and how. Whoever can change a directory on
// the way can put another one in place of the next, and whoever can change p
// decides what it holds.
//
// A directory with the sticky bit is passed whoever may write to it: nobody
// but root takes away or replaces what root keeps there. p itself is not
// passed that way, since what is added to it counts as well. A symlink on the
// way stops the look: the callers do not open p through one either.
func nonRootChanger(p string) (dir, how string, found bool) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", "", false
	}

	var components []string
	for current := abs; ; current = filepath.Dir(current) {
		components = append(components, current)

		if filepath.Dir(current) == current {
			break
		}
	}

	slices.Reverse(components)

	for i, component := range components {
		info, err := os.Lstat(component)
		if err != nil || info.Mode()&os.ModeSymlink != 0 {
			return "", "", false
		}

		uid, gid, ok := fileOwner(info)
		if !ok {
			return "", "", false
		}

		mode := info.Mode()
		last := i == len(components)-1

		switch {
		case uid != 0:
			return component, "belongs to the user with uid " + strconv.FormatUint(uint64(uid), 10), true
		case !last && mode.IsDir() && mode&os.ModeSticky != 0:
			continue
		case mode&0o002 != 0:
			return component, "is writable by every user", true
		case mode&0o020 != 0 && gid != 0:
			return component, "is writable by the group with gid " + strconv.FormatUint(uint64(gid), 10), true
		}
	}

	return "", "", false
}
