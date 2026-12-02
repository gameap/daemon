//go:build linux

package processmanager

import (
	"context"
	"io"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gameap/daemon/internal/app/config"
	"github.com/gameap/daemon/internal/app/contracts"
	"github.com/gameap/daemon/internal/app/domain"
	"github.com/pkg/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func Test_makeCommand(t *testing.T) {
	tempDir, err := os.MkdirTemp("", "")
	if err != nil {
		t.Fatal(errors.WithMessage(err, "failed to create temp dir"))
	}

	tests := []struct {
		name            string
		server          func() *domain.Server
		expectedCommand string
		expectedError   string
	}{
		{
			name: "success with local file",
			server: func() *domain.Server {
				f, err := os.OpenFile(filepath.Join(tempDir, "start.sh"), os.O_CREATE, 0755)
				if err != nil {
					t.Fatal(errors.WithMessage(err, "failed to create start.sh"))
				}
				err = f.Close()
				if err != nil {
					t.Fatal(errors.WithMessage(err, "failed to close start.sh"))
				}

				return makeServerWithStartCommandAndDir("start.sh start command", tempDir)
			},
			expectedCommand: filepath.Join(tempDir, "start.sh start command"),
		},
		{
			name: "success with local file and dot",
			server: func() *domain.Server {
				f, err := os.OpenFile(filepath.Join(tempDir, "start.sh"), os.O_CREATE, 0755)
				if err != nil {
					t.Fatal(errors.WithMessage(err, "failed to create start.sh"))
				}
				err = f.Close()
				if err != nil {
					t.Fatal(errors.WithMessage(err, "failed to close start.sh"))
				}

				return makeServerWithStartCommandAndDir("./start.sh start command", tempDir)
			},
			expectedCommand: filepath.Join(tempDir, "start.sh start command"),
		},
		{
			name: "success with local file and quotes",
			server: func() *domain.Server {
				f, err := os.OpenFile(filepath.Join(tempDir, "start.sh"), os.O_CREATE, 0755)
				if err != nil {
					t.Fatal(errors.WithMessage(err, "failed to create start.sh"))
				}
				err = f.Close()
				if err != nil {
					t.Fatal(errors.WithMessage(err, "failed to close start.sh"))
				}

				return makeServerWithStartCommandAndDir("./start.sh 'some quotes' \"some quotes\" args", tempDir)
			},
			expectedCommand: filepath.Join(tempDir, `./start.sh "some quotes" "some quotes" args`),
		},
		{
			name: "success with global file",
			server: func() *domain.Server {
				return makeServerWithStartCommandAndDir("env --help", tempDir)
			},
			expectedCommand: "/usr/bin/env --help",
		},
		{
			name: "success with abs path",
			server: func() *domain.Server {
				return makeServerWithStartCommandAndDir("/usr/bin/env --help", tempDir)
			},
			expectedCommand: "/usr/bin/env --help",
		},
		{
			name: "success with both existing file",
			server: func() *domain.Server {
				f, err := os.OpenFile(filepath.Join(tempDir, "env"), os.O_CREATE, 0755)
				if err != nil {
					t.Fatal(errors.WithMessage(err, "failed to create env file"))
				}
				err = f.Close()
				if err != nil {
					t.Fatal(errors.WithMessage(err, "failed to close env file"))
				}

				return makeServerWithStartCommandAndDir("env --help", tempDir)
			},
			expectedCommand: filepath.Join(tempDir, "env --help"),
		},
		{
			name: "success with both existing file and dot",
			server: func() *domain.Server {
				f, err := os.OpenFile(filepath.Join(tempDir, "env"), os.O_CREATE, 0755)
				if err != nil {
					t.Fatal(errors.WithMessage(err, "failed to create env file"))
				}
				err = f.Close()
				if err != nil {
					t.Fatal(errors.WithMessage(err, "failed to close env file"))
				}

				return makeServerWithStartCommandAndDir("./env --help", tempDir)
			},
			expectedCommand: filepath.Join(tempDir, "env --help"),
		},
		{
			name: "error invalid command",
			server: func() *domain.Server {
				return makeServerWithStartCommandAndDir("invalid", tempDir)
			},
			// The directory that was searched is part of the message: a command that is
			// missing and a command that is somewhere else look identical without it.
			expectedError: `failed to find command "invalid" in "` + tempDir + `" and in PATH`,
		},
		{
			name: "error invalid global command",
			server: func() *domain.Server {
				return makeServerWithStartCommandAndDir("/usr/bin/invalid", tempDir)
			},
			expectedError: `failed to find command "/usr/bin/invalid"`,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := filepath.Walk(tempDir, func(path string, _ os.FileInfo, err error) error {
				if tempDir == path {
					return nil
				}

				if err != nil {
					return err
				}
				return os.RemoveAll(path)
			})
			if err != nil {
				t.Fatal(errors.WithMessage(err, "failed to remove temp dir content"))
			}

			server := test.server()
			systemd := NewSystemD(&config.Config{
				WorkPath: "",
				Scripts: config.Scripts{
					Start: "{command}",
				},
			}, nil, nil)
			command, err := systemd.makeStartCommand(server)

			if test.expectedError != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), test.expectedError)
			} else {
				require.NoError(t, err)
				assert.Equal(t, test.expectedCommand, command)
			}
		})
	}
}

