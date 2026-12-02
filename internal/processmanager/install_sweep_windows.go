//go:build windows

package processmanager

import "os"

// containerRootIsNodeRoot is unset on Windows, see sweepInstalledTree.
const containerRootIsNodeRoot = false

// nodeProtectsHardLinks is never asked on Windows: the sweep there has nothing
// to do, see sweepInstalledTree.
func nodeProtectsHardLinks() bool {
	return false
}

// sweepInstalledTree has nothing to do on Windows. The container sees the
// server directory through the file sharing of the engine, and what it sets
// there, set-user-ID bits, device nodes and owners alike, does not reach the
// NTFS directory the files are stored in.
func sweepInstalledTree(*os.Root, string, string, bool) (sweepReport, error) {
	return sweepReport{}, nil
}

// sweepLockedTree is never called on Windows: a daemon there is not root, and
// locks no server directory.
func sweepLockedTree(*os.Root, string, string) (sweepReport, error) {
	return sweepReport{}, nil
}

// sweepConfinedTree is never called on Windows: a container there does not run
// as a user of the node, see installUser.nodeUID.
func sweepConfinedTree(*os.Root, string, string, int) (sweepReport, error) {
	return sweepReport{}, nil
}
