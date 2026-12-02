package gameservercommands

import (
	"context"
	"testing"
	"time"

	"github.com/gameap/daemon/internal/app/config"
	"github.com/gameap/daemon/internal/app/domain"
	"github.com/gameap/daemon/internal/processmanager"
	"github.com/gameap/daemon/test/mocks"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMakeFullCommand(t *testing.T) {
	cfg := &config.Config{
		WorkPath: "/work-path",
		Scripts: config.Scripts{
			Start: "./some-script " +
				"--dir {dir} " +
				"--id {id} " +
				"--uuid {uuid} " +
				"--uuid_short {uuid_short} " +
				"--host {host} " +
				"--ip {ip} " +
				"--port {port} " +
				"--query-port {query_port} " +
				"--rcon-port {rcon_port} " +
				"--rcon-password {rcon_password} " +
				"--game {game} " +
				"--user {user} " +
				"-- {command}",
		},
	}
	server := domain.NewServer(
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
			Vars: []domain.GameModVarTemplate{
				{
					Key:          "maxplayers",
					DefaultValue: "500",
				},
			},
		},
		"1.3.3.7",
		1337,
		1338,
		1339,
		"paS$w0rD",
		"server-dir",
		"gameap-user",
		"./start-command --default-map {default_map} --tickrate {tickrate} --maxplayers {maxplayers}",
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

	command, err := makeFullCommand(cfg, server, cfg.Scripts.Start, server.StartCommand())

	require.NoError(t, err)
	assert.Equal(t, []string{
		"./some-script",
		"--dir", "/work-path/server-dir",
		"--id", "1337",
		"--uuid", "759b875e-d910-11eb-aff7-d796d7fcf7ef",
		"--uuid_short", "759b875e",
		"--host", "1.3.3.7",
		"--ip", "1.3.3.7",
		"--port", "1337",
		"--query-port", "1338",
		"--rcon-port", "1339",
		"--rcon-password", "paS$w0rD",
		"--game", "cstrike",
		"--user", "gameap-user",
		"--", "./start-command", "--default-map", "de_dust2", "--tickrate", "1000", "--maxplayers", "500",
	}, command)
}

// scripts.install and scripts.delete run as root on a daemon that runs as root.
// They used to be handed to the executor as one string, made by substituting
// the values of the server into the template, and split into arguments only
// there: a server variable with a space or a quote in it added arguments of its
// own to a command root runs.
func TestInstallAndDeleteScripts_ValuesStayWithinTheirArgument(t *testing.T) {
	const hostname = `x" --force "/ 'y`

	newServer := func(t *testing.T) *domain.Server {
		t.Helper()

		return givenServerWithStartCommandAndVars(t, "./run.sh", map[string]string{"hostname": hostname})
	}

	t.Run("install", func(t *testing.T) {
		cfg := &config.Config{
			WorkPath: t.TempDir(),
			Scripts:  config.Scripts{Install: "/opt/gameap/install.sh --name {hostname} --dir {dir}"},
		}
		server := newServer(t)
		executor := &testExecutor{}
		install := newInstallServer(
			cfg, executor, processmanager.NewSimple(cfg, executor, executor), mocks.NewServerRepository(),
			nil, nil, nil,
		)

		require.NoError(t, install.installByScript(context.Background(), server))

		assert.Equal(t, []string{
			"/opt/gameap/install.sh", "--name", hostname, "--dir", server.WorkDir(cfg),
		}, executor.args)
		assert.Empty(t, executor.command)
	})

	t.Run("delete", func(t *testing.T) {
		cfg := &config.Config{
			WorkPath: t.TempDir(),
			Scripts:  config.Scripts{Delete: "/opt/gameap/delete.sh --name {hostname} --dir {dir}"},
		}
		server := newServer(t)
		executor := &testExecutor{}
		deleteServer := newDefaultDeleteServer(cfg, executor, processmanager.NewSimple(cfg, executor, executor))

		require.NoError(t, deleteServer.Execute(context.Background(), server))

		assert.Equal(t, []string{
			"/opt/gameap/delete.sh", "--name", hostname, "--dir", server.WorkDir(cfg),
		}, executor.args)
		assert.Empty(t, executor.command)
	})
}