func Test_makeCommand_emptyScriptsStart(t *testing.T) {
	tempDir, err := os.MkdirTemp("", "")
	require.NoError(t, err)

	server := makeServerWithStartCommandAndDir("env --help", tempDir)
	systemd := NewSystemD(&config.Config{
		WorkPath: "",
		Scripts: config.Scripts{
			Start: "",
		},
	}, nil, nil)

	_, err = systemd.makeStartCommand(server)
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrEmptyCommand)
}

func Test_systemctl_prefix(t *testing.T) {
	tests := []struct {
		name     string
		scope    string
		action   string
		target   string
		expected string
	}{
		{
			name:     "system scope with target",
			scope:    "",
			action:   "start",
			target:   "gameap-server-xid.service",
			expected: "systemctl start gameap-server-xid.service",
		},
		{
			name:     "user scope with target",
			scope:    "user",
			action:   "start",
			target:   "gameap-server-xid.service",
			expected: "systemctl --user start gameap-server-xid.service",
		},
		{
			name:     "system scope without target",
			scope:    "",
			action:   "daemon-reload",
			target:   "",
			expected: "systemctl daemon-reload",
		},
		{
			name:     "user scope without target",
			scope:    "user",
			action:   "daemon-reload",
			target:   "",
			expected: "systemctl --user daemon-reload",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := makeConfigWithScope(tt.scope)
			pm := NewSystemD(cfg, nil, nil)
			assert.Equal(t, tt.expected, pm.systemctl(tt.action, tt.target))
		})
	}
}

func Test_serviceFile_respectsScope(t *testing.T) {
	cur, err := user.Current()
	require.NoError(t, err)

	server := makeServerWithStartCommandAndDir("env --help", t.TempDir())

	t.Run("system scope uses /etc/systemd/system", func(t *testing.T) {
		pm := NewSystemD(makeConfigWithScope(""), nil, nil)
		assert.True(t,
			strings.HasPrefix(pm.serviceFile(server), "/etc/systemd/system/"),
			"got %s", pm.serviceFile(server),
		)
	})

	t.Run("user scope uses home subpath", func(t *testing.T) {
		pm := NewSystemD(makeConfigWithScope("user"), nil, nil)
		expectedPrefix := filepath.Join(cur.HomeDir, systemdUserUnitSubpath)
		assert.True(t,
			strings.HasPrefix(pm.serviceFile(server), expectedPrefix+"/"),
			"got %s, expected prefix %s", pm.serviceFile(server), expectedPrefix,
		)
		assert.True(t,
			strings.HasPrefix(pm.socketFile(server), expectedPrefix+"/"),
			"got %s, expected prefix %s", pm.socketFile(server), expectedPrefix,
		)
	})
}

