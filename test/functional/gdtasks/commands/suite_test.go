package commands

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/gameap/daemon/internal/app/fsutil"
	"github.com/gameap/daemon/test/functional"
	"github.com/gameap/daemon/test/functional/gdtasks"
	"github.com/stretchr/testify/suite"
)

type Suite struct {
	gdtasks.Suite
}

func TestSuite(t *testing.T) {
	suite.Run(t, new(Suite))
}

func (suite *Suite) SetupTest() {
	suite.Suite.SetupTest()

	var err error

	suite.WorkPath, err = os.MkdirTemp(os.TempDir(), "gameap-daemon-test")
	if err != nil {
		suite.T().Fatal(err)
	}

	err = os.MkdirAll(suite.WorkPath+"/server", 0777)
	if err != nil {
		suite.T().Fatal(err)
	}

	err = fsutil.Copy("../../../servers/scripts", suite.WorkPath+"/server", fsutil.CopyOptions{})
	if err != nil {
		suite.T().Fatal(err)
	}

	suite.Cfg.WorkPath = suite.WorkPath
	suite.Cfg.ToolsPath = filepath.Join(suite.WorkPath, "tools")
}

func (suite *Suite) TearDownTest() {
	err := os.RemoveAll(suite.WorkPath)
	if err != nil {
		suite.T().Log(err)
	}
}

// givenServerDirOfItsUser gives the server directory to the user the test
// servers run as, see functional.GiveServerDirToServerUser. The scripts the
// daemon runs for itself stay root's.
func (suite *Suite) givenServerDirOfItsUser() {
	functional.GiveServerDirToServerUser(suite.T(), suite.WorkPath, filepath.Join(suite.WorkPath, "server"))
}
