//go:build linux

package processmanager

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// hookStandardLogger has the entries of logrus' standard logger, where the
// daemon logs what it checks at startup, kept by the hook it returns instead
// of written out, until the test ends.
func hookStandardLogger(t *testing.T) *logtest.Hook {
	t.Helper()

	std := logrus.StandardLogger()
	hooks := std.ReplaceHooks(make(logrus.LevelHooks))
	out := std.Out
	level := std.GetLevel()

	t.Cleanup(func() {
		std.ReplaceHooks(hooks)
		std.SetOutput(out)
		std.SetLevel(level)
	})

	std.SetOutput(io.Discard)
	std.SetLevel(logrus.DebugLevel)

	return logtest.NewLocal(std)
}

// loadTest is a node whose units of the system scope, which Load takes from a
// directory of the test, include one an older daemon wrote: it has systemd
// append the console log of its server to the work directory.
type loadTest struct {
	executor  *unitStateExecutor
	unitPath  string
	legacyLog string
	movedLog  string
}

func newLoadTest(t *testing.T) *loadTest {
	t.Helper()

	servicesDir := t.TempDir()
	original := systemdServicesDir
	systemdServicesDir = servicesDir

	t.Cleanup(func() { systemdServicesDir = original })

	workPath := t.TempDir()
	statePath := filepath.Join(t.TempDir(), "state")
	lt := &loadTest{
		executor:  &unitStateExecutor{activeStates: map[string]string{}},
		unitPath:  filepath.Join(servicesDir, "gameap-server-loadtest.service"),
		legacyLog: filepath.Join(workPath, systemdFilesDir, "loadtest.log"),
		movedLog:  filepath.Join(statePath, "systemd", "loadtest.log"),
	}

	writeConsoleTestFile(t, lt.unitPath, lt.unit(lt.legacyLog))

	return lt
}

func (lt *loadTest) unit(log string) string {
	return "[Service]\nExecStart=/srv/run\nStandardOutput=append:" + log + "\nStandardError=append:" + log + "\n"
}

func (lt *loadTest) load(t *testing.T) {
	t.Helper()

	cfg := makeConfigWithScope("")
	cfg.WorkPath = filepath.Dir(filepath.Dir(lt.legacyLog))
	cfg.StatePath = filepath.Dir(filepath.Dir(lt.movedLog))

	pm, err := Load("systemd", cfg, nil, lt.executor)

	require.NoError(t, err)
	require.IsType(t, &SystemD{}, pm)
}

func entriesOfLevel(hook *logtest.Hook, level logrus.Level) []logrus.Entry {
	var entries []logrus.Entry

	for _, entry := range hook.AllEntries() {
		if entry.Level == level {
			entries = append(entries, *entry)
		}
	}

	return entries
}

// The console logs of the units an older daemon wrote are moved out of the
// work directory when the daemon starts, and the daemon logs what the move
// did where it logs the other checks at startup: it is told to be done only
// once systemd has loaded the units anew.
func TestLoad_SystemdLogsTheMoveOfTheConsoleLogs(t *testing.T) {
	t.Run("systemd loads the moved units", func(t *testing.T) {
		hook := hookStandardLogger(t)
		lt := newLoadTest(t)

		lt.load(t)

		got, err := os.ReadFile(lt.unitPath)
		require.NoError(t, err)
		assert.Equal(t, lt.unit(lt.movedLog), string(got))
		assert.Equal(t, []string{"systemctl daemon-reload"}, lt.executor.commands)

		infos := entriesOfLevel(hook, logrus.InfoLevel)
		require.Len(t, infos, 1, "entries: %v", hook.AllEntries())
		assert.Equal(t,
			"The console log of gameap-server-loadtest.service is moved to "+filepath.Dir(lt.movedLog),
			infos[0].Message,
		)
		assert.Empty(t, entriesOfLevel(hook, logrus.ErrorLevel))
	})

	t.Run("systemd fails to load them", func(t *testing.T) {
		hook := hookStandardLogger(t)
		lt := newLoadTest(t)
		lt.executor.reloadResult = 1
		lt.executor.reloadOutput = "Failed to reload daemon: Access denied\n"

		lt.load(t)

		got, err := os.ReadFile(lt.unitPath)
		require.NoError(t, err)
		assert.Equal(t, lt.unit(lt.movedLog), string(got), "systemd loads the unit at its next daemon-reload")

		assert.Empty(t, entriesOfLevel(hook, logrus.InfoLevel), "nothing is moved until systemd loads it")

		errs := entriesOfLevel(hook, logrus.ErrorLevel)
		require.Len(t, errs, 1, "entries: %v", hook.AllEntries())
		assert.Equal(t,
			"failed to move the console logs of systemd units out of the work directory",
			errs[0].Message,
		)

		logged, ok := errs[0].Data[logrus.ErrorKey].(error)
		require.True(t, ok)
		require.ErrorIs(t, logged, ErrDaemonReloadFailed)
		assert.Equal(t,
			"rewrote gameap-server-loadtest.service to put the console logs into "+filepath.Dir(lt.movedLog)+
				", but systemd still writes them into the work directory: "+
				"systemctl daemon-reload exited with code 1: Failed to reload daemon: Access denied: "+
				ErrDaemonReloadFailed.Error(),
			logged.Error(),
		)
	})

	t.Run("the state directory cannot be used", func(t *testing.T) {
		hook := hookStandardLogger(t)
		lt := newLoadTest(t)
		otherPath := filepath.Join(filepath.Dir(lt.unitPath), "gameap-server-other.service")
		otherUnit := lt.unit(filepath.Join(filepath.Dir(lt.legacyLog), "other.log"))
		writeConsoleTestFile(t, otherPath, otherUnit)
		writeConsoleTestFile(t, filepath.Dir(lt.movedLog), "not a directory")

		lt.load(t)

		got, err := os.ReadFile(lt.unitPath)
		require.NoError(t, err)
		assert.Equal(t, lt.unit(lt.legacyLog), string(got))

		got, err = os.ReadFile(otherPath)
		require.NoError(t, err)
		assert.Equal(t, otherUnit, string(got))

		assert.Empty(t, lt.executor.commands)

		assert.Empty(t, entriesOfLevel(hook, logrus.InfoLevel))

		errs := entriesOfLevel(hook, logrus.ErrorLevel)
		require.Len(t, errs, 1, "entries: %v", hook.AllEntries())
		assert.Equal(t,
			"failed to move the console logs of systemd units out of the work directory",
			errs[0].Message,
		)

		logged, ok := errs[0].Data[logrus.ErrorKey].(error)
		require.True(t, ok)
		assert.True(t,
			strings.HasPrefix(logged.Error(),
				"did not rewrite gameap-server-loadtest.service, gameap-server-other.service to put the console logs into "+
					filepath.Dir(lt.movedLog)+", so systemd still writes them into the work directory: "+
					"failed to prepare the directory of the console files: ",
			),
			"the error names the units: %s", logged.Error(),
		)
	})
}