func Test_requireUserMatch(t *testing.T) {
	cur, err := user.Current()
	require.NoError(t, err)

	t.Run("system scope ignores mismatch", func(t *testing.T) {
		pm := NewSystemD(makeConfigWithScope(""), nil, nil)
		server := makeServerWithStartCommandAndDir("env --help", t.TempDir())
		assert.NoError(t, pm.requireUserMatch(server))
	})

	t.Run("user scope rejects mismatched user", func(t *testing.T) {
		pm := NewSystemD(makeConfigWithScope("user"), nil, nil)
		server := makeServerWithUser("definitely-not-the-test-runner-user", t.TempDir())
		err := pm.requireUserMatch(server)
		require.Error(t, err)
		assert.ErrorIs(t, err, ErrUserMismatch)
	})

	t.Run("user scope accepts matching user", func(t *testing.T) {
		pm := NewSystemD(makeConfigWithScope("user"), nil, nil)
		server := makeServerWithUser(cur.Username, t.TempDir())
		assert.NoError(t, pm.requireUserMatch(server))
	})

	t.Run("user scope accepts empty user", func(t *testing.T) {
		pm := NewSystemD(makeConfigWithScope("user"), nil, nil)
		server := makeServerWithUser("", t.TempDir())
		assert.NoError(t, pm.requireUserMatch(server))
	})
}

// Supervision in the generated unit follows the server's autostart preference:
// systemd restarts the game server itself, so a hardcoded Restart=always would
// bring back a server the operator asked to stay down.
func Test_buildServiceConfig_restartPolicyFollowsAutostart(t *testing.T) {
	tempDir := t.TempDir()

	f, err := os.OpenFile(filepath.Join(tempDir, "start.sh"), os.O_CREATE, 0755)
	require.NoError(t, err)
	require.NoError(t, f.Close())

	cur, err := user.Current()
	require.NoError(t, err)

	makeServer := func(settings map[string]string) *domain.Server {
		return domain.NewServer(
			1337, true, domain.ServerInstalled, false,
			"name",
			"759b875e-d910-11eb-aff7-d796d7fcf7ef",
			"759b875e",
			domain.Game{StartCode: "cstrike"},
			domain.GameMod{Name: "public"},
			"1.3.3.7", 1337, 1338, 1339, "paS$w0rD",
			tempDir,
			cur.Username,
			"./start.sh",
			"", "", "",
			true, time.Now(),
			map[string]string{}, settings,
			time.Now(),
			0, 0,
		)
	}

	pm := NewSystemD(makeConfigWithScope(""), nil, nil)

	// The start limit keys belong to [Unit]; systemd ignores them in [Service]
	// and only warns about it in the journal, which would silently leave the
	// default of 5 starts per 10s in place.
	unitSection := func(t *testing.T, config string) string {
		t.Helper()

		_, rest, found := strings.Cut(config, "[Unit]\n")
		require.True(t, found)

		unit, _, found := strings.Cut(rest, "[Service]")
		require.True(t, found)

		return unit
	}

	serviceSection := func(t *testing.T, config string) string {
		t.Helper()

		_, service, found := strings.Cut(config, "[Service]\n")
		require.True(t, found)

		return service
	}

	t.Run("autostart on is supervised with a widened start limit", func(t *testing.T) {
		got, err := pm.buildServiceConfig(makeServer(map[string]string{"autostart": "1"}))
		require.NoError(t, err)

		assert.Contains(t, serviceSection(t, got), "Restart=always\n")
		assert.Contains(t, serviceSection(t, got), "RestartSec=")

		assert.Contains(t, unitSection(t, got), "StartLimitIntervalSec=")
		assert.Contains(t, unitSection(t, got), "StartLimitBurst=")
		assert.NotContains(t, serviceSection(t, got), "StartLimit")
	})

	t.Run("autostart off is not supervised", func(t *testing.T) {
		got, err := pm.buildServiceConfig(makeServer(map[string]string{"autostart": "0"}))
		require.NoError(t, err)

		assert.Contains(t, got, "Restart=no\n")
		assert.NotContains(t, got, "Restart=always")
		assert.NotContains(t, got, "StartLimit")
	})

	t.Run("a server without settings is not supervised", func(t *testing.T) {
		got, err := pm.buildServiceConfig(makeServer(map[string]string{}))
		require.NoError(t, err)

		assert.Contains(t, got, "Restart=no\n")
	})

	// autostart_current is 0 for the whole duration of a deliberate stop, and
	// the unit is rewritten on the next start. Reading it here would strip
	// supervision from every server that was ever stopped by hand.
	t.Run("a stopped server keeps its supervision", func(t *testing.T) {
		got, err := pm.buildServiceConfig(makeServer(map[string]string{
			"autostart":         "1",
			"autostart_current": "0",
		}))
		require.NoError(t, err)

		assert.Contains(t, got, "Restart=always\n")
	})
}

