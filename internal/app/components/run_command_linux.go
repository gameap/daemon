//go:build linux

package components

import (
	"os"
	"os/exec"

	log "github.com/sirupsen/logrus"
)

// giveOutputPipe makes w, the write end of the pipe cmd gets for its output,
// belong to the user and group cmd runs as.
//
// Linux opens /dev/stdout, /dev/stderr, /dev/fd/N and /proc/self/fd/N of a
// pipe as the pipe itself, checked against the owner and mode of the pipe: the
// daemon that made it, root, and 0600. A command run as another user could
// write to the descriptors it was given, but not open them by path, as shell
// scripts do with `>> /dev/stderr`. Both ends of a pipe are one inode, so the
// read end, which the daemon keeps, changes owner as well: the user can read
// back what its own command writes.
//
// The descriptor is changed through the file, which neither looks the pipe up
// by a path nor switches the descriptor to blocking mode as Fd would. A failed
// change leaves the command with a pipe it cannot open by path, as before: it
// runs all the same.
func giveOutputPipe(cmd *exec.Cmd, w *os.File) {
	if cmd.SysProcAttr == nil || cmd.SysProcAttr.Credential == nil {
		return
	}

	credential := cmd.SysProcAttr.Credential

	err := w.Chown(int(credential.Uid), int(credential.Gid))
	if err != nil {
		log.WithError(err).Warnf(
			"failed to give the output pipe of %s to uid %d gid %d, "+
				"the command cannot open /dev/stdout or /dev/stderr by path",
			cmd.Path, credential.Uid, credential.Gid,
		)
	}
}
