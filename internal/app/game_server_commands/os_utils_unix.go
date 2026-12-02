//go:build linux || darwin

package gameservercommands

import "os"

// isRootUser tells by the effective uid and not by the name of the user: a
// uid 0 account may go by another name, and a lookup that fails must not have
// a daemon that runs as root run what belongs to a game server as itself.
func isRootUser() bool {
	return os.Geteuid() == 0
}