func Test_buildServiceConfig_scopeDifferences(t *testing.T) {
	tempDir := t.TempDir()

	f, err := os.OpenFile(filepath.Join(tempDir, "start.sh"), os.O_CREATE, 0755)
	require.NoError(t, err)
	require.NoError(t, f.Close())

	cur, err := user.Current()
	require.NoError(t, err)

	server := domain.NewServer(
		1337, true, domain.ServerInstalled, false,
		"name",
		"759b875e-d910-11eb-aff7-d796d7fcf7ef",
		"759b875e",
		domain.Game{StartCode: "cstrike"},
		domain.GameMod{Name: "public"},
		"1.3.3.7", 1337, 1338, 1339, "paS$w0rD",
		tempDir,
		cur.Username,
		"./start.sh",
		"", "", "",
		true, time.Now(),
		map[string]string{}, map[string]string{},
		time.Now(),
		0, 0,
	)

	t.Run("system scope emits User/Group and multi-user.target", func(t *testing.T) {
		cfg := makeConfigWithScope("")
		cfg.Scripts.Start = "{command}"
		pm := NewSystemD(cfg, nil, nil)

		got, err := pm.buildServiceConfig(server)
		require.NoError(t, err)
		assert.Contains(t, got, "User=")
		assert.Contains(t, got, "Group=")
		assert.Contains(t, got, "WantedBy=multi-user.target")
		assert.NotContains(t, got, "WantedBy=default.target")
	})

	t.Run("user scope omits User/Group and uses default.target", func(t *testing.T) {
		cfg := makeConfigWithScope("user")
		cfg.Scripts.Start = "{command}"
		pm := NewSystemD(cfg, nil, nil)

		got, err := pm.buildServiceConfig(server)
		require.NoError(t, err)
		assert.NotContains(t, got, "\nUser=")
		assert.NotContains(t, got, "\nGroup=")
		assert.Contains(t, got, "WantedBy=default.target")
		assert.NotContains(t, got, "WantedBy=multi-user.target")
	})
}

func makeConfigWithScope(scope string) *config.Config {
	cfg := &config.Config{
		WorkPath: "",
		Scripts: config.Scripts{
			Start: "{command}",
		},
	}
	if scope != "" {
		cfg.ProcessManager.Config = map[string]string{"scope": scope}
	}
	return cfg
}

func makeServerWithUser(username, dir string) *domain.Server {
	return domain.NewServer(
		1337, true, domain.ServerInstalled, false,
		"name",
		"759b875e-d910-11eb-aff7-d796d7fcf7ef",
		"759b875e",
		domain.Game{StartCode: "cstrike"},
		domain.GameMod{Name: "public"},
		"1.3.3.7", 1337, 1338, 1339, "paS$w0rD",
		dir,
		username,
		"env --help",
		"", "", "",
		true, time.Now(),
		map[string]string{}, map[string]string{},
		time.Now(),
		0, 0,
	)
}

