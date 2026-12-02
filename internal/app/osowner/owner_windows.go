//go:build windows

package osowner

import (
	"os"
	"os/user"

	log "github.com/sirupsen/logrus"
)

func isRootUser() bool {
	currentUser, err := user.Current()
	if err != nil {
		log.Error("Failed to check current user")

		return false
	}

	return currentUser.Username == "System" || currentUser.Username == "Administrator"
}

func lchown(_ string, _, _ int) error {
	return nil
}

func chownInRoot(_ *os.Root, _ string, _, _ int) error {
	return nil
}

func chownFile(_ *os.File, _, _ int) error {
	return nil
}

func chownTree(_ *os.Root, _, _ int, _ Handover) (Report, error) {
	return Report{}, nil
}

// nodeProtectsHardLinks reports false: nothing is given away on Windows.
func nodeProtectsHardLinks() bool {
	return false
}

// fileID tells no file apart on Windows, see idOf.
type fileID struct{}

// idOf tells no file apart: the file information os gives on Windows has no
// identity, and nothing is given away there.
func idOf(_ os.FileInfo) (fileID, bool) {
	return fileID{}, false
}

func groupShareTree(_ *os.Root, _ int) (Report, error) {
	return Report{}, nil
}
