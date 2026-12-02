package install

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/gameap/daemon/internal/app/fsutil"
	"github.com/gameap/daemon/test/functional/serverscommand"
	"github.com/stretchr/testify/suite"
)

type Suite struct {
	serverscommand.NotInstalledServerSuite
}

func (suite *Suite) SetupTest() {
	suite.NotInstalledServerSuite.SetupTest()

	// The daemon follows no symlink on the way to a local repository, and the
	// temporary directory of macOS lies below /var, a link to /private/var.
	workPath, err := filepath.EvalSymlinks(suite.WorkPath)
	if err != nil {
		suite.T().Fatal(err)
	}

	suite.WorkPath = workPath
	suite.Cfg.WorkPath = workPath

	err = os.MkdirAll(suite.WorkPath+"/repository", 0777)
	if err != nil {
		suite.T().Fatal(err)
	}
	err = fsutil.Copy("../../../files/local_repository", suite.WorkPath+"/repository", fsutil.CopyOptions{})
	if err != nil {
		suite.T().Fatal(err)
	}
}

func TestSuite(t *testing.T) {
	suite.Run(t, new(Suite))
}