func makeServerWithStartCommandAndDir(startCommand, dir string) *domain.Server {
	return domain.NewServer(
		1337,
		true,
		domain.ServerInstalled,
		false,
		"name",
		"759b875e-d910-11eb-aff7-d796d7fcf7ef",
		"759b875e",
		domain.Game{
			StartCode: "cstrike",
		},
		domain.GameMod{
			Name: "public",
		},
		"1.3.3.7",
		1337,
		1338,
		1339,
		"paS$w0rD",
		dir,
		"gameap-user",
		startCommand,
		"",
		"",
		"",
		true,
		time.Now(),
		map[string]string{
			"default_map": "de_dust2",
			"tickrate":    "1000",
		},
		map[string]string{},
		time.Now(),
		0, // cpuLimit
		0, // ramLimit
	)
}

func Test_buildServiceConfig_processWorkDir(t *testing.T) {
	tempDir := t.TempDir()
	binDir := filepath.Join(tempDir, "bin")
	require.NoError(t, os.MkdirAll(binDir, 0o755))

	f, err := os.OpenFile(filepath.Join(binDir, "start.sh"), os.O_CREATE, 0o755)
	require.NoError(t, err)
	require.NoError(t, f.Close())

	cur, err := user.Current()
	require.NoError(t, err)

	makeServer := func(vars map[string]string) *domain.Server {
		return domain.NewServer(
			1337, true, domain.ServerInstalled, false,
			"name",
			"759b875e-d910-11eb-aff7-d796d7fcf7ef",
			"759b875e",
			domain.Game{StartCode: "cstrike"},
			domain.GameMod{Name: "public"},
			"1.3.3.7", 1337, 1338, 1339, "paS$w0rD",
			tempDir,
			cur.Username,
			"./start.sh",
			"", "", "",
			true, time.Now(),
			vars, map[string]string{},
			time.Now(),
			0, 0,
		)
	}

	pm := NewSystemD(makeConfigWithScope(""), nil, nil)

	t.Run("work_dir moves the unit working directory and command lookup into the subdirectory", func(t *testing.T) {
		got, err := pm.buildServiceConfig(makeServer(map[string]string{"work_dir": "bin"}))
		require.NoError(t, err)

		assert.Contains(t, got, "WorkingDirectory="+binDir+"\n")
		assert.Contains(t, got, "ExecStart="+filepath.Join(binDir, "start.sh"))
	})

	t.Run("a server without work_dir keeps the server directory", func(t *testing.T) {
		f, err := os.OpenFile(filepath.Join(tempDir, "start.sh"), os.O_CREATE, 0o755)
		require.NoError(t, err)
		require.NoError(t, f.Close())

		got, err := pm.buildServiceConfig(makeServer(map[string]string{}))
		require.NoError(t, err)

		assert.Contains(t, got, "WorkingDirectory="+tempDir+"\n")
		assert.Contains(t, got, "ExecStart="+filepath.Join(tempDir, "start.sh"))
	})

	t.Run("a work_dir outside the server directory is rejected", func(t *testing.T) {
		_, err := pm.buildServiceConfig(makeServer(map[string]string{"work_dir": "../escape"}))

		require.Error(t, err)
		assert.Contains(t, err.Error(), `invalid work_dir "../escape" from server vars`)
		assert.Contains(t, err.Error(), "path is outside work directory")
	})
}

func Test_buildServiceConfig_homeDir(t *testing.T) {
	tempDir := t.TempDir()

	f, err := os.OpenFile(filepath.Join(tempDir, "start.sh"), os.O_CREATE, 0o755)
	require.NoError(t, err)
	require.NoError(t, f.Close())

	cur, err := user.Current()
	require.NoError(t, err)

	makeServer := func(vars map[string]string) *domain.Server {
		return domain.NewServer(
			1337, true, domain.ServerInstalled, false,
			"name",
			"759b875e-d910-11eb-aff7-d796d7fcf7ef",
			"759b875e",
			domain.Game{StartCode: "cstrike"},
			domain.GameMod{Name: "public"},
			"1.3.3.7", 1337, 1338, 1339, "paS$w0rD",
			tempDir,
			cur.Username,
			"./start.sh",
			"", "", "",
			true, time.Now(),
			vars, map[string]string{},
			time.Now(),
			0, 0,
		)
	}

	pm := NewSystemD(makeConfigWithScope(""), nil, nil)

	t.Run("home_dir becomes an explicit HOME inside the server directory", func(t *testing.T) {
		got, err := pm.buildServiceConfig(makeServer(map[string]string{"home_dir": "."}))
		require.NoError(t, err)

		assert.Contains(t, got, `Environment="HOME=`+tempDir+`"`)
	})

	t.Run("a subdirectory is joined onto the server directory", func(t *testing.T) {
		got, err := pm.buildServiceConfig(makeServer(map[string]string{"home_dir": "AppData"}))
		require.NoError(t, err)

		assert.Contains(t, got, `Environment="HOME=`+filepath.Join(tempDir, "AppData")+`"`)
	})

	t.Run("without home_dir the unit sets no HOME and systemd derives it from User", func(t *testing.T) {
		got, err := pm.buildServiceConfig(makeServer(map[string]string{}))
		require.NoError(t, err)

		assert.NotContains(t, got, "HOME=")
	})

	t.Run("home_dir wins over a variable named home", func(t *testing.T) {
		got, err := pm.buildServiceConfig(makeServer(map[string]string{
			"home":     "/var/lib/gameap",
			"home_dir": ".",
		}))
		require.NoError(t, err)

		assert.Contains(t, got, `Environment="HOME=`+tempDir+`"`)
		assert.NotContains(t, got, `Environment="HOME=/var/lib/gameap"`)
	})

	t.Run("a home_dir outside the server directory is rejected", func(t *testing.T) {
		_, err := pm.buildServiceConfig(makeServer(map[string]string{"home_dir": "../escape"}))

		require.Error(t, err)
		assert.Contains(t, err.Error(), `invalid home_dir "../escape" from server vars`)
	})
}

// unitStateExecutor is a contracts.Executor double that answers `systemctl show`
// with a per-unit ActiveState and records every other command it is given.
type unitStateExecutor struct {
	activeStates map[string]string
	commands     []string
	onCommand    func(command string)
	// execResult is the exit code ExecWithWriter reports for every command.
	execResult int
	// reloadResult is the exit code of systemctl daemon-reload, and
	// reloadOutput what it prints.
	reloadResult int
	reloadOutput string
}

func (e *unitStateExecutor) Exec(_ context.Context, command string, _ contracts.ExecutorOptions) ([]byte, int, error) {
	if !strings.Contains(command, " show ") {
		e.record(command)

		if strings.HasSuffix(command, " daemon-reload") {
			return []byte(e.reloadOutput), e.reloadResult, nil
		}

		return nil, 0, nil
	}

	for unit, state := range e.activeStates {
		if strings.Contains(command, " "+unit+" ") {
			return []byte("LoadState=loaded\nActiveState=" + state + "\nSubState=x\nResult=success\n"), 0, nil
		}
	}

	return []byte("LoadState=not-found\nActiveState=inactive\nSubState=dead\nResult=success\n"), 0, nil
}

func (e *unitStateExecutor) ExecWithWriter(
	_ context.Context, command string, _ io.Writer, _ contracts.ExecutorOptions,
) (int, error) {
	e.record(command)

	return e.execResult, nil
}

func (e *unitStateExecutor) ExecArgs(_ context.Context, args []string, _ contracts.ExecutorOptions) ([]byte, int, error) {
	e.record(strings.Join(args, " "))

	return nil, 0, nil
}

func (e *unitStateExecutor) ExecWithWriterArgs(
	_ context.Context, args []string, _ io.Writer, _ contracts.ExecutorOptions,
) (int, error) {
	e.record(strings.Join(args, " "))

	return 0, nil
}

func (e *unitStateExecutor) record(command string) {
	e.commands = append(e.commands, command)

	if e.onCommand != nil {
		e.onCommand(command)
	}
}

func Test_resetStdin(t *testing.T) {
	cur, err := user.Current()
	require.NoError(t, err)

	setup := func(t *testing.T, activeStates map[string]string) (*SystemD, *unitStateExecutor, *domain.Server, string) {
		t.Helper()

		workDir := t.TempDir()
		server := makeServerWithUser(cur.Username, workDir)

		executor := &unitStateExecutor{activeStates: map[string]string{}}

		cfg := makeConfigWithScope("")
		cfg.WorkPath = workDir
		cfg.StatePath = t.TempDir()

		pm := NewSystemD(cfg, nil, executor)
		pm.servicesDir = t.TempDir()

		for unit, state := range activeStates {
			switch unit {
			case "service":
				executor.activeStates[pm.serviceName(server)] = state
			case "socket":
				executor.activeStates[pm.socketName(server)] = state
			}
		}

		stdinFile := pm.stdinFile(server)
		require.NoError(t, os.MkdirAll(filepath.Dir(stdinFile), 0o755))
		require.NoError(t, os.WriteFile(stdinFile, nil, 0o600))

		return pm, executor, server, stdinFile
	}

	t.Run("a listening socket left by a server that exited on its own is stopped before the FIFO goes", func(t *testing.T) {
		pm, executor, server, stdinFile := setup(t, map[string]string{"service": "inactive", "socket": "active"})

		fifoPresentAtStop := false
		executor.onCommand = func(string) {
			_, statErr := os.Stat(stdinFile)
			fifoPresentAtStop = statErr == nil
		}

		require.NoError(t, pm.resetStdin(context.Background(), server, io.Discard))

		assert.Equal(t, []string{"systemctl stop " + pm.socketName(server)}, executor.commands)
		assert.True(t, fifoPresentAtStop, "the socket must be stopped while it still owns the FIFO path")
		assert.NoFileExists(t, stdinFile)
	})

	t.Run("a failed service counts as down", func(t *testing.T) {
		pm, executor, server, stdinFile := setup(t, map[string]string{"service": "failed", "socket": "active"})

		require.NoError(t, pm.resetStdin(context.Background(), server, io.Discard))

		assert.Equal(t, []string{"systemctl stop " + pm.socketName(server)}, executor.commands)
		assert.NoFileExists(t, stdinFile)
	})

	t.Run("an inactive socket is not stopped again", func(t *testing.T) {
		pm, executor, server, stdinFile := setup(t, map[string]string{"service": "inactive", "socket": "inactive"})

		require.NoError(t, pm.resetStdin(context.Background(), server, io.Discard))

		assert.Empty(t, executor.commands)
		assert.NoFileExists(t, stdinFile)
	})

	t.Run("units that were never created only lose a stale FIFO", func(t *testing.T) {
		pm, executor, server, stdinFile := setup(t, nil)

		require.NoError(t, pm.resetStdin(context.Background(), server, io.Discard))

		assert.Empty(t, executor.commands)
		assert.NoFileExists(t, stdinFile)
	})

	for _, state := range []string{"active", "activating"} {
		t.Run("a service that is "+state+" keeps its FIFO", func(t *testing.T) {
			pm, executor, server, stdinFile := setup(t, map[string]string{"service": state, "socket": "active"})

			require.NoError(t, pm.resetStdin(context.Background(), server, io.Discard))

			assert.Empty(t, executor.commands)
			assert.FileExists(t, stdinFile)
		})
	}

	t.Run("a socket that refuses to stop keeps its FIFO", func(t *testing.T) {
		pm, executor, server, stdinFile := setup(t, map[string]string{"service": "inactive", "socket": "active"})
		executor.execResult = 1

		err := pm.resetStdin(context.Background(), server, io.Discard)

		require.ErrorIs(t, err, ErrSocketStopFailed)
		assert.Equal(t, []string{"systemctl stop " + pm.socketName(server)}, executor.commands)
		assert.FileExists(t, stdinFile)
	})

	t.Run("a missing FIFO is not an error", func(t *testing.T) {
		pm, _, server, stdinFile := setup(t, map[string]string{"service": "inactive", "socket": "inactive"})
		require.NoError(t, os.Remove(stdinFile))

		require.NoError(t, pm.resetStdin(context.Background(), server, io.Discard))
	})
}
